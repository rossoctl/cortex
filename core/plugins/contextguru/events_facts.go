package contextguru

import (
	"sort"
	"strings"

	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/apply"
	cgcomponents "github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/keepalive"
	"github.com/rossoctl/context-guru/tooldefer"
	"github.com/rossoctl/context-guru/waitcause"
	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/pipeline"
)

// This file builds events.CGEngineFacts (accountant/events §6.9.1-§6.9.3) from the context-guru
// engine's own request-time and response-time state. It is the only place in Cortex that may do
// so: core/accounting cannot import context-guru (the host-concept boundary, CLAUDE.md), so the
// value is built here, where apply.Result/components.Report/keepalive.* are already in scope, and
// handed to core/accounting/events_facts.go's SetCGEngineFacts for inferenceparser's
// emitRequestEvent to read back (that package cannot import this one either, for the same
// reason). buildCGEngineFacts fills the request-time groups (Mode, Applied, Sweep, Defer,
// Components, ...); fillKeeperFacts fills .KA once the keeper has decided the response's wait
// plan, in OnFinish, after buildCGEngineFacts already ran in OnRequest.
//
// Every value below traces to a real context-guru field; see the PR description for the handful
// this PR could not source (FallbackReason's below_threshold/panic cases, PrefixRewritten,
// Names.Presets' own enumeration, and tool-deferral's WrongGuesses/Searches/DroppedSearches/
// Retries400, which only tooldefer.Flow.Book computes and Cortex never calls it).

// sweepComponentName is extract_sweep.go's own registration name (dash/sweepattr.go's
// SweepComponent), the Report.Component value cg.sweep.* reads off res.Trace.Run.Components.
const sweepComponentName = "extract_llm_sweep"

// kaSkipReasonNorm normalizes keepalive's Reason* consts (keepalive/manualhold.go) to
// cg.ka.skip_reason's enum-value shape (docs/events/events.md §6.12.4, `^[a-z][a-z0-9_]{0,31}$`):
// the library's own values are human phrases with spaces ("not opted in"), which
// events.Names.validate rejects outright. This is a reformat of a real, closed, already-exhaustive
// set (every Reason* const context-guru declares has an entry here; TestReasonConstsCovered-style
// completeness is enforced by CGKASkipReasonValues below, built FROM this map, never the reverse),
// not a fabricated case: every input maps to one real, distinct output.
var kaSkipReasonNorm = map[string]string{
	keepalive.ReasonNotOptedIn:  "not_opted_in",
	keepalive.ReasonTooLarge:    "too_large",
	keepalive.ReasonExpired:     "expired",
	keepalive.ReasonOverBudget:  "over_budget",
	keepalive.ReasonNotWorth:    "not_worth_it",
	keepalive.ReasonUnsupported: "unsupported",
	keepalive.ReasonPingsUsed:   "pings_used",
	keepalive.ReasonStopped:     "stopped",
	keepalive.ReasonBelowLimits: "below_limits",
	keepalive.ReasonDone:        "done",
	keepalive.ReasonNoEntry:     "no_entry",
	keepalive.ReasonUnavailable: "unavailable",
}

// CGKASkipReasonValues is Names.Enums["cg.ka.skip_reason"]'s value list (accountant/events
// §6.9.3): every normalized value kaSkipReasonNorm produces, so the allowlist can never go stale
// against the map that actually fills the field. cmd/cortex's buildEventNames wires this in.
var CGKASkipReasonValues = sortedValues(kaSkipReasonNorm)

// CGSweepWarmGateValues is Names.Enums["cg.sweep.warm_gate"] (accountant/events §6.9.1): the 6
// values extract_sweep_warm.go's warmGate can produce (sweepFactsFor's own doc comment).
var CGSweepWarmGateValues = []string{
	"accept", "no_drop_proposed", "no_valid_drop", "no_billed_size", "does_not_pay_deep", "does_not_pay",
}

// CGDeferClientSearchDisabledValues is Names.Enums["cg.defer.client_search_disabled"]
// (accountant/events §6.9.1): tooldefer/gate.go's own two non-empty ClientDisabled reasons.
var CGDeferClientSearchDisabledValues = []string{tooldefer.ReasonUnknownDescription, tooldefer.ReasonBreak}

