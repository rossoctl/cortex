package forwardproxy

import (
	"context"
	"log/slog"
	"net"
	"net/http"

	"github.com/rossoctl/cortex/core/attribution"
	"github.com/rossoctl/cortex/core/pipeline"
)

// recordingSessionID turns the identity resolved at hydration into the bucket an
// event is recorded under. resolved is the listener's own answer, carried in a
// local so no plugin can rewrite it. It wins, and then the client is not resolved
// again. "" means hydration found no identity (or ran on a path that has none),
// and recording — unlike a plugin — must still file the event somewhere, so the
// client is resolved and attribution.RecordSession applies, in descending order
// of trustworthiness:
//
//  1. A session id the client put on the request (SessionIDHeaders). This is
//     the only source that can tell two concurrent agent sessions apart:
//     ActiveSession() is a single global "most recently updated" id, so with
//     two Claude Code windows open, whichever spoke last would swallow the
//     other's events.
//  2. ActiveSession(), which correlates an agent's outbound calls with the
//     inbound A2A turn that caused them — the in-cluster case, where the
//     agent is not the one holding the session id.
//  3. The default bucket, for traffic belonging to neither.
//
// clientHeaders must be the headers as RECEIVED (r.Header), not pctx.Headers.
// The two diverge: pctx.Headers starts as a clone of r.Header but the outbound
// pipeline has already run by the time events are recorded, so it holds the
// upstream-facing set including any plugin rewrite (staticinject writes a
// configurable target header, so this is reachable by configuration, not just
// in theory). A bucket key means "what the client claimed about its session", so
// a plugin rewriting a header for the gateway's benefit must not silently re-file
// telemetry — and it would fail invisibly, since "" means "fall back", never an
// error. Pass nil where there is no request to read (opaque tunnels); resolution
// then falls through to the two fallbacks below.
//
// Safe to call with s.Sessions == nil: ActiveSession() is skipped and the default
// bucket is returned, so a future caller that forgets the nil check on Sessions
// gets a usable answer rather than a panic.
func (s *Server) recordingSessionID(resolved string, clientHeaders http.Header, chain []attribution.Proc) string {
	if resolved != "" {
		return resolved
	}
	return s.attribute(clientHeaders, chain).RecordSession("", s.activeSession)
}

type callerCtxKey struct{}

// withCaller returns a copy of ctx that carries the Caller a binding admitted.
func withCaller(ctx context.Context, c *pipeline.Caller) context.Context {
	return context.WithValue(ctx, callerCtxKey{}, c)
}

// callerOf is the Caller the request's binding admitted, nil for a nil r or a
// request with no binding.
func callerOf(r *http.Request) *pipeline.Caller {
	if r == nil {
		return nil
	}
	c, _ := r.Context().Value(callerCtxKey{}).(*pipeline.Caller)
	return c
}

// callerSessionID is the listener's own answer to "which session is this request
// on", from the connection's binding. "" when the request has no binding — a
// transparently redirected connection has no request at all.
//
// The pre-pipeline refusal paths ask the same question: those never reach
// hydration, and a refusal filed under a header- or process-derived id defeats the
// point of deriving identity from the connection.
func callerSessionID(r *http.Request) string {
	if c := callerOf(r); c != nil {
		return c.SessionID
	}
	return ""
}

// admit runs the connection's binding on r, addressed to host, at an entry point.
// With no binding it returns r, true, or under RequireBinding answers 403 no_binding and
// returns nil, false. When the binding refuses, it has answered w,
// and admit returns nil, false. A Caller with no session is a broken binding: 500.
func (s *Server) admit(w http.ResponseWriter, r *http.Request, host string) (*http.Request, bool) {
	b, ok := pipeline.BindingFrom(r.Context())
	if !ok {
		if s.RequireBinding {
			refuse(w, r, pipeline.DenyStatus(http.StatusForbidden, "no_binding", "request has no connection binding"), nil)
			return nil, false
		}
		return r, true
	}
	c, ok := b.Admit(w, r, host)
	if !ok {
		return nil, false
	}
	if c.SessionID == "" {
		refuse(w, r, pipeline.DenyStatus(http.StatusInternalServerError, "binding_error", "binding returned no session"), nil)
		return nil, false
	}
	return r.WithContext(withCaller(r.Context(), &c)), true
}

