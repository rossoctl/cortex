package accounting

import (
	"github.com/rossoctl/accountant"
	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/cortex/core/pipeline"
)

// RequestFacts are the accountant/events Request fields this host already assembled for pctx's
// record by the time EndRequest ran: Meta, Thread, Forwarded/ForwardBP (body.out) and Facts. A
// caller building an accountant.request event (accountant#85, core/plugins/inferenceparser) reads
// them here instead of rebuilding them from pctx, which this package does not expose.
//
// Client/ClientBP (body.in) are deliberately not here: RequestEnd parses them into clientBody
// locally and never stores them past that call, unlike fwdBody/fwdBPs, which compute's own
// overruleSibling needs again later (see pending's doc comment) and so are kept. Storing them too,
// just for this, is a separate change.
type RequestFacts struct {
	Meta      accountant.RequestMeta
	Thread    accountant.Thread
	Forwarded accountant.Body
	ForwardBP []accountant.Breakpoint
	Facts     accountant.EntryFacts
	// ThreadTurn is this request's thread.turn (accountant/events §6.2), from Host.nextThreadTurn.
	ThreadTurn int
}

// EventRequestFacts gives RequestFacts for pctx, the Result Compute gave it, and ok: true only
// when pctx has a pending record to read them from (EndRequest ran for this request — a
// non-inference request, or one the accountant never saw, has none, and RequestFacts is the zero
// value). When ok is true but Compute itself refused (its own second return value), the caller
// still has Meta/Thread/Facts for an accountant.request event with no Result (acct.computed
// false, docs/events/events.md §8) — EventRequestFacts returns that separately as computed.
//
// Compute is safe to call again here even after Savings already called it once for pctx: Compute
// latches its answer (its own doc comment), so this returns the cached Result instead of pricing
// the request twice.
func (h *Host) EventRequestFacts(pctx *pipeline.Context) (facts RequestFacts, result accountant.Result, computed, ok bool) {
	if h == nil || pctx == nil {
		return RequestFacts{}, accountant.Result{}, false, false
	}
	p := pipeline.GetState[pending](pctx, pendingKey)
	if p == nil {
		return RequestFacts{}, accountant.Result{}, false, false
	}
	result, computed = h.Compute(pctx)
	facts = RequestFacts{Meta: p.meta, ThreadTurn: p.threadTurn}
	// accThread/fwdBody/fwdBPs/facts are the record goroutine's own EndRequest arguments
	// (pending's doc comment): it writes them before closing done. Compute's own skip.Reason
	// paths can return before that wait ever runs (a status-500 request, an unplaced deferral, a
	// resend), so reading them without this check races the still-running goroutine.
	select {
	case <-p.done:
		facts.Thread = p.accThread
		facts.Forwarded = p.fwdBody
		facts.ForwardBP = p.fwdBPs
		// KNOWN GAP (rossoctl/accountant#235, accepted for cortex#2556): p.facts is
		// this host's own copy from Recorder.End's EndRecord.Facts, taken before h.Compute (above)
		// called Price. If this request's own usage disproved a sibling's SharedWarm credit, Price
		// corrected that on the library's OWN internal copy (overruleSibling, requeststate.go), but
		// has no way to return the correction: PriceOut is {Result, Priced, NoResult} only. So
		// facts.Facts.SharedWarm can still read the pre-correction credit here, and a
		// cache.shared_warm.* event can report a credit Price itself decided this request disproved
		// and did not price. Pricing and the library request are correct either way -- only this
		// event attribute can be stale. See rossoctl/accountant#235.
		facts.Facts = p.facts
	default:
	}
	return facts, result, computed, true
}

// engineConfigJSON holds the pctx value SetEngineConfigJSON stashes, for EngineConfigJSON.
type engineConfigJSON struct{ json string }

// engineConfigKey is this package's state key for engineConfigJSON.
const engineConfigKey = "accounting.engine_config_json"

// SetEngineConfigJSON stashes json, the canonical engine config this request's engine (today,
// context-guru) ran with, for EngineConfigJSON to read back. It lives here, in core/accounting,
// rather than in the engine plugin's own package: core/plugins/inferenceparser (the only reader,
// for cg.engine.config_hash, accountant/events §6.1) cannot import that package without an import
// cycle through its own test registration (core/plugins/contextguru/build_test.go), but both
// already import core/accounting.
func SetEngineConfigJSON(pctx *pipeline.Context, json string) {
	pipeline.SetState(pctx, engineConfigKey, &engineConfigJSON{json: json})
}

