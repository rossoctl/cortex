package extproc

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
)

// stampServer lists x-cortex-session before x-platform-session, caps new stamped
// sessions at 2 a minute, and reads the clock from *clock.
func stampServer(t *testing.T) (srv *Server, store *session.Store, clock *time.Time) {
	t.Helper()
	clock = new(time.Time)
	*clock = time.Unix(1_800_000_000, 0)
	srv, _, _, store = newPinServer(t, func(s *Server) {
		s.SessionIDHeaders = []string{"x-cortex-session", "x-platform-session"}
		s.StampMaxNewPerMinute = 2
		s.now = func() time.Time { return *clock }
	})
	return srv, store, clock
}

func TestStamp_PinsProcAndParent(t *testing.T) {
	for _, ph := range phases {
		t.Run(ph.name, func(t *testing.T) {
			srv, store, _ := stampServer(t)
			runExchange(srv, ph.body, outboundKV("x-cortex-session", "s1", "x-cortex-proc", "claude-code@771.1", "x-cortex-chain-session", "p1")...)
			req, resp := rows(store, "s1", pipeline.SessionRequest), rows(store, "s1", pipeline.SessionResponse)
			if len(req) != 1 || len(resp) != 1 {
				t.Fatalf("session s1: %d request and %d response rows, want 1 and 1", len(req), len(resp))
			}
			r := req[0]
			if r.Proc != "claude-code@771.1" || r.ParentSession != "p1" || r.SessionHeader != "x-cortex-session" || !r.Stamped {
				t.Errorf("request row proc %q parent %q header %q stamped %v", r.Proc, r.ParentSession, r.SessionHeader, r.Stamped)
			}
			if !resp[0].Stamped {
				t.Error("the response row of a stamped request is not stamped")
			}
		})
	}
}

func TestStamp_BadProcAndChainDropped(t *testing.T) {
	srv, store, _ := stampServer(t)
	runExchange(srv, false, outboundKV("x-cortex-session", "s1", "x-cortex-proc", "a b", "x-cortex-chain-session", "p/1")...)
	r := rows(store, "s1", pipeline.SessionRequest)
	if len(r) != 1 || r[0].Proc != "" || r[0].ParentSession != "" || !r[0].Stamped {
		t.Fatalf("rows %+v, want one stamped row with no proc and no parent", r)
	}
	if st := srv.StampStats(); st["stamp_rejected"] != 0 {
		t.Errorf("stamp_rejected %d, want 0 (a bad proc or chain is not counted)", st["stamp_rejected"])
	}
}

func TestStamp_ShapeRule(t *testing.T) {
	srv, store, _ := stampServer(t)
	runExchange(srv, false, outboundKV("x-cortex-session", strings.Repeat("a", 129), "x-platform-session", "plat")...)
	if r := rows(store, "plat", pipeline.SessionRequest); len(r) != 1 || r[0].Stamped || r[0].SessionHeader != "x-platform-session" {
		t.Fatalf("a 129-byte stamp: rows in plat %+v, want one unstamped row named by x-platform-session", r)
	}
	if n := srv.StampStats()["stamp_rejected"]; n != 1 {
		t.Errorf("stamp_rejected %d, want 1", n)
	}
	runExchange(srv, false, outboundKV("x-cortex-session", "a/b")...)
	if store.View("a/b") != nil {
		t.Error("a stamp with a slash named a session")
	}
	if r := rows(store, "plat", pipeline.SessionRequest); len(r) != 2 || r[1].Stamped {
		t.Errorf("a refused stamp with no other header: %d rows in the active session plat, want 2 unstamped", len(r))
	}
	if n := srv.StampStats()["stamp_rejected"]; n != 2 {
		t.Errorf("stamp_rejected %d, want 2", n)
	}
	const pending = "pending:claude-code@771.1796068118660000000"
	runExchange(srv, false, outboundKV("x-cortex-session", pending)...)
	if r := rows(store, pending, pipeline.SessionRequest); len(r) != 1 || !r[0].Stamped {
		t.Errorf("a pending: stamp: rows %+v, want one stamped row", r)
	}
}

func TestStamp_CapNewSessions(t *testing.T) {
	srv, store, clock := stampServer(t)
	for _, id := range []string{"n1", "n2", "n3"} {
		runExchange(srv, false, outboundKV("x-cortex-session", id)...)
	}
	if store.View("n3") != nil {
		t.Error("the third new stamped session in one minute was made")
	}
	if n := srv.StampStats()["stamp_sessions_capped"]; n != 1 {
		t.Errorf("stamp_sessions_capped %d, want 1", n)
	}
	// n2 is now active, so the capped request filed there, unstamped.
	if r := rows(store, "n2", pipeline.SessionRequest); len(r) != 2 || r[1].Stamped {
		t.Errorf("the capped request: %d rows in n2, want 2 and the second unstamped", len(r))
	}
	runExchange(srv, false, outboundKV("x-cortex-session", "n1")...)
	if r := rows(store, "n1", pipeline.SessionRequest); len(r) != 2 || !r[1].Stamped {
		t.Errorf("a stamp for an existing session past the cap: %d rows in n1, want 2 stamped", len(r))
	}
	*clock = clock.Add(61 * time.Second)
	runExchange(srv, false, outboundKV("x-cortex-session", "n4")...)
	if r := rows(store, "n4", pipeline.SessionRequest); len(r) != 1 || !r[0].Stamped {
		t.Errorf("a new stamp after the window: rows %+v, want one stamped row", r)
	}
	if n := srv.StampStats()["stamp_sessions_capped"]; n != 1 {
		t.Errorf("stamp_sessions_capped %d, want still 1", n)
	}
}

