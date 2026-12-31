package accounting

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/cortex/core/cost/event"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/tidwall/gjson"
)

// bigTool is a tool declaration large enough that removing it is a real saving.
var bigTool = `{"name":"Big","description":"` + strings.Repeat("x", 4000) + `","input_schema":{"type":"object"}}`

const smallTool = `{"name":"Read","description":"read a file","input_schema":{"type":"object"}}`

// conversation is a user turn long enough that the body's bytes and the usage below are in the
// library's plausible bytes-per-token range, with the cache mark Claude Code puts on the last
// message.
func conversation(msg string) string {
	return `[{"role":"user","content":[{"type":"text","text":"` + msg + strings.Repeat(" lorem ipsum dolor", 400) +
		`","cache_control":{"type":"ephemeral"}}]}]`
}

func clientBody(msg string) []byte {
	return []byte(`{"model":"claude-sonnet-4-5","max_tokens":10,"tools":[` + bigTool + `,` + smallTool +
		`],"messages":` + conversation(msg) + `}`)
}

func forwardedBody(msg string) []byte {
	return []byte(`{"model":"claude-sonnet-4-5","max_tokens":10,"tools":[` + smallTool +
		`],"messages":` + conversation(msg) + `}`)
}

// pruneOp is the op a tool-prune-like operator reports for removing bigTool.
func pruneOp() accountant.Operation {
	return accountant.Operation{
		Kind:       accountant.KindRewrite,
		At:         accountant.Position{Section: accountant.SectionTools, Index: 0},
		SizeBefore: accountant.Size{Bytes: len(bigTool)},
		ChangeID:   "test:big",
	}
}

// operator is a request plugin that sends fwd in place of the client body and reports ops.
type operator struct {
	fwd []byte
	ops []accountant.Operation
}

func (o *operator) Name() string { return "op" }
func (o *operator) Capabilities() pipeline.PluginCapabilities {
	return pipeline.PluginCapabilities{WritesRequestBody: true}
}
func (o *operator) OnRequest(_ context.Context, pctx *pipeline.Context) pipeline.Action {
	if o.fwd != nil {
		pctx.SetBody(o.fwd)
	}
	pctx.ReportOps(o.ops...)
	return pipeline.Action{Type: pipeline.Continue}
}
func (o *operator) OnResponse(context.Context, *pipeline.Context) pipeline.Action {
	return pipeline.Action{Type: pipeline.Continue}
}

// headerRewriter is a request plugin that replaces a header after RequestStart has already run
// — token-exchange's shape, and the reason BillingFrom must be read in RequestStart rather than
// at RequestEnd (design §5.7).
type headerRewriter struct {
	name, value string
}

func (r *headerRewriter) Name() string { return "header-rewriter" }
func (r *headerRewriter) Capabilities() pipeline.PluginCapabilities {
	return pipeline.PluginCapabilities{}
}
func (r *headerRewriter) OnRequest(_ context.Context, pctx *pipeline.Context) pipeline.Action {
	pctx.Headers.Set(r.name, r.value)
	return pipeline.Action{Type: pipeline.Continue}
}
func (r *headerRewriter) OnResponse(context.Context, *pipeline.Context) pipeline.Action {
	return pipeline.Action{Type: pipeline.Continue}
}

func newHost(t *testing.T) *Host {
	t.Helper()
	h := New(Options{})
	t.Cleanup(func() { _ = h.Close() })
	return h
}

// request runs one request through a pipeline built with h, the way a listener would, and
// fills in what the response phase knows before settle calls Compute.
func request(t *testing.T, h *Host, session, path string, client []byte, op *operator, status int, usage pipeline.InferenceExtension) *pipeline.Context {
	t.Helper()
	p, err := pipeline.New([]pipeline.Plugin{op}, pipeline.WithAccountant(h))
	if err != nil {
		t.Fatal(err)
	}
	return runOn(t, p, session, path, client, status, usage)
}

func runOn(t *testing.T, p *pipeline.Pipeline, session, path string, client []byte, status int, usage pipeline.InferenceExtension) *pipeline.Context {
	t.Helper()
	inf := usage
	if inf.Model == "" {
		inf.Model = "claude-sonnet-4-5"
	}
	pctx := &pipeline.Context{Host: "api.anthropic.com", Path: path, Method: "POST", Body: client, SessionID: session}
	pctx.Extensions.Inference = &inf
	if act := p.Run(context.Background(), pctx); act.Type != pipeline.Continue {
		t.Fatalf("action = %v", act.Type)
	}
	pctx.StatusCode = status
	return pctx
}

// coldUsage is a first request: the forwarded prompt (about 7.3 KB) written to the cache.
func coldUsage() pipeline.InferenceExtension {
	return pipeline.InferenceExtension{InputTokens: 3, CacheWriteTokens: 1800}
}

// TestHost_ComputeFillsCacheWrite1h: Compute must fill accountant.Usage.CacheWrite1h
// from the extension's CacheWrite1hTokens — a subset of CacheWrite, never an
// addition to it. Task 7 (2026-11-17 accountant-integration).
func TestHost_ComputeFillsCacheWrite1h(t *testing.T) {
	h := newHost(t)
	var got accountant.Usage
	h.usageHook = func(u accountant.Usage) { got = u }

	usage := coldUsage()
	usage.CacheWrite1hTokens = 600 // a subset of CacheWriteTokens (1800) above
	pctx := request(t, h, "s1", "/v1/messages", clientBody("hi"), &operator{fwd: forwardedBody("hi")}, 200, usage)
	if _, ok := h.Compute(pctx); !ok {
		t.Fatal("Compute returned no Result")
	}
	if got.CacheWrite1h != 600 {
		t.Errorf("accountant.Usage.CacheWrite1h = %d, want 600", got.CacheWrite1h)
	}
	if got.CacheWrite != 1800 {
		t.Errorf("accountant.Usage.CacheWrite = %d, want 1800 (the total, unchanged by CacheWrite1h)", got.CacheWrite)
	}
}

