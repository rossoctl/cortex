package contextguru

import (
	"context"
	"net/http"
	"testing"
	"time"

	cgcomponents "github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/cortex/core/pipeline"
)

// Fixes rossoctl/cortex#2277's first follow-up note (issuecomment-7350358570), item 1: "a new
// Tracker after a Cortex restart or a config reload knows no thread," and with no
// modes.Tracker.SetLastSeen wired, "the first request of every thread after a restart is read as
// new, and the restart grace applies" — ANSWERED BY THE PROCESS'S OWN UPTIME, not by the thread's
// real last activity.
//
// The Tracker's grace fallback (modes.Tracker.graceLocked, #759's rule) is "cached while the
// TRACKER itself started less than one cache lifetime ago." Once a process has been up longer
// than that, every thread's first request in this process used to read as having no cached
// prefix (MaxCachedIdx -1) regardless of the thread's real activity — even one a keep-alive ping
// touched moments ago. Record.Store is wired (rossoctl/cortex#2280 item 1, landed in #2275), so a
// ping already wrote the engine's own cg:seen: clock; nothing read it back into the Tracker.
//
// The fix: markThreadSeen records a thread's last real activity (OnFinish, for every finished
// request, and pingEmitter.KeepAlivePing, for a keep-alive ping) under the exact key the Tracker
// itself builds (thread.Key(session, threadID)), and lastThreadSeen answers modes.Tracker's
// SetLastSeen from that record. A ping from seconds ago now keeps MaxCachedIdx honest across a
// restart that would otherwise have zeroed it (rossoctl/cortex#2281's general case).
func TestRestartGraceHonorsARecentPing_Issue2277Item1(t *testing.T) {
	const session = "s2277-item1"

	p := configured(t, collapseEngine)
	p.pipe = cgcomponents.NewPipeline([]cgcomponents.Component{cacheProbe{}}, nil)
	cacheProbeMu.Lock()
	cacheProbeSeen = nil
	cacheProbeMu.Unlock()

	body := cachedAnthropicBody(t, 3) // a thread with some history already in it
	now := time.Now()

	// The process has been up for 2 hours: any grace window (5 min or 1 h) is long expired on the
	// process clock, so the Tracker's start-time fallback alone would deny this thread a cached
	// prefix (modes.Tracker.graceLocked, #759).
	p.cache.SetStartedAt(now.Add(-2 * time.Hour).UnixMilli())

	// But THIS thread is not actually idle: a keep-alive ping refreshed its provider entry 5
	// seconds ago. "" is the main thread's id, same as the plain pctx below resolves to (no
	// subagent or teammate headers) — the same pair OnFinish and a real ping record it under.
	pingAt := now.Add(-5 * time.Second)
	p.markThreadSeen(session, "", pingAt)

	p.now = func() time.Time { return now }
	invokeReq(p, &pipeline.Context{
		Direction: pipeline.Outbound, Method: "POST", Scheme: "https",
		Host: "api.anthropic.com", Path: "/v1/messages", Headers: http.Header{},
		Body:    body,
		Session: &pipeline.SessionView{ID: session}, SessionID: session,
	})

	cacheProbeMu.Lock()
	seen := append([]cacheSeen(nil), cacheProbeSeen...)
	cacheProbeMu.Unlock()
	if len(seen) != 1 {
		t.Fatalf("the probe ran %d times, want 1: %+v", len(seen), seen)
	}

	// A ping 5 s ago proves the thread's prefix is still live, so MaxCachedIdx must protect it
	// (every message but the new tail stays cached), not throw it away for being "new."
	want := 2*3 + 1 - 1 // cachedAnthropicBody(t, 3): 1 start message + 3 turns of 2 messages each
	if got := seen[0].maxCachedIdx; got != want {
		t.Errorf("maxCachedIdx = %d, want %d: a ping 5s ago should leave the whole prior transcript cached", got, want)
	}
	if cold := seen[0].cold; cold {
		t.Errorf("cold = true, want false: a ping 5s ago must not read as cold")
	}
}

// With no record at all under a thread's key — a genuinely new thread, or one neither a request
// nor a ping has touched since the last restart — lastThreadSeen must answer have=false, so
// modes.Tracker's own #759 start-time rule decides, same as before this fix. This guards against
// lastThreadSeen defaulting a never-seen key to "known and cached."
func TestLastThreadSeenDeclinesAnUnknownKey(t *testing.T) {
	p := configured(t, collapseEngine)
	if err := p.Init(context.Background()); err != nil {
		t.Fatalf("Init: %v", err)
	}
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })

	if _, _, have := p.lastThreadSeen("nobody-ever-saw-this-key"); have {
		t.Error("lastThreadSeen answered have=true for a key markThreadSeen never wrote")
	}
}

// The record itself survives an actual restart (a fresh plugin instance over the same on-disk
// state database), not just a round trip inside one instance (review finding on #2295: the first
// version of this fix kept the record in p.store, which context-guru's own store.Disk never
// persists for a prefix outside its fixed allowlist). first pings a thread 30 s before the
// "restart"; second, whose Tracker has been up for 2 h (long past any grace on the process
// clock), still reads that thread's prefix as cached on its very first request.
func TestThreadSeenSurvivesARealRestart(t *testing.T) {
	const session = "s2277-item1-restart"
	body := cachedAnthropicBody(t, 3)
	now := time.Now()

	first := freshPlugin(t) // Configure and Init: Init attaches the on-disk state database
	if first.stateDB == nil {
		t.Fatal("fixture: no state database attached; the test needs p.stateDB")
	}
	first.markThreadSeen(session, "", now.Add(-30*time.Second))
	if err := first.Shutdown(context.Background()); err != nil { // the restart; flushes
		t.Fatal(err)
	}

	cacheProbeMu.Lock()
	cacheProbeSeen = nil
	cacheProbeMu.Unlock()
	second := freshPlugin(t)
	t.Cleanup(func() { _ = second.Shutdown(context.Background()) })
	second.pipe = cgcomponents.NewPipeline([]cgcomponents.Component{cacheProbe{}}, nil)
	second.cache.SetStartedAt(now.Add(-2 * time.Hour).UnixMilli())
	second.now = func() time.Time { return now }
	invokeReq(second, &pipeline.Context{
		Direction: pipeline.Outbound, Method: "POST", Scheme: "https",
		Host: "api.anthropic.com", Path: "/v1/messages", Headers: http.Header{},
		Body:    body,
		Session: &pipeline.SessionView{ID: session}, SessionID: session,
	})

	cacheProbeMu.Lock()
	seen := append([]cacheSeen(nil), cacheProbeSeen...)
	cacheProbeMu.Unlock()
	if len(seen) != 1 {
		t.Fatalf("the probe ran %d times, want 1: %+v", len(seen), seen)
	}
	want := 2*3 + 1 - 1 // cachedAnthropicBody(t, 3): 1 start message + 3 turns of 2 messages each
	if got := seen[0].maxCachedIdx; got != want {
		t.Errorf("after a real restart, maxCachedIdx = %d, want %d", got, want)
	}
}
