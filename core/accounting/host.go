package accounting

import (
	"bytes"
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
	trackers *accountant.Trackers
	resolver pricing.Resolver
	now      func() time.Time
	weights  config.SubscriptionWeights
	sink     *Sink
	// thinking holds the token count of each thinking block a response made, by its signature's
	// (or redacted_thinking data's) accountant.OpaqueKey. Compute records a response's blocks
	// (recordThinking); end's wire.ParseCounted reads them when the client sends the blocks back,
	// so the accountant prices each at its own count instead of the fixed price (design D16, #2280
	// item 4). Bounded and process-wide; moved to accountant/host/thinkcount (accountant#150): this
	// was a verbatim duplicate (core/accounting may not import context-guru's own copy,
	// boundary_test.go), now the shared package.
	thinking *thinkcount.Table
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
	// 10000/9000, same numbers as threadBillingCap/threadBillingTrimTo).
	pings *record.PingStore
	// tiers remembers, per thread, whether its last write was billed at the 1h tier (billedOneHour,
	// cortex#2136). A thread's billing mode and its billed tier used to share one map entry
	// (threadBillingEntry); they are two unrelated facts with no call site that ever wrote both
	// together, so they now live in two independently-bounded stores (billingModeEntry's doc
	// comment). Never nil after New.
	tiers *record.TierStore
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

	// siblings holds each (session, thread)'s last forwarded body, for EntryFacts.SharedWarm
	// (sibling.go, accountant R54). It has its own lock and bound (accountant/host/record,
	// accountant#184 -- this host's own siblingStore moved there for parity with context-guru's
	// accrec, so both hosts share one Forget/LowerOneHour/Export/Import implementation).
	siblings record.SiblingStore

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
// bounds the map the same way threadBillingEntry does.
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
	h := &Host{
		trackers:     accountant.NewTrackers(),
		resolver:     o.Resolver,
		now:          o.Now,
		snapshotPath: o.SnapshotPath,
		recorders:    append([]session.Recorder(nil), o.CostRecorders...),
		stop:         make(chan struct{}),
		weights:      config.DefaultSubscriptionWeights(),
		sink:         o.Sink,
		thinking:     thinkcount.NewTable(0),
		pings:        record.NewPingStore(),
		tiers:        record.NewTierStore(),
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
	// thread is the (session, thread) of the record, and tiered says its facts have an exact
	// lifetime (Anthropic), so the billed tier applies to it. asked1h says the facts asked for
	// the 1h tier. The record's goroutine sets them before it closes done (billedOneHour).
	thread  threadBillingKey
	tiered  bool
	asked1h bool
	// unplaced is true when a plugin's billed-body hook could not describe its change to the
	// library (pipeline.Context.BilledBody): Compute books no figure (deferral_unplaced).
	unplaced bool

	// accThread, fwdBody, fwdBPs and facts are what the record's goroutine ended the library
	// request with (req.EndRequest's own arguments): compute's own overruleSibling needs them to
	// end the request again, with EntryFacts.SharedWarm cleared, when this request's own usage
	// disproves the credit (context-guru#1603). siblingRef is the entry that same goroutine wrote
	// to the sibling store (sibling.go, Host.siblings), for compute to correct (lowerOneHour) or
	// release (forget).
	accThread  accountant.Thread
	fwdBody    accountant.Body
	fwdBPs     []accountant.Breakpoint
	facts      accountant.EntryFacts
	siblingRef record.SiblingRef

	computeMu sync.Mutex
	computed  bool
	// released is set when Compute gave up on the request (a skip, a timeout, no record): the
	// answer is "no figure" and stays so.
	released bool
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

// billedOneHour reports whether the thread's cache entry is billed at the 1h tier, from the
// usage of its response and the thread's last write (#2136). A gateway can bill a 1h ask as 5m,
// and the request's facts hold only the ask.
//
//   - A response that wrote to the cache bills its tier on the tokens it wrote: 1h when ANY of
//     them are 1h, not only when all of them are (cortex#2259). A cache write is sequential --
//     breakpoints apply from the start of the context -- so a mixed write (part 1h, part 5m) has
//     a 1h HEAD and a 5m tail: the tokens before the later breakpoint, which a later request
//     reads first, were written at 1h regardless of what the tail got. The thread remembers that
//     tier.
//   - A response that wrote nothing keeps the thread's last billed tier.
//   - A thread with no write yet keeps asked1h, the tier the request asked for.
//
// This is context-guru's rule for the SAME decision: accrec.BilledTTL calls
// keepalive.HeadLifetimeOneHour, not keepalive.BilledOneHour -- a same-named sibling that answers
// a different question (whether the WHOLE write billed at 1h) for context-guru's own dashboard
// reporting, with no caller on this decision's path. A thread whose entry was trimmed meets the
// asked tier again on its next read-only turn.
func (h *Host) billedOneHour(key threadBillingKey, asked1h bool, cacheWrite, cacheWrite1h int) bool {
	tierKey := record.PingKey(key.session, key.thread)
	if cacheWrite > 0 {
		oneHour := cacheWrite1h > 0
		h.tiers.Set(tierKey, oneHour, h.now())
		return oneHour
	}
	if billed1h, ok := h.tiers.Get(tierKey); ok {
		return billed1h
	}
	return asked1h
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

// trimThreadTurnLocked is trimThreadBillingLocked's own trim, for threadTurn. Callers hold h.mu.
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
	defer close(p.done)
	defer func() {
		if r := recover(); r != nil {
			p.req = nil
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
	// ParseCounted, not Parse: a thinking block the client sends back is priced at the token count
	// its response reported (h.thinking, recorded in Compute), not the fixed price (#2280 item 4).
	// Lookup is nil-safe, so a block never seen keeps the fixed price. Both the client body and the
	// forwarded (billed) body read the same counts, like the context-guru proxy's accrec.Recorder.
	count := h.thinking.Lookup
	clientBody, clientBPs, err := wire.ParseCounted(format, client, count)
	if err != nil {
		slog.Debug("accounting: client body not parsed; no record", "error", err)
		return
	}
	fwdBody, fwdBPs := clientBody, clientBPs
	// A request no plugin changed is not hashed twice: a large body costs milliseconds.
	if !bytes.Equal(client, forwarded) {
		if fwdBody, fwdBPs, err = wire.ParseCounted(format, forwarded, count); err != nil {
			slog.Debug("accounting: forwarded body not parsed; no record", "error", err)
			return
		}
	}
	req := h.trackers.BeginRequest(meta, clientBody, clientBPs)
	for _, op := range ops {
		req.Add(op)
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
	// The prefix another thread of the session kept warm: the ping did not keep it alive, so
	// the rescue leaves it out (accountant R54, #2138). accountant/host/record.SiblingStore.Enter
	// takes this as its want argument (accountant#188) and skips the scan entirely when false,
	// matching this host's own former enter. p.siblingRef lets compute correct or release this
	// request's own entry once its usage is known (overruleSibling, billedOneHour; context-guru#1603).
	pos, ref := h.siblings.Enter(meta, thread.ID, f.TTL, fwdBody, fwdBPs, p.pinged)
	p.siblingRef = ref
	if p.pinged {
		f.SharedWarm = pos
	}
	if h.factsHook != nil {
		h.factsHook(f)
	}
	// What Compute needs to check the ask against the bill (billedOneHour, #2136), and to end the
	// request again if overruleSibling fires.
	p.thread = threadBillingKey{session: meta.Session, thread: thread.ID}
	p.tiered = f.Lifetime == accountant.LifetimeExact
	p.asked1h = p.tiered && f.TTL >= time.Hour
	p.accThread, p.fwdBody, p.fwdBPs, p.facts = thread, fwdBody, fwdBPs, f
	req.EndRequest(thread, fwdBody, fwdBPs, f)
	h.dirty.Store(true)
	if h.onEnd != nil {
		h.onEnd(ops)
	}
	p.req = req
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

// recordThinking stores this response's thinking blocks in h.thinking, keyed by each block's
// opaque OpaqueKey, with the response's reasoning tokens split between them by length
// (accountant.SplitOpaqueTokens). The signatures came off the response in the inference parser
// (model.InferenceThinking.Opaques); ReasoningTokens is the response's thinking_tokens total. A
// response with no blocks or no reasoning tokens records nothing. Latched per pctx.
func (h *Host) recordThinking(pctx *pipeline.Context) {
	if h == nil || h.thinking == nil {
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
	h.thinking.Record(thinkcount.Response{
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

	in := skip.Input{Status: pctx.StatusCode, Rounds: 1 + len(pctx.ResendReasons()), SessionID: pctx.SessionID,
		UnplacedDeferral: p.unplaced}
	if why := skip.Reason(in); why != "" {
		h.release(p, why)
		return accountant.Result{}, false
	}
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
	in.ServerHeldHistory = p.serverHeld
	if why := skip.Reason(in); why != "" {
		h.release(p, why)
		return accountant.Result{}, false
	}
	inf := pctx.Extensions.Inference
	if p.req == nil || inf == nil {
		h.release(p, "no_record")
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
	// This request's own usage can disprove the shared-warm credit it was given: it reads
	// overruleSibling's own doc comment. It must run before billedOneHour's LowerTTL below: a
	// second EndRequest (which overruleSibling may make) takes a fresh copy of the thread's
	// state, so a lowering made before it would be lost (context-guru#1603).
	h.overruleSibling(p, usage)
	// THE BILLED TIER, NOT THE ASKED ONE. providerfacts.For set the TTL from the marks before the
	// response, so a 1h ask that a gateway billed as 5m still reads 1h. The library would then
	// judge the next requests by a 1h entry (cortex-wiring.md W6.6, accountant#56). LowerTTL
	// must run before Compute, and only for a downgrade the bill proves.
	// billedOneHour runs for every exact-lifetime request, so the thread learns the tier of
	// each write, also a write that asked 5m.
	lowered := false
	if p.tiered {
		oneHour := h.billedOneHour(p.thread, p.asked1h, usage.CacheWrite, usage.CacheWrite1h)
		if p.asked1h && !oneHour {
			p.req.LowerTTL(5 * time.Minute)
			lowered = true
		}
	}
	if lowered {
		// The sibling store holds this request's own 1-hour breakpoints too: they live 5 minutes,
		// like the request's own entry, so a sibling reading them after this point gets the same
		// tier the gateway actually billed (context-guru#1603).
		h.siblings.LowerOneHour(p.siblingRef)
	}
	p.result, p.ok = h.computeSafe(p.req, usage)
	h.dirty.Store(true)
	p.req = nil
	if p.ok && p.pinged {
		h.dropPing(p.ping.session, p.ping.thread, p.pingWindow)
	}
	if p.ok {
		// The request ratio this result priced with, latched on the handle for the host to keep for
		// the thread's next turn (RequestRatioOf; lifecycle.Fin.RatioTokens/RatioBytes; cortex#2280
		// item 5). Under computeMu, which this call holds. ratioText gives 0, 0 when the ratio is
		// not usable, and RequestRatioOf then reports none so the host keeps its last good ratio.
		p.ratioTokens, p.ratioBytes = ratioText(p.result)
		// Once per request: Compute is latched above. Priced at the endpoint and prompt total
		// Host.Savings prices the ledger's figure at, so the two agree.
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
		p.withheld = accountant.Withhold(p.result)
		if p.withheld != "" {
			slog.Warn("accounting: the accountant's figure failed a gate; the request books no saving",
				"reason", p.withheld, "request", p.meta.RequestID, "session", p.meta.Session)
		}
		h.observe(p.meta, usage, inf.OutputTokens, p.result, endpoint, promptTotal, p.firstOnThread)
		if lowered {
			h.countTTLDowngrade(p.meta.Model)
		}
	}
	return p.result, p.ok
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
func (h *Host) release(p *pending, why string) {
	// Only the handle goes: the record's goroutine may still be running, and it ends on its own.
	// Once it has, nothing references the library record.
	//
	// The pctx map is NOT written here. Compute reads pendingKey before it takes computeMu, so a
	// delete from a concurrent caller's skip path would be a map read racing a map write — a fatal
	// error in Go, not just a -race report. The handle stays in the map; the
	// computed latch (set before any release) answers every later call with "no figure".
	p.released = true
	if why == "rejected_status" {
		// A rejected response wrote nothing: it is no sibling (context-guru#1603). The record's
		// goroutine (h.end) may still be running: siblingRef is one of the fields it writes
		// before it closes p.done (pending's own doc comment), so this reads it only when that
		// goroutine has already closed p.done. It normally has: h.end is a parse and two hashes,
		// not an upstream call, so it finishes in milliseconds, long before a response (rejected
		// or not) can return. On the rare chance it has not, this leaves the entry as it is
		// rather than wait: release must not add a wait of its own (its own doc comment above).
		select {
		case <-p.done:
			h.siblings.Forget(p.siblingRef)
			h.dirty.Store(true) // the next periodic save persists the correction (review finding)
		default:
		}
	}
	slog.Debug("accounting: no figure for this request", "reason", why)
}

// sharedWriteMargin is the allowance for the byte-to-token estimate of a shared prefix, as a
// divisor: see overruleSibling.
const sharedWriteMargin = 16

// overruleSibling reverses a SharedWarm credit that this request's own usage disproves
// (context-guru#1603). p.facts.SharedWarm says a sibling kept a prefix of p.fwdBody warm (sibling.go,
// Host.siblings.enter), and the library takes that prefix off the ping rescue. If the response
// shows that the request WROTE part of that prefix, it read less of it than the prefix holds, the
// sibling's write was not readable to it (the two started almost together) and the request paid for
// the prefix itself. Then the sibling credits nothing: SharedWarm is cleared and the library gets
// the request again with the same thread, body, breakpoints and facts otherwise unchanged.
// EndRequest takes a new copy of the thread's state, which is the state as of this call.
func (h *Host) overruleSibling(p *pending, usage accountant.Usage) {
	w := p.facts.SharedWarm
	if w == nil || usage.CacheWrite <= 0 {
		return
	}
	billed := usage.Input + usage.CacheRead + usage.CacheWrite
	if billed <= 0 {
		return
	}
	ratio := accountant.NewRatio(billed, p.fwdBody)
	if !ratio.InRange() {
		return
	}
	var idx int
	switch w.Section {
	case accountant.SectionTools:
		idx = 0
	case accountant.SectionSystem:
		idx = 1
	case accountant.SectionMessages:
		idx = 2
	default:
		return
	}
	last := p.fwdBody.Start[idx] + w.Index
	if w.Index < 0 || last >= len(p.fwdBody.Pos) {
		return
	}
	// text leaves out the media and the opaque bytes, so shared is below the billed tokens of the
	// prefix. That biases the overrule to "keep the credit" (the safe direction).
	text := 0
	for _, pos := range p.fwdBody.Pos[:last+1] {
		text += int(pos.Bytes - pos.Media - pos.Opaque)
	}
	shared := ratio.Tokens(text)
	// On a small prefix, shared/16 can be smaller than one 128-token read step, so a warm read
	// short by one step can be judged a miss. The over-credit is then bounded by one read step.
	if usage.CacheRead >= shared-shared/sharedWriteMargin {
		return
	}
	p.facts.SharedWarm = nil
	p.req.EndRequest(p.accThread, p.fwdBody, p.fwdBPs, p.facts)
}

// computeSafe is the library's Compute under a recover, as the library asks a host to wrap it.
func (h *Host) computeSafe(req *accountant.Request, u accountant.Usage) (res accountant.Result, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("accounting: Compute panicked; the request is recorded with no saving", "panic", r)
			res, ok = accountant.Result{}, false
		}
	}()
	if h.computeHook != nil {
		h.computeHook()
	}
	return req.Compute(u), true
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
