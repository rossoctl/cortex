package accounting

import (
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/accountant/host/providerfacts"
	"github.com/rossoctl/accountant/host/record"
	"github.com/rossoctl/accountant/host/skip"
	"github.com/rossoctl/accountant/host/thinkcount"
	"github.com/rossoctl/cortex/core/accounting/facts"
	"github.com/rossoctl/cortex/core/accounting/wire"
	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/cost/pricing"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
)

// computeWait bounds how long Compute waits for a request's record to be ended. The work is a
// parse and two hashes, normally a few milliseconds; past this the request is recorded with no
// saving rather than held (global constraint: accounting never delays past 2s).
const computeWait = 2 * time.Second

// closeObserveWait bounds how long Close waits for the sink's in-flight observations.
const closeObserveWait = 2 * time.Second

// pendingKey is the pctx state key RequestEnd stores a request's handle under, for Compute.
const pendingKey = "accounting.pending"

// threadBillingCap and threadBillingTrimTo mirror accountant's own thread bound: the library's
// Trackers (internal/engine/state.go:47-114, maxThreads = 10000) drops the threads seen longest
// ago, down to maxThreads - maxThreads/10, once more than maxThreads are held. Host.threadBilling
// is a second, independent map keyed the same way (session + thread), so it is bounded the same
// way rather than growing for the life of the process.
const (
	threadBillingCap    = 10000
	threadBillingTrimTo = threadBillingCap - threadBillingCap/10 // 9000
)

// billingKey is the pctx state key RequestStart stores the client's billing mode under, for
// RequestEnd to read. Only the resulting mode is kept — never the header value it came from
// (accountant R2, and the global constraint that accounting never logs or stores one).
const billingKey = "accounting.billing"

// windowKey is the pctx carrier for a host's per-request window facts, from the host plugin's
// request hook to the accountant's RequestEnd. The two run on separate pipeline passes with no
// other shared state. The request ratio flows the other way — from Compute back to the plugin —
// on the pending handle (RequestRatioOf), not on the pctx map, because Compute must not write that
// map (see release's doc comment: a concurrent caller reads it unlocked).
const windowKey = "accounting.window"

// RequestWindow is a host's per-request window facts, which it stashes on pctx for RequestEnd to
// read (cortex#2280 item 3). It carries the model's resolved context window and the client's own
// compaction point to accountant.RequestMeta.Window and CompactionPoint. A request no host set it
// on leaves both at 0: the library then uses its own default window for the model.
type RequestWindow struct {
	// Window is the model's context window in tokens, 0 when the host does not know it.
	Window int
	// Exact says Window is a figure published for THIS model, not a family guess. A guess is not
	// handed to the library, which declines every fraction trigger on an inexact window anyway.
	Exact bool
	// CompactionPoint is where the client's own compaction acts, in provider-billed tokens; 0 when
	// the host does not know it.
	CompactionPoint int
}

// meta applies the host's window facts to accountant.RequestMeta.Window and CompactionPoint. It is
// the rule context-guru's own accrec.ClientLimits uses, written here because it takes a
// context-guru-internal type that core/accounting cannot import:
//
//   - Window is kept only when it is exact and positive; an inexact or absent window is 0.
//   - CompactionPoint is kept only when the window is also known (exact and positive). The
//     plugin's own compactionPointFor already collapses the client's point and a guessed-window
//     fraction into one int, with no flag left to tell them apart here; an inexact window must
//     therefore be treated as "the point is unknown too", not "pass the guess through as a hard
//     cap" — base sent 0 in every case, and a guessed-window fraction read as a real cap is a
//     regression against that (must-fix review). CompactionPoint is also never negative, and is
//     dropped to 0 when it is at or past a known window (the window itself is then the lower bound
//     the library already applies).
func (w RequestWindow) meta() (window, compactionPoint int) {
	if w.Exact && w.Window > 0 {
		window = w.Window
	}
	if window == 0 {
		return 0, 0
	}
	compactionPoint = w.CompactionPoint
	if compactionPoint < 0 {
		compactionPoint = 0
	}
	if compactionPoint >= window {
		compactionPoint = 0
	}
	return window, compactionPoint
}

// SetRequestWindow stashes a host's window facts on pctx for RequestEnd to read. A host that
// resolves its model's context window calls it in its request hook; RequestEnd sets
// accountant.RequestMeta.Window and CompactionPoint from it. Not called leaves both at 0.
func SetRequestWindow(pctx *pipeline.Context, w RequestWindow) {
	if pctx == nil {
		return
	}
	pipeline.SetState(pctx, windowKey, &w)
}

// RequestRatio is the request ratio Compute priced pctx's request with: the provider's billed
// tokens of the forwarded text and its bytes (accountant.Ratio.Text). A host reads it after
// Compute and keeps it for the thread's next turn (lifecycle.Fin.RatioTokens/RatioBytes).
type RequestRatio struct{ Tokens, Bytes int }

// RequestRatioOf returns the request ratio Compute priced pctx's request with. ok is false when
// Compute booked no figure for it (no record, no usage, or a ratio that was skipped, out of range
// or capped): the host then keeps its last ratio rather than overwriting it with 0. It reads the
// latched answer off the request's pending handle, under the same lock Compute sets it with, so a
// call that races Compute reads either 0 or the final figure, never a half-written one. Call it
// after Compute (lifecycle order: Compute runs in the response phase, this in OnFinish).
func RequestRatioOf(pctx *pipeline.Context) (RequestRatio, bool) {
	if pctx == nil {
		return RequestRatio{}, false
	}
	p := pipeline.GetState[pending](pctx, pendingKey)
	if p == nil {
		return RequestRatio{}, false
	}
	p.computeMu.Lock()
	defer p.computeMu.Unlock()
	if p.ratioTokens <= 0 || p.ratioBytes <= 0 {
		return RequestRatio{}, false
	}
	return RequestRatio{Tokens: p.ratioTokens, Bytes: p.ratioBytes}, true
}

// ratioText is the request ratio Compute priced res with, in the text counts a thread keeps
// (lifecycle.Fin.RatioTokens/RatioBytes). It mirrors context-guru's accrec.RatioTextFor: 0, 0
// (keep none) when the result has no ratio — nothing was priced, or the ratio is out of range —
// and 0, 0 when the ratio is capped, because then its text ratio is only a floor.
func ratioText(res accountant.Result) (tokens, bytes int) {
	if res.Ratio == nil || res.Ratio.Capped() {
		return 0, 0
	}
	return res.Ratio.Text()
}

// Options configure a Host.
type Options struct {
	// Resolver is the process rate table. Savings prices every Result with it (USD, TierUSD).
	Resolver pricing.Resolver
	// SnapshotPath is where the Tracker state is saved every 60s and on Close, and restored
	// from at New. Empty means no snapshot: in a cluster a pod restart starts fresh (design §5.4).
	SnapshotPath string
	// CostRecorders receive the cost record of spend the host makes outside a request (the
	// keep-alive ping, a later task). The ledger writer and the usage aggregator, the same
	// Recorders the session store feeds.
	CostRecorders []session.Recorder
	// Now is the clock. Nil means time.Now.
	Now func() time.Time
	// SubscriptionWeights value a saving on a subscription login in usage-limit units
	// (accounting.subscription_weights). Nil means config.DefaultSubscriptionWeights.
	SubscriptionWeights *config.SubscriptionWeights
	// Sink receives each computed request's Result, once, and each keep-alive ping's, for the
	// llm.savings.* counters (design §5.10). Nil means no metrics.
	Sink *Sink
}

