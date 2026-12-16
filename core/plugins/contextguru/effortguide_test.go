package contextguru

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rossoctl/context-guru/dispatch"
	"github.com/rossoctl/context-guru/effortoffer"
	"github.com/rossoctl/context-guru/keepalive"
	"github.com/rossoctl/context-guru/tooldefer"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/pipeline"
)

// The effort experiment (rossoctl/context-guru#1758): with effort_experiment.enabled under ultrahigh,
// apply adds the effort guide block to a main-session Claude Code request and places the effort
// marker. The host (this plugin) adds the beta on every send, resends Without(body) on a refusal and
// settles.

const claudeCodeUA = "claude-cli/2.1.300 (external, cli)"

// guidePlugin is the plugin at ultrahigh, with the experiment flag on or off.
func guidePlugin(t *testing.T, experiment bool) *ContextGuru {
	t.Helper()
	flag := "false"
	if experiment {
		flag = "true"
	}
	p := configured(t, `{`+offline+`},"engine":{"preset":"ultrahigh","effort_experiment":{"enabled":`+flag+`}}}`)
	if err := p.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
	return p
}

// guideBody is effortBody with a system prompt and a declared tool, the shape of a Claude Code request.
func guideBody(t *testing.T, answer string) []byte {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(effortBody(t, answer), &doc); err != nil {
		t.Fatal(err)
	}
	doc["system"] = []map[string]any{{"type": "text", "text": "You are Claude Code."}}
	doc["tools"] = []map[string]any{{"name": "Bash", "description": "Run a command.", "input_schema": map[string]any{"type": "object"}}}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func guidePctx(body []byte, session string, header http.Header) *pipeline.Context {
	pctx := effortPctx(body, session, true)
	for k, v := range header {
		pctx.Headers[k] = v
	}
	return pctx
}

func hasGuide(body []byte) bool { return strings.Contains(string(body), effortoffer.GuideTag) }

func effortRunOf(pctx *pipeline.Context) *effortoffer.Run { return effortRun(pctx) }

// The guide goes to the main session of Claude Code under ultrahigh with the flag on, and nowhere else.
// The marker comes from apply, and the beta is on the request.
func TestEffortGuide_MainClaudeCodeUnderTheExperimentOnly(t *testing.T) {
	cc := http.Header{"User-Agent": {claudeCodeUA}}
	sub := http.Header{"User-Agent": {claudeCodeUA}, "X-Claude-Code-Agent-Id": {"sub1"}}
	for _, c := range []struct {
		name       string
		experiment bool
		header     http.Header
		guide      bool
	}{
		{"claude code main, flag on", true, cc, true},
		{"claude code main, ultrahigh alone", false, cc, false},
		{"claude code subagent, flag on", true, sub, false},
		{"no client signal, flag on", true, nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := guidePlugin(t, c.experiment)
			pctx := guidePctx(guideBody(t, "yes"), "g-"+strings.ReplaceAll(c.name, " ", "-"), c.header)
			invokeReq(p, pctx)
			if got := hasGuide(pctx.Body); got != c.guide {
				t.Fatalf("guide = %v, want %v", got, c.guide)
			}
			// The marker step is on with the flag (a subagent and a request with no client get it too: its
			// answer reads the offer, not the client).
			wantMarker := c.experiment
			if got := hasMarker(pctx.Body); got != wantMarker {
				t.Fatalf("marker = %v, want %v", got, wantMarker)
			}
			if got := hasEffortBeta(pctx.Headers); got != wantMarker {
				t.Fatalf("effort beta = %v, want %v (Anthropic-Beta %v)", got, wantMarker, betaOf(pctx))
			}
			if wantMarker && effortRunOf(pctx) == nil {
				t.Fatal("the marker has no Trace.Effort run on the request")
			}
		})
	}
}

// The guide is the last system block, with no cache mark of its own, and the request's own blocks
// stay as they were.
func TestEffortGuide_IsTheLastSystemBlock(t *testing.T) {
	p := guidePlugin(t, true)
	pctx := guidePctx(guideBody(t, "no"), "g-last", http.Header{"User-Agent": {claudeCodeUA}})
	invokeReq(p, pctx)
	sys := gjson.GetBytes(pctx.Body, "system").Array()
	if len(sys) != 2 || sys[0].Get("text").String() != "You are Claude Code." ||
		!strings.HasPrefix(sys[1].Get("text").String(), effortoffer.GuideTag) || sys[1].Get("cache_control").Exists() {
		t.Fatalf("system = %s", gjson.GetBytes(pctx.Body, "system").Raw)
	}
}

