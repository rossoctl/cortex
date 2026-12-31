package contextguru

import (
	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/cgevents"
	"github.com/rossoctl/context-guru/keepalive"
	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/pipeline"
)

// This file adapts context-guru's cgevents package (accountant#85/#150's shared implementation,
// github.com/rossoctl/context-guru/cgevents) to this plugin's own call sites, so Cortex builds
// events.CGEngineFacts (docs/events/events.md §6.9.1-§6.9.3) with the SAME code context-guru's own
// proxy uses for the same engine state, instead of a second, independently maintained copy.
// cgevents.go/keeper.go/names.go's own doc comments record the real lifecycle differences between
// the two hosts this adaptation bridges -- not merely renamed functions. core/accounting cannot
// import context-guru (the host-concept boundary, this repo's own CLAUDE.md), so this adaptation
// lives here, where apply.Result/keepalive.Record are already in scope, and hands the result to
// core/accounting/events_facts.go's SetCGEngineFacts for inferenceparser's emitRequestEvent to
// read back (that package cannot import this one either, for the same reason).

// hostPhaseFor answers cache.host_phase (accountant/events §6.8, context-guru#1912) for res, the
// SAME apply.Result OnRequest already holds as finalRes when buildCGEngineFacts builds cg.* from
// it. It is the one mapping, apply.HostCachePhase, over res.Trace.ColdCache/.ColdCacheKnown --
// never a second cold computation here (research's finding 1 on #1912: the inputs, prevAt, the
// TTL floor and the 1-hour tier, are store state only apply.go's own cold check can read).
func hostPhaseFor(res apply.Result) string {
	return apply.HostCachePhase(res.Trace.ColdCache, res.Trace.ColdCacheKnown)
}

// cgApplied answers cg.applied (accountant/events §6.9.1: "the forwarded body is the compacted
// one") the way OnRequest needs it. bodyApplied -- did THIS plugin's own SetBody write actually
// land -- has no equivalent in context-guru's own proxy, which has no second writer ahead of the
// engine (cgevents.Applied's own doc comment on why ITS signature has no such parameter); Cortex's
// pipeline does, so a non-observe writer ahead of this plugin can already have enforced its own
// bytes, leaving this plugin's own SetBody call a shadow write. Neither signal alone is the full
// answer: bodyApplied does not know about a bypass, a Declined rebuild or a recovered panic, and
// cgevents.Applied -- built for a host with none of those second-writer cases -- does not know
// about this one. The two must both read true for cg.applied to be true.
func cgApplied(bodyApplied, observe bool, trace apply.Trace) bool {
	return bodyApplied && cgevents.Applied(observe, trace)
}

// buildCGEngineFacts builds the request-time groups of CGEngineFacts: cgevents.BuildEngineFacts
// for everything it can read off res.Trace, applied set to the FULL answer OnRequest already
// computed (cgApplied, above -- never recomputed from res.Trace alone, which would miss
// bodyApplied's own shadow-write signal), and cg.Defer, which cgevents cannot build itself: tool
// deferral is not an apply.Trace or components.Report field in this plugin's own pipeline, it is
// stashed on pctx by deferTools (tooldecl.go's deferState/deferStateKey). KA is left nil here;
// OnFinish's fillKeeperFacts sets it once the response (and so the keeper's wait plan) is known.
func (p *ContextGuru) buildCGEngineFacts(pctx *pipeline.Context, res apply.Result, applied bool,
	compactionPoint int, compactionPointSource string) *events.CGEngineFacts {
	cg := cgevents.BuildEngineFacts(pctx.Observing(), res.Trace, p.preset, compactionPoint, compactionPointSource)
	cg.Applied = applied
	cg.FallbackReason = ""
	if !cg.Applied {
		cg.FallbackReason = cgevents.FallbackReason(res.Trace)
	}
	cg.Defer = deferFactsFor(pctx)
	return cg
}

// deferFactsFor reads cg.defer.* off this request's tool-deferral decision, stashed as deferState
// by deferTools (tooldecl.go), which only runs and only sets deferState when the library actually
// decided something (di != nil there). Returns nil when deferral did not run this request, same as
// cgevents.DeferFactsFor's own nil-di case.
func deferFactsFor(pctx *pipeline.Context) *events.DeferFacts {
	st := pipeline.GetState[deferState](pctx, deferStateKey)
	if st == nil {
		return nil
	}
	return cgevents.DeferFactsFor(st.di)
}

// fillKeeperFacts sets cg.ka.* on the CGEngineFacts buildCGEngineFacts already stashed for pctx
// (SetCGEngineFacts), once OnFinish's recordFor has built r and Record has run -- the same
// ordering requirement cgevents.FillKeeperFacts's own doc comment states (r.Key's hold/skip-reason
// state is undefined before Record runs for this request). plugin.go's own OnFinish calls
// p.keeper.Record(r) immediately before this, so that requirement already holds.
func (p *ContextGuru) fillKeeperFacts(pctx *pipeline.Context, r keepalive.Record) {
	if p.keeper == nil {
		return
	}
	cg, ok := accounting.CGEngineFacts(pctx)
	if !ok || cg == nil {
		return
	}
	cgevents.FillKeeperFacts(cg, p.keeper, cgevents.KAInput{
		Key:               r.Key,
		Identity:          r.Identity,
		ToolUseNames:      r.ToolUseNames,
		ToolUseIncomplete: r.ToolUseIncomplete,
		StopReason:        r.Usage.StopReason,
		UsageOK:           r.UsageOK,
		OpenTasks:         r.OpenTasks,
		Subagent:          isSubagent(pctx),
		StartedAt:         r.StartedAt,
	})
}

// fillExpandFacts sets cg.expand.* on the CGEngineFacts buildCGEngineFacts already stashed for
// pctx (SetCGEngineFacts), from acc (a *cgevents.ExpandAccumulator, plugin_expand.go's
// expandAccFor), once every call site that can note an expand this request has run: OnRequest's
// repairExpandErrors (a client's own error answer to an earlier, unresolved call) and OnResponse's
// runExpandLoop (the in-band continuation this response itself drove). Two callers, both
// idempotent since acc.Facts() always rebuilds from acc's own running totals: runExpandLoop itself
// (the common case, and what lets a direct OnResponse caller -- its own unit tests -- see the
// right group with no OnFinish involved), and fillExpandFactsForFinish (plugin_expand.go), from
// OnFinish, as the safety net for runExpandLoop's own early returns (markerModeFull off, an
// unreconstructable SSE stream, no thread) that would otherwise drop a note repairExpandErrors
// already made on the same acc earlier in this request (context-guru#1784's second gap). Same
// ordering pattern as fillKeeperFacts above: OnRequest always runs before either caller (plugin.go's
// own pipeline order), so accounting.CGEngineFacts(pctx) is never nil here on any path that reaches
// this point at all (plugin.go's OnRequest sets it on every return path that continues past its
// own self_call/actsOn gate, including the bypass/skip one -- the same gate OnFinish checks before
// ever calling this).
//
// acc is nil-safe through every ExpandAccumulator method (cgevents/expand.go's own doc comment),
// so this is a no-op whenever neither call site ever created one (markerModeFull off, a self-call,
// a path this plugin does not act on, or simply no expand this request) -- the same "no expand was
// possible" nil events.CGEngineFacts reports.
func fillExpandFacts(pctx *pipeline.Context, acc *cgevents.ExpandAccumulator) {
	cg, ok := accounting.CGEngineFacts(pctx)
	if !ok || cg == nil {
		return
	}
	cg.Expand = acc.Facts()
}
