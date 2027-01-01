package inferenceparser

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/rossoctl/accountant"
	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/cost/event"
	"github.com/rossoctl/cortex/core/cost/settle"
	"github.com/rossoctl/cortex/core/internal/parsercommon"
	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/plugins/internal/threadkind"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/log/embedded"
)

// recordingLogger is a log.Logger that keeps every emitted record, mirroring
// accountant/events's own test double (events/emitter_test.go).
type recordingLogger struct {
	embedded.Logger
	records []log.Record
}

func (l *recordingLogger) Emit(_ context.Context, r log.Record)                { l.records = append(l.records, r) }
func (l *recordingLogger) Enabled(context.Context, log.EnabledParameters) bool { return true }

func testEventsEmitter(t *testing.T, opts ...events.Option) (*events.Emitter, *recordingLogger) {
	t.Helper()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	h, err := events.NewHasher(key, "study1")
	if err != nil {
		t.Fatalf("NewHasher: %v", err)
	}
	p, err := events.NewProducer("0123456789abcdef0123456789abcdef", "cortex", "1.2.3")
	if err != nil {
		t.Fatalf("NewProducer: %v", err)
	}
	logger := &recordingLogger{}
	e, err := events.New(logger, h, p, opts...)
	if err != nil {
		t.Fatalf("events.New: %v", err)
	}
	t.Cleanup(func() { e.Close() })
	return e, logger
}

// int64Attr gives the int64 value of key in r, or -1 if r has no such attribute.
func int64Attr(r log.Record, key string) int64 {
	got := int64(-1)
	r.WalkAttributes(func(kv attribute.KeyValue) bool {
		if string(kv.Key) == key {
			got = kv.Value.AsInt64()
		}
		return true
	})
	return got
}

// hasAttr reports whether r carries key at all.
func hasAttr(r log.Record, key string) bool {
	found := false
	r.WalkAttributes(func(kv attribute.KeyValue) bool {
		if string(kv.Key) == key {
			found = true
		}
		return true
	})
	return found
}

// stringAttr gives the string value of key in r, and whether r carries it at all.
func stringAttr(r log.Record, key string) (string, bool) {
	got, ok := "", false
	r.WalkAttributes(func(kv attribute.KeyValue) bool {
		if string(kv.Key) == key {
			got, ok = kv.Value.AsString(), true
		}
		return true
	})
	return got, ok
}

// float64Attr gives the float64 value of key in r, and whether r carries it at all.
func float64Attr(r log.Record, key string) (float64, bool) {
	got, ok := 0.0, false
	r.WalkAttributes(func(kv attribute.KeyValue) bool {
		if string(kv.Key) == key {
			got, ok = kv.Value.AsFloat64(), true
		}
		return true
	})
	return got, ok
}

// boolAttr gives the bool value of key in r, and whether r carries it at all.
func boolAttr(r log.Record, key string) (bool, bool) {
	got, ok := false, false
	r.WalkAttributes(func(kv attribute.KeyValue) bool {
		if string(kv.Key) == key {
			got, ok = kv.Value.AsBool(), true
		}
		return true
	})
	return got, ok
}

// toolDeclsAttr decodes the tools.decl JSON-string attribute of r, or nil when it is absent (an
// empty declaration list, docs/events/events.md §6.5.2).
func toolDeclsAttr(t *testing.T, r log.Record) []map[string]any {
	t.Helper()
	s, ok := stringAttr(r, "tools.decl")
	if !ok {
		return nil
	}
	var list []map[string]any
	if err := json.Unmarshal([]byte(s), &list); err != nil {
		t.Fatalf("unmarshal tools.decl: %v", err)
	}
	return list
}

// bareAccountant is a no-op pipeline.RequestAccountant: it exists only so pipeline.Run keeps
// pctx.ClientBody (WithAccountant's own doc comment) for the tools.decl tests below, which need
// the request body exactly as the client sent it, separate from pctx.Body once a later step
// mutates it.
type bareAccountant struct{}

func (bareAccountant) RequestStart(*pipeline.Context)  {}
func (bareAccountant) RequestEnd(*pipeline.Context)    {}
func (bareAccountant) RequestFinish(*pipeline.Context) {}

// runInferenceParserOnRequest runs pctx through a bare pipeline carrying only p, so
// pctx.ClientBody() and pctx.Extensions.Inference are both populated the way production fills
// them: Pipeline.Run snapshots pctx.Body into clientBody before the first plugin, then p.OnRequest
// parses that same body into the inference extension.
func runInferenceParserOnRequest(t *testing.T, p *InferenceParser, pctx *pipeline.Context) {
	t.Helper()
	pipe, err := pipeline.New([]pipeline.Plugin{p}, pipeline.WithAccountant(bareAccountant{}))
	if err != nil {
		t.Fatalf("pipeline.New: %v", err)
	}
	if act := pipe.Run(context.Background(), pctx); act.Type != pipeline.Continue {
		t.Fatalf("pipe.Run action = %v, want Continue", act.Type)
	}
}

// eventFactsAcct stands in for *accounting.Host: it answers Savings and EventRequestFacts with
// fixed values, so the test controls exactly what reaches the Emitter.
type eventFactsAcct struct {
	facts    accounting.RequestFacts
	result   accountant.Result
	computed bool
	costFig  accounting.CostFigure
	costOK   bool
}

func (a *eventFactsAcct) Savings(*pipeline.Context) ([]event.Saving, accounting.Extras, bool) {
	return nil, accounting.Extras{}, true
}

func (a *eventFactsAcct) RequestBasis(*pipeline.Context) string { return "" }

func (a *eventFactsAcct) EventRequestFacts(*pipeline.Context) (accounting.RequestFacts, accountant.Result, bool, bool) {
	return a.facts, a.result, a.computed, true
}

// RequestCostUSD stands in for accounting.Host.RequestCostUSD: the test sets costFig/costOK
// directly, so it controls exactly what cost.amount and its siblings see.
func (a *eventFactsAcct) RequestCostUSD(*pipeline.Context) (accounting.CostFigure, bool) {
	return a.costFig, a.costOK
}

// A completed request with usage reaches the Emitter exactly once, with the envelope this PR
// fills: Meta/Thread from the already-assembled RequestFacts, Usage from the inference
// extension, the Result, and the Response/Timing/Route groups this call site derives from pctx.
func TestAccountant_EmitsOneRequestEvent(t *testing.T) {
	emitter, logger := testEventsEmitter(t)
	acct := &eventFactsAcct{
		facts: accounting.RequestFacts{
			Meta:   accountant.RequestMeta{RequestID: "r1", Session: "s1", Model: "claude-sonnet-4-5", ModelKey: "claude-sonnet-4-5"},
			Thread: accountant.Thread{ID: "main"},
		},
		result:   accountant.Result{},
		computed: true,
	}
	p := NewInferenceParser()
	p.acct = acct
	p.events = emitter

	pctx := &pipeline.Context{Path: "/v1/messages", ResponseHeaders: http.Header{}, StatusCode: 200, StartedAt: time.Now()}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{
		Model: "claude-sonnet-4-5", InputTokens: 100, OutputTokens: 20, FinishReason: "end_turn",
	}

	p.accountant(pctx, settle.Settled{})
	p.OnFinish(context.Background(), pctx)

	if len(logger.records) != 1 {
		t.Fatalf("Emitter got %d records, want 1", len(logger.records))
	}
	rec := logger.records[0]
	if got := rec.EventName(); got != "accountant.request" {
		t.Errorf("event name = %q, want accountant.request", got)
	}
	if got := int64Attr(rec, "resp.status"); got != 200 {
		t.Errorf("resp.status = %d, want 200", got)
	}
	if !hasAttr(rec, "session_hash") {
		t.Error("session_hash is absent, want it present from Meta.Session")
	}
	if !hasAttr(rec, "acct.computed") {
		t.Error("acct.computed is absent, want it present: EventRequestFacts reported computed=true")
	}
	// cortex#1913: Meta.ModelKey reaches the event as model.key.
	if got, ok := stringAttr(rec, "model.key"); !ok || got != "claude-sonnet-4-5" {
		t.Errorf("model.key = %q, ok=%v, want %q from Meta.ModelKey", got, ok, "claude-sonnet-4-5")
	}

	// A second settle pass must not emit a second event: accountedKey latches the first pass's
	// answer, and the emit call sits behind that same latch.
	p.accountant(pctx, settle.Settled{})
	if len(logger.records) != 1 {
		t.Errorf("a second settle pass emitted again: got %d records, want 1", len(logger.records))
	}
}

// The thread.turn, client.name, route.dialect, cg.engine.config_hash and tokens.output/.reasoning
// fields this fix adds all reach the emitted event when their host-side source has a value.
func TestAccountant_EmitsNewGapFields(t *testing.T) {
	emitter, logger := testEventsEmitter(t)
	acct := &eventFactsAcct{
		facts: accounting.RequestFacts{
			Meta:       accountant.RequestMeta{RequestID: "r1", Session: "s1", Model: "claude-sonnet-4-5"},
			Thread:     accountant.Thread{ID: "main"},
			ThreadTurn: 3,
		},
		result:   accountant.Result{},
		computed: true,
	}
	p := NewInferenceParser()
	p.acct = acct
	p.events = emitter

	pctx := &pipeline.Context{
		Path:            "/v1/messages",
		Headers:         http.Header{"User-Agent": {"claude-cli/1.2.3 (external, cli)"}},
		ResponseHeaders: http.Header{},
		StatusCode:      200,
		StartedAt:       time.Now(),
	}
	accounting.SetEngineConfigJSON(pctx, `{"k":"v"}`)
	pctx.Extensions.Inference = &pipeline.InferenceExtension{
		Model: "claude-sonnet-4-5", InputTokens: 100, OutputTokens: 20, ReasoningTokens: 5,
		FinishReason: "end_turn", PresentKinds: uint8(parsercommon.KindOutput) | uint8(parsercommon.KindReasoning),
	}

	p.accountant(pctx, settle.Settled{})
	p.OnFinish(context.Background(), pctx)

	if len(logger.records) != 1 {
		t.Fatalf("Emitter got %d records, want 1", len(logger.records))
	}
	rec := logger.records[0]
	if got := int64Attr(rec, "thread.turn"); got != 3 {
		t.Errorf("thread.turn = %d, want 3", got)
	}
	if got, ok := stringAttr(rec, "client.name"); !ok || got != "claude-code" {
		t.Errorf("client.name = %q, ok=%v, want claude-code", got, ok)
	}
	if got, ok := stringAttr(rec, "route.dialect"); !ok || got != "messages" {
		t.Errorf("route.dialect = %q, ok=%v, want messages", got, ok)
	}
	if !hasAttr(rec, "cg.engine.config_hash") {
		t.Error("cg.engine.config_hash is absent, want it present: SetEngineConfigJSON gave a config")
	}
	if got := int64Attr(rec, "tokens.output"); got != 20 {
		t.Errorf("tokens.output = %d, want 20", got)
	}
	if got := int64Attr(rec, "tokens.reasoning"); got != 5 {
		t.Errorf("tokens.reasoning = %d, want 5", got)
	}
}

