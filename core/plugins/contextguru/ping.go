package contextguru

import (
	"time"

	"github.com/rossoctl/accountant"
	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/accrec"
	cgcomponents "github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/plugins/internal/threadkind"
)

// pingEmitter is the keep-alive emitter for the entry a finished request establishes. Each keeper
// Record carries its own emitter, so a ping knows the session, the agent and the upstream it is
// accounted to. It logs each ping, as logEmitter does, accounts for it through the accountant
// host (design §5.8), and — when the events export is on — emits it through Emitter.Ping
// (accountant#85). The production emitter has events.WithKeepAliveCalls, so the record is an
// accountant.call with reason keepalive, not an accountant.ping (eventsexport.EmitterOptions).
type pingEmitter struct {
	logEmitter
	acct    *accounting.Host
	events  *events.Emitter
	session string
	client  *pipeline.EventClient
	host    string
	// thread is the accountant thread of the request that established the entry
	// (accounting.ThreadOf): the thread its next request is billed on, so the ping's billing mode
	// and facts are that thread's. Not the report's keeper thread, whose id ("a:<agent>") is the
	// keeper's own form and names no accountant thread.
	thread string
	// markSeen is ContextGuru.markThreadSeen (rossoctl/cortex#2277 item 1): a ping refreshed the
	// provider's entry, so it must seed the restart grace exactly as a real request does. nil in
	// a test that builds a pingEmitter directly.
	markSeen func(session, threadID string, t time.Time)
	// userKey is the §5 order's item 1 (the host's own auth identity, subjectOf(pctx)) for the
	// request that established this entry, captured here rather than held as pctx, which this
	// struct must not keep past the request (its own package doc and cortex#2277's nil-markSeen
	// note give the same reason for the other per-request fields above). KeepAlivePing prefers
	// this over the report's own r.UserKey (the §5 item 2-4 metadata.user_id fallback, filled by
	// the keeper's Record from the same request's body) so a ping's user_hash never disagrees
	// with the request/call events' user_hash for the same person (cortex PR#2665 review).
	userKey string
}

// pingEmitter is the emitter for the keep-alive entry pctx establishes.
//
// The ping is accounted under pctx.SessionID, not under sid: Host.RequestEnd keys a request's
// thread billing and ping facts on pctx.SessionID, so that is the only key under which a ping
// gets the thread's billing mode and its facts reach the thread's next request. sid can fall
// back to the caller's identity (sessionID) when there is no session id; such a ping keeps
// the cache warm as before, but it is only logged, because no request of the accountant's is
// keyed on that identity.
func (p *ContextGuru) pingEmitter(pctx *pipeline.Context, sid string) cgcomponents.Emitter {
	acct := p.acct
	if pctx.SessionID == "" {
		acct = nil
	}
	return pingEmitter{acct: acct, events: p.events, session: pctx.SessionID, client: pctx.ClientInfo(), host: pctx.Host,
		thread: accounting.ThreadOf(pctx).ID, markSeen: p.markThreadSeen, userKey: subjectOf(pctx)}
}

// KeepAlivePing logs the ping, hands it to the accountant host, which refuses it, prices it,
// records its spend (and, when r carries a sweep answer, the sweep's own spend, split from the
// ping as the proxy's own accrec.KeepAliveEntries does, cortex#2618) and keeps its facts for the
// thread's next request, and — when the events export is on — emits it as an accountant.ping
// event. KeepAliveReport is a context-guru type, so the conversion happens here: core/accounting
// and accountant/events see only accountant types.
//
// The accountant.ping event always carries the WHOLE call (whole below), never the split: option
// A of context-guru#1844/cortex#2618, so the facts a sweep_question ping leaves behind for the
// events pipeline do not change. whole is accrec.PingFromReportAs (github.com/rossoctl/
// context-guru/accrec), the same mapping context-guru's own proxy uses for its own
// PingFromReport, with Cortex's own host and accountant thread (e.host/e.thread) in place of the
// report's own Route/Thread -- the flexible variant accrec added for exactly this call site
// (accountant#85). Host.Fields (cg.ping.outcome, .index, .status, .tokens, §6.10) comes from
// accrec.PingFields(r), the same report-derived mapping BuildPing uses for context-guru's own
// proxy: before this, Host stayed at its zero value, so those fields never reached ClickHouse for
// a Cortex-sent ping (context-guru#1782). CallID is copied straight from r.CallID (context-guru
// v0.7.27, accountant#254), the same field accrec's own BuildPing sets for context-guru's own
// proxy: PingFromReportAs returns accountant.Ping, which has no CallID (it lives on events.Ping,
// not accountant.Ping), so this is set here, not by that call.
//
// The ledger, in contrast, gets the split: ping, sweep := accrec.KeepAliveEntriesAs(r, ...) is the
// reduced ping (the whole call minus the sweep answer's tokens) and, when r carried one, the
// sweep's own spend (operator accrec.SweepOperator). Without a sweep answer, ping equals whole and
// sweep is nil, so accounting.Host.Ping behaves exactly as it did before this split (its own
// PingInfo.Whole/.Extra doc).
func (e pingEmitter) KeepAlivePing(r cgcomponents.KeepAliveReport) {
	e.logEmitter.KeepAlivePing(r)
	if e.markSeen != nil {
		e.markSeen(r.Session, r.Thread, pingStart(r))
	}
	whole := accrec.PingFromReportAs(r, e.host, e.thread)
	if e.events != nil && e.session != "" {
		e.events.Ping(pingEvent(r, whole, e.userKey))
	}
	if e.acct == nil || e.session == "" {
		return
	}
	ping, sweep := accrec.KeepAliveEntriesAs(r, e.host, e.thread)
	info := accounting.PingInfo{
		Status:   r.Status,
		Manual:   r.Manual,
		Duration: time.Duration(r.DurationMs * float64(time.Millisecond)),
		// A ping with no answer has no usage, so the keeper's projection is its only cost.
		TimedOut:     r.TimedOut,
		ProjectedUSD: r.CostUSD,
	}
	if sweep != nil {
		info.Whole = &whole
		info.Extra = []accountant.Operation{*sweep}
	}
	e.acct.Ping(e.session, e.client, e.host, ping, info)
}

