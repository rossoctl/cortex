package contextguru

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/cheapmodel"
	cgcomponents "github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/dispatch"
	cgstore "github.com/rossoctl/context-guru/store"
	"github.com/rossoctl/context-guru/thread"
	"github.com/rossoctl/cortex/core/pipeline"
)

// agentTools is a tools array as an agent's turn declares it.
const agentTools = `"tools":[{"name":"Read","description":"read a file","input_schema":{"type":"object"}}]`

// anthropicPctx is a Claude Code style request to host, with a credential.
func anthropicPctx(host string, role pipeline.AgentRole) *pipeline.Context {
	// An agent's turn declares tools; stashSent stashes only such a request.
	p := inferencePctx("/v1/messages", []byte(`{"model":"claude-sonnet-5",`+agentTools+`,"messages":[{"role":"user","content":"hi"}]}`))
	p.Host = host
	p.Headers = http.Header{"X-Api-Key": {"sk-caller"}}
	p.Extensions.Inference = &pipeline.InferenceExtension{Model: "claude-sonnet-5", AgentRole: role}
	return p
}

// An Anthropic request gets an incoming model. Without one, every model.source: incoming
// component has none on Claude Code traffic.
func TestAnthropicRequestGetsIncomingModel(t *testing.T) {
	p := configured(t, `{`+offline+`}}`)
	spec := p.modelsFor(anthropicPctx("gw", pipeline.AgentRoleMain), bschemas.Anthropic, "")
	if _, ok := spec.Incoming.(cheapmodel.Anthropic); !ok {
		t.Fatalf("Incoming = %#v, want cheapmodel.Anthropic", spec.Incoming)
	}
}

func TestAnthropicRequestWithoutCredentialGetsNoModel(t *testing.T) {
	p := configured(t, `{`+offline+`}}`)
	pctx := anthropicPctx("gw", pipeline.AgentRoleMain)
	pctx.Headers = http.Header{}
	if spec := p.modelsFor(pctx, bschemas.Anthropic, ""); spec.Incoming != nil {
		t.Fatalf("Incoming = %#v, want nil without a credential", spec.Incoming)
	}
}

// The Responses API has no incoming model: llmclient speaks chat completions only.
func TestResponsesRequestGetsNoIncomingModel(t *testing.T) {
	p := configured(t, `{`+offline+`}}`)
	pctx := inferencePctx("/v1/responses", []byte(`{"model":"gpt-5.6","input":"hi"}`))
	if spec := p.modelsFor(pctx, bschemas.OpenAI, "responses"); spec.Incoming != nil {
		t.Fatalf("Incoming = %#v, want nil on the Responses API", spec.Incoming)
	}
}

// One hold per credential, reused across requests, released once idle past the TTL. The
// summarizer's call is detached, so the hold must outlive the request that made it. The dedup and
// the idle-TTL expiry live in the dispatcher's table (dispatchhost.HeldTable) now, so a
// reused hold refreshes its last-use and the periodic sweep (held.Sweep) is what releases an
// idle one -- not a sweep-all on every hold, as the old hand-rolled map did.
func TestCredHoldsReuseAndExpire(t *testing.T) {
	d := newCortexDispatcher(newPingClient(false))
	now := time.Unix(1_700_000_000, 0)
	d.now = func() time.Time { return now }
	h := newCredHolds(d)
	pctx := anthropicPctx("gw", pipeline.AgentRoleMain)
	a := h.hold(pctx)
	now = now.Add(time.Minute)
	if b := h.hold(pctx); b != a {
		t.Fatalf("second hold = %q, want reuse of %q", b, a)
	}
	other := anthropicPctx("gw", pipeline.AgentRoleMain)
	other.Headers.Set("X-Api-Key", "sk-other")
	if c := h.hold(other); c == a {
		t.Fatal("a different credential reused the first hold")
	}
	// a was last used at now-1m; once the clock passes its TTL the sweep releases it.
	now = now.Add(incomingHoldTTL + 2*time.Minute)
	d.held.Sweep(now)
	if isHeld(d, a) {
		t.Fatal("hold idle past the TTL was not released by the sweep")
	}
	h.releaseAll()
	if n := d.held.Len(); n != 0 {
		t.Fatalf("releaseAll left %d holds", n)
	}
}