// hostFacts surfaces time.cg_engine_ms when core/accounting has a stashed engine duration for
// pctx (the cross-boundary stash core/plugins/contextguru's OnRequest fills via
// accounting.SetCGEngineDurationMS), and leaves it absent when nothing stashed one -- same "nil
// means didn't run" convention as the package's other optional timing fields.
func TestTimingFacts_CGEngineMS(t *testing.T) {
	t.Run("absent when the engine never ran", func(t *testing.T) {
		pctx := &pipeline.Context{StartedAt: time.Now()}
		tf := hostFacts(pctx, nil, time.Now(), false).Timing
		if tf.CGEngineMS != nil {
			t.Errorf("CGEngineMS = %v, want nil", *tf.CGEngineMS)
		}
	})

	t.Run("present when OnRequest stashed a duration", func(t *testing.T) {
		pctx := &pipeline.Context{StartedAt: time.Now()}
		accounting.SetCGEngineDurationMS(pctx, 42)
		tf := hostFacts(pctx, nil, time.Now(), false).Timing
		if tf.CGEngineMS == nil {
			t.Fatal("CGEngineMS is nil, want 42")
		}
		if *tf.CGEngineMS != 42 {
			t.Errorf("CGEngineMS = %d, want 42", *tf.CGEngineMS)
		}
	})
}

// TestAccountant_EmitsCacheHostPhase checks that emitRequestEvent sends cache.host_phase
// (accountant/events §6.8, context-guru#1912) when core/plugins/contextguru's OnRequest stashed
// a verdict via accounting.SetHostPhase, for each of the three strings apply.HostCachePhase can
// give -- cold, hot and unknown (an "unknown" verdict is still a verdict the engine produced, so
// it is sent, not left absent) -- and that the attribute is absent when nothing stashed one, the
// same "no Trace, no field" case as a request the engine never ran on (bypass, no session
// identity, no pipe/body).
func TestAccountant_EmitsCacheHostPhase(t *testing.T) {
	for _, phase := range []string{"cold", "hot", "unknown"} {
		t.Run(phase, func(t *testing.T) {
			emitter, logger := testEventsEmitter(t)
			acct := &eventFactsAcct{
				facts:    accounting.RequestFacts{Meta: accountant.RequestMeta{RequestID: "r1", Session: "s1"}, Thread: accountant.Thread{ID: "main"}},
				result:   accountant.Result{},
				computed: true,
			}
			p := NewInferenceParser()
			p.acct = acct
			p.events = emitter

			pctx := &pipeline.Context{Path: "/v1/messages", ResponseHeaders: http.Header{}, StatusCode: 200, StartedAt: time.Now()}
			accounting.SetHostPhase(pctx, phase)
			pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "claude-sonnet-4-5", InputTokens: 100, OutputTokens: 20, FinishReason: "end_turn"}

			p.accountant(pctx, settle.Settled{})
			p.OnFinish(context.Background(), pctx)

			if len(logger.records) != 1 {
				t.Fatalf("Emitter got %d records, want 1", len(logger.records))
			}
			rec := logger.records[0]
			got, ok := stringAttr(rec, "cache.host_phase")
			if !ok || got != phase {
				t.Errorf("cache.host_phase = %q, ok=%v, want %q", got, ok, phase)
			}
		})
	}

	t.Run("absent when the engine never ran", func(t *testing.T) {
		emitter, logger := testEventsEmitter(t)
		acct := &eventFactsAcct{
			facts:    accounting.RequestFacts{Meta: accountant.RequestMeta{RequestID: "r1", Session: "s1"}, Thread: accountant.Thread{ID: "main"}},
			result:   accountant.Result{},
			computed: true,
		}
		p := NewInferenceParser()
		p.acct = acct
		p.events = emitter

		pctx := &pipeline.Context{Path: "/v1/messages", ResponseHeaders: http.Header{}, StatusCode: 200, StartedAt: time.Now()}
		pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "claude-sonnet-4-5", InputTokens: 100, OutputTokens: 20, FinishReason: "end_turn"}

		p.accountant(pctx, settle.Settled{})
		p.OnFinish(context.Background(), pctx)

		if len(logger.records) != 1 {
			t.Fatalf("Emitter got %d records, want 1", len(logger.records))
		}
		rec := logger.records[0]
		if hasAttr(rec, "cache.host_phase") {
			t.Error("cache.host_phase is present, want absent: nothing called SetHostPhase")
		}
	})
}

// hostFacts surfaces time.tz_offset_min only when local is true (context-guru#1911): a laptop
// install started from ~/.cortex (plugins.Deps.LocalInstall, SetLocalInstall) can say the
// request's own zone says something about the user; a hosted or central Cortex, or one that has
// not decided, must not. pctx.StartedAt carries a fixed non-UTC zone here so the test would catch
// a regression to time.Now()'s zone (which may be UTC on CI) reading as coincidentally absent.
func TestTimingFacts_TZOffsetMin(t *testing.T) {
	start := time.Date(2026, 7, 1, 12, 0, 0, 0, time.FixedZone("x", 330*60)) // UTC+5:30

	t.Run("local install: offset present", func(t *testing.T) {
		pctx := &pipeline.Context{StartedAt: start}
		tf := hostFacts(pctx, nil, time.Now(), true).Timing
		if tf.TZOffsetMin == nil {
			t.Fatal("TZOffsetMin is nil, want 330")
		}
		if *tf.TZOffsetMin != 330 {
			t.Errorf("TZOffsetMin = %d, want 330", *tf.TZOffsetMin)
		}
	})

	t.Run("not a local install: absent", func(t *testing.T) {
		pctx := &pipeline.Context{StartedAt: start}
		tf := hostFacts(pctx, nil, time.Now(), false).Timing
		if tf.TZOffsetMin != nil {
			t.Errorf("TZOffsetMin = %v, want nil: not a local install", *tf.TZOffsetMin)
		}
	})
}

// noopAccountant satisfies pipeline.RequestAccountant with no-op hooks. It exists so
// Pipeline.Run populates pctx's unexported clientBody field (pipeline.Context.ClientBody's own
// doc comment: "kept by Pipeline.Run only when the pipeline has an accountant") -- running a
// bare Pipeline with it set is the only way this package, outside package pipeline, can give a
// test pctx a ClientBody at all.
type noopAccountant struct{}

func (noopAccountant) RequestStart(*pipeline.Context)  {}
func (noopAccountant) RequestEnd(*pipeline.Context)    {}
func (noopAccountant) RequestFinish(*pipeline.Context) {}

// TestAccountant_EmitsMessageShapeCounts checks that emitRequestEvent fills body.in.* and
// body.out.* with the §6.5 message-shape counts (events_shape.go) from pctx.ClientBody() and
// pctx.Body: a body of one user text message gives msg.user=1 and blk.text=1 on both copies here
// -- a minimal wiring check; the shape-counting rules themselves have their own worked-example
// tests in events_shape_test.go.
func TestAccountant_EmitsMessageShapeCounts(t *testing.T) {
	emitter, logger := testEventsEmitter(t)
	acct := &eventFactsAcct{
		facts: accounting.RequestFacts{
			Meta:   accountant.RequestMeta{RequestID: "r1", Session: "s1", Model: "claude-sonnet-4-5"},
			Thread: accountant.Thread{ID: "main"},
		},
		result:   accountant.Result{},
		computed: true,
	}
	p := NewInferenceParser()
	p.acct = acct
	p.events = emitter

	body := []byte(`{"messages":[{"role":"user","content":"hi"}]}`)
	pctx := &pipeline.Context{
		Path:            "/v1/messages",
		Body:            body,
		ResponseHeaders: http.Header{},
		StatusCode:      200,
		StartedAt:       time.Now(),
	}
	pl, err := pipeline.New(nil, pipeline.WithAccountant(noopAccountant{}))
	if err != nil {
		t.Fatalf("pipeline.New: %v", err)
	}
	if act := pl.Run(context.Background(), pctx); act.Type != pipeline.Continue {
		t.Fatalf("Run: action = %v, want Continue", act.Type)
	}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{
		Model: "claude-sonnet-4-5", InputTokens: 100, OutputTokens: 20, FinishReason: "end_turn",
	}

	p.accountant(pctx, settle.Settled{})
	p.OnFinish(context.Background(), pctx)

	if len(logger.records) != 1 {
		t.Fatalf("Emitter got %d records, want 1", len(logger.records))
	}
	rec := logger.records[0]
	for _, prefix := range []string{"body.in", "body.out"} {
		if got := int64Attr(rec, prefix+".msg.user"); got != 1 {
			t.Errorf("%s.msg.user = %d, want 1", prefix, got)
		}
		if got := int64Attr(rec, prefix+".blk.text"); got != 1 {
			t.Errorf("%s.blk.text = %d, want 1", prefix, got)
		}
	}
}

