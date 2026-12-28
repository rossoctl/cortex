package contextguru

import (
	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/accrec"
	"github.com/rossoctl/context-guru/accwire"
	cgcomponents "github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/pipeline"
)

// One booking path for the engine's own model calls (context-guru#1844, Option B).
//
// The engine records every model call it makes: Report.Calls holds the inline calls of this run,
// and the late calls of earlier requests that this run took from the session's deferred record
// (a detached summary, a held summary, a sweep question, a keep-alive substitute, a late call that
// failed). The plugin books each call from that record, once:
//
//   - An inline call is a spend op of this request (accrec.CallOps), reported before Compute, with
//     its call facts (acct.ops[].call) for the request event.
//   - A late call is a detached spend in the ledger (accounting.Host.LateOps), and one
//     accountant.call event (accrec.LateCalls). A call that another record already books
//     (BilledElsewhere: the keeper books a committed substitute on its ping) gets the event with no
//     cost and no ledger row.
//
// The transport books none of these calls (cgModel, meteredDispatcher.transportBooked), and the
// #2585 billed-elsewhere callback is gone, so no call is booked twice.

// lateCallsKey is this plugin's state key for the late calls a run took, read once by OnFinish.
const lateCallsKey = "context-guru.late-calls"

type lateCalls struct{ calls []cgcomponents.ModelCall }

// bookRunCalls books the model calls of run: the inline ones as spend ops of pctx's request, now,
// and the late ones at OnFinish (finishLateCalls). Called from the Account hook, before Compute.
func (p *ContextGuru) bookRunCalls(pctx *pipeline.Context, run *cgcomponents.RunReport) {
	calls := accrec.RunCalls(run)
	if len(calls) == 0 {
		return
	}
	ops, facts, _ := accrec.CallOps(calls, p.callPricer(pctx), pctx.StartedAt)
	for i := range ops {
		if ops[i].Call != nil {
			ops[i].Call.Host = p.callHost(pctx, ops[i].Call.Model)
		}
	}
	if len(ops) > 0 {
		pctx.ReportOps(ops...)
	}
	accounting.SetCallFacts(pctx, facts.Calls)
	var late []cgcomponents.ModelCall
	for _, c := range calls {
		if accrec.IsLateCall(c) {
			late = append(late, c)
		}
	}
	if len(late) > 0 {
		pipeline.SetState(pctx, lateCallsKey, &lateCalls{calls: late})
	}
}

// finishLateCalls books the late calls bookRunCalls kept for pctx, once: each billed call that no
// other record books as a detached spend (accounting.Host.LateOps, the ledger and /v1/usage), and
// each call as one accountant.call event (accrec.LateCalls, once per call id). No event when the
// events export is off.
func (p *ContextGuru) finishLateCalls(pctx *pipeline.Context) {
	st := pipeline.GetState[lateCalls](pctx, lateCallsKey)
	if st == nil {
		return
	}
	pipeline.SetState[lateCalls](pctx, lateCallsKey, nil)
	if p.acct != nil {
		if book := p.acct.LateOps(pctx); book != nil {
			if ops := p.lateSpendOps(pctx, st.calls); len(ops) > 0 {
				book(ops)
			}
		}
	}
	if p.events == nil || pctx.SessionID == "" {
		return
	}
	in := accrec.LateCallIn{Session: pctx.SessionID, At: pctx.StartedAt, Pricer: p.callPricer(pctx)}
	for _, ev := range accrec.LateCalls(st.calls, in) {
		p.events.Call(ev)
	}
}

// lateSpendOps are the detached spend ops of the late calls that bill: one for each call that is
// not BilledElsewhere and has usage, with the call's id, its component's operator and its tiers.
//
// The ModelCall mapping is the same as accrec's own (modelCallOf, unexported): the four tiers as
// the provider billed them, the output, Detached true. accrec exports no op for a late call,
// because the context-guru proxy has no detached ledger.
func (p *ContextGuru) lateSpendOps(pctx *pipeline.Context, calls []cgcomponents.ModelCall) []accountant.Operation {
	var ops []accountant.Operation
	seen := map[string]bool{}
	for _, c := range calls {
		if c.BilledElsewhere || c.PromptTokens+c.CompletionTokens+c.CacheRead+c.CacheWrite == 0 {
			continue
		}
		id := c.ID
		if id != "" {
			if seen[id] {
				continue
			}
			seen[id] = true
		}
		ops = append(ops, accountant.Operation{
			ID: id, Kind: accountant.KindSpend, Operator: accwire.Operator(c.Component),
			Call: &accountant.ModelCall{
				Host: p.callHost(pctx, c.Model), Model: c.Model, Detached: true,
				Usage: accountant.CallUsage{Usage: accountant.Usage{Input: int(c.PromptTokens),
					CacheRead: int(c.CacheRead), CacheWrite: int(c.CacheWrite), CacheWrite1h: int(c.CacheWrite1h)},
					Output: int(c.CompletionTokens)},
			},
		})
	}
	return ops
}

// callHost is the upstream a model call went to, for its spend op's Host (the endpoint Cortex's
// rate table prices by): the configured static model's host when the call named that model, else
// the request's own host (the incoming model). A static model with the same name as the incoming
// one is priced at the static host.
func (p *ContextGuru) callHost(pctx *pipeline.Context, model string) string {
	if p.static != nil && model != "" && model == p.static.model {
		return p.static.host
	}
	return pctx.Host
}

// callPricer is the engine-side view of Cortex's rate table, for the call cost of an event
// (acct.ops[].call.cost, call.cost). nil when the plugin has no rate table.
func (p *ContextGuru) callPricer(pctx *pipeline.Context) resolverPricer {
	return resolverPricer{res: p.rates, endpoint: pctx.Host}
}
