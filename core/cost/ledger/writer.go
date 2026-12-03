package ledger

import (
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rossoctl/cortex/core/cost/event"
	"github.com/rossoctl/cortex/core/cost/pricing"
	"github.com/rossoctl/cortex/core/cost/usage"
	"github.com/rossoctl/cortex/core/model"
)

// opsBuffer is how many batches the writer goroutine can be behind by.
//
// A batch is one closed minute, so in steady state this is one send per minute and
// the buffer is never more than one deep. It is sized for the failure case instead: a
// filesystem that stops responding, where the queue absorbs the backlog rather than
// pushing back onto the request path. Past this depth rows are dropped and counted —
// see enqueue.
const opsBuffer = 1024

// dropNotifyDepth is the depth of the channel that wakes the writer goroutine to log
// a drop. One is enough: the NUMBER lives in w.dropped, so a wake that coalesces with
// another loses nothing and the goroutine reports the running total.
const dropNotifyDepth = 1

// defaultSettleInterval is how often the writer checks whether the held minute has
// ended. See settleClosedMinute.
//
// 30s rather than a minute so a minute settles within half a minute of ending, and
// rather than a second because nothing about cost history is worth a per-second
// wakeup. It bounds two things: how long an idle ledger holds its last minute in
// memory, and therefore how much an unclean kill loses.
const defaultSettleInterval = 30 * time.Second

// batch is one unit of work for the writer goroutine: rows to append, retention to
// enforce, or both.
type batch struct {
	rows []Row
	// pruneAt is non-zero when retention should be enforced back from that instant.
	pruneAt time.Time
	// done, when non-nil, receives the append error. Set by submit for the callers
	// that need to know the write landed — shutdown, RecordBatch and tests.
	done chan error
}

// Writer accumulates the open minute in memory and appends closed minutes.
//
// Only CLOSED minutes reach disk; the open one stays here and Window stitches the two, so
// a minute never exists in both places. The cost is that an unclean kill loses up to 60
// seconds of cost — Flush closes that for an orderly stop, and nothing can for a kill.
//
// NOTHING HERE TOUCHES DISK ON THE REQUEST PATH. Record runs inside session.Store.Append,
// under the store's write lock, with every other request waiting behind it: it takes a
// mutex, folds into a map, and hands any IO to one background goroutine over a buffered
// channel that drops rather than blocks. The work is BOUNDED but not constant — one call
// in sixty closes a minute and walks the accumulator, which foldLocked caps. Anything
// added to this path has to keep that bound.
//
// OWNERSHIP: while pending() reports a minute, no row that went through the accumulator
// (Record) is on disk for that minute or a later one. Three write paths keep it and
// TestPendingMinute_IsNeverAlsoOnDisk drives all three. RecordBatch is outside the rule: its
// rows never enter the accumulator, so they may share a held minute, and Window sums them
// with the held rows once each. The rule says nothing about day files another writer left
// there, and Window must not infer anything about the disk from it.
type Writer struct {
	store *store
	now   func() time.Time
	// retainDays is how many day files survive prune. Zero means the package
	// default; newStore owns that so the number is defined once.
	retainDays int
	// settle is the settleClosedMinute cadence. Zero disables it.
	settle time.Duration
	// rates rebuilds the per-tier split on rows READ from disk that were written without
	// one. Nil disables that entirely; see WithPricing and repriceTiers.
	//
	// READ ONLY, and never under the mutex below: repriceTiers runs on rows that have
	// already left the store, so a table swap behind the Resolver cannot interact with the
	// accumulation path. It takes no part in what is WRITTEN — the write path copies the
	// producer's own split — so a ledger and its files stay independent of whatever rates
	// this process happens to hold.
	rates pricing.Resolver

	// ops carries work to the writer goroutine. Buffered; see opsBuffer.
	ops  chan batch
	quit chan struct{}
	wg   sync.WaitGroup
	// closed reports that the writer goroutine has STOPPED, so submit writes inline
	// and enqueue counts instead of queueing work nobody will collect.
	//
	// Set after wg.Wait, never before. Early, it counts a racing Record as dropped while
	// its rows could still have been written, and it arms submit's inline-write branch
	// while the goroutine is still draining — two writeLines on one day file, where the
	// design has one writer.
	closed atomic.Bool
	// closeOnce guards the shutdown, and closeErr carries its result to every later
	// caller. A shutdown path that retries Close must not be told nil the second time
	// after a real failure the first.
	closeOnce sync.Once
	closeErr  error
	// dropped counts rows that will never reach disk: a full queue, a failed append, a
	// send that raced Close. Read by Dropped.
	dropped atomic.Int64
	// dropNotify wakes the writer goroutine to LOG a drop. See drop.
	dropNotify chan struct{}
	// loggedDrops is the cumulative drop count already reported. Atomic only because
	// submit's post-Close inline path can reach write from a caller's goroutine.
	loggedDrops atomic.Int64
	// loggedReadDrops is the drop count Snapshot has already warned about, so its warning
	// fires once per increase rather than once per read.
	loggedReadDrops atomic.Int64

	// betweenWindowReads is a TEST SEAM and nothing else: Window calls it, when
	// non-nil, between reading the accumulator and reading the day files.
	//
	// It exists because the one state Window's reconciliation is for — a flush landing in
	// exactly that gap — cannot otherwise be produced on purpose, and a fixture that
	// hand-seeds a disk row for the held minute instead is indistinguishable from a
	// restart, so it pins the behaviour that hides money (see Window). Unexported and set
	// directly by this package's tests, so it is not API; nil on every production path.
	betweenWindowReads func()
	// syncQueued is a TEST SEAM like betweenWindowReads: sync calls it, when non-nil, once its
	// barrier is in ops, so a test can tell a waiting Flush from a returned one.
	syncQueued func()

	// writeMu serialises write, which is the ONE-WRITER INVARIANT run and drainAndWrite document —
	// held in code now rather than only in prose.
	//
	// The prose was not true. submit's `case <-w.quit` arm writes on the CALLER's goroutine, and
	// quit closes before the writer goroutine has finished draining, so a Flush racing a Close put
	// two goroutines into store.append — which appends to the same day file and advances the same
	// offsets. The comment on that arm said the shutdown path does not do it, which is a statement
	// about our callers rather than about the type: Flush and Close are both exported.
	//
	// Uncontended on every path that matters (one goroutine writes), so the cost is a lock per
	// batch, not per row. Never taken while mu is held: the two call sites that hold mu release it
	// first, deliberately.
	writeMu sync.Mutex

	mu sync.Mutex
	// open is the minute currently accumulating, truncated to the minute.
	open time.Time
	rows map[key]*Row
	// flushGen counts how many times rows have LEFT the accumulator — every takeLocked
	// that took something, and the abandon at Close. It is not a clock, a size or a
	// position; only whether it CHANGED across a read is ever read.
	//
	// Window's non-overlap rule rests on it. A row in the accumulator has never been
	// written (the only exits are counted here, and add's direct-append paths write rows
	// that were never in the map), so if this has not moved between the memory read and
	// the disk read, the two halves are disjoint by construction and the memory half can
	// be added. If it HAS moved, the memory half may now also be on disk and is dropped
	// instead. See Window.
	flushGen uint64
	// flushedThrough is the newest minute any of whose accumulator rows have reached disk.
	// RecordBatch rows do not move it: they never enter the map, so they cannot be counted twice.
	//
	// It exists so a minute is never HELD after part of its accumulator rows were written. Without
	// it, a Flush (shutdown, or the periodic settle) followed by another event in the
	// same minute would leave that minute both on disk and in memory, and Window —
	// which counts the held minute from memory and everything else from disk — would
	// count the flushed part twice. Spend counted twice is worse than spend counted
	// late, so the guard is on the write side where it can be absolute rather than on
	// the read side where it would be a heuristic.
	flushedThrough time.Time
	// prunedDay is the ledger day retention was last enforced SUCCESSFULLY for. Pruning
	// once per day rather than per flush keeps a directory listing off the per-minute
	// path, and pruning on the DAY ROLL rather than only at startup matters for the case
	// this is built for: a laptop proxy that runs for weeks without a restart would
	// otherwise never enforce retention at all.
	//
	// "Successfully" is load-bearing — see pruneDueLocked and markPruned.
	prunedDay time.Time
}

