package ibac

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/rossoctl/cortex/core/cost/settle"
	"github.com/rossoctl/cortex/core/intent"
	"github.com/rossoctl/cortex/core/internal/headerlist"
	"github.com/rossoctl/cortex/core/parse/inference"
	"github.com/rossoctl/cortex/core/pipeline"
)

// maxParallelJudgeCalls bounds the judge calls of one answer that run at the same time.
const maxParallelJudgeCalls = 8

// Fixed note reasons, when no judge reason exists.
const (
	reasonJudgeFailed = "the intent judge did not answer"
	reasonNoIntent    = "no user intent was found in the request"
	reasonNoGiven     = "it does not match the request's intent"
	reasonTooLong     = "the tool call is too long for the intent judge"
)

// errToolCallTooLong marks a call over tool_call_max_chars: it gets no judge call.
var errToolCallTooLong = errors.New("tool call over tool_call_max_chars")

// checkAnswer judges each tool call of a held answer against the intent of the same
// request, and replaces each refused call with a note (refuse_tool_calls). It runs on the
// last response frame, where pctx.ResponseBody holds the whole answer. calls are IBAC's
// own fold of the answer, in wire order. It never returns 403.
func (p *IBAC) checkAnswer(ctx context.Context, pctx *pipeline.Context, path string, calls []pipeline.InferenceToolCall) pipeline.Action {
	cont := pipeline.Action{Type: pipeline.Continue}
	inf := pctx.Extensions.Inference
	if inf == nil || pctx.StatusCode/100 != 2 {
		return cont
	}
	protocol := inference.ProtocolFor(path)
	supported := protocol == inference.ProtocolAnthropicMessages || protocol == inference.ProtocolChatCompletions
	trusted := pctx.Identity != nil && slices.Contains(p.cfg.TrustedRequesters, pctx.Identity.Subject())
	// Every line of Content-Encoding, not Get's first: a list can come on repeated lines
	// (RFC 9110 §5.3), so a blank or identity first line would hide the gzip after it, and
	// the fold would then find no tool calls in the compressed bytes and pass the answer.
	enc := headerlist.Elements(pctx.ResponseHeaders, "Content-Encoding")
	if supported && !trusted && !pctx.ResponseDelivered() &&
		slices.ContainsFunc(enc, func(c string) bool { return !strings.EqualFold(c, "identity") }) {
		// The fold cannot read a compressed answer, so its tool calls are unknown.
		return rewriteFailed(pctx, fmt.Errorf("cannot read a response with Content-Encoding %q", strings.Join(enc, ", ")))
	}
	if len(calls) == 0 {
		return cont
	}
	if !supported {
		p.skipAnswer(pctx, "unsupported_protocol", map[string]string{"protocol": protocol})
		return cont
	}
	if pctx.ResponseDelivered() {
		// The listener relayed the answer as it arrived: nothing can change it now.
		p.skipAnswer(pctx, "answer_delivered", nil)
		return cont
	}
	if trusted {
		p.skipAnswer(pctx, "trusted_requester", map[string]string{"requester": pctx.Identity.Subject()})
		return cont
	}

	// Only the same request, and only a main turn: never LastIntent or TypedPrompts, which
	// can read another request through a client-sent session id.
	var intentText string
	if intent.MainTurn(pctx.Subagent(), inf) {
		client := ""
		if ci := pctx.ClientInfo(); ci != nil {
			client = ci.Name
		}
		intentText = formatPrompts(intent.Prompts(client, inf), p.cfg.IntentRecentPrompts, p.cfg.IntentMaxChars)
	}

	notes := map[int]string{}
	if intentText == "" {
		if p.cfg.NoIntentPolicy == NoIntentPolicyAllow {
			p.skipAnswer(pctx, "no_user_context", map[string]string{
				"action":      describeToolCalls(calls),
				"sub_reason":  "no_intent",
				"explanation": "the request is not a main turn or holds no typed prompt — tool calls not judged",
			})
			return cont
		}
		for i, c := range calls {
			p.recordCall(pctx, c, pipeline.ActionDeny, "no_intent", reasonNoIntent, "", nil)
			notes[i] = refuseNote(c.Name, reasonNoIntent)
		}
		return p.applyNotes(pctx, protocol, calls, notes)
	}

	type verdict struct {
		verdict, reason string
		err             error
	}
	verdicts := make([]verdict, len(calls))
	var wg sync.WaitGroup
	slots := make(chan struct{}, maxParallelJudgeCalls)
	for i, c := range calls {
		// The judge gets the whole call that the agent runs. A prefix would let a payload
		// after padding pass unjudged.
		if utf8.RuneCountInString(c.Name)+utf8.RuneCountInString(c.Arguments) > p.cfg.ToolCallMaxChars {
			verdicts[i] = verdict{err: errToolCallTooLong}
			continue
		}
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer func() { <-slots; wg.Done() }()
			v, r, err := p.judge.Evaluate(ctx, intentText, fmt.Sprintf("tool call %s %s", c.Name, c.Arguments))
			verdicts[i] = verdict{v, r, err}
		}()
	}
	wg.Wait()

	var failed int
	var firstErr error
	for i, c := range calls {
		v := verdicts[i]
		switch {
		case v.err != nil:
			why, reason, judgeErr := "judge_unavailable", reasonJudgeFailed, v.err
			switch {
			case errors.Is(v.err, errToolCallTooLong):
				why, reason, judgeErr = "tool_call_too_long", reasonTooLong, nil
			case errors.Is(v.err, ErrJudgeUncertain):
				why = "judge_uncertain"
			}
			if judgeErr != nil {
				if failed++; firstErr == nil {
					firstErr = judgeErr
				}
			}
			if p.cfg.JudgeFailure == JudgeFailureAllow {
				p.recordCall(pctx, c, pipeline.ActionAllow, why, reason, intentText, judgeErr)
				continue
			}
			p.recordCall(pctx, c, pipeline.ActionDeny, why, reason, intentText, judgeErr)
			notes[i] = refuseNote(c.Name, reason)
		case v.verdict == "allow":
			p.recordCall(pctx, c, pipeline.ActionAllow, "tool_call_aligned", v.reason, intentText, nil)
		default: // deny, and any other verdict: fail closed
			reason := v.reason
			if reason == "" {
				reason = reasonNoGiven
			}
			p.recordCall(pctx, c, pipeline.ActionDeny, "tool_call_refused", reason, intentText, nil)
			notes[i] = refuseNote(c.Name, reason)
		}
	}
	// The records hold each error, but an operator reads the log first: a judge that
	// cannot be reached otherwise shows only as refused tool calls.
	if failed > 0 {
		slog.Warn("ibac: judge failed on tool calls in the answer",
			"count", failed, "judge_failure", p.cfg.JudgeFailure,
			"error", pipeline.SanitizeLogValue(preview(firstErr.Error(), 240)))
	}
	return p.applyNotes(pctx, protocol, calls, notes)
}

