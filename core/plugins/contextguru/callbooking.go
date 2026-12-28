package contextguru

import (
	"context"
	"strings"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/accrec"
	cgcomponents "github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/models"
	"github.com/rossoctl/context-guru/thread"
	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/cost/pricing"
	"github.com/rossoctl/cortex/core/pipeline"
)

// One booking path for the engine's own model calls (context-guru#1844, Option B).
//
// The engine records every model call it makes. The plugin books each call once, from that record:
//
//   - An inline call (Report.Calls of this run) is a spend op of this request (accrec.CallOps),
//     reported before Compute, with its call facts (acct.ops[].call), and one accountant.call event
//     (accrec.InlineCalls), with the same id (events.md §6.15.2 rules 1 and 2).
//   - A late call is booked when its record is written (callRecordHook, components.CallRecordHook):
//     a detached spend in the ledger (accrec.LateSpendOps, accounting.Host.LateOps) and one
//     accountant.call event (accrec.LateCall). The library then marks the call Booked.
//   - A late call that no hook booked (one started before this version, or by a request with no
//     hook) reaches a later request's Report.Calls, and finishLateCalls books it there. LateSpendOps
//     and LateCalls skip a Booked call, so no call is booked twice.
//   - A call that another record books (BilledElsewhere: the keeper books a committed substitute or
//     a sweep question on its ping) gets its event with no cost, and no ledger row.
//
// The transport books none of these calls (cgModel, meteredDispatcher.transportBooked), and the
// #2585 billed-elsewhere callback is gone.

// lateCallsKey is this plugin's state key for the late calls a run took, read once by OnFinish.
const lateCallsKey = "context-guru.late-calls"

type lateCalls struct{ calls []cgcomponents.ModelCall }

// bookRunCalls books the inline model calls of run as spend ops of pctx's request and sends their
// call events, and keeps the late calls it took for OnFinish (finishLateCalls). Called from the
// Account hook, before Compute, on every request the engine ran on, whether or not the body changed.
func (p *ContextGuru) bookRunCalls(pctx *pipeline.Context, run *cgcomponents.RunReport) {
	calls := accrec.RunCalls(run)
	if len(calls) == 0 {
		return
	}
	pricer := p.callPricer(pctx)
	ops, facts, _ := accrec.CallOps(calls, pricer, pctx.StartedAt)
	for i := range ops {
		if ops[i].Call != nil {
			ops[i].Call.Host = p.callHost(pctx, ops[i].Call.Model)
		}
	}
	if len(ops) > 0 {
		pctx.ReportOps(ops...)
	}
	accounting.SetCallFacts(pctx, facts.Calls)
	if p.events != nil && pctx.SessionID != "" {
		for _, ev := range accrec.InlineCalls(calls, p.callIn(pctx, pctx.StartedAt)) {
			ev.Call.Host = p.callHost(pctx, ev.Call.Model)
			p.events.Call(ev)
		}
	}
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

// callRecordHook books one late call of pctx's request when its record is written: a detached spend
// when it bills and no other record books it, and its accountant.call event. Everything it needs is
// read here, on the request goroutine; the hook runs later, on the call's goroutine, and reads no
// pctx.
func (p *ContextGuru) callRecordHook(pctx *pipeline.Context) cgcomponents.CallRecordHook {
	var book func([]accountant.Operation) int
	if p.acct != nil {
		book = p.acct.LateOps(pctx)
	}
	emit := p.events != nil && pctx.SessionID != ""
	if book == nil && !emit {
		return nil
	}
	pricer, at, in := p.callPricer(pctx), pctx.StartedAt, p.callIn(pctx, pctx.StartedAt)
	hostOf := p.hostOf(pctx)
	events := p.events
	return func(_ string, call cgcomponents.ModelCall) {
		if book != nil {
			if ops, _ := accrec.LateSpendOps([]cgcomponents.ModelCall{call}, pricer, at); len(ops) > 0 {
				for i := range ops {
					ops[i].Call.Host = hostOf(ops[i].Call.Model)
				}
				book(ops)
			}
		}
		if emit {
			if ev, ok := accrec.LateCall(call, in); ok {
				ev.Call.Host = hostOf(ev.Call.Model)
				events.Call(ev)
			}
		}
	}
}

// finishLateCalls books the late calls bookRunCalls kept for pctx that no hook booked, once: each
// billed call that no other record books as a detached spend (accounting.Host.LateOps), and each call
// as one accountant.call event. LateSpendOps and LateCalls skip a Booked call. No event when the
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
	// A record taken here keeps no parent time: the zero ParentAt prices at the call's own start.
	for _, ev := range accrec.LateCalls(st.calls, p.callIn(pctx, time.Time{})) {
		ev.Call.Host = p.callHost(pctx, ev.Call.Model)
		p.events.Call(ev)
	}
}

