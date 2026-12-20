package contextguru

import (
	"regexp"
	"testing"

	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/apply"
	cgcomponents "github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/keepalive"
	"github.com/rossoctl/context-guru/tooldefer"
	"github.com/rossoctl/cortex/core/pipeline"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
)

// enumValuePattern is events/extra.go's own shape for a Names.Enums value
// (docs/events/events.md §6.12.4): every normalized value this package produces must match it,
// or events.Names.validate refuses the whole allowlist at startup.
var enumValuePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

func TestKASkipReasonNormIsCompleteAndShaped(t *testing.T) {
	want := []string{
		keepalive.ReasonNotOptedIn, keepalive.ReasonTooLarge, keepalive.ReasonExpired,
		keepalive.ReasonOverBudget, keepalive.ReasonNotWorth, keepalive.ReasonUnsupported,
		keepalive.ReasonPingsUsed, keepalive.ReasonStopped, keepalive.ReasonBelowLimits,
		keepalive.ReasonDone, keepalive.ReasonNoEntry, keepalive.ReasonUnavailable,
	}
	if len(kaSkipReasonNorm) != len(want) {
		t.Fatalf("kaSkipReasonNorm has %d entries, want %d (every keepalive.Reason* const)", len(kaSkipReasonNorm), len(want))
	}
	seen := map[string]bool{}
	for _, raw := range want {
		norm, ok := kaSkipReasonNorm[raw]
		if !ok {
			t.Errorf("kaSkipReasonNorm has no entry for %q", raw)
			continue
		}
		if !enumValuePattern.MatchString(norm) {
			t.Errorf("kaSkipReasonNorm[%q] = %q does not match the enum-value shape %s", raw, norm, enumValuePattern)
		}
		if seen[norm] {
			t.Errorf("kaSkipReasonNorm produces %q more than once -- two real reasons would collide on the wire", norm)
		}
		seen[norm] = true
	}
	if len(CGKASkipReasonValues) != len(want) {
		t.Errorf("CGKASkipReasonValues has %d values, want %d -- it must list every kaSkipReasonNorm output", len(CGKASkipReasonValues), len(want))
	}
}

func TestComponentFactsForDedupsWithinOneRun(t *testing.T) {
	comps := []cgcomponents.Report{
		{Component: "a", TokensBefore: 100, TokensAfter: 40, CacheKeys: []string{"k1", "k2"}, DurationMs: 5},
		// b saves from the SAME key "k1" a also stashed: half its own 2 keys are new, so its own
		// saved tokens are credited at 1/2 (dedupSaved's own formula), not double-counted in full.
		{Component: "b", TokensBefore: 60, TokensAfter: 40, CacheKeys: []string{"k1", "k3"}, Skipped: false},
		// c is Discarded: a writeback follow-up, not a fresh run, so it contributes nothing and
		// produces no second ComponentFact for the same act.
		{Component: "a", TokensBefore: 10, TokensAfter: 0, Discarded: 10},
	}
	gross, unique, facts := componentFactsFor(comps)
	if len(facts) != 2 {
		t.Fatalf("got %d facts, want 2 (the Discarded report must be skipped)", len(facts))
	}
	if gross != 80 {
		t.Errorf("gross = %d, want 80 (60 from a, 20 from b)", gross)
	}
	// a: no prior keys seen, saved=60, 2/2 new -> 60. b: saved=20, 1/2 new (k3 only) -> 10.
	if unique != 70 {
		t.Errorf("unique = %d, want 70 (60 + 10)", unique)
	}
	if facts[0].Name != "a" || facts[0].Action != "acted" {
		t.Errorf("facts[0] = %+v, want Name=a Action=acted", facts[0])
	}
	if facts[0].First == nil || !*facts[0].First {
		t.Errorf("facts[0].First = %v, want true (Replays == 0)", facts[0].First)
	}
}

