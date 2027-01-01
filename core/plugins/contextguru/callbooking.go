package contextguru

import (
	"context"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/accrec"
	"github.com/rossoctl/context-guru/agent"
	cgcomponents "github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/models"
	"github.com/rossoctl/context-guru/thread"
	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/cost/pricing"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/plugins/internal/threadkind"
)

// lateBook is a request's LateOps handler, read by a late call's hook (bookPtr below). A nil
// *lateBook, or a nil bookPtr, means: the accountant was not asked yet (OnRequest's Account hook,
// where pctx's accounting thread becomes final, has not run), not that there is no accountant.
type lateBook = func([]accountant.Operation) int

// One booking path for the engine's own model calls (context-guru#1844, Option B).
//
// The engine records every model call it makes. The plugin books each call once, from that record, and
// sends each call's accountant.call event once.
//
// EVENTS come from exactly two places:
//
//  1. The record hook (callRecordHook, components.CallRecordHook): when a late call's record is
//     written, its event (accrec.LateCall). The library then marks the call EventSent.
//  2. Request end (finishRunCalls): accrec.RunCalls(run, in), the events of this run's calls: the
//     inline calls, and the late calls that this run took from an earlier request's record and that
//     no hook sent (RunCalls skips an EventSent call).
//
// SPENDS send no event:
//
//   - An inline call is a spend op of this request (accrec.CallOps), reported before Compute, with its
//     call facts (acct.ops[].call), keyed by the same id as its event (components.CallIDOf).
//   - A late call is a detached spend in the ledger (accrec.LateSpendOps, accounting.Host.LateOps):
//     from the hook, or at request end for a late call that no hook booked (LateSpendOps skips a
//     SpendBooked call).
//   - A call that another record books (BilledElsewhere: the keeper books a committed substitute or a
//     sweep question on its ping) makes no spend; its event has no cost.
//
// The transport books none of these calls (cgModel, meteredDispatcher.transportBooked), and the
// #2585 billed-elsewhere callback is gone.

// runCallsKey is this plugin's state key for the run whose calls finishRunCalls books and sends at
// request end, once.
const runCallsKey = "context-guru.run-calls"

type runCalls struct{ run *cgcomponents.RunReport }

// bookRunCalls reports the inline model calls of run as spend ops of pctx's request, with their call
// facts, and keeps run for request end (finishRunCalls). Called from the Account hook, before Compute,
// on every request the engine ran on, whether or not the body changed.
func (p *ContextGuru) bookRunCalls(pctx *pipeline.Context, run *cgcomponents.RunReport) {
	calls := accrec.RunModelCalls(run)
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
	pipeline.SetState(pctx, runCallsKey, &runCalls{run: run})
}