// lateSpendOps are the detached spend ops of calls (accrec.LateSpendOps), each at the host its call
// went to.
func (p *ContextGuru) lateSpendOps(pctx *pipeline.Context, calls []cgcomponents.ModelCall) []accountant.Operation {
	ops, _ := accrec.LateSpendOps(calls, p.callPricer(pctx), pctx.StartedAt)
	for i := range ops {
		ops[i].Call.Host = p.callHost(pctx, ops[i].Call.Model)
	}
	return ops
}

// callIn is what a call event of pctx's request needs beside the call: the accounting session, the
// request's start (the fallback send time), the parent request's time (the price time; zero when not
// known), the pricer, and the thread mapping.
func (p *ContextGuru) callIn(pctx *pipeline.Context, parentAt time.Time) accrec.LateCallIn {
	return accrec.LateCallIn{Session: pctx.SessionID, At: pctx.StartedAt, ParentAt: parentAt,
		Pricer: p.callPricer(pctx), ThreadOf: accountingThreadOf}
}

// accountingThreadOf maps the engine's thread id of a call to the thread id of Cortex's request
// events: the primary thread is "main", a header-named agent's "a:<id>" is "<id>" (Cortex names an
// agent's thread by its id, accounting.ThreadOf), and any other engine thread keeps its id
// (accountingThread).
func accountingThreadOf(engine string) string {
	if engine == thread.Primary {
		return "main"
	}
	if id, ok := strings.CutPrefix(engine, "a:"); ok && id != "" {
		return id
	}
	return engine
}

// callHost is the upstream a model call went to, for its spend op's and event's Host (the endpoint
// Cortex's rate table prices by): the configured static model's host when the call named that
// model, else the request's own host (the incoming model). A static model with the same name as the
// incoming one is priced at the static host.
func (p *ContextGuru) callHost(pctx *pipeline.Context, model string) string {
	return p.hostOf(pctx)(model)
}

// hostOf is callHost as a function of the model only, with what it needs read now, so a hook can
// call it later from another goroutine.
func (p *ContextGuru) hostOf(pctx *pipeline.Context) func(model string) string {
	host, staticModel, staticHost := pctx.Host, "", ""
	if p.static != nil {
		staticModel, staticHost = p.static.model, p.static.host
	}
	return func(model string) string {
		if staticModel != "" && model == staticModel {
			return staticHost
		}
		return host
	}
}

// callPricer is the engine-side view of Cortex's rate table, for the call cost of an event
// (acct.ops[].call.cost, call.cost). It prices each model at the host its call goes to (callHost),
// the same endpoint the ledger prices the call's spend op at, so the two agree.
func (p *ContextGuru) callPricer(pctx *pipeline.Context) hostPricer {
	return hostPricer{res: p.rates, hostOf: p.hostOf(pctx)}
}

// hostPricer is resolverPricer with the endpoint chosen per model (callHost).
type hostPricer struct {
	res    pricing.Resolver
	hostOf func(model string) string
}

func (h hostPricer) Price(ctx context.Context, model string) (models.Price, bool) {
	return resolverPricer{res: h.res, endpoint: h.hostOf(model)}.Price(ctx, model)
}
