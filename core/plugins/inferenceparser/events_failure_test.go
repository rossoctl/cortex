package inferenceparser

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/rossoctl/accountant"
	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/cost/settle"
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

// emitFailureEvent drives one request through accountant and OnFinish, as the listener would after
// it set status, body and failure, and gives the one record the Emitter got.
func emitFailureEvent(t *testing.T, status int, body string, fail *pipeline.EventError) map[string]any {
	t.Helper()
	emitter, logger := testEventsEmitter(t)
	p := NewInferenceParser()
	p.acct = &eventFactsAcct{
		facts:    accounting.RequestFacts{Meta: accountant.RequestMeta{RequestID: "r1", Session: "s1"}, Thread: accountant.Thread{ID: "main"}},
		computed: true,
	}
	p.events = emitter
	now := time.Now()
	pctx := &pipeline.Context{
		Path: "/v1/messages", ResponseHeaders: http.Header{}, StatusCode: status,
		StartedAt: now, UpstreamSentAt: now, ResponseBody: []byte(body),
	}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "claude-sonnet-4-5", InputTokens: 100}
	pctx.SetFailure(fail)

	p.accountant(pctx, settle.Settled{})
	p.OnFinish(context.Background(), pctx)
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
	return got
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
	got := emitFailureEvent(t, http.StatusBadRequest, body, nil)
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
	got := emitFailureEvent(t, http.StatusTooManyRequests, body, nil)
	assertErrorAttrs(t, got, map[string]any{
		"resp.error_kind":          "rate_limited",
		"resp.error.provider_type": "rate_limit_error",
	})
}

// A timed-out upstream call is upstream_timeout. The 502 body is Cortex's own, so no class.
func TestEmit_UpstreamTimeout(t *testing.T) {
	_, fail := pipeline.ExchangeFailure(context.Background(), context.DeadlineExceeded)
	got := emitFailureEvent(t, http.StatusBadGateway, `{"error":{"type":"invalid_request_error"}}`, fail)
	assertErrorAttrs(t, got, map[string]any{"resp.error_kind": "upstream_timeout"})
}

// A client that left is client_canceled.
func TestEmit_ClientCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	status, fail := pipeline.ExchangeFailure(ctx, context.Canceled)
	got := emitFailureEvent(t, status, "", fail)
	assertErrorAttrs(t, got, map[string]any{"resp.error_kind": "client_canceled"})
}

// A 200 has no error kind and no error class.
func TestEmit_OKHasNoError(t *testing.T) {
	got := emitFailureEvent(t, http.StatusOK, `{"type":"message","content":[]}`, nil)
	assertErrorAttrs(t, got, map[string]any{})
}

// A 400 body that is not a provider error document gives no class. The kind is upstream_error.
func TestEmit_Unclassified400(t *testing.T) {
	got := emitFailureEvent(t, http.StatusBadRequest, `not json`, nil)
	assertErrorAttrs(t, got, map[string]any{"resp.error_kind": "upstream_error"})
}

// An upstream 500 is upstream_error. The classifier reads 4xx only, so it has no class.
func TestEmit_Upstream500(t *testing.T) {
	body := `{"type":"error","error":{"type":"api_error","message":"Internal server error"}}`
	got := emitFailureEvent(t, http.StatusInternalServerError, body, nil)
	assertErrorAttrs(t, got, map[string]any{"resp.error_kind": "upstream_error"})
}