// Shutdown releases every incoming-model hold: on a hot-reload this instance is the old one.
func TestShutdownReleasesIncomingHolds(t *testing.T) {
	p := configured(t, `{`+offline+`}}`)
	if _, ok := p.anthropicIncoming(anthropicPctx("gw", pipeline.AgentRoleMain)); !ok {
		t.Fatal("no incoming model")
	}
	if n := p.holds.d.held.Len(); n != 1 {
		t.Fatalf("held = %d, want 1", n)
	}
	if err := p.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := p.holds.d.held.Len(); n != 0 {
		t.Fatalf("Shutdown left %d holds", n)
	}
}

// A Do on an incoming ref counts as use (item 2 of cortex#2245 part 2): a detached call that keeps
// calling Do past incomingHoldTTL since the hold that took the credential must not lose it to the
// sweep. Before the shared table, only the hold refreshed the TTL.
func TestDoRefreshesTheIncomingHold(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	d := newCortexDispatcher(newPingClient(false))
	now := time.Unix(1_700_000_000, 0)
	d.now = func() time.Time { return now }
	pctx := anthropicPctx(stripScheme(srv.URL), pipeline.AgentRoleMain)
	pctx.Scheme = "http"
	ref := newCredHolds(d).hold(pctx)

	now = now.Add(incomingHoldTTL - time.Minute)
	if _, err := d.Do(context.Background(), dispatch.Request{Ref: ref, Method: http.MethodPost,
		Path: "/v1/messages", Body: []byte("{}")}); err != nil {
		t.Fatalf("Do inside the TTL: %v", err)
	}
	now = now.Add(2 * time.Minute) // past the TTL since the hold, inside it since the Do
	d.held.Sweep(now)
	if !isHeld(d, ref) {
		t.Fatal("the sweep released a ref a Do used inside the TTL: Do did not refresh the hold")
	}
}

// Without startSweep, an expired hold was released only by a later call to hold() (the
// review finding: on a quiet installation with no later request, it was never released at
// all). startSweep's first pass runs immediately, so an already-expired hold is released
// without any request arriving.
func TestStartSweepReleasesAlreadyExpiredHoldWithNoRequest(t *testing.T) {
	d := newCortexDispatcher(newPingClient(false))
	h := newCredHolds(d)
	pctx := anthropicPctx("gw", pipeline.AgentRoleMain)
	past := time.Now().Add(-incomingHoldTTL - time.Minute)
	d.now = func() time.Time { return past }
	ref := h.hold(pctx)
	if !isHeld(d, ref) {
		t.Fatal("hold not recorded")
	}
	// The hold was taken in the past; from now on it is idle past its TTL.
	d.now = time.Now

	// startSweep's first pass runs synchronously, before it returns, so the hold is already
	// gone with no wait and no request having arrived.
	h.startSweep()
	defer h.stopSweep()

	if isHeld(d, ref) {
		t.Fatal("startSweep did not release the already-expired hold on the dispatcher, with no request")
	}
}

// stopSweep on a credHolds that never had startSweep called (Init did not run, as a test-built
// instance from newCredHolds directly, or from Configure without Init) must not block or panic.
func TestStopSweepWithoutStartIsANoop(t *testing.T) {
	h := newCredHolds(newCortexDispatcher(newPingClient(false)))
	h.stopSweep()
}

// Init starts the sweep, and Shutdown stops it and waits for it to exit before releasing every
// hold — so the sweep goroutine cannot race Shutdown's own release of the same hold.
func TestInitStartsAndShutdownStopsTheHoldSweep(t *testing.T) {
	p := configured(t, `{`+offline+`}}`)
	if err := p.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p.holds.sweepStop == nil {
		t.Fatal("Init did not start the hold sweep")
	}
	if err := p.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Shutdown's stopSweep blocks on sweepDone, so by the time it returns the goroutine has
	// already exited; a second close would panic if it had not.
	select {
	case <-p.holds.sweepDone:
	default:
		t.Fatal("sweep goroutine did not exit by the time Shutdown returned")
	}
}