func TestStamp_UnstampedRowHasNoField(t *testing.T) {
	srv, store, _ := stampServer(t)
	runExchange(srv, false, outboundKV("x-platform-session", "plat")...)
	r := rows(store, "plat", pipeline.SessionRequest)
	if len(r) != 1 {
		t.Fatalf("%d rows, want 1", len(r))
	}
	b, err := json.Marshal(r[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), `"stamped"`) {
		t.Errorf("an unstamped row has a stamped key: %s", b)
	}
}

func TestExtProc_StampNamingDefaultIsNotStamped(t *testing.T) {
	for _, ph := range phases {
		t.Run(ph.name, func(t *testing.T) {
			srv, store, _ := stampServer(t)
			runExchange(srv, ph.body, outboundKV("x-cortex-session", session.DefaultSessionID)...)
			req := rows(store, session.DefaultSessionID, pipeline.SessionRequest)
			if len(req) != 1 {
				t.Fatalf("the default session holds %d request rows, want 1", len(req))
			}
			if req[0].Stamped || req[0].SessionHeader != "" {
				t.Errorf("row stamped %v header %q, want unstamped and not named", req[0].Stamped, req[0].SessionHeader)
			}
			if st := srv.StampStats(); st["stamp_rejected"] != 0 || st["stamp_sessions_capped"] != 0 {
				t.Errorf("stats %v, want no counts", st)
			}
		})
	}
}

func TestStamp_NilListIgnoresStamp(t *testing.T) {
	srv, _, _, store := newPinServer(t, nil)
	runExchange(srv, false, outboundKV("x-cortex-session", "s1")...)
	if store.View("s1") != nil {
		t.Error("with no explicit list a stamp named the session")
	}
	for _, e := range store.View(session.DefaultSessionID).Events {
		if e.Stamped {
			t.Error("a row is stamped with no explicit list")
		}
	}
}

func TestStamp_DenyRowStamped(t *testing.T) {
	srv, store, _ := stampServer(t)
	p, err := pipeline.New([]pipeline.Plugin{denyProbe{}})
	if err != nil {
		t.Fatal(err)
	}
	srv.OutboundPipeline = pipeline.NewHolder(p)
	c := startStream(srv)
	c.request(false, outboundKV("x-cortex-session", "s1")...)
	close(c.in)
	<-c.done
	if r := rows(store, "s1", pipeline.SessionDenied); len(r) != 1 || !r[0].Stamped {
		t.Errorf("deny rows in s1 %+v, want one stamped row", r)
	}
}

// The cap counts new stamped sessions, not requests: a stamp that records no row (an empty
// pipeline) and comes again in the same minute takes one place in the window.
func TestStamp_CapCountsSessionsNotRequests(t *testing.T) {
	empty, err := pipeline.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	clock := time.Unix(1_800_000_000, 0)
	store := session.New(5*time.Minute, 100, 100)
	t.Cleanup(store.Close)
	srv := &Server{OutboundPipeline: pipeline.NewHolder(empty), InboundPipeline: pipeline.NewHolder(empty), Sessions: store,
		SessionIDHeaders: []string{"x-cortex-session"}, StampMaxNewPerMinute: 2, now: func() time.Time { return clock }}
	for range 3 {
		runExchange(srv, false, outboundKV("x-cortex-session", "one-session")...)
	}
	runExchange(srv, false, outboundKV("x-cortex-session", "two")...)
	if n := srv.StampStats()["stamp_sessions_capped"]; n != 0 {
		t.Fatalf("stamp_sessions_capped %d, want 0: two sessions, cap 2", n)
	}
	runExchange(srv, false, outboundKV("x-cortex-session", "three")...)
	if n := srv.StampStats()["stamp_sessions_capped"]; n != 1 {
		t.Fatalf("stamp_sessions_capped %d, want 1: a third session, cap 2", n)
	}
	clock = clock.Add(61 * time.Second)
	runExchange(srv, false, outboundKV("x-cortex-session", "three")...)
	if n := srv.StampStats()["stamp_sessions_capped"]; n != 1 {
		t.Errorf("stamp_sessions_capped %d, want still 1 after the window rolled", n)
	}
}
