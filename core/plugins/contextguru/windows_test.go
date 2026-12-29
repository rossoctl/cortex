package contextguru

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/cost/pricing"
	"github.com/rossoctl/cortex/core/pipeline"

	cgcomponents "github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/models"
	"github.com/rossoctl/context-guru/models/litellm"
	cgstore "github.com/rossoctl/context-guru/store"
)

// offline keeps the LiteLLM map out of these tests: no network, so every answer comes from the
// operator table or the built-in one.
const offline = `"context_window": {"model_info": "off"`

func modelPctx(model string) *pipeline.Context {
	p := inferencePctx("/v1/messages", []byte(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`))
	p.Extensions.Inference = &pipeline.InferenceExtension{Model: model}
	return p
}

func TestWindowFor_OperatorTableIsExact(t *testing.T) {
	p := configured(t, `{`+offline+`, "windows": {"AWS/Claude-Sonnet-5": 1000000}}}`)
	w, exact := p.windowFor(context.Background(), modelPctx("aws/claude-sonnet-5"))
	if w != 1_000_000 || !exact {
		t.Fatalf("operator table: got window=%d exact=%v, want 1000000 exact", w, exact)
	}
}

// The built-in table is the engine's last resort and is never exact, so a fraction trigger must
// still decline on it. This is the case every request was in before the plugin passed a window.
func TestWindowFor_BuiltInTableIsNotExact(t *testing.T) {
	p := configured(t, `{`+offline+`}}`)
	w, exact := p.windowFor(context.Background(), modelPctx("claude-sonnet-5"))
	if w <= 0 || exact {
		t.Fatalf("built-in table: got window=%d exact=%v, want a window that is not exact", w, exact)
	}
}

func TestWindowFor_NoModelNoWindow(t *testing.T) {
	p := configured(t, `{`+offline+`}}`)
	if w, exact := p.windowFor(context.Background(), inferencePctx("/v1/messages", nil)); w != 0 || exact {
		t.Fatalf("no inference parse: got window=%d exact=%v, want none", w, exact)
	}
}

// billedFor runs one request and its finish through the plugin, on one pctx as the pipeline does,
// and returns what the engine's store holds afterwards: the session figure and the thread figure.
// The request's usage is finishedPctx's, with status and role as given.
func billedFor(t *testing.T, status int, role pipeline.AgentRole, cacheWrite int) (session, thread string, ok bool) {
	t.Helper()
	p := configured(t, `{`+offline+`}}`)
	pctx := modelPctx("claude-sonnet-5")
	invokeReq(p, pctx)
	th := pipeline.GetState[cgThread](pctx, cgThreadStateKey)
	if th == nil {
		t.Fatal("OnRequest did not record the engine's session and thread")
	}
	fin := finishedPctx(status, role)
	pctx.StatusCode, pctx.Headers, pctx.StartedAt = fin.StatusCode, fin.Headers, fin.StartedAt
	pctx.Extensions.Inference = fin.Extensions.Inference
	pctx.Extensions.Inference.CacheWriteTokens = cacheWrite
	p.OnFinish(context.Background(), pctx)
	s, sok := p.store.Get(cgstore.BilledPrefix + th.session)
	tb, tok := p.store.Get(cgstore.BilledThreadPrefix + th.session) // the primary thread's key is the session
	if sok != tok {
		t.Fatalf("session figure present=%v but thread figure present=%v: lifecycle.Finish writes both", sok, tok)
	}
	return string(s), string(tb), sok
}

// The next request's Ctx.PrevBilledInputThread is read from the thread key, so the size trigger
// can compare the thread's fill against the window (#2130: without it the summarizer never
// fires). Billed input is fresh + cache read + cache write.
func TestOnFinish_RecordsBilledInput(t *testing.T) {
	session, thread, ok := billedFor(t, 200, pipeline.AgentRoleMain, 1_000)
	if !ok || session != "49003" || thread != "49003" {
		t.Fatalf("billed input: session %q, thread %q (present=%v), want 49003 for both", session, thread, ok)
	}
}

// A failed request has no usage worth keeping, so the previous turn's figure stays.
func TestOnFinish_SkipsAFailedRequest(t *testing.T) {
	if session, _, ok := billedFor(t, 500, pipeline.AgentRoleMain, 0); ok {
		t.Errorf("failed request: recorded billed input %q, want nothing", session)
	}
}

// bigRatioBody is an Anthropic request with a text message large enough that the accountant
// prices an in-range request ratio from the usage below (billed 1803 tokens over ~5 KB of text).
func bigRatioBody() []byte {
	msg := strings.Repeat("lorem ipsum dolor sit amet ", 200)
	return []byte(`{"model":"claude-sonnet-5","max_tokens":10,"messages":[{"role":"user","content":[{"type":"text","text":"` +
		msg + `","cache_control":{"type":"ephemeral"}}]}]}`)
}

// TestFinishEngine_RecordsRequestRatio: finishEngine takes the request ratio the accountant priced
// this turn with (accounting.RequestRatioOf) to lifecycle.Fin.RatioTokens/RatioBytes, which the
// engine keeps for the thread's next turn under RatioThreadPrefix (cortex#2280 item 5). This runs
// the real accountant on the same pctx, the way the response phase does before OnFinish.
func TestFinishEngine_RecordsRequestRatio(t *testing.T) {
	p := configured(t, `{`+offline+`}}`)
	pctx := inferencePctx("/v1/messages", bigRatioBody())
	pctx.Host = "api.anthropic.com"
	invokeReq(p, pctx)
	th := pipeline.GetState[cgThread](pctx, cgThreadStateKey)
	if th == nil {
		t.Fatal("OnRequest did not record the engine's session and thread")
	}

	// Price the request with a real accountant on the same pctx, so its pending handle carries the
	// request ratio finishEngine reads (RequestRatioOf).
	h := accounting.New(accounting.Options{})
	t.Cleanup(func() { _ = h.Close() })
	acc, err := pipeline.New(nil, pipeline.WithAccountant(h))
	if err != nil {
		t.Fatal(err)
	}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "claude-sonnet-5", InputTokens: 3, CacheWriteTokens: 1800}
	if act := acc.Run(context.Background(), pctx); act.Type != pipeline.Continue {
		t.Fatalf("accountant pipeline action = %v", act.Type)
	}
	pctx.StatusCode = 200
	if _, ok := h.Compute(pctx); !ok {
		t.Fatal("precondition: the accountant should price this request")
	}
	ratio, ok := accounting.RequestRatioOf(pctx)
	if !ok {
		t.Fatal("precondition: the priced request should have a ratio in range")
	}

	p.OnFinish(context.Background(), pctx)
	want := strconv.Itoa(ratio.Tokens) + ":" + strconv.Itoa(ratio.Bytes)
	if got, present := p.store.Get(cgstore.RatioThreadPrefix + th.session); !present || string(got) != want {
		t.Fatalf("stored ratio = %q (present=%v), want %q from the accountant's RequestRatioOf", got, present, want)
	}
}

// TestFinishEngine_NoRatioWhenHostHasNone: a request the accountant priced no ratio for (here, none
// ran at all) records none, so the thread keeps its last ratio rather than overwriting it with 0.
func TestFinishEngine_NoRatioWhenHostHasNone(t *testing.T) {
	p := configured(t, `{`+offline+`}}`)
	pctx := modelPctx("claude-sonnet-5")
	invokeReq(p, pctx)
	th := pipeline.GetState[cgThread](pctx, cgThreadStateKey)
	if th == nil {
		t.Fatal("OnRequest did not record the engine's session and thread")
	}
	// No accountant ran on this pctx, so RequestRatioOf reports none.
	fin := finishedPctx(200, pipeline.AgentRoleMain)
	pctx.StatusCode, pctx.Headers, pctx.StartedAt = fin.StatusCode, fin.Headers, fin.StartedAt
	pctx.Extensions.Inference = fin.Extensions.Inference
	p.OnFinish(context.Background(), pctx)
	if _, ok := p.store.Get(cgstore.RatioThreadPrefix + th.session); ok {
		t.Fatal("recorded a ratio with no host ratio; want none kept for the thread")
	}
}

// TestFinishEngine_WiresTouchOntoFinTouch is context-guru#1811: Cortex used to call
// p.keeper.Record on its own, after lifecycle.Finish returned, leaving Fin.Touch unset and making
// Fin.Check() log a false "Touch unset" WARN even though the request did reach the keep-alive.
// finishEngine now passes touch as Fin.Touch, so Finish itself runs it (first, before Ledger and
// the rest) whenever it runs on this request (cgThread is set).
func TestFinishEngine_WiresTouchOntoFinTouch(t *testing.T) {
	p := configured(t, `{`+offline+`}}`)
	pctx := modelPctx("claude-sonnet-5")
	invokeReq(p, pctx)
	if th := pipeline.GetState[cgThread](pctx, cgThreadStateKey); th == nil {
		t.Fatal("OnRequest did not record the engine's session and thread")
	}
	pctx.StatusCode = 200

	ran := false
	p.finishEngine(pctx, func() { ran = true })
	if !ran {
		t.Fatal("finishEngine did not run touch; want it wired onto lifecycle.Fin.Touch and run by Finish")
	}
}

// TestFinishEngine_TouchRunsDirectlyWhenTheEngineDidNotRun is the other half of
// context-guru#1811's fix: a request the engine did not run on (no cgThread) still must reach the
// keep-alive, the same as before this fix moved that call onto Fin.Touch. finishEngine never calls
// lifecycle.Finish here ("nothing to finish"), so it must call touch itself.
func TestFinishEngine_TouchRunsDirectlyWhenTheEngineDidNotRun(t *testing.T) {
	p := configured(t, `{`+offline+`}}`)
	pctx := modelPctx("claude-sonnet-5") // no invokeReq: no cgThread state set

	ran := false
	p.finishEngine(pctx, func() { ran = true })
	if !ran {
		t.Fatal("finishEngine did not run touch for a request the engine did not run on")
	}
}

// modeGrabber calls componentsModeFor inside OnRequest, as OnRequest and finishEngine do, and
// keeps the result, so a test can read the mode the pipeline stamped on dispatch — a policy
// invokeReq's bypass of SetCurrentPlugin cannot set.
type modeGrabber struct{ out cgcomponents.Mode }

func (g *modeGrabber) Name() string { return "context-guru" }
func (g *modeGrabber) Capabilities() pipeline.PluginCapabilities {
	return pipeline.PluginCapabilities{}
}
func (g *modeGrabber) OnRequest(_ context.Context, pctx *pipeline.Context) pipeline.Action {
	g.out = componentsModeFor(pctx)
	return pipeline.Action{Type: pipeline.Continue}
}
func (g *modeGrabber) OnResponse(context.Context, *pipeline.Context) pipeline.Action {
	return pipeline.Action{Type: pipeline.Continue}
}

// TestComponentsModeFor maps the pipeline's error policy to context-guru's operating mode: observe
// to ModeObserve, every other policy to the zero value (which the library reads as ModeSync). It is
// the helper both the apply.Opts (OnRequest) and the lifecycle.Fin (finishEngine) literals use
// (cortex#2280 item 6).
func TestComponentsModeFor(t *testing.T) {
	for _, tc := range []struct {
		name   string
		policy pipeline.ErrorPolicy
		want   cgcomponents.Mode
	}{
		{"observe", pipeline.ErrorPolicyObserve, cgcomponents.ModeObserve},
		{"enforce", pipeline.ErrorPolicyEnforce, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			grab := &modeGrabber{}
			pl, err := pipeline.New([]pipeline.Plugin{grab}, pipeline.WithPolicies(tc.policy))
			if err != nil {
				t.Fatal(err)
			}
			if act := pl.Run(context.Background(), inferencePctx("/v1/messages", nil)); act.Type != pipeline.Continue {
				t.Fatalf("action = %v", act.Type)
			}
			if grab.out != tc.want {
				t.Errorf("componentsModeFor under %v = %q, want %q", tc.policy, grab.out, tc.want)
			}
		})
	}
}

// TestFinishEngine_ModeSurvivesIntoOnFinish: OnFinish dispatches with no policy of its own
// (pipeline.Pipeline.dispatchFinish does not set pctx's currentPolicy), so pctx.Observing() is
// always false by the time finishEngine would run. componentsModeFor(pctx), called fresh there,
// would silently report ModeSync even for a request OnRequest actually ran under on_error:
// observe. OnRequest must stash what it saw (cgModeStateKey) for finishEngine to read back
// instead (cortex#2280 item 6, must-fix review). This runs the real plugin's OnRequest through
// RunFinish, the way the production pipeline does, and checks what survives to be read in
// OnFinish's own context — not componentsModeFor(pctx) called again there, which this test would
// not catch going wrong.
func TestFinishEngine_ModeSurvivesIntoOnFinish(t *testing.T) {
	for _, tc := range []struct {
		name   string
		policy pipeline.ErrorPolicy
		want   cgcomponents.Mode
	}{
		{"observe", pipeline.ErrorPolicyObserve, cgcomponents.ModeObserve},
		{"enforce", pipeline.ErrorPolicyEnforce, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := configured(t, `{`+offline+`}}`)
			pl, err := pipeline.New([]pipeline.Plugin{p}, pipeline.WithPolicies(tc.policy))
			if err != nil {
				t.Fatal(err)
			}
			pctx := modelPctx("claude-sonnet-5")
			if act := pl.Run(context.Background(), pctx); act.Type != pipeline.Continue {
				t.Fatalf("request pass action = %v", act.Type)
			}
			// By the time RunFinish dispatches OnFinish, pctx.Observing() is already false
			// regardless of tc.policy (see the doc comment above): what finishEngine must use is
			// what cgModeStateKey already holds from OnRequest, not a fresh read of pctx here.
			pl.RunFinish(context.Background(), pctx, pipeline.Outcome{FinalAction: pipeline.OutcomeAllow, StatusCode: 200})
			// Confirms the premise: by now pctx.Observing() is false even under tc.policy ==
			// observe, so a finishEngine that called componentsModeFor(pctx) fresh here — instead
			// of reading cgModeStateKey back — would always get "" (ModeSync), regardless of
			// tc.policy. If this assertion ever starts failing (the pipeline begins setting a
			// policy around OnFinish after all), the fix in finishEngine becomes unnecessary but
			// still harmless; it would not make this test wrong.
			if pctx.Observing() {
				t.Fatalf("pctx.Observing() = true after RunFinish under %v; the no-policy-in-OnFinish premise this fix relies on no longer holds", tc.policy)
			}
			m := pipeline.GetState[cgMode](pctx, cgModeStateKey)
			if m == nil {
				t.Fatal("OnRequest did not stash cgMode for OnFinish to read back")
			}
			if m.mode != tc.want {
				t.Errorf("stashed mode under %v = %q, want %q", tc.policy, m.mode, tc.want)
			}
		})
	}
}