// Host is Cortex's accountant host: one per process, shared by every pipeline a reload builds,
// so the Tracker state survives a reload (Review Focus 5). It implements
// pipeline.RequestAccountant.
//
// It holds nothing per request beyond the handle it leaves on the request's own pctx, and
// nothing per thread beyond what accountant.Trackers keeps (the library bounds that to 10,000
// threads) plus one BillingMode per (session, thread) in billingMode, for keep-alive pings
// (design §5.7); one billed-tier bit per thread in tiers (accountant/host/record.TierStore,
// cortex#2136); one last forwarded body per (session, thread) in siblings, for
// EntryFacts.SharedWarm; and one last request timing per (session, thread) in threadTiming, for
// the accountant/events §6.4 idle-gap fields (threadtiming.go). billingMode, siblings and
// threadTiming are bounded the same way (threadBillingCap/threadBillingTrimTo); tiers keeps its
// own, separate bound (record.TierStoreMax/TierStoreTrimTo) -- the two used to share one map and
// one trim (see billingModeEntry's doc comment), split so each store's eviction no longer depends
// on the other's.
type Host struct {
	// rec runs the accountant calls around one request (accountant/host/record.Recorder, with
	// TrackRequests on): it holds Trackers (each thread's state), Siblings (EntryFacts.SharedWarm,
	// cortex#2136/#2138), Tiers (the billed-tier bit, cortex#2136) and Thinking (the thinking-block
	// count table, design D16, #2280 item 4) -- the four stores this host used to hold and bound by
	// hand, now the library's own, and (with TrackRequests on) the per-request state that lets Price
	// run LowerTTL's tier correction and the SharedWarm overrule itself, replacing this host's own
	// billedOneHour/overruleSibling hand-rolling (cortex#2245).
	rec      *record.Recorder
	resolver pricing.Resolver
	now      func() time.Time
	weights  config.SubscriptionWeights
	sink     *Sink
	// observing counts the sink observations still running (observe); Close waits for them.
	observing sync.WaitGroup

	snapshotPath string
	stop         chan struct{}
	saver        sync.WaitGroup
	// dirty is set when a record changes the Tracker state (EndRequest, Compute), and cleared by
	// a periodic save. The library's Snapshot holds its tracker lock for the whole marshal,
	// which blocks every BeginRequest meanwhile, so an idle process does not take it at all.
	dirty atomic.Bool
	// snapshotTooBig is true while the state is over snapshotMaxBytes, so save WARNs once per
	// crossing. Only save touches it, and saves are serialized: the saveLoop goroutine, then
	// Close after saver.Wait.
	snapshotTooBig bool
	// siblingsTooBig is snapshotTooBig's own flag for the sibling store's share of the file
	// (save, trimSiblingsWire): the two trims are independent, so each warns once per its own
	// crossing.
	siblingsTooBig bool
	closeOnce      sync.Once
	closeErr       error

	mu sync.Mutex
	// closed is set under mu by Close, before it calls observing.Wait(): observe's own Add(1)
	// is also under mu, so the two can never interleave, and no Add can land after Wait has
	// started (review finding — Add concurrent with Wait on a zero-count WaitGroup is
	// documented misuse, which a keeper Ping or an in-flight observe racing shutdown could hit).
	closed      bool
	recorders   []session.Recorder
	billingMode map[threadBillingKey]billingModeEntry
	// threadTurn holds each (session, thread)'s last request index, for accountant/events §6.2's
	// thread.turn (events_facts.go's EventRequestFacts). Bounded the same way as billingMode;
	// see threadTurnEntry's doc comment.
	threadTurn map[threadBillingKey]threadTurnEntry
	// pings holds the latest keep-alive ping's facts per (session, thread), until the thread's
	// next priced request takes them (ping.go). accountant/host/record.PingStore has its own
	// lock, independent of mu (accountant#167, #181): it is bounded and age-trimmed the same way
	// billingMode is, just inside the package instead of by hand (PingStoreMax/PingStoreTrimTo,
	// 10000/9000, same numbers as threadBillingCap/threadBillingTrimTo). It stays its own field,
	// not part of rec: a host passes it into Price as PriceIn.Pings, Recorder never owns one
	// (accountant/host/record's own design -- see cortex#2245's plan).
	pings *record.PingStore
	// threadTiming holds each (session, thread)'s last request timing (t0, response end), so the
	// next request on the thread can report the §6.4 idle gaps. Bounded like billingMode; see
	// threadtiming.go. Process-local, not in the snapshot: a restart's first request has no previous.
	threadTiming map[threadBillingKey]ThreadTiming
	// pingListeners are the registered ping listeners (AddPingListener, AddKeyedPingListener),
	// by registration id, which grows, so removal is exact and the newest of a key is the
	// highest id.
	pingListeners map[uint64]pingListenerEntry
	// detachedListeners are the registered detached-spend listeners (AddDetachedSpendListener),
	// by registration id.
	detachedListeners map[uint64]DetachedSpendListener
	// listenerSeq gives the registration ids of both listener maps. One counter is enough:
	// an id is only compared inside its own map.
	listenerSeq uint64

	// Test hooks. beforeEnd runs first on the record's goroutine, computeHook just before the
	// library's Compute, onEnd with the ops the record was given, metaHook with the
	// RequestMeta RequestEnd built (synchronously, before the record's goroutine starts),
	// factsHook with the EntryFacts the record is ended with, usageHook with the
	// accountant.Usage Compute built from pctx.Extensions.Inference, just before it is
	// handed to the library (added for task 7's CacheWrite1h plumbing, 2026-11-17
	// accountant-integration — Compute's own return carries no usage, only Ops/Checks/
	// Unpriced, so a test asserting what was BUILT needs its own hook). Nil outside tests.
	beforeEnd   func()
	computeHook func()
	// computeWait overrides the package computeWait when positive. Tests only: a test that runs
	// hundreds of concurrent requests under -race needs more than the production bound.
	computeWait time.Duration
	onEnd       func(ops []accountant.Operation)
	metaHook    func(meta accountant.RequestMeta)
	factsHook   func(f accountant.EntryFacts)
	usageHook   func(u accountant.Usage)
	// observeHook sees the RequestMeta of each observation, on its goroutine, before the sink.
	observeHook func(meta accountant.RequestMeta)

	// readSetsTTL and readSetsTTLToken back SetReadSetsTTL/ClearReadSetsTTL (issue #2190 item 2):
	// the keeper's own proof of whether a read sets the entry's TTL on a route, read under mu like
	// every other Host field a request's goroutine touches.
	readSetsTTL      ReadSetsTTLFunc
	readSetsTTLToken uint64
}

// ReadSetsTTLFunc reports whether a read sets the entry's TTL on this route (the keeper's own
// readSetsTTL rule), so RequestEnd can set EntryFacts.Provider.ReadSetsTTL (accountant R# — see
// internal/engine/compute.go's Provider.ReadSetsTTL doc) before it prices the request. provider is
// Cortex's own wire-dialect classification (facts.Provider), the same one providerfacts.For uses; a
// plugin that needs a richer provider enum (bschemas.ModelProvider) converts it itself —
// core/accounting does not import context-guru. pinged is whether this request's thread carried
// ping facts into this record (end's p.pinged).
type ReadSetsTTLFunc func(provider facts.Provider, endpoint, route, model string, pinged bool) bool

// SetReadSetsTTL registers fn as the current ReadSetsTTL source and returns a token. A config
// reload's new plugin instance calls this again before the old instance's Shutdown runs
// (plugins.Deps ordering); pass the returned token to ClearReadSetsTTL so a late Shutdown from the
// OLD instance cannot clear a registration a newer one already replaced it with.
func (h *Host) SetReadSetsTTL(fn ReadSetsTTLFunc) (token uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.listenerSeq++
	h.readSetsTTLToken = h.listenerSeq
	h.readSetsTTL = fn
	return h.readSetsTTLToken
}

// ClearReadSetsTTL removes the registration token names, unless a newer one has already replaced
// it.
func (h *Host) ClearReadSetsTTL(token uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.readSetsTTLToken == token {
		h.readSetsTTL = nil
		h.readSetsTTLToken = 0
	}
}

