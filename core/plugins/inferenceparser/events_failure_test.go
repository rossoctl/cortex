package inferenceparser

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/accountant"
	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/pipeline"
)

// Each listener kind maps to its generic failure, and through the accountant's rule to the
// resp.error_kind value docs/events/events.md §6.6 lists.
func TestFailureOf_Table(t *testing.T) {
	cases := []struct {
		kind     string
		status   int
		wantKind string // events.ErrorKind(status, failureOf(pctx)); "" is absent
	}{
		{"upstream_timeout", http.StatusBadGateway, "upstream_timeout"},
		{"upstream_refused", http.StatusBadGateway, "upstream_refused"},
		{"upstream_dns", http.StatusBadGateway, "upstream_dns"},
		{"upstream_tls", http.StatusBadGateway, "upstream_tls"},
		{"upstream_error", http.StatusBadGateway, "upstream_error"},
		{"client_canceled", pipeline.StatusClientClosedRequest, "client_canceled"},
		{"proxy_error", http.StatusBadGateway, "proxy_error"},
		{"request_unreadable", http.StatusBadRequest, "proxy_error"},
		{"backend_error", http.StatusInternalServerError, "upstream_error"},
		{"backend_error", http.StatusTooManyRequests, "rate_limited"},
		{"blocked", http.StatusForbidden, "denied"},
		{"policy", http.StatusForbidden, "denied"},
		{pipeline.ErrorKindUpgradeDeclined, http.StatusUpgradeRequired, "other"},
		{pipeline.ErrorKindTurnInterrupted, http.StatusOK, "client_canceled"},
		{pipeline.ErrorKindDestinationPrivate, http.StatusForbidden, "denied"},
		{pipeline.ErrorKindGatewayUnavailable, http.StatusServiceUnavailable, "upstream_error"},
		{pipeline.ErrorKindUpstreamUnverified, http.StatusBadGateway, "upstream_tls"},
		{pipeline.ErrorKindMisdirectedRequest, http.StatusMisdirectedRequest, "denied"},
		{pipeline.ErrorKindNotTLS, http.StatusOK, "denied"},
		{"tls_handshake", http.StatusOK, "proxy_error"},
		{"dial_failed", http.StatusBadGateway, "upstream_error"},
		// A kind the table does not know is "other".
		{"some_new_kind", http.StatusBadGateway, "other"},
		// A plugin's Violation.Code that happens to be an accountant value is still "other".
		{"rate_limited", http.StatusForbidden, "other"},
		{"overloaded", http.StatusForbidden, "other"},
	}
	for _, c := range cases {
		t.Run(c.kind, func(t *testing.T) {
			pctx := &pipeline.Context{}
			pctx.SetFailure(&pipeline.EventError{Kind: c.kind, Message: "text that must not matter"})
			if got := events.ErrorKind(c.status, failureOf(pctx)); got != c.wantKind {
				t.Errorf("error kind = %q, want %q", got, c.wantKind)
			}
		})
	}
}

// Every kind in the table is a value the accountant knows, so no row of the table turns into
// "other" by a spelling mistake.
func TestFailureByKind_ValuesAreGeneric(t *testing.T) {
	known := map[events.Failure]bool{
		events.FailureNone: true, events.FailureUpstreamTimeout: true, events.FailureUpstreamRefused: true,
		events.FailureUpstreamDNS: true, events.FailureUpstreamTLS: true, events.FailureUpstream: true,
		events.FailureClientCanceled: true, events.FailureProxy: true, events.FailureDenied: true,
		failureOther: true,
	}
	for kind, f := range failureByKind {
		if !known[f] {
			t.Errorf("failureByKind[%q] = %q, not an events.Failure constant", kind, f)
		}
	}
}

// No explicit failure is FailureNone: the status alone decides.
func TestFailureOf_NoFailure(t *testing.T) {
	pctx := &pipeline.Context{UpstreamSentAt: time.Now(), StatusCode: http.StatusBadRequest}
	if got := failureOf(pctx); got != events.FailureNone {
		t.Errorf("failureOf = %q, want FailureNone", got)
	}
	pctx.SetFailure(&pipeline.EventError{Kind: "upstream_timeout"})
	pctx.SetFailure(nil) // a resent request's attempt with no failure clears the one before
	if got := failureOf(pctx); got != events.FailureNone {
		t.Errorf("failureOf after SetFailure(nil) = %q, want FailureNone", got)
	}
}