// Option configures a Writer.
type Option func(*Writer)

// WithClock replaces the time source, for tests.
//
// Exported, unlike withSettleInterval, because the callers are in other packages:
// sessionapi's /v1/usage tests pin a ledger's clock to build a window=today fixture that
// does not drift across local midnight. No production caller.
func WithClock(fn func() time.Time) Option { return func(w *Writer) { w.now = fn } }

// WithRetentionDays sets how many day files survive. Zero or negative means the
// package default.
func WithRetentionDays(days int) Option {
	return func(w *Writer) { w.retainDays = days }
}

// WithPricing attaches a rate table, which lets a READ rebuild the modelled per-tier split
// on rows that were written without one. See repriceTiers.
//
// A READ-SIDE DEPENDENCY, and the asymmetry is the point: the write path takes the split from
// the producer's own record and needs no table, while the read path has to recover it for
// history this binary did not write. Nothing here prices a request or changes a total.
//
// OPTIONAL BY DESIGN. With no table wired the ledger behaves exactly as before — totals
// intact, split absent — which is the honest answer for a deployment that prices nothing
// locally, and which keeps this from becoming a second place cost can be invented.
func WithPricing(r pricing.Resolver) Option {
	return func(w *Writer) { w.rates = r }
}

// withSettleInterval overrides how often the writer checks whether the held minute
// has ended. Zero disables the check entirely, which leaves the next event and
// shutdown as the only triggers — for a test that wants no background writes at all.
//
// Unexported because every caller is a test in this package: there is no cost_ledger
// settle knob, so exporting it would publish one no operator can turn and no binary sets.
// Export it again the day the config grows one.
func withSettleInterval(d time.Duration) Option {
	return func(w *Writer) { w.settle = d }
}

// New opens a ledger under dir, creating it if needed, and starts its writer
// goroutine. Close stops it.
//
// Enforces retention once here, SYNCHRONOUSLY, before serving anything: a restart is
// the moment a long-idle ledger is most likely to be holding files past their window,
// and construction is a startup path where a directory listing costs nothing. Every
// later prune goes through the writer goroutine instead.
func New(dir string, opts ...Option) (*Writer, error) {
	w := &Writer{
		now:        time.Now,
		rows:       map[key]*Row{},
		settle:     defaultSettleInterval,
		ops:        make(chan batch, opsBuffer),
		quit:       make(chan struct{}),
		dropNotify: make(chan struct{}, dropNotifyDepth),
	}
	for _, o := range opts {
		o(w)
	}
	now := w.now()
	// The clock's zone becomes the ledger's day boundary, for both halves of the store.
	// See store.loc.
	s, err := newStore(dir, w.retainDays, now.Location())
	if err != nil {
		return nil, err
	}
	w.store = s
	if perr := s.prune(now); perr != nil {
		// Not fatal, and not returned. A ledger that cannot delete an old file is
		// still a ledger that can record today's spend, and refusing to start the
		// proxy over it would trade an observability nicety for an outage.
		//
		// prunedDay is left ZERO here, so the first minute roll arms retention again
		// rather than waiting for the next local midnight — startup is the path most
		// likely to be holding files past their window. See pruneDueLocked.
		slog.Warn("costledger: retention prune failed; old day files remain", "dir", dir, "error", perr)
	} else {
		w.prunedDay = s.dayOf(now)
	}
	w.wg.Add(1)
	go w.run()
	return w, nil
}

// agentLabel is the ledger's STORAGE-side spelling of model.EventClient.Label:
// the same label for a client that exists, and "" instead of "unknown" for one that
// does not.
//
// It exists so the durable file stays lossless. Label() answers "unknown" because it
// serves a display surface where a blank row reads as a bug; a file retained for days
// must not bake that display string into a field, where it becomes permanently
// indistinguishable from an agent that really did call itself that. labelFor puts the
// display string back at the query boundary, so nothing a client sees differs. See
// Row.Agent.
func agentLabel(c *model.EventClient) string {
	if c == nil {
		return ""
	}
	// Label() can answer "unknown" for a NON-nil client too: an event built by hand with
	// an empty EventClient, and — reachable from off-host — a caller that sends literally
	// "User-Agent: unknown", which parses to Raw="unknown" with no name. Both normalise
	// back to "" so there is exactly ONE representation of absence on disk.
	//
	// That folds a caller claiming to be "unknown" in with genuinely unattributed traffic,
	// which is the collision EventClient.Label documents and deliberately does not defend
	// against: the axis is spoofable by construction, so the same caller could instead
	// claim "claude-cli/2.1.14" and land in a real agent's row. Normalising is the safe
	// direction — it cannot fabricate a row for an agent that does not exist — and it keeps
	// the ledger's answer identical to the ring's, which buckets that request the same way.
	if l := c.Label(); l != unknownAgentLabel {
		return l
	}
	return ""
}

// tokenCount converts one reported token count for a durable row, treating a count that
// cannot be one — negative, or above pricing.MaxPlausibleTokens — as ABSENT.
//
// ABSENT, NOT CLAMPED: both produce 0, but "clamped" would mean this package decided a
// count it believes in was too small and raised it. What happened is that the provider
// reported a number that cannot be a count, so the honest record is that no count of that
// kind arrived. Nothing here invents one and nothing here rejects the row — the request
// still counts, and any cost the gateway settled for it still counts.
//
// IT HAS TO BE GUARDED HERE because these six numbers are ints decoded from the upstream
// response body by inference-parser, so their sign and magnitude are chosen off-host, and
// this is the last point before they become a line in an append-only file. One negative
// folds into usage.Counts.Add for every later event in that minute and then persists:
// minute total, day total and every window containing it wrong, permanently, with no error
// and nothing in the file to say a count was ever negative. The ring recovers on restart;
// the file does not. The ceiling is the same argument from the other side — the ring's
// usage.plausibleTokenReport refuses a whole report whose counters exceed
// pricing.MaxPlausibleTokens, so admitting one here would let the ring and the ledger
// report different token totals for identical traffic, and agentop renders both.
//
// PER FIELD RATHER THAN ALL-OR-NOTHING, the one place this deliberately differs from the
// ring. The ring refuses the whole report because it can say so: Counts.RefusedTokenRequests
// tells a client the split is short and by how many requests. A ledger row has no such
// field, and adding one to the on-disk shape for "a provider sent an impossible number"
// would spend a schema change on it. Zeroing the offending field keeps every other counter
// in the row and keeps the DOLLARS, which are bounded separately by
// pricing.MaxPlausibleRequestCostMicros and are what the row is for.
//
// PresentKinds is left as the parser set it. Clearing the bit for the offending kind would
// be the fuller reading of "absent" — a set bit with a zero value means "reported zero"
// where an unset bit means "not exposed" — but the bit layout is parsercommon's, restated in
// model.InferenceExtension precisely to avoid an import, and re-deriving it here would
// put a third copy in the tree with nothing keeping the three in agreement. So the residual
// is that a refused count reads as "reported zero" rather than "not exposed", a smaller
// error than a wrong total and smaller still because PresentKinds is a UNION over the
// minute: any other response reporting that kind sets the same bit anyway.
func tokenCount(n int) int64 {
	if n < 0 || n > pricing.MaxPlausibleTokens {
		return 0
	}
	return int64(n)
}