// currentReadSetsTTL reads the registered ReadSetsTTLFunc under mu, so end's goroutine never
// races a concurrent SetReadSetsTTL/ClearReadSetsTTL.
func (h *Host) currentReadSetsTTL() ReadSetsTTLFunc {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.readSetsTTL
}

// threadBillingKey keys Host.threadBilling: a thread id is only unique within its session.
type threadBillingKey struct {
	session string
	thread  string
}

// billingModeEntry is one Host.billingMode value: the thread's last-seen billing mode, and when
// it was recorded, so trimBillingModeLocked can drop the oldest entries the way
// accountant.Trackers.trim drops its oldest threads.
//
// This used to also carry tierKnown/billed1h (the billed-tier bit, cortex#2136), sharing one map
// and one trim with the billing mode. The two facts have independent writers (setThreadBilling
// writes mode/lastSeen; billedOneHour writes the tier bit) that never run in the same critical
// section, and no reader needs them atomically together, so they were split: the tier bit moved
// to Host.tiers (accountant/host/record.TierStore), which keeps its own bound. billedOneHour used
// to update the tier bit only on an entry setThreadBilling had already made ("one trimmed since
// has no mode to keep") -- an artifact of the two facts sharing one entry, not a business rule:
// TierStore.Set has no such gate, and a (session, thread) pair billedOneHour has not yet seen
// through setThreadBilling cannot arise on the request path (setThreadBilling always runs first,
// synchronously, for the same key RequestEnd hands billedOneHour), so dropping the gate changes no
// real request's behavior. See TestHost_BilledOneHour_RemembersTierWithNoBillingModeEntry.
type billingModeEntry struct {
	mode     accountant.BillingMode
	lastSeen time.Time
}

// threadTurnEntry is one Host.threadTurn value: the thread's last request index (thread.turn,
// accountant/events §6.2), 1 for its first request, plus 1 for each one after -- within this
// process's run only (a restart starts a thread over at 1, per the field's own documented
// semantics; it is process-local, never in the snapshot, the same way threadTiming is). lastSeen
// bounds the map the same way billingModeEntry does.
type threadTurnEntry struct {
	turn     int
	lastSeen time.Time
}

// New builds a Host. With a SnapshotPath it restores the saved Tracker state, when there is a
// usable one, and starts saving it every 60s.
//
// New cannot fail: a snapshot that cannot be read only WARNs and starts fresh, because accounting
// fails open. So it returns no error, and a caller has no "accounting could not start" branch to
// get wrong.
func New(o Options) *Host {
	rec := record.NewRecorder()
	rec.TrackRequests = true
	h := &Host{
		rec:          rec,
		resolver:     o.Resolver,
		now:          o.Now,
		snapshotPath: o.SnapshotPath,
		recorders:    append([]session.Recorder(nil), o.CostRecorders...),
		stop:         make(chan struct{}),
		weights:      config.DefaultSubscriptionWeights(),
		sink:         o.Sink,
		pings:        record.NewPingStore(),
	}
	if o.SubscriptionWeights != nil {
		h.weights = *o.SubscriptionWeights
	}
	if h.now == nil {
		h.now = time.Now
	}
	if h.snapshotPath != "" {
		h.restore()
		h.saver.Add(1)
		go h.saveLoop()
	}
	return h
}

// AddCostRecorder adds a Recorder after New. cmd/cortex needs it: the Host must exist before the
// first pipeline build, and the ledger and the usage aggregator are opened after it.
func (h *Host) AddCostRecorder(r session.Recorder) {
	if h == nil || r == nil {
		return
	}
	h.mu.Lock()
	h.recorders = append(h.recorders, r)
	h.mu.Unlock()
}

// Close stops the snapshot saver and writes a final snapshot. Safe to call more than once.
func (h *Host) Close() error {
	if h == nil {
		return nil
	}
	h.closeOnce.Do(func() {
		// Set before Wait, under the same lock observe's Add(1) takes: no observe call started
		// after this point can race Wait below (see Host.closed's doc comment).
		h.mu.Lock()
		h.closed = true
		h.mu.Unlock()
		// The sink's observations first: they are in-memory adds, done in microseconds, and the
		// caller flushes the metrics push after Close. BOUNDED: a wedged Sink.Observe must not
		// hold process shutdown past the supervisor's stop grace (review finding). Past
		// closeObserveWait the observations still running are abandoned, and their counts are
		// not in the final push.
		observed := make(chan struct{})
		go func() { h.observing.Wait(); close(observed) }()
		select {
		case <-observed:
		case <-time.After(closeObserveWait):
			slog.Warn("accounting: observations still running at shutdown were abandoned; the final metrics push is short",
				"wait", closeObserveWait)
		}
		close(h.stop)
		h.saver.Wait()
		if h.snapshotPath != "" {
			h.closeErr = h.save()
		}
	})
	return h.closeErr
}

// pending is one request's record, from RequestEnd to Compute. The goroutine writes req,
// serverHeld and failed, then closes done; Compute reads them only after done is closed. The
// latch fields are Compute's own; computeMu guards them so a second concurrent Compute call
// (today none exists — core/pipeline.SetState/GetState document pctx as single-goroutine per
// request, and InferenceParser's own caller only ever calls Compute/Savings from the one response
// pass — but the doc on Compute itself promises "a second call returns the first call's answer"
// unconditionally) blocks on the first's full timeout-or-completion instead of racing it: both
// running computeSafe, double-counting the saving, or reading result/ok mid-write (review
// finding).
type pending struct {
	done       chan struct{}
	req        *accountant.Request
	serverHeld bool
	// ping is the (session, thread) whose ping facts the record was ended with, and pingWindow
	// their window; Compute drops them once the request is priced. pinged is false when there
	// were none.
	ping       threadBillingKey
	pingWindow string
	pinged     bool
	// meta is the RequestMeta the record was begun with, for the sink.
	meta accountant.RequestMeta
	// firstOnThread is true when RequestEnd had no earlier request of this (session, thread),
	// for the cold_start cause of llm.cache.misses (missCause).
	firstOnThread bool
	// threadTurn is this request's thread.turn (accountant/events §6.2), from nextThreadTurn.
	threadTurn int
	// thread is the (session, thread) of the record. The record's goroutine sets it, and facts,
	// before it closes done.
	thread threadBillingKey
	// unplaced is true when a plugin's billed-body hook could not describe its change to the
	// library (pipeline.Context.BilledBody): Compute books no figure (deferral_unplaced).
	unplaced bool

	// accThread, fwdBody, fwdBPs and facts are what the record's goroutine (h.end, via h.rec.End)
	// ended the library request with (EndRecord.Thread/Forwarded/Breakpoints/Facts): kept for
	// EventRequestFacts, the only remaining reader (events_facts.go). Price's BeforeCompute hook
	// also reads facts, passing it to h.rec.LowerTTL, which reads Facts.Lifetime/TTL to decide the
	// tier correction (#2136); with Recorder.TrackRequests on, Price does the SharedWarm overrule
	// and the sibling tier correction itself from its own tracked state, so this host no longer
	// needs a sibling reference by hand for that (cortex#2245).
	accThread accountant.Thread
	fwdBody   accountant.Body
	fwdBPs    []accountant.Breakpoint
	facts     accountant.EntryFacts

	computeMu sync.Mutex
	computed  bool
	// released is set when Compute gave up on the request (a skip, a timeout, no record): the
	// answer is "no figure" and stays so. Guarded by finishMu, not computeMu: end's own goroutine
	// reads it without computeMu, which compute holds for its whole wait (see finishMu's own doc
	// comment), so computeMu would make end wait out the full timeout on the common, fast path.
	released bool
	// finishMu guards the race between end's own goroutine publishing p.req and compute's timeout
	// branch giving up on it first (release, called under computeMu, sets released here too): a
	// request whose End finishes after Compute already timed out must not publish p.req, because
	// nothing will call accountant/host/record.Recorder.Price or .Drop for it again, and with
	// Recorder.TrackRequests on that leaves the library's own per-request state open forever
	// (rossoctl/cortex#2245, PR #2556 round 2). Separate from computeMu so end need not wait for
	// compute's full timeout to take it: this lock is only ever held for the few instructions that
	// check or set released, never across a wait.
	finishMu sync.Mutex
	result   accountant.Result
	ok       bool
	// withheld is the W6.5 gate the Result failed (accountant.Withhold), or "": Host.Savings books
	// no saving for a request with one. Set once, with result.
	withheld string
	// ratioTokens and ratioBytes are the request ratio Compute priced this request with, in the
	// text counts a host keeps for the thread's next turn (RequestRatioOf, cortex#2280 item 5).
	// Set with result, under computeMu, so RequestRatioOf reads them the same way withheld is read.
	// 0, 0 when the request booked no figure or its ratio is not usable (ratioText).
	ratioTokens int
	ratioBytes  int
	// prevTiming is the thread's PREVIOUS request timing, the one recordRequestTiming's insert
	// replaced, and prevTimingHad is false when there was none. Set once under computeMu, like
	// ratioTokens/ratioBytes, so PreviousThreadTiming reads them the same way RequestRatioOf reads
	// those: off the pending handle, under the same lock Compute sets it with, never pctx state
	// (cortex#2527 review finding -- a second SetState on pctx would race the pendingKey read every
	// concurrent caller does before it can even reach computeMu). See threadtiming.go.
	prevTiming    ThreadTiming
	prevTimingHad bool
}