// TestHost_ConcurrentComputeRunsOnce reproduces the review finding on the pending latch:
// Compute's doc comment promises "a second call returns the first call's answer", unconditionally
// — not only "when called from one goroutine at a time". Two goroutines calling Compute on the
// SAME pctx at once must not both pass the once-check and both run computeSafe (double-counting
// the saving, and racing the plain field writes that the pre-fix latch left unsynchronized — this
// test is run under -race in CI specifically to catch that). Run with -race to catch the field
// race the pre-fix version had.
func TestHost_ConcurrentComputeRunsOnce(t *testing.T) {
	h := newHost(t)
	var calls int64
	h.usageHook = func(accountant.Usage) { atomic.AddInt64(&calls, 1) }
	pctx := request(t, h, "s1", "/v1/messages", clientBody("hi"), &operator{fwd: forwardedBody("hi")}, 200, coldUsage())

	const n = 8
	var wg sync.WaitGroup
	results := make([]accountant.Result, n)
	oks := make([]bool, n)
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			results[i], oks[i] = h.Compute(pctx)
		}(i)
	}
	wg.Wait()

	if got := atomic.LoadInt64(&calls); got != 1 {
		t.Errorf("computeSafe ran %d times via usageHook, want exactly 1 (double-counted otherwise)", got)
	}
	for i := 1; i < n; i++ {
		if oks[i] != oks[0] || !reflect.DeepEqual(results[i], results[0]) {
			t.Errorf("Compute()[%d] = (%+v, %v), want the same answer as [0] = (%+v, %v)",
				i, results[i], oks[i], results[0], oks[0])
		}
	}
}

// Concurrent Compute calls on a request a W6.1 rule skips: the skip path must not write the pctx
// map that the other callers read (review finding: a map read racing a map write under -race,
// and a fatal error in production).
func TestHost_ConcurrentComputeOnSkip(t *testing.T) {
	h := newHost(t)
	pctx := request(t, h, "s1", "/v1/messages", clientBody("hi"), &operator{fwd: forwardedBody("hi")}, 500, coldUsage())
	const n = 8
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			if _, ok := h.Compute(pctx); ok {
				t.Error("Compute gave a Result for a skipped request")
			}
		}()
	}
	wg.Wait()
	if !released(pctx) {
		t.Error("the pending handle was not released")
	}
}

// released reports whether Compute gave up on pctx's request.
func released(pctx *pipeline.Context) bool {
	p := pipeline.GetState[pending](pctx, pendingKey)
	if p == nil {
		return false
	}
	p.computeMu.Lock()
	defer p.computeMu.Unlock()
	return p.released
}

func TestHost_EndThenCompute(t *testing.T) {
	h := newHost(t)
	pctx := request(t, h, "s1", "/v1/messages", clientBody("hi"), &operator{fwd: forwardedBody("hi"), ops: []accountant.Operation{pruneOp()}}, 200, coldUsage())
	res, ok := h.Compute(pctx)
	if !ok {
		t.Fatal("Compute returned no Result")
	}
	if len(res.Ops) != 1 {
		t.Fatalf("Result.Ops = %+v, want one op", res.Ops)
	}
	op := res.Ops[0]
	if op.Operator != "op" || op.ChangeID != "test:big" {
		t.Errorf("op = %+v, want the reported op stamped with its plugin", op)
	}
	if op.Saved.IsZero() {
		t.Errorf("op.Saved = %+v, want a saving for the removed tool (checks %+v, unpriced %+v)", op.Saved, res.Checks, res.Unpriced)
	}
	// Latched: a second call answers the same, so a repeated settle does not price twice.
	again, ok := h.Compute(pctx)
	if !ok || len(again.Ops) != 1 || again.Ops[0].Saved != op.Saved {
		t.Errorf("second Compute = %+v %v, want the same Result", again, ok)
	}
}

// Review Focus 2: non-inference traffic on an accounting-on pipeline starts nothing and logs
// nothing at WARN.
func TestHost_NonInferenceIsIgnored(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	h := newHost(t)
	cases := []struct {
		name, path string
		body       []byte
	}{
		{"MCP POST", "/mcp", []byte(`{"jsonrpc":"2.0","method":"tools/call"}`)},
		{"GET with no body", "/v1/messages", nil},
		{"body the wire parser rejects", "/v1/messages", []byte(`not json`)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pctx := request(t, h, "s1", c.path, c.body, &operator{}, 200, coldUsage())
			if _, ok := h.Compute(pctx); ok {
				t.Error("Compute gave a Result for non-inference traffic")
			}
		})
	}
	if logs.Len() != 0 {
		t.Errorf("logged at WARN or above:\n%s", logs.String())
	}
}

func TestHost_NoSessionStartsNothing(t *testing.T) {
	h := newHost(t)
	pctx := request(t, h, "", "/v1/messages", clientBody("hi"), &operator{}, 200, coldUsage())
	if pipeline.GetState[pending](pctx, pendingKey) != nil {
		t.Error("a request with no session left a pending handle")
	}
}

