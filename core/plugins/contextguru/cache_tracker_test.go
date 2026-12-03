package contextguru

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"

	cgcomponents "github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/cortex/core/pipeline"
)

// cacheProbe is a test-only engine component that records what the engine tells each request about
// its cache: ColdCache and IdleMs. It is not registered (TestComponentsCoverTheRegistry checks every
// registered name); the test puts it in the plugin's pipeline directly.

type cacheSeen struct {
	cold         bool
	idleMs       int64
	maxCachedIdx int
}

var (
	cacheProbeMu   sync.Mutex
	cacheProbeSeen []cacheSeen
)

type cacheProbe struct{}

func (cacheProbe) Name() string                   { return "test_cache_probe" }
func (cacheProbe) Enabled(*cgcomponents.Ctx) bool { return true }
func (cacheProbe) Reformat(_ *bschemas.BifrostChatRequest, _ *cgcomponents.Report, c *cgcomponents.Ctx) error {
	cacheProbeMu.Lock()
	defer cacheProbeMu.Unlock()
	cacheProbeSeen = append(cacheProbeSeen, cacheSeen{cold: c.ColdCache, idleMs: c.IdleMs, maxCachedIdx: c.MaxCachedIdx})
	return nil
}

// cachedAnthropicBody is a Messages request with a cache breakpoint, so the engine is cache-aware
// for it. turns adds that many assistant/user exchanges: the same thread, grown.
func cachedAnthropicBody(t *testing.T, turns int) []byte {
	t.Helper()
	msgs := []map[string]any{{"role": "user", "content": "start the task"}}
	for i := 0; i < turns; i++ {
		msgs = append(msgs,
			map[string]any{"role": "assistant", "content": "done a step"},
			map[string]any{"role": "user", "content": "next"})
	}
	b, err := json.Marshal(map[string]any{
		"model":      "claude-sonnet-4-5",
		"max_tokens": 64,
		"system": []map[string]any{{"type": "text", "text": "You are a coding agent.",
			"cache_control": map[string]any{"type": "ephemeral"}}},
		"messages": msgs,
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// rossoctl/cortex#2277: the plugin must give the engine a cache clock (apply.Opts.Tracker). Without
// it the engine reads every request as warm (IdleMs -1, ColdCache false), so a request after a long
// idle is not cold and the sweep never applies a held answer (rossoctl/context-guru#1611).
func TestTheEngineSeesIdleTimeAndAColdRequest(t *testing.T) {
	cacheProbeMu.Lock()
	cacheProbeSeen = nil
	cacheProbeMu.Unlock()

	p := configured(t, collapseEngine)
	p.pipe = cgcomponents.NewPipeline([]cgcomponents.Component{cacheProbe{}}, nil)
	t0 := time.Now()
	clock := t0
	p.now = func() time.Time { return clock }

	send := func(turns int) {
		t.Helper()
		pctx := &pipeline.Context{
			Direction: pipeline.Outbound, Method: "POST", Scheme: "https",
			Host: "api.anthropic.com", Path: "/v1/messages", Headers: http.Header{},
			Body:    cachedAnthropicBody(t, turns),
			Session: &pipeline.SessionView{ID: "s2277"}, SessionID: "s2277",
		}
		invokeReq(p, pctx)
	}

	send(0) // first request of the thread
	clock = t0.Add(20 * time.Second)
	send(1) // 20 s later: warm
	clock = t0.Add(20*time.Second + 65*time.Minute)
	send(2) // 65 min idle: past the 5-minute cache and the 1-hour cache

	cacheProbeMu.Lock()
	seen := append([]cacheSeen(nil), cacheProbeSeen...)
	cacheProbeMu.Unlock()
	if len(seen) != 3 {
		t.Fatalf("the probe ran %d times, want 3: %+v", len(seen), seen)
	}
	if warm := seen[1]; warm.cold || warm.idleMs != 20_000 {
		t.Errorf("request 20 s after the first: got cold=%v idleMs=%d, want cold=false idleMs=20000", warm.cold, warm.idleMs)
	}
	if cold := seen[2]; !cold.cold || cold.idleMs != (65*time.Minute).Milliseconds() {
		t.Errorf("request after 65 min idle: got cold=%v idleMs=%d, want cold=true idleMs=%d",
			cold.cold, cold.idleMs, (65 * time.Minute).Milliseconds())
	}
}

// The cold verdict survives a restart. The new instance has a fresh cache clock with no record of the
// thread, so the engine reads the thread's last request time from its on-disk store
// (rossoctl/cortex#2277). A request past the cache lifetime is cold; one inside it is warm, with the
// idle time measured from the request before the restart.
func TestTheColdVerdictSurvivesARestart(t *testing.T) {
	for _, tc := range []struct {
		name     string
		gap      time.Duration
		wantCold bool
	}{
		{"cold: 65 min after the last request", 65 * time.Minute, true},
		{"warm: 20 s after the last request", 20 * time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := "s2277-restart-" + strconv.FormatInt(tc.gap.Milliseconds(), 10)
			t0 := time.Now()
			send := func(p *ContextGuru, at time.Time) {
				t.Helper()
				p.now = func() time.Time { return at }
				invokeReq(p, &pipeline.Context{
					Direction: pipeline.Outbound, Method: "POST", Scheme: "https",
					Host: "api.anthropic.com", Path: "/v1/messages", Headers: http.Header{},
					Body:    cachedAnthropicBody(t, 0),
					Session: &pipeline.SessionView{ID: session}, SessionID: session,
				})
			}

			first := freshPlugin(t) // Configure and Init: Init attaches the on-disk store
			first.pipe = cgcomponents.NewPipeline([]cgcomponents.Component{cacheProbe{}}, nil)
			if first.stateDisk.Load() == nil {
				t.Fatal("fixture: no state database attached; the test needs the on-disk store")
			}
			send(first, t0)
			if err := first.Shutdown(context.Background()); err != nil { // the restart; flushes to disk
				t.Fatal(err)
			}

			cacheProbeMu.Lock()
			cacheProbeSeen = nil
			cacheProbeMu.Unlock()
			second := freshPlugin(t)
			t.Cleanup(func() { _ = second.Shutdown(context.Background()) })
			second.pipe = cgcomponents.NewPipeline([]cgcomponents.Component{cacheProbe{}}, nil)
			send(second, t0.Add(tc.gap))

			cacheProbeMu.Lock()
			seen := append([]cacheSeen(nil), cacheProbeSeen...)
			cacheProbeMu.Unlock()
			if len(seen) != 1 {
				t.Fatalf("the probe ran %d times after the restart, want 1: %+v", len(seen), seen)
			}
			if got := seen[0]; got.cold != tc.wantCold || got.idleMs != tc.gap.Milliseconds() {
				t.Errorf("after a restart, %v later: got cold=%v idleMs=%d, want cold=%v idleMs=%d",
					tc.gap, got.cold, got.idleMs, tc.wantCold, tc.gap.Milliseconds())
			}
		})
	}
}