// RequestStart implements pipeline.RequestAccountant. It reads pctx.BillingSnapshot() — captured
// by the FIRST Pipeline.Run call on this pctx, before any plugin of either direction can rewrite
// the credential header BillingFrom reads — and stores the billing mode it implies for
// RequestEnd. It does NOT call accountant.BillingFrom itself: this hook runs on the outbound
// Pipeline, which on every listener runs its Run AFTER the inbound chain's own Run on the same
// pctx, so reading the header fresh here would see jwt-validation's placeholder_mode or
// token-exchange's rewrite of Authorization instead of the client's own credential — silently
// misclassifying the billing mode as "unknown" and zeroing every saving's dollar total for the
// request. BillingSnapshot's own doc comment has the detail.
//
// accountant.BillingFrom reads only the credential's type and returns no part of the credential
// itself (accountant R2); only the resulting mode is stored, never the header value.
func (h *Host) RequestStart(pctx *pipeline.Context) {
	if h == nil || pctx == nil {
		return
	}
	billing := pctx.BillingSnapshot()
	pipeline.SetState(pctx, billingKey, &billing)
}

// RequestEnd implements pipeline.RequestAccountant. It takes what the record needs from pctx and
// starts the record on a goroutine of its own: the parse, BeginRequest, each op and EndRequest
// never run on the request goroutine (global constraint).
//
// Traffic that is not an inference request, or that has no session to key a thread on, starts
// nothing and logs nothing (Review Focus 2). The one exception is a request on a path FormatOf does
// not know that an operator still reported ops on: it gets one DEBUG line, because its saving is
// lost.
//
// A request a plugin asked to translate (pctx.TranslateTarget) also starts nothing: the listener
// converts the body to the target protocol in startTranslation, which runs after Run returns, so
// at this point pctx.Body is still the client-protocol body. wire.FormatOf(pctx.Path) and
// facts.Classify both key on the client's own path, so a record built here would classify and
// price a request under the wrong protocol's caching rules — the provider bills the converted
// body under its own. The same TranslateTarget check also covers a translation the listener
// later refuses: RequestEnd has no later chance to undo the record it would otherwise start, and
// a refused request must start no accounting work (pipeline/accounting.go).
func (h *Host) RequestEnd(pctx *pipeline.Context) {
	if h == nil || pctx == nil || pctx.SessionID == "" {
		return
	}
	if _, _, _, ok := pctx.TranslateTarget(); ok {
		return
	}
	format, ok := wire.FormatOf(pctx.Path)
	if !ok {
		// An operator acted on a path the accountant cannot read: its saving goes unrecorded.
		// Said once per request at DEBUG, so a paths: config wider than FormatOf is visible.
		if n := len(pctx.ReportedOps()); n > 0 {
			slog.Debug("accounting: unknown wire format; saving not recorded", "path", pctx.Path, "ops", n)
		}
		return
	}
	client := pctx.ClientBody()
	if len(client) == 0 {
		return
	}
	// The body the provider bills, which the library must read (accountant R56). context-guru's
	// tool deferral keeps each deferred definition in the bytes sent, and the provider bills none
	// of it (pipeline.Context.SetBilledBody). Without a hook it is pctx.Body.
	forwarded, unplaced := pctx.BilledBody(pctx.Body)
	model := ""
	ops := pctx.ReportedOps()
	if inf := pctx.Extensions.Inference; inf != nil {
		model = inf.Model
		if op, ok := modelChangeOp(pctx, inf.RequestedModel, inf.Model); ok {
			ops = append(ops, op)
		}
	}
	billing := accountant.Billing{Mode: accountant.BillingUnknown}
	if b := pipeline.GetState[accountant.Billing](pctx, billingKey); b != nil {
		billing = *b
	}
	// A plugin that put its own credential on the outbound request (inference-router's setAuth)
	// says what that credential implies, overriding the client's snapshot: that is the credential
	// the destination actually bills (rossoctl/cortex#2074).
	if mode, ok := pctx.BillingOverride(); ok {
		billing.Mode = mode
	}
	meta := accountant.RequestMeta{
		RequestID: pctx.RequestID(),
		Session:   pctx.SessionID,
		Model:     model,
		At:        h.now(),
		Billing:   billing,
		// R55: the first request after a client compaction. The library records it in
		// Result.Compaction and prices nothing from it.
		Compaction: pctx.ClientCompaction(),
	}
	// The host's own window facts, if its request hook set them (SetRequestWindow). A request no
	// context-guru hook ran on (not routed through the plugin) has none: both stay 0, and the
	// library uses its default window for the model (cortex#2280 item 3).
	if w := pipeline.GetState[RequestWindow](pctx, windowKey); w != nil {
		meta.Window, meta.CompactionPoint = w.meta()
	}
	thread := ThreadOf(pctx)
	seen := h.setThreadBilling(pctx.SessionID, thread.ID, billing.Mode)
	turn := h.nextThreadTurn(pctx.SessionID, thread.ID)
	if h.metaHook != nil {
		h.metaHook(meta)
	}
	p := &pending{done: make(chan struct{}), meta: meta, firstOnThread: !seen, threadTurn: turn, unplaced: unplaced}
	pipeline.SetState(pctx, pendingKey, p)
	view, sent, provider, host, path := pctx.ClientView(), pctx.Body, facts.Classify(pctx.Path), pctx.Host, pctx.Path
	go func() {
		// The plugin's reading of the client body (pipeline.Context.SetClientView) is built here,
		// off the request goroutine.
		h.end(p, format, meta, viewed(view, client), forwarded, sent, ops, thread, provider, host, path)
	}()
}