// translator is a request plugin that redirects and then asks the listener to translate the
// request, the way inference-router does for a cross-protocol route.
type translator struct {
	target *url.URL
}

func (t *translator) Name() string { return "translator" }
func (t *translator) Capabilities() pipeline.PluginCapabilities {
	return pipeline.PluginCapabilities{WritesDestination: true}
}
func (t *translator) OnRequest(_ context.Context, pctx *pipeline.Context) pipeline.Action {
	if err := pctx.Redirect(t.target); err != nil {
		panic(err)
	}
	if err := pctx.Translate("anthropic", "openai", "/v1/chat/completions"); err != nil {
		panic(err)
	}
	return pipeline.Action{Type: pipeline.Continue}
}
func (t *translator) OnResponse(context.Context, *pipeline.Context) pipeline.Action {
	return pipeline.Action{Type: pipeline.Continue}
}

// A translated request starts no record: at RequestEnd the body is still the client's own
// protocol, so a record built now would be classified and priced under the wrong protocol.
func TestHost_TranslatedRequestStartsNothing(t *testing.T) {
	h := newHost(t)
	target, err := url.Parse("https://api.openai.com")
	if err != nil {
		t.Fatal(err)
	}
	p, err := pipeline.New([]pipeline.Plugin{&translator{target: target}}, pipeline.WithAccountant(h))
	if err != nil {
		t.Fatal(err)
	}
	pctx := &pipeline.Context{Host: "api.anthropic.com", Path: "/v1/messages", Method: "POST", Body: clientBody("hi"), SessionID: "s1"}
	pctx.MarkRedirectable()
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "claude-sonnet-4-5", InputTokens: 3, CacheWriteTokens: 1800}
	if act := p.Run(context.Background(), pctx); act.Type != pipeline.Continue {
		t.Fatalf("action = %v", act.Type)
	}
	pctx.StatusCode = 200
	if pipeline.GetState[pending](pctx, pendingKey) != nil {
		t.Error("a translated request left a pending handle")
	}
	if _, ok := h.Compute(pctx); ok {
		t.Error("Compute gave a Result for a translated request")
	}
}

// Review Focus 3: a client that hangs up, or an upstream 5xx, is skipped; its handle is
// released and its goroutine ends.
func TestHost_SkipReleasesHandle(t *testing.T) {
	h := newHost(t)
	for _, status := range []int{499, 502} {
		pctx := request(t, h, "s1", "/v1/messages", clientBody("hi"), &operator{fwd: forwardedBody("hi"), ops: []accountant.Operation{pruneOp()}}, status, coldUsage())
		if _, ok := h.Compute(pctx); ok {
			t.Errorf("status %d: Compute gave a Result", status)
		}
		if !released(pctx) {
			t.Errorf("status %d: the pending handle was not released", status)
		}
		// The record's goroutine closes done as it ends.
		<-pipeline.GetState[pending](pctx, pendingKey).done
	}
}