func TestSentStashReplacesAndDropsOversizedBodies(t *testing.T) {
	s := newSentStash()
	s.Put("k", bschemas.Anthropic, []byte("pre"), []byte("sent-1"))
	s.Put("k", bschemas.Anthropic, []byte("pre"), []byte("sent-2"))
	if got := string(s.Get("k")); got != "sent-2" {
		t.Fatalf("get = %q, want the latest body", got)
	}
	// An oversized body must not leave the older one behind: Ask would answer about a
	// transcript missing everything since.
	s.Put("k", bschemas.Anthropic, nil, make([]byte, maxStashBody+1))
	if got := s.Get("k"); got != nil {
		t.Fatalf("get after oversized put = %d bytes, want nothing", len(got))
	}
}

// OnFinish stashes a successful main-agent request in stash: the forwarded body for Ask, the
// received one for CoversSpan. A successful subagent request stashes the same pair in
// subagentStash instead (cortex#2289), so the sweep's ping-time question finds a prefix on a
// subagent thread too, without letting subagent churn evict the main thread's own entry out of
// stash. A failed request stashes nothing, in either store.
func TestOnFinishStashesOnlySuccessfulMainRequests(t *testing.T) {
	for name, tc := range map[string]struct {
		role     pipeline.AgentRole
		status   int
		wantMain bool
		wantSub  bool
	}{
		"main 200":     {pipeline.AgentRoleMain, 200, true, false},
		"subagent 200": {pipeline.AgentRoleSubagent, 200, false, true},
		"main 500":     {pipeline.AgentRoleMain, 500, false, false},
	} {
		p := configured(t, `{`+offline+`}}`)
		pctx := anthropicPctx("gw", tc.role)
		invokeReq(p, pctx)
		pctx.StatusCode = tc.status
		p.OnFinish(context.Background(), pctx)
		if got := p.stash.Get(engineKey(pctx)) != nil; got != tc.wantMain {
			t.Errorf("%s: stashed in stash=%v, want %v", name, got, tc.wantMain)
		}
		if got := p.subagentStash.Get(engineKey(pctx)) != nil; got != tc.wantSub {
			t.Errorf("%s: stashed in subagentStash=%v, want %v", name, got, tc.wantSub)
		}
	}
}

// A main-agent request that declares no tools at all is still stashed when it is on the primary
// thread (review finding): main stashed every successful main-agent turn regardless of tools, and
// an Anthropic client that never declares a tool (a plain chat app through Cortex) must still get
// a prefix ask, or its summary is never produced. The non-primary rule (a session's tool-less side
// calls, on their own p: thread) is unaffected: see TestStashIsKeyedByThread.
func TestOnFinishStashesAToolLessPrimaryThread(t *testing.T) {
	p := configured(t, `{`+offline+`}}`)
	pctx := inferencePctx("/v1/messages", []byte(`{"model":"claude-sonnet-5","messages":[{"role":"user","content":"hi"}]}`))
	pctx.Host = "gw"
	pctx.Headers = http.Header{"X-Api-Key": {"sk-caller"}}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "claude-sonnet-5", AgentRole: pipeline.AgentRoleMain}
	invokeReq(p, pctx)
	if th, _ := requestThread(pctx); th.ID != thread.Primary {
		t.Fatalf("setup: thread %q, want the primary thread", th.ID)
	}
	pctx.StatusCode = 200
	p.OnFinish(context.Background(), pctx)
	if p.stash.Get(engineKey(pctx)) == nil {
		t.Fatal("a tool-less primary-thread request was not stashed")
	}
}