// setCaller copies the admitted Caller onto pctx, and its subject, when it names
// one, onto pctx.Identity.
func setCaller(pctx *pipeline.Context, r *http.Request) {
	pctx.Caller = callerOf(r)
	if pctx.Caller != nil && pctx.Caller.Subject != "" {
		pctx.Identity = pipeline.SubjectIdentity(pctx.Caller.Subject)
	}
}

// requestHost is the host r is addressed to, without its port.
func requestHost(r *http.Request) string {
	if h := r.URL.Hostname(); h != "" {
		return h
	}
	if h, _, err := net.SplitHostPort(r.Host); err == nil {
		return h
	}
	return r.Host
}

// attributeForRecording resolves a request that never reached hydration — refused before the
// pipeline, or unreadable — pins its attribution on pctx so its rows carry the process, and
// returns the bucket they go in: the trusted sid, else the attribution's, else
// ActiveSession(), else default.
//
// A trusted sid SHORT-CIRCUITS, and pins attribution EMPTY rather than skipping the
// pin: SetAttribution is write-once and AttributedProc() is recorded straight into
// SessionEvent.Proc, so claiming the slot with nothing is what stops a VM's refusal
// row from being stamped with the host process that merely happens to own the
// control socket — the same reasoning hydrateSession's trusted branch gives, applied
// to the paths that never get there (#1569 review).
func (s *Server) attributeForRecording(pctx *pipeline.Context, trusted string, clientHeaders http.Header, chain []attribution.Proc, m *attribution.Memo) string {
	var at attribution.Attribution
	if trusted == "" {
		at = s.attribute(clientHeaders, chain)
	}
	pctx.SetAttribution(at.Proc, at.ClientProc, at.Header)
	pctx.SetNamedSession(namedSession(at))
	pctx.SetProject(s.projectFor(trusted, m, chain, at))
	sid := at.RecordSession(trusted, s.activeSession)
	pctx.SetParent(s.parentFor(trusted, m, chain, at, sid))
	return sid
}

// namedSession is the session id a session-id header named in at, "" when none did.
func namedSession(at attribution.Attribution) string {
	if at.Header == "" {
		return ""
	}
	return at.Session
}

// tunnelSessionID is recordingSessionID for a tunnel's own row. Under client affinity
// resolved is "" only for affinity's ambiguous answer or for no identity at all, and
// neither sends a tunnel row to default: a CONNECT rarely carries a User-Agent, so the
// ambiguous answer would file nearly every tunnel away from the request it carries.
// Those rows keep ActiveSession() at recording time, as without affinity.
// With the client's process known, an empty answer means a process of no agent, and the
// row goes to default like that process's requests.
func (s *Server) tunnelSessionID(resolved string, clientHeaders http.Header, chain []attribution.Proc) string {
	if s.ClientAffinity && resolved == "" && chain == nil {
		return attribution.FiledSession("", s.activeSession)
	}
	return s.recordingSessionID(resolved, clientHeaders, chain)
}