// TestAccountant_EmitsClientBodyCounts checks that emitRequestEvent fills body.in's A-sourced
// counts (clientBodyFacts, events_shape.go) from the same pctx.ClientBody() bytes
// TestAccountant_EmitsMessageShapeCounts already checks the H-sourced msg.*/blk.* shape from
// (context-guru#1833: these used to come back 0, because this call site built req.Client from no
// bytes at all).
func TestAccountant_EmitsClientBodyCounts(t *testing.T) {
	emitter, logger := testEventsEmitter(t)
	acct := &eventFactsAcct{
		facts: accounting.RequestFacts{
			Meta:   accountant.RequestMeta{RequestID: "r1", Session: "s1", Model: "claude-sonnet-4-5"},
			Thread: accountant.Thread{ID: "main"},
		},
		result:   accountant.Result{},
		computed: true,
	}
	p := NewInferenceParser()
	p.acct = acct
	p.events = emitter

	body := []byte(`{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"hey"}]}`)
	pctx := &pipeline.Context{
		Path:            "/v1/messages",
		Body:            body,
		ResponseHeaders: http.Header{},
		StatusCode:      200,
		StartedAt:       time.Now(),
	}
	pl, err := pipeline.New(nil, pipeline.WithAccountant(noopAccountant{}))
	if err != nil {
		t.Fatalf("pipeline.New: %v", err)
	}
	if act := pl.Run(context.Background(), pctx); act.Type != pipeline.Continue {
		t.Fatalf("Run: action = %v, want Continue", act.Type)
	}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{
		Model: "claude-sonnet-4-5", InputTokens: 100, OutputTokens: 20, FinishReason: "end_turn",
	}

	p.accountant(pctx, settle.Settled{})
	p.OnFinish(context.Background(), pctx)

	if len(logger.records) != 1 {
		t.Fatalf("Emitter got %d records, want 1", len(logger.records))
	}
	rec := logger.records[0]
	if got := int64Attr(rec, "body.in.messages.count"); got != 2 {
		t.Errorf("body.in.messages.count = %d, want 2", got)
	}
	if got := int64Attr(rec, "body.in.messages.bytes"); got == 0 {
		t.Error("body.in.messages.bytes = 0, want > 0")
	}
}

// TestAccountant_EmitsProjectHash checks the end-to-end wiring (emitRequestEvent -> hostFacts ->
// the Emitter) for project_hash (cortex#2647): present when the client's own body states a
// working directory, absent when it does not.
func TestAccountant_EmitsProjectHash(t *testing.T) {
	newPctx := func(body []byte) *pipeline.Context {
		pctx := &pipeline.Context{
			Path:            "/v1/messages",
			Body:            body,
			ResponseHeaders: http.Header{},
			StatusCode:      200,
			StartedAt:       time.Now(),
		}
		pl, err := pipeline.New(nil, pipeline.WithAccountant(noopAccountant{}))
		if err != nil {
			t.Fatalf("pipeline.New: %v", err)
		}
		if act := pl.Run(context.Background(), pctx); act.Type != pipeline.Continue {
			t.Fatalf("Run: action = %v, want Continue", act.Type)
		}
		pctx.Extensions.Inference = &pipeline.InferenceExtension{
			Model: "claude-sonnet-4-5", InputTokens: 100, OutputTokens: 20, FinishReason: "end_turn",
		}
		return pctx
	}

	t.Run("present", func(t *testing.T) {
		emitter, logger := testEventsEmitter(t)
		p := NewInferenceParser()
		p.acct = &eventFactsAcct{
			facts: accounting.RequestFacts{
				Meta:   accountant.RequestMeta{RequestID: "r1", Session: "s1", Model: "claude-sonnet-4-5"},
				Thread: accountant.Thread{ID: "main"},
			},
			result:   accountant.Result{},
			computed: true,
		}
		p.events = emitter

		body := []byte(`{"messages":[{"role":"user","content":"Primary working directory: /Users/dev/myproj\n\nhi"}]}`)
		pctx := newPctx(body)

		p.accountant(pctx, settle.Settled{})
		p.OnFinish(context.Background(), pctx)

		if len(logger.records) != 1 {
			t.Fatalf("Emitter got %d records, want 1", len(logger.records))
		}
		if !hasAttr(logger.records[0], "project_hash") {
			t.Error("project_hash is absent, want it present: the client body states a working directory")
		}
	})

	t.Run("absent", func(t *testing.T) {
		emitter, logger := testEventsEmitter(t)
		p := NewInferenceParser()
		p.acct = &eventFactsAcct{
			facts: accounting.RequestFacts{
				Meta:   accountant.RequestMeta{RequestID: "r1", Session: "s1", Model: "claude-sonnet-4-5"},
				Thread: accountant.Thread{ID: "main"},
			},
			result:   accountant.Result{},
			computed: true,
		}
		p.events = emitter

		body := []byte(`{"messages":[{"role":"user","content":"hi"}]}`)
		pctx := newPctx(body)

		p.accountant(pctx, settle.Settled{})
		p.OnFinish(context.Background(), pctx)

		if len(logger.records) != 1 {
			t.Fatalf("Emitter got %d records, want 1", len(logger.records))
		}
		if hasAttr(logger.records[0], "project_hash") {
			t.Error("project_hash is present, want it absent: the client body states no working directory")
		}
	})
}

// TestAccountant_EmitsUserHash checks user_hash (§5 order, context-guru#1908/accountant#260):
// absent with no Identity and a body that names no person; present (from the metadata.user_id
// device-id fallback) with no Identity and a device id; and still Identity.Subject() when both
// are present, never the body's fallback.
func TestAccountant_EmitsUserHash(t *testing.T) {
	newPctx := func(body []byte, identity pipeline.Identity) *pipeline.Context {
		pctx := &pipeline.Context{
			Path:            "/v1/messages",
			Body:            body,
			ResponseHeaders: http.Header{},
			StatusCode:      200,
			StartedAt:       time.Now(),
			Identity:        identity,
		}
		pl, err := pipeline.New(nil, pipeline.WithAccountant(noopAccountant{}))
		if err != nil {
			t.Fatalf("pipeline.New: %v", err)
		}
		if act := pl.Run(context.Background(), pctx); act.Type != pipeline.Continue {
			t.Fatalf("Run: action = %v, want Continue", act.Type)
		}
		pctx.Extensions.Inference = &pipeline.InferenceExtension{
			Model: "claude-sonnet-4-5", InputTokens: 100, OutputTokens: 20, FinishReason: "end_turn",
		}
		return pctx
	}
	emit := func(t *testing.T, pctx *pipeline.Context) log.Record {
		t.Helper()
		emitter, logger := testEventsEmitter(t)
		p := NewInferenceParser()
		p.acct = &eventFactsAcct{
			facts: accounting.RequestFacts{
				Meta:   accountant.RequestMeta{RequestID: "r1", Session: "s1", Model: "claude-sonnet-4-5"},
				Thread: accountant.Thread{ID: "main"},
			},
			result:   accountant.Result{},
			computed: true,
		}
		p.events = emitter
		p.accountant(pctx, settle.Settled{})
		p.OnFinish(context.Background(), pctx)
		if len(logger.records) != 1 {
			t.Fatalf("Emitter got %d records, want 1", len(logger.records))
		}
		return logger.records[0]
	}
	// userHash gives rec's user_hash attribute, fatal if absent -- so a test that compares values
	// cannot pass on two absent hashes reading as "equal".
	userHash := func(t *testing.T, rec log.Record) string {
		t.Helper()
		v, ok := stringAttr(rec, "user_hash")
		if !ok {
			t.Fatal("user_hash is absent, want it present")
		}
		return v
	}

	deviceBody := []byte(`{"messages":[{"role":"user","content":"hi"}],"metadata":{"user_id":"{\"device_id\":\"dev-1\",\"account_uuid\":\"\",\"session_id\":\"s\"}"}}`)

	t.Run("absent with no identity and no metadata.user_id", func(t *testing.T) {
		body := []byte(`{"messages":[{"role":"user","content":"hi"}]}`)
		rec := emit(t, newPctx(body, nil))
		if hasAttr(rec, "user_hash") {
			t.Error("user_hash is present, want it absent: no Identity and no metadata.user_id")
		}
	})

	deviceHash := ""
	t.Run("present from metadata.user_id device_id fallback", func(t *testing.T) {
		rec := emit(t, newPctx(deviceBody, nil))
		deviceHash = userHash(t, rec)
	})

	aliceHash := ""
	t.Run("Identity.Subject, no body", func(t *testing.T) {
		rec := emit(t, newPctx(nil, pipeline.SubjectIdentity("alice")))
		aliceHash = userHash(t, rec)
	})

	t.Run("Identity.Subject wins over metadata.user_id", func(t *testing.T) {
		rec := emit(t, newPctx(deviceBody, pipeline.SubjectIdentity("alice")))
		got := userHash(t, rec)
		// The review's suggestion (cortex PR#2665): a bare presence check cannot tell
		// Identity.Subject() apart from the body fallback, since both hash to something. Compare
		// the value instead: with both an Identity and a device_id-carrying body, the result must
		// be exactly the Subject's own hash (aliceHash, computed above with no body at all), never
		// deviceHash (computed above from the very same body with no Identity).
		if got != aliceHash {
			t.Errorf("user_hash = %q, want %q (Identity.Subject()'s hash, from the no-body case above)", got, aliceHash)
		}
		if got == deviceHash {
			t.Errorf("user_hash = %q, want it to differ from the device_id fallback's hash %q: Identity.Subject() must win, not just be present", got, deviceHash)
		}
	})

	// clawgenti review nit on cortex PR#2665: an Identity that answers "" (SubjectIdentity(""),
	// for example an auth plugin that ran but found no subject) must not win over the body
	// fallback -- userHashFor already treats an empty Subject() the same as no Identity at all,
	// but this case had no test of its own.
	t.Run("Identity.Subject empty falls back to metadata.user_id", func(t *testing.T) {
		rec := emit(t, newPctx(deviceBody, pipeline.SubjectIdentity("")))
		if got := userHash(t, rec); got != deviceHash {
			t.Errorf("user_hash = %q, want %q (the device_id fallback's hash, from the no-identity case above)", got, deviceHash)
		}
	})
}