func TestSweepFactsForFiltersBySweepComponent(t *testing.T) {
	comps := []cgcomponents.Report{
		// extract_llm (a different component) emits the SAME event names; must not be counted.
		{Component: "extract_llm", Events: map[string]int{"reapplied_same_session": 9}},
		{Component: sweepComponentName, Events: map[string]int{
			"sweep_applied_cold": 2, "sweep_applied_warm": 1, "sweep_false_ref": 1,
			"reapplied_same_session": 3, "sweep_warm_gate_accept": 1, "sweep_warm_rewrite_tokens": 40,
		}},
	}
	sf := sweepFactsFor(comps)
	if sf == nil {
		t.Fatal("sweepFactsFor returned nil, want a real SweepFacts")
	}
	if sf.AppliedCold != 2 || sf.AppliedWarm != 1 || sf.FalseRef != 1 {
		t.Errorf("counts = %+v, want AppliedCold=2 AppliedWarm=1 FalseRef=1", sf)
	}
	if sf.Reapplied != 3 {
		t.Errorf("Reapplied = %d, want 3 (extract_llm's 9 must not be folded in)", sf.Reapplied)
	}
	if sf.WarmGate != "accept" {
		t.Errorf("WarmGate = %q, want accept", sf.WarmGate)
	}
	if sf.WarmRewriteTokens == nil || *sf.WarmRewriteTokens != 40 {
		t.Errorf("WarmRewriteTokens = %v, want 40", sf.WarmRewriteTokens)
	}
}

func TestSweepFactsForNilWhenSweepDidNotRun(t *testing.T) {
	comps := []cgcomponents.Report{{Component: "extract_llm", Events: map[string]int{"reapplied_same_session": 1}}}
	if sf := sweepFactsFor(comps); sf != nil {
		t.Errorf("sweepFactsFor = %+v, want nil: the sweep did not run this request", sf)
	}
}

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

// TestCGApplied pins cgApplied's contract directly (review finding on the first version of this
// fix: a test that computes applied itself and feeds it to buildCGEngineFacts can't see whether
// OnRequest's own bookkeeping -- SetBilledBody, effortoffer.Retract, reportOps's DryRun stamp --
// still uses the right meaning of "applied", because bodyApplied and cg.applied answer two
// different questions (see cgApplied's doc comment). Testing the helper directly, for both
// combinations that matter, is cheaper than reconstructing a real Declined request end to end
// (apply.Trace.Declined is only set after a message-count-changing rebuild fails, which neither
// repo's test suite currently drives through a real pipeline).
func TestCGApplied(t *testing.T) {
	cases := []struct {
		name                  string
		bodyApplied, declined bool
		want                  bool
	}{
		// A Declined rebuild whose write still landed (envChanged/headTTL1h carrying
		// header-only fixes unrelated to the rebuild): the forwarded body is the ORIGINAL one,
		// never the compacted one, so cg.applied must read false even though bodyApplied is true.
		{"declined with a landed write", true, true, false},
		// An ordinary shadow-write rejection (SetBody false, no Decline involved): cg.applied
		// must read false for the ordinary reason, same as before this fix existed.
		{"not declined, write rejected", false, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := cgApplied(c.bodyApplied, c.declined); got != c.want {
				t.Errorf("cgApplied(%v, %v) = %v, want %v", c.bodyApplied, c.declined, got, c.want)
			}
		})
	}
}

// TestBuildCGEngineFactsDeclinedAlwaysReportsFallback is PR #2549's must-fix review finding's other
// half: apply.Trace.Declined means the rebuild of a message-count change failed and the ORIGINAL
// body goes upstream instead (apply/apply.go's own doc comment on Declined), which can never be the
// compacted body. res.Changed can still be true on a Declined rebuild (envChanged or HeadTTL1h set
// it independently of whether the rebuild itself succeeded), so OnRequest used to leave applied at
// its default true in that combination and silently report a declined rebuild as a successful one,
// with fallback_reason suppressed to boot (events/cgengine.go's own gate: fallback_reason is only
// read when !Applied && Mode == "enforce"). The fix is cgApplied (plugin.go/events_facts.go) --
// used here exactly as OnRequest uses it -- so that a Declined rebuild can never read applied=true
// into this builder no matter what res.Changed, SetBody or bodyApplied says. This pins
// buildCGEngineFacts's side of that contract: given applied=false and Declined=true, cg.Applied
// must come out false and cg.FallbackReason must come out "other" (the only one of six spec values
// Declined is allowed to pick -- see the comment on buildCGEngineFacts's own Declined check).
func TestBuildCGEngineFactsDeclinedAlwaysReportsFallback(t *testing.T) {
	p := New()
	pctx := &pipeline.Context{Host: "api.anthropic.com", Path: "/v1/messages"}
	res := apply.Result{Changed: true, Trace: apply.Trace{Declined: true}}
	bodyApplied := true // the write landed; irrelevant to cg.applied once Declined is true
	applied := cgApplied(bodyApplied, res.Trace.Declined)
	if applied {
		t.Fatal("setup: cgApplied must be false when Declined is true")
	}
	cg := p.buildCGEngineFacts(pctx, res, applied, 0, "")
	if cg.Applied {
		t.Error("cg.Applied = true on a Declined rebuild, want false")
	}
	if cg.FallbackReason != "other" {
		t.Errorf("cg.FallbackReason = %q, want %q", cg.FallbackReason, "other")
	}
}