// hydrateSession resolves the plugin session for a request and, when there is one,
// sets pctx.Session and how it was resolved. It returns the id for the caller's
// local, which recording reads instead of pctx.
// trusted is the connection's own answer (callerSessionID), resolved by the
// caller — which also keeps the r.Header read at the CALL SITE rather than in
// here. The headers arrive as a parameter for the same reason trusted does:
// the caller resolves both once per request, so the pre-hydration refusal
// paths (attributeForRecording and its call sites) share the caller's values
// instead of re-deriving them. CodeQL note, so nobody re-litigates the
// placement: moving the r.Header read inside this function made CodeQL's
// diff-informed analysis report 28 pre-existing go/clear-text-logging and
// go/log-injection alerts in untouched plugins (sessionbudget, contextguru,
// inferencerouter) as new, every one sourced to the moved line. They are
// false positives — a header id passes validHeaderSessionID before anything
// logs it, and a session id is not a secret — and taking the read back out
// did NOT clear them; they need dismissing on the PR (#1569 review).
//
// The plugin session is attribution.PluginSession: recordingSessionID's order
// without the default-bucket fallback. It is "" when nothing names a session,
// and for a process of no agent.
//
// The missing fallback is the point. Recording must file an event somewhere, so
// "default" is the right last resort there. A plugin asking "which session is
// this?" must be able to hear "nothing known" — handing it ID "default" would
// silently satisfy sessionbudget's DefaultSessionFallback, an opt-in config, and
// start enforcing budgets against a shared bucket where today it deliberately
// skips (see its no_session_id path). Same precedence otherwise, so the two
// answers cannot diverge on any request that has an identity at all.
//
// TRUST — the decision this closes, recorded because it was previously deferred:
// the id may be client-asserted, and handing it to plugins means a client can
// name which session's state it is handed. Session is documented as an
// observability and correlation key rather than an authorization subject (see
// pipeline.Context.Session), and this resolution assumes that. IBAC is the plugin
// that tests the assumption, because it reads pctx.LastIntent() to judge an
// outbound call and can deny on it — so where header bucketing is enabled, a
// client naming another session's id can have its action judged against that
// session's recorded intent. Before this, that required winning an
// ActiveSession() race; naming a header is deterministic. Session ids are also
// enumerable through the unauthenticated session API.
//
// Accepted for the case this is built for: a laptop, where the user owns every
// session and the goal is telling their own concurrent sessions apart. NOT
// acceptable where session attribution is a trust boundary — a shared or
// standalone forward proxy, or any deployment running an authorization plugin on
// session state. Those must set session.id_headers to an empty list, which
// returns this to ActiveSession() only.
//
// The open alternative is to narrow what plugins receive for a client-asserted
// id — the ID, which is all that sessionbudget, contextguru and sparc key on, but
// not the recorded events, so no client can adopt another session's intent. Its
// cost is sparc's pctx.LastInference() correlation for header-identified sessions.
// Stated in full under "Decision recorded: client-asserted ids as plugin input"
// in #984, which is where to argue with it.
//
// With the client's process known (chain non-nil), a header claims the session for that
// process as well as for its agent, and a request with no header is filed by process first;
// client affinity and ActiveSession() answer only what it leaves open. See core/attribution.
func (s *Server) hydrateSession(pctx *pipeline.Context, trusted string, clientHeaders http.Header, chain []attribution.Proc, m *attribution.Memo) string {
	// The listener's own answer first, and it ends the search: a session
	// resolved from how the connection arrived is not something the client has
	// any say in, and letting a header or a process chain override it would
	// defeat the point of deriving identity from the connection (vmcontrol).
	// Hydration still happens — plugins get their pctx.Session view — but the
	// claims and affinity work below is skipped: a VM's traffic must not be
	// filed by a process it never ran as. A transparently redirected connection
	// has no request at all (r == nil), so there is nothing to claim either.
	//
	// Attribution is pinned EMPTY rather than left unset. SetAttribution is
	// write-once and AttributedProc() is recorded straight into
	// SessionEvent.Proc, so claiming the slot here is what stops a later
	// attributeForRecording from filling a VM's row in with a host process
	// that merely happens to own the control socket. The VM's identity is the
	// session id itself, which the connection already settled.
	var at attribution.Attribution
	if trusted == "" {
		at = s.attribute(clientHeaders, chain)
	}
	pctx.SetAttribution(at.Proc, at.ClientProc, at.Header)
	pctx.SetNamedSession(namedSession(at))
	pctx.SetProject(s.projectFor(trusted, m, chain, at))
	sid, source := at.PluginSession(trusted, s.activeSession)
	pctx.SetParent(s.parentFor(trusted, m, chain, at, sid))
	if sid != "" {
		var facts pipeline.SessionFacts
		pctx.Session, facts = s.sessionViewFor(sid)
		pctx.SetSessionFacts(facts)
		pctx.SessionID = sid
		pctx.SessionSource = source
		pctx.SessionHeader = at.Header
	}
	if trusted == "" && chain != nil && s.processesOn() {
		pctx.ChainSession = at.ChainSession
		if pctx.ChainSession != "" && sid != pctx.ChainSession && source == pipeline.SessionSourceHeader {
			if _, seen := s.chainOverrideLogged.LoadOrStore(at.Header, struct{}{}); !seen {
				slog.Info("forwardproxy: a process named a session other than its parent agent's; "+
					"policy keyed on the process chain uses the parent's", "header", at.Header)
			}
		}
	}
	return sid
}

// projectFor is the project label of the request's agent process: the chain entry whose
// Key is at.Proc, else the client itself. "" on the trusted path (a VM's request ran as no
// host process) and when process attribution or ProjectOf is off. The caller pins "" too, so
// no later call can write a label.
//
// The label is memoised on the connection: a keep-alive connection whose later request
// has a different at.Proc keeps the first request's label until the client reconnects.
func (s *Server) projectFor(trusted string, m *attribution.Memo, chain []attribution.Proc, at attribution.Attribution) string {
	if trusted != "" || s.ProjectOf == nil || !s.processesOn() || m == nil || len(chain) == 0 {
		return ""
	}
	pid := chain[0].PID
	for _, p := range chain {
		if at.Proc != "" && p.Key() == at.Proc {
			pid = p.PID
			break
		}
	}
	return m.Project(func() string { return s.ProjectOf(pid) })
}