// An error status that Cortex wrote itself (the request was not forwarded) with no reported kind
// is "other", not upstream_error.
func TestFailureOf_ErrorStatusNotForwarded(t *testing.T) {
	pctx := &pipeline.Context{StatusCode: http.StatusBadRequest}
	if got := events.ErrorKind(pctx.StatusCode, failureOf(pctx)); got != "other" {
		t.Errorf("error kind = %q, want other", got)
	}
	pctx.StatusCode = http.StatusOK
	if got := failureOf(pctx); got != events.FailureNone {
		t.Errorf("failureOf on a 200 = %q, want FailureNone", got)
	}
}

// finishProbe is a Finisher that reads failureOf while pctx.Outcome is set.
type finishProbe struct{ got events.Failure }

func (f *finishProbe) Name() string { return "probe" }
func (f *finishProbe) Capabilities() pipeline.PluginCapabilities {
	return pipeline.PluginCapabilities{}
}
func (f *finishProbe) OnRequest(context.Context, *pipeline.Context) pipeline.Action {
	return pipeline.Action{}
}
func (f *finishProbe) OnResponse(context.Context, *pipeline.Context) pipeline.Action {
	return pipeline.Action{}
}
func (f *finishProbe) OnFinish(_ context.Context, pctx *pipeline.Context) { f.got = failureOf(pctx) }

// A request the pipeline denied is FailureDenied, whatever the listener's own kind says.
func TestFailureOf_DeniedOutcome(t *testing.T) {
	probe := &finishProbe{}
	pipe, err := pipeline.New([]pipeline.Plugin{probe})
	if err != nil {
		t.Fatalf("pipeline.New: %v", err)
	}
	pctx := &pipeline.Context{}
	pipe.Run(context.Background(), pctx)
	pctx.SetFailure(&pipeline.EventError{Kind: "guardrail_code"})
	pipe.RunFinish(context.Background(), pctx, pipeline.Outcome{FinalAction: pipeline.OutcomeDeny, StatusCode: 403})
	if probe.got != events.FailureDenied {
		t.Errorf("failureOf = %q, want FailureDenied", probe.got)
	}
}

// exchange is one request as a listener drives it through the real pipeline. A buffered answer
// has a status and a body. A broken stream has frames, and then the cut: the listener marks the
// response delivered, resets StatusCode to 0 (forwardproxy's classifyBrokenStream) and sends the
// terminal frame. fail is what the listener gives the response row, set before RunFinish.
type exchange struct {
	status int
	body   string
	frames []string // non-nil: a stream that broke after these frames
	fail   *pipeline.EventError
}

// emitFailureEvent drives ex through pipeline.Run, the response pass and RunFinish, as a listener
// does, and gives the error attributes of the one accountant.request record. Nothing calls
// p.accountant directly, and no usage is made up: the event is owed only if the response pass
// says so. Only the accounting host is a fake (eventFactsAcct).
func emitFailureEvent(t *testing.T, ex exchange) map[string]any {
	t.Helper()
	emitter, logger := testEventsEmitter(t)
	p := NewInferenceParser()
	p.acct = &eventFactsAcct{
		facts:    accounting.RequestFacts{Meta: accountant.RequestMeta{RequestID: "r1", Session: "s1"}, Thread: accountant.Thread{ID: "main"}},
		computed: true,
	}
	p.events = emitter
	pipe, err := pipeline.New([]pipeline.Plugin{p})
	if err != nil {
		t.Fatalf("pipeline.New: %v", err)
	}
	ctx := context.Background()
	stream := ex.frames != nil
	req := `{"model":"claude-sonnet-4-5","max_tokens":100,"stream":` + strconv.FormatBool(stream) +
		`,"messages":[{"role":"user","content":"hi"}]}`
	pctx := &pipeline.Context{
		Direction: pipeline.Outbound, Method: http.MethodPost, Host: "api.anthropic.com", Path: "/v1/messages",
		Headers: http.Header{"Content-Type": {"application/json"}}, Body: []byte(req), StartedAt: time.Now(),
	}
	pipe.Run(ctx, pctx)
	if pctx.Extensions.Inference == nil {
		t.Fatal("inference-parser did not claim the request")
	}
	pctx.UpstreamSentAt = time.Now()
	pctx.ResponseHeadersAt = time.Now()
	pctx.StatusCode = ex.status
	if stream {
		pctx.ResponseHeaders = http.Header{"Content-Type": {"text/event-stream"}}
		for _, f := range ex.frames {
			pipe.RunResponseFrame(ctx, pctx, []byte(f), false)
		}
		pctx.MarkResponseDelivered()
		pctx.StatusCode = 0
		pipe.RunResponseFrame(ctx, pctx, nil, true)
	} else {
		pctx.ResponseHeaders = http.Header{"Content-Type": {"application/json"}}
		pctx.ResponseBody = []byte(ex.body)
		pipe.RunResponseFrame(ctx, pctx, pctx.ResponseBody, true)
	}
	pctx.SetFailure(ex.fail)
	pipe.RunFinish(ctx, pctx, pipeline.OutcomeFromContext(pctx))

	if len(logger.records) != 1 {
		t.Fatalf("Emitter got %d records, want 1", len(logger.records))
	}
	rec := logger.records[0]
	got := map[string]any{}
	for _, key := range []string{"resp.error_kind", "resp.error.provider_type", "resp.error.class"} {
		if v, ok := stringAttr(rec, key); ok {
			got[key] = v
		}
	}
	for _, key := range []string{"resp.error.prompt_tokens", "resp.error.max_tokens", "resp.error.limit_tokens"} {
		if hasAttr(rec, key) {
			got[key] = int64Attr(rec, key)
		}
	}
	if hasAttr(rec, "tokens.input") {
		got["tokens.input"] = int64Attr(rec, "tokens.input")
	}
	return got
}

