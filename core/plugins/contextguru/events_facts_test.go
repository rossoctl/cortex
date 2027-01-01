package contextguru

import (
	"testing"

	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/tooldefer"
	"github.com/rossoctl/cortex/core/pipeline"
)

// This file integration-tests the adapters in events_facts.go: cgApplied, buildCGEngineFacts,
// deferFactsFor and fillKeeperFacts. The classification logic itself (component/sweep dedup,
// kaSkipReasonNorm's completeness, the enum value lists) now lives in, and is unit-tested by,
// context-guru's own cgevents package -- duplicating those tests here would only pin the same
// contract twice.

func TestDeferFactsForRealOutcome(t *testing.T) {
	pctx := &pipeline.Context{Host: "api.anthropic.com", Path: "/v1/messages"}
	pipeline.SetState(pctx, deferStateKey, &deferState{di: &tooldefer.Info{Outcome: tooldefer.Outcome{
		ListTokens:     120,
		Loads:          []string{"grep", "read"},
		Direct:         []string{"bash"},
		ClientDisabled: tooldefer.ReasonBreak,
		Why:            "probe_fail",
	}}})
	df := deferFactsFor(pctx)
	if df == nil {
		t.Fatal("deferFactsFor returned nil, want a real DeferFacts")
	}
	if df.ListTokens != 120 || df.Loads != 2 || df.DirectCalls != 1 {
		t.Errorf("counts = %+v, want ListTokens=120 Loads=2 DirectCalls=1", df)
	}
	if df.ClientSearchDisabled != tooldefer.ReasonBreak {
		t.Errorf("ClientSearchDisabled = %q, want %q", df.ClientSearchDisabled, tooldefer.ReasonBreak)
	}
	if df.Probe != "fail" {
		t.Errorf("Probe = %q, want fail", df.Probe)
	}
}

func TestDeferFactsForNilWhenDeferralDidNotRun(t *testing.T) {
	pctx := &pipeline.Context{}
	if df := deferFactsFor(pctx); df != nil {
		t.Errorf("deferFactsFor = %+v, want nil: deferral made no decision on this request", df)
	}
}

// TestCGApplied pins cgApplied's contract directly (review finding on PR #2549's first version of
// this fix: a test that computes applied itself and feeds it to buildCGEngineFacts can't see
// whether OnRequest's own bookkeeping still uses the right meaning of "applied", because
// bodyApplied and cg.applied answer two different questions -- see cgApplied's doc comment).
// Ported to this swap's wider signature: cgevents.Applied adds the Bypassed/Panicked checks
// Cortex's own version did not have before.
func TestCGApplied(t *testing.T) {
	cases := []struct {
		name        string
		bodyApplied bool
		observe     bool
		trace       apply.Trace
		want        bool
	}{
		// A Declined rebuild whose write still landed (envChanged/headTTL1h carrying header-only
		// fixes unrelated to the rebuild): the forwarded body is the ORIGINAL one, never the
		// compacted one, so cg.applied must read false even though bodyApplied is true.
		{"declined with a landed write", true, false, apply.Trace{Declined: true}, false},
		// An ordinary shadow-write rejection (SetBody false, no Decline involved): cg.applied must
		// read false for the ordinary reason, same as before this fix existed.
		{"not declined, write rejected", false, false, apply.Trace{}, false},
		// bodyApplied true, nothing declined/bypassed/panicked, not observing: the ordinary
		// successful case.
		{"applied cleanly", true, false, apply.Trace{}, true},
		// A recovered panic always fails open to the original body: SetBody's own write (on
		// whatever body shape preceded the panic) can never be the compacted one.
		{"panicked", true, false, apply.Trace{Panicked: true}, false},
		// Observe mode: SetBody is a no-op on bytes (pipeline/context.go), so bodyApplied is
		// already false in practice, but cgApplied must also refuse on the observe signal alone.
		{"observing", true, true, apply.Trace{}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := cgApplied(c.bodyApplied, c.observe, c.trace); got != c.want {
				t.Errorf("cgApplied(%v, %v, %+v) = %v, want %v", c.bodyApplied, c.observe, c.trace, got, c.want)
			}
		})
	}
}

// TestHostPhaseFor pins hostPhaseFor's mapping of res.Trace.ColdCache/.ColdCacheKnown to
// cache.host_phase (accountant/events §6.8, context-guru#1912): cold, hot and unknown, the three
// strings apply.HostCachePhase can give. The mapping itself (apply.HostCachePhase) has its own
// exhaustive tests in context-guru; this pins only that hostPhaseFor reads the right two fields
// off the SAME apply.Result OnRequest holds as finalRes.
func TestHostPhaseFor(t *testing.T) {
	cases := []struct {
		name  string
		trace apply.Trace
		want  string
	}{
		{"cold", apply.Trace{ColdCache: true, ColdCacheKnown: true}, "cold"},
		{"hot", apply.Trace{ColdCache: false, ColdCacheKnown: true}, "hot"},
		{"unknown: verdict not known", apply.Trace{ColdCache: false, ColdCacheKnown: false}, "unknown"},
		// A known verdict of exactly ColdCache=true with ColdCacheKnown=false can't happen in
		// practice (apply.go never sets ColdCache without also setting the known bit), but the
		// mapping itself only ever reads ColdCacheKnown for that branch, so this also pins "known
		// wins" is not a hidden requirement: ColdCache alone, unknown, still reads "unknown".
		{"unknown even with ColdCache true: known bit governs", apply.Trace{ColdCache: true, ColdCacheKnown: false}, "unknown"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := hostPhaseFor(apply.Result{Trace: c.trace}); got != c.want {
				t.Errorf("hostPhaseFor(%+v) = %q, want %q", c.trace, got, c.want)
			}
		})
	}
}

// TestBuildCGEngineFactsDeclinedAlwaysReportsFallback is PR #2549's must-fix review finding's other
// half: apply.Trace.Declined means the rebuild of a message-count change failed and the ORIGINAL
// body goes upstream instead, which can never be the compacted body. This pins buildCGEngineFacts's
// side of that contract: given applied=false and Declined=true, cg.Applied must come out false.
// FallbackReason now comes from cgevents.FallbackReason, which this swap adopts as the more
// accurate answer: unlike Cortex's own prior "other" (chosen because Cortex's own research could
// not rule out wire_order on its own Declined-reading call site), this engine's own apply.go sets
// Trace.Declined from exactly one call, always a message-count change whose rebuild failed, so
// "count_changed" is never a guess here.
func TestBuildCGEngineFactsDeclinedAlwaysReportsFallback(t *testing.T) {
	p := New()
	pctx := &pipeline.Context{Host: "api.anthropic.com", Path: "/v1/messages"}
	res := apply.Result{Changed: true, Trace: apply.Trace{Declined: true}}
	bodyApplied := true // the write landed; irrelevant to cg.applied once Declined is true
	applied := cgApplied(bodyApplied, pctx.Observing(), res.Trace)
	if applied {
		t.Fatal("setup: cgApplied must be false when Declined is true")
	}
	cg := p.buildCGEngineFacts(pctx, res, applied, 0, "")
	if cg.Applied {
		t.Error("cg.Applied = true on a Declined rebuild, want false")
	}
	if cg.FallbackReason != "count_changed" {
		t.Errorf("cg.FallbackReason = %q, want %q", cg.FallbackReason, "count_changed")
	}
}
