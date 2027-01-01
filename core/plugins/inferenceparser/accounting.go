package inferenceparser

import (
	"github.com/rossoctl/accountant"
	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/cost/event"
	"github.com/rossoctl/cortex/core/cost/settle"
	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/pipeline"
)

// accountingComputer is what the parser needs of the accountant host: one priced figure per
// request, and the fields already assembled for an accountant.request event. An interface so a
// test can count the calls and hand back a figure; *accounting.Host is the one implementation.
type accountingComputer interface {
	Savings(pctx *pipeline.Context) ([]event.Saving, accounting.Extras, bool)
	RequestBasis(pctx *pipeline.Context) string
	// EventRequestFacts gives the accounting.RequestFacts already assembled for pctx's record
	// (Meta, Thread, Forwarded, ForwardBP, Facts), the Result Compute gave it (zero when computed
	// is false), and ok, which is true only when pctx has a record to read them from at all. See
	// accounting.Host.EventRequestFacts.
	EventRequestFacts(pctx *pipeline.Context) (facts accounting.RequestFacts, result accountant.Result, computed, ok bool)
	// RequestCostUSD gives pctx's whole request priced from this host's own rate table, for
	// cost.amount and its siblings (accountant/events §6.7). ok is false when the host has no
	// Pricer, pctx has no usage to price, or the rate table has no rate at all for the
	// request's model. See accounting.Host.RequestCostUSD.
	RequestCostUSD(pctx *pipeline.Context) (accounting.CostFigure, bool)
}

// eventEmitter is what the parser needs of the structural-events Emitter: one accountant.request
// event per completed request. An interface so a test can count the calls; *events.Emitter is the
// one implementation.
type eventEmitter interface {
	Request(events.Request)
}

// SetEvents implements plugins.EventsConsumer. Injected only on the outbound build, and only when
// the events export is on (core/accounting/eventsexport).
func (p *InferenceParser) SetEvents(e *events.Emitter) {
	if e == nil {
		p.events = nil // not a typed nil: that would read as set, same reason as SetAccounting
		return
	}
	p.events = e
}

// SetLocalInstall implements plugins.LocalInstallConsumer. BuildWithDeps calls it on every
// build, false included (plugins.Deps.LocalInstall's own doc comment), so an unset deps value
// never leaves p.local at a stale true.
//
// local gates time.tz_offset_min (events_emit.go's hostFacts, via accrec.TZOffsetMin,
// context-guru#1911): only a laptop proxy started from ~/.cortex can say the request's own
// zone says anything about the user. portableMode and builtinStart do NOT set LocalInstall
// (cmd/cortex/main.go) -- either can run in a container whose clock is UTC, and a wrong 0 is
// worse than an absent value, so this plugin never guesses from them.
func (p *InferenceParser) SetLocalInstall(local bool) { p.local = local }

// accountedKey holds the accountant's answer for a request, apart from costSettledKey: the cost
// latch is set only when a record is published, and the accountant is asked whether or not one
// is. A later settle pass reuses the answer rather than asking again.
const accountedKey = "inference-parser.accounted"

// accounted is the accountant's answer for one request. ok is false when it had no figure.
type accounted struct {
	savings []event.Saving
	extras  accounting.Extras
	ok      bool
}

// SetAccounting implements plugins.AccountingConsumer. Injected only on the outbound build, and
// only when accounting is on.
func (p *InferenceParser) SetAccounting(h *accounting.Host) {
	if h == nil {
		p.acct = nil // not a typed nil: that would read as set
		return
	}
	p.acct = h
}

