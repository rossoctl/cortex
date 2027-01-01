package contextguru

import (
	"context"
	"github.com/rossoctl/context-guru/cgevents"
	"github.com/rossoctl/cortex/core/accounting/eventsexport"
	"testing"
	"time"

	"github.com/rossoctl/accountant"
	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/accrec"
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

// x.thread_kind (context-guru#1916): a plain accountant.ping event classifies from the keeper's
// OWN raw engine thread id (KeepAliveReport.Thread), read live in KeepAlivePing -- not from
// pctx's accounting thread, which KeepAlivePing never has at all (ping.go's own doc comment).
func TestPingEmitter_EmitsThreadKindFromReportsRawThread(t *testing.T) {
	window := time.Unix(1_700_000_000, 0)
	cases := []struct {
		name   string
		thread string
		want   string
	}{
		{"primary thread", "", "main"},
		{"agent-named thread", "a:sub-1", "agent"},
		{"prefix-continuity thread", "p:abcdef0", "prefix"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// cgevents.ThreadKindExtra() declares x.thread_kind: testEventsEmitter's own default
			// options (none) do not, so the attribute would be silently dropped without it
			// (events.WithExtra's own doc: an undeclared key is dropped, not an error).
			emitter, logger := testEventsEmitter(t, cgevents.ThreadKindExtra())
			p := New()
			p.SetEvents(emitter)
			pctx := finishedPctx(200, pipeline.AgentRoleMain)
			pctx.Host = "api.anthropic.com"
			em := p.pingEmitter(pctx, "s1").(cgcomponents.KeepAliveEmitter)
			em.KeepAlivePing(cgcomponents.KeepAliveReport{Session: "s1", Model: "claude-sonnet-5",
				CacheRead: 48_000, Output: 1, Status: 200, TS: window.Add(5 * time.Minute).UnixMilli(),
				Window: window, Thread: c.thread})
			if len(logger.records) != 1 {
				t.Fatalf("Emitter got %d records, want 1", len(logger.records))
			}
			got, ok := attrValue(logger.records[0], "x.cortex.thread_kind")
			if !ok {
				t.Fatalf("x.cortex.thread_kind is absent")
			}
			if got.AsString() != c.want {
				t.Errorf("x.cortex.thread_kind = %q, want %q", got.AsString(), c.want)
			}
		})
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

// attrValue gives r's attribute at key, and whether it is present.
func attrValue(r log.Record, key string) (attribute.Value, bool) {
	var got attribute.Value
	var ok bool
	r.WalkAttributes(func(kv attribute.KeyValue) bool {
		if string(kv.Key) == key {
			got, ok = kv.Value, true
		}
		return true
	})
	return got, ok
}

// The accountant.ping event carries the cg.ping.* fields of the library's accrec.PingFields, for
// each kind of ping the keeper reports. Before this, the host left Host.Fields empty, so every
// column was absent and a summary substitute (context-guru#1790) was not told from a plain ping.
func TestPingEmitter_EventCarriesPingFields(t *testing.T) {
	window := time.Unix(1_700_000_000, 0)
	// Currency is a real field since context-guru v0.7.23 (#1751): the production KeepAliveReport
	// always carries it (the Keeper fills it from the price table's own unit), so this fixture
	// names it too -- otherwise accrec.PingFields reads an empty Currency as "other", not "usd",
	// which is correct for an unset report but wrong for this test's USD fixture.
	base := cgcomponents.KeepAliveReport{Session: "s1", Model: "claude-sonnet-5", CacheRead: 48_000, Output: 1,
		Status: 200, TS: window.Add(5 * time.Minute).UnixMilli(), Window: window, Pings: 2, DurationMs: 1500, CostUSD: 0.25,
		// The keeper fills Currency with the price table's own unit (context-guru#1813). Empty reads as "other".
		Currency: "USD"}
	with := func(f func(*cgcomponents.KeepAliveReport)) cgcomponents.KeepAliveReport {
		r := base
		f(&r)
		return r
	}
	cases := []struct {
		name    string
		report  cgcomponents.KeepAliveReport
		kind    string
		outcome string
		status  int64
	}{
		{"plain", base, "plain", "sent", 200},
		{"manual", with(func(r *cgcomponents.KeepAliveReport) { r.Manual = true }), "manual", "sent", 200},
		{"summary substitute", with(func(r *cgcomponents.KeepAliveReport) { r.SummarySubstitute = true }), "summary", "sent", 200},
		{"sweep question", with(func(r *cgcomponents.KeepAliveReport) { r.SweepAnswerUSD = 0.5 }), "sweep_question", "sent", 200},
		{"failed", with(func(r *cgcomponents.KeepAliveReport) { r.Status = 529 }), "plain", "failed", 529},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			emitter, logger := testEventsEmitter(t)
			p := New()
			p.SetEvents(emitter)
			pctx := finishedPctx(200, pipeline.AgentRoleMain)
			pctx.Host = "api.anthropic.com"
			p.pingEmitter(pctx, "s1").(cgcomponents.KeepAliveEmitter).KeepAlivePing(c.report)
			if len(logger.records) != 1 {
				t.Fatalf("Emitter got %d records, want 1", len(logger.records))
			}
			rec := logger.records[0]
			want := accrec.PingFields(c.report) // what the proxy writes for the same report
			if want.Kind != c.kind || want.Outcome != c.outcome {
				t.Fatalf("PingFields = kind %q outcome %q, test table wants %q/%q", want.Kind, want.Outcome, c.kind, c.outcome)
			}
			str := func(key string) string {
				v, ok := attrValue(rec, key)
				if !ok {
					t.Fatalf("%s is absent from the ping event", key)
				}
				return v.AsString()
			}
			num := func(key string) int64 {
				v, ok := attrValue(rec, key)
				if !ok {
					t.Fatalf("%s is absent from the ping event", key)
				}
				return v.AsInt64()
			}
			if got := str("cg.ping.kind"); got != c.kind {
				t.Errorf("cg.ping.kind = %q, want %q", got, c.kind)
			}
			if got := str("cg.ping.outcome"); got != c.outcome {
				t.Errorf("cg.ping.outcome = %q, want %q", got, c.outcome)
			}
			if got := num("cg.ping.index"); got != 2 {
				t.Errorf("cg.ping.index = %d, want 2", got)
			}
			if got := num("cg.ping.status"); got != c.status {
				t.Errorf("cg.ping.status = %d, want %d", got, c.status)
			}
			if got := num("cg.ping.latency_ms"); got != 1500 {
				t.Errorf("cg.ping.latency_ms = %d, want 1500", got)
			}
			if v, ok := attrValue(rec, "cg.ping.cost"); !ok || v.AsFloat64() != 0.25 {
				t.Errorf("cg.ping.cost = %v (present %v), want 0.25", v, ok)
			}
			if got := str("cg.ping.currency"); got != "usd" {
				t.Errorf("cg.ping.currency = %q, want usd", got)
			}
		})
	}
}