// RequestFinish releases pctx's pending handle if nothing ever asked Compute to price it.
// RequestEnd's own record goroutine (end) keeps per-request state in h.rec (Recorder.open, with
// Recorder.TrackRequests on) from the moment it finishes until Compute reaches either Price or
// release's own h.rec.Drop call -- but several real request shapes never call Compute AT ALL:
// InferenceParser.accountant (core/plugins/inferenceparser/accounting.go) returns before ever
// calling Savings when there is no inference extension, when there is no usage and the response
// was never decided (a client that cancels before the first byte, an upstream connect failure,
// an upstream timeout before headers), and when settle refused the usage report. None of those
// requests reach release's own cleanup, which only runs from inside compute (cortex#2556 round 3
// review). RequestFinish is the catch-all: pipeline.RunFinish calls it once per request, after
// the response has been written to the wire, whatever InferenceParser or anything else decided.
//
// A request Compute already ran for (p.computed already true, whether priced or released) has
// nothing left to do here: Price's own cleanup, or release's h.rec.Drop, already ran for it.
// Only a request that reaches this method still uncomputed is new work: it is latched released,
// the same way a skip reason latches one Compute does reach, so a later pass's own
// InferenceParser.accountant call (if one somehow still ran Compute after this) reads the same
// cached "no figure" answer instead of racing a second h.rec.Price/Drop call on the same request.
//
// release's own finishMu/released handshake (see end's own doc comment) already covers this
// call racing against end's goroutine still running: if end finishes publishing p.req after this
// call already marked the handle released, end's own tail drops it instead of leaking it.
func (h *Host) RequestFinish(pctx *pipeline.Context) {
	if h == nil || pctx == nil {
		return
	}
	p := pipeline.GetState[pending](pctx, pendingKey)
	if p == nil {
		return
	}
	p.computeMu.Lock()
	defer p.computeMu.Unlock()
	if p.computed {
		return
	}
	p.computed = true
	h.release(p, "uncomputed")
}

// viewed returns client as view reads it, or client itself when there is no view or it panics.
func viewed(view func([]byte) []byte, client []byte) (out []byte) {
	if view == nil {
		return client
	}
	defer func() {
		if recover() != nil {
			out = client
		}
	}()
	if v := view(client); len(v) > 0 {
		return v
	}
	return client
}

// ThreadBilling returns the billing mode of the given thread's last request, for a keep-alive
// ping on that thread: a ping uses the same credential as the request it pings for (design
// §5.7). accountant.BillingUnknown if the thread has made no request yet.
func (h *Host) ThreadBilling(session, thread string) accountant.Billing {
	if h == nil {
		return accountant.Billing{Mode: accountant.BillingUnknown}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.billingMode[threadBillingKey{session: session, thread: thread}]
	if !ok {
		return accountant.Billing{Mode: accountant.BillingUnknown}
	}
	return accountant.Billing{Mode: e.mode}
}

// setThreadBilling records mode as thread's last-seen billing mode, and trims the map if that
// pushed it over threadBillingCap. Runs on the request goroutine, inside RequestEnd. seen says
// whether the thread already had an entry: the check and the write are under one lock, so two
// concurrent requests cannot both be the thread's first.
func (h *Host) setThreadBilling(session, thread string, mode accountant.BillingMode) (seen bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.billingMode == nil {
		h.billingMode = map[threadBillingKey]billingModeEntry{}
	}
	key := threadBillingKey{session: session, thread: thread}
	e, seen := h.billingMode[key]
	e.mode, e.lastSeen = mode, h.now()
	h.billingMode[key] = e
	h.trimBillingModeLocked()
	return seen
}

// nextThreadTurn returns thread's next request index (thread.turn, accountant/events §6.2): 1 for
// its first request this process has seen, one more than the last value returned for every
// request after. Runs on the request goroutine, inside RequestEnd, the same call site
// setThreadBilling runs from.
func (h *Host) nextThreadTurn(session, thread string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.threadTurn == nil {
		h.threadTurn = map[threadBillingKey]threadTurnEntry{}
	}
	key := threadBillingKey{session: session, thread: thread}
	e := h.threadTurn[key]
	e.turn++
	e.lastSeen = h.now()
	h.threadTurn[key] = e
	h.trimThreadTurnLocked()
	return e.turn
}

// trimBillingModeLocked drops the (session, thread) pairs seen longest ago, down to
// threadBillingTrimTo, once billingMode holds more than threadBillingCap — the same amortized
// trim accountant.Trackers.trim uses for its own thread bound (library
// internal/engine/state.go:84-114): the sort runs only on the call that crosses the cap, not on
// every insert. Callers hold h.mu. tiers (the billed-tier bit) keeps its own, separate bound —
// see billingModeEntry's doc comment.
func (h *Host) trimBillingModeLocked() {
	if len(h.billingMode) <= threadBillingCap {
		return
	}
	type aged struct {
		key threadBillingKey
		at  time.Time
	}
	all := make([]aged, 0, len(h.billingMode))
	for k, e := range h.billingMode {
		all = append(all, aged{k, e.lastSeen})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].at.Before(all[j].at) })
	for _, a := range all[:len(h.billingMode)-threadBillingTrimTo] {
		delete(h.billingMode, a.key)
	}
}

// trimThreadTurnLocked is trimBillingModeLocked's own trim, for threadTurn. Callers hold h.mu.
func (h *Host) trimThreadTurnLocked() {
	if len(h.threadTurn) <= threadBillingCap {
		return
	}
	type aged struct {
		key threadBillingKey
		at  time.Time
	}
	all := make([]aged, 0, len(h.threadTurn))
	for k, e := range h.threadTurn {
		all = append(all, aged{k, e.lastSeen})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].at.Before(all[j].at) })
	for _, a := range all[:len(h.threadTurn)-threadBillingTrimTo] {
		delete(h.threadTurn, a.key)
	}
}

// end opens and ends the record. A panic here, on a hostile body or a library bug, costs this
// request's figure and nothing else: the request is already on its way, and an unrecovered panic
// on this goroutine would end the process.
func (h *Host) end(p *pending, format wire.Format, meta accountant.RequestMeta, client, forwarded, sent []byte,
	ops []accountant.Operation, thread accountant.Thread, provider facts.Provider, endpoint, route string) {
	// Declared here, not inside the BeginErr call below, so the deferred recover can drop it: a
	// panic between BeginErr and End (peekPing/Apply, providerfacts.For, a plugin's ReadSetsTTL
	// callback) would otherwise leave req's client-hash entry open in the Recorder forever -- End
	// is the only other place that removes it (accountant/host/record.Recorder.Drop's own doc
	// comment: "a panic between Begin and End makes the host send the original body, and End is
	// the only other place that removes the entry").
	var req *accountant.Request
	defer close(p.done)
	defer func() {
		if r := recover(); r != nil {
			h.rec.Drop(req)
			// p.req is NOT written here (review finding, round 3): it is a data race against
			// release's own unguarded read of p.req (h.rec.Drop(p.req), after it unlocks
			// finishMu). It is also redundant -- p.req is published in exactly one place below,
			// inside the finishMu critical section, and nothing that can panic into this recover
			// runs after that publish except the h.rec.Drop(req) call just above, which never
			// touches p.req. So p.req is always still its zero value (nil) here on its own,
			// whether this panic happened before the publish (the common case) or, in theory,
			// from h.rec.Drop(req) itself right after it.
			slog.Error("accounting: the record panicked; the request is recorded with no saving", "panic", r)
		}
	}()
	if h.beforeEnd != nil {
		h.beforeEnd()
	}
	// The provider holds part of the prompt, so this body is not the prefix it bills: no record
	// at all, or the library would read the missing history as a client edit (W6.1, #899).
	if format == wire.FormatResponses && skip.ServerHeldHistory(client) {
		p.serverHeld = true
		return
	}
	// h.rec.BeginErr parses the client body (accountant/host/record.Recorder's own ParseCounted,
	// which calls the shared accountant/host/wire -- the same parse this package's own
	// wire.ParseCounted calls, format ignored both ways, W6.3) and opens the library record. The
	// Recorder keeps the client hash itself until End, so a request no plugin changed is not
	// hashed twice there -- the same rule this code used to apply by hand.
	var err error
	req, err = h.rec.BeginErr(meta, client)
	if err != nil {
		slog.Debug("accounting: client body not parsed; no record", "error", err)
		h.rec.Drop(req)
		return
	}
	// The cache facts come from the bytes sent: the marks there are the ones the provider reads.
	// forwarded is the billed copy (RequestEnd), so the marks are read from sent.
	f := providerfacts.For(provider, meta.Model, wire.AllMarksAsk1h(sent))
	// The thread's last ping, if one was sent since its previous request (design §5.8). Kept
	// until Compute prices this request, so a request that books nothing leaves them.
	if pf, ok := h.peekPing(meta.Session, thread.ID); ok {
		pf.Apply(&f)
		p.ping = threadBillingKey{session: meta.Session, thread: thread.ID}
		p.pingWindow, p.pinged = pf.PingWindow, true
	}
	// A read sets the entry's TTL on a route the keeper proved does so (issue #2190 item 2): with
	// no registration (no keep-alive plugin, or accounting off) ReadSetsTTL stays false, the
	// library's own default for a provider it has not measured.
	if rst := h.currentReadSetsTTL(); rst != nil {
		f.Provider.ReadSetsTTL = rst(provider, endpoint, route, meta.Model, p.pinged)
	}
	// h.rec.End parses forwarded (re-hashing only when it differs from client, the same rule),
	// adds ops, enters the sibling store for EntryFacts.SharedWarm (the prefix another thread of
	// the session kept warm; the ping did not keep it alive, so the rescue leaves it out,
	// accountant R54, #2138; want is facts.PingWindow != "", which p.pinged also keys on), and
	// ends the library request. It also keeps this request's thread, body, breakpoints, facts and
	// sibling reference for Price to read later (LowerTTL's tier correction, the SharedWarm
	// overrule, RatioFor) -- this host no longer tracks any of that by hand (cortex#2245).
	rec := h.rec.End(req, thread, forwarded, ops, f)
	p.thread = threadBillingKey{session: meta.Session, thread: thread.ID}
	p.accThread, p.fwdBody, p.fwdBPs, p.facts = rec.Thread, rec.Forwarded, rec.Breakpoints, rec.Facts
	if h.factsHook != nil {
		h.factsHook(rec.Facts)
	}
	h.dirty.Store(true)
	if h.onEnd != nil {
		h.onEnd(ops)
	}
	// finishMu settles the race against compute's own timeout branch (release, below): if compute
	// already gave up on this request (released), nothing will ever call h.rec.Price or h.rec.Drop
	// for it again, so this goroutine must drop the Recorder's own open state itself, rather than
	// publish a req nobody will finish. The common, fast case (compute still waiting on p.done, or
	// not yet called) takes the lock for one field read and publishes req as before.
	p.finishMu.Lock()
	released := p.released
	if !released {
		p.req = req
	}
	p.finishMu.Unlock()
	if released {
		h.rec.Drop(req)
	}
}