// CGDeferProbeValues is Names.Enums["cg.defer.probe"] (accountant/events §6.9.1): tooldefer's
// Verdict.String() values (tooldefer/probe.go). deferFactsFor only ever produces "fail" or
// "unknown" today (apply.go's own v != Pass guard never lets "pass" reach Outcome.Why), but "pass"
// is listed too: it is a real value of the same closed Verdict type, just not reachable through
// this field's current source -- a future, cleaner source (a dedicated Outcome.Probe field) could
// produce it without needing a second PR to add it to the allowlist.
var CGDeferProbeValues = []string{"fail", "unknown", "pass"}

// CGKAStrategyValues is Names.Enums["cg.ka.strategy"] (accountant/events §6.9.3). The value is a
// free-form manager-strategy or campaign tag an operator names in their own config
// (keepalive.Resolve's own doc comment), genuinely open-ended -- there is no closed set to
// enumerate. "manual" is the one literal value context-guru itself ever produces, for a
// user-pressed ping (components.KeepAliveReport.Strategy's own doc comment); every operator-named
// strategy or campaign reads as "other" until a host-specific follow-up adds its own real names
// here, which is the correct outcome for a name this package cannot know in advance (same
// position cortexOperators/cortexPlugins are already in for an unlisted plugin).
var CGKAStrategyValues = []string{"manual"}