// A guide with no marker (the person has not answered an offer) writes one metadata-only line.
func TestEffortGuide_LogLineHasNoContent(t *testing.T) {
	buf := captureLogs(t)
	p := guidePlugin(t, true)
	pctx := guidePctx(guideBody(t, "no"), "g-log", http.Header{"User-Agent": {claudeCodeUA}})
	invokeReq(p, pctx)
	var rec map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var r map[string]any
		if json.Unmarshal([]byte(line), &r) == nil && r["msg"] == "cg.effort_guide" {
			rec = r
		}
	}
	if rec == nil {
		t.Fatalf("no cg.effort_guide line:\n%s", buf.String())
	}
	if b, _ := rec["bytes"].(float64); b <= 0 || rec["model"] != effortModel {
		t.Fatalf("line = %v", rec)
	}
	for k := range rec {
		if !slices.Contains([]string{"time", "level", "msg", "bytes", "tokens", "model"}, k) {
			t.Errorf("unexpected field %q", k)
		}
	}
	if strings.Contains(buf.String(), "Raise the effort") || strings.Contains(buf.String(), effortoffer.GuideTag) {
		t.Fatal("the line holds text")
	}
}

// A 400 to a request with a guide and a marker: one resend of Without(body), so the guide stays and the
// marker and the beta go. The accepted resend settles the thread: no marker later, the guide stays.
func TestEffortGuide_RefusalResendsWithoutTheMarkerAndSettles(t *testing.T) {
	p := guidePlugin(t, true)
	h := http.Header{"User-Agent": {claudeCodeUA}, "Anthropic-Beta": {"claude-code-20250219"}}
	pctx := guidePctx(guideBody(t, "yes"), "g-refused", h)
	invokeReq(p, pctx)
	if !hasMarker(pctx.Body) || !hasGuide(pctx.Body) {
		t.Fatalf("premise: marker %v, guide %v", hasMarker(pctx.Body), hasGuide(pctx.Body))
	}
	sent := pctx.Body
	if !resend(p, pctx, http.StatusBadRequest, `{}`) {
		t.Fatal("a 400 to a marked request was not resent")
	}
	want, ok := effortRunOf(pctx).Without(sent)
	if !ok || string(pctx.Body) != string(want) {
		t.Fatal("the resend is not Without(the refused body)")
	}
	if hasMarker(pctx.Body) || !hasGuide(pctx.Body) {
		t.Fatalf("after the resend: marker %v, guide %v", hasMarker(pctx.Body), hasGuide(pctx.Body))
	}
	if got := betaOf(pctx); !slices.Equal(got, []string{"claude-code-20250219"}) {
		t.Fatalf("beta after the resend = %v", got)
	}
	if !slices.Equal(pctx.ResendReasons(), []string{effortResendReason}) {
		t.Fatalf("reasons = %v", pctx.ResendReasons())
	}
	pctx.StatusCode = http.StatusOK
	p.OnFinish(context.Background(), pctx)
	next := guidePctx(guideBody(t, "yes"), "g-refused", h)
	invokeReq(p, next)
	if hasMarker(next.Body) || !hasGuide(next.Body) || hasEffortBeta(next.Headers) {
		t.Fatalf("next request: marker %v, guide %v, beta %v", hasMarker(next.Body), hasGuide(next.Body), betaOf(next))
	}
}

// Settle runs once, when the marker-free send is accepted: a refused resend flags nothing.
func TestEffortGuide_SettleFlagsOnlyAnAcceptedResend(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusBadRequest} {
		p := guidePlugin(t, true)
		pctx := guidePctx(guideBody(t, "yes"), "g-settle", http.Header{"User-Agent": {claudeCodeUA}})
		invokeReq(p, pctx)
		run := effortRunOf(pctx)
		if !resend(p, pctx, http.StatusBadRequest, `{}`) {
			t.Fatal("premise: not resent")
		}
		pctx.StatusCode = status
		p.OnFinish(context.Background(), pctx)
		if got := effortoffer.Refused(p.store, run.ThreadKey); got != (status == http.StatusOK) {
			t.Fatalf("status %d: refusal flag = %v", status, got)
		}
	}
}