// Compute prices pctx's request with the usage the response billed, once: a second call returns
// the first call's answer, so a repeated settle cannot price twice. ok is false when there is no
// record (non-inference traffic, a refused request), when a W6.1 rule skips it, when the record
// is not ended within computeWait, and when the library panics. All of those record the request
// with no saving: accounting fails open.
//
// The Tier 1 counters (llm.inference.tokens, cost_usd, estimated_cost_usd, llm.cache.misses) book
// every request whose response reports usage, also when ok is false (rossoctl/cortex#2013): the
// skips keep the saving correct, and the provider bills the request whatever the accountant
// does. A priced request books them with its Result (observe); every other request books them
// in bill.
func (h *Host) Compute(pctx *pipeline.Context) (accountant.Result, bool) {
	if h == nil || pctx == nil {
		return accountant.Result{}, false
	}
	// Record this response's thinking blocks before pricing, so a later request on any thread that
	// sends them back is priced at their real count (#2280 item 4). Done here, not in compute, so a
	// skipped or failed-to-price request still contributes its counts; latched so a repeated settle
	// records once.
	h.recordThinking(pctx)
	res, ok := h.compute(pctx)
	if !ok {
		h.bill(pctx)
	}
	return res, ok
}

// thinkingRecordedKey latches recordThinking to once per pctx: Compute is called more than once
// for a request (Savings, then a repeated settle), and the counts must not be recorded twice.
const thinkingRecordedKey = "accounting.thinkingRecorded"

type thinkingRecorded struct{}

// recordThinking stores this response's thinking blocks in h.rec.Thinking, keyed by each block's
// opaque OpaqueKey, with the response's reasoning tokens split between them by length
// (accountant.SplitOpaqueTokens). The signatures came off the response in the inference parser
// (model.InferenceThinking.Opaques); ReasoningTokens is the response's thinking_tokens total. A
// response with no blocks or no reasoning tokens records nothing. Latched per pctx.
func (h *Host) recordThinking(pctx *pipeline.Context) {
	if h == nil || h.rec == nil {
		return
	}
	inf := pctx.Extensions.Inference
	if inf == nil || inf.ResponseThinking == nil || len(inf.ResponseThinking.Opaques) == 0 {
		return
	}
	if pipeline.GetState[thinkingRecorded](pctx, thinkingRecordedKey) != nil {
		return
	}
	pipeline.SetState(pctx, thinkingRecordedKey, &thinkingRecorded{})
	h.rec.RecordThinking(thinkcount.Response{
		Opaques: inf.ResponseThinking.Opaques, Tokens: inf.ReasoningTokens, HasTokens: true,
	})
}

