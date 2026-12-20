package inferenceparser

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/rossoctl/accountant"
	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/cost/event"
	"github.com/rossoctl/cortex/core/cost/settle"
	"github.com/rossoctl/cortex/core/internal/parsercommon"
	"github.com/rossoctl/cortex/core/pipeline"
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

func testEventsEmitter(t *testing.T) (*events.Emitter, *recordingLogger) {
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
	e, err := events.New(logger, h, p)
	if err != nil {
		t.Fatalf("events.New: %v", err)
	}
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

// eventFactsAcct stands in for *accounting.Host: it answers Savings and EventRequestFacts with
// fixed values, so the test controls exactly what reaches the Emitter.
type eventFactsAcct struct {
	facts    accounting.RequestFacts
	result   accountant.Result
	computed bool
}

func (a *eventFactsAcct) Savings(*pipeline.Context) ([]event.Saving, accounting.Extras, bool) {
	return nil, accounting.Extras{}, true
}

func (a *eventFactsAcct) RequestBasis(*pipeline.Context) string { return "" }

func (a *eventFactsAcct) EventRequestFacts(*pipeline.Context) (accounting.RequestFacts, accountant.Result, bool, bool) {
	return a.facts, a.result, a.computed, true
}

// A completed request with usage reaches the Emitter exactly once, with the envelope this PR
// fills: Meta/Thread from the already-assembled RequestFacts, Usage from the inference
// extension, the Result, and the Response/Timing/Route groups this call site derives from pctx.
func TestAccountant_EmitsOneRequestEvent(t *testing.T) {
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

	pctx := &pipeline.Context{Path: "/v1/messages", ResponseHeaders: http.Header{}, StatusCode: 200, StartedAt: time.Now()}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{
		Model: "claude-sonnet-4-5", InputTokens: 100, OutputTokens: 20, FinishReason: "end_turn",
	}

	p.accountant(pctx, settle.Settled{})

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

// timingFacts surfaces time.cg_engine_ms when core/accounting has a stashed engine duration for
// pctx (the cross-boundary stash core/plugins/contextguru's OnRequest fills via
// accounting.SetCGEngineDurationMS), and leaves it absent when nothing stashed one -- same "nil
// means didn't run" convention as the package's other optional timing fields.
func TestTimingFacts_CGEngineMS(t *testing.T) {
	t.Run("absent when the engine never ran", func(t *testing.T) {
		pctx := &pipeline.Context{StartedAt: time.Now()}
		tf := timingFacts(pctx)
		if tf.CGEngineMS != nil {
			t.Errorf("CGEngineMS = %v, want nil", *tf.CGEngineMS)
		}
	})

	t.Run("present when OnRequest stashed a duration", func(t *testing.T) {
		pctx := &pipeline.Context{StartedAt: time.Now()}
		accounting.SetCGEngineDurationMS(pctx, 42)
		tf := timingFacts(pctx)
		if tf.CGEngineMS == nil {
			t.Fatal("CGEngineMS is nil, want 42")
		}
		if *tf.CGEngineMS != 42 {
			t.Errorf("CGEngineMS = %d, want 42", *tf.CGEngineMS)
		}
	})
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

	if len(logger.records) != 0 {
		t.Errorf("Emitter got %d records with no accounting host, want 0", len(logger.records))
	}
}