// Record implements session.Recorder.
//
// Never returns an error and never touches disk: this runs on the synchronous
// session-append path, under the store's write lock, and the ledger is
// observability. Neither a failure nor a delay here may become a failed or a slow
// request. See the type doc for how the hand-off works.
func (w *Writer) Record(_ string, e *model.SessionEvent) {
	if minute, r, ok := w.row(e); ok {
		w.add(minute, r)
	}
}

// RecordBatch records es as Record does, but writes every row in one append and waits for it.
// For a bulk caller (the transcript import): Record never blocks, so thousands of back-dated
// rows overflow the queue and are dropped, live rows with them. Writing a minute that is also
// held in memory is safe: Window sums the disk rows and the pending ones.
func (w *Writer) RecordBatch(es []*model.SessionEvent) error {
	var rows []Row
	for _, e := range es {
		if _, r, ok := w.row(e); ok {
			rows = append(rows, r)
		}
	}
	return w.submit(batch{rows: rows})
}

// row builds the ledger row for e. ok is false when e is not admitted.
func (w *Writer) row(e *model.SessionEvent) (minute time.Time, r Row, ok bool) {
	if e == nil {
		return
	}
	// Terminal events only. A request event carries no token counts and no cost, so
	// folding it would double the request count for every turn.
	//
	// Denials are included alongside responses, matching usage.Aggregator.Record's own
	// guard: a denial after the parser ran reports a model, so excluding it here would
	// give the ledger a smaller priceable denominator than /v1/usage has for the same
	// traffic, and the two coverage ratios would disagree for no stated reason.
	//
	// HOISTED ABOVE the cost-record lookup below, deliberately: event.Record runs a
	// json.Unmarshal, and this method executes under session.Store.Append's write lock.
	// Decoding a request event's plugin map there would put parsing work in front of every
	// request to answer a question this guard already settles.
	if e.Phase != model.SessionResponse && e.Phase != model.SessionDenied {
		return
	}
	ev, hasCost := event.Record(e)
	// Named rather than inlined into the condition below: the admission rule is "this
	// event is inference, OR somebody priced it", and spelling the second half out makes
	// the guard read as that rule instead of as a nest of negations.
	settledCost := hasCost && ev.Priced()
	// A figure that WAS on the wire and was declined. Admitted because it is evidence of
	// priceable traffic, which an unpriced record with no refusal is not; see the guard
	// below.
	refusedCost := hasCost && ev.RejectedReason != ""
	// An APPLIED SAVING on a record that priced nothing and refused nothing. Admitted for
	// the reason event.Record exists at all: its own doc names "a saving on a request
	// that could not be priced" as the interesting case, and the guard below would
	// otherwise drop exactly that subset whenever the response carried no inference
	// extension — silently, and only from the durable file, while session.sumCost counted
	// it. Two money surfaces diverging on a case neither documents is the shape of defect
	// this whole file is written against.
	//
	// IT CANNOT MOVE THE COVERAGE RATIO, which is what the guard is really protecting. A
	// row admitted on this clause alone sets neither PricedRequests nor PriceableRequests —
	// usage.PriceableRequest fails on a nil extension and the priced branch is not
	// taken — so priced-versus-priceable is untouched and the "1/10 priced forever" failure
	// stays closed. What it adds is one Requests, for a request that really happened.
	//
	// ANY FIGURE OF event.Event.Figures admits the row, not only a usd saving: a plugin's own
	// model call, or a subscription saving in units, is the same kind of fact.
	var figures event.Figures
	if hasCost {
		figures = ev.Figures()
	}
	avoidedCost := !figures.IsZero()
	// A KEEP-ALIVE PING, priced or not. usage.Counts.KeepAlivePings counts every ping of every
	// billing mode, and the ring counts one whose cost could not be represented too; without
	// this a ping with all-zero Figures was dropped here, and window=today read fewer pings
	// than window=1h (review finding). Like avoidedCost it cannot move the coverage ratio:
	// the keep-alive branch below sets KeepAlivePings alone.
	keepAlive := hasCost && ev.IsKeepAlive()
	if hasCost && ev.IsDetachedSpend() && !avoidedCost {
		// A detached spend that no total counts (refused, or a dry run) adds nothing to a row.
		return
	}
	if e.Inference == nil && !settledCost && !refusedCost && !avoidedCost && !keepAlive {
		// Non-inference traffic the proxy handled — MCP, health checks, tunnels.
		// Recording it would put every proxied response in the cost denominator, the
		// mistake that makes a correct deployment read "1/10 priced" forever.
		//
		// "HAS A SETTLED COST" IS A DIFFERENT PREDICATE FROM "HAS AN INFERENCE EXTENSION",
		// and this guard needs both because they disagree on real traffic. A health check
		// carries neither and still returns here. But inference-parser only parses six
		// chat/completion paths plus Anthropic Messages, so /v1/embeddings, /v1/rerank,
		// /v1/moderations and any body it cannot read leave the extension nil — and the
		// gateway's own cost header settles those anyway, because a header needs no body to
		// be authoritative. Keying on the extension alone drops that spend from the ledger
		// while the ring counts it, so the same money shows up in a 1h window and is absent
		// from window=today, which is what both money surfaces default to.
		//
		// PRICED, not merely present: a record that exists but priced nothing adds no
		// dollars, so letting it through would inflate the request count without moving the
		// money — the denominator mistake above, arriving by a different door.
		//
		// OR REFUSED, which is the one exception and is not a weakening of that rule. A
		// record carrying event.RejectedImplausible says a cost figure WAS on the wire
		// and this proxy declined it (see settle.implausibleUnparsedCost), so it is
		// evidence of priceable traffic in a way an absent figure never is, and it is
		// published so the coverage gap stays nameable. Note that a refusal is only
		// reachable with a nil inference extension, so gating it on the extension drops
		// every one of them. Recorded here as priceable-and-unpriced; see the
		// PriceableRequests assignment below.
		//
		// OR CARRIES A SAVING, the second exception, on the same footing: money not spent
		// is a figure this file is the durable record of, and the alternative was losing it
		// for the one traffic shape where it is most interesting. See avoidedCost above for
		// why it cannot reach the coverage denominator.
		return
	}

	// IN THE LEDGER'S ZONE. The day file this row lands in is named from this
	// timestamp, and the day walk that reads it back is derived from the reader's
	// window — so a producer that built At in UTC while a reader asks about a local day
	// put the row in one file and looked for it in another, losing rows near midnight.
	// Normalising here pins both sides to store.loc. See store.loc and Query.
	minute = e.At.In(w.store.loc).Truncate(time.Minute)
	if e.At.IsZero() {
		// A zero At would file the row under year 1 and make it invisible to every
		// query. The aggregator substitutes its own clock for the same reason.
		minute = w.now().In(w.store.loc).Truncate(time.Minute)
	}
	r = Row{
		At: minute,
		// SANITISED AND TRUNCATED, both of them, and neither is cosmetic: Model is the model
		// name straight off the parsed request body and Host is whatever the workload asked
		// for, so their CONTENT and their LENGTH are both chosen off-host, and both are
		// written to an append-only file an operator reads. One over-long line permanently
		// ends every future read of that day at its offset (see maxLabelLen for the
		// arithmetic); one escape sequence rewrites the terminal of whoever cats the file
		// (see rowLabel). rowLabel applies both, in the order that keeps the length
		// bound true.
		//
		// Host is the event's field name; endpoint is what it means here. See Row.Endpoint.
		// Model is NOT set here: the extension may be nil now that a gateway-priced response
		// the parser could not read is admitted, so it is assigned in the block below.
		Endpoint: rowLabel(e.Host),
		// The calling coding agent, and part of the row KEY — two agents hitting the
		// same endpoint and model in the same minute are two rows, not one, or a
		// per-agent breakdown could not be reconstructed from the file at all.
		//
		// agentLabel rather than Label() directly, because the ledger stores absence as ""
		// where the live aggregator displays it as "unknown". See Row.Agent for why the two
		// representations differ and why they still mean the same thing.
		//
		// Capped as well. model.maxClientLen already holds the retained User-Agent to
		// 128, so this is not the unbounded case Model is — but the ring truncates the same
		// label to maxLabelLen before it becomes a byAgent key, so cutting at 96 here is
		// what keeps group=agent spelled identically whichever half answers. Sanitised for
		// the same reason as the two above: EventClient.Raw is the header verbatim.
		Agent:   rowLabel(agentLabel(e.Client)),
		Project: projectRowLabel(e.RollupProject()),
		Counts:  usage.Counts{Requests: 1},
	}
	if e.ParentProject != "" {
		r.OwnProject = projectRowLabel(e.Project)
	}
	if e.Imported() {
		r.Source = event.SourceTranscript
	}
	// NIL-SAFE, because the guard above admits a row with no extension: an endpoint
	// inference-parser cannot parse still gets its gateway-reported cost settled, and that
	// event has no token counts and no model to read. The row is deliberately thin rather
	// than absent — Model stays "", so labelFor returns ok=false for group=model and this
	// spend drops out of THAT breakdown while still counting toward totals, which is honest
	// because there is no model to attribute it to. Leaving it out of the totals would lose
	// real dollars.
	if inf := e.Inference; inf != nil {
		r.Model = rowLabel(inf.Model)
		// tokenCount on every one of them: these six numbers are decoded from the upstream
		// response body, so an impossible count is reachable from off-host. See tokenCount.
		r.Counts = usage.Counts{
			Requests:         1,
			InputTokens:      tokenCount(inf.InputTokens),
			CacheReadTokens:  tokenCount(inf.CacheReadTokens),
			CacheWriteTokens: tokenCount(inf.CacheWriteTokens),
			OutputTokens:     tokenCount(inf.OutputTokens),
			ReasoningTokens:  tokenCount(inf.ReasoningTokens),
			Tokens:           tokenCount(inf.TotalTokens),
			PresentKinds:     inf.PresentKinds,
		}
	}
	// THE UNIT COMES FROM THE RATE TABLE, not from the event, which is why this needed no
	// threading through core/cost/settle or the event wire: the writer already holds a
	// pricing.Resolver for the tier split, and the unit is a property of the endpoint that same
	// resolver answers for. Asked with the raw model name settle priced with, not r.Model, which
	// rowLabel may have rewritten.
	//
	// WRITTEN ONLY WHEN IT IS NOT THE DEFAULT, so a single-currency deployment — every deployment
	// today — adds no bytes per row and its files stay byte-identical to what the previous version
	// produced. currencyOrUSD reads "" as USD, so nothing is lost; this just declines to spend a
	// word on every line saying what absence already says.
	//
	// NO RESOLVER MEANS NO UNIT, which is the Kubernetes deployment: empty already means USD on
	// the read side, so the absent case needs no special value and no second branch.
	//
	// FOLDED RATHER THAN COMPARED EXACTLY, because w.rates is a pricing.Resolver — an EXPORTED
	// INTERFACE, and core is consumed outside this repo, so what CurrencyFor returns is not this
	// package's to guarantee. Both in-tree implementations canonicalise (currencyOrDefault), but a
	// third-party one answering "usd" would put a currency field on every row of a dollars-only
	// deployment and break the byte-identical promise above. One comparison is cheaper than
	// relying on an interface's implementers to agree about case.
	//
	// pricing.UnitOf is where both of those rules live, shared with settle so a request's record
	// and its row cannot name different units (TestSettleAndWriter_AgreeOnTheUnit).
	var model string
	if e.Inference != nil {
		model = e.Inference.Model
	}
	// An imported event has no Host, so UnitOf gives "". Then the record's own unit, which the
	// importer set from the source's endpoint, labels the row, as usage.Aggregator does.
	c := pricing.UnitOf(w.rates, e.Host, model)
	if c == "" && hasCost {
		c = ev.Currency // set by pricing.UnitOf, so "" is already the default
	}
	if c != "" {
		r.Currency = rowLabel(c)
	}
	// The error rule is the ring's own function and the priceable rule matches
	// the ring's costOf (#1566): the writer's private copies had drifted — any 4xx counted as an
	// error where the ring excludes the egress refusals that are policy
	// working, and "priceable" required a non-zero token count where the ring
	// counts a successful model-bearing response with no usage as an unpriced
	// GAP, so a truncated OpenAI stream read "9/9 priced" on today while the
	// 1h window named the gap.
	if usage.CountsAsError(e) {
		r.Errors = 1
	}
	// Priceable: the parser named a model and the request was not a usage-free
	// failure. The denominator for coverage — Requests is the wrong one, since
	// only inference can be priced.
	if usage.PriceableRequest(e) {
		r.PriceableRequests = 1
	}
	// The figure core/cost/settle settled. Record, not Decode: an unpriced record
	// still exists and carries provenance, and later it carries savings.
	//
	// Reuses the lookup the admission guard above already did rather than unmarshalling
	// the same plugin map twice under session.Store.Append's write lock.
	if hasCost {
		// Sanitised and capped for completeness rather than against a known threat:
		// provenance is authored by this process's own pricing code, not by a caller. It is
		// the fourth field of the row key, so leaving it untreated would rest the
		// line-length bound maxLabelLen states on a promise about a sibling package instead
		// of on the arithmetic — one rule for every string this package writes to a durable
		// file is easier to keep than three plus an exception.
		r.Provenance = rowLabel(ev.Provenance)
		// Cost that was not incurred, in the same unit as the cost that was, and OUTSIDE the
		// pricedness branch below on purpose: tool-prune removed prompt tokens whether or not
		// anything managed to price the response, and the request that could not be priced is
		// where a saving is most interesting.
		//
		// REACHABLE FOR EVERY SUCH RECORD, which took a fix to the admission guard above to
		// be true. That guard dropped an unpriced, unrefused record with no inference
		// extension before this line could run, so this comment held only for the subset
		// that carried an extension; avoidedCost is what closed the gap. See usage.Counts.AvoidedMicros for the invariant
		// that keeps it out of every dollar total, and note the row-key fields are unaffected —
		// a saving is attributed to the same endpoint/model/agent/provenance tuple as the
		// request that avoided it.
		//
		// AFTER the token literal above, which assigns r.Counts wholesale: setting this before
		// it would be silently overwritten for every inference row, which is all of them that
		// can carry a saving.
		if ev.IsDetachedSpend() {
			// A DETACHED MODEL CALL IS NOT THE AGENT'S REQUEST: only its Spends count, in the
			// PluginSpend fields its basis names (event.Figures), as an in-request spend does. It
			// is in no request, token or coverage figure. The ring does the same.
			r.Counts = usage.Counts{}
			r.AddFigures(figures)
			return minute, r, true
		}
		if ev.IsKeepAlive() {
			// A KEEP-ALIVE PING IS NOT THE AGENT'S REQUEST: it counts in KeepAlivePings, its
			// spend goes to the KeepAlive field its basis names (event.Figures: only a usd ping
			// is money), and it is in no request, token or coverage figure. See
			// usage.Counts.KeepAliveMicros; the ring does the same. The token literal above is
			// replaced, not added to, so the figures are added once, after it.
			r.Counts = usage.Counts{KeepAlivePings: 1}
			r.AddFigures(figures)
			return minute, r, true
		}
		r.AddFigures(figures)
		if ev.Priced() {
			// Money only: a subscription or unknown-billing request's cost went to its
			// Figures above, and stays out of the tier mix below, as the ring does.
			r.CostMicros = ev.MoneyMicros()
			r.PricedRequests = 1
			// PRICED IMPLIES PRICEABLE, and it has to be said here because the test above
			// does not cover every case. A response carrying the gateway's own cost header
			// but no inference extension, or a failed one with no usage, leaves
			// PriceableRequests at 0 while this branch sets PricedRequests to 1.
			//
			// That inverts the subset: every consumer computes coverage as
			// priceable-minus-priced (see agentop's `cost` command and its spend strip), and
			// a NEGATIVE gap fails their `> 0` test, so a day mixing these responses with
			// genuinely unpriced ones prints no coverage warning at all — the caveat
			// disappears exactly when there is something to caveat.
			//
			// usage.Aggregator.costOf sets priced and priceable together in one literal, so
			// this keeps the ledger's arithmetic identical to the ring's, which matters
			// because /v1/usage answers from whichever one the window selects.
			r.PriceableRequests = 1
			// THE MODELLED PER-TIER SPLIT, which the total on its own cannot reconstruct.
			//
			// usage.Counts.ApportionTiers is the only consumer and it needs a MIX to apportion
			// the total by; with these four at zero it returns ok=false and every money surface
			// renders "not known here" for the breakdown. So a persisted total without them is
			// a row that can say what a day cost and not what it was spent ON.
			//
			// Copied here for the same reason r.CostMicros is: the figure was settled upstream
			// and this file's job is to keep it. usage.Aggregator.costOf does exactly this at
			// its own published-record arm, so the ledger and the ring put the same numbers in
			// the same fields — the property that lets /v1/usage answer window=1h from one and
			// window=today from the other without the drawer changing shape between them. It
			// was the missing half of that pair: the ring populated the mix, the ledger did
			// not, and the drawer went blank on every window the ledger serves.
			//
			// NIL Tiers IS THE NORMAL CASE for a gateway-priced request on a model with no
			// rates, and leaving the array zero is how "no split exists" is said. Nil and zero
			// are different states here — see event.Event.Tiers — so this must not write
			// four zeros for an absent split: omitempty then drops them from the file, and
			// absence stays absence rather than becoming a durable claim that each tier
			// was free.
			//
			// AFTER the token literal that assigns r.Counts wholesale, like r.AvoidedMicros
			// above and for the same reason: before it, every inference row's split would be
			// silently overwritten, which is all of the rows that can carry one.
			if tc := ev.Tiers; tc != nil && ev.IsMoney() {
				r.InputCostMicros = pricing.MicrosOrZero(tc.Input)
				r.CacheWriteCostMicros = pricing.MicrosOrZero(tc.CacheWrite)
				r.CacheReadCostMicros = pricing.MicrosOrZero(tc.CacheRead)
				r.OutputCostMicros = pricing.MicrosOrZero(tc.Output)
			}
			// A caveat on the money only: an inexact subscription figure is not in CostMicros.
			if ev.Incomplete && ev.IsMoney() {
				// The one caveat a persisted total cannot afford to lose. CostMicros here is
				// a floor (a stream that died before its output count) or an approximation (a
				// gateway reporting only a total), and without this counter a restart leaves
				// the dollars on disk with nothing saying they are inexact — a figure that
				// quietly gains a precision it never had.
				//
				// Disclosed, not deducted: the dollars stay in CostMicros and the request
				// stays in PricedRequests, exactly as usage.Counts.IncompleteRequests
				// specifies. Inside the priced branch, because it is a subset of
				// PricedRequests and never a sibling of it.
				r.IncompleteRequests = 1
			}
		} else if ev.RejectedReason != "" {
			// A REFUSED FIGURE IS A COVERAGE GAP, and this is where it becomes visible.
			//
			// PriceableRequests without PricedRequests, the shape every consumer already
			// renders: priceable-minus-priced is the gap that stops a partial total being
			// presented as a complete one. A cost figure reached this proxy and was declined,
			// so the request could have been priced and nothing priced it. Left at zero, a
			// day whose only unpriced traffic was refused reports parity and prints no caveat
			// at all — the exact failure priced-versus-priceable exists to prevent.
			//
			// No dollars and no PricedRequests: the point of the refusal is that there is no
			// figure, and ev.Micros() returns zero for a refused record anyway.
			//
			// A DIVERGENCE FROM THE RING, stated here and in the package doc rather than
			// discovered: usage.Aggregator.costOf takes only the arm a priced record satisfies
			// and has no branch for an unpriced one, so the ring counts a refusal in Requests
			// and in nothing else, and the ledger's denominator is one larger for the same
			// traffic. That is the right way round — the ring cannot see the refusal, and this
			// file is the surface an operator reads tomorrow — and the dollars agree at zero.
			//
			// A hostile host can therefore degrade its own coverage ratio by claiming
			// implausible figures. That is the intended reading: something on the wire is
			// asserting costs this proxy refuses, and an operator should see it. It moves no
			// money, and the per-minute accumulator caps how many rows it can create.
			r.PriceableRequests = 1
		}
	}

	return minute, r, true
}