// callRecordHook books one late call of pctx's request when its record is written: a detached spend
// when it bills and no other record books it, and its accountant.call event. Everything it needs is
// read here, on the request goroutine; the hook runs later, on the call's goroutine, and reads no
// pctx.
//
// early is the LateOps handler taken here, on the request goroutine, before pctx's accounting
// thread is final (reportResult's SetAccountingThread, inside OnRequest's Account hook, runs after
// this): a late call that takes it books on the default-rule thread ("main" on a prefix-continuity
// thread, never the request's own "p:<id>"; review finding on PR #2617, the ledger then disagreed
// with the call's own accountant.call event). bookPtr carries the handler Account takes once the
// thread is settled; the hook prefers that one, read on its own goroutine, and falls back to early
// only when bookPtr is still empty -- Account has not run yet, or never will (lifecycle.Prepare's
// own fail-open panic path). The fallback must not call LateOps itself here: a late call's own
// goroutine must not read the live pctx (review finding on PR #2617, comment 5084193009) --
// accounting.Host.LateOps reads pctx.Extensions.Custom (SetState/GetState) and the redirect and
// thread fields, none of it synchronized against the request goroutine still writing pctx (for
// example inferenceparser.settleCost's SetState, while a request whose Account hook panicked is
// still in RunResponseFrame/RunFinish). Taking early here, instead, reads pctx exactly once, on the
// request goroutine, the same guarantee the hook's own doc comment above gives every other field it
// closes over (pricer, at, in, hostOf).
func (p *ContextGuru) callRecordHook(pctx *pipeline.Context) (hook cgcomponents.CallRecordHook, books cgcomponents.CallBooking, bookPtr *atomic.Pointer[lateBook]) {
	haveAcct := p.acct != nil && pctx.SessionID != ""
	emit := p.events != nil && pctx.SessionID != ""
	if !haveAcct && !emit {
		return nil, cgcomponents.CallBooking{}, nil
	}
	var early lateBook
	if haveAcct {
		bookPtr = new(atomic.Pointer[lateBook])
		// OnRequest already resolved the request's thread (resolveThread, before this is called)
		// -- name it now, on the request goroutine, the same values reportResult names it with
		// again, redundantly, once Account runs (SetAccountingThread, idempotent). Without this, a
		// call whose hook fires before Account -- not only Prepare's fail-open panic path, also a
		// plain detached call that returns quickly -- took early on the default-rule thread
		// ("main" on a prefix-continuity request), while its own accountant.call event (which maps
		// call.ParentThread independently of pctx) correctly named "p:<id>": CodeRabbit review on
		// PR #2617.
		if th, ok := requestThread(pctx); ok {
			if id, parent, ok := accountingThread(th); ok && pctx.Subagent() == "" {
				pctx.SetAccountingThread(id, parent)
			}
		}
		early = p.acct.LateOps(pctx)
	}
	// What the hook books, so the library marks only that (EventSent, SpendBooked), and the request that
	// later takes the record books the rest. With both on, as in production, it books both.
	books = cgcomponents.CallBooking{Event: emit, Spend: haveAcct}
	pricer, at, in := p.callPricer(pctx), pctx.StartedAt, p.callIn(pctx, pctx.StartedAt)
	hostOf := p.hostOf(pctx)
	events := p.events
	return func(_ string, call cgcomponents.ModelCall) {
		if haveAcct {
			book := early
			if b := bookPtr.Load(); b != nil {
				book = *b
			}
			if ops, _ := accrec.LateSpendOps([]cgcomponents.ModelCall{call}, pricer, at); len(ops) > 0 {
				for i := range ops {
					ops[i].Call.Host = hostOf(ops[i].Call.Model)
				}
				p.bookLate(book, ops)
			}
		}
		if emit {
			if ev, ok := accrec.LateCall(call, in); ok {
				ev.Call.Host = hostOf(ev.Call.Model)
				// x.thread_kind (context-guru#1916): call.ParentThread is this call's OWN engine
				// thread id -- exactly what in.ThreadOf (accountingThreadOf) maps into ev.Thread.ID
				// -- not pctx's accounting thread, which can disagree with it (this function's own
				// doc comment above, CodeRabbit review on PR #2617). call.ParentThread is always
				// one of the engine's own 3 shapes ("", "a:<id>", "p:<hash>"): resolveThread
				// (thread.go) wraps a bare Cortex subagent header into "a:<id>" through
				// thread.HeaderAgentID before the engine ever sees it, so ThreadKind classifies it
				// correctly, unlike accountingThreadOf's OWN "a:" stripping, which would turn it
				// back into a bare id ev.Thread.ID carries for Cortex's own use.
				ev.Extra = threadkind.ExtraValue(threadkind.ThreadKind(call.ParentThread))
				events.Call(ev)
			}
		}
	}, books, bookPtr
}

