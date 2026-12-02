package contextguru

import (
	"encoding/json"
	"net/http"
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
	cold   bool
	idleMs int64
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
	cacheProbeSeen = append(cacheProbeSeen, cacheSeen{cold: c.ColdCache, idleMs: c.IdleMs})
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