// compute is Compute without the Tier 1 booking of a request it gives no Result.
func (h *Host) compute(pctx *pipeline.Context) (accountant.Result, bool) {
	p := pipeline.GetState[pending](pctx, pendingKey)
	if p == nil {
		return accountant.Result{}, false
	}
	// Held for the whole call, not just the check-and-set: a concurrent second caller blocks
	// here until the first finishes (up to computeWait) and then reads its cached answer,
	// rather than both passing the check and racing into computeSafe (see pending's doc comment).
	p.computeMu.Lock()
	defer p.computeMu.Unlock()
	if p.computed {
		return p.result, p.ok
	}
	p.computed = true
	// Remember this request's timing as its thread's newest, and freeze the thread's previous
	// timing on p for PreviousThreadTiming to read (a §6.4 emit site). Runs exactly once per pctx,
	// here and not before computeMu: a second SetState on pctx would race every concurrent
	// caller's pendingKey read above, which happens before any caller can reach this lock. See
	// threadtiming.go.
	h.recordRequestTiming(p, pctx)

	wait := h.computeWait
	if wait <= 0 {
		wait = computeWait
	}
	timer := time.NewTimer(wait)
	select {
	case <-p.done:
		timer.Stop()
	case <-timer.C:
		slog.Warn("accounting: the record was not ended in time; the request is recorded with no saving",
			"wait", wait)
		h.release(p, "timeout")
		return accountant.Result{}, false
	}
	// Server-held history is a fact of the request's shape, known before the response, decided
	// upstream of Price (its own gate does not test it -- "moot here", accountant/host/record's
	// Price doc comment: by the time Price runs, a session exists and server-held history was
	// already decided).
	if p.serverHeld {
		h.release(p, skip.ReasonServerHeldHistory)
		return accountant.Result{}, false
	}
	inf := pctx.Extensions.Inference
	if p.req == nil || inf == nil {
		h.release(p, skip.ReasonNoRecord)
		return accountant.Result{}, false
	}
	// COUNTS NO REQUEST COULD HAVE REPORTED are refused, as settle refuses them: a negative or
	// past-the-ceiling counter (pricing.PlausibleUsage) would be priced into an impossible saving.
	if !pricing.PlausibleUsage(pricing.UsageFromInference(inf)) {
		h.release(p, "usage_implausible")
		return accountant.Result{}, false
	}
	// CacheWrite1h is the part of CacheWrite billed at the 1-hour rate, never an
	// addition to it (accountant.Usage's own doc).
	usage := accountant.Usage{
		Input:        inf.InputTokens,
		CacheRead:    inf.CacheReadTokens,
		CacheWrite:   inf.CacheWriteTokens,
		CacheWrite1h: inf.CacheWrite1hTokens,
	}
	if h.usageHook != nil {
		h.usageHook(usage)
	}
	noResult := ""
	if p.unplaced {
		noResult = skip.ReasonDeferralUnplaced
	}
	lowered := false
	in := record.PriceIn{
		Status:   pctx.StatusCode,
		Rounds:   1 + len(pctx.ResendReasons()),
		NoResult: noResult,
		Usage: record.Usage{
			FreshInput: int64(usage.Input), CacheRead: int64(usage.CacheRead),
			CacheWrite: int64(usage.CacheWrite), CacheWrite1h: int64(usage.CacheWrite1h),
		},
		// BeforeCompute runs once, just before the library prices the request and only when it
		// will (accountant/host/record.PriceIn's own doc comment): the rejected-status Forget
		// rollback and the SharedWarm overrule (this request's own usage disproving a sibling
		// credit, context-guru#1603) both already ran, automatically, by the time this runs.
		//
		// THE BILLED TIER, NOT THE ASKED ONE. providerfacts.For set the TTL from the marks before
		// the response, so a 1h ask that a gateway billed as 5m still reads 1h. The library would
		// then judge the next requests by a 1h entry (cortex-wiring.md W6.6, accountant#56).
		// h.rec.LowerTTL must run here, before Compute, and only lowers the TTL for a downgrade
		// the bill proves; with Recorder.TrackRequests on it also lowers the sibling store's own
		// 1-hour breakpoints itself (context-guru#1603) -- this host no longer tracks the tier
		// bit or the sibling reference by hand for that.
		//
		// KNOWN GAP (rossoctl/accountant#234, accepted for cortex#2556): unlike the deleted
		// billedOneHour, which taught the tier store the tier of every exact-lifetime write, also
		// one that asked 5m, h.rec.LowerTTL's own BilledTTL only teaches the tier store a WRITE's
		// tier when that write asked 1h -- a write that asks 5m never updates the remembered tier.
		// A thread whose last write asked 5m still reads its earlier, now-stale 1h entry on a
		// later read-only turn. See TestHost_5mWriteDoesNotLowerTheRememberedTier.
		BeforeCompute: func() {
			key := record.PingKey(p.thread.session, p.thread.thread)
			before := p.facts.TTL
			p.facts = h.rec.LowerTTL(p.req, key, p.facts, int64(usage.CacheWrite), int64(usage.CacheWrite1h))
			lowered = p.facts.TTL != before
			if h.computeHook != nil {
				h.computeHook()
			}
		},
		// AfterCompute runs once with the result, right after the library priced the request
		// (accountant/host/record.PriceIn's own doc comment): the request's ping facts are spent,
		// and the rescue counter sees this request, only after it returns.
		//
		// Recovers its own panic, rather than let one reach priceSafe's outer recover: Price calls
		// in.Pings.Drop and NoteRescueFactsMissing right after AfterCompute returns, in the same
		// stack frame (recorder.go v0.22.0), so a panic that unwound past AfterCompute would also
		// skip those -- leaving this thread's ping facts unspent for the next request to read again,
		// even though Compute already priced and advanced the thread's state for this one (cortex
		// #2556 round 2 review). Swallowing it here lets Price's own cleanup still run; the request
		// is still priced (out.Priced/out.Result were already set before AfterCompute ran), only
		// this one result's own booking (observe, the TTL-downgrade counter) may be incomplete.
		AfterCompute: func(res accountant.Result) {
			defer func() {
				if r := recover(); r != nil {
					slog.Error("accounting: AfterCompute panicked; the request is still priced, but "+
						"this result's own booking may be incomplete", "phase", "AfterCompute",
						"panic", r, "request", p.meta.RequestID, "session", p.meta.Session)
				}
			}()
			// The request ratio this result priced with, latched on the handle for the host to
			// keep for the thread's next turn (RequestRatioOf; lifecycle.Fin.RatioTokens/RatioBytes;
			// cortex#2280 item 5). Under computeMu, which this call holds. ratioText gives 0, 0
			// when the ratio is not usable, and RequestRatioOf then reports none so the host keeps
			// its last good ratio.
			p.ratioTokens, p.ratioBytes = ratioText(res)
			endpoint := pctx.Host
			if _, redirected, ok := pctx.RedirectTarget(); ok {
				endpoint = redirected
			}
			promptTotal := pricing.UsageFromInference(inf).PromptTotal()
			// accountant v0.11.0+ measures the size bound itself, from the client messages
			// (Result.MessageTokens, design §6.7): no host size. A host size here compared ratio
			// tokens against a different, byte-uniform measure, so removed text denser than the
			// request's average (hex, code) could fail an honest request as implausible_size
			// (cortex#2159, accountant#126).
			p.withheld = accountant.Withhold(res)
			if p.withheld != "" {
				slog.Warn("accounting: the accountant's figure failed a gate; the request books no saving",
					"reason", p.withheld, "request", p.meta.RequestID, "session", p.meta.Session)
			}
			h.observe(p.meta, usage, inf.OutputTokens, res, endpoint, promptTotal, p.firstOnThread)
			if lowered {
				h.countTTLDowngrade(p.meta.Model)
			}
		},
		Session: p.thread.session, Thread: p.thread.thread,
		// KaPings stays 0: this host does not yet count keep-alive pings sent in the gap a
		// request ended (accountant/host/record's own rescue-missing counter, RescueFactsMissing)
		// -- a future enhancement, not part of this swap. The zero value only means the counter
		// never increments; it changes no priced figure (PriceIn.KaPings's own doc comment).
		PingWindow: p.pingWindow,
		Pings:      h.pings,
	}
	out := h.priceSafe(p.req, in)
	h.dirty.Store(true)
	p.req = nil
	p.result, p.ok = out.Result, out.Priced
	if !out.Priced {
		// out.NoResult is "" for the multi-round gate (accountant/host/record's gate leaves Price's
		// own reason unchanged there, and names it a later host step's job -- Price's own doc
		// comment: "a later host step names the round count"). Base logged upstream_rounds=N for
		// this case; name it the same way here rather than log an empty reason.
		reason := out.NoResult
		if reason == "" {
			reason = fmt.Sprintf("upstream_rounds=%d", in.Rounds)
		}
		h.release(p, reason)
	}
	return p.result, p.ok
}

// priceSafe is h.rec.Price under a recover. h.rec.Price's own ComputeSafe already recovers a
// panic from the library's Compute call itself (accountant/host/record.Recorder.ComputeSafe,
// reported as record.ReasonComputePanicked); this recovers one from this host's OWN code that
// Price calls into -- BeforeCompute (h.rec.LowerTTL, computeHook) and AfterCompute (h.observe,
// accountant.Withhold, ratioText, h.countTTLDowngrade) -- so a bug in either still fails open, the
// same guarantee this host's own deleted computeSafe gave computeHook. The library keeps its own
// state consistent either way: Price's open-state cleanup is a func-level defer, so it still runs
// while a panic from BeforeCompute unwinds through Price's stack frame, before this recover ever
// sees it.
//
// A panic caught here is reported with the same record.ReasonComputePanicked as a genuine
// library-internal panic (callers already branch on that exact value), but the phase local below
// lets the slog.Error line say which side actually panicked, so an on-call engineer is not misled
// into chasing a library bug when the panic was really in this host's own code.
//
// phase is set on entry to AND exit from both closures, not just entry, so every stretch of code
// that can run between them gets its own, distinct label (cortex#2556 round-2 review):
//
//   - "library (pre-BeforeCompute)": Price's own code before it calls BeforeCompute at all --
//     overruleSibling, gate -- never this host's code. The library's own Compute call itself is
//     NOT part of this phase, or any phase here: a panic there is already recovered inside
//     Recorder.ComputeSafe, reported as its own "accountant: Compute panicked" line, and never
//     reaches this recover.
//   - "BeforeCompute": this host's own h.rec.LowerTTL call and computeHook.
//   - "library": Price's own code between BeforeCompute returning and AfterCompute starting --
//     today, none, but labeled for whatever Price grows there.
//   - "AfterCompute": this host's own AfterCompute closure (h.observe, accountant.Withhold,
//     ratioText, h.countTTLDowngrade). That closure now recovers its own panic (see its own doc
//     comment), so in practice no panic should reach this recover while phase reads "AfterCompute"
//     -- the label stays for the rare case a panic occurs between entering AfterCompute and its
//     own deferred recover taking effect.
//   - "library (post-AfterCompute)": Price's own code after AfterCompute returns -- in.Pings.Drop,
//     NoteRescueFactsMissing.
func (h *Host) priceSafe(req *accountant.Request, in record.PriceIn) (out record.PriceOut) {
	phase := "library (pre-BeforeCompute)"
	if before := in.BeforeCompute; before != nil {
		in.BeforeCompute = func() {
			phase = "BeforeCompute"
			before()
			phase = "library"
		}
	}
	if after := in.AfterCompute; after != nil {
		in.AfterCompute = func(res accountant.Result) {
			phase = "AfterCompute"
			after(res)
			phase = "library (post-AfterCompute)"
		}
	}
	defer func() {
		if r := recover(); r != nil {
			slog.Error("accounting: Compute panicked; the request is recorded with no saving",
				"phase", phase, "panic", r)
			out = record.PriceOut{NoResult: record.ReasonComputePanicked}
		}
	}()
	return h.rec.Price(req, in)
}