// The body OnRequest snapshots for stashSent is kept on the REQUEST's own pctx
// (pipeline.SetState), not in a map keyed by session id. Two requests that share one session id
// — Claude Code sends one-shot calls (title, permission monitor) under the main turn's session —
// can overlap in flight: a one-shot request B starts, then the main turn A starts before B
// finishes. A session-keyed map let A's Store overwrite B's entry, so B's own OnFinish paired
// A's received body with B's forwarded body (review finding: silent context loss once the
// summarizer's prefix ask sent the mismatched pair). Keying on pctx instead makes each
// request's own pair exact by construction, whatever else is in flight on the same session.
func TestStashedBodyIsNotMixedUpBetweenOverlappingRequestsOnOneSession(t *testing.T) {
	p := configured(t, `{`+offline+`}}`)
	pctxA := anthropicPctx("gw", pipeline.AgentRoleMain)
	pctxA.Body = []byte(`{"model":"claude-sonnet-5",` + agentTools + `,"messages":[{"role":"user","content":"A-received"}]}`)
	pctxB := anthropicPctx("gw", pipeline.AgentRoleMain)
	pctxB.Body = []byte(`{"model":"claude-sonnet-5",` + agentTools + `,"messages":[{"role":"user","content":"B-received"}]}`)

	// B (the one-shot) starts first; A (the main turn) starts on the same session id before B
	// finishes. With the old session-keyed map, A's Store here would overwrite B's entry.
	invokeReq(p, pctxB)
	invokeReq(p, pctxA)

	// B finishes first, successfully.
	pctxB.StatusCode = 200
	p.OnFinish(context.Background(), pctxB)

	key := engineKey(pctxB)
	if key == "" {
		t.Fatal("no engine session key for B")
	}
	if got := p.stash.Get(key); !bytes.Equal(got, pctxB.Body) {
		t.Errorf("stashed forwarded = %s, want B's own forwarded body", got)
	}
	// The preBody is private to bodystash (it backs CoversSpan's normalization, not a public
	// read), so check the pairing through CoversSpan: it must agree with B's own received body's
	// span hash, not A's. If stashSent had paired A's received body with B's forwarded body
	// (the bug this test guards against), this would invert.
	normA := apply.NormalizeMessages(bschemas.Anthropic, pctxA.Body)
	normB := apply.NormalizeMessages(bschemas.Anthropic, pctxB.Body)
	hashA := cgcomponents.SpanHash(normA[:1])
	hashB := cgcomponents.SpanHash(normB[:1])
	if hashA == hashB {
		t.Fatal("setup: A and B's first message hashed the same, the test cannot tell them apart")
	}
	if !p.stash.CoversSpan(key, 1, hashB) {
		t.Error("CoversSpan disagreed with B's own received body: the preBody is not B's")
	}
	if p.stash.CoversSpan(key, 1, hashA) {
		t.Error("CoversSpan agreed with A's received body: B's OnFinish stashed A's preBody (review finding regression)")
	}
}

// redirectingPlugin calls pctx.Redirect from OnRequest, as inference-router does — the one
// production plugin that declares WritesDestination. A test puts it after context-guru, as
// agentop server add does (inference-router is always appended last).
type redirectingPlugin struct{ target *url.URL }

func (redirectingPlugin) Name() string { return "redirector" }
func (redirectingPlugin) Capabilities() pipeline.PluginCapabilities {
	return pipeline.PluginCapabilities{WritesDestination: true}
}
func (r redirectingPlugin) OnRequest(_ context.Context, pctx *pipeline.Context) pipeline.Action {
	if err := pctx.Redirect(r.target); err != nil {
		panic(err) // test setup error, not a case under test
	}
	return pipeline.Action{Type: pipeline.Continue}
}
func (redirectingPlugin) OnResponse(context.Context, *pipeline.Context) pipeline.Action {
	return pipeline.Action{Type: pipeline.Continue}
}

// Nothing is stashed for a redirected request (review finding): the incoming-model hold is on
// the host and credential the client named, captured in OnRequest before inference-router (which
// always runs after context-guru) redirects — but pctx.Body by OnFinish can be the redirected
// server's own rewrite. Stashing it anyway would have the next turn's prefix ask send that body,
// in whatever shape the OTHER server expects, to the client's original (non-redirected) host.
func TestStashSentSkipsARedirectedRequest(t *testing.T) {
	p := configured(t, `{`+offline+`}}`)
	target, err := url.Parse("http://other-host")
	if err != nil {
		t.Fatal(err)
	}
	pl, err := pipeline.New([]pipeline.Plugin{p, redirectingPlugin{target: target}})
	if err != nil {
		t.Fatal(err)
	}
	pctx := anthropicPctx("gw", pipeline.AgentRoleMain)
	pctx.MarkRedirectable()
	pl.Run(context.Background(), pctx)
	if !pctx.Redirected() {
		t.Fatal("test setup: the request was not redirected")
	}

	pctx.StatusCode = 200
	p.OnFinish(context.Background(), pctx)

	if p.stash.Has(engineKey(pctx)) {
		t.Error("OnFinish stashed a redirected request's body")
	}
}