// TestAccountant_EmitsTriggerKind checks that emitRequestEvent fills trigger.kind/.basis
// (triggerInput, events_shape.go; p.triggers.Classify) from the same pctx.ClientBody() bytes
// clientBodyFacts already parsed -- context-guru#1833's trigger.kind follow-up.
func TestAccountant_EmitsTriggerKind(t *testing.T) {
	emitter, logger := testEventsEmitter(t)
	acct := &eventFactsAcct{
		facts: accounting.RequestFacts{
			Meta:   accountant.RequestMeta{RequestID: "r1", Session: "s1", Model: "claude-sonnet-4-5"},
			Thread: accountant.Thread{ID: "main"},
		},
		result:   accountant.Result{},
		computed: true,
	}
	p := NewInferenceParser()
	p.acct = acct
	p.events = emitter

	body := []byte(`{"messages":[
		{"role":"assistant","content":[{"type":"tool_use","id":"tu_1","name":"Bash","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_1","content":"ok"}]}
	]}`)
	pctx := &pipeline.Context{
		Path:            "/v1/messages",
		Body:            body,
		ResponseHeaders: http.Header{},
		StatusCode:      200,
		StartedAt:       time.Now(),
	}
	pl, err := pipeline.New(nil, pipeline.WithAccountant(noopAccountant{}))
	if err != nil {
		t.Fatalf("pipeline.New: %v", err)
	}
	if act := pl.Run(context.Background(), pctx); act.Type != pipeline.Continue {
		t.Fatalf("Run: action = %v, want Continue", act.Type)
	}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{
		Model: "claude-sonnet-4-5", InputTokens: 100, OutputTokens: 20, FinishReason: "end_turn",
	}

	p.accountant(pctx, settle.Settled{})
	p.OnFinish(context.Background(), pctx)

	if len(logger.records) != 1 {
		t.Fatalf("Emitter got %d records, want 1", len(logger.records))
	}
	rec := logger.records[0]
	if got, ok := stringAttr(rec, "trigger.kind"); !ok || got != "tool_result" {
		t.Errorf("trigger.kind = %q, ok=%v, want tool_result", got, ok)
	}
	if got, ok := stringAttr(rec, "trigger.basis"); !ok || got != "structure" {
		t.Errorf("trigger.basis = %q, ok=%v, want structure", got, ok)
	}
}

// TestAccountant_TriggerKindIgnoresAccountingThreadParent checks that trigger.kind's hasParent
// comes from pctx.ThreadInherits(), not from the accounting Thread.Parent -- a header-named
// subagent thread sets Thread.Parent on EVERY one of its requests (core/accounting.ThreadOf's own
// default rule), so using it directly would report subagent_start on every request of such a
// thread, not only its first. Here Thread.Parent is set but ThreadInherits is not (as on a
// subagent thread's second-or-later request), so the tool_result body still classifies as
// tool_result, not subagent_start.
func TestAccountant_TriggerKindIgnoresAccountingThreadParent(t *testing.T) {
	emitter, logger := testEventsEmitter(t)
	acct := &eventFactsAcct{
		facts: accounting.RequestFacts{
			Meta:   accountant.RequestMeta{RequestID: "r1", Session: "s1", Model: "claude-sonnet-4-5"},
			Thread: accountant.Thread{ID: "subagent-1", Parent: "main"},
		},
		result:   accountant.Result{},
		computed: true,
	}
	p := NewInferenceParser()
	p.acct = acct
	p.events = emitter

	body := []byte(`{"messages":[
		{"role":"assistant","content":[{"type":"tool_use","id":"tu_1","name":"Bash","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_1","content":"ok"}]}
	]}`)
	pctx := &pipeline.Context{
		Path:            "/v1/messages",
		Body:            body,
		ResponseHeaders: http.Header{},
		StatusCode:      200,
		StartedAt:       time.Now(),
	}
	pl, err := pipeline.New(nil, pipeline.WithAccountant(noopAccountant{}))
	if err != nil {
		t.Fatalf("pipeline.New: %v", err)
	}
	if act := pl.Run(context.Background(), pctx); act.Type != pipeline.Continue {
		t.Fatalf("Run: action = %v, want Continue", act.Type)
	}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{
		Model: "claude-sonnet-4-5", InputTokens: 100, OutputTokens: 20, FinishReason: "end_turn",
	}

	p.accountant(pctx, settle.Settled{})
	p.OnFinish(context.Background(), pctx)

	if len(logger.records) != 1 {
		t.Fatalf("Emitter got %d records, want 1", len(logger.records))
	}
	rec := logger.records[0]
	if got, ok := stringAttr(rec, "trigger.kind"); !ok || got != "tool_result" {
		t.Errorf("trigger.kind = %q, ok=%v, want tool_result", got, ok)
	}
}

// With no accounting host (accounting off), the accountant method returns immediately and no
// event is built, even with an Emitter set.
func TestAccountant_NoAccountingHostEmitsNothing(t *testing.T) {
	emitter, logger := testEventsEmitter(t)
	p := NewInferenceParser()
	p.events = emitter

	pctx := &pipeline.Context{Path: "/v1/messages", ResponseHeaders: http.Header{}, StatusCode: 200}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "claude-sonnet-4-5", InputTokens: 100}

	p.accountant(pctx, settle.Settled{})
	p.OnFinish(context.Background(), pctx)

	if len(logger.records) != 0 {
		t.Errorf("Emitter got %d records with no accounting host, want 0", len(logger.records))
	}
}

// x.thread_kind (context-guru#1916): the request event classifies from pctx's accounting thread
// (threadkind.Of), read live here (emitRequestEvent's own doc comment). This declares the extra
// with events.WithExtra/events.Enum directly, using only threadkind's own local constants: this
// package must not import github.com/rossoctl/context-guru/cgevents (threadkind's own package doc
// says why -- cortex#2666 review), not even from a test file, since go mod tidy's dependency walk
// for a module with no context-guru engine at all (cmd/agentop, scripts/readme-demo) can still
// reach this package's test imports through core/plugins' own test scaffolding.
func TestAccountant_EmitsThreadKind(t *testing.T) {
	declareThreadKind := events.WithExtra(threadkind.ExtraKey,
		events.Enum(threadkind.KindMain, threadkind.KindAgent, threadkind.KindPrefix))
	cases := []struct {
		name  string
		setup func(pctx *pipeline.Context)
		want  string
	}{
		{"primary thread", func(*pipeline.Context) {}, threadkind.KindMain},
		{"subagent header, no accounting thread named", func(pctx *pipeline.Context) {
			pctx.Headers = http.Header{}
			pctx.Headers.Set(pipeline.ClaudeCodeAgentIDHeader, "a1a2e3")
		}, threadkind.KindAgent},
		{"accounting thread named by prefix continuity", func(pctx *pipeline.Context) {
			pctx.SetAccountingThread("p:abc123", "main")
		}, threadkind.KindPrefix},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			emitter, logger := testEventsEmitter(t, declareThreadKind)
			acct := &eventFactsAcct{
				facts: accounting.RequestFacts{
					Meta:   accountant.RequestMeta{RequestID: "r1", Session: "s1", Model: "claude-sonnet-4-5"},
					Thread: accountant.Thread{ID: "main"},
				},
				result:   accountant.Result{},
				computed: true,
			}
			p := NewInferenceParser()
			p.acct = acct
			p.events = emitter

			pctx := &pipeline.Context{Path: "/v1/messages", ResponseHeaders: http.Header{}, StatusCode: 200, StartedAt: time.Now()}
			pctx.Extensions.Inference = &pipeline.InferenceExtension{
				Model: "claude-sonnet-4-5", InputTokens: 100, OutputTokens: 20, FinishReason: "end_turn",
			}
			c.setup(pctx)

			p.accountant(pctx, settle.Settled{})
			p.OnFinish(context.Background(), pctx)

			if len(logger.records) != 1 {
				t.Fatalf("Emitter got %d records, want 1", len(logger.records))
			}
			got, ok := stringAttr(logger.records[0], "x.cortex.thread_kind")
			if !ok {
				t.Fatalf("x.cortex.thread_kind is absent")
			}
			if got != c.want {
				t.Errorf("x.cortex.thread_kind = %q, want %q", got, c.want)
			}
		})
	}
}

// decodePluginsAttr decodes the "plugins" string attribute (encodePlugins' JSON list) out of r. It
// fails the test if the attribute is absent or not valid JSON.
func decodePluginsAttr(t *testing.T, r log.Record) []map[string]any {
	t.Helper()
	raw, ok := stringAttr(r, "plugins")
	if !ok {
		t.Fatalf("plugins attribute is absent")
	}
	var out []map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("plugins JSON: %v", err)
	}
	return out
}

// With no Invocations at all (no plugin ran on this request, or ran but recorded nothing),
// pluginFacts returns nil, and the emitted event carries no "plugins" attribute at all (E4) --
// not an empty list.
func TestPluginFacts_NoInvocationsIsAbsent(t *testing.T) {
	pctx := &pipeline.Context{}
	if got := pluginFacts(pctx); got != nil {
		t.Errorf("pluginFacts(no Invocations) = %v, want nil", got)
	}

	emitter, logger := testEventsEmitter(t)
	acct := &eventFactsAcct{
		facts:    accounting.RequestFacts{Meta: accountant.RequestMeta{RequestID: "r1", Session: "s1"}},
		computed: true,
	}
	p := NewInferenceParser()
	p.acct = acct
	p.events = emitter

	pctx = &pipeline.Context{Path: "/v1/messages", ResponseHeaders: http.Header{}, StatusCode: 200, StartedAt: time.Now()}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "claude-sonnet-4-5", InputTokens: 1}

	p.accountant(pctx, settle.Settled{})
	p.OnFinish(context.Background(), pctx)

	if len(logger.records) != 1 {
		t.Fatalf("Emitter got %d records, want 1", len(logger.records))
	}
	if hasAttr(logger.records[0], "plugins") {
		t.Error(`"plugins" attribute present with no Invocations, want absent`)
	}
}