// billedKey is the pctx state key bill latches on. Compute's own latch is on the pending handle,
// and a request with no record (no session, an unknown path) has none, so a second Compute call
// would book it twice.
const billedKey = "accounting.billed"

type billed struct{}

// bill books the Tier 1 counters, once, for a request Compute gives no Result. It reads only what
// the response billed, so it needs no record: usage, model, endpoint, billing mode. It books
// nothing when the response reports no usage, or counts no request could have reported
// (pricing.PlausibleUsage), because the ledger refuses those counts too.
//
// The usage is the last upstream round's. A resent request's earlier rounds were refusals the
// listener read and recorded as rows of their own; they report no usage.
func (h *Host) bill(pctx *pipeline.Context) {
	if h.sink == nil {
		return
	}
	inf := pctx.Extensions.Inference
	if inf == nil {
		return
	}
	pu := pricing.UsageFromInference(inf)
	if pu.PromptTotal()+pu.Output == 0 || !pricing.PlausibleUsage(pu) {
		return
	}
	if pipeline.GetState[billed](pctx, billedKey) != nil {
		return
	}
	pipeline.SetState(pctx, billedKey, &billed{})
	billing := accountant.Billing{Mode: accountant.BillingUnknown}
	if b := pipeline.GetState[accountant.Billing](pctx, billingKey); b != nil {
		billing = *b
	}
	// Same override RequestEnd applies: the credential a plugin put on the wire, not the
	// client's, is what the destination bills (rossoctl/cortex#2074).
	if mode, ok := pctx.BillingOverride(); ok {
		billing.Mode = mode
	}
	// RequestID is never empty here: an empty one marks a keep-alive ping.
	meta := accountant.RequestMeta{RequestID: pctx.RequestID(), Session: pctx.SessionID, Model: inf.Model,
		At: h.now(), Billing: billing}
	// pu, not the raw counters: the gate and the booking read one usage. UsageFromInference drops
	// a 1h count that is not a subset of the cache writes, and fills a prompt or output total a
	// gateway reported only as prompt_tokens, completion_tokens or total_tokens, as the ledger does.
	u := accountant.Usage{Input: pu.Input, CacheRead: pu.CacheRead, CacheWrite: pu.CacheWrite,
		CacheWrite1h: pu.CacheWrite1h}
	endpoint := pctx.Host
	if _, redirected, ok := pctx.RedirectTarget(); ok {
		endpoint = redirected
	}
	// No Result, so the miss has no phase: cold_start on a thread's first request, else other.
	firstOnThread := false
	if p := pipeline.GetState[pending](pctx, pendingKey); p != nil {
		firstOnThread = p.firstOnThread
	}
	cause := missCause(accountant.Result{Phase: accountant.PhaseUnknown}, firstOnThread, u.CacheWrite > 0)
	output := pu.Output
	h.goObserve(func() { h.sink.ObserveBill(meta, u, output, endpoint, pu.PromptTotal(), cause) })
}

// withheld is the W6.5 gate pctx's Result failed, or "" (pending.withheld). Call it after
// Compute: it reads the latched answer.
func (h *Host) withheld(pctx *pipeline.Context) string {
	p := pipeline.GetState[pending](pctx, pendingKey)
	if p == nil {
		return ""
	}
	p.computeMu.Lock()
	defer p.computeMu.Unlock()
	return p.withheld
}

// release marks a request's handle released: Compute will not run for it. Callers hold
// p.computeMu.
//
// It does not forget the request's own sibling entry for a rejected status itself: with
// Recorder.TrackRequests on, h.rec.Price does that rollback internally, before it ever returns,
// for every request that reaches Price (accountant/host/record.Recorder.Price's own doc comment;
// cortex#2245). release's own h.rec.Drop call below covers every path that releases a handle
// WITHOUT ever reaching Price, which Price's internal rollback cannot run for.
func (h *Host) release(p *pending, why string) {
	// Only the handle goes: the record's goroutine may still be running, and it ends on its own.
	// Once it has, nothing references the library record.
	//
	// The pctx map is NOT written here. Compute reads pendingKey before it takes computeMu, so a
	// delete from a concurrent caller's skip path would be a map read racing a map write — a fatal
	// error in Go, not just a -race report. The handle stays in the map; the
	// computed latch (set before any release) answers every later call with "no figure".
	//
	// finishMu (not computeMu, which this call already holds) settles the race against end's own
	// goroutine. On a timeout release, end has usually not finished yet, so p.req is still nil here
	// -- h.rec.Drop(nil) is then a no-op, and it is end's own finishMu-guarded check, not this call,
	// that drops the Recorder's state once End finishes late (see end's own comment). On every other
	// release path (server-held history, no record, implausible usage, a NoResult Price itself
	// gave), end already ran before compute reached this point, so p.req is whatever end published
	// -- h.rec.Drop(p.req) here removes any Recorder.TrackRequests state End kept open for it, which
	// Price would otherwise have been the only other call to remove (cortex#2556 round 2's
	// "never computed"/"usage_implausible" OpenRequests leak). Nil-safe either way.
	p.finishMu.Lock()
	p.released = true
	p.finishMu.Unlock()
	h.rec.Drop(p.req)
	slog.Debug("accounting: no figure for this request", "reason", why)
}

// modelChangePrefix starts the ChangeID of every modelChangeOp, so missCause can tell a break a
// plugin's model change caused from any other.
const modelChangePrefix = "model:"

// modelChangeOp is the setting op for a plugin that changed the model (SetRequestModel): the
// change is not a body edit the library can see by comparing positions, and it starts at the
// first position, because a model change invalidates the whole cached prefix (cached-prefix.md).
// The operator is the plugin that made the last applied change, from its modify/model_rewritten
// record.
func modelChangeOp(pctx *pipeline.Context, from, to string) (accountant.Operation, bool) {
	if from == "" || to == "" || from == to {
		return accountant.Operation{}, false
	}
	operator := "cortex.model"
	if invs := pctx.Extensions.Invocations; invs != nil {
		for _, list := range [][]pipeline.Invocation{invs.Inbound, invs.Outbound} {
			for _, inv := range list {
				if inv.Reason == "model_rewritten" && !inv.Shadow && inv.Plugin != "" {
					operator = inv.Plugin
				}
			}
		}
	}
	return accountant.Operation{
		Kind:     accountant.KindSetting,
		Operator: operator,
		ChangeID: modelChangePrefix + from + "->" + to,
		Settings: map[string]accountant.SettingChange{"model": {
			From: &from,
			To:   &to,
			At:   &accountant.Position{Section: accountant.SectionTools, Index: 0},
		}},
	}, true
}