// streamFrames is the start of an Anthropic stream with no usage yet: the stream breaks before
// message_delta, so the event has no tokens.
var streamFrames = []string{
	`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[]}}`,
	`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
	`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hel"}}`,
}

func assertErrorAttrs(t *testing.T, got, want map[string]any) {
	t.Helper()
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
	for k, v := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("%s = %v, want it absent", k, v)
		}
	}
}

// An upstream 400 that says the prompt is too long is upstream_error (§10.1 rule 4), with the
// provider error class and its numbers. The message text is never sent.
func TestEmit_PromptTooLong400(t *testing.T) {
	body := `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 1,043,211 tokens > 1,000,000 maximum"}}`
	got := emitFailureEvent(t, exchange{status: http.StatusBadRequest, body: body})
	assertErrorAttrs(t, got, map[string]any{
		"resp.error_kind":          "upstream_error",
		"resp.error.provider_type": "invalid_request_error",
		"resp.error.class":         "prompt_too_long",
		"resp.error.prompt_tokens": int64(1043211),
		"resp.error.limit_tokens":  int64(1000000),
	})
}

// An upstream 429 is rate_limited, and keeps the provider's error type.
func TestEmit_RateLimited429(t *testing.T) {
	body := `{"type":"error","error":{"type":"rate_limit_error","message":"Number of request tokens has exceeded your per-minute rate limit"}}`
	got := emitFailureEvent(t, exchange{status: http.StatusTooManyRequests, body: body})
	assertErrorAttrs(t, got, map[string]any{
		"resp.error_kind":          "rate_limited",
		"resp.error.provider_type": "rate_limit_error",
	})
}

// A stream that timed out after the response began is upstream_timeout. The upstream's 200 was
// sent, so there is no error class. The stream broke before its usage, so there are no tokens.
//
// A timeout BEFORE the response (a failed client.Do) gets no event at all today: no response pass
// runs, so no event is owed (rossoctl/cortex#2599). TestEmit_PreResponseFailureHasNoEvent pins that.
func TestEmit_MidStreamTimeout(t *testing.T) {
	_, fail := pipeline.ExchangeFailure(context.Background(), context.DeadlineExceeded)
	got := emitFailureEvent(t, exchange{status: http.StatusOK, frames: streamFrames, fail: fail})
	assertErrorAttrs(t, got, map[string]any{"resp.error_kind": "upstream_timeout"})
}

// A client that left in the middle of the stream is client_canceled.
func TestEmit_MidStreamClientCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, fail := pipeline.ExchangeFailure(ctx, context.Canceled)
	got := emitFailureEvent(t, exchange{status: http.StatusOK, frames: streamFrames, fail: fail})
	assertErrorAttrs(t, got, map[string]any{"resp.error_kind": "client_canceled"})
}

// A failure before the response pass gets no accountant.request today (rossoctl/cortex#2599). The
// forward proxy's client.Do timeout leaves StatusCode at 0 and runs no response pass. When #2599
// lands, this test must change to expect one record with upstream_timeout.
func TestEmit_PreResponseFailureHasNoEvent(t *testing.T) {
	emitter, logger := testEventsEmitter(t)
	p := NewInferenceParser()
	p.acct = &eventFactsAcct{computed: true}
	p.events = emitter
	pipe, err := pipeline.New([]pipeline.Plugin{p})
	if err != nil {
		t.Fatalf("pipeline.New: %v", err)
	}
	ctx := context.Background()
	pctx := &pipeline.Context{
		Direction: pipeline.Outbound, Method: http.MethodPost, Host: "api.anthropic.com", Path: "/v1/messages",
		Headers: http.Header{"Content-Type": {"application/json"}},
		Body:    []byte(`{"model":"claude-sonnet-4-5","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`),
	}
	pipe.Run(ctx, pctx)
	_, fail := pipeline.ExchangeFailure(ctx, context.DeadlineExceeded)
	pctx.SetFailure(fail)
	pipe.RunFinish(ctx, pctx, pipeline.OutcomeFromContext(pctx))
	if n := len(logger.records); n != 0 {
		t.Errorf("Emitter got %d records, want 0 until rossoctl/cortex#2599", n)
	}
}

