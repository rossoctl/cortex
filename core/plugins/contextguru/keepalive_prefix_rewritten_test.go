package contextguru

import (
	"testing"

	cgconfig "github.com/rossoctl/context-guru/config"
	"github.com/rossoctl/context-guru/thread"
	"github.com/rossoctl/cortex/core/pipeline"
)

// TestRecordForSetsPrefixRewrittenAfterCompaction guards cortex#2163: a request right after the
// main agent's own compaction must carry PrefixRewritten, or the keeper's 1-hour probe
// (resolveOneHourProbe) reads its cold return as a downgrade and switches the route off for the
// life of the process.
func TestRecordForSetsPrefixRewrittenAfterCompaction(t *testing.T) {
	pol := cachePolicy(cgconfig.CacheConfig{KeepAlive: true})
	pctx := finishedPctx(200, pipeline.AgentRoleMain)
	pipeline.SetState(pctx, reqThreadStateKey, &reqThread{res: thread.Result{
		ID:              "p:after-compaction",
		AfterCompaction: true,
	}})

	r, ok := recordFor(pctx, "s1", pol, nil, logEmitter{})
	if !ok {
		t.Fatal("recordFor did not record a finished main-thread request")
	}
	if !r.PrefixRewritten {
		t.Fatal("recordFor must set PrefixRewritten when the thread result says this request follows a compaction")
	}
}

// TestRecordForLeavesPrefixRewrittenFalseOnAnOrdinaryTurn is the control: an ordinary turn with
// no compaction and no inherited thread must not be marked as a rewrite.
func TestRecordForLeavesPrefixRewrittenFalseOnAnOrdinaryTurn(t *testing.T) {
	pol := cachePolicy(cgconfig.CacheConfig{KeepAlive: true})
	pctx := finishedPctx(200, pipeline.AgentRoleMain)
	pipeline.SetState(pctx, reqThreadStateKey, &reqThread{res: thread.Result{ID: "p:ordinary"}})

	r, ok := recordFor(pctx, "s1", pol, nil, logEmitter{})
	if !ok {
		t.Fatal("recordFor did not record a finished main-thread request")
	}
	if r.PrefixRewritten {
		t.Fatal("recordFor must not mark an ordinary turn as a prefix rewrite")
	}
}
