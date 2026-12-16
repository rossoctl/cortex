package contextguru

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/effortoffer"
	cgschema "github.com/rossoctl/context-guru/schema"
	"github.com/rossoctl/context-guru/tooldefer"
	"github.com/tidwall/gjson"

	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/pipeline"
)

// The effort offer (rossoctl/context-guru#1695): an answered offer becomes a per-message effort
// marker, with the beta header, and a refusal sends the body from before the marker.

const effortModel = "claude-opus-5-5"

// effortBody is an Anthropic request: the effort-offer question, then the person's answer.
func effortBody(t *testing.T, answer string) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"model": effortModel, "max_tokens": 1024, "thinking": map[string]any{"type": "adaptive"},
		"messages": []map[string]any{
			{"role": "user", "content": "start"},
			{"role": "assistant", "content": []map[string]any{{"type": "text", "text": "Raise the effort? [cg:effort-offer=high]"}}},
			{"role": "user", "content": answer},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// effortPlugin is the plugin with the effort offer on, and the host's own threads on a session.
func effortPlugin(t *testing.T, on bool) *ContextGuru {
	t.Helper()
	flag := "false"
	if on {
		flag = "true"
	}
	p := configured(t, `{`+offline+`},"engine":{"effort_offer":{"enabled":`+flag+`}}}`)
	if err := p.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
	if p.pipe.EffortOffer() != on {
		t.Fatalf("pipe.EffortOffer() = %v, want %v", p.pipe.EffortOffer(), on)
	}
	return p
}

func effortPctx(body []byte, session string, resendable bool) *pipeline.Context {
	pctx := inferencePctx("/v1/messages", body)
	pctx.Host = "gw"
	pctx.Session, pctx.SessionID = &pipeline.SessionView{ID: session}, session
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: effortModel}
	if resendable {
		pctx.SetResendable()
	}
	return pctx
}

func hasMarker(body []byte) bool {
	for _, m := range gjson.GetBytes(body, "messages").Array() {
		if m.Get("role").String() == "system" && m.Get("output_config.effort").Exists() {
			return true
		}
	}
	return false
}

func betaOf(pctx *pipeline.Context) []string { return pctx.Headers.Values("Anthropic-Beta") }

// An offer and a "yes": the marker goes in right after the "yes", and the beta goes with it, next to
// the client's own beta values.
func TestEffortOffer_YesGetsTheMarkerAndTheBeta(t *testing.T) {
	p := effortPlugin(t, true)
	pctx := effortPctx(effortBody(t, "yes"), "e1", true)
	pctx.Headers.Set("Anthropic-Beta", "claude-code-20250219")
	orig := pctx.Body
	invokeReq(p, pctx)

	msgs := gjson.GetBytes(pctx.Body, "messages").Array()
	if len(msgs) != 4 || msgs[3].Get("role").String() != "system" || msgs[3].Get("output_config.effort").String() != "high" {
		t.Fatalf("messages = %s", gjson.GetBytes(pctx.Body, "messages").Raw)
	}
	if got, want := betaOf(pctx), []string{"claude-code-20250219," + effortoffer.Beta}; !slices.Equal(got, want) {
		t.Fatalf("Anthropic-Beta = %v, want %v", got, want)
	}
	// The accountant prices the body from before the marker.
	billed, unplaced := pctx.BilledBody(pctx.Body)
	if unplaced || string(billed) != string(orig) {
		t.Fatalf("billed %d bytes (want %d), unplaced %v", len(billed), len(orig), unplaced)
	}
}

// An offer and a "no": nothing changes, and no beta goes out.
func TestEffortOffer_NoGetsNoMarker(t *testing.T) {
	p := effortPlugin(t, true)
	pctx := effortPctx(effortBody(t, "no"), "e2", true)
	invokeReq(p, pctx)
	if hasMarker(pctx.Body) || len(betaOf(pctx)) != 0 {
		t.Fatalf("marker %v, beta %v", hasMarker(pctx.Body), betaOf(pctx))
	}
}

