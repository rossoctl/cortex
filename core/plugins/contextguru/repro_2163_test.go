package contextguru

import (
	"testing"

	cgconfig "github.com/rossoctl/context-guru/config"
	"github.com/rossoctl/context-guru/thread"
	"github.com/rossoctl/cortex/core/pipeline"
)

// Fixes cortex#2163: recordFor must set keepalive.Record.PrefixRewritten whenever resolveThread
// found that this request is the first one after the client's own compaction. Otherwise the
// keeper reads a cold return after such a request as a 1-hour probe failure and switches the
// route off for the life of the process.
func TestRecordForSetsPrefixRewrittenAfterCompaction(t *testing.T) {
	pol := cachePolicy(cgconfig.CacheConfig{KeepAlive: true})
	pctx := finishedPctx(200, pipeline.AgentRoleMain)

	// Simulate what resolveThread leaves on pctx right after a client compaction.
	pipeline.SetState(pctx, reqThreadStateKey, &reqThread{res: thread.Result{
		ID:              "p:after-compaction",
		AfterCompaction: true,
	}})

	r, ok := recordFor(pctx, "s1", pol, nil, logEmitter{})
	if !ok {
		t.Fatal("recordFor did not record a finished main-thread request")
	}
	if !r.PrefixRewritten {
		t.Fatal("recordFor did not set PrefixRewritten after a client compaction")
	}
}

// recordFor must not mark an ordinary request -- one resolveThread found no rewrite for -- as
// PrefixRewritten; otherwise every cold return would be excused from the 1-hour probe.
func TestRecordForLeavesPrefixRewrittenFalseByDefault(t *testing.T) {
	pol := cachePolicy(cgconfig.CacheConfig{KeepAlive: true})
	pctx := finishedPctx(200, pipeline.AgentRoleMain)

	pipeline.SetState(pctx, reqThreadStateKey, &reqThread{res: thread.Result{
		ID: "p:continues",
	}})

	r, ok := recordFor(pctx, "s1", pol, nil, logEmitter{})
	if !ok {
		t.Fatal("recordFor did not record a finished main-thread request")
	}
	if r.PrefixRewritten {
		t.Fatal("recordFor set PrefixRewritten on a request that did not rewrite the prefix")
	}
}

// TestPrefixRewrittenCoversTheCompactionCallItself is the review's own repro for the gap the
// first PrefixRewritten fix missed: resolveOneHourProbe runs on the first Record of a probe's
// key and releases it unconditionally, and that first Record is the COMPACTION CALL, not the
// post-compaction request AfterCompaction marks. A fix that sets PrefixRewritten only from
// AfterCompaction resolves the probe cold one request early, so the post-compaction return it was
// meant to excuse never sees a live probe.
func TestPrefixRewrittenCoversTheCompactionCallItself(t *testing.T) {
	p := configured(t, `{}`)
	steps := []struct {
		name           string
		body           []byte
		wantCompaction bool
		wantRewritten  bool
	}{
		{"first turn", threadBody(t, "fix the failing test in parser.go"), false, false},
		{"compaction call", threadBody(t, "fix the failing test in parser.go",
			"Your task is to create a detailed summary of the conversation so far"), true, true},
		{"post-compaction", threadBody(t, "Summary: the parser test is fixed. Continue."), false, true},
		{"next turn", threadBody(t, "Summary: the parser test is fixed. Continue.", "now run the tests"), false, false},
	}
	for _, s := range steps {
		pctx := inferencePctx("/v1/messages", s.body)
		pctx.Headers.Set("Authorization", "Bearer caller")
		invokeReq(p, pctx)
		if got := requestIsCompactionCall(pctx); got != s.wantCompaction {
			t.Errorf("%s: requestIsCompactionCall = %v, want %v", s.name, got, s.wantCompaction)
		}
		if got := prefixRewritten(pctx); got != s.wantRewritten {
			t.Errorf("%s: prefixRewritten = %v, want %v", s.name, got, s.wantRewritten)
		}
	}
}