// The asker appends its question to the stashed forwarded body and sends it on the caller's own
// credential; with nothing stashed it reports ErrNoPrefix, which the summarizer handles. The call
// carries the plugin's sentinel, so Cortex skips it if it comes back through the proxy.
func TestPrefixAskerAppendsToStashedBody(t *testing.T) {
	var gotKey, gotBody, gotSentinel string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("X-Api-Key")
		gotSentinel = r.Header.Get(sentinelHeader)
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		_, _ = io.WriteString(w, `{"model":"claude-sonnet-5","content":[{"type":"text","text":"summary"}],`+
			`"usage":{"input_tokens":1,"cache_read_input_tokens":9,"output_tokens":2}}`)
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	p := configured(t, `{`+offline+`}}`)
	pctx := anthropicPctx(u.Host, pipeline.AgentRoleMain)
	pctx.Scheme = "http"
	cli, ok := p.anthropicIncoming(pctx)
	if !ok {
		t.Fatal("no incoming model")
	}
	a := prefixAsker{stash: p.stash, cli: cli}
	if _, _, err := a.Ask(context.Background(), "k", "summarize"); !errors.Is(err, cgcomponents.ErrNoPrefix) {
		t.Fatalf("Ask with nothing stashed: err = %v, want ErrNoPrefix", err)
	}
	p.stash.Put("k", bschemas.Anthropic, []byte(`{}`),
		[]byte(`{"model":"claude-sonnet-5","max_tokens":10,"messages":[{"role":"user","content":"the transcript"}]}`))
	reply, _, err := a.Ask(context.Background(), "k", "summarize")
	if err != nil || reply != "summary" {
		t.Fatalf("Ask = %q, %v; want summary", reply, err)
	}
	if gotKey != "sk-caller" || !strings.Contains(gotBody, "the transcript") || !strings.Contains(gotBody, "summarize") {
		t.Fatalf("upstream got key %q and body %q; want the caller's key and the stashed body plus the ask", gotKey, gotBody)
	}
	if gotSentinel == "" || gotSentinel != p.sentinel {
		t.Fatalf("upstream got sentinel %q, want the plugin's own", gotSentinel)
	}
}