// A gate plugin's deny is carried verbatim as action "deny" (§6.9.4: "Invocation.Action,
// including deny"), on the inbound/request side, with Mutated false: a deny never writes a body.
func TestPluginFacts_Deny(t *testing.T) {
	pctx := &pipeline.Context{}
	pctx.Extensions.Invocations = &pipeline.Invocations{
		Inbound: []pipeline.Invocation{
			{Plugin: "guard", Action: pipeline.ActionDeny, Reason: "blocked", Phase: pipeline.InvocationPhaseRequest},
		},
	}

	got := pluginFacts(pctx)
	if len(got) != 1 {
		t.Fatalf("pluginFacts = %d entries, want 1", len(got))
	}
	f := got[0]
	if f.Name != "guard" || f.Direction != "inbound" || f.Phase != "request" {
		t.Errorf("Name/Direction/Phase = %q/%q/%q, want guard/inbound/request", f.Name, f.Direction, f.Phase)
	}
	if f.Action != "deny" {
		t.Errorf("Action = %q, want deny", f.Action)
	}
	if f.Reason != "blocked" {
		t.Errorf("Reason = %q, want blocked", f.Reason)
	}
	if f.Mutated {
		t.Error("Mutated = true for a deny, want false")
	}
}

// Direction and Phase are independent (the bug this test guards against, from the #2549 review):
// the forward proxy's own Direction is always Outbound, yet it dispatches both OnRequest
// (Phase=request) and OnResponse (Phase=response) on that one bucket. A request-phase
// context-guru modify recorded on an Outbound pctx must read back phase "request", not
// "response" -- phase must come from Invocation.Phase, never from which bucket it is in.
func TestPluginFacts_PhaseIndependentOfDirection(t *testing.T) {
	pctx := &pipeline.Context{Direction: pipeline.Outbound}
	pctx.SetCurrentPlugin("context-guru", pipeline.InvocationPhaseRequest)
	pctx.Record(pipeline.Invocation{Action: pipeline.ActionModify, Reason: "compacted"})

	got := pluginFacts(pctx)
	if len(got) != 1 {
		t.Fatalf("pluginFacts = %d entries, want 1", len(got))
	}
	f := got[0]
	if f.Direction != "outbound" {
		t.Errorf("Direction = %q, want outbound", f.Direction)
	}
	if f.Phase != "request" {
		t.Errorf("Phase = %q, want request (Invocation.Phase, not Direction-derived)", f.Phase)
	}
}

// One direction's bucket holds entries from both dispatches -- a request-phase entry and a
// response-phase entry on the same Outbound bucket, the realistic shape (Inbound and Outbound
// are never both populated on one pctx, model.Invocations' own doc comment). The plugin that
// wrote the body on the request phase (its own semantic Invocation, plus the framework's
// modify/"body_rewritten" record SetBody appends for it) gets Mutated=true on BOTH of its
// request-phase entries; its own response-phase entry for the same plugin name must NOT read
// Mutated=true -- mutatedWriters keys on (plugin, phase), not plugin alone.
func TestPluginFacts_MutationDoesNotCrossPhases(t *testing.T) {
	pctx := &pipeline.Context{}
	pctx.Extensions.Invocations = &pipeline.Invocations{
		Outbound: []pipeline.Invocation{
			{Plugin: "redactor", Action: pipeline.ActionModify, Reason: "pii_redacted", Phase: pipeline.InvocationPhaseRequest},
			{Plugin: "redactor", Action: pipeline.ActionModify, Reason: "body_rewritten", Phase: pipeline.InvocationPhaseRequest},
			{Plugin: "redactor", Action: pipeline.ActionObserve, Reason: "checked", Phase: pipeline.InvocationPhaseResponse},
			{Plugin: "guardrail", Action: pipeline.ActionModify, Reason: "body_rewritten", Shadow: true, Late: true, Phase: pipeline.InvocationPhaseResponse},
		},
	}

	got := pluginFacts(pctx)
	if len(got) != 4 {
		t.Fatalf("pluginFacts = %d entries, want 4", len(got))
	}
	for _, f := range got[:2] {
		if f.Direction != "outbound" || f.Phase != "request" {
			t.Errorf("request-phase entry Direction/Phase = %q/%q, want outbound/request", f.Direction, f.Phase)
		}
		if f.Name != "redactor" {
			t.Errorf("request-phase entry Name = %q, want redactor", f.Name)
		}
		if !f.Mutated {
			t.Errorf("request-phase entry (reason %q) Mutated = false, want true: redactor wrote the body on this phase", f.Reason)
		}
	}
	redactorResponse := got[2]
	if redactorResponse.Direction != "outbound" || redactorResponse.Phase != "response" {
		t.Errorf("response-phase entry Direction/Phase = %q/%q, want outbound/response", redactorResponse.Direction, redactorResponse.Phase)
	}
	if redactorResponse.Mutated {
		t.Error("redactor response-phase entry Mutated = true, want false: redactor only wrote the body on the request phase")
	}
	guardrail := got[3]
	if guardrail.Direction != "outbound" || guardrail.Phase != "response" {
		t.Errorf("guardrail entry Direction/Phase = %q/%q, want outbound/response", guardrail.Direction, guardrail.Phase)
	}
	if !guardrail.Shadow || !guardrail.Late {
		t.Errorf("guardrail entry Shadow/Late = %v/%v, want true/true", guardrail.Shadow, guardrail.Late)
	}
	if guardrail.Mutated {
		t.Error("guardrail shadow entry Mutated = true, want false: a shadow write never took effect")
	}
}

// emitRequestEvent wires pluginFacts' output through to the emitted record's "plugins" attribute,
// end to end.
func TestAccountant_EmitsPlugins(t *testing.T) {
	emitter, logger := testEventsEmitter(t)
	acct := &eventFactsAcct{
		facts:    accounting.RequestFacts{Meta: accountant.RequestMeta{RequestID: "r1", Session: "s1"}},
		computed: true,
	}
	p := NewInferenceParser()
	p.acct = acct
	p.events = emitter

	pctx := &pipeline.Context{Path: "/v1/messages", ResponseHeaders: http.Header{}, StatusCode: 200, StartedAt: time.Now()}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "claude-sonnet-4-5", InputTokens: 1}
	pctx.Extensions.Invocations = &pipeline.Invocations{
		Inbound: []pipeline.Invocation{
			{Plugin: "guard", Action: pipeline.ActionDeny, Reason: "blocked", Phase: pipeline.InvocationPhaseRequest},
		},
	}

	p.accountant(pctx, settle.Settled{})
	p.OnFinish(context.Background(), pctx)

	if len(logger.records) != 1 {
		t.Fatalf("Emitter got %d records, want 1", len(logger.records))
	}
	out := decodePluginsAttr(t, logger.records[0])
	if len(out) != 1 {
		t.Fatalf("plugins = %d entries, want 1", len(out))
	}
	// No WithNames in testEventsEmitter, so the Names{} zero value turns the unlisted plugin
	// name "other" (E1) -- this test checks the wiring reaches the record, not the allowlist,
	// which accountant/events' own plugins_test.go already covers.
	if out[0]["direction"] != "inbound" || out[0]["phase"] != "request" {
		t.Errorf("entry = %v, want direction inbound, phase request", out[0])
	}
	if out[0]["action"] != "deny" {
		t.Errorf(`action = %v, want "deny" (kept verbatim, including deny)`, out[0]["action"])
	}
}

// resp.bytes reaches the event as pctx.ResponseBytes when the request was actually forwarded
// upstream (pctx.UpstreamSentAt set) -- the §6.6 "does not apply when the request was not
// forwarded" rule.
func TestAccountant_RespBytes_WhenForwarded(t *testing.T) {
	emitter, logger := testEventsEmitter(t)
	acct := &eventFactsAcct{
		facts:    accounting.RequestFacts{Meta: accountant.RequestMeta{RequestID: "r1", Session: "s1"}, Thread: accountant.Thread{ID: "main"}},
		computed: true,
	}
	p := NewInferenceParser()
	p.acct = acct
	p.events = emitter

	now := time.Now()
	pctx := &pipeline.Context{
		Path: "/v1/messages", ResponseHeaders: http.Header{}, StatusCode: 200,
		StartedAt: now, UpstreamSentAt: now, ResponseBytes: 1234,
	}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "claude-sonnet-4-5", InputTokens: 100}

	p.accountant(pctx, settle.Settled{})
	p.OnFinish(context.Background(), pctx)

	if len(logger.records) != 1 {
		t.Fatalf("Emitter got %d records, want 1", len(logger.records))
	}
	if got := int64Attr(logger.records[0], "resp.bytes"); got != 1234 {
		t.Errorf("resp.bytes = %d, want 1234", got)
	}
}

// resp.bytes stays absent when the request was never forwarded upstream (UpstreamSentAt zero): a
// denied or pre-upstream-error request leaves pctx.ResponseBytes at its zero value, which is not
// the same as a genuine zero-byte response.
func TestAccountant_RespBytes_AbsentWhenNotForwarded(t *testing.T) {
	emitter, logger := testEventsEmitter(t)
	acct := &eventFactsAcct{
		facts:    accounting.RequestFacts{Meta: accountant.RequestMeta{RequestID: "r1", Session: "s1"}, Thread: accountant.Thread{ID: "main"}},
		computed: true,
	}
	p := NewInferenceParser()
	p.acct = acct
	p.events = emitter

	pctx := &pipeline.Context{
		Path: "/v1/messages", ResponseHeaders: http.Header{}, StatusCode: 403,
		StartedAt: time.Now(),
	}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "claude-sonnet-4-5", InputTokens: 100}

	p.accountant(pctx, settle.Settled{})
	p.OnFinish(context.Background(), pctx)

	if len(logger.records) != 1 {
		t.Fatalf("Emitter got %d records, want 1", len(logger.records))
	}
	if hasAttr(logger.records[0], "resp.bytes") {
		t.Error("resp.bytes is present, want it absent: the request was never forwarded (UpstreamSentAt is zero)")
	}
}