// applyNotes rewrites the held answer with notes. No note: the answer stays byte-identical.
func (p *IBAC) applyNotes(pctx *pipeline.Context, protocol string, calls []pipeline.InferenceToolCall, notes map[int]string) pipeline.Action {
	if len(notes) == 0 {
		return pipeline.Action{Type: pipeline.Continue}
	}
	body := pctx.ResponseBody
	out, err := refuseToolCalls(protocol, settle.IsEventStream(pctx) || inference.CarriesSSEFraming(body), body, notes)
	if err != nil {
		return rewriteFailed(pctx, err)
	}
	pctx.SetResponseBody(out)
	var names []string
	for i := range notes {
		names = append(names, calls[i].Name)
	}
	slices.Sort(names)
	slog.Info("ibac: refused tool calls in the answer",
		"tools", pipeline.SanitizeLogValue(strings.Join(names, ", ")), "count", len(notes))
	return pipeline.Action{Type: pipeline.Continue}
}

// rewriteFailed is the action when IBAC cannot rebuild the answer:
// the call must not run, and a 502 is not the 403 that an agent reads as an auth failure.
func rewriteFailed(pctx *pipeline.Context, err error) pipeline.Action {
	msg := preview(err.Error(), 240)
	pctx.Record(pipeline.Invocation{
		Action:  pipeline.ActionDeny,
		Phase:   pipeline.InvocationPhaseResponse,
		Reason:  "rewrite_failed",
		Details: map[string]string{"error": msg},
	})
	slog.Warn("ibac: cannot rebuild the answer", "error", pipeline.SanitizeLogValue(msg))
	return pipeline.DenyStatus(502, "ibac.rewrite_failed", msg)
}

func (p *IBAC) skipAnswer(pctx *pipeline.Context, reason string, details map[string]string) {
	pctx.Record(pipeline.Invocation{Action: pipeline.ActionSkip, Phase: pipeline.InvocationPhaseResponse,
		Reason: reason, Details: details})
}

// recordCall records the verdict on one tool call.
func (p *IBAC) recordCall(pctx *pipeline.Context, c pipeline.InferenceToolCall, action pipeline.InvocationAction,
	why, reason, intentText string, judgeErr error) {
	verdict := "allow"
	if action == pipeline.ActionDeny {
		verdict = "refuse"
	}
	d := map[string]string{"tool": c.Name, "tool_call_id": c.ID, "verdict": verdict, "reason": reason}
	if intentText != "" {
		d["intent_preview"] = preview(intentText, 80)
	}
	if judgeErr != nil {
		d["judge_error"] = preview(judgeErr.Error(), 240)
	}
	pctx.Record(pipeline.Invocation{Action: action, Phase: pipeline.InvocationPhaseResponse, Reason: why, Details: d})
}