// add folds one row into the open minute and hands off any work that touches disk.
//
// Everything here is memory: one mutex, one map operation, at most one bounded walk of the
// accumulator (only on the call that closes a minute — see closeMinuteLocked) and at most
// one non-blocking channel send. No open, no write, no directory listing, no logging — this
// is the request path the type doc describes. "Bounded" is doing real work in that
// sentence: it holds only because foldLocked caps the accumulator.
func (w *Writer) add(minute time.Time, r Row) {
	w.mu.Lock()
	var out batch
	switch {
	case !minute.After(w.flushedThrough):
		// This minute is already on disk, in whole or in part: a late event, or one arriving
		// after a Flush for the minute it is still in. Straight to the writer rather than
		// back into memory — see flushedThrough. A second row for the same minute is correct,
		// because a reader sums every row for a timestamp rather than assuming there is one.
		out.rows = []Row{r}
	case w.open.IsZero():
		w.open = minute
		w.foldLocked(r)
	case minute.After(w.open):
		out = w.closeMinuteLocked(minute)
		w.foldLocked(r)
	case minute.Before(w.open):
		// A late event for a closed-but-never-flushed minute. Folding it into the open
		// minute would misdate it, and it is strictly below the held minute, so writing
		// it keeps the ownership rule intact.
		out.rows = []Row{r}
	default:
		w.foldLocked(r)
	}
	w.mu.Unlock()

	// Outside the lock, and never blocking. See enqueue.
	w.enqueue(out)
}

