package contextguru

import (
	"testing"

	"github.com/rossoctl/context-guru/dispatch"
	"github.com/rossoctl/context-guru/keepalive"

	cgconfig "github.com/rossoctl/context-guru/config"
	"github.com/rossoctl/cortex/core/pipeline"
)

// compactionRequestPctx is a finished 200 request that the client marked as its own compaction.
func compactionRequestPctx(marked bool) *pipeline.Context {
	p := finishedPctx(200, pipeline.AgentRoleMain)
	p.Headers.Set("User-Agent", claudeUA)
	if marked {
		p.Headers.Set("x-context-guru-request-kind", "compaction")
	}
	return p
}

// OnRequest finds the client's compaction once, while x-context-guru-request-kind is still there. OnFinish
// runs after stripOwnHeaders has deleted it, and the keep-alive record and touch input still carry the flag
// (context-guru#1858, cortex#2600 item 4).
func TestKeepaliveCompactionFlagSurvivesTheStrippedHeaders(t *testing.T) {
	pol := cachePolicy(cgconfig.CacheConfig{KeepAlive: true})
	for _, tc := range []struct {
		name   string
		marked bool
	}{{"compaction request", true}, {"normal request", false}} {
		t.Run(tc.name, func(t *testing.T) {
			p := configured(t, `{}`)
			pctx := compactionRequestPctx(tc.marked)
			invokeReq(p, pctx)
			if pctx.Headers.Get("x-context-guru-request-kind") != "" {
				t.Fatal("the header was not stripped; the test would prove nothing")
			}
			r, ok := recordFor(pctx, "s1", pol, func() dispatch.Ref { return "" }, logEmitter{})
			if !ok {
				t.Fatal("the request was not recorded")
			}
			if r.Compaction != tc.marked {
				t.Errorf("Record.Compaction = %v, want %v", r.Compaction, tc.marked)
			}
			in := touchInputFrom(testKeeper(t), r)
			if in.Compaction != tc.marked {
				t.Errorf("TouchInput.Compaction = %v, want %v", in.Compaction, tc.marked)
			}
		})
	}
}

// A request OnRequest never reached has no stash: the flag is false, as before this change.
func TestKeepaliveCompactionFlagDefaultsToFalse(t *testing.T) {
	pol := cachePolicy(cgconfig.CacheConfig{KeepAlive: true})
	pctx := compactionRequestPctx(true)
	r, ok := recordFor(pctx, "s1", pol, func() dispatch.Ref { return "" }, logEmitter{})
	if !ok {
		t.Fatal("the request was not recorded")
	}
	if r.Compaction || touchInputFrom(testKeeper(t), r).Compaction {
		t.Error("no stash must give Compaction == false")
	}
}

// testKeeper is a keeper that touchInputFrom can bind its callbacks to. The test never pings.
func testKeeper(t *testing.T) *keepalive.Keeper {
	t.Helper()
	k := keepalive.New(keepalive.Options{Dispatcher: newCortexDispatcher(newPingClient(true))})
	t.Cleanup(k.Shutdown)
	return k
}