// The feature is off unless the config turns it on.
func TestEffortOffer_OffByDefault(t *testing.T) {
	p := effortPlugin(t, false)
	pctx := effortPctx(effortBody(t, "yes"), "e3", true)
	invokeReq(p, pctx)
	if hasMarker(pctx.Body) || len(betaOf(pctx)) != 0 {
		t.Fatal("a marker went in with the effort offer off")
	}
}

// Under on_error: observe nothing is sent, so no marker and no header.
func TestEffortOffer_ObserveModeAddsNoMarker(t *testing.T) {
	p := effortPlugin(t, true)
	pl, err := pipeline.New([]pipeline.Plugin{noReq{p}}, pipeline.WithPolicies(pipeline.ErrorPolicyObserve))
	if err != nil {
		t.Fatal(err)
	}
	pctx := effortPctx(effortBody(t, "yes"), "e4", true)
	orig := pctx.Body
	pl.Run(context.Background(), pctx)
	if hasMarker(pctx.Body) || string(pctx.Body) != string(orig) || len(betaOf(pctx)) != 0 {
		t.Fatalf("marker %v, body changed %v, beta %v", hasMarker(pctx.Body), string(pctx.Body) != string(orig), betaOf(pctx))
	}
}

// A bypassed request is forwarded as it came.
func TestEffortOffer_BypassAddsNoMarker(t *testing.T) {
	p := effortPlugin(t, true)
	pctx := effortPctx(effortBody(t, "yes"), "e5", true)
	pctx.Headers.Set("X-Context-Guru-Bypass", "1")
	invokeReq(p, pctx)
	if hasMarker(pctx.Body) || len(betaOf(pctx)) != 0 {
		t.Fatal("a bypassed request got a marker")
	}
}

// A listener that cannot resend would show the client the refusal on every request of the thread,
// so it gets no marker.
func TestEffortOffer_NoMarkerOnAListenerThatCannotResend(t *testing.T) {
	p := effortPlugin(t, true)
	pctx := effortPctx(effortBody(t, "yes"), "e6", false)
	invokeReq(p, pctx)
	if hasMarker(pctx.Body) || len(betaOf(pctx)) != 0 {
		t.Fatal("a marker went to a listener that cannot resend")
	}
}

// A 400 sends the body from before the marker, with the client's own beta. The thread keeps the
// marker off from then on, once the request without the marker is accepted.
func TestEffortOffer_RefusalRestoresTheBodyAndTheThreadStaysOff(t *testing.T) {
	p := effortPlugin(t, true)
	pctx := effortPctx(effortBody(t, "yes"), "e7", true)
	pctx.Headers.Set("Anthropic-Beta", "claude-code-20250219")
	orig := pctx.Body
	invokeReq(p, pctx)
	if !hasMarker(pctx.Body) {
		t.Fatal("premise: no marker")
	}
	before := effortoffer.Stats()

	if resend(p, pctx, http.StatusTooManyRequests, `{}`) {
		t.Fatal("a 429 is not the marker's refusal, but it was resent")
	}
	if !resend(p, pctx, http.StatusBadRequest, `{"error":{"message":"unknown beta"}}`) {
		t.Fatal("a 400 to a marked request was not resent")
	}
	if string(pctx.Body) != string(orig) || hasMarker(pctx.Body) {
		t.Fatal("the resent body is not the body from before the marker")
	}
	if got, want := betaOf(pctx), []string{"claude-code-20250219"}; !slices.Equal(got, want) {
		t.Fatalf("Anthropic-Beta after the resend = %v, want the client's own %v", got, want)
	}
	if !slices.Equal(pctx.ResendReasons(), []string{effortResendReason}) {
		t.Fatalf("reasons = %v", pctx.ResendReasons())
	}
	if resend(p, pctx, http.StatusBadRequest, `{}`) {
		t.Fatal("the same refusal was answered twice")
	}
	pctx.StatusCode = http.StatusOK
	p.OnFinish(context.Background(), pctx)
	// Run.Settle takes the marker out of the totals, once, when the request is settled.
	if after := effortoffer.Stats(); after.Applied != before.Applied-1 {
		t.Fatalf("Applied total %d -> %d: the marker was not retracted", before.Applied, after.Applied)
	}

	// The next request of the thread, with the same answer in its history: no marker.
	next := effortPctx(effortBody(t, "yes"), "e7", true)
	invokeReq(p, next)
	if hasMarker(next.Body) || len(betaOf(next)) != 0 {
		t.Fatal("the thread got a marker after the upstream refused one")
	}
	// Another session still gets one.
	other := effortPctx(effortBody(t, "yes"), "e7-other", true)
	invokeReq(p, other)
	if !hasMarker(other.Body) {
		t.Fatal("a refusal on one thread turned the marker off for another")
	}
}

