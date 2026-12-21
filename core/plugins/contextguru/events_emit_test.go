package contextguru

import (
	"context"
	"testing"
	"time"

	events "github.com/rossoctl/accountant/events"
	cgcomponents "github.com/rossoctl/context-guru/components"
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

// A keep-alive ping reaches the Emitter exactly once, as an accountant.ping event, beside the
// existing accounting call (TestPingEmitter_AccountsThroughTheHost in ping_test.go).
func TestPingEmitter_EmitsOnePingEvent(t *testing.T) {
	emitter, logger := testEventsEmitter(t)
	p := New()
	p.SetEvents(emitter)
	pctx := finishedPctx(200, pipeline.AgentRoleMain)
	pctx.Host = "api.anthropic.com"
	em, ok := p.pingEmitter(pctx, "s1").(cgcomponents.KeepAliveEmitter)
	if !ok {
		t.Fatal("pingEmitter is not a KeepAliveEmitter")
	}
	window := time.Unix(1_700_000_000, 0)
	em.KeepAlivePing(cgcomponents.KeepAliveReport{Session: "s1", Model: "claude-sonnet-5",
		CacheRead: 48_000, Output: 1, Status: 200, Pings: 1, TS: window.Add(5 * time.Minute).UnixMilli(), Window: window})

	if len(logger.records) != 1 {
		t.Fatalf("Emitter got %d records, want 1", len(logger.records))
	}
	rec := logger.records[0]
	if got := rec.EventName(); got != "accountant.ping" {
		t.Errorf("event name = %q, want accountant.ping", got)
	}
	if !hasAttr(rec, "session_hash") {
		t.Error("session_hash is absent, want it present from the ping's session")
	}
	if !hasAttr(rec, "thread.id") {
		t.Error("thread.id is absent, want it present: a ping carries thread.id")
	}
	// context-guru#1782: Host stayed at its zero value, so cg.ping.outcome and cg.ping.index
	// (and cg.ping.status, cg.ping.tokens) never reached the event for a Cortex-sent ping.
	if !hasAttr(rec, "cg.ping.outcome") {
		t.Error("cg.ping.outcome is absent, want it present (context-guru#1782)")
	}
	if !hasAttr(rec, "cg.ping.index") {
		t.Error("cg.ping.index is absent, want it present (context-guru#1782)")
	}

	// A request with no session id (pctx.SessionID == "") is only logged (pingEmitter's own doc):
	// e.session stays "", so neither the accounting call nor the event emit runs, same gate as
	// TestPingEmitter_AccountsOnlyUnderTheRequestsSessionID.
	anon := finishedPctx(200, pipeline.AgentRoleMain)
	anon.Session, anon.SessionID = nil, ""
	anonEm := p.pingEmitter(anon, "subject-x").(cgcomponents.KeepAliveEmitter)
	anonEm.KeepAlivePing(cgcomponents.KeepAliveReport{Session: "subject-x", CacheRead: 1, Status: 200, Window: window})
	if n := len(logger.records); n != 1 {
		t.Errorf("a ping for a request with no session id emitted: got %d records, want 1", n)
	}
}

// With no Emitter set (events export off), a keep-alive ping is only accounted, never emitted:
// SetEvents is never called, so p.events stays nil and KeepAlivePing's events.Emitter branch
// never runs.
func TestPingEmitter_NoEmitterSetEmitsNothing(t *testing.T) {
	p := New()
	pctx := finishedPctx(200, pipeline.AgentRoleMain)
	em, ok := p.pingEmitter(pctx, "s1").(cgcomponents.KeepAliveEmitter)
	if !ok {
		t.Fatal("pingEmitter is not a KeepAliveEmitter")
	}
	// Must not panic with a nil events field.
	em.KeepAlivePing(cgcomponents.KeepAliveReport{Session: "s1", Status: 200, Window: time.Now()})
}