// EngineConfigJSON gives the engine config JSON SetEngineConfigJSON stashed for pctx, for
// cg.engine.config_hash (accountant/events §6.1). ok is false when nothing called
// SetEngineConfigJSON for this request -- no engine ran on it, or it ran with no config -- in
// which case the caller leaves ConfigJSON absent rather than hashing a config the engine never
// used for the request.
func EngineConfigJSON(pctx *pipeline.Context) (json string, ok bool) {
	c := pipeline.GetState[engineConfigJSON](pctx, engineConfigKey)
	if c == nil || c.json == "" {
		return "", false
	}
	return c.json, true
}

// cgEngineFactsKey is this package's state key for the *events.CGEngineFacts SetCGEngineFacts
// stashes. Same pattern as engineConfigKey above, for the same reason: core/plugins/contextguru
// is the only place that can build this value (it alone imports context-guru), but
// core/plugins/inferenceparser's events_emit.go is the only reader (it builds the rest of
// events.Request), and the two cannot import each other.
const cgEngineFactsKey = "accounting.cg_engine_facts"

// SetCGEngineFacts stashes facts, the context-guru engine's own §6.9.1-§6.9.3 summary for pctx's
// request, for CGEngineFacts to read back. facts is stashed by pointer rather than copied: a
// caller that builds the request-time groups (Mode, Applied, Sweep, Defer, Components, ...) before
// the response is known may get the same pointer back later via CGEngineFacts and fill in .KA
// in place, once the keeper has decided the request's post-response wait plan (recordFor/OnFinish
// run after this call, in a different package that also cannot import context-guru's keepalive
// types here).
func SetCGEngineFacts(pctx *pipeline.Context, facts *events.CGEngineFacts) {
	pipeline.SetState(pctx, cgEngineFactsKey, facts)
}

// CGEngineFacts gives back the *events.CGEngineFacts SetCGEngineFacts stashed for pctx, or nil
// when no engine ran on this request (ok false) -- the caller then leaves HostFacts.CG nil, same
// as a host with no engine (events/cgengine.go's own doc comment).
func CGEngineFacts(pctx *pipeline.Context) (facts *events.CGEngineFacts, ok bool) {
	f := pipeline.GetState[events.CGEngineFacts](pctx, cgEngineFactsKey)
	if f == nil {
		return nil, false
	}
	return f, true
}

// hostPhase holds the pctx value SetHostPhase stashes, for HostPhase.
type hostPhase struct{ phase string }

// hostPhaseKey is this package's state key for hostPhase. Same pattern as cgEngineFactsKey:
// core/plugins/contextguru is the only place that can compute this (it alone imports
// context-guru's apply package and holds the apply.Trace that apply.HostCachePhase reads), but
// cache.host_phase (accountant/events §6.8) is a HostFacts.Cache field, built by
// core/plugins/inferenceparser's emitRequestEvent -- a DIFFERENT package than the one that
// builds cg.* -- and neither package may import the other's host concept.
const hostPhaseKey = "accounting.host_phase"

// SetHostPhase stashes phase, context-guru#1912's cache.host_phase verdict (apply.HostCachePhase
// of this request's apply.Trace.ColdCache/.ColdCacheKnown) for pctx, for HostPhase to read back.
// The caller passes the verdict for every request the engine actually ran on -- hot, cold AND
// unknown all stash a non-empty string here, because the engine did run and did produce a
// verdict, even an "unknown" one (see apply.HostCachePhase's own doc comment on when the verdict
// itself is unknown vs. when the engine never ran at all). A request the engine never reached
// (bypass, no session identity, no pipe/body) never calls this, so HostPhase below reports ok
// false and the caller leaves cache.host_phase absent, not "unknown".
func SetHostPhase(pctx *pipeline.Context, phase string) {
	pipeline.SetState(pctx, hostPhaseKey, &hostPhase{phase: phase})
}

// HostPhase gives back the cache.host_phase verdict SetHostPhase stashed for pctx, for
// HostFacts.Cache.HostPhase (accountant/events §6.8). ok is false when nothing called
// SetHostPhase for this request -- the engine never ran on it -- in which case the caller leaves
// cache.host_phase absent (E4) rather than reporting "unknown" for a request with no verdict at
// all.
func HostPhase(pctx *pipeline.Context) (phase string, ok bool) {
	p := pipeline.GetState[hostPhase](pctx, hostPhaseKey)
	if p == nil {
		return "", false
	}
	return p.phase, true
}