// AskCovered (components.PrefixCoveredAsker) must be implemented: usePrefixAsk makes prefixAsker
// the engine's only path on Anthropic, and that call runs detached, so a CoversSpan-then-Ask
// caller (the one check-then-ask race this interface exists to close) could ask over a body a
// concurrent put already replaced. Without AskCovered, a PrefixAsker that lacks it falls back
// to exactly that two-read path (review finding).
func TestPrefixAskerAskCovered(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"model":"claude-sonnet-5","content":[{"type":"text","text":"summary"}],`+
			`"usage":{"input_tokens":1,"cache_read_input_tokens":9,"output_tokens":2}}`)
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	p := configured(t, `{`+offline+`}}`)
	pctx := anthropicPctx(u.Host, pipeline.AgentRoleMain)
	pctx.Scheme = "http"
	cli, ok := p.anthropicIncoming(pctx)
	if !ok {
		t.Fatal("no incoming model")
	}
	a := prefixAsker{stash: p.stash, cli: cli}

	if _, _, err := a.AskCovered(context.Background(), "k", -1, "", "summarize"); !errors.Is(err, cgcomponents.ErrNoPrefix) {
		t.Fatalf("AskCovered with nothing stashed: err = %v, want ErrNoPrefix", err)
	}

	body := []byte(`{"model":"claude-sonnet-5","max_tokens":10,"messages":[{"role":"user","content":"the transcript"}]}`)
	p.stash.Put("k", bschemas.Anthropic, []byte(`{}`), body)
	norm := apply.NormalizeMessages(bschemas.Anthropic, []byte(`{}`))
	hash := cgcomponents.SpanHash(norm[:0])

	if _, _, err := a.AskCovered(context.Background(), "k", 0, "wrong-hash", "summarize"); !errors.Is(err, cgcomponents.ErrStalePrefix) {
		t.Fatalf("AskCovered with a hash the stash does not cover: err = %v, want ErrStalePrefix", err)
	}
	reply, _, err := a.AskCovered(context.Background(), "k", 0, hash, "summarize")
	if err != nil || reply != "summary" {
		t.Fatalf("AskCovered = %q, %v; want summary", reply, err)
	}
}

// Each call the incoming Anthropic model makes is one KindSpend op on the request it was made
// for, from the response's usage block, as cgModel does on the OpenAI path.
func TestAnthropicIncomingCallIsSpendOp(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"model":"claude-sonnet-5-20261101","content":[{"type":"text","text":"ok"}],`+
			`"usage":{"input_tokens":7,"cache_read_input_tokens":90,"cache_creation_input_tokens":30,`+
			`"cache_creation":{"ephemeral_1h_input_tokens":10},"output_tokens":5}}`)
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	p := configured(t, `{`+offline+`}}`)
	pctx := anthropicPctx(u.Host, pipeline.AgentRoleMain)
	pctx.Scheme = "http"
	pctx.SetCurrentPlugin(pluginName, pipeline.InvocationPhaseRequest)
	defer pctx.ClearCurrentPlugin()
	cli, ok := p.anthropicIncoming(pctx)
	if !ok {
		t.Fatal("no incoming model")
	}
	if _, err := cli.Complete(context.Background(), "summarize this"); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	ops := pctx.ReportedOps()
	if len(ops) != 1 {
		t.Fatalf("reported ops = %d, want 1: %+v", len(ops), ops)
	}
	op := ops[0]
	if op.Kind != accountant.KindSpend || op.Call == nil || op.Operator != pluginName {
		t.Fatalf("op = %+v, want a KindSpend op from %s", op, pluginName)
	}
	want := accountant.ModelCall{Host: u.Host, Model: "claude-sonnet-5-20261101", Usage: accountant.CallUsage{
		Usage:  accountant.Usage{Input: 7, CacheRead: 90, CacheWrite: 30, CacheWrite1h: 10},
		Output: 5,
	}}
	if op.Call.Host != want.Host || op.Call.Model != want.Model || op.Call.Usage != want.Usage {
		t.Fatalf("Call = %+v, want %+v", *op.Call, want)
	}
}

// A call made with a context-guru.BilledElsewhere ctx reports no op: the keeper already books it
// on the ping row it replaced (a summary or sweep substitute), so meteredDispatcher must not book
// it again (rossoctl/cortex#2199).
func TestAnthropicIncomingBilledElsewhereCallReportsNothing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"model":"claude-sonnet-5-20261101","content":[{"type":"text","text":"ok"}],`+
			`"usage":{"input_tokens":7,"cache_read_input_tokens":90,"cache_creation_input_tokens":30,`+
			`"cache_creation":{"ephemeral_1h_input_tokens":10},"output_tokens":5}}`)
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	p := configured(t, `{`+offline+`}}`)
	pctx := anthropicPctx(u.Host, pipeline.AgentRoleMain)
	pctx.Scheme = "http"
	pctx.SetCurrentPlugin(pluginName, pipeline.InvocationPhaseRequest)
	defer pctx.ClearCurrentPlugin()
	cli, ok := p.anthropicIncoming(pctx)
	if !ok {
		t.Fatal("no incoming model")
	}
	ctx := cgcomponents.WithBilledElsewhere(context.Background())
	if _, err := cli.Complete(ctx, "summarize this"); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if ops := pctx.ReportedOps(); len(ops) != 0 {
		t.Fatalf("reported ops = %+v, want none for a call billed elsewhere", ops)
	}
}

// A refused call bills nothing, so it reports no op.
func TestAnthropicIncomingRefusedCallReportsNothing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error"}}`)
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	p := configured(t, `{`+offline+`}}`)
	pctx := anthropicPctx(u.Host, pipeline.AgentRoleMain)
	pctx.Scheme = "http"
	cli, _ := p.anthropicIncoming(pctx)
	pctx.SetCurrentPlugin(pluginName, pipeline.InvocationPhaseRequest)
	defer pctx.ClearCurrentPlugin()
	_, _ = cli.Complete(context.Background(), "summarize this")
	if ops := pctx.ReportedOps(); len(ops) != 0 {
		t.Fatalf("reported ops = %+v, want none for a refused call", ops)
	}
}