// The accountant books a request with a guide and a marker with no sum failure. The client body gets the
// guide (apply.AccountantClient), the forwarded body is priced without the marker.
//
// The system prompt is an array of blocks or a plain string: the guide is a new block in the first
// and a suffix of the text in the second, and the envelope reporter must not book either as a change.
func TestEffortGuide_AccountantSumCheckTies(t *testing.T) {
	type tc struct{ answer, system string }
	var cases []tc
	for _, answer := range []string{"no", "yes"} {
		for _, system := range []string{"array", "string"} {
			cases = append(cases, tc{answer, system})
		}
	}
	for _, c := range cases {
		answer := c.answer
		t.Run(c.answer+"/"+c.system, func(t *testing.T) {
			p := guidePlugin(t, true)
			h := accounting.New(accounting.Options{})
			t.Cleanup(func() { _ = h.Close() })
			pipe, err := pipeline.New([]pipeline.Plugin{noReq{p}}, pipeline.WithAccountant(h))
			if err != nil {
				t.Fatal(err)
			}
			body := guideBody(t, answer)
			if c.system == "string" {
				body, _ = sjson.SetBytes(body, "system", "You are Claude Code.")
			}
			pctx := guidePctx(body, "g-acct-"+answer+c.system, http.Header{"User-Agent": {claudeCodeUA}})
			if act := pipe.Run(context.Background(), pctx); act.Type != pipeline.Continue {
				t.Fatalf("action = %v", act.Type)
			}
			if !hasGuide(pctx.Body) || hasMarker(pctx.Body) != (answer == "yes") {
				t.Fatalf("premise: guide %v, marker %v", hasGuide(pctx.Body), hasMarker(pctx.Body))
			}
			pctx.StatusCode = http.StatusOK
			pctx.Extensions.Inference.InputTokens = 3
			pctx.Extensions.Inference.CacheWriteTokens = len(pctx.Body) / 4
			res, ok := h.Compute(pctx)
			if !ok {
				t.Fatal("Compute returned no Result")
			}
			noSumFailure(t, res)
		})
	}
}