// TestCGEngineFactsRoundTripThroughRealEmitter drives the real events.New + events.WithNames path
// with the SAME value lists cmd/cortex's buildEventNames would assemble from this package's
// exported vars, reusing recordingLogger from events_emit_test.go.
func TestCGEngineFactsRoundTripThroughRealEmitter(t *testing.T) {
	names := events.Names{
		Enums: map[string][]string{
			"cg.sweep.warm_gate":              CGSweepWarmGateValues,
			"cg.defer.client_search_disabled": CGDeferClientSearchDisabledValues,
			"cg.defer.probe":                  CGDeferProbeValues,
			"cg.ka.strategy":                  CGKAStrategyValues,
			"cg.ka.skip_reason":               CGKASkipReasonValues,
		},
	}
	l := &recordingLogger{}
	h, err := events.NewHasher(make([]byte, 32), "study1")
	if err != nil {
		t.Fatalf("NewHasher: %v", err)
	}
	p, err := events.NewProducer("00000000000000000000000000000001", "cortex", "1.2.3")
	if err != nil {
		t.Fatalf("NewProducer: %v", err)
	}
	e, err := events.New(l, h, p, events.WithNames(names))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	warmTokens := 7
	heldTrue := true
	skipReason, ok := kaSkipReasonNorm[keepalive.ReasonNotOptedIn]
	if !ok {
		t.Fatal("kaSkipReasonNorm has no entry for ReasonNotOptedIn")
	}
	cg := &events.CGEngineFacts{
		Mode: "enforce", Applied: true,
		Sweep: &events.SweepFacts{AppliedCold: 1, WarmGate: "accept", WarmRewriteTokens: &warmTokens},
		Defer: &events.DeferFacts{ListTokens: 50, ClientSearchDisabled: tooldefer.ReasonBreak, Probe: "fail"},
		KA:    &events.KeeperFacts{Held: &heldTrue, Strategy: "manual", SkipReason: skipReason},
	}
	e.Request(events.Request{Host: events.HostFacts{CG: cg}})

	if len(l.records) != 1 {
		t.Fatalf("got %d records, want 1", len(l.records))
	}
	for key, want := range map[string]string{
		"cg.sweep.warm_gate":              "accept",
		"cg.defer.client_search_disabled": tooldefer.ReasonBreak,
		"cg.defer.probe":                  "fail",
		"cg.ka.strategy":                  "manual",
		"cg.ka.skip_reason":               skipReason,
	} {
		got, ok := stringAttr(l.records[0], key)
		if !ok {
			t.Errorf("%s is absent", key)
			continue
		}
		if got != want {
			t.Errorf("%s = %q, want %q (not relabeled \"other\")", key, got, want)
		}
	}
	// held=false clears Strategy's own precondition (events/keeper.go: "does not apply when
	// cg.ka.held is false"); skip_reason's normalized value must still round-trip in that case.
	heldFalse := false
	cg.KA = &events.KeeperFacts{Held: &heldFalse, SkipReason: skipReason}
	e.Request(events.Request{Host: events.HostFacts{CG: cg}})
	if len(l.records) != 2 {
		t.Fatalf("got %d records, want 2", len(l.records))
	}
	if _, ok := stringAttr(l.records[1], "cg.ka.strategy"); ok {
		t.Error("cg.ka.strategy is present with held=false, want absent")
	}
	if got, ok := stringAttr(l.records[1], "cg.ka.skip_reason"); !ok || got != skipReason {
		t.Errorf("cg.ka.skip_reason = (%q, %v), want (%q, true)", got, ok, skipReason)
	}
}

func stringAttr(r log.Record, key string) (string, bool) {
	var got string
	var ok bool
	r.WalkAttributes(func(kv attribute.KeyValue) bool {
		if string(kv.Key) == key {
			got, ok = kv.Value.AsString(), true
		}
		return true
	})
	return got, ok
}