func hasLiteLLM(r models.Resolver) bool {
	chain, ok := r.(models.Chain)
	if !ok {
		return false
	}
	for _, c := range chain {
		if _, ok := c.(*litellm.LiteLLM); ok {
			return true
		}
	}
	return false
}

// The LiteLLM map is fetched from the public internet, so it is the default only on a local
// install; a pod does not reach out unless its config says so. An explicit model_info always
// wins, and so does a model_info_url: an operator who pointed the plugin at a map asked for it.
func TestBuildWindows_ModelInfoDefaultFollowsLocalInstall(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cfg   windowsConfig
		local bool
		want  bool
	}{
		{"local default", windowsConfig{}, true, true},
		{"cluster default", windowsConfig{}, false, false},
		{"cluster explicit litellm", windowsConfig{ModelInfo: "litellm"}, false, true},
		{"cluster explicit url", windowsConfig{ModelInfoURL: "https://maps.example/model_prices.json"}, false, true},
		{"local explicit off", windowsConfig{ModelInfo: "off"}, true, false},
		{"local explicit OFF", windowsConfig{ModelInfo: " OFF "}, true, false},
	} {
		if got := hasLiteLLM(buildWindows(tc.cfg, tc.local)); got != tc.want {
			t.Errorf("%s: LiteLLM in chain = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The plugin's own default follows what BuildWithDeps told it.
func TestPlugin_ModelInfoDefaultFollowsLocalInstall(t *testing.T) {
	for _, local := range []bool{true, false} {
		p := New()
		p.SetLocalInstall(local)
		if err := p.Configure([]byte(`{}`)); err != nil {
			t.Fatal(err)
		}
		if got := hasLiteLLM(p.windows); got != local {
			t.Errorf("local=%v: LiteLLM in chain = %v, want %v", local, got, local)
		}
	}
}

// resolverPricer.Price must carry the resolver's own configured currency (CurrencyFor), not the
// models.Price zero value, which modelinfo.Price.Unit() reads as USD. Before this fix, every call
// priced through the engine's own Pricer (acct.ops[].call.cost, call.cost) was labelled "usd" even
// on a credits-billed endpoint, while the detached ledger (CallUSDCurrency, which does read the
// resolver's currency) correctly said "credits" -- CodeRabbit review on PR #2617.
func TestResolverPricer_PriceKeepsTheConfiguredCurrency(t *testing.T) {
	boolPtr := func(b bool) *bool { return &b }
	tbl, err := pricing.Build(&pricing.Config{
		Bundled: boolPtr(false),
		Endpoints: []pricing.EndpointConfig{{
			Hosts: []string{"api.us-east.bob.ibm.com"},
			Unit:  "credits",
			Models: map[string]pricing.ModelConfig{
				"premium-ide": {TierRates: pricing.TierRates{InputCostPerMillion: 2}},
			},
		}},
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	price, ok := resolverPricer{res: tbl, endpoint: "api.us-east.bob.ibm.com"}.Price(context.Background(), "premium-ide")
	if !ok {
		t.Fatal("Price: no price for a configured model")
	}
	if price.Currency != "credits" {
		t.Errorf("price.Currency = %q, want credits", price.Currency)
	}
}