// A 200 has no error kind and no error class. Its tokens come from the parsed body, not a fake.
func TestEmit_OKHasNoError(t *testing.T) {
	got := emitFailureEvent(t, exchange{status: http.StatusOK, body: `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":1}}`})
	assertErrorAttrs(t, got, map[string]any{"tokens.input": int64(5)})
}

// A 400 body that is not a provider error document gives no class. The kind is upstream_error.
func TestEmit_Unclassified400(t *testing.T) {
	got := emitFailureEvent(t, exchange{status: http.StatusBadRequest, body: `not json`})
	assertErrorAttrs(t, got, map[string]any{"resp.error_kind": "upstream_error"})
}

// An upstream 500 is upstream_error. The classifier reads 4xx only, so it has no class.
func TestEmit_Upstream500(t *testing.T) {
	body := `{"type":"error","error":{"type":"api_error","message":"Internal server error"}}`
	got := emitFailureEvent(t, exchange{status: http.StatusInternalServerError, body: body})
	assertErrorAttrs(t, got, map[string]any{"resp.error_kind": "upstream_error"})
}

// A rewrite that applied an earlier call's result carries acct.ops[].applied_call, from the map the
// context-guru plugin stashes (accounting.SetAppliedCalls). The value is the hashed call id, so it
// equals call.id of that call's accountant.call event (accountant docs/events/events.md §6.9).
func TestEmit_AppliedCall(t *testing.T) {
	emitter, logger := testEventsEmitter(t)
	p := NewInferenceParser()
	p.acct = &eventFactsAcct{
		facts: accounting.RequestFacts{Meta: accountant.RequestMeta{RequestID: "r1", Session: "s1"}, Thread: accountant.Thread{ID: "main"}},
		result: accountant.Result{Ops: []accountant.PricedOp{
			{OpID: "cg:applied:cg:summarize:splice:1", Kind: accountant.KindRewrite, Operator: "context-guru"},
			{OpID: "op-other", Kind: accountant.KindRewrite, Operator: "context-guru"},
		}},
		computed: true,
	}
	p.events = emitter
	pipe, err := pipeline.New([]pipeline.Plugin{p})
	if err != nil {
		t.Fatalf("pipeline.New: %v", err)
	}
	ctx := context.Background()
	pctx := &pipeline.Context{
		Direction: pipeline.Outbound, Method: http.MethodPost, Host: "api.anthropic.com", Path: "/v1/messages",
		Headers: http.Header{"Content-Type": {"application/json"}},
		Body:    []byte(`{"model":"claude-sonnet-4-5","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`),
	}
	pipe.Run(ctx, pctx)
	accounting.SetAppliedCalls(pctx, map[string]string{"cg:applied:cg:summarize:splice:1": "call:r0:cache_aware_summarizer:x-1"})
	pctx.UpstreamSentAt, pctx.StatusCode = time.Now(), http.StatusOK
	pctx.ResponseHeaders = http.Header{"Content-Type": {"application/json"}}
	pctx.ResponseBody = []byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":1}}`)
	pipe.RunResponseFrame(ctx, pctx, pctx.ResponseBody, true)
	pipe.RunFinish(ctx, pctx, pipeline.OutcomeFromContext(pctx))
	if len(logger.records) != 1 {
		t.Fatalf("Emitter got %d records, want 1", len(logger.records))
	}
	raw, ok := stringAttr(logger.records[0], "acct.ops")
	if !ok {
		t.Fatal("acct.ops is absent")
	}
	var ops []map[string]any
	if err := json.Unmarshal([]byte(raw), &ops); err != nil {
		t.Fatalf("acct.ops: %v", err)
	}
	if len(ops) != 2 {
		t.Fatalf("acct.ops has %d entries, want 2", len(ops))
	}
	got, _ := ops[0]["applied_call"].(string)
	if got == "" || strings.Contains(got, "cache_aware_summarizer") {
		t.Errorf("acct.ops[0].applied_call = %q, want the hashed call id", got)
	}
	if _, ok := ops[1]["applied_call"]; ok {
		t.Errorf("acct.ops[1].applied_call = %v, want it absent", ops[1]["applied_call"])
	}
}
