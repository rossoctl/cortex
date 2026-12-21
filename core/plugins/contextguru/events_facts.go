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