// cost.amount and its siblings reach the event on an API key, modelled from this host's own rate
// table -- never cost.source "gateway".
func TestAccountant_CostAmount_WhenBillingModeAPI(t *testing.T) {
	emitter, logger := testEventsEmitter(t)
	acct := &eventFactsAcct{
		facts: accounting.RequestFacts{
			Meta:   accountant.RequestMeta{RequestID: "r1", Session: "s1", Billing: accountant.Billing{Mode: accountant.BillingAPI}},
			Thread: accountant.Thread{ID: "main"},
		},
		computed: true,
		costFig:  accounting.CostFigure{USD: 0.0123, Estimated: true, Provenance: "bundled", Currency: "usd"},
		costOK:   true,
	}
	p := NewInferenceParser()
	p.acct = acct
	p.events = emitter

	pctx := &pipeline.Context{Path: "/v1/messages", ResponseHeaders: http.Header{}, StatusCode: 200, StartedAt: time.Now()}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "claude-sonnet-4-5", InputTokens: 100, OutputTokens: 20}

	p.accountant(pctx, settle.Settled{})
	p.OnFinish(context.Background(), pctx)

	if len(logger.records) != 1 {
		t.Fatalf("Emitter got %d records, want 1", len(logger.records))
	}
	rec := logger.records[0]
	if got, ok := float64Attr(rec, "cost.amount"); !ok || got != 0.0123 {
		t.Errorf("cost.amount = %v, ok=%v, want 0.0123", got, ok)
	}
	if got, ok := boolAttr(rec, "cost.estimated"); !ok || !got {
		t.Errorf("cost.estimated = %v, ok=%v, want true", got, ok)
	}
	if got, ok := stringAttr(rec, "cost.source"); !ok || got != "modelled" {
		t.Errorf("cost.source = %q, ok=%v, want modelled", got, ok)
	}
	if got, ok := stringAttr(rec, "cost.provenance"); !ok || got != "bundled" {
		t.Errorf("cost.provenance = %q, ok=%v, want bundled", got, ok)
	}
	if got, ok := stringAttr(rec, "cost.currency"); !ok || got != "usd" {
		t.Errorf("cost.currency = %q, ok=%v, want usd", got, ok)
	}
}

// cost.amount stays absent on a subscription login: route.billing_mode is not "api", so §6.7's
// own rule ("Only if ... route.billing_mode is api") keeps it out even though the host's
// RequestCostUSD has a figure.
func TestAccountant_CostAmount_AbsentWhenNotBillingModeAPI(t *testing.T) {
	emitter, logger := testEventsEmitter(t)
	acct := &eventFactsAcct{
		facts: accounting.RequestFacts{
			Meta:   accountant.RequestMeta{RequestID: "r1", Session: "s1", Billing: accountant.Billing{Mode: accountant.BillingSubscription}},
			Thread: accountant.Thread{ID: "main"},
		},
		computed: true,
		costFig:  accounting.CostFigure{USD: 0.0123, Provenance: "bundled", Currency: "usd"},
		costOK:   true,
	}
	p := NewInferenceParser()
	p.acct = acct
	p.events = emitter

	pctx := &pipeline.Context{Path: "/v1/messages", ResponseHeaders: http.Header{}, StatusCode: 200, StartedAt: time.Now()}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "claude-sonnet-4-5", InputTokens: 100}

	p.accountant(pctx, settle.Settled{})
	p.OnFinish(context.Background(), pctx)

	if len(logger.records) != 1 {
		t.Fatalf("Emitter got %d records, want 1", len(logger.records))
	}
	if hasAttr(logger.records[0], "cost.amount") {
		t.Error("cost.amount is present, want it absent: route.billing_mode is subscription, not api")
	}
}

// cost.amount stays absent when RequestCostUSD found no rate to price the request with (ok
// false): no fabricated figure for a model this deployment never priced.
func TestAccountant_CostAmount_AbsentWhenNoPricerFigure(t *testing.T) {
	emitter, logger := testEventsEmitter(t)
	acct := &eventFactsAcct{
		facts: accounting.RequestFacts{
			Meta:   accountant.RequestMeta{RequestID: "r1", Session: "s1", Billing: accountant.Billing{Mode: accountant.BillingAPI}},
			Thread: accountant.Thread{ID: "main"},
		},
		computed: true,
		costOK:   false,
	}
	p := NewInferenceParser()
	p.acct = acct
	p.events = emitter

	pctx := &pipeline.Context{Path: "/v1/messages", ResponseHeaders: http.Header{}, StatusCode: 200, StartedAt: time.Now()}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "claude-sonnet-4-5", InputTokens: 100}

	p.accountant(pctx, settle.Settled{})
	p.OnFinish(context.Background(), pctx)

	if len(logger.records) != 1 {
		t.Fatalf("Emitter got %d records, want 1", len(logger.records))
	}
	if hasAttr(logger.records[0], "cost.amount") {
		t.Error("cost.amount is present, want it absent: RequestCostUSD reported ok=false")
	}
}

// cost.refused carries Cortex's settle.Settled.RejectedReason, mapped to the schema's own
// cost_implausible/usage_implausible spelling.
func TestAccountant_CostRefused_FromRejectedReason(t *testing.T) {
	emitter, logger := testEventsEmitter(t)
	acct := &eventFactsAcct{
		facts:    accounting.RequestFacts{Meta: accountant.RequestMeta{RequestID: "r1", Session: "s1"}, Thread: accountant.Thread{ID: "main"}},
		computed: true,
	}
	p := NewInferenceParser()
	p.acct = acct
	p.events = emitter

	pctx := &pipeline.Context{Path: "/v1/messages", ResponseHeaders: http.Header{}, StatusCode: 200, StartedAt: time.Now()}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "claude-sonnet-4-5", InputTokens: 100}

	p.accountant(pctx, settle.Settled{RejectedReason: event.RejectedImplausible})
	p.OnFinish(context.Background(), pctx)

	if len(logger.records) != 1 {
		t.Fatalf("Emitter got %d records, want 1", len(logger.records))
	}
	if got, ok := stringAttr(logger.records[0], "cost.refused"); !ok || got != "cost_implausible" {
		t.Errorf("cost.refused = %q, ok=%v, want cost_implausible", got, ok)
	}
}

// cost.refused carries "incomplete" when settle.Settled.Incomplete is set, even with no
// RejectedReason -- a kept-but-disclosed figure, not a declined one.
func TestAccountant_CostRefused_FromIncomplete(t *testing.T) {
	emitter, logger := testEventsEmitter(t)
	acct := &eventFactsAcct{
		facts:    accounting.RequestFacts{Meta: accountant.RequestMeta{RequestID: "r1", Session: "s1"}, Thread: accountant.Thread{ID: "main"}},
		computed: true,
	}
	p := NewInferenceParser()
	p.acct = acct
	p.events = emitter

	pctx := &pipeline.Context{Path: "/v1/messages", ResponseHeaders: http.Header{}, StatusCode: 200, StartedAt: time.Now()}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "claude-sonnet-4-5", InputTokens: 100}

	p.accountant(pctx, settle.Settled{Incomplete: true})
	p.OnFinish(context.Background(), pctx)

	if len(logger.records) != 1 {
		t.Fatalf("Emitter got %d records, want 1", len(logger.records))
	}
	if got, ok := stringAttr(logger.records[0], "cost.refused"); !ok || got != "incomplete" {
		t.Errorf("cost.refused = %q, ok=%v, want incomplete", got, ok)
	}
}