// sortedValues gives m's values in a stable order, for a deterministic Names.Enums list.
func sortedValues(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// cgApplied answers cg.applied (accountant/events §6.9.1: "the forwarded body is the compacted
// one"), which is a different question from bodyApplied (did OnRequest's SetBody call actually
// land its write?). On a Declined rebuild (declined true), the ORIGINAL body goes upstream
// instead (apply.Result's own doc comment on Declined), which is never the compacted body --
// regardless of bodyApplied, which can still be true on a Declined request when
// envChanged/headTTL1h carries header-only fixes that have nothing to do with the rebuild. A
// prior version of this fix conflated the two into one `applied` variable OnRequest also used
// for its own bookkeeping (SetBilledBody, effortoffer.Retract, reportOps's DryRun stamp, the log
// message), which made a Declined request with a real, landed write take OnRequest's "write did
// not land" branch (review finding). Keeping this as its own function, with its own direct test,
// pins the one thing that must stay true regardless of how OnRequest's own bodyApplied bookkeeping
// evolves: Declined can never read cg.applied=true.
func cgApplied(bodyApplied, declined bool) bool {
	return bodyApplied && !declined
}

// buildCGEngineFacts builds the request-time groups of CGEngineFacts: everything OnRequest knows
// by the time BodyOpts, tool deferral and SetBody have all run. KA is left nil here; OnFinish's
// fillKeeperFacts sets it once the response (and so the keeper's wait plan) is known.
func (p *ContextGuru) buildCGEngineFacts(pctx *pipeline.Context, res apply.Result, applied bool,
	compactionPoint int, compactionPointSource string) *events.CGEngineFacts {
	cg := &events.CGEngineFacts{
		// cg.mode: pctx.Observing() is the dispatch's real policy for this request (the same read
		// componentsModeFor already made, just mapped to the schema's own observe|enforce pair
		// instead of components.Mode's sync|observe one -- the two are not the same enum).
		Mode:       map[bool]string{true: "observe", false: "enforce"}[pctx.Observing()],
		Applied:    applied,
		CacheAware: res.Trace.CacheAware,
		Preset:     p.preset,
		// CompactionPoint/Source are the same two values OnRequest already computed for
		// accounting.SetRequestWindow (compactionPointFor), not re-derived.
		CompactionPoint:    &compactionPoint,
		CompactionPointSrc: compactionPointSource,
		FrozenTokens:       res.Trace.FrozenTokens,
	}
	// cg.fallback_reason only has real signal for two of the six spec values (events/cgengine.go's
	// own gate: it is only even read when !Applied && Mode == "enforce"). The bypassed case never
	// reaches this function: OnRequest returns before the engine runs, so it stashes its own
	// minimal CGEngineFacts{Applied: false, FallbackReason: "bypassed"} directly, before this
	// builder is ever called (review finding: res.Trace.Bypassed can never be true here, so the
	// case below was dead code -- removed). The Declined-backed case is real; below_threshold and
	// panic have no field anywhere in context-guru (cg-base-engine-research: grepped both repos,
	// zero hits) and are never guessed. Declined itself conflates wire_order and count_changed
	// (rebuildCountChanged returns the same false for both), so it maps to "other" rather than
	// picking one of the two guessing which.
	if res.Trace.Declined {
		cg.FallbackReason = "other"
	}
	if run := res.Trace.Run; run != nil {
		cg.TokensBefore = run.TokensBefore
		cg.TokensAfter = run.TokensAfter
		attempted := res.Trace.AttemptedTokens
		cg.AttemptedTokens = &attempted
		restored := res.Trace.RestoredTokens
		cg.RestoredTokens = &restored
		gross, unique, comps := componentFactsFor(run.Components)
		cg.SavedGross, cg.SavedUnique = gross, unique
		cg.Components = comps
		cg.Sweep = sweepFactsFor(run.Components)
	}
	// cg.prefix_rewritten: no field anywhere tracks whether a change landed inside the previous
	// turn's cached prefix specifically (cg-base-engine-research: checked Ctx.MaxCachedIdx/
	// TailOnly, which gate what a component may touch, not what it did touch). Left nil (absent,
	// "unknown" per the spec's own wording), not fabricated from the cache-safety gates.
	cg.Defer = deferFactsFor(pctx)
	return cg
}

// componentFactsFor builds one events.ComponentFact per component report, in run order, and the
// whole run's SavedGross/SavedUnique. It skips a Discarded report (Report.Discarded's own doc
// comment: a writeback follow-up attributing an already-reported change back to its component,
// not a fresh run -- metrics.go's own addComp makes the same check first).
//
// SavedUnique (both here and the per-run total) dedups by Report.CacheKeys the same way
// metrics.go's addComp does, but the seenKeys set is scoped to THIS run only, not the proxy's
// whole-process history metrics.go tracks. That is a narrower question than the spec's "re-sent
// verbatim on a later turn is not re-counted" (which needs cross-request state this call site does
// not have and this PR does not add), but it is a real computation over real keys, not an
// approximation: it still dedups two components of the SAME request that stashed the same
// content (a real risk the research flagged for extract_llm vs extract_llm_sweep's shared
// "reapplied_*" events). See the PR description for this gap.
func componentFactsFor(comps []cgcomponents.Report) (gross, unique int, facts []events.ComponentFact) {
	if len(comps) == 0 {
		return 0, 0, nil
	}
	seen := map[string]struct{}{}
	facts = make([]events.ComponentFact, 0, len(comps))
	for _, c := range comps {
		if c.Discarded > 0 {
			continue
		}
		saved := c.Saved()
		savedUnique := dedupSaved(saved, c.CacheKeys, seen)
		gross += saved
		unique += savedUnique
		action := "acted"
		switch {
		case c.Err != nil:
			action = "error"
		case c.Reverted:
			action = "reverted"
		case c.Skipped:
			action = "skipped"
		}
		durationMs := int(c.DurationMs)
		fact := events.ComponentFact{
			Name:        c.Component,
			Action:      action,
			Mutated:     len(c.ChangedIdx) > 0 || c.CountChanged,
			SavedGross:  &saved,
			SavedUnique: &savedUnique,
			DurationMs:  &durationMs,
		}
		// first only applies to a fresh act (events/components.go's own doc comment); "gated" and
		// a skip/revert/error's own reason have no 1:1 Report field (Report.Gates counts
		// declines BY NAME, not "the one reason this run didn't act"), so Reason and the "gated"
		// action value are never produced here.
		if action == "acted" {
			first := c.Replays == 0
			fact.First = &first
		}
		if len(c.Gates) > 0 {
			fact.Gates = c.Gates
		}
		facts = append(facts, fact)
	}
	return gross, unique, facts
}

// dedupSaved applies metrics.go's own proportional-dedup formula (saved * newKeys / len(keys)) to
// one report's saved tokens, against seen -- the set of CacheKeys already credited earlier in
// this same run. A report with no keys, or that saved nothing, is counted in full (metrics.go's
// own fallback for a keyless component).
func dedupSaved(saved int, keys []string, seen map[string]struct{}) int {
	if saved <= 0 || len(keys) == 0 {
		return saved
	}
	newKeys := 0
	for _, k := range keys {
		if _, ok := seen[k]; !ok {
			seen[k] = struct{}{}
			newKeys++
		}
	}
	if newKeys == 0 {
		return 0
	}
	return saved * newKeys / len(keys)
}

// sweepFactsFor reads cg.sweep.* off the sweep component's own Report.Events counters (filed by
// extract_sweep_apply.go/extract_sweep_warm.go under the event names named below), filtered to
// sweepComponentName: extract_llm emits the SAME "reapplied_*" event names on its own, unrelated
// Report, and would double-count if this read were not scoped to one component (cg-sweep-defer-
// research's own caveat). Returns nil when the sweep did not run this request (events/cgengine.go:
// nil means "not in cg.components").
func sweepFactsFor(comps []cgcomponents.Report) *events.SweepFacts {
	for _, c := range comps {
		if c.Component != sweepComponentName {
			continue
		}
		ev := c.Events
		sf := &events.SweepFacts{
			AppliedCold:     ev["sweep_applied_cold"],
			AppliedWarm:     ev["sweep_applied_warm"],
			ReferencedLater: ev["sweep_apply_dropped_referenced_later"],
			FalseRef:        ev["sweep_false_ref"],
			FalseRefWarm:    ev["sweep_false_ref_warm"],
			Reapplied:       ev["reapplied_same_session"] + ev["reapplied_cross_session"],
		}
		// warmGate's own 6-value closed set (extract_sweep_warm.go's warmGate, every "return
		// false, ..." plus its one "return true, \"\""'s accept event). At most one of these
		// normally fires per request; accept takes precedence when more than one did, since it is
		// the outcome worth surfacing over a refusal that preceded it on an earlier message.
		switch {
		case ev["sweep_warm_gate_accept"] > 0:
			sf.WarmGate = "accept"
		case ev["sweep_warm_gate_refuse_no_drop_proposed"] > 0:
			sf.WarmGate = "no_drop_proposed"
		case ev["sweep_warm_gate_refuse_no_valid_drop"] > 0:
			sf.WarmGate = "no_valid_drop"
		case ev["sweep_warm_gate_refuse_no_billed_size"] > 0:
			sf.WarmGate = "no_billed_size"
		case ev["sweep_warm_gate_refuse_does_not_pay_deep"] > 0:
			sf.WarmGate = "does_not_pay_deep"
		case ev["sweep_warm_gate_refuse_does_not_pay"] > 0:
			sf.WarmGate = "does_not_pay"
		}
		if v, ok := ev["sweep_warm_rewrite_tokens"]; ok {
			sf.WarmRewriteTokens = &v
		}
		return sf
	}
	return nil
}

// deferFactsFor reads cg.defer.* off this request's tool-deferral decision, stashed as deferState
// by deferTools (tooldefer.go), which only runs and only sets deferState when the library actually
// decided something (di != nil there). Returns nil when deferral did not run this request --
// events/cgengine.go's own "deferral is not in cg.components" case, the closest Cortex has since
// tool deferral is not a registered components.Component with its own Report.
//
// WrongGuesses, Searches and DroppedSearches are left at their zero value: they are computed only
// by tooldefer.Flow.Book (tooldefer/flow.go), which Cortex never calls (there is no .Book( call
// site in this package) -- a true per-request source exists in the library but Cortex does not
// wire it today. Retries400 is the same gap for a different reason: it only exists as
// tooldefer.Gate.Retries, a host-wide running total, never a per-request figure. Reporting these
// four as 0 is a known limitation, not a measured fact; see the PR description.
func deferFactsFor(pctx *pipeline.Context) *events.DeferFacts {
	st := pipeline.GetState[deferState](pctx, deferStateKey)
	if st == nil || st.di == nil {
		return nil
	}
	o := st.di.Outcome
	df := &events.DeferFacts{
		ListTokens:  o.ListTokens,
		Loads:       len(o.Loads),
		DirectCalls: len(o.Direct),
	}
	switch o.ClientDisabled {
	case tooldefer.ReasonUnknownDescription, tooldefer.ReasonBreak:
		df.ClientSearchDisabled = o.ClientDisabled
	}
	// Outcome.Why is a shared free-text field (~12 unrelated reasons); the deferral probe's own
	// verdict is folded into it as "probe_"+Verdict.String() only for Fail/Unknown (a Pass falls
	// through with no "probe_pass", tooldefer/apply.go's own v != Pass guard), so those are the
	// only two values this prefix parse can ever produce -- never a fabricated third.
	if reason, ok := strings.CutPrefix(o.Why, "probe_"); ok {
		switch reason {
		case "fail", "unknown":
			df.Probe = reason
		}
	}
	return df
}

// fillKeeperFacts sets cg.ka.* on the CGEngineFacts buildCGEngineFacts already stashed for pctx
// (SetCGEngineFacts), once OnFinish's recordFor has built r and Record has run. It mutates the
// same *events.CGEngineFacts pointer CGEngineFacts hands back, so emitRequestEvent's later read
// sees .KA filled in -- no second stash call needed (core/accounting/events_facts.go's own doc
// comment on SetCGEngineFacts). A request with no stashed facts (the engine never ran OnRequest,
// or OnRequest returned before reaching BodyOpts) sets nothing: cg.ka.* does not apply without the
// rest of cg.* (events/cgengine.go, encodeCGEngine returns nil for a nil *CGEngineFacts).
func (p *ContextGuru) fillKeeperFacts(pctx *pipeline.Context, r keepalive.Record) {
	if p.keeper == nil {
		return
	}
	cg, ok := accounting.CGEngineFacts(pctx)
	if !ok || cg == nil {
		return
	}
	ka := &events.KeeperFacts{}
	waitCause := p.keeper.WaitingFor(r.Key, r.Identity, r.ToolUseNames, r.ToolUseIncomplete,
		r.Usage.StopReason, r.UsageOK, r.OpenTasks)
	switch waitCause {
	case waitcause.WaitingOwnTool, waitcause.WaitingHuman, waitcause.WaitingBackground,
		waitcause.WaitingTeammate, waitcause.WaitingDone:
		ka.WaitCause = waitCause
		// waitcause.WaitingRetry and WaitingUnknown have no match in the schema's own 6-value list
		// (own_tool|background|human|teammate|done|none), and no context-guru value ever reads as the
		// literal "none" either (cg-keeper-research: grepped waitcause and keepalive, no producer).
		// Left absent rather than guessing which of the two this host means by "none".
	}
	if r.OpenTasks != nil {
		bg, tm := r.OpenTasks.Background, r.OpenTasks.Teammate
		ka.OpenBackground, ka.OpenTeammate = &bg, &tm
	}
	entry, held := p.keeper.Entry(r.Key)
	h := held
	ka.Held = &h
	if held {
		// Strategy only applies when held (events/keeper.go's own doc comment); Tag is "" for a
		// hold with no named manager strategy or campaign, which the Emitter already reads as
		// absent (opsOptionalEnum on an empty string), not "other".
		if entry.Tag != "" {
			ka.Strategy = entry.Tag
		}
		ttl := 300
		if entry.TTL1h {
			ttl = 3600
		}
		ka.GrantedTTLS = &ttl
		subagent := isSubagent(pctx)
		// entry.Policy is the resolved Policy this live entry actually holds (keepalive.Resolve
		// already ran for it), so WaitPings/WaitMinPrefix/BodyLimit read the policy IN FORCE for
		// this wait, not a freshly re-resolved one that could disagree with it.
		planned := entry.Policy.WaitPings(waitCause, subagent)
		ka.PlannedPings = &planned
		minPrefix := entry.Policy.WaitMinPrefix(waitCause, subagent)
		ka.CfgMinPrefixTokens = &minPrefix
		maxPings := planned
		ka.CfgMaxPings = &maxPings
		maxBody := entry.Policy.BodyLimit()
		ka.CfgMaxBodyBytes = &maxBody
		if plans := p.keeper.Plans(r.Key.Tenant, true, r.Key.Session); plans != nil {
			if pl, ok := plans[r.Key.Thread]; ok {
				ms := int(pl.NextPing.Sub(r.StartedAt).Milliseconds())
				ka.WakeDueMs = &ms
				// The keeper only ever commits to its NEXT ping (Plan has no multi-ping
				// schedule -- it can change the plan inside a window, events/keeper.go's own
				// comment on cg.ping.scheduled_offset_ms), so this is a one-element plan, not a
				// synthesized series of future pings this PR has no evidence for.
				if pl.PingsLeft > 0 {
					ka.PlannedOffsetsMs = []int{int(pl.Idle.Milliseconds())}
				}
				ka.PlannedOffsetsSet = true
			}
		}
	} else if reason := p.keeper.PingStates(r.Key.Tenant, true, r.Key.Session).For(r.Key.Thread).Reason; reason != "" {
		// kaSkipReasonNorm's own doc comment: the library's Reason* consts are human phrases
		// ("not opted in"), which the enum-value shape (extraKeyPattern) rejects outright, so the
		// raw string is never assigned here.
		if norm, ok := kaSkipReasonNorm[reason]; ok {
			ka.SkipReason = norm
		}
	}
	cg.KA = ka
}
