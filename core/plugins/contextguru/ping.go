package contextguru

import (
	"time"

	"github.com/rossoctl/accountant"
	events "github.com/rossoctl/accountant/events"
	cgcomponents "github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/pipeline"
)

// pingEmitter is the keep-alive emitter for the entry a finished request establishes. Each keeper
// Record carries its own emitter, so a ping knows the session, the agent and the upstream it is
// accounted to. It logs each ping, as logEmitter does, accounts for it through the accountant
// host (design §5.8), and — when the events export is on — emits it as an accountant.ping event
// (accountant#85).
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
		thread: accounting.ThreadOf(pctx).ID, markSeen: p.markThreadSeen}
}

// KeepAlivePing logs the ping, hands it to the accountant host, which refuses it, prices it,
// records its spend and keeps its facts for the thread's next request, and — when the events
// export is on — emits it as an accountant.ping event. KeepAliveReport is a context-guru type, so
// the conversion happens here: core/accounting and accountant/events see only accountant types.
func (e pingEmitter) KeepAlivePing(r cgcomponents.KeepAliveReport) {
	e.logEmitter.KeepAlivePing(r)
	if e.markSeen != nil {
		e.markSeen(r.Session, r.Thread, pingStart(r))
	}
	ping := pingFromReport(r, e.host, e.thread)
	if e.events != nil && e.session != "" {
		e.events.Ping(events.Ping{
			Ping:   ping,
			Window: accountant.PingWindowID(ping.ThreadID, ping.Window),
		})
	}
	if e.acct == nil || e.session == "" {
		return
	}
	e.acct.Ping(e.session, e.client, e.host, ping, accounting.PingInfo{
		Status:   r.Status,
		Manual:   r.Manual,
		Duration: time.Duration(r.DurationMs * float64(time.Millisecond)),
		// A ping with no answer has no usage, so the keeper's projection is its only cost.
		TimedOut:     r.TimedOut,
		ProjectedUSD: r.CostUSD,
	})
}

// pingFromReport maps a keeper report to the library's Ping (wiring W4.6), as the context-guru
// proxy's pingFromReport does. host is the upstream the ping went to: in Cortex the report's Route
// is the request PATH (keepalive.go's recordFor sets it so), so the upstream comes from the
// request instead. thread is the accountant thread (pingEmitter.thread), for the same kind of
// reason: r.Thread is the keeper's key. r.CostUSD is deliberately not carried: the host prices the
// ping with its own rates. Only a timed-out ping, which has no usage to price, hands r.CostUSD
// to the host, as PingInfo.ProjectedUSD (KeepAlivePing). CacheWrite1h is the part of CacheWrite billed at the one-hour rate, in
// both types. TTL is the TTL the ping asked: 1 hour when the body carried every cache marker at the
// 1-hour tier (r.OneHour; none since the old 1-hour-on-wait probe, context-guru v0.7.12), else not
// known (0), matching the proxy's pingFromReport (accrec/ping.go).
func pingFromReport(r cgcomponents.KeepAliveReport, host, thread string) accountant.Ping {
	return accountant.Ping{
		Session: r.Session, ThreadID: thread, Model: r.Model, Host: host,
		Usage: accountant.CallUsage{Usage: accountant.Usage{Input: int(r.FreshInput), CacheRead: int(r.CacheRead),
			CacheWrite: int(r.CacheWrite), CacheWrite1h: int(r.CacheWrite1h)}, Output: int(r.Output)},
		At: pingStart(r), Window: r.Window, TTL: oneHourIf(r.OneHour),
	}
}

// oneHourIf is time.Hour when on, else 0 (not known), as the proxy's oneHourIf does
// (accrec/ping.go).
func oneHourIf(on bool) time.Duration {
	if on {
		return time.Hour
	}
	return 0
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