// appliedCalls holds the pctx value SetAppliedCalls stashes, for AppliedCalls.
type appliedCalls struct{ byOp map[string]string }

// appliedCallsKey is this package's state key for appliedCalls. Same pattern as cgEngineFactsKey:
// core/plugins/contextguru builds the map (accrec.AppliedCalls needs the engine's run report), and
// core/plugins/inferenceparser reads it into events.OpsHostFacts.AppliedCalls.
const appliedCallsKey = "accounting.applied_calls"

// SetAppliedCalls stashes byOp for AppliedCalls: each rewrite operation of pctx's request that
// applied the result of an earlier model call, by op id, mapped to that call's id
// (acct.ops[].applied_call, accountant/events §6.9). A nil or empty map stashes nothing.
func SetAppliedCalls(pctx *pipeline.Context, byOp map[string]string) {
	if len(byOp) == 0 {
		return
	}
	pipeline.SetState(pctx, appliedCallsKey, &appliedCalls{byOp: byOp})
}

// AppliedCalls gives back the map SetAppliedCalls stashed for pctx, or nil when none was.
func AppliedCalls(pctx *pipeline.Context) map[string]string {
	if a := pipeline.GetState[appliedCalls](pctx, appliedCallsKey); a != nil {
		return a.byOp
	}
	return nil
}

// callFacts holds the pctx value SetCallFacts stashes, for CallFacts.
type callFacts struct{ byOp map[string]events.CallFacts }

// callFactsKey is this package's state key for callFacts, same pattern as appliedCallsKey.
const callFactsKey = "accounting.call_facts"

// SetCallFacts stashes byOp for CallFacts: the acct.ops[].call host facts of each inline model
// call of pctx's request, keyed by its spend op's id (accrec.CallOps, accountant/events §6.9). A nil
// or empty map stashes nothing.
func SetCallFacts(pctx *pipeline.Context, byOp map[string]events.CallFacts) {
	if len(byOp) == 0 {
		return
	}
	pipeline.SetState(pctx, callFactsKey, &callFacts{byOp: byOp})
}

// CallFacts gives back the map SetCallFacts stashed for pctx, or nil when none was.
func CallFacts(pctx *pipeline.Context) map[string]events.CallFacts {
	if c := pipeline.GetState[callFacts](pctx, callFactsKey); c != nil {
		return c.byOp
	}
	return nil
}

// cgEngineDurationMS holds the pctx value SetCGEngineDurationMS stashes, for CGEngineDurationMS.
type cgEngineDurationMS struct{ ms int }

// cgEngineDurationKey is this package's state key for cgEngineDurationMS.
const cgEngineDurationKey = "accounting.cg_engine_duration_ms"

// SetCGEngineDurationMS stashes ms, the wall-clock time core/plugins/contextguru's OnRequest spent
// inside the context-guru engine call itself (apply.BodyOpts) for pctx's request, for
// CGEngineDurationMS to read back. Same pattern as SetEngineConfigJSON/SetCGEngineFacts above, for
// the same reason: core/plugins/contextguru is the only place that can measure this (it alone
// imports context-guru's apply package and makes the call), but time.cg_engine_ms (accountant/events
// §6.4) is a TimingFacts field, built by core/plugins/inferenceparser's timingFacts -- a DIFFERENT
// package than the one that builds cg.* -- and neither package may import the other's host concept
// (the boundary this value crosses is "which package may know context-guru exists", not "which
// top-level event group the value belongs to"; see docs/events/events.md §6.4's own row and this
// repo's root CLAUDE.md on the import boundary).
func SetCGEngineDurationMS(pctx *pipeline.Context, ms int) {
	pipeline.SetState(pctx, cgEngineDurationKey, &cgEngineDurationMS{ms: ms})
}

// CGEngineDurationMS gives back the duration SetCGEngineDurationMS stashed for pctx, for
// time.cg_engine_ms (accountant/events §6.4). ok is false when nothing called
// SetCGEngineDurationMS for this request -- the engine's OnRequest never reached the apply.BodyOpts
// call (an early return: self_call, bypass, no pipe/body, no session identity) -- in which case the
// caller leaves CGEngineMS absent (nil) rather than reporting a zero duration for an engine call
// that never ran.
func CGEngineDurationMS(pctx *pipeline.Context) (ms int, ok bool) {
	d := pipeline.GetState[cgEngineDurationMS](pctx, cgEngineDurationKey)
	if d == nil {
		return 0, false
	}
	return d.ms, true
}