// The prefix-ask stash is keyed by thread (thread.Key(session, thread)), the key the engine asks
// with once Opts.ThreadOf is set. The review case:
//  1. The main conversation's turns are the primary thread, stashed under the session.
//  2. A tool-less side request that extends the main prefix (a title) is a p: thread of its own.
//     It is not stashed, so the main thread's entry is unchanged.
//  3. A rewind (an earlier turn edited) moves the main conversation to a p: thread. Its turn is
//     stashed under that thread's key, so the next prefix ask there finds it. (An edit of the
//     last turn only stays on the primary thread.)
func TestStashIsKeyedByThread(t *testing.T) {
	p := configured(t, `{`+offline+`}}`)
	send := func(body []byte) *pipeline.Context {
		pctx := anthropicPctx("gw", pipeline.AgentRoleMain)
		pctx.Body = body
		invokeReq(p, pctx)
		pctx.StatusCode = 200
		p.OnFinish(context.Background(), pctx)
		return pctx
	}
	long := strings.Repeat("the parser drops the last token when the input ends without a newline. ", 40)
	history := []string{"fix the parser", long, "now run the tests", long + " again", "and lint", long + " lint"}
	send(withTools(t, threadBody(t, history[:2]...)))
	main := send(withTools(t, threadBody(t, history...)))
	session := engineKey(main)
	mainBody := p.stash.Get(session)
	if mainBody == nil {
		t.Fatal("step 1: the main thread's turn was not stashed under the session")
	}

	side := send(threadBody(t, append(history, "write a five word title for this chat")...))
	if id, _ := requestThread(side); !strings.HasPrefix(id.ID, "p:") {
		t.Fatalf("step 2: the side request is on thread %q, want a p: thread", id.ID)
	}
	if got := p.stash.Get(session); !bytes.Equal(got, mainBody) {
		t.Fatal("step 2: the side request replaced the main thread's stash")
	}
	if sideTh, _ := requestThread(side); p.stash.Get(thread.Key(session, sideTh.ID)) != nil {
		t.Fatal("step 2: the tool-less side request took a stash slot of its own")
	}

	rewind := send(withTools(t, threadBody(t, history[0], history[1], "run only the parser tests", history[3])))
	th, _ := requestThread(rewind)
	if !strings.HasPrefix(th.ID, "p:") {
		t.Fatalf("step 3: the rewind is on thread %q, want a p: thread", th.ID)
	}
	if p.stash.Get(thread.Key(session, th.ID)) == nil {
		t.Fatalf("step 3: nothing stashed under the rewind's thread %q: its prefix ask would find nothing", th.ID)
	}
}