// pingEvent builds the events.Ping for report r, with whole -- accrec.PingFromReportAs(r, e.host,
// e.thread), already computed by KeepAlivePing -- as its own accountant.Ping, and userKey --
// pingEmitter.userKey, the auth Subject captured when the emitter was built for the request that
// established the entry ("" when that request had none). Pulled out of KeepAlivePing so the field
// mapping is testable with no events.Emitter.
//
// CallID carries the committed cache_aware_summarizer call's id (set only when
// r.SummarySubstitute), so the converted accountant.call event's call.id matches the one a later
// rewrite's applied_call names (events.md §6.15.3, accountant#254). Same field context-guru's own
// accrec.BuildPing sets for its own proxy.
//
// ParentThreadID is r.ParentThread verbatim, and Host.Identity.ProjectHash is r.Project verbatim:
// the SAME raw values recordFor gave the keeper's entry when it was established (keepalive.go's
// recordFor), carried on r by every report kind the keeper builds (plain, manual, refused,
// sweep-question and summary-substitute alike), so the module hashes this ping's thread.parent
// and project_hash to the same id_hash as the request's own (context-guru#1915). Same mapping
// accrec.BuildPing uses for context-guru's own proxy's ping.
//
// Host.Identity.UserHash is pingUserHash(userKey, r.UserKey): userKey (the §5 order's item 1,
// the host's own auth identity) first, else r.UserKey, the raw person key the keeper's Record
// filled from the request's body (keepalive.Keeper.Record -> accrec.RawUserKey,
// context-guru#1920). "" when neither source named a person. Without this order, an install with
// an auth plugin would hash Subject() on the request/call events but the body's a:/d: key on this
// ping -- two different user_hash values for the one person (cortex PR#2665 review). The events
// module hashes the value; this call site never does (context-guru#1908, rossoctl/accountant#260).
func pingEvent(r cgcomponents.KeepAliveReport, whole accountant.Ping, userKey string) events.Ping {
	return events.Ping{
		Ping:           whole,
		Window:         accountant.PingWindowID(whole.ThreadID, whole.Window),
		CallID:         r.CallID,
		ParentThreadID: r.ParentThread,
		Host: events.PingHostFacts{
			Identity: events.IdentityFacts{ProjectHash: r.Project, UserHash: pingUserHash(userKey, r.UserKey)},
			Fields:   accrec.PingFields(r),
		},
		// x.thread_kind (context-guru#1916): r.Thread is the keeper's own raw engine thread id
		// ("" for the primary thread, "a:<agent>" for one an agent named -- see the pingEmitter.
		// thread field's own doc comment above, which is why that field is NOT used here), exactly
		// the shape ThreadKind classifies. r is live here (unlike pctx, which KeepAlivePing never
		// has), so this needs no eager capture at pingEmitter construction.
		Extra: threadkind.ExtraValue(threadkind.ThreadKind(r.Thread)),
	}
}

// pingUserHash is a ping's user_hash source, in the §5 order: subject (the host's own auth
// identity, captured at construction as pingEmitter.userKey) first, else raw (the report's
// r.UserKey, the metadata.user_id fallback). "" when neither names a person.
func pingUserHash(subject, raw string) string {
	if subject != "" {
		return subject
	}
	return raw
}

// pingStart is when the ping began. The report's TS is when it was recorded, after the response,
// and the library measures the entry gap from the START of a request or ping, as the provider
// measures the TTL (PingFacts.LastPing is "when the ping started"). A ping that streams for a
// while would otherwise shorten the gap. A report with no TS falls back to now.
func pingStart(r cgcomponents.KeepAliveReport) time.Time {
	at := time.Now()
	if r.TS > 0 {
		at = time.UnixMilli(r.TS)
	}
	return at.Add(-time.Duration(r.DurationMs * float64(time.Millisecond)))
}
