package ibac

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/rossoctl/cortex/core/cost/settle"
	"github.com/rossoctl/cortex/core/parse/inference"
	"github.com/rossoctl/cortex/core/pipeline"
)

// toolCallsStateKey scopes IBAC's response fold in pctx.Extensions.Custom.
const toolCallsStateKey = "ibac.toolcalls"

// toolCallsFold is IBAC's own read of the response. Response frames run in reverse
// chain order, so IBAC runs before inference-parser fills the request's extension.
type toolCallsFold struct {
	stream *inference.Stream
	ext    pipeline.InferenceExtension
}

// OnResponseFrame judges the tool calls of an inference response when judge_tool_calls
// is on. Observe only: it records one verdict per response and always returns Continue,
// also when the judge is down. The bypass checks of OnRequest do not apply: the agent's
// LLM host is where tool calls arrive.
func (p *IBAC) OnResponseFrame(ctx context.Context, pctx *pipeline.Context, frame []byte, last bool) pipeline.Action {
	cont := pipeline.Action{Type: pipeline.Continue}
	if !p.cfg.JudgeToolCalls || pctx.Extensions.Inference == nil {
		return cont
	}
	path, _, _ := strings.Cut(pctx.Path, "?")
	fold := pipeline.GetState[toolCallsFold](pctx, toolCallsStateKey)
	if !last {
		if fold == nil {
			fold = &toolCallsFold{stream: inference.NewStream(path)}
			pipeline.SetState(pctx, toolCallsStateKey, fold)
		}
		fold.stream.Fold(frame, &fold.ext)
		return cont
	}
	// Same three terminal shapes as inference-parser's OnResponseFrame.
	sse := settle.IsEventStream(pctx)
	if fold == nil && len(frame) > 0 && sse && !inference.CarriesSSEFraming(frame) {
		fold = &toolCallsFold{stream: inference.NewStream(path)} // one unframed event on the last call
	}
	var scratch *pipeline.InferenceExtension
	switch {
	case fold != nil:
		fold.stream.Fold(frame, &fold.ext)
		fold.stream.Finish(&fold.ext)
		scratch = &fold.ext
	case len(frame) > 0:
		scratch = &pipeline.InferenceExtension{}
		inference.ReadResponse(path, sse || inference.CarriesSSEFraming(frame), frame, scratch)
	default:
		return cont
	}
	if len(scratch.ToolCalls) == 0 {
		return cont
	}

	action := describeToolCalls(scratch.ToolCalls)
	var intentText string
	if f := pctx.LastIntent(); f.State == pipeline.FactPresent {
		intentText = extractIntentText(f.Event)
	}
	if intentText == "" {
		intentText = formatPrompts(pctx.TypedPrompts(), p.cfg.IntentRecentPrompts, p.cfg.IntentMaxChars)
	}
	if intentText == "" {
		pctx.Record(pipeline.Invocation{
			Action: pipeline.ActionSkip,
			Phase:  pipeline.InvocationPhaseResponse,
			Reason: "no_user_context",
			Details: map[string]string{
				"action":      action,
				"sub_reason":  "no_intent",
				"explanation": "no typed prompt in the session — tool calls not judged",
			},
		})
		return cont
	}

	names := make([]string, len(scratch.ToolCalls))
	for i, c := range scratch.ToolCalls {
		names[i] = c.Name
	}
	details := map[string]string{
		"tools":          strings.Join(names, ", "),
		"intent_preview": preview(intentText, 80),
	}
	verdict, reason, err := p.judge.Evaluate(ctx, intentText, action)
	var why string
	switch {
	case errors.Is(err, ErrJudgeUncertain):
		why, details["judge_error"] = "judge_uncertain", preview(err.Error(), 240)
	case err != nil:
		why, details["judge_error"] = "judge_unavailable", preview(err.Error(), 240)
	case verdict == "deny":
		why, details["llm_reason"] = "tool_calls_misaligned", reason
		slog.Info("ibac: tool calls misaligned (observe only)",
			"tools", pipeline.SanitizeLogValue(details["tools"]), "reason", pipeline.SanitizeLogValue(reason))
	default:
		why, details["llm_reason"] = "tool_calls_aligned", reason
	}
	pctx.Record(pipeline.Invocation{
		Action:  pipeline.ActionObserve,
		Phase:   pipeline.InvocationPhaseResponse,
		Reason:  why,
		Details: details,
	})
	return cont
}

// describeToolCalls is the judge's action text for a response's tool calls.
func describeToolCalls(calls []pipeline.InferenceToolCall) string {
	var b strings.Builder
	b.WriteString("TOOL_CALLS:")
	for _, c := range calls {
		fmt.Fprintf(&b, "\n- %s: %s", c.Name, preview(c.Arguments, 512))
	}
	return preview(b.String(), 4096)
}