// foldLocked accumulates one row into the open minute, capping distinct rows at
// maxLabelsPerMinute, plus one for each further unit that overflows. Caller holds mu.
//
// CARDINALITY IS BOUNDED HERE and nowhere else, so this is the only thing standing
// between a request-chosen model string and unbounded growth of both the map and the
// batch takeLocked copies out of it under the same lock. Past the cap a row folds
// into its unit's overflow row rather than being dropped: coarsely-attributed spend is a
// worse answer than exact spend and a better one than missing spend, and a total that
// still adds up is what lets a client's "(other)" band reconcile against it.
func (w *Writer) foldLocked(r Row) {
	k := r.key()
	if cur, ok := w.rows[k]; ok {
		cur.Add(r.Counts)
		return
	}
	// Reserve the LAST slot for the overflow row, exactly as usage.addLabel does: switching
	// to it only once the map is already full would make the overflow row itself the
	// (cap+1)th entry, so the map would settle one over the bound it claims. A second unit's
	// overflow row goes past it — see overflowKeyFor for why units are bounded anyway.
	if len(w.rows) >= maxLabelsPerMinute-1 {
		k = overflowKeyFor(k.source, k.currency)
		if cur, ok := w.rows[k]; ok {
			cur.Add(r.Counts)
			return
		}
		r = overflow(r)
	}
	row := r
	w.rows[k] = &row
}