// With no client beta of its own, the resend sends none.
func TestEffortOffer_RefusalWithNoClientBetaSendsNone(t *testing.T) {
	p := effortPlugin(t, true)
	pctx := effortPctx(effortBody(t, "yes"), "e8", true)
	invokeReq(p, pctx)
	if got := betaOf(pctx); !slices.Equal(got, []string{effortoffer.Beta}) {
		t.Fatalf("premise: beta = %v", got)
	}
	if !resend(p, pctx, http.StatusUnprocessableEntity, `{}`) {
		t.Fatal("a 422 to a marked request was not resent")
	}
	if len(betaOf(pctx)) != 0 {
		t.Fatalf("beta after the resend = %v", betaOf(pctx))
	}
}

// Parity with effortoffer.RetryRefused: the flag is set only when the request without the marker
// is accepted. A refusal that the retry shares was not the marker's.
func TestEffortOffer_NoFlagWhenTheRetryFailsToo(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		flag   bool
	}{
		{"retry accepted", http.StatusOK, true},
		{"retry refused too", http.StatusBadRequest, false},
		{"retry overloaded", http.StatusServiceUnavailable, false},
		{"no answer", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := effortPlugin(t, true)
			pctx := effortPctx(effortBody(t, "yes"), "e9", true)
			invokeReq(p, pctx)
			if !resend(p, pctx, http.StatusBadRequest, `{}`) {
				t.Fatal("premise: not resent")
			}
			pctx.StatusCode = tc.status
			p.OnFinish(context.Background(), pctx)
			next := effortPctx(effortBody(t, "yes"), "e9", true)
			invokeReq(p, next)
			if got := !hasMarker(next.Body); got != tc.flag {
				t.Fatalf("thread marked off = %v, want %v", got, tc.flag)
			}
		})
	}
}

// A request with no marker is never resent for one.
func TestEffortOffer_NoResendWithoutAMarker(t *testing.T) {
	p := effortPlugin(t, true)
	pctx := effortPctx(effortBody(t, "no"), "e10", true)
	invokeReq(p, pctx)
	if resend(p, pctx, http.StatusBadRequest, `{}`) {
		t.Fatal("a request with no marker was resent")
	}
}