// The accountant.ping event carries user_hash from KeepAliveReport.UserKey, the parent request's
// raw person key the keeper's Record fills (keepalive.Keeper.Record -> accrec.RawUserKey,
// context-guru#1920/#1908). Before this, pingEmitter built the event's Host with no Identity at
// all, so user_hash never reached a Cortex-sent ping even when the report carried a UserKey
// (accountant#260). Absent when the report names no person.
func TestPingEmitter_EventCarriesUserHash(t *testing.T) {
	window := time.Unix(1_700_000_000, 0)
	base := cgcomponents.KeepAliveReport{Session: "s1", Model: "claude-sonnet-5", CacheRead: 48_000, Output: 1,
		Status: 200, TS: window.Add(5 * time.Minute).UnixMilli(), Window: window}
	cases := []struct {
		name     string
		identity pipeline.Identity
		userKey  string
		want     bool
	}{
		{"user key present, no identity", nil, "d:dev-1", true},
		{"user key absent, no identity", nil, "", false},
		{"identity present, user key absent", pipeline.SubjectIdentity("alice"), "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			emitter, logger := testEventsEmitter(t)
			p := New()
			p.SetEvents(emitter)
			pctx := finishedPctx(200, pipeline.AgentRoleMain)
			pctx.Host = "api.anthropic.com"
			pctx.Identity = c.identity
			r := base
			r.UserKey = c.userKey
			p.pingEmitter(pctx, "s1").(cgcomponents.KeepAliveEmitter).KeepAlivePing(r)
			if len(logger.records) != 1 {
				t.Fatalf("Emitter got %d records, want 1", len(logger.records))
			}
			_, ok := attrValue(logger.records[0], "user_hash")
			if ok != c.want {
				t.Errorf("user_hash present = %v, want %v", ok, c.want)
			}
		})
	}
}