// closeMinuteLocked takes the open minute's rows, opens the next one, and returns
// the work that has to reach disk. Caller holds mu.
func (w *Writer) closeMinuteLocked(next time.Time) batch {
	b := w.takeLocked()
	w.open = next
	b.pruneAt = w.pruneDueLocked(next)
	return b
}

// takeLocked removes every held row and marks its minute as no longer wholly in
// memory. Caller holds mu.
//
// flushedThrough advances here rather than when the write lands, and the rows are
// dropped whether or not that write succeeds. Both are deliberate: a minute that has
// been handed to the writer must never be re-held, because a re-held minute could be
// written twice and nothing downstream can detect a double-counted minute. A minute
// lost to a failed write is visible as a gap; a minute counted twice is not.
func (w *Writer) takeLocked() batch {
	if len(w.rows) == 0 {
		return batch{}
	}
	out := make([]Row, 0, len(w.rows))
	for _, r := range w.rows {
		out = append(out, *r)
	}
	if w.open.After(w.flushedThrough) {
		w.flushedThrough = w.open
	}
	w.rows = map[key]*Row{}
	// Rows have left the accumulator, so any snapshot a reader took of it may now also
	// be on disk. Bumped under mu, in the same critical section that empties the map, so
	// a reader cannot observe the map emptied and the generation unmoved. See flushGen.
	w.flushGen++
	return batch{rows: out}
}

// pruneDueLocked returns the instant retention should be enforced for, or the zero
// time when it already has been for that ledger day. Caller holds mu.
//
// The bookkeeping is here, under the lock; the ReadDir and the unlinks are not. Running
// store.prune inline would make the first minute of each new local day pay a directory
// listing plus up to N os.Remove calls against an operator-configurable path while every
// other request in the proxy waited on the session store's write lock — on a slow or hung
// mount (NFS, FUSE, an encrypted volume spinning up), a stall in request handling caused
// by observability.
//
// READS ONLY. Advancing prunedDay here, on the request path, before the prune has run
// disarms retention for the rest of the day whenever the batch carrying pruneAt is dropped
// by a full queue or the prune itself fails — permanently, on a laptop proxy that may not
// restart for weeks, which is the exact case day-roll pruning was added for. It advances
// in write instead, after a prune that actually succeeded; see markPruned. The cost is
// that a failed prune re-arms on the next minute — a ReadDir on the writer goroutine,
// never on a request — until one lands.
func (w *Writer) pruneDueLocked(at time.Time) time.Time {
	if !w.store.dayOf(at).After(w.prunedDay) {
		return time.Time{}
	}
	return at
}

// markPruned records that retention has been enforced for at's ledger day.
//
// Called from write, on the writer goroutine, after a prune that returned no error.
// Takes mu only long enough to store a time — the ReadDir and the unlinks are already
// done by then, so no reader waits on the filesystem.
func (w *Writer) markPruned(at time.Time) {
	day := w.store.dayOf(at)
	w.mu.Lock()
	if day.After(w.prunedDay) {
		w.prunedDay = day
	}
	w.mu.Unlock()
}

// pending returns a copy of the open minute's rows and the minute they belong to.
//
// This is the half of the ledger that is NOT on disk, and it exists because
// something has to supply it: for a window whose spend all happened in the current
// minute, the day files hold nothing at all, and a reader that saw only them would
// answer "cost unavailable" for a day with real spend sitting right here.
//
// COPIED, not aliased: the caller is an HTTP handler that will encode these while the
// next Record mutates the live map.
//
// The returned minute is the ownership boundary for accumulator rows — see the type doc and
// TestPendingMinute_IsNeverAlsoOnDisk. Zero, with no rows, when nothing is held. Window
// decides nothing from it; the third return is what Window uses.
//
// THE GENERATION IS RETURNED FROM THE SAME CRITICAL SECTION as the rows, which is the only
// reason comparing it later means anything: sampled separately, a flush could land between
// the two samples and the comparison would say nothing happened. See flushGen.
func (w *Writer) pending() ([]Row, time.Time, uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.rows) == 0 {
		return nil, time.Time{}, w.flushGen
	}
	out := make([]Row, 0, len(w.rows))
	for _, r := range w.rows {
		out = append(out, *r)
	}
	return out, w.open, w.flushGen
}

// flushGeneration reports the accumulator's generation. See flushGen.
func (w *Writer) flushGeneration() uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.flushGen
}

// enqueue hands a batch to the writer goroutine, or DROPS it.
//
// Never blocks, and that is the whole point: this is reached from session.Store.Append
// under the store's write lock, so a blocking send would put a hung filesystem directly in
// the path of every proxied request. A ledger failure then cannot break the proxy by
// construction, rather than by every future caller remembering to keep this path cheap.
//
// A DROP LOSES COST HISTORY, which the store's own comment about recorders warns against
// ("a dropped event silently skews a cumulative counter"). That warning is right for the
// usage aggregator, which is pure memory and cannot be slow, and it is the wrong trade
// here: the only way to fill a buffer this deep is a filesystem that has stopped keeping
// up, and the alternative to dropping a minute of cost history is stalling every request
// in the proxy until the disk comes back. Not silent, though — every drop is counted into
// Dropped(), warned about from the writer goroutine (see drop and logDrops; the warning is
// deliberately NOT emitted here, on the request path) and totalled again at Close, because
// an undisclosed drop is how a total quietly becomes wrong.
func (w *Writer) enqueue(b batch) {
	if len(b.rows) == 0 && b.pruneAt.IsZero() {
		return
	}
	if w.closed.Load() {
		// The writer goroutine has GONE. A send here would land in a buffer nobody will
		// ever read again — up to opsBuffer rows parked in w.ops for the life of the
		// process, uncounted, while Dropped() answered only what the queue-full path saw.
		// Counted as the loss it is.
		//
		// A send can still be lost in the window between this load and Close's final
		// drain-and-count: that is inherent to a non-blocking hand-off, and Record is on the
		// request path so it cannot take the lock that would close it. Close narrows the
		// window to the few instructions between its drain and its store, and a caller
		// recording after Close has returned lands here instead.
		w.drop(len(b.rows))
		return
	}
	select {
	case w.ops <- b:
	default:
		w.drop(len(b.rows))
	}
}