// effortDeferPlugin is the plugin at ultrahigh (tool deferral on) with the effort offer on.
func effortDeferPlugin(t *testing.T, host string) *ContextGuru {
	t.Helper()
	cfg, err := json.Marshal(map[string]any{"engine": map[string]any{
		"preset":       "ultrahigh",
		"effort_offer": map[string]any{"enabled": true},
		// Pipeline pared down to toolfilter alone: these tests are about deferral and effort
		// offer, not about marker_mode: full (ultrahigh's own offloaders would make HasOffload
		// true and so get this plugin to advertise + inject context_guru_expand, which would
		// then also be resent/deferred and throw off this file's exact body/byte assertions on
		// something neither deferral nor effort offer ever touches). Same fix as deferPlugin's
		// (tooldefer_test.go).
		"pipeline":   []string{"toolfilter"},
		"components": map[string]any{"toolfilter": map[string]any{"defer": "auto", "always_defer": deferAlways}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	p := configured(t, string(cfg))
	if err := p.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
	if p.defer_ == nil || !p.pipe.EffortOffer() {
		t.Fatal("premise: ultrahigh with effort_offer builds no deferral or no effort offer")
	}
	// Deferral probes the model, so seed a verdict for it.
	p.defer_.prober.Seed(tooldefer.ProbeKey{Upstream: "http://" + host, Model: effortModel, Route: "/v1/messages"},
		tooldefer.Pass, time.Now())
	return p
}

// effortDeferBody is deferBody with the effort offer's question and answer, on an effort model.
func effortDeferBody(t *testing.T) []byte {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(deferBody(t), &doc); err != nil {
		t.Fatal(err)
	}
	doc["model"] = effortModel
	doc["thinking"] = map[string]any{"type": "adaptive"}
	doc["messages"] = []map[string]any{
		{"role": "user", "content": "start"},
		{"role": "assistant", "content": []map[string]any{{"type": "text", "text": "Raise the effort? [cg:effort-offer=high]"}}},
		{"role": "user", "content": "yes"},
	}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A request with both a marker and deferred tools. The first refusal sends deferral's original, which
// has neither: one resend, not two, so deferral's stub repair keeps the second round. The marker's
// flag is not set (the cause is unknown), and deferral turns off for the model when the original
// is accepted, as it does without a marker.
func TestEffortOffer_ACombinedResendTakesOutTheMarkerAndDeferral(t *testing.T) {
	p := effortDeferPlugin(t, "h-effort")
	pctx := effortPctx(effortDeferBody(t), "e11", true)
	pctx.Host = "h-effort"
	pctx.Headers.Set("Anthropic-Beta", "claude-code-20250219")
	orig := pctx.Body
	invokeReq(p, pctx)
	if !hasMarker(pctx.Body) || len(deferredTools(pctx.Body)) == 0 {
		t.Fatalf("premise: marker %v, deferred %v", hasMarker(pctx.Body), deferredTools(pctx.Body))
	}
	// The accountant prices the body with neither: no marker, deferral stubbed.
	if billed, unplaced := pctx.BilledBody(pctx.Body); unplaced || hasMarker(billed) {
		t.Fatalf("billed body: marker %v, unplaced %v", hasMarker(billed), unplaced)
	}

	if !resend(p, pctx, http.StatusBadRequest, `{}`) {
		t.Fatal("first 400 was not resent")
	}
	if len(deferredTools(pctx.Body)) != 0 || hasMarker(pctx.Body) || string(pctx.Body) != string(orig) ||
		!slices.Equal(betaOf(pctx), []string{"claude-code-20250219"}) {
		t.Fatalf("after the resend: marker %v, deferred %v, original restored %v, beta %v",
			hasMarker(pctx.Body), deferredTools(pctx.Body), string(pctx.Body) == string(orig), betaOf(pctx))
	}
	if !slices.Equal(pctx.ResendReasons(), []string{effortDeferResendReason}) {
		t.Fatalf("reasons = %v", pctx.ResendReasons())
	}
	// Neither feature answers the same refusal twice, and the next one reaches deferral's stub step.
	if resend(p, pctx, http.StatusBadRequest, `{"error":{"message":"bad"}}`) {
		t.Fatal("a refusal that names no tool was resent")
	}
	pctx.StatusCode = http.StatusOK
	p.OnFinish(context.Background(), pctx)
	if !p.defer_.gate.Broken("", effortModel) {
		t.Fatal("the original went through, but deferral stays on for the model")
	}
	// The cause is unknown: the marker is not flagged.
	next := effortPctx(effortDeferBody(t), "e11", true)
	next.Host = "h-effort"
	invokeReq(p, next)
	if !hasMarker(next.Body) {
		t.Fatal("the thread lost its marker, but the cause of the refusal is unknown")
	}
}

// After a combined resend, a refusal that names a missing tool reaches deferral's stub step.
func TestEffortOffer_ACombinedResendStillAllowsTheStubRepair(t *testing.T) {
	p := effortDeferPlugin(t, "h-effort")
	pctx := effortPctx(effortDeferBody(t), "e12", true)
	pctx.Host = "h-effort"
	invokeReq(p, pctx)
	if !resend(p, pctx, http.StatusBadRequest, `{}`) {
		t.Fatal("premise: the first 400 was not resent")
	}
	missing := `{"type":"error","error":{"type":"invalid_request_error","message":"Tool reference 'mcp__gone__x' not found in available tools"}}`
	if !resend(p, pctx, http.StatusBadRequest, missing) {
		t.Fatal("the missing-tool refusal was not resent with a stub")
	}
	if !strings.Contains(string(pctx.Body), "mcp__gone__x") || hasMarker(pctx.Body) {
		t.Fatal("the resent body must have the stub and no marker")
	}
	if !slices.Equal(pctx.ResendReasons(), []string{effortDeferResendReason, "tool_defer_stub"}) {
		t.Fatalf("reasons = %v", pctx.ResendReasons())
	}
}

// The accountant books a marked request with no sum failure: it prices the body from before the
// marker.
func TestEffortOffer_AccountantPricesTheBodyWithoutTheMarker(t *testing.T) {
	p := effortPlugin(t, true)
	h := accounting.New(accounting.Options{})
	t.Cleanup(func() { _ = h.Close() })
	pipe, err := pipeline.New([]pipeline.Plugin{noReq{p}}, pipeline.WithAccountant(h))
	if err != nil {
		t.Fatal(err)
	}
	pctx := effortPctx(effortBody(t, "yes"), "e13", true)
	if act := pipe.Run(context.Background(), pctx); act.Type != pipeline.Continue {
		t.Fatalf("action = %v", act.Type)
	}
	if !hasMarker(pctx.Body) {
		t.Fatal("premise: no marker")
	}
	pctx.StatusCode = http.StatusOK
	pctx.Extensions.Inference.InputTokens = 3
	pctx.Extensions.Inference.CacheWriteTokens = len(pctx.Body) / 4
	res, ok := h.Compute(pctx)
	if !ok {
		t.Fatal("Compute returned no Result")
	}
	noSumFailure(t, res)
}

// A body another writer changed after the marker is not placed against the ops: no figure.
func TestEffortOffer_ABodyChangedAfterTheMarkerBooksNoFigure(t *testing.T) {
	orig := effortBody(t, "yes")
	marked, run := effortoffer.Place(cgschema.WireAnthropic, agent.Client{}, nil, "s:t", orig)
	if run == nil {
		t.Fatal("premise: no marker")
	}
	billed := effortBilled(run)
	if b, un := billed(marked); string(b) != string(orig) || un {
		t.Fatalf("marked body: %q, unplaced %v", b, un)
	}
	if _, un := billed([]byte(`{"messages":[]}`)); !un {
		t.Fatal("a changed body was placed")
	}
}

// captureLogs routes slog to a JSON buffer for the test, and puts the old default back.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

// effortLines are the "cg.effort_offer" records in the captured log.
func effortLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var rec map[string]any
		if line == "" || json.Unmarshal([]byte(line), &rec) != nil || rec["msg"] != "cg.effort_offer" {
			continue
		}
		out = append(out, rec)
	}
	return out
}

// A marked request writes one line when it finishes: the numbers, the flags, a hash of the thread.
// It holds no text of the conversation and no session id.
func TestEffortOffer_LogLineHasTheFieldsAndNoContent(t *testing.T) {
	buf := captureLogs(t)
	p := effortPlugin(t, true)
	const session = "e14-secret-session-id"
	pctx := effortPctx(effortBody(t, "yes"), session, true)
	invokeReq(p, pctx)
	pctx.StatusCode = http.StatusOK
	pctx.Extensions.Inference.CacheReadTokens, pctx.Extensions.Inference.CacheWriteTokens = 1234, 56
	p.OnFinish(context.Background(), pctx)

	lines := effortLines(t, buf)
	if len(lines) != 1 {
		t.Fatalf("%d cg.effort_offer lines, want 1:\n%s", len(lines), buf.String())
	}
	rec := lines[0]
	want := map[string]any{
		"level": "INFO", "applied": float64(1), "fresh": true, "model": effortModel, "beta_set": true,
		"resent": false, "combined_resend": false, "refused_flagged": false, "final_status": float64(200),
		"cache_read_tokens": float64(1234), "cache_write_tokens": float64(56), "guide_bytes": float64(0),
	}
	for k, v := range want {
		if rec[k] != v {
			t.Errorf("%s = %v (%T), want %v", k, rec[k], rec[k], v)
		}
	}
	for _, k := range []string{"prefix_tokens_kept", "prefix_bytes"} {
		if n, _ := rec[k].(float64); n <= 0 {
			t.Errorf("%s = %v, want > 0", k, rec[k])
		}
	}
	if h, _ := rec["thread_hash"].(string); len(h) != 12 {
		t.Errorf("thread_hash = %q, want 12 hex chars", h)
	}
	// Only these keys: a new field must be a decision, not an accident.
	allowed := []string{"time", "level", "msg", "applied", "fresh", "model", "beta_set", "resent", "combined_resend", "refused_flagged",
		"final_status", "cache_read_tokens", "cache_write_tokens", "prefix_tokens_kept", "prefix_bytes", "thread_hash", "guide_bytes"}
	for k := range rec {
		if !slices.Contains(allowed, k) {
			t.Errorf("unexpected field %q", k)
		}
	}
	for _, secret := range []string{session, "Raise the effort", "cg:effort-offer", "start", `"yes"`, "sk-"} {
		if line := string(mustJSON(t, rec)); strings.Contains(line, secret) {
			t.Errorf("the line holds %q", secret)
		}
	}
	t.Logf("sample line: %s", mustJSON(t, rec))
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// After a refusal the line says so: resent, the flag, no beta, the final status.
func TestEffortOffer_LogLineAfterARefusal(t *testing.T) {
	buf := captureLogs(t)
	p := effortPlugin(t, true)
	pctx := effortPctx(effortBody(t, "yes"), "e15", true)
	invokeReq(p, pctx)
	if !resend(p, pctx, http.StatusBadRequest, `{}`) {
		t.Fatal("premise: not resent")
	}
	pctx.StatusCode = http.StatusOK
	p.OnFinish(context.Background(), pctx)
	lines := effortLines(t, buf)
	if len(lines) != 1 {
		t.Fatalf("%d lines, want 1", len(lines))
	}
	rec := lines[0]
	if rec["resent"] != true || rec["refused_flagged"] != true || rec["beta_set"] != false || rec["final_status"] != float64(200) {
		t.Fatalf("line = %v", rec)
	}
}

// A request with no marker writes no line.
func TestEffortOffer_NoLineWithoutAMarker(t *testing.T) {
	buf := captureLogs(t)
	p := effortPlugin(t, true)
	pctx := effortPctx(effortBody(t, "no"), "e16", true)
	invokeReq(p, pctx)
	pctx.StatusCode = http.StatusOK
	p.OnFinish(context.Background(), pctx)
	if lines := effortLines(t, buf); len(lines) != 0 {
		t.Fatalf("%d lines for a request with no marker", len(lines))
	}
}

// The gate is the library's (config.EffortFlags, #1758): ultrahigh alone does not turn the offer on. It
// is on with ultrahigh AND effort_experiment.enabled, and a value of effort_offer.enabled wins either
// way.
func TestEffortOffer_PresetAndDocumentValue(t *testing.T) {
	for _, c := range []struct {
		name, engine string
		want         bool
	}{
		{"ultrahigh alone", `{"preset":"ultrahigh"}`, false},
		{"ultrahigh and the experiment", `{"preset":"ultrahigh","effort_experiment":{"enabled":true}}`, true},
		{"xhigh and the experiment", `{"preset":"xhigh","effort_experiment":{"enabled":true}}`, false},
		{"default preset", `{}`, false},
		{"ultrahigh and the experiment, document off", `{"preset":"ultrahigh","effort_experiment":{"enabled":true},"effort_offer":{"enabled":false}}`, false},
		{"xhigh, document on", `{"preset":"xhigh","effort_offer":{"enabled":true}}`, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := configured(t, `{`+offline+`},"engine":`+c.engine+`}`)
			if got := p.pipe.EffortOffer(); got != c.want {
				t.Fatalf("EffortOffer() = %v, want %v", got, c.want)
			}
		})
	}
}