// parentFor is the session that started the request's agent run, and that session's
// project: at.ChainSession, when it is not sid, and the project of the process that holds
// it. "", "" on the trusted path, without a chain, without process attribution, and when
// the chain session is sid itself (a tool on the parent session). The project is "" when
// ProjectOf is off, m is nil or no chain entry holds the chain session; the session still
// applies. The project is memoised on the connection, as projectFor's is.
func (s *Server) parentFor(trusted string, m *attribution.Memo, chain []attribution.Proc, at attribution.Attribution, sid string) (session, project string) {
	if trusted != "" || chain == nil || !s.processesOn() || at.ChainSession == "" || at.ChainSession == sid {
		return "", ""
	}
	if s.ProjectOf == nil || m == nil {
		return at.ChainSession, ""
	}
	for _, p := range chain {
		if p.Key() == at.ChainProc {
			return at.ChainSession, m.ParentProject(func() string { return s.ProjectOf(p.PID) })
		}
	}
	return at.ChainSession, ""
}

// activeSession is the store's ActiveSession(), "" without a store.
func (s *Server) activeSession() string {
	if s.Sessions == nil {
		return ""
	}
	return s.Sessions.ActiveSession()
}

// attribute is the attributor's answer for a request, or what an attributor with nothing
// configured gives — no session — when there is none (sessions off, or a test Server built
// without one).
func (s *Server) attribute(clientHeaders http.Header, chain []attribution.Proc) attribution.Attribution {
	a := s.attributor()
	if a == nil {
		return attribution.Attribution{Agent: attribution.AgentOf(clientHeaders)}
	}
	if !s.processesOn() {
		chain = nil
	}
	return a.Resolve(clientHeaders, chain)
}

// attributor is the Server's Attributor, built on first use from SessionIDHeaders and
// ClientAffinity — fields the caller sets after NewServer — and registered with the store,
// which tells it which sessions exist. nil without a store.
func (s *Server) attributor() *attribution.Attributor {
	if s.Sessions == nil {
		return nil
	}
	s.attributorOnce.Do(func() {
		s.attr = attribution.New(attribution.Config{
			SessionIDHeaders: s.SessionIDHeaders,
			ClientAffinity:   s.ClientAffinity,
		})
		s.Sessions.AddRecorder(s.attr)
	})
	return s.attr
}

// touch is attribution's Touch, a no-op without process attribution.
func (s *Server) touch(sid string, chain []attribution.Proc) {
	if a := s.attributor(); a != nil && chain != nil {
		a.Touch(sid, chain)
	}
}

// affinityClient names the coding agent behind a request for session attribution; see
// attribution.AgentOf.
func affinityClient(clientHeaders http.Header) string { return attribution.AgentOf(clientHeaders) }

// sessionViewFor returns the recorded view for sid and its facts, or an empty view carrying
// just the id, with both facts FactNone, when nothing has been recorded under it yet. The
// store's InferenceHosts table comes with the facts in both cases: with no entry it is the
// archive's, which is a session's history after a restart.
//
// Hydration runs BEFORE the request event is appended, so on a session's first
// request Store.View returns nil even though the id is known. Passing that nil
// through would tell every plugin "no session" on the first call of every
// session, and sessionbudget skips enforcement entirely on an empty id — so a
// client rotating session ids would never be metered. An empty Events slice is
// also the truthful answer: the session exists, and nothing has been recorded
// under it yet.
//
// Synthesizing rather than creating the bucket keeps this a read: hydration must
// not have the side effect of minting store entries for traffic that may still
// be rejected before anything is recorded.
func (s *Server) sessionViewFor(sid string) (*pipeline.SessionView, pipeline.SessionFacts) {
	none := pipeline.SessionFact{State: pipeline.FactNone}
	var v *pipeline.SessionView
	f := pipeline.SessionFacts{LastIntent: none, LastInference: none, LastMainTurn: none}
	if s.Sessions != nil {
		v, f = s.Sessions.ViewFacts(sid) // with no entry: both facts FactNone, and the archive's table
	}
	if v == nil {
		v = &pipeline.SessionView{ID: sid}
	}
	return v, f
}