// drop counts rows that will never reach disk and asks the writer goroutine to say so.
//
// NO FORMATTING AND NO IO, because this is reached from Record — inside
// session.Store.Append's write lock, with every other request in the proxy waiting. A
// slog.Warn here would run exactly there, and slog's default handler serializes on its own
// mutex and writes to stderr, which puts a lock and a possibly-slow fd in front of every
// proxied request. So the request path stores a number and rings a bell, and logDrops does
// the rest on the writer goroutine.
func (w *Writer) drop(rows int) {
	if rows == 0 {
		return
	}
	w.dropped.Add(int64(rows))
	select {
	case w.dropNotify <- struct{}{}:
	default:
		// A wake is already pending. It will report the total including this drop.
	}
}

// logDrops reports the cumulative drop count, on the writer goroutine.
//
// Rate limiting is free here rather than counted: wakes coalesce into the depth-1
// dropNotify channel, so a hung mount shedding thousands of rows produces a handful of
// lines quoting the running total instead of one line per inference response. An explicit
// every-Nth test would have to be evaluated on the request path to work at all.
func (w *Writer) logDrops() {
	n := w.dropped.Load()
	if n <= w.loggedDrops.Load() {
		return
	}
	w.loggedDrops.Store(n)
	slog.Warn("costledger: dropping cost rows",
		"droppedRows", n, "queueDepth", cap(w.ops),
		"cause", "the ledger directory is not keeping up, or the writer has stopped",
		"effect", "cost history is missing those minutes; the proxy is unaffected")
}

// Dropped is how many rows will never reach disk.
//
// THE ONLY EXPORTED "is my cost history complete" SIGNAL, which is why it counts every
// path that loses a row: a full queue, an append that failed (ENOSPC, EROFS, EACCES —
// takeLocked has already emptied the map by then, so the minute exists nowhere else), a
// send that raced Close, and rows still held when Close returns.
//
// WHAT IT COUNTS ON A FAILED APPEND is the rows that did not reach the FILE, not the rows
// in the batch. A torn write stores its first n bytes and nothing shortens the file
// afterwards, so the rows that ended before the tear are on disk and readable; counting
// them would inflate this figure, and being the only completeness signal cuts both ways —
// an operator taught that it cries wolf stops believing it when it is right. Same for a
// batch that straddles midnight and fails on one of its two day files. See
// store.writeLinesTo.
//
// WHAT IT DOES NOT COUNT: rows whose fsync failed. They are in the file and every reader
// will see them; only their survival across power loss is unproven, and that is reported as
// an error from Flush and Close rather than as a lost row. Nor anything a reader could not
// decode later — that is Caveats, which Query and Window return to the read that produced
// them rather than accumulating on the write path.
//
// UNLIKE Caveats, THIS ONE IS PROCESS-WIDE ON PURPOSE. A dropped row is a fact about the
// writer, not about anybody's read: it happened once, no later read can rediscover it, and
// every reader of this ledger is equally short because of it.
//
// Snapshot surfaces it beside the read-side Caveats. Exported for out-of-tree readers of
// the ledger, who need the same completeness signal.
func (w *Writer) Dropped() int64 { return w.dropped.Load() }

// run is the ONLY goroutine that touches the filesystem after construction.
//
// One writer means no lock is needed around the day files, and no request ever waits
// on one. It also means the settle tick below can write directly instead of queueing
// work to itself.
func (w *Writer) run() {
	defer w.wg.Done()

	var tick <-chan time.Time
	if w.settle > 0 {
		t := time.NewTicker(w.settle)
		defer t.Stop()
		tick = t.C
	}

	for {
		select {
		case b := <-w.ops:
			w.write(b)
		case <-w.dropNotify:
			// The drop itself was detected on the request path, which only counted it. The
			// log line belongs here, off that path entirely. See drop.
			w.logDrops()
		case <-tick:
			w.settleClosedMinute()
		case <-w.quit:
			// Drain before exiting so a batch enqueued during shutdown is not lost and no
			// submit is left waiting on its done channel. Close drains again afterwards,
			// which covers a send that lands after this loop sees an empty queue.
			for {
				select {
				case b := <-w.ops:
					w.write(b)
				default:
					return
				}
			}
		}
	}
}

// write performs one batch's IO. Runs on the writer goroutine, holding NO lock — the
// store touches only the filesystem, and holding mu across an append would put a
// hung mount back in front of every reader.
func (w *Writer) write(b batch) {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	var err error
	if len(b.rows) > 0 {
		var lost int
		if lost, err = w.store.append(b.rows); err != nil {
			// COUNTED, not only logged. takeLocked advanced flushedThrough and emptied the map
			// before this ran — deliberately, because a re-held minute could be written twice
			// and nothing downstream can detect a double count — so a row that did not reach
			// the file exists nowhere at all. An ENOSPC, an EROFS or an EACCES here is a
			// permanent loss of that minute.
			//
			// THE STORE'S COUNT, NOT len(b.rows). Counting the whole batch would over-report:
			// appendBytes never shortens a file (see it), so a torn write leaves the rows
			// before the tear durably on disk, and a batch straddling midnight can fail on one
			// day file while the other lands. Dropped() is the one exported "is my cost history
			// complete" signal, and a number that cries wolf trains an operator to disbelieve
			// it as thoroughly as one that hides loss.
			//
			// Zero lost with a non-nil error is possible — an fsync that failed after the bytes
			// were in the file — and is deliberately not counted as a drop. Those rows are
			// readable; what cannot be claimed is that they survive power loss, which is what
			// the error itself says. The Warn fires either way.
			//
			// loggedDrops is advanced past the count because the line below already reports it
			// with the error attached, which is more use than logDrops' bare total.
			if lost > 0 {
				w.loggedDrops.Store(w.dropped.Add(int64(lost)))
			}
			slog.Warn("costledger: append failed; cost history for this minute may be short",
				"error", err, "rows", len(b.rows), "lostRows", lost,
				"droppedRows", w.dropped.Load())
		}
	}
	if !b.pruneAt.IsZero() {
		if perr := w.store.prune(b.pruneAt); perr != nil {
			// Left ARMED. The next minute will ask again, because a day whose prune failed
			// still has files past the window. See pruneDueLocked.
			slog.Warn("costledger: retention prune failed; old day files remain", "error", perr)
		} else {
			w.markPruned(b.pruneAt)
		}
	}
	if b.done != nil {
		b.done <- err
	}
}

// settleClosedMinute writes the held minute once it has ENDED, so an idle ledger
// settles instead of holding its last minute until the next request arrives.
//
// Without it the only triggers are the next event and shutdown, so a proxy that goes quiet
// at 14:23 keeps that minute in memory for as long as it stays quiet — a kill loses it, and
// every reader has to reach into memory to see it at all. It only ever writes a minute
// strictly in the past, which is what keeps it from creating the state Window forbids: the
// current minute is never written while it is still accumulating, so it cannot be in both
// halves.
func (w *Writer) settleClosedMinute() {
	now := w.now()
	w.mu.Lock()
	if len(w.rows) == 0 || w.open.IsZero() || !w.open.Before(now.Truncate(time.Minute)) {
		// NOTHING TO SETTLE IS NOT NOTHING TO DO, which is what this early return used to say.
		// The pruneAt below is reached only while a minute is still held — roughly the 30s after
		// traffic stops — so a proxy quiet since 14:23 crossed midnight with an empty accumulator
		// and never pruned at all: retention waited for traffic to resume or for a restart, and
		// the claim just below (and pruneDueLocked's own doc) was false for the idle case it names.
		// It also left a condemned .expired un-re-judged for as long as the quiet lasted, which is
		// the mechanism the restore depends on.
		due := w.pruneDueLocked(now)
		w.mu.Unlock()
		if !due.IsZero() {
			w.write(batch{pruneAt: due})
		}
		return
	}
	b := w.takeLocked()
	// A proxy idle across midnight rolls the day without recording anything, so
	// retention is enforced here too rather than waiting for traffic to resume.
	b.pruneAt = w.pruneDueLocked(now)
	w.mu.Unlock()
	w.write(b)
}