// TestHost_EventRequestFacts_SkipDoesNotRaceEnd: when the record is not ended within computeWait
// (TestHost_ComputeTimesOut's own scenario), Compute gives up and returns before h.end's
// goroutine ever publishes accThread/fwdBody/fwdBPs/facts. EventRequestFacts must not read them
// until that goroutine does (closes p.done).
//
// A rejected, unplaced-deferral or multi-round status no longer races this way: cortex#2245
// deleted compute's former fast pre-check (skip.Reason on pctx-known facts alone, before ever
// waiting on p.done) along with the hand-rolled release/overruleSibling/billedOneHour it
// supported -- accountant/host/record.Recorder.Price's own gate replaces it, and Price only runs
// once the record is known to have ended. The record-not-ended-in-time path is the one remaining
// way Compute can return before the record publishes anything, so that is what this now exercises
// instead of a rejected status. Run under -race.
func TestHost_EventRequestFacts_SkipDoesNotRaceEnd(t *testing.T) {
	h := newHost(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	h.beforeEnd = func() { <-release }
	// The record is held until cleanup, so the wait has expired: no real time is needed.
	h.computeWait = time.Nanosecond
	pctx := request(t, h, "s1", "/v1/messages", clientBody("hi"), &operator{fwd: forwardedBody("hi")}, 200, coldUsage())
	facts, _, computed, ok := h.EventRequestFacts(pctx)
	if !ok {
		t.Fatal("EventRequestFacts ok = false, want true")
	}
	if computed {
		t.Error("computed = true on a request whose record was not ended in time")
	}
	if facts.Thread != (accountant.Thread{}) {
		t.Error("Thread was read before the record goroutine published it")
	}
}

func TestHost_ComputeTimesOut(t *testing.T) {
	h := newHost(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	h.beforeEnd = func() { <-release }
	// The record is held until cleanup, so any wait expires first.
	h.computeWait = time.Nanosecond
	pctx := request(t, h, "s1", "/v1/messages", clientBody("hi"), &operator{fwd: forwardedBody("hi")}, 200, coldUsage())
	if _, ok := h.Compute(pctx); ok {
		t.Error("Compute gave a Result while the record was not ended")
	}
	// The handle is released, as on every other no-figure path.
	if !released(pctx) {
		t.Error("the pending handle was not released on a timeout")
	}
	// Latched: the second call answers at once, where a second wait would hang.
	h.computeWait = time.Hour
	if _, ok := h.Compute(pctx); ok {
		t.Error("a second Compute after a timeout gave a Result")
	}
}

func TestHost_PanicInEndFailsOpen(t *testing.T) {
	h := newHost(t)
	h.beforeEnd = func() { panic("hostile body") }
	pctx := request(t, h, "s1", "/v1/messages", clientBody("hi"), &operator{fwd: forwardedBody("hi")}, 200, coldUsage())
	if _, ok := h.Compute(pctx); ok {
		t.Error("Compute gave a Result after the record panicked")
	}
	// The host still works for the next request.
	h.beforeEnd = nil
	pctx = request(t, h, "s1", "/v1/messages", clientBody("hi"), &operator{fwd: forwardedBody("hi"), ops: []accountant.Operation{pruneOp()}}, 200, coldUsage())
	if _, ok := h.Compute(pctx); !ok {
		t.Error("Compute gave no Result on the request after a panic")
	}
}

func TestHost_PanicInComputeFailsOpen(t *testing.T) {
	h := newHost(t)
	pctx := request(t, h, "s1", "/v1/messages", clientBody("hi"), &operator{fwd: forwardedBody("hi")}, 200, coldUsage())
	h.computeHook = func() { panic("library bug") }
	if _, ok := h.Compute(pctx); ok {
		t.Error("Compute gave a Result after the library panicked")
	}
}

// Review Focus 4: parallel requests on many sessions, and several at once on one session (as
// subagents send them). Run under -race.
func TestHost_ConcurrentSessions(t *testing.T) {
	h := newHost(t)
	// 640 requests under -race on a loaded CI runner can take past the production 2s bound to end
	// a record; this test is about isolation between sessions, not the bound (TestHost_ComputeTimesOut
	// covers that), so the bound stays out of play.
	h.computeWait = time.Hour
	p, err := pipeline.New([]pipeline.Plugin{&operator{fwd: forwardedBody("hi"), ops: []accountant.Operation{pruneOp()}}}, pipeline.WithAccountant(h))
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	fails := 0
	for s := 0; s < 32; s++ {
		wg.Add(1)
		go func(s int) {
			defer wg.Done()
			var inner sync.WaitGroup
			for r := 0; r < 20; r++ {
				inner.Add(1)
				go func() {
					defer inner.Done()
					pctx := &pipeline.Context{Host: "api.anthropic.com", Path: "/v1/messages", Method: "POST",
						Body: clientBody("hi"), SessionID: fmt.Sprintf("s%d", s%8)}
					inf := coldUsage()
					inf.Model = "claude-sonnet-4-5"
					pctx.Extensions.Inference = &inf
					p.Run(context.Background(), pctx)
					pctx.StatusCode = 200
					if _, ok := h.Compute(pctx); !ok {
						mu.Lock()
						fails++
						mu.Unlock()
					}
				}()
			}
			inner.Wait()
		}(s)
	}
	wg.Wait()
	if fails != 0 {
		t.Errorf("%d of 640 requests gave no Result", fails)
	}
}

func TestHost_ModelChangeBecomesSettingOp(t *testing.T) {
	h := newHost(t)
	var seen []accountant.Operation
	h.onEnd = func(ops []accountant.Operation) { seen = ops }
	usage := coldUsage()
	usage.Model = "claude-haiku-4-5"
	usage.RequestedModel = "claude-sonnet-4-5"
	pctx := request(t, h, "s1", "/v1/messages", clientBody("hi"), &operator{fwd: forwardedBody("hi"), ops: []accountant.Operation{pruneOp()}}, 200, usage)
	res, ok := h.Compute(pctx)
	if !ok {
		t.Fatal("Compute returned no Result")
	}
	var setting *accountant.Operation
	for i := range seen {
		if seen[i].Kind == accountant.KindSetting {
			setting = &seen[i]
		}
	}
	if setting == nil {
		t.Fatalf("ops = %+v, want a setting op for the model change", seen)
	}
	ch, ok := setting.Settings["model"]
	if !ok || ch.From == nil || ch.To == nil || *ch.From != "claude-sonnet-4-5" || *ch.To != "claude-haiku-4-5" {
		t.Errorf("setting op = %+v, want model claude-sonnet-4-5 -> claude-haiku-4-5", setting.Settings)
	}
	if ch.At == nil || ch.At.Section != accountant.SectionTools || ch.At.Index != 0 {
		t.Errorf("setting At = %+v, want tools[0]: a model change starts at the first position", ch.At)
	}
	if len(res.Ops) != 2 {
		t.Errorf("Result.Ops = %d, want 2 (the rewrite and the setting)", len(res.Ops))
	}
}

// TestHost_ModelKeyFromGatewayID checks that RequestMeta.ModelKey (cortex#1913, accountant#262)
// gives the same key for a gateway spelling of a model id and the plain id, on the request path.
// A gateway id and a dated id must not count as two models (accountant.ModelKeyOf strips the
// gateway prefix and the date). The ping path has its own test, TestHost_ObservesAPingWithAModelKey
// in metrics_test.go.
func TestHost_ModelKeyFromGatewayID(t *testing.T) {
	const (
		plain   = "claude-sonnet-4-5"
		gateway = "aws/anthropic.claude-sonnet-4-5-20250929-v1:0"
	)
	h := newHost(t)
	var metas []accountant.RequestMeta
	h.metaHook = func(m accountant.RequestMeta) { metas = append(metas, m) }
	for _, model := range []string{plain, gateway} {
		usage := coldUsage()
		usage.Model = model
		request(t, h, "s1", "/v1/messages", clientBody("hi"), &operator{fwd: forwardedBody("hi")}, 200, usage)
	}
	if len(metas) != 2 {
		t.Fatalf("metaHook calls = %d, want 2", len(metas))
	}
	if metas[0].ModelKey == "" || metas[0].ModelKey != metas[1].ModelKey {
		t.Errorf("ModelKey = %q, %q (models %q, %q), want equal and non-empty",
			metas[0].ModelKey, metas[1].ModelKey, metas[0].Model, metas[1].Model)
	}
}

// Review (r4659882441): wire.FormatOf now matches dialects through core/parse/inference
// (eb4a0269) instead of a local path table, so the Codex ChatGPT gateway path must start a
// record here the same as the public /v1/responses endpoint.
func TestHost_CodexResponsesPathStartsARecord(t *testing.T) {
	h := newHost(t)
	body := []byte(`{"model":"gpt-5","instructions":"sys-prompt","input":[{"role":"user","content":"hi"}]}`)
	pctx := request(t, h, "s1", "/backend-api/codex/responses", body, &operator{}, 200, coldUsage())
	if pipeline.GetState[pending](pctx, pendingKey) == nil {
		t.Fatal("a Codex responses request left no pending handle")
	}
	if _, ok := h.Compute(pctx); !ok {
		t.Error("Compute gave no Result for a Codex /backend-api/codex/responses request")
	}
}

func TestHost_ServerHeldHistoryIsSkipped(t *testing.T) {
	h := newHost(t)
	body := []byte(`{"model":"gpt-5","previous_response_id":"resp_1","input":[{"role":"user","content":"hi"}]}`)
	pctx := request(t, h, "s1", "/v1/responses", body, &operator{}, 200, coldUsage())
	if _, ok := h.Compute(pctx); ok {
		t.Error("Compute gave a Result for a body whose history the provider holds")
	}
}

// Review Focus 5: a pipeline hot reload builds a new pipeline around the same process-scoped
// Host, so the Tracker state from requests on the old build is there for the new one: the
// thread's state version counts the writes of both builds' requests.
func TestHost_SurvivesReload(t *testing.T) {
	build := func(h *Host) *pipeline.Pipeline {
		p, err := pipeline.New([]pipeline.Plugin{&operator{fwd: forwardedBody("hi"), ops: []accountant.Operation{pruneOp()}}}, pipeline.WithAccountant(h))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	hotUsage := pipeline.InferenceExtension{InputTokens: 3, CacheReadTokens: 1800}
	version := func(h *Host) int64 {
		state, err := h.rec.Trackers.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		threads := gjson.GetBytes(state, "threads").Array()
		if len(threads) != 1 {
			t.Fatalf("threads = %d, want 1: %s", len(threads), state)
		}
		return threads[0].Get("stateVersion").Int()
	}

	h := newHost(t)
	first := runOn(t, build(h), "s1", "/v1/messages", clientBody("hi"), 200, coldUsage())
	if _, ok := h.Compute(first); !ok {
		t.Fatal("first request: no Result")
	}
	afterFirst := version(h)
	second := runOn(t, build(h), "s1", "/v1/messages", clientBody("hi"), 200, hotUsage)
	if _, ok := h.Compute(second); !ok {
		t.Fatal("second request: no Result")
	}
	shared := version(h)

	// The control: the same second request alone, on a Host with no history.
	other := newHost(t)
	alone := runOn(t, build(other), "s1", "/v1/messages", clientBody("hi"), 200, hotUsage)
	if _, ok := other.Compute(alone); !ok {
		t.Fatal("control: no Result")
	}
	if fresh := version(other); shared <= afterFirst || shared <= fresh {
		t.Errorf("state version after the reload = %d (after build 1: %d, a fresh Host: %d): build 2 did not continue build 1's thread",
			shared, afterFirst, fresh)
	}
}

// TestHost_BillingFromClientHeaderBeforeRewrite checks that RequestMeta.Billing reflects the
// CLIENT's credential, read in RequestStart before any plugin runs — not whatever credential
// the request carries by the time the pipeline finishes. token-exchange replaces Authorization
// on outbound requests, so a request that arrives on a subscription token but is rewritten to an
// API key before it leaves must still bill as subscription (design §5.7).
func TestHost_BillingFromClientHeaderBeforeRewrite(t *testing.T) {
	h := newHost(t)
	var meta accountant.RequestMeta
	h.metaHook = func(m accountant.RequestMeta) { meta = m }
	p, err := pipeline.New([]pipeline.Plugin{&headerRewriter{"Authorization", "Bearer sk-ant-api03-y"}}, pipeline.WithAccountant(h))
	if err != nil {
		t.Fatal(err)
	}
	pctx := &pipeline.Context{
		Host: "api.anthropic.com", Path: "/v1/messages", Method: "POST",
		Body: clientBody("hi"), SessionID: "s1",
		Headers: http.Header{"Authorization": []string{"Bearer sk-ant-oat01-x"}},
	}
	inf := coldUsage()
	inf.Model = "claude-sonnet-4-5"
	pctx.Extensions.Inference = &inf
	if act := p.Run(context.Background(), pctx); act.Type != pipeline.Continue {
		t.Fatalf("action = %v", act.Type)
	}
	if meta.Billing.Mode != accountant.BillingSubscription {
		t.Errorf("RequestMeta.Billing.Mode = %q, want %q (the client's original credential, read before the plugin's rewrite)",
			meta.Billing.Mode, accountant.BillingSubscription)
	}
	// The rewrite did happen, so this is really testing read-order and not a plugin that did
	// nothing.
	if got := pctx.Headers.Get("Authorization"); got != "Bearer sk-ant-api03-y" {
		t.Fatalf("Authorization after the pipeline = %q, want the plugin's rewrite", got)
	}
}

// TestHost_BillingSurvivesAnEarlierInboundRewrite reproduces the review finding on host.go:214:
// the accountant is wired on the OUTBOUND pipeline only, and a listener that ran its inbound
// pipeline's own Run — with no accountant attached, so RequestStart never fires on it — on this
// pctx BEFORE the outbound one. No shipped listener does that today (each chain gets its own pctx;
// see BillingSnapshot), so this pins the first-Run rule for a listener that would. jwt-validation's
// placeholder_mode and token-exchange both rewrite Authorization on the inbound chain. Reading pctx.Headers fresh at outbound RequestStart time
// (the pre-fix behavior) would see that rewrite instead of the client's own credential, silently
// reporting every saving on the request as basis "unknown" rather than "usd" or
// "subscriptionEquivalent" — zeroing the headline dollar totals for exactly this (common,
// supported) configuration. BillingSnapshot's fix is to capture the mode on the FIRST
// Pipeline.Run call for this pctx, whichever direction that is.
func TestHost_BillingSurvivesAnEarlierInboundRewrite(t *testing.T) {
	h := newHost(t)
	var meta accountant.RequestMeta
	h.metaHook = func(m accountant.RequestMeta) { meta = m }

	// The inbound pipeline: no accountant attached, exactly as cmd/cortex wires it. Its one
	// plugin stands in for jwt-validation's placeholder_mode / token-exchange, replacing the
	// client's subscription token with an opaque bearer that BillingFrom would read as unknown.
	inbound, err := pipeline.New([]pipeline.Plugin{&headerRewriter{"Authorization", "Bearer opaque-placeholder"}})
	if err != nil {
		t.Fatal(err)
	}
	outbound, err := pipeline.New(nil, pipeline.WithAccountant(h))
	if err != nil {
		t.Fatal(err)
	}

	pctx := &pipeline.Context{
		Host: "api.anthropic.com", Path: "/v1/messages", Method: "POST",
		Body: clientBody("hi"), SessionID: "s1",
		Headers: http.Header{"Authorization": []string{"Bearer sk-ant-oat01-x"}},
	}
	inf := coldUsage()
	inf.Model = "claude-sonnet-4-5"
	pctx.Extensions.Inference = &inf

	// Inbound first, outbound second — the same pctx, the order a listener sharing one pctx would
	// run them in.
	if act := inbound.Run(context.Background(), pctx); act.Type != pipeline.Continue {
		t.Fatalf("inbound action = %v", act.Type)
	}
	if act := outbound.Run(context.Background(), pctx); act.Type != pipeline.Continue {
		t.Fatalf("outbound action = %v", act.Type)
	}

	if meta.Billing.Mode != accountant.BillingSubscription {
		t.Errorf("RequestMeta.Billing.Mode = %q, want %q (the client's original credential, read before the INBOUND rewrite)",
			meta.Billing.Mode, accountant.BillingSubscription)
	}
	// The rewrite did happen, so this is really testing read-order and not an inbound chain
	// that did nothing.
	if got := pctx.Headers.Get("Authorization"); got != "Bearer opaque-placeholder" {
		t.Fatalf("Authorization after both pipelines = %q, want the inbound rewrite", got)
	}
}

// TestHost_ThreadBillingIsLastRequests checks that ThreadBilling answers with the most recent
// request's mode on that thread, and accountant.BillingUnknown for a thread that has made none.
func TestHost_ThreadBillingIsLastRequests(t *testing.T) {
	h := newHost(t)
	if got := h.ThreadBilling("s1", "main"); got.Mode != accountant.BillingUnknown {
		t.Errorf("ThreadBilling before any request = %q, want %q", got.Mode, accountant.BillingUnknown)
	}

	runWithAuth := func(session, auth string) {
		t.Helper()
		p, err := pipeline.New([]pipeline.Plugin{&operator{}}, pipeline.WithAccountant(h))
		if err != nil {
			t.Fatal(err)
		}
		pctx := &pipeline.Context{
			Host: "api.anthropic.com", Path: "/v1/messages", Method: "POST",
			Body: clientBody("hi"), SessionID: session,
			Headers: http.Header{"Authorization": []string{auth}},
		}
		inf := coldUsage()
		inf.Model = "claude-sonnet-4-5"
		pctx.Extensions.Inference = &inf
		if act := p.Run(context.Background(), pctx); act.Type != pipeline.Continue {
			t.Fatalf("action = %v", act.Type)
		}
	}

	runWithAuth("s1", "Bearer sk-ant-oat01-x")
	if got := h.ThreadBilling("s1", "main"); got.Mode != accountant.BillingSubscription {
		t.Errorf("ThreadBilling after the first request = %q, want %q", got.Mode, accountant.BillingSubscription)
	}
	// A second request on the same thread, with a different credential, replaces the thread's
	// remembered mode.
	runWithAuth("s1", "Bearer sk-ant-api03-y")
	if got := h.ThreadBilling("s1", "main"); got.Mode != accountant.BillingAPI {
		t.Errorf("ThreadBilling after the second request = %q, want %q", got.Mode, accountant.BillingAPI)
	}
	// A different session's "main" thread is tracked separately.
	if got := h.ThreadBilling("s2", "main"); got.Mode != accountant.BillingUnknown {
		t.Errorf("ThreadBilling for an unrelated session = %q, want %q", got.Mode, accountant.BillingUnknown)
	}
}

// TestHost_NextThreadTurnCountsFromOne checks that nextThreadTurn gives 1 on a (session, thread)
// pair's first call, one more on each call after, and counts a different pair separately.
func TestHost_NextThreadTurnCountsFromOne(t *testing.T) {
	h := newHost(t)
	if got := h.nextThreadTurn("s1", "main"); got != 1 {
		t.Errorf("nextThreadTurn, 1st call = %d, want 1", got)
	}
	if got := h.nextThreadTurn("s1", "main"); got != 2 {
		t.Errorf("nextThreadTurn, 2nd call = %d, want 2", got)
	}
	if got := h.nextThreadTurn("s1", "main"); got != 3 {
		t.Errorf("nextThreadTurn, 3rd call = %d, want 3", got)
	}
	// A different (session, thread) pair starts its own count at 1.
	if got := h.nextThreadTurn("s2", "main"); got != 1 {
		t.Errorf("nextThreadTurn for an unrelated session = %d, want 1", got)
	}
}

// TestHost_ThreadTurnIsBounded mirrors TestHost_ThreadBillingIsBounded for threadTurn: it does not
// grow for the life of the process.
func TestHost_ThreadTurnIsBounded(t *testing.T) {
	var tick int64
	h := New(Options{Now: func() time.Time {
		tick++
		return time.Unix(tick, 0)
	}})
	t.Cleanup(func() { _ = h.Close() })

	const n = threadBillingCap + 1 // one past the cap: forces exactly one trim
	for i := 0; i < n; i++ {
		h.nextThreadTurn("s", fmt.Sprintf("t%d", i))
	}

	h.mu.Lock()
	size := len(h.threadTurn)
	h.mu.Unlock()
	if size > threadBillingCap {
		t.Errorf("threadTurn size = %d, want <= %d", size, threadBillingCap)
	}
	if size != threadBillingTrimTo {
		t.Errorf("threadTurn size = %d, want exactly %d after the one trim", size, threadBillingTrimTo)
	}
}

// TestHost_ThreadBillingIsBounded checks that threadBilling does not grow for the life of the
// process: once it holds more than threadBillingCap (session, thread) pairs, the oldest are
// dropped (mirroring accountant.Trackers' own 10,000-thread bound).
func TestHost_ThreadBillingIsBounded(t *testing.T) {
	var tick int64
	h := New(Options{Now: func() time.Time {
		tick++
		return time.Unix(tick, 0)
	}})
	t.Cleanup(func() { _ = h.Close() })

	const n = threadBillingCap + 1 // one past the cap: forces exactly one trim
	for i := 0; i < n; i++ {
		h.setThreadBilling("s", fmt.Sprintf("t%d", i), accountant.BillingAPI)
	}

	h.mu.Lock()
	size := len(h.billingMode)
	h.mu.Unlock()
	if size > threadBillingCap {
		t.Errorf("billingMode size = %d, want <= %d", size, threadBillingCap)
	}
	if size != threadBillingTrimTo {
		t.Errorf("billingMode size = %d, want exactly %d after the one trim", size, threadBillingTrimTo)
	}

	// The most recently seen pair is kept.
	if got := h.ThreadBilling("s", fmt.Sprintf("t%d", n-1)); got.Mode != accountant.BillingAPI {
		t.Errorf("ThreadBilling for the most recent pair = %q, want %q (it should not have been trimmed)",
			got.Mode, accountant.BillingAPI)
	}
	// The oldest pair was dropped.
	if got := h.ThreadBilling("s", "t0"); got.Mode != accountant.BillingUnknown {
		t.Errorf("ThreadBilling for the oldest pair = %q, want %q (it should have been trimmed)",
			got.Mode, accountant.BillingUnknown)
	}
}

// A completed operator spend must not be lost along with the never-priced savings when Compute
// refuses the request for a reason about PRICING it, not about the spend itself: here, a
// rejected status (review finding — the same loss happens on a multi-round primary request,
// Compute's "upstream_rounds" reason, which this pins by the SkipReason it shares rather than by
// reproducing a resend).
func TestHost_SavingsKeepsASpendWhenComputeRefusesTheRequest(t *testing.T) {
	h := newHost(t)
	spendOp := accountant.Operation{
		Kind:     accountant.KindSpend,
		Operator: "context-guru.extract_llm",
		Call: &accountant.ModelCall{
			Model: "claude-haiku-4-5",
			Usage: accountant.CallUsage{CostUSD: 0.02},
		},
	}
	pctx := request(t, h, "s1", "/v1/messages", clientBody("hi"),
		&operator{fwd: forwardedBody("hi"), ops: []accountant.Operation{spendOp}}, 500, coldUsage())
	if res, ok := h.Compute(pctx); ok {
		t.Fatalf("fixture broken: Compute priced a rejected-status request: %+v", res)
	}
	savings, extras, ok := h.Savings(pctx)
	if !ok {
		t.Fatal("Savings = ok false, want true for the kept spend")
	}
	if len(savings) != 0 {
		t.Errorf("savings = %+v, want none: Compute refused the request, so nothing is priced", savings)
	}
	if len(extras.Spends) != 1 || extras.Spends[0].Operator != "context-guru.extract_llm" || extras.Spends[0].USD != 0.02 {
		t.Errorf("spends = %+v, want the one completed spend at $0.02", extras.Spends)
	}
	if extras.Spends[0].Thread == "" {
		t.Error("the kept spend has no thread")
	}
}

// Counts no request could have reported are refused before Compute, as settle refuses them
// (pricing.PlausibleUsage): an impossible report would be priced into an impossible saving.
func TestHost_ComputeRefusesImplausibleUsage(t *testing.T) {
	h := newHost(t)
	for name, mutate := range map[string]func(u *pipeline.InferenceExtension){
		"negative":         func(u *pipeline.InferenceExtension) { u.InputTokens = -5 },
		"past the ceiling": func(u *pipeline.InferenceExtension) { u.CacheReadTokens = 2_000_000_000 },
	} {
		t.Run(name, func(t *testing.T) {
			usage := coldUsage()
			mutate(&usage)
			pctx := request(t, h, "s-"+name, "/v1/messages", clientBody("hi"),
				&operator{fwd: forwardedBody("hi"), ops: []accountant.Operation{pruneOp()}}, 200, usage)
			if res, ok := h.Compute(pctx); ok {
				t.Errorf("Compute priced implausible counts: %+v", res)
			}
		})
	}
}

// A wedged observation does not hold Close past closeObserveWait: shutdown has a grace period, and
// an in-memory metric add that never returns must not use it up (review finding).
func TestHost_CloseDoesNotWaitForAWedgedObservation(t *testing.T) {
	h := New(Options{})
	block := make(chan struct{})
	defer close(block)
	entered := make(chan struct{})
	h.observeHook = func(accountant.RequestMeta) { close(entered); <-block }
	pctx := request(t, h, "s1", "/v1/messages", clientBody("hi"), &operator{fwd: forwardedBody("hi")}, 200, coldUsage())
	if _, ok := h.Compute(pctx); !ok {
		t.Fatal("no Result")
	}
	<-entered
	start := time.Now()
	_ = h.Close()
	// timing: the hook deliberately never returns, so the only way to confirm Close's grace
	// period actually bounds the wait (rather than blocking forever) is to measure elapsed time.
	if d := time.Since(start); d > closeObserveWait+500*time.Millisecond {
		t.Errorf("Close took %v, want at most about %v", d, closeObserveWait)
	}
}

// compactionMarker is a request plugin that records a client compaction, as the context-guru
// plugin does on the first request after one.
type compactionMarker struct{}

func (compactionMarker) Name() string { return "compaction-marker" }
func (compactionMarker) Capabilities() pipeline.PluginCapabilities {
	return pipeline.PluginCapabilities{}
}
func (compactionMarker) OnRequest(_ context.Context, pctx *pipeline.Context) pipeline.Action {
	pctx.SetClientCompaction(accountant.CompactionUnknown)
	return pipeline.Action{Type: pipeline.Continue}
}
func (compactionMarker) OnResponse(context.Context, *pipeline.Context) pipeline.Action {
	return pipeline.Action{Type: pipeline.Continue}
}

// #2137: a client compaction a plugin records reaches the accountant as RequestMeta.Compaction,
// and the accountant answers with Result.Compaction (R55). A request with no verdict gets none.
func TestHost_ReportsClientCompaction(t *testing.T) {
	h := newHost(t)
	var meta accountant.RequestMeta
	h.metaHook = func(m accountant.RequestMeta) { meta = m }

	plain := request(t, h, "s1", "/v1/messages", clientBody("hi"), &operator{}, 200, coldUsage())
	res, ok := h.Compute(plain)
	if !ok {
		t.Fatal("plain request: no Result")
	}
	if meta.Compaction != "" || res.Compaction != nil {
		t.Fatalf("plain request: RequestMeta.Compaction = %q, Result.Compaction = %+v, want none", meta.Compaction, res.Compaction)
	}

	p, err := pipeline.New([]pipeline.Plugin{compactionMarker{}}, pipeline.WithAccountant(h))
	if err != nil {
		t.Fatal(err)
	}
	after := runOn(t, p, "s1", "/v1/messages", clientBody("summary"), 200, coldUsage())
	res, ok = h.Compute(after)
	if !ok {
		t.Fatal("request after compaction: no Result")
	}
	if meta.Compaction != accountant.CompactionUnknown {
		t.Errorf("RequestMeta.Compaction = %q, want %q", meta.Compaction, accountant.CompactionUnknown)
	}
	if res.Compaction == nil || res.Compaction.Trigger != accountant.CompactionUnknown {
		t.Errorf("Result.Compaction = %+v, want a record with trigger %q", res.Compaction, accountant.CompactionUnknown)
	}
}

// #2137: the compaction record reaches Extras, with the changes the compaction ended. Request 1
// removes bigTool (change "test:big"). Request 2 is the first after a compaction, and its client
// body no longer has bigTool, so the change ends on it.
func TestHost_SavingsCarriesTheCompactionRecord(t *testing.T) {
	h := newHost(t)
	first := request(t, h, "s1", "/v1/messages", clientBody("hi"),
		&operator{fwd: forwardedBody("hi"), ops: []accountant.Operation{pruneOp()}}, 200, coldUsage())
	if _, ex, ok := h.Savings(first); !ok || ex.Compaction != nil {
		t.Fatalf("request 1: Extras.Compaction = %+v (ok %v), want nil", ex.Compaction, ok)
	}

	p, err := pipeline.New([]pipeline.Plugin{compactionMarker{}}, pipeline.WithAccountant(h))
	if err != nil {
		t.Fatal(err)
	}
	after := runOn(t, p, "s1", "/v1/messages", forwardedBody("summary"), 200, coldUsage())
	_, ex, ok := h.Savings(after)
	if !ok {
		t.Fatal("request 2: no Savings")
	}
	want := &event.CompactionRecord{Trigger: "unknown", Ended: []string{"test:big"}}
	if !reflect.DeepEqual(ex.Compaction, want) {
		t.Errorf("Extras.Compaction = %+v, want %+v", ex.Compaction, want)
	}
}