// A ping must never disagree with its own request's user_hash: when the request that established
// the keep-alive entry had an auth Subject, the ping's user_hash (from pingEmitter.userKey,
// captured at construction) must be that Subject's hash, never the report's own r.UserKey
// fallback -- even when r.UserKey also names a (different) person, as a body's metadata.user_id
// can on a request an auth plugin also identified. Regression for the review on cortex PR#2665:
// before this, pingEmitter hashed only r.UserKey, so an install with an auth plugin could emit two
// different user_hash values for the one person within a session.
//
// userHashFor (inferenceparser) is a different package and cannot be called from here, so this
// proves the ping carries "alice"'s hash and not "d:dev-1"'s by comparing against a second event
// from the SAME emitter (same hash key) whose Host.Identity.UserHash is the literal "alice" --
// inferenceparser's own TestAccountant_EmitsUserHash and TestUserHashFor already establish that
// the request event hashes exactly Identity.Subject()'s raw value the same way.
func TestPingEmitter_UserHashAgreesWithTheRequestsSubject(t *testing.T) {
	emitter, logger := testEventsEmitter(t)
	p := New()
	p.SetEvents(emitter)
	pctx := finishedPctx(200, pipeline.AgentRoleMain)
	pctx.Host = "api.anthropic.com"
	pctx.Identity = pipeline.SubjectIdentity("alice")

	window := time.Unix(1_700_000_000, 0)
	r := cgcomponents.KeepAliveReport{Session: "s1", Model: "claude-sonnet-5", CacheRead: 48_000, Output: 1,
		Status: 200, TS: window.Add(5 * time.Minute).UnixMilli(), Window: window,
		// A body-derived key that disagrees with the Subject: the Subject must still win.
		UserKey: "d:dev-1"}
	p.pingEmitter(pctx, "s1").(cgcomponents.KeepAliveEmitter).KeepAlivePing(r)
	if len(logger.records) != 1 {
		t.Fatalf("Emitter got %d records, want 1", len(logger.records))
	}
	pingHash, ok := attrValue(logger.records[0], "user_hash")
	if !ok {
		t.Fatal("ping's user_hash is absent, want it present from Identity.Subject()")
	}

	// The same emitter (same hash key), a reference ping whose Host.Identity.UserHash is the
	// literal raw Subject value, nothing else about the report shared with the real ping above.
	emitter.Ping(events.Ping{
		Ping:   accrec.PingFromReportAs(cgcomponents.KeepAliveReport{Session: "s1", Model: "claude-sonnet-5", Status: 200, Window: window}, "api.anthropic.com", "main"),
		Window: accountant.PingWindowID("main", window),
		Host:   events.PingHostFacts{Identity: events.IdentityFacts{UserHash: "alice"}},
	})
	if len(logger.records) != 2 {
		t.Fatalf("Emitter got %d records, want 2", len(logger.records))
	}
	wantHash, ok := attrValue(logger.records[1], "user_hash")
	if !ok {
		t.Fatal("reference ping's user_hash is absent")
	}

	if pingHash.AsString() != wantHash.AsString() {
		t.Errorf("ping user_hash = %q, want %q (the hash of the literal Subject value \"alice\", not of r.UserKey \"d:dev-1\")", pingHash.AsString(), wantHash.AsString())
	}
}

// With the production emitter options (eventsexport.EmitterOptions), a keep-alive ping goes out as one
// accountant.call event with call.reason "keepalive", and no accountant.ping (accountant
// docs/events/events.md §6.15.3).
func TestPingEmitter_KeepAliveCallWithProductionOptions(t *testing.T) {
	window := time.Unix(1_700_000_000, 0)
	r := cgcomponents.KeepAliveReport{Session: "s1", Model: "claude-sonnet-5", CacheRead: 48_000, Output: 1,
		Status: 200, TS: window.Add(5 * time.Minute).UnixMilli(), Window: window, Pings: 2, DurationMs: 1500,
		CostUSD: 0.25, Currency: "USD"}
	emitter, logger := testEventsEmitter(t, eventsexport.EmitterOptions(cgevents.Names(), true)...)
	p := New()
	p.SetEvents(emitter)
	pctx := finishedPctx(200, pipeline.AgentRoleMain)
	pctx.Host = "api.anthropic.com"
	p.pingEmitter(pctx, "s1").(cgcomponents.KeepAliveEmitter).KeepAlivePing(r)
	if len(logger.records) != 1 {
		t.Fatalf("Emitter got %d records, want 1", len(logger.records))
	}
	rec := logger.records[0]
	if got := rec.EventName(); got != "accountant.call" {
		t.Fatalf("event name = %q, want accountant.call", got)
	}
	if v, ok := attrValue(rec, "call.reason"); !ok || v.AsString() != "keepalive" {
		t.Errorf("call.reason = %v (present %v), want keepalive", v, ok)
	}
	if v, ok := attrValue(rec, "call.cost"); !ok || v.AsFloat64() != 0.25 {
		t.Errorf("call.cost = %v (present %v), want 0.25", v, ok)
	}
	if hasAttr(rec, "cg.ping.kind") {
		t.Error("cg.ping.kind is present: the keep-alive went out as a ping")
	}
}

