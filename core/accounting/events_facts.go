package accounting

import (
	"github.com/rossoctl/accountant"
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
	return RequestFacts{
		Meta:      p.meta,
		Thread:    p.accThread,
		Forwarded: p.fwdBody,
		ForwardBP: p.fwdBPs,
		Facts:     p.facts,
	}, result, computed, true
}