// finishRunCalls runs at request end (OnFinish), once: it books each late call of the run that no hook
// booked as a detached spend (LateSpendOps skips a SpendBooked call), and sends the events of the run
// (accrec.RunCalls: the inline calls, and the late calls no hook sent). No event when the events export
// is off.
func (p *ContextGuru) finishRunCalls(pctx *pipeline.Context) {
	st := pipeline.GetState[runCalls](pctx, runCallsKey)
	if st == nil {
		return
	}
	pipeline.SetState[runCalls](pctx, runCallsKey, nil)
	if ops := p.lateSpendOps(pctx, accrec.RunModelCalls(st.run)); len(ops) > 0 {
		var book func([]accountant.Operation) int
		if p.acct != nil {
			book = p.acct.LateOps(pctx)
		}
		p.bookLate(book, ops)
	}
	if p.events == nil || pctx.SessionID == "" {
		return
	}
	// x.thread_kind (context-guru#1916): threadkind.ThreadKind needs each call's OWN raw engine
	// thread id (ModelCall.ParentThread), not pctx's accounting thread (callRecordHook's own doc
	// comment above gives the same reason). RunCalls' events.Call carries only the id
	// in.ThreadOf (accountingThreadOf) already mapped into Thread.ID, which loses that raw shape,
	// so the map below is built from RunModelCalls first, keyed by the same id CallEvent gives
	// each event (RunModelCalls already fills ModelCall.ID with components.CallIDOf when empty).
	calls := accrec.RunModelCalls(st.run)
	parentThreadByID := make(map[string]string, len(calls))
	for _, c := range calls {
		parentThreadByID[c.ID] = c.ParentThread
	}
	for _, ev := range accrec.RunCalls(st.run, p.callIn(pctx, pctx.StartedAt)) {
		ev.Call.Host = p.callHost(pctx, ev.Call.Model)
		ev.Extra = threadkind.ExtraValue(threadkind.ThreadKind(parentThreadByID[ev.ID]))
		p.events.Call(ev)
	}
}

// bookLate books ops, the detached spends of billed late calls, with book (accounting.Host.LateOps), and
// counts in late_model_calls_dropped each one that no accountant booked: book is nil (no accountant, or
// a request with no session), or it accepted fewer (the host is closed). The counter keeps its meaning:
// a billed model call whose spend no accountant booked.
func (p *ContextGuru) bookLate(book func([]accountant.Operation) int, ops []accountant.Operation) {
	n := 0
	if book != nil {
		n = book(ops)
	}
	if dropped := len(ops) - n; dropped > 0 {
		p.lateModelCalls.Add(int64(dropped))
	}
}

// lateSpendOps are the detached spend ops of the late calls of calls (accrec.LateSpendOps), each at the
// host its call went to.
func (p *ContextGuru) lateSpendOps(pctx *pipeline.Context, calls []cgcomponents.ModelCall) []accountant.Operation {
	ops, _ := accrec.LateSpendOps(calls, p.callPricer(pctx), pctx.StartedAt)
	for i := range ops {
		ops[i].Call.Host = p.callHost(pctx, ops[i].Call.Model)
	}
	return ops
}

// callIn is what a call event of pctx's request needs beside the call: the accounting session, the
// request's start (the fallback send time), the parent request's time (the price time; zero when not
// known), the pricer, the thread mapping, and the parent request's raw person key (UserKey,
// context-guru#1908/accountant#260) -- from callUserKey below.
func (p *ContextGuru) callIn(pctx *pipeline.Context, parentAt time.Time) accrec.LateCallIn {
	return accrec.LateCallIn{Session: pctx.SessionID, At: pctx.StartedAt, ParentAt: parentAt,
		Pricer: p.callPricer(pctx), ThreadOf: accountingThreadOf, UserKey: callUserKey(pctx)}
}

// callUserKey is the parent request's raw person key for a call event's identity.user_hash
// (accrec.LateCallIn.UserKey), in the §5 order docs/events/events.md gives: subjectOf(pctx)
// first, the host's own auth identity; else accrec.RawUserKey(agent.Identify(pctx.Headers),
// pctx.ClientBody()) -- the client's PRISTINE body, never pctx.Body, which the engine may have
// rewritten, the same rule inferenceparser's userHashFor uses for the request event itself. "" when
// neither source names a person. The events module hashes it; this call site never does.
func callUserKey(pctx *pipeline.Context) string {
	if pctx == nil {
		return ""
	}
	if sub := subjectOf(pctx); sub != "" {
		return sub
	}
	return accrec.RawUserKey(agent.Identify(pctx.Headers), pctx.ClientBody())
}

// subjectOf is the §5 order's item 1, the host's own auth identity for pctx:
// pctx.Identity.Subject() when pctx and its Identity are both set and Subject() answers
// non-empty, else "". Shared by callUserKey and pingEmitter (ping.go) so a call event and a
// keep-alive ping of the same request agree on which source won (cortex PR#2665 review).
func subjectOf(pctx *pipeline.Context) string {
	if pctx == nil || pctx.Identity == nil {
		return ""
	}
	return pctx.Identity.Subject()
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