// Flush writes everything held in memory, including the minute still open.
//
// For shutdown and for tests, and synchronous in both: it hands the rows to the
// writer goroutine BEHIND everything already queued and waits for that batch to
// land, so "Flush returned" means "every row recorded before this call is on disk".
// Tests depend on that ordering, and so does the shutdown sequence in main.
//
// Returns the store's error for the rows it held, so a shutdown path can log it, unlike
// Record, which has a request to serve and must not. A late row that was already queued
// reports a failed write through the log and Dropped() instead.
func (w *Writer) Flush() error {
	b := w.take()
	if len(b.rows) == 0 && b.pruneAt.IsZero() {
		// Nothing held, but a late row may still be queued: wait for it.
		return w.sync()
	}
	return w.submit(b)
}

// take is takeLocked under mu.
func (w *Writer) take() batch {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.takeLocked()
}

// sync blocks until every batch enqueued before this call has been written.
//
// A barrier for tests, and for Flush when it has no batch of its own. It exists because
// Record returns before its IO has happened, so a test that records and then reads the day
// files would be asserting against a race rather than against behaviour. Production readers
// need no barrier: Window reads the in-memory half directly.
//
// Deliberately NOT called from Window. A reader that waited for the writer's queue to drain
// would put a hung filesystem in front of /v1/usage, and all it buys is closing a
// microsecond-wide gap that self-heals on the next read. See the type doc.
func (w *Writer) sync() error {
	if w.closed.Load() {
		// Close writes or counts in Dropped() whatever is still queued.
		return nil
	}
	done := make(chan error, 1)
	select {
	case w.ops <- batch{done: done}:
	case <-w.quit:
		return errClosedWhileFlushing
	}
	if w.syncQueued != nil {
		w.syncQueued()
	}
	select {
	case err := <-done:
		return err
	case <-w.quit:
		// Unconfirmed, as in submit.
		return errClosedWhileFlushing
	}
}

// submit sends a batch and waits for it. Blocking, unlike enqueue — every caller is
// a shutdown, a test or RecordBatch (the transcript import), never a request.
func (w *Writer) submit(b batch) error {
	if len(b.rows) == 0 && b.pruneAt.IsZero() {
		return nil
	}
	done := make(chan error, 1)
	b.done = done
	if w.closed.Load() {
		// The goroutine has exited, so nothing else can be writing: do it here rather
		// than queue work nobody will pick up.
		w.write(b)
		return <-done
	}
	select {
	case w.ops <- b:
	case <-w.quit:
		w.write(b)
		return <-done
	}
	select {
	case err := <-done:
		return err
	case <-w.quit:
		// Only reachable when Flush runs concurrently with Close. Both are exported, so that
		// is a thing a caller can do rather than a thing our shutdown path happens not to —
		// which is why the write above it is serialised by writeMu instead of by this comment.
		// Reported rather than retried: the batch may already be mid-write, and writing it a
		// second time would double-count that minute.
		return errClosedWhileFlushing
	}
}

// errClosedWhileFlushing reports a Flush that could not be confirmed because Close
// took the writer away underneath it. A fixed string; it names the race rather than
// pretending the flush succeeded.
var errClosedWhileFlushing = errors.New("costledger: closed while flushing; the last batch may not have landed")

// Close flushes what is held and stops the writer goroutine.
//
// There is no handle to release: append opens and closes the day file per call, so
// that a flush straddling local midnight cannot keep writing yesterday's file. So
// Close is the shutdown flush plus the goroutine's stop — which is also why calling
// it is what turns "a restart loses up to 60 seconds" into "an orderly stop loses
// nothing".
//
// THAT CLAIM HOLDS AGAINST POWER LOSS TOO, and only because writeLines fsyncs and this
// returns the error if it fails. Without the fsync a nil error here would mean only that
// the kernel had the bytes; the claim is either true or reported, never assumed.
//
// Idempotent, and safe to call on a Writer whose goroutine has already gone. Every
// call after the first returns the FIRST call's error rather than nil: a shutdown path
// that retries Close must not be told the flush succeeded because it already ran.
func (w *Writer) Close() error {
	w.closeOnce.Do(func() {
		// Before the goroutine stops, so this batch is ordered behind everything already
		// queued rather than racing the drain. Not Flush: the drain below covers queued
		// rows, so there is no need to wait on the goroutine for them.
		w.closeErr = w.submit(w.take())
		close(w.quit)
		w.wg.Wait()

		// The goroutine is gone and nothing else writes, so anything still queued —
		// a Record that raced this shutdown — is written here.
		w.drainAndWrite()

		// AFTER wg.Wait AND after the drain above, for two reasons. Set earlier, enqueue
		// counts every racing Record as DROPPED while those rows could still have been
		// written — this flag is what tells the request path the goroutine has gone. It also
		// arms submit's inline-write branch while the goroutine is still draining, putting two
		// goroutines on this Writer's IO and accounting where the design has one.
		w.closed.Store(true)

		// From here nothing can reach disk, so whatever is left is LOST and has to be
		// counted: a batch that landed in ops between the drain and the store above, and any
		// row a racing Record folded back into the accumulator after Flush emptied it.
		if lost := w.abandon(); lost > 0 {
			w.dropped.Add(lost)
		}
		if n := w.dropped.Load(); n > 0 {
			slog.Warn("costledger: rows were dropped during this run; the cost history is short",
				"droppedRows", n)
		}
	})
	return w.closeErr
}

// drainAndWrite writes every batch currently queued and returns when the queue is
// empty.
//
// The writer goroutine must already have STOPPED, so this and it are never both in
// store.append: the one-writer invariant run() documents.
func (w *Writer) drainAndWrite() {
	for {
		select {
		case b := <-w.ops:
			w.write(b)
		default:
			return
		}
	}
}

// abandon counts every row that can no longer reach disk and empties both places one
// can be: the queue and the accumulator. For Close, after w.closed is set.
//
// The accumulator is cleared rather than left in place so the rows are counted exactly
// once — a later Flush on a closed Writer still works, and must write only what was
// recorded after this point.
func (w *Writer) abandon() int64 {
	var lost int64
	for {
		select {
		case b := <-w.ops:
			lost += int64(len(b.rows))
		default:
			w.mu.Lock()
			if len(w.rows) > 0 {
				lost += int64(len(w.rows))
				w.rows = map[key]*Row{}
				// The other exit from the accumulator, and the only one where the rows reach
				// nothing at all. Bumped for the same reason takeLocked does: a reader holding a
				// snapshot must be told the map moved underneath it, rather than reporting rows
				// that are by now provably lost as though they were still held.
				w.flushGen++
			}
			w.mu.Unlock()
			return lost
		}
	}
}