// A committed cache_aware_summarizer substitute's call id (KeepAliveReport.CallID, context-guru
// v0.7.27) reaches call.id on the one accountant.call its keep-alive ping becomes
// (pingEmitter.KeepAlivePing now sets events.Ping.CallID, accountant#254): call.id =
// id_hash("call", CallID), the same hash a later rewrite's applied_call would name
// (TestReportOps_NamesTheAppliedRewrite's ids come from the same id_hash("call", ...) form). A plain
// ping and a sweep-question substitute's ping both leave CallID "" (only recordSummarySubstitute sets
// it), so neither carries call.id.
func TestPingEmitter_CommittedSubstituteCallIDReachesTheCallEvent(t *testing.T) {
	emitter, logger := testEventsEmitter(t, eventsexport.EmitterOptions(cgevents.Names(), true)...)
	p := New()
	p.SetEvents(emitter)
	pctx := finishedPctx(200, pipeline.AgentRoleMain)
	pctx.Host = "api.anthropic.com"
	em := p.pingEmitter(pctx, "s1").(cgcomponents.KeepAliveEmitter)
	window := time.Unix(1_700_000_000, 0)
	base := cgcomponents.KeepAliveReport{Session: "s1", Model: "claude-sonnet-5", CacheRead: 48_000,
		Output: 1, Status: 200, TS: window.Add(5 * time.Minute).UnixMilli(), Window: window}

	committed := base
	committed.SummarySubstitute, committed.CallID = true, "call:sub-1"
	em.KeepAlivePing(committed)
	if len(logger.records) != 1 {
		t.Fatalf("Emitter got %d records, want 1", len(logger.records))
	}
	rec := logger.records[0]
	if got := rec.EventName(); got != "accountant.call" {
		t.Fatalf("event name = %q, want accountant.call", got)
	}
	gotID := strOf(rec, "call.id")
	wantID := refCallID(t, emitter, logger, "call:sub-1")
	if gotID == "" || gotID != wantID {
		t.Errorf("call.id = %q, want %q (id_hash of the substitute's own call id)", gotID, wantID)
	}

	// A plain ping and a sweep-question substitute: both leave CallID "", so neither event has call.id.
	logger.records = nil
	em.KeepAlivePing(base)
	sweepSubstitute := base
	sweepSubstitute.SweepAnswerUSD = 0.001
	em.KeepAlivePing(sweepSubstitute)
	if len(logger.records) != 2 {
		t.Fatalf("Emitter got %d records, want 2", len(logger.records))
	}
	for _, r := range logger.records {
		if hasAttr(r, "call.id") {
			t.Errorf("event %s has call.id, want absent with no committed substitute", strOf(r, "call.id"))
		}
	}
}

// refCallID gives the call.id a reference accountant.call with ID id would get, the same hashed form
// the emitter writes for a real one. The reference record is appended to logger.records and then
// removed again, so a caller mid-assertion over logger.records sees it come and go.
func refCallID(t *testing.T, emitter *events.Emitter, logger *recordingLogger, id string) string {
	t.Helper()
	n := len(logger.records)
	emitter.Call(events.Call{Session: "ref", Thread: accountant.Thread{ID: "x"}, ID: id})
	if len(logger.records) != n+1 {
		t.Fatalf("the reference call was not emitted")
	}
	v := strOf(logger.records[n], "call.id")
	logger.records = logger.records[:n]
	if v == "" {
		t.Fatalf("the reference call has no call.id")
	}
	return v
}