// A client body with no "tools" array gives tools.decl_known = true and no tools.decl attribute
// at all (empty, not "unknown" — docs/events/events.md §6.5.2's own tools.decl_known rule).
func TestAccountant_ToolDecls_NoneDeclared(t *testing.T) {
	emitter, logger := testEventsEmitter(t)
	acct := &eventFactsAcct{
		facts:    accounting.RequestFacts{Meta: accountant.RequestMeta{RequestID: "r1", Session: "s1"}, Thread: accountant.Thread{ID: "main"}},
		computed: true,
	}
	p := NewInferenceParser()
	p.acct = acct
	p.events = emitter

	pctx := &pipeline.Context{
		Path:            "/v1/messages",
		Headers:         http.Header{"User-Agent": {"claude-cli/1.2.3 (external, cli)"}},
		ResponseHeaders: http.Header{},
		StatusCode:      200,
		StartedAt:       time.Now(),
		Body:            []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}]}`),
	}
	runInferenceParserOnRequest(t, p, pctx)

	p.accountant(pctx, settle.Settled{})
	p.OnFinish(context.Background(), pctx)

	if len(logger.records) != 1 {
		t.Fatalf("Emitter got %d records, want 1", len(logger.records))
	}
	rec := logger.records[0]
	if got, ok := boolAttr(rec, "tools.decl_known"); !ok || !got {
		t.Errorf("tools.decl_known = %v (ok=%v), want true", got, ok)
	}
	if list := toolDeclsAttr(t, rec); list != nil {
		t.Errorf("tools.decl = %v, want absent (no tools declared)", list)
	}
}

// Several declared tools, across the four §6.5.2 states, exercise the full tools.decl pipeline:
// a built-in name (Read, allowlisted here) is emitted in clear; an MCP name
// (mcp__github__create_issue) is hashed only, never in clear; a custom tool the host's forwarded
// body dropped reads as removed; and a tool the forwarded body carries that the client did not
// name reads as added. Client-declared order is preserved, then the added entry.
func TestAccountant_ToolDecls_StatesAndNameMasking(t *testing.T) {
	emitter, logger := testEventsEmitter(t, events.WithNames(events.Names{BuiltinTools: []string{"Read"}}))
	acct := &eventFactsAcct{
		facts:    accounting.RequestFacts{Meta: accountant.RequestMeta{RequestID: "r1", Session: "s1"}, Thread: accountant.Thread{ID: "main"}},
		computed: true,
	}
	p := NewInferenceParser()
	p.acct = acct
	p.events = emitter

	clientBody := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}],"tools":[` +
		`{"name":"Read","description":"d","input_schema":{"type":"object"}},` +
		`{"name":"mcp__github__create_issue","description":"d","input_schema":{"type":"object"}},` +
		`{"name":"custom_tool","description":"d","input_schema":{"type":"object"}}` +
		`]}`)
	pctx := &pipeline.Context{
		Path:            "/v1/messages",
		Headers:         http.Header{"User-Agent": {"claude-cli/1.2.3 (external, cli)"}},
		ResponseHeaders: http.Header{},
		StatusCode:      200,
		StartedAt:       time.Now(),
		Body:            clientBody,
	}
	runInferenceParserOnRequest(t, p, pctx)

	// Simulate a later plugin's own tool-deferral/filtering pass, the way context-guru's tooldefer
	// mutates pctx.Body during OnRequest: Read is forwarded unchanged (sent), the MCP tool is
	// forwarded with defer_loading (deferred), custom_tool is dropped (removed), and a tool the
	// client never declared is added.
	forwardedBody := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}],"tools":[` +
		`{"name":"Read","description":"d","input_schema":{"type":"object"}},` +
		`{"name":"mcp__github__create_issue","description":"d","input_schema":{"type":"object"},"defer_loading":true},` +
		`{"name":"host_added_tool","description":"d","input_schema":{"type":"object"}}` +
		`]}`)
	if !pctx.SetBody(forwardedBody) {
		t.Fatal("SetBody did not take effect")
	}

	p.accountant(pctx, settle.Settled{})
	p.OnFinish(context.Background(), pctx)

	if len(logger.records) != 1 {
		t.Fatalf("Emitter got %d records, want 1", len(logger.records))
	}
	rec := logger.records[0]
	if got, ok := boolAttr(rec, "tools.decl_known"); !ok || !got {
		t.Errorf("tools.decl_known = %v (ok=%v), want true", got, ok)
	}
	list := toolDeclsAttr(t, rec)
	if len(list) != 4 {
		t.Fatalf("tools.decl has %d entries, want 4: %v", len(list), list)
	}

	read := list[0]
	if got, ok := read["name"]; !ok || got != "Read" {
		t.Errorf("entry 0 (Read) name = %v (ok=%v), want %q", got, ok, "Read")
	}
	if got := read["kind"]; got != "builtin" {
		t.Errorf("entry 0 (Read) kind = %v, want builtin", got)
	}
	if got := read["state"]; got != "sent" {
		t.Errorf("entry 0 (Read) state = %v, want sent", got)
	}

	mcp := list[1]
	if _, ok := mcp["name"]; ok {
		t.Errorf("entry 1 (mcp tool) name: present (%v), want absent — an MCP name never leaves in clear", mcp["name"])
	}
	if _, ok := mcp["id"]; !ok {
		t.Error("entry 1 (mcp tool) id: absent, want present (hashed id still joins across requests)")
	}
	if got := mcp["kind"]; got != "mcp" {
		t.Errorf("entry 1 (mcp tool) kind = %v, want mcp", got)
	}
	if got := mcp["state"]; got != "deferred" {
		t.Errorf("entry 1 (mcp tool) state = %v, want deferred", got)
	}

	removed := list[2]
	if got := removed["kind"]; got != "custom" {
		t.Errorf("entry 2 (custom_tool) kind = %v, want custom", got)
	}
	if got := removed["state"]; got != "removed" {
		t.Errorf("entry 2 (custom_tool) state = %v, want removed", got)
	}

	added := list[3]
	if got := added["state"]; got != "added" {
		t.Errorf("entry 3 (host_added_tool) state = %v, want added", got)
	}
}

// The shared builder gives the same §6.4 durations Cortex measured before: body_read_ms 0 (the body
// is buffered before the clock starts), pipeline_ms t0 to the forward, the rest from the forward,
// and connect_ms absent.
func TestHostFacts_TimingFromPipelinePoints(t *testing.T) {
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	pctx := &pipeline.Context{
		StartedAt:         t0,
		UpstreamSentAt:    t0.Add(30 * time.Millisecond),
		ResponseHeadersAt: t0.Add(230 * time.Millisecond),
		FirstTokenAt:      t0.Add(330 * time.Millisecond),
	}
	tf := hostFacts(pctx, nil, t0.Add(1030*time.Millisecond), false).Timing
	if tf.BodyReadMS != 0 || tf.TotalMS != 1030 {
		t.Errorf("body_read_ms, total_ms = %d, %d, want 0, 1030", tf.BodyReadMS, tf.TotalMS)
	}
	for name, c := range map[string]struct {
		got  *int
		want int
	}{
		"pipeline_ms":     {tf.PipelineMS, 30},
		"ttfb_ms":         {tf.TTFBMS, 200},
		"first_token_ms":  {tf.FirstTokenMS, 300},
		"response_end_ms": {tf.ResponseEndMS, 1000},
	} {
		if c.got == nil || *c.got != c.want {
			t.Errorf("%s = %v, want %d", name, c.got, c.want)
		}
	}
	if tf.ConnectMS != nil {
		t.Errorf("connect_ms = %d, want absent", *tf.ConnectMS)
	}

	// Not forwarded: every duration from the forward is absent.
	tf = hostFacts(&pipeline.Context{StartedAt: t0}, nil, t0.Add(time.Second), false).Timing
	if tf.PipelineMS != nil || tf.TTFBMS != nil || tf.FirstTokenMS != nil || tf.ResponseEndMS != nil {
		t.Errorf("a request that was not forwarded has a duration from the forward: %+v", tf)
	}
}

// providerForHost matches route.provider's enum (identity.go's routeProviders) by exact host, after
// lower-casing and stripping a port. A host this call site does not recognize -- a private gateway,
// a lookalike domain, or anything else -- leaves the result "" (absent), never a guessed "gateway"
// or "other" (routeHostFields' own doc comment).
func TestProviderForHost(t *testing.T) {
	for _, tc := range []struct {
		name, host, want string
	}{
		{"anthropic", "api.anthropic.com", "anthropic"},
		{"openai", "api.openai.com", "openai"},
		{"bedrock", "bedrock-runtime.us-east-1.amazonaws.com", "bedrock"},
		{"bedrock fips", "bedrock-runtime-fips.us-east-1.amazonaws.com", "bedrock"},
		{"vertex unqualified", "aiplatform.googleapis.com", "vertex"},
		{"vertex regional", "us-central1-aiplatform.googleapis.com", "vertex"},
		{"host with port", "api.anthropic.com:443", "anthropic"},
		{"upper case", "API.ANTHROPIC.COM", "anthropic"},
		{"lookalike suffix", "api.anthropic.com.evil.example", ""},
		{"lookalike subdomain", "evilapi.openai.com", ""},
		{"gateway host", "litellm.internal.example", ""},
		{"empty", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := providerForHost(tc.host); got != tc.want {
				t.Errorf("providerForHost(%q) = %q, want %q", tc.host, got, tc.want)
			}
		})
	}
}

// user_hash (IdentityFacts.UserHash) comes from pctx.Identity.Subject() first -- present when an
// auth plugin set one, absent (not a panic) when pctx.Identity is nil and the body names no
// person either (cortex#2631 part 1) -- else from accrec.RawUserKey(cl, pctx.ClientBody()), the
// metadata.user_id fallback (context-guru#1908/accountant#260).
func TestUserHashFor(t *testing.T) {
	if got := userHashFor(&pipeline.Context{}, agent.Client{}); got != "" {
		t.Errorf("userHashFor(nil Identity, no body) = %q, want empty", got)
	}
	pctx := &pipeline.Context{Identity: pipeline.SubjectIdentity("alice")}
	if got := userHashFor(pctx, agent.Client{}); got != "alice" {
		t.Errorf("userHashFor = %q, want alice", got)
	}
}

// provider_request_hash (IdentityFacts.ProviderRequestHash) comes from the provider's own
// response header, in order: request-id (Anthropic), x-request-id (OpenAI), x-amzn-requestid
// (Bedrock). Absent with no response headers at all (cortex#2631 part 1).
func TestProviderRequestHashFor(t *testing.T) {
	cases := []struct {
		name    string
		headers http.Header
		want    string
	}{
		{"no response headers", nil, ""},
		{"empty response headers", http.Header{}, ""},
		{"anthropic request-id", http.Header{"Request-Id": {"req_abc"}}, "req_abc"},
		{"openai x-request-id", http.Header{"X-Request-Id": {"req_openai"}}, "req_openai"},
		{"bedrock x-amzn-requestid", http.Header{"X-Amzn-Requestid": {"req_bedrock"}}, "req_bedrock"},
		{
			"request-id wins over x-request-id",
			http.Header{"Request-Id": {"req_abc"}, "X-Request-Id": {"req_openai"}},
			"req_abc",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pctx := &pipeline.Context{ResponseHeaders: c.headers}
			if got := providerRequestHashFor(pctx); got != c.want {
				t.Errorf("providerRequestHashFor = %q, want %q", got, c.want)
			}
		})
	}
}

// hostFacts fills Identity.ProjectHash (project_hash, hashed by the Emitter, not here) from
// apply.ProjectFor over pctx.ClientBody() -- the pristine body, before any plugin touched it
// (cortex#2647). A Claude Code body that states a working directory in its environment block
// gives the project; a body with no such line leaves it absent, the same "no invented project"
// contract apply.ProjectFor documents.
func TestHostFacts_Project(t *testing.T) {
	runWithClientBody := func(t *testing.T, body []byte) *pipeline.Context {
		t.Helper()
		pctx := &pipeline.Context{Path: "/v1/messages", Body: body}
		pl, err := pipeline.New(nil, pipeline.WithAccountant(noopAccountant{}))
		if err != nil {
			t.Fatalf("pipeline.New: %v", err)
		}
		if act := pl.Run(context.Background(), pctx); act.Type != pipeline.Continue {
			t.Fatalf("Run: action = %v, want Continue", act.Type)
		}
		return pctx
	}

	t.Run("present when the client body states a working directory", func(t *testing.T) {
		body := []byte(`{"messages":[{"role":"user","content":"Primary working directory: /Users/dev/myproj\n\nhi"}]}`)
		pctx := runWithClientBody(t, body)
		ident := hostFacts(pctx, nil, time.Now(), false).Identity
		if ident.ProjectHash != "/Users/dev/myproj" {
			t.Errorf("Identity.ProjectHash = %q, want /Users/dev/myproj", ident.ProjectHash)
		}
	})

	t.Run("absent when the client body states no working directory", func(t *testing.T) {
		body := []byte(`{"messages":[{"role":"user","content":"hi"}]}`)
		pctx := runWithClientBody(t, body)
		ident := hostFacts(pctx, nil, time.Now(), false).Identity
		if ident.ProjectHash != "" {
			t.Errorf("Identity.ProjectHash = %q, want empty", ident.ProjectHash)
		}
	})

	t.Run("reads the pristine body, not a later rewrite", func(t *testing.T) {
		body := []byte(`{"messages":[{"role":"user","content":"Primary working directory: /Users/dev/myproj\n\nhi"}]}`)
		pctx := runWithClientBody(t, body)
		// Simulate the context-guru engine rewriting the forwarded body (e.g. a compaction that
		// replaces the environment block) after the pipeline snapshot pctx.clientBody.
		pctx.Body = []byte(`{"messages":[{"role":"user","content":"hi"}]}`)
		ident := hostFacts(pctx, nil, time.Now(), false).Identity
		if ident.ProjectHash != "/Users/dev/myproj" {
			t.Errorf("Identity.ProjectHash = %q, want /Users/dev/myproj (from ClientBody, not the rewritten Body)", ident.ProjectHash)
		}
	})
}

// routeHostFields reads route.provider off pctx.Host when the request was not redirected.
func TestRouteHostFields_Provider_FromHost(t *testing.T) {
	pctx := &pipeline.Context{Host: "api.anthropic.com"}
	var rf events.RouteFacts
	routeHostFields(&rf, pctx, &model.InferenceExtension{})
	if rf.Provider != "anthropic" {
		t.Errorf("Provider = %q, want anthropic", rf.Provider)
	}
}

// redirectingPlugin is a minimal pipeline.Plugin that redirects every request to target, for
// TestRouteHostFields_Provider_FollowsRedirect below: routeHostFields must read the post-redirect
// host (the same one HostHash hashes), not the host the client named.
type redirectingPlugin struct{ target string }

func (redirectingPlugin) Name() string { return "redirector" }
func (redirectingPlugin) Capabilities() pipeline.PluginCapabilities {
	return pipeline.PluginCapabilities{WritesDestination: true}
}
func (p redirectingPlugin) OnRequest(_ context.Context, c *pipeline.Context) pipeline.Action {
	u, err := url.Parse(p.target)
	if err != nil {
		panic(err)
	}
	if err := c.Redirect(u); err != nil {
		panic(err)
	}
	return pipeline.Action{Type: pipeline.Continue}
}
func (redirectingPlugin) OnResponse(context.Context, *pipeline.Context) pipeline.Action {
	return pipeline.Action{Type: pipeline.Continue}
}

// routeHostFields reads route.provider off the post-redirect host, not the host the client named.
func TestRouteHostFields_Provider_FollowsRedirect(t *testing.T) {
	p, err := pipeline.New([]pipeline.Plugin{redirectingPlugin{target: "https://api.openai.com"}})
	if err != nil {
		t.Fatalf("pipeline.New: %v", err)
	}
	pctx := &pipeline.Context{Host: "gateway.internal.example", Path: "/v1/messages"}
	pctx.MarkRedirectable()
	if act := p.Run(context.Background(), pctx); act.Type != pipeline.Continue {
		t.Fatalf("Run: action = %+v", act)
	}

	var rf events.RouteFacts
	routeHostFields(&rf, pctx, &model.InferenceExtension{})
	if rf.Provider != "openai" {
		t.Errorf("Provider = %q, want openai (the redirect target, not the client's host)", rf.Provider)
	}
	if rf.HostHash != "api.openai.com" {
		t.Errorf("HostHash = %q, want api.openai.com", rf.HostHash)
	}
}

// client.version (route.ClientVersion, hostFacts) is agent.Identify's own Client.Version, carried
// through regardless of the client -- the Emitter itself (not this host) drops it for an "other"
// client or a malformed value (identity.go's encodeClientRoute, clientVersionPattern); this call
// site just passes whatever agent.Identify answered (cortex#2631 part 1).
func TestHostFacts_ClientVersion(t *testing.T) {
	pctx := &pipeline.Context{Headers: http.Header{"User-Agent": {"claude-cli/2.1.334 (external, cli)"}}}
	route := hostFacts(pctx, nil, time.Now(), false).Route
	if route.ClientVersion != "2.1.334" {
		t.Errorf("ClientVersion = %q, want 2.1.334", route.ClientVersion)
	}

	// No User-Agent at all: agent.Identify answers an unrecognized client with no version.
	route = hostFacts(&pipeline.Context{}, nil, time.Now(), false).Route
	if route.ClientVersion != "" {
		t.Errorf("ClientVersion = %q, want empty with no User-Agent", route.ClientVersion)
	}
}

// model.context_window/.context_window_exact (routeHostFields) come from the context-guru
// plugin's own window stash (accounting.SetRequestWindow): present with ModelWindow > 0, absent
// when nothing stashed one, or when the stash itself has no answer (ModelWindow 0) -- never a
// fabricated 0 (cortex#2631 part 1).
func TestRouteHostFields_ContextWindow(t *testing.T) {
	t.Run("absent when nothing was stashed", func(t *testing.T) {
		pctx := &pipeline.Context{Path: "/v1/messages"}
		rf := hostFacts(pctx, nil, time.Now(), false).Route
		if rf.ContextWindow != nil || rf.ContextWindowExact != nil {
			t.Errorf("ContextWindow/.Exact = %v/%v, want nil/nil", rf.ContextWindow, rf.ContextWindowExact)
		}
	})

	t.Run("absent when the stash has no answer (ModelWindow 0)", func(t *testing.T) {
		pctx := &pipeline.Context{Path: "/v1/messages"}
		accounting.SetRequestWindow(pctx, accounting.RequestWindow{})
		rf := hostFacts(pctx, nil, time.Now(), false).Route
		if rf.ContextWindow != nil || rf.ContextWindowExact != nil {
			t.Errorf("ContextWindow/.Exact = %v/%v, want nil/nil", rf.ContextWindow, rf.ContextWindowExact)
		}
	})

	t.Run("present from the context-guru stash, exact", func(t *testing.T) {
		pctx := &pipeline.Context{Path: "/v1/messages"}
		accounting.SetRequestWindow(pctx, accounting.RequestWindow{ModelWindow: 200000, Exact: true})
		rf := hostFacts(pctx, nil, time.Now(), false).Route
		if rf.ContextWindow == nil || *rf.ContextWindow != 200000 {
			t.Fatalf("ContextWindow = %v, want 200000", rf.ContextWindow)
		}
		if rf.ContextWindowExact == nil || *rf.ContextWindowExact != true {
			t.Errorf("ContextWindowExact = %v, want true", rf.ContextWindowExact)
		}
	})

	t.Run("present from the context-guru stash, inexact", func(t *testing.T) {
		pctx := &pipeline.Context{Path: "/v1/messages"}
		accounting.SetRequestWindow(pctx, accounting.RequestWindow{ModelWindow: 1000000, Exact: false})
		rf := hostFacts(pctx, nil, time.Now(), false).Route
		if rf.ContextWindow == nil || *rf.ContextWindow != 1000000 {
			t.Fatalf("ContextWindow = %v, want 1000000", rf.ContextWindow)
		}
		if rf.ContextWindowExact == nil || *rf.ContextWindowExact != false {
			t.Errorf("ContextWindowExact = %v, want false", rf.ContextWindowExact)
		}
	})
}

// withEffort clones params rather than writing into it -- a second call must not see the first
// call's addition leak in, the way it would if the map were shared with the accountant's own
// RequestMeta (cortex#2631 part 1).
func TestWithEffort(t *testing.T) {
	original := map[string]string{"thinking": "enabled"}
	got := withEffort(original, "high")
	if got["effort"] != "high" || got["thinking"] != "enabled" {
		t.Errorf("withEffort = %v, want effort=high and thinking=enabled kept", got)
	}
	if _, ok := original["effort"]; ok {
		t.Error("withEffort mutated the original map: original now carries effort")
	}
	if len(original) != 1 {
		t.Errorf("original map grew to %d entries, want 1 (unmutated)", len(original))
	}
}

// params.effort reaches the emitted event from inf.Effort, on req.Meta (the event's own copy),
// never on the RequestMeta EventRequestFacts gave -- that struct's own Params map must come back
// unmutated, since it may be the SAME map Compute's RequestMeta carries (cortex#2631 part 1).
func TestAccountant_EmitsParamsEffort(t *testing.T) {
	sharedParams := map[string]string{}
	emitter, logger := testEventsEmitter(t)
	acct := &eventFactsAcct{
		facts: accounting.RequestFacts{
			Meta:   accountant.RequestMeta{RequestID: "r1", Session: "s1", Params: sharedParams},
			Thread: accountant.Thread{ID: "main"},
		},
		computed: true,
	}
	p := NewInferenceParser()
	p.acct = acct
	p.events = emitter

	pctx := &pipeline.Context{Path: "/v1/messages", ResponseHeaders: http.Header{}, StatusCode: 200, StartedAt: time.Now()}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "claude-sonnet-4-5", InputTokens: 100, Effort: "high"}

	p.accountant(pctx, settle.Settled{})
	p.OnFinish(context.Background(), pctx)

	if len(logger.records) != 1 {
		t.Fatalf("Emitter got %d records, want 1", len(logger.records))
	}
	if got, ok := stringAttr(logger.records[0], "params.effort"); !ok || got != "high" {
		t.Errorf("params.effort = %q, ok=%v, want high", got, ok)
	}
	if _, ok := sharedParams["effort"]; ok {
		t.Error("the accountant's own Params map was mutated: effort leaked into it")
	}
}

// params.effort stays absent when the request carried no effort (§7 E4), not an empty string
// attribute.
func TestAccountant_ParamsEffortAbsentWhenEmpty(t *testing.T) {
	emitter, logger := testEventsEmitter(t)
	acct := &eventFactsAcct{
		facts:    accounting.RequestFacts{Meta: accountant.RequestMeta{RequestID: "r1", Session: "s1"}, Thread: accountant.Thread{ID: "main"}},
		computed: true,
	}
	p := NewInferenceParser()
	p.acct = acct
	p.events = emitter

	pctx := &pipeline.Context{Path: "/v1/messages", ResponseHeaders: http.Header{}, StatusCode: 200, StartedAt: time.Now()}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "claude-sonnet-4-5", InputTokens: 100}

	p.accountant(pctx, settle.Settled{})
	p.OnFinish(context.Background(), pctx)

	if len(logger.records) != 1 {
		t.Fatalf("Emitter got %d records, want 1", len(logger.records))
	}
	if hasAttr(logger.records[0], "params.effort") {
		t.Error("params.effort is present, want absent: the request carried no effort")
	}
}