// accountant asks the accountant for this request's savings, once, at the first settle pass that
// has usage OR a decided response, and keeps the answer on the request for any later pass. The
// zero value — no figure — with accounting off or before either arrives: with accounting off, no
// saving is recorded (design §5.3).
//
// A DECIDED RESPONSE IS ASKED EVEN AT A ZERO PROMPT TOTAL. Savings prices from the upstream
// prompt-tier counters, so a request with none of them has nothing for Savings to price — but
// Spends does not depend on those counters at all (each spend record prices from its own
// operator call, spendRecord, savings.go), and the one caller of this method, withAccountant,
// copies Spends from the same Extras. Gating on the prompt total alone used to drop every spend
// on an error status with no prompt usage, or on a request a context-guru component billed
// before an inference-router resend took it past one round (review finding): the completed,
// accepted call never reached the ledger, /v1/usage or the sessions API for either. Host.Compute's
// own checks (PlausibleUsage, SkipReason) still refuse what they always refused; this just stops
// refusing spends for a count Savings alone needed.
//
// "DECIDED" IS StatusCode != 0 OR ResponseDelivered(), NOT A REPORTED OP — an earlier version of
// this check asked whenever pctx.ReportedOps() was non-empty, reasoning that the pass before any
// data arrives (TestSettleCost_CallsAccountingOnce's first call) has no ops either. That was
// wrong: a structural op (tool-prune's removal, say) reports during OnRequest, before the
// response even exists, so that pass's ops list is not empty either, and asking there calls
// Host.Compute with an inference extension that is still all zeros — Compute LATCHES that answer
// (its own doc: "do not call Compute again to retry"), so the real counts that arrive on a later
// pass are never priced at all (review finding, reproduced).
//
// StatusCode alone has its own gap: classifyBrokenStream (forwardproxy/stream.go) resets it to 0
// on a stream cut mid-body, same as a response that was never read, specifically so the outcome
// is not misread as a 200 (its own doc). That is right for the outcome, but wrong for asking the
// accountant: a context-guru call already billed on that request is not undone by the stream
// breaking afterward (review finding — StatusCode alone dropped it where the ReportedOps version
// had not). ResponseDelivered catches that case: every listener marks it once bytes actually
// reached the client, before a mid-stream break can zero StatusCode, so a request that was never
// answered at all (StatusCode 0, not delivered — the pass before any data arrives, or a genuine
// no-provider response, SkipInput's own doc) is still the one case this stays silent for, because
// there is no upstream spend to lose there either.
//
// NOT ASKED WHEN SETTLE REFUSED THE COUNTS (settled.UsageRefused, or RejectedImplausibleUsage): the
// accountant prices its savings from those same counters, so an impossible report would produce an
// impossible saving — the old settle.Avoided measured 2,000,000 tokens avoided at $20 on a record
// marked refused, and refused it for the same reason. Not latched, so a later pass with plausible
// counts is still asked; Host.Compute refuses implausible counts on its own too.
func (p *InferenceParser) accountant(pctx *pipeline.Context, settled settle.Settled) accounted {
	inf := pctx.Extensions.Inference
	if p.acct == nil || inf == nil {
		return accounted{}
	}
	if inf.InputTokens+inf.CacheReadTokens+inf.CacheWriteTokens == 0 && pctx.StatusCode == 0 && !pctx.ResponseDelivered() {
		return accounted{}
	}
	if settled.UsageRefused || settled.RejectedReason == event.RejectedImplausibleUsage {
		return accounted{}
	}
	if st := pipeline.GetState[accounted](pctx, accountedKey); st != nil {
		return *st
	}
	var a accounted
	a.savings, a.extras, a.ok = p.acct.Savings(pctx)
	pipeline.SetState(pctx, accountedKey, &a)
	// The accountant.request event, once per request, at the same gate as the savings figure
	// above: both read the same latched Compute answer, and a request this method already
	// decided not to ask about (no usage, not decided, or a refused usage report) is not one
	// worth an event either.
	//
	// NOT EMITTED HERE. This method runs on the response pass (settleCost, from
	// OnResponse/OnResponseFrame), before context-guru's OnFinish has run — and
	// context-guru's fillKeeperFacts, which fills cg.ka.* on the SAME *events.CGEngineFacts
	// this plugin's emitRequestEvent reads back (accounting.CGEngineFacts), only runs from
	// ITS OWN OnFinish (events_facts.go's own doc comment: the keeper's wait plan is decided
	// in OnFinish's recordFor/Record, strictly after the response pass, not a moment this
	// method could reach earlier). Emitting the event here would always see cg.KA nil. Instead
	// this just stashes inf/settled for OnFinish (below) to build and send the event from,
	// once, for every request that reaches this point — LIFO pipeline.RunFinish order means
	// context-guru's OnFinish (dispatched after this plugin's OnRequest, per its own
	// RequiresAny: inference-parser) runs BEFORE this plugin's OnFinish, so it has already had
	// its chance to fill cg.ka.* by the time OnFinish reads it back. inf/settled are captured
	// here, at the exact moment this method decided an event is owed, rather than re-read from
	// pctx in OnFinish, so a unit test exercising accountant() directly (not through settleCost)
	// does not have to thread settle.Store through pctx as well. See OnFinish in hooks.go.
	if p.events != nil {
		pipeline.SetState(pctx, pendingEventKey, &pendingEvent{inf: inf, settled: settled})
	}
	return a
}

// pendingEventKey is this plugin's key (pipeline.SetState) for pendingEvent: set by accountant
// when this request owes an accountant.request event, read and acted on once by OnFinish.
const pendingEventKey = "inference-parser.pending-event"

// pendingEvent carries what OnFinish needs to build and send the accountant.request event
// accountant decided this request owes, captured at the moment that decision was made.
type pendingEvent struct {
	inf     *model.InferenceExtension
	settled settle.Settled
}

// withAccountant writes the accountant's request-level figures on a cost record: the savings are
// already its Avoided, and these are what belongs to no operator's saving (W7.1).
func withAccountant(rec event.Event, a accounted) event.Event {
	if !a.ok {
		return rec
	}
	rec.UnattributedBreakUSD = a.extras.UnattributedBreakUSD
	rec.InteractionUSD = a.extras.InteractionUSD
	rec.Thread = a.extras.Thread
	rec.SavingsWithheld = a.extras.Withheld
	rec.Spends = a.extras.Spends
	rec.Compaction = a.extras.Compaction
	return rec
}