// cortex#2289. Before this fix, OnRequest never snapshotted a subagent's body (isSubagent
// skipped pendingBodyStateKey) and OnFinish never stashed one (isSubagent skipped stashSent), so
// the sweep's ping-time question on a Task subagent's thread always came back ErrNoPrefix --
// metrics.go's sweep_no_prefix gate, seen on every subagent ping in the live report. subagentStash
// fixes that: a subagent's body is stashed there instead of in stash, under the SAME key
// (thread.Key(session, threadID)) the sweep asks with (extract_sweep.go's
// thread.Key(c.Session, c.Thread)), so prefixAsker finds it in whichever store holds it.
func TestSubagentThreadIsStashedAndAnsweredForTheSweep(t *testing.T) {
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		_, _ = io.WriteString(w, `{"model":"claude-sonnet-5","content":[{"type":"text","text":"summary"}],`+
			`"usage":{"input_tokens":1,"cache_read_input_tokens":9,"output_tokens":2}}`)
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)

	p := configured(t, `{`+offline+`}}`)
	pctx := anthropicPctx(u.Host, pipeline.AgentRoleSubagent)
	pctx.Scheme = "http"
	pctx.Headers.Set(pipeline.ClaudeCodeAgentIDHeader, "agent-1")
	invokeReq(p, pctx)
	th, ok := requestThread(pctx)
	if !ok || th.ID == thread.Primary {
		t.Fatalf("setup: thread = %+v, ok=%v, want a subagent thread of its own", th, ok)
	}
	pctx.StatusCode = 200
	p.OnFinish(context.Background(), pctx)

	session := engineKey(pctx)
	// Item 5 (cortex#2289 proposal): the stored key equals the key the sweep asks with.
	sweepKey := thread.Key(session, th.ID)

	if p.stash.Get(sweepKey) != nil {
		t.Fatal("a subagent's body landed in the main store: a burst of subagent threads could evict the main thread's own entry")
	}
	if p.subagentStash.Get(sweepKey) == nil {
		t.Fatal("a subagent's body was not stashed anywhere: the sweep's ping-time question would find no prefix (sweep_no_prefix)")
	}

	cli, ok := p.anthropicIncoming(pctx)
	if !ok {
		t.Fatal("no incoming model")
	}
	a := prefixAsker{stash: p.stash, subagentStash: p.subagentStash, cli: cli}
	reply, _, err := a.Ask(context.Background(), sweepKey, "anything else worth offloading?")
	if err != nil || reply != "summary" {
		t.Fatalf("Ask on the subagent's thread = %q, %v; want summary, nil (the regression: this used to be ErrNoPrefix)", reply, err)
	}
	if !strings.Contains(gotBody, "anything else worth offloading?") {
		t.Fatalf("upstream got body %q, want the subagent's stashed prefix plus the ask", gotBody)
	}
}

// erase_test.go's TestErase_DropsTheForwardedBody covers subagentStash too (cortex#2289 item 4).

// The engine's context carries the billed-elsewhere callback: a marked call that no ping row books
// (rossoctl/context-guru#1590) comes back to the host through it and is booked once, as a KindSpend
// op on this request (rossoctl/context-guru#1824). The library calls it from inside the engine, so
// the test calls it from the applyBodyOpts seam, on the ctx the engine receives.
func TestEngineCtxBooksAnUnbookedBilledElsewhereCall(t *testing.T) {
	p := configured(t, `{`+offline+`}}`)
	pctx := anthropicPctx("gw", pipeline.AgentRoleMain)

	orig := applyBodyOpts
	applyBodyOpts = func(ctx context.Context, pipe *cgcomponents.Pipeline, st cgstore.Store, o apply.Opts) apply.Result {
		cgcomponents.ReportBilledElsewhereUnbooked(cgcomponents.WithBilledElsewhere(ctx),
			cgcomponents.PrefixUsage{CacheRead: 90, CacheWrite: 30, CacheWrite1h: 10, Fresh: 7, Output: 5})
		return orig(ctx, pipe, st, o)
	}
	t.Cleanup(func() { applyBodyOpts = orig })

	invokeReq(p, pctx)

	var calls []accountant.ModelCall
	for _, op := range pctx.ReportedOps() {
		if op.Kind == accountant.KindSpend && op.Call != nil {
			calls = append(calls, *op.Call)
		}
	}
	if len(calls) != 1 {
		t.Fatalf("KindSpend ops = %d, want exactly 1 for the unbooked call: %+v", len(calls), pctx.ReportedOps())
	}
	want := accountant.CallUsage{
		Usage:  accountant.Usage{Input: 7, CacheRead: 90, CacheWrite: 30, CacheWrite1h: 10},
		Output: 5,
	}
	if calls[0].Usage != want || calls[0].Host != "gw" || calls[0].Model != "claude-sonnet-5" {
		t.Fatalf("booked call = %+v, want host gw, model claude-sonnet-5, usage %+v", calls[0], want)
	}
}