// With tool deferral on, a combined resend takes out the marker and deferral together, keeps the guide,
// and still leaves deferral's stub round.
func TestEffortGuide_CombinedResendKeepsTheGuideAndTheStubRound(t *testing.T) {
	cfg, err := json.Marshal(map[string]any{"engine": map[string]any{
		"preset":            "ultrahigh",
		"effort_experiment": map[string]any{"enabled": true},
		"components":        map[string]any{"toolfilter": map[string]any{"defer": "auto", "always_defer": deferAlways}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	p := configured(t, string(cfg))
	if err := p.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
	p.defer_.prober.Seed(tooldefer.ProbeKey{Upstream: "http://h-guide", Model: effortModel, Route: "/v1/messages"}, tooldefer.Pass, time.Now())

	var doc map[string]any
	if err := json.Unmarshal(effortDeferBody(t), &doc); err != nil {
		t.Fatal(err)
	}
	doc["system"] = []map[string]any{{"type": "text", "text": "You are Claude Code."}}
	body, _ := json.Marshal(doc)
	pctx := guidePctx(body, "g-defer", http.Header{"User-Agent": {claudeCodeUA}})
	pctx.Host = "h-guide"
	invokeReq(p, pctx)
	if !hasMarker(pctx.Body) || !hasGuide(pctx.Body) || len(deferredTools(pctx.Body)) == 0 {
		t.Fatalf("premise: marker %v, guide %v, deferred %v", hasMarker(pctx.Body), hasGuide(pctx.Body), deferredTools(pctx.Body))
	}
	if !resend(p, pctx, http.StatusBadRequest, `{}`) {
		t.Fatal("the first 400 was not resent")
	}
	if hasMarker(pctx.Body) || !hasGuide(pctx.Body) || len(deferredTools(pctx.Body)) != 0 {
		t.Fatalf("after the combined resend: marker %v, guide %v, deferred %v",
			hasMarker(pctx.Body), hasGuide(pctx.Body), deferredTools(pctx.Body))
	}
	missing := `{"type":"error","error":{"type":"invalid_request_error","message":"Tool reference 'mcp__gone__x' not found in available tools"}}`
	if !resend(p, pctx, http.StatusBadRequest, missing) {
		t.Fatal("the stub round is gone after the combined resend")
	}
	if !slices.Equal(pctx.ResendReasons(), []string{effortDeferResendReason, "tool_defer_stub"}) || !hasGuide(pctx.Body) {
		t.Fatalf("reasons = %v, guide %v", pctx.ResendReasons(), hasGuide(pctx.Body))
	}
}

// A keep-alive ping of a request that carries the marker sends the beta, whatever happened to the
// request's header lines after OnRequest. The ping goes through the keeper's real dispatch.
func TestEffortGuide_KeepAlivePingCarriesTheBeta(t *testing.T) {
	var mu sync.Mutex
	var betas []string
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, 1<<20)
		n, _ := r.Body.Read(b)
		mu.Lock()
		betas = append(betas, r.Header.Get("Anthropic-Beta"))
		bodies = append(bodies, string(b[:n]))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"usage":{"input_tokens":1,"cache_read_input_tokens":48000,"output_tokens":1}}`))
	}))
	defer srv.Close()
	host := stripScheme(srv.URL)

	p := guidePlugin(t, true)
	d := newCortexDispatcher(newPingClient(true))
	now := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	k := keepalive.New(keepalive.Options{Dispatcher: d, Now: func() time.Time { return now }, Go: func(f func()) { f() }})
	t.Cleanup(k.Shutdown)
	pol := keepalive.Policy{KeepAlive: true, Idle: 280 * time.Second, MaxPings: 2, MaxUSDPerPing: 0.25, MinPrefixTokens: 20000}

	for i := 0; i < 2; i++ { // a session's first request is never held
		pctx := guidePctx(guideBody(t, "yes"), "g-ping", http.Header{
			"User-Agent": {claudeCodeUA}, "Authorization": {"Bearer caller"}, "Anthropic-Version": {"2023-06-01"},
			"Anthropic-Beta": {"claude-code-20250219"}})
		pctx.Scheme, pctx.Host, pctx.StartedAt, pctx.StatusCode = "http", host, now, http.StatusOK
		pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: effortModel, InputTokens: 3, CacheReadTokens: 48_000,
			OutputTokens: 120, PresentKinds: 1 | 2 | 4 | 8, AgentRole: pipeline.AgentRoleMain}
		invokeReq(p, pctx)
		if !hasMarker(pctx.Body) {
			t.Fatal("premise: no marker")
		}
		// A later change of the header lines (another plugin, a rewrite) must not decide the ping's beta.
		pctx.Headers.Set("Anthropic-Beta", "claude-code-20250219")
		hdr := pctx.Headers
		r, ok := recordFor(pctx, "g-ping", pol, func() dispatch.Ref { return d.hold("http", host, hdr) }, logEmitter{})
		if !ok {
			t.Fatal("recordFor refused a main-thread request")
		}
		k.Record(r)
	}
	now = now.Add(281 * time.Second)
	if n := k.Sweep(now); n != 1 {
		t.Fatalf("sweep sent %d pings, want 1", n)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(betas) != 1 || !strings.Contains(betas[0], effortoffer.Beta) || !strings.Contains(betas[0], "claude-code-20250219") {
		t.Fatalf("ping Anthropic-Beta = %q, want the client's own value and %s", betas, effortoffer.Beta)
	}
	if !strings.Contains(bodies[0], `"output_config":{"effort"`) {
		t.Fatalf("premise: the ping body has no marker: %s", bodies[0])
	}
}

// After a resend the body has no marker, so the ping sends the client's own beta only.
func TestEffortGuide_PingAfterAResendHasNoEffortBeta(t *testing.T) {
	p := guidePlugin(t, true)
	pctx := guidePctx(guideBody(t, "yes"), "g-ping2", http.Header{"User-Agent": {claudeCodeUA}, "Anthropic-Beta": {"claude-code-20250219"}})
	invokeReq(p, pctx)
	if !hasEffortBeta(pingHeader(pctx)) {
		t.Fatal("a request with a marker has a ping header with no effort beta")
	}
	if !resend(p, pctx, http.StatusBadRequest, `{}`) {
		t.Fatal("premise: not resent")
	}
	if hasEffortBeta(pingHeader(pctx)) {
		t.Fatal("the marker-free body gets the effort beta in a ping")
	}
}
