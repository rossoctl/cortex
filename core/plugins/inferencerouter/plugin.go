// Package inferencerouter is the inference-router plugin: it sends a coding agent's
// new sessions to the inference server chosen for that agent, and keeps every
// session on the server it started on.
//
// The agent needs no setting of its own for that beyond going through the proxy. A
// request addressed to a server's host is routed, and so is a routed agent's
// inference request addressed anywhere else — its provider, Anthropic, OpenCode Zen,
// Bob's gateway — which is captured: sent to the agent's server at the server URL's
// path prefix, then the server's path for its API format (see session.CapturePath), by how the path the agent named
// ends. Only a POST inference-parser read as inference is captured, since an agent's
// own tools can POST to an API whose path happens to end the same way.
//
// The choice is plugin config, changed by editing it and letting the proxy
// hot-reload. For a request, the order is: the session's sessions: entry, the
// session's pin, the agent's agents: entry, the key_routes: entry of the server whose
// key the request sent, that server, not routed. So a request that sends a server's
// key, from an agent with no agents: entry, is routed to that server. A request with
// no User-Agent is not routed by its key.
//
// Sessions are pinned in the process's durable store (storage.StoreConsumer) — on a
// local install a file under ~/.cortex — which neither a reload nor a restart loses,
// so changing an agent's server moves only the sessions it has not started yet. A process with no durable
// store pins in its process-scoped store (pctx.Shared), which a reload keeps and a
// restart empties.
//
// Place it last in the outbound chain, which is where agentop puts it. A redirect
// moves pctx.Host, so the plugins before it decide on the host the client asked for
// and any plugin after it would see the server's host instead. Nothing should follow
// it that keys on the host.
//
// A routed request is always redirected to its server's own scheme and host, even
// when it already names that host. pctx.Host is the request's Host header, the
// client's word, and on a TLS-bridged request the forward proxy dials the CONNECT
// authority, which need not be that host. A router that skipped the redirect because
// the Host header already named the server would hand the server's key to whatever
// the client CONNECTed to. With the redirect the listener dials RedirectTarget, the
// server, whatever the Host header or the CONNECT said.
//
// The server's key replaces the client's only when pctx.Redirected() reports that the
// redirect took effect. Under on_error: observe, Redirect returns nil and moves
// nothing, so a key set on the strength of that nil would go to the host the client
// named.
//
// A session is pinned by where the request that decides it went, not by the choice
// made for it: to the server when the request was redirected there; to "not routed"
// when it stayed where the client sent it, because the agent is not routed or
// because the router runs under on_error: observe; and not at all when the redirect
// failed or the request was refused for its model, so the session's next request
// decides again. A pin by choice would hold a session started under observe to a
// server it never used, and turning enforce on would then move it there
// mid-conversation, which is the switch the pin exists to prevent.
//
// The first request the router sees is not always a session's first. A session
// already running when routing is first configured, quiet while it was, has no pin,
// and neither has one whose pin lapsed. The session's history tells such a session
// from a new one: on a pin miss for a routed agent, the latest earlier inference
// request, not a side request, that agent sent in the session decides. One to a
// server's host keeps the session on that server. One the router would capture,
// recorded where the agent sent it, was made while the router was not routing the
// agent — before it was routed, or under observe — so the session ran unrouted and
// is not routed now: switching an agent onto a server must not move a conversation
// already running on its provider. Any other request is no evidence. Only a session
// with no evidence is new and goes to its agent's current server. Only a non-empty
// history is evidence: a view is empty for a session the store has recorded nothing
// of yet.
//
// With no pin and no history, a Claude Code inference request says itself whether
// the router is seeing its conversation begin. Its system prompt states the caller,
// and the main conversation carries its tool manifest: an opening turn has no
// assistant message yet and goes to the agent's current server, and a continuation
// has some, so the router did not see it begin — it started before routing was set
// up, or lost its pin to a restart of a process that keeps pins only in memory — and
// it is not routed and pinned so, rather than taken for new and moved
// mid-conversation. The one-shots Claude Code interleaves with a conversation carry
// no tools, and a subagent's requests are its own conversation's; neither says
// whether the session began, so neither decides: each leaves the session unpinned.
// A one-shot still goes to the agent's current server. It is no part of the
// conversation, so answering it there moves nothing, and a new session's first
// request can be one — Claude Code's title request reaches the router before the
// opening turn — which, left where Claude Code sent it, put a new session's title on
// the provider the agent was routed away from. A subagent's request is a
// conversation of its own, which may be running already — a /clear moves background
// subagents onto the new session id — so it stays where Claude Code sent it unless
// the router captured it. Only Claude Code is read this way, because no
// other agent states its role, and one that switches providers, as OpenCode does,
// sends earlier turns that went elsewhere. A session routed to a server keeps it by
// its pin and its history, so a restart that keeps neither sends such a conversation
// back to where Claude Code sends it. So does a move to a new session id — Claude
// Code's continued-in hand-off, or a background job forked from a conversation —
// which neither follows.
//
// A pin is its agent's. The session id is the listener's answer, and another
// agent's request can be filed under it — by process attribution, which files a
// command an agent runs under that agent's session and is on by default on a
// laptop; by the ActiveSession fallback with client affinity off; or by a header id
// two clients share. Such a request is decided as if the session were unpinned, from
// its own agent's history and choice, and leaves the pin alone. Honouring the pin for
// it would hand it the session's server and key.
//
// The listener's synthetic sessions are never pinned: the default bucket, and the
// pending:<agent> buckets an agent's calls collect in before its session is known.
// Each holds many conversations rather than one, so a pin would hold every later
// conversation filed there to the first one's server. Their requests follow the
// agent's current server, unpinned, as a request with no session does.
//
// The model is the agent's to choose and the server's to answer, and the router does
// not read a model list to judge it: a server serves aliases it does not list. A
// routed request goes with the model the agent asked for. When the server refuses
// that model, the refusal is recorded for
// an hour and the request is sent again, once, before the agent sees anything, with
// the server's substitute: its main model for a request with tools, its helper for one
// without, each the newest model on the server's list whose name contains the word
// configured for it (routerconfig.Resolve). While the refusal is recorded, requests
// for that model are sent with the substitute from the start. A session keeps the
// substitute it was given, so a conversation never changes model part-way when a
// refusal lapses or a newer model is listed. A request already sent with a
// substitute is never sent again: a refused substitute reaches the agent, and the
// session drops it, so its next request is decided again.
//
// A model the router sends to can have a smaller output limit or context window than
// the one the agent was built for. A refusal that states the limit — Bedrock's,
// Anthropic's and vLLM's wording, behind LiteLLM — is learned for the server and model,
// kept in the durable store for 30 days, and the request is fitted and sent again
// before the agent sees the refusal. Later requests are fitted before they are sent:
// the output field is lowered, never raised, nor to or below the body's
// thinking.budget_tokens; and once an Anthropic messages or OpenAI chat-completions
// request passes 85% of the window its oldest turns after the first user message are
// dropped to under 60%, with a note saying how many. A responses-format request only
// has its output field lowered, as does one with a single turn larger than the window. Only requests the router switched — to another host or another model — are fitted, and each kind of
// refusal is resent at most once per request.
package inferencerouter

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/plugins"
	"github.com/rossoctl/cortex/core/plugins/inferencerouter/routerconfig"
	"github.com/rossoctl/cortex/core/redact"
	"github.com/rossoctl/cortex/core/session"
	"github.com/rossoctl/cortex/core/storage"
)

// Name is the plugin's registered name.
const Name = "inference-router"

const (
	// pinPrefix namespaces the plugin's keys in the shared store.
	pinPrefix = Name + "/pin/"

	// pinTTL is how long a pin outlives a session's last request. It slides: every
	// request renews it, so only a session idle this long forgets its server.
	pinTTL = 30 * 24 * time.Hour

	// historyLimit is how many of a session's archived events wentToView reads, newest
	// first, before it stops looking: the archive is read from disk on the request
	// path.
	historyLimit = 2000

	// codeUnavailable maps to 503 in pipeline's code table. A session whose server
	// cannot be reached through the router is the server being unavailable to it,
	// not the client's mistake.
	codeUnavailable = "upstream.unreachable"
)

// The pin detail on every record that resolved a server.
const (
	pinNew      = "new"      // this request pinned the session
	pinExisting = "existing" // the session was already pinned
	pinNone     = "none"     // nothing was pinned: no session, a synthetic one, no store, a failed redirect, another agent's pin, a side request, or an unparsed request
	pinMoved    = "moved"    // a sessions: override moved the session with this request
)

// The turn detail on a not-routed record, where the request's own turn decided an
// unpinned Claude Code session.
const (
	turnContinuation = session.TurnContinuation
	turnAside        = session.TurnAside
)

// route is one configured server, ready to redirect to.
type route struct {
	endpoint routerconfig.Endpoint
	key      string
	// main and helper are the words naming the server's substitute models, resolved
	// against its model list when one is needed (see substitute).
	main, helper string
	// api, authHeader and headers are the server's api, auth_header and headers
	// fields (rules C1 to C3). headers is nil when the server has none.
	api        map[string]string
	authHeader string
	headers    http.Header
}

// target is the server's own scheme and host, where every request routed to it is
// redirected.
func (r route) target() *url.URL {
	return &url.URL{Scheme: r.endpoint.Scheme, Host: r.endpoint.Host}
}

// Router is the plugin. Built by Configure; the zero value routes nothing.
type Router struct {
	servers map[string]route    // by server name
	byHost  map[string][]string // every server's Endpoint.Key, to the sorted names of its servers
	agents  map[string]string   // agent name to server name
	// keyRoutes is the config's key_routes: map, the server whose key a request
	// sends to the server the request goes to.
	keyRoutes map[string]string
	// keys and keyHeaders are what keyOwner reads (see buildKeys).
	keys       []serverKey
	keyHeaders []string
	// sessions is the config's sessions: map, a session id to the server the user
	// moved it to ("" to stop routing it). It beats the pin and every unpinned rule.
	sessions map[string]string

	// store is the process's durable store (storage.StoreConsumer), where pins are
	// kept when there is one; nil keeps them in pctx.Shared.
	store storage.Store
	// history is the session archive (session.HistoryConsumer), nil in a process with
	// none.
	history session.History
	// now is the clock a stored pin's renewal is judged by.
	now func() time.Time

	// catalogs is each server's model list, as last fetched; client fetches them, the
	// models client when nil, and stopCatalogs ends the fetching Init started.
	catalogs     catalogs
	client       *http.Client
	stopCatalogs context.CancelFunc

	// noStore makes the "pins are off" warning once per instance rather than once
	// per request.
	noStore sync.Once
	// reasoningMu serializes a moved session's reasoning record: two of its requests
	// in flight read, change and save the same record.
	reasoningMu sync.Mutex
	// substitutesMu serializes a session's substitutes the same way: a renewal must
	// not save over one a concurrent request just kept.
	substitutesMu sync.Mutex
}

// New constructs an unconfigured plugin.
func New() *Router { return &Router{now: time.Now} }

// SetStore implements storage.StoreConsumer: the router keeps its pins in st, so a
// restart forgets none.
func (p *Router) SetStore(st storage.Store) { p.store = st }

// SetHistory implements session.HistoryConsumer: the router reads a session's archived
// events for where it went before this process, when the listener gives no table it can
// vouch for (see wentTo).
func (p *Router) SetHistory(h session.History) { p.history = h }

func init() {
	plugins.RegisterPlugin(Name, func() pipeline.Plugin { return New() })
}

func (p *Router) Name() string { return Name }

func (p *Router) Capabilities() pipeline.PluginCapabilities {
	return pipeline.PluginCapabilities{
		WritesDestination: true,
		WritesRequestBody: true, // SetRequestModel, and SetBody to drop another server's reasoning
		Requires:          []string{"inference-parser"},
		Description:       "Sends each agent's new sessions to its chosen server, wherever addressed.",
	}
}

// ConfigSchema implements pipeline.SchemaProvider. servers and agents are maps, which
// pipeline.SchemaOf renders as type "unknown".
func (p *Router) ConfigSchema() []pipeline.FieldSchema {
	return pipeline.SchemaOf(routerconfig.Config{})
}

// Configure decodes and validates the config, then builds the routing tables. A
// failed Configure leaves the previous tables in place; BuildWithDeps discards the
// instance anyway.
func (p *Router) Configure(raw json.RawMessage) error {
	c, err := routerconfig.Decode(raw)
	if err != nil {
		return fmt.Errorf("inference-router config: %w", err)
	}
	servers := make(map[string]route, len(c.Servers))
	byHost := make(map[string][]string, len(c.Servers)) // a host can have more than one server
	for name, s := range c.Servers {
		ep, err := routerconfig.ParseURL(s.URL)
		if err != nil { // Decode already accepted it; kept so a drift between the two fails here
			return fmt.Errorf("inference-router config: servers.%s.url: %w", name, err)
		}
		if ep.PlaintextRemote() {
			slog.Warn("inference-router: server is plain http on another machine, so every request routed to it "+
				"crosses the network decrypted, its key and prompt included; use https unless the network is trusted",
				"server", name, "url", (route{endpoint: ep}).target().String()) // not ep.URL(): a key pasted as a path segment stays out of the log
		}
		servers[name] = route{endpoint: ep, key: s.Key, main: s.Main, helper: s.Helper,
			api: s.API, authHeader: s.AuthHeader, headers: routerconfig.HeaderOf(s.Headers)}
		byHost[ep.Key()] = append(byHost[ep.Key()], name)
	}
	for _, names := range byHost {
		slices.Sort(names)
	}
	// p.agents is keyed by CANONICAL agent name, folded from whatever spelling the
	// config named: pipeline.CanonicalAgent maps retired spellings ("bob-shell",
	// "ibm-bob") to the name requests now report ("bob"), so a config written before a
	// rename keeps routing instead of silently matching nothing. pipeline.FoldAgentNames
	// is the one implementation of that fold, shared with agentop's own reads and
	// writes of the same agents: map so the two cannot disagree.
	keys, keyHeaders := buildKeys(c.Servers)
	p.servers, p.byHost, p.agents, p.sessions = servers, byHost, pipeline.FoldAgentNames(c.Agents), c.Sessions
	p.keyRoutes, p.keys, p.keyHeaders = c.KeyRoutes, keys, keyHeaders
	return nil
}

// OnRequest routes one request. See the package doc for what it decides and why.
func (p *Router) OnRequest(_ context.Context, pctx *pipeline.Context) pipeline.Action {
	cont := pipeline.Action{Type: pipeline.Continue}

	// A CONNECT or a transparent connection is dialed where the client chose,
	// whatever a plugin does. Pinning on one would pin a session on a request that
	// cannot be routed, so it is left before anything is decided.
	if !pctx.Redirectable() {
		pctx.Skip("not_redirectable")
		return cont
	}
	// keyOf is read one time, so the capture check and serverFor see the same headers.
	keyOf := p.keyOwner(pctx.Headers)
	agent := agentOf(pctx)
	// Every path on a server's host is handled — /v1/messages, count_tokens,
	// /v1/models — because they all belong to the server the session is on. A request
	// to any other host is captured when it is a routed agent's inference request,
	// and sent to the server's path for its API format.
	captured := ""
	names := p.byHost[routerconfig.Key(pctx.Host)] // the servers on the request's host
	addressed := ""                                // the server the request named, "" for none
	if len(names) == 1 {
		addressed = names[0]
	}
	if len(names) == 0 {
		path, ok := capture(pctx)
		// A sessions: override admits the capture too: the move is the user's
		// instruction, and it must reach a session whose agent is not routed and
		// holds no pin, which no other rule would route.
		if !ok || (p.choiceFor(agent, keyOf) == "" && !p.pinnedToServer(pctx) && !p.overrideRoutes(pctx)) {
			if ok {
				p.keepOwnReasoning(pctx, "", false, "")
			}
			pctx.Skip("not_an_inference_server")
			return cont
		}
		captured = path
	}

	name, pin := p.serverFor(pctx, captured != "", keyOf)
	if len(names) > 1 {
		// A shared host names no one server: the request named the chosen server if it is on the host.
		addressed = ""
		if slices.Contains(names, name) {
			addressed = name
		}
	}
	if name == "" {
		// Not routed: the request, its key included, goes where the client sent it.
		// An own ("") override that cannot take effect — the router is observing, so
		// nothing it does applies — moves no pin: the pin the move would replace
		// stands until enforce is back. This branch returns before any redirect, so
		// it reads the policy itself.
		if pin.state == pinMoved && pctx.Observing() {
			pin.forgo()
		} else {
			pin.settle("")
		}
		p.keepOwnReasoning(pctx, addressed, pin.moving(), pin.movedFrom(addressed))
		details := map[string]string{"pin": pin.state}
		if pin.turn != "" {
			details["turn"] = pin.turn
		}
		if keyOf != "" {
			details["key_of"] = keyOf
		}
		pctx.Record(pipeline.Invocation{Action: pipeline.ActionSkip, Reason: "not_routed", Details: details})
		return cont
	}
	// Built where each record is made, since a failed redirect changes the pin.
	details := func() map[string]string {
		d := map[string]string{"server": name, "pin": pin.state}
		if keyOf != "" {
			d["key_of"] = keyOf // a server name, never the key
		}
		return d
	}
	srv, ok := p.servers[name]
	if !ok {
		// Removed since the session was pinned, by agentop server remove or a hand edit.
		// Moving the conversation to whatever the agent uses now is the switch this
		// plugin exists to prevent.
		pctx.Record(pipeline.Invocation{Action: pipeline.ActionDeny, Reason: "pinned_server_removed", Details: details()})
		return pipeline.Deny(codeUnavailable, fmt.Sprintf(
			"this session is pinned to inference server %q, which is no longer configured; add it back, or start a new session", name))
	}

	// Redirected even when the Host header already names the server: the listener
	// dials the redirect target, and without one it dials what the client chose,
	// which on a bridged request is the CONNECT authority and not the Host header.
	// Read before the redirect, which rewrites pctx.Path to the server's path.
	thread := continuesThread(pctx.Path, pctx.Body)
	redirectErr := pctx.Redirect(srv.target())
	// Redirect returns nil under on_error: observe without moving anything. The
	// server's key must then stay off the request, which still goes where the client
	// sent it. Redirected is the signal that it moved, and it is this router's
	// redirect: a pipeline admits one WritesDestination plugin.
	redirected := redirectErr == nil && pctx.Redirected()
	var pl apiPlan
	var pathErr error
	if redirected {
		// The paths of the table and of the api map are absolute with no query, so
		// these are refused only by a drift between the checks and the pipeline's.
		switch pl = srv.plan(pctx.Path); pl.kind {
		case planPath:
			pathErr = pctx.SetRedirectPath(srv.wirePath(pl.path))
		case planTranslate:
			pathErr = pctx.Translate(pl.source, pl.target, srv.wirePath(pl.path))
		case planAsIs:
			if captured != "" {
				pathErr = pctx.SetRedirectPath(srv.wirePath(captured))
			} else if len(names) > 1 {
				// On a shared host the servers can have different paths: the longest one that
				// the request path starts with off, this server's on. A request that starts with
				// no prefix and stays on its host keeps its path, as on a host with one server.
				pre := sharedPrefix(p.servers, names, pctx.Path)
				if wp := srv.wirePath(strings.TrimPrefix(pctx.Path, pre)); wp != pctx.Path && (pre != "" || addressed != name) {
					pathErr = pctx.SetRedirectPath(wp)
				}
			} else if addressed != name {
				// Moved off the server its host names: that server's prefix off, this one's on.
				own := p.servers[addressed].endpoint.Path
				rest, ok := strings.CutPrefix(pctx.Path, own)
				if !ok || (rest != "" && rest[0] != '/') {
					rest = pctx.Path
				}
				if wp := srv.wirePath(rest); wp != pctx.Path {
					pathErr = pctx.SetRedirectPath(wp)
				}
			}
		}
	}
	err := cmp.Or(redirectErr, pathErr)
	outcome := redirectMoved
	switch {
	case err != nil:
		outcome = redirectFailed
	case !redirected:
		outcome = redirectStayed
	}
	// decideSettle says what the outcome does to the pin. Forgo comes before each
	// record, because forgo changes the pin state that details shows.
	settle := decideSettle(pin.state, outcome)
	if !settle {
		pin.forgo()
	}
	if err != nil {
		pctx.Record(pipeline.Invocation{Action: pipeline.ActionDeny, Reason: "redirect_failed", Details: details()})
		return pipeline.Deny(codeUnavailable, fmt.Sprintf("inference-router could not send this request to %q: %v", name, err))
	}
	if !redirected {
		if settle {
			pin.settle("")
		}
		pctx.Record(pipeline.Invocation{Action: pipeline.ActionObserve, Reason: "would_route", Details: details()})
		return cont
	}
	if pl.kind == planRefuse || pl.kind == planCountTokens {
		// The session is on this server; only this request is answered here.
		if settle {
			p.settle(pctx, &pin, name)
		}
		return refusePlan(pctx, srv, pl, details())
	}
	// Only Anthropic's own Messages API keeps a thread; a translation drops it.
	if thread && (srv.endpoint.Key() != anthropicAPIHost || pl.kind == planTranslate) {
		// A move settles on the full resend, which also drops the reasoning of the server
		// the session moves from.
		if settle && !pin.moving() {
			p.settle(pctx, &pin, name)
		}
		return refuseThread(pctx, name, details())
	}
	// The model is chosen only once the request has moved, so an observed router
	// changes nothing.
	p.chooseModel(pctx, name)
	// Before applyLimits, so limits are fitted to the body as sent.
	p.keepOwnReasoning(pctx, name, pin.moving(), pin.movedFrom(addressed))
	p.applyLimits(pctx, name, true)
	if settle {
		p.settle(pctx, &pin, name)
	}
	if addressed != name {
		dropProviderCredentials(pctx.Headers)
	}
	// Another server's key can be in that server's auth_header, which setAuth does not clear.
	// setAuth sets this server's own header again.
	for _, h := range p.keyHeaders {
		pctx.Headers.Del(h)
	}
	translatedTo := ""
	if pl.kind == planTranslate {
		translatedTo = pl.target
	}
	setAuth(pctx, srv, translatedTo)
	if len(srv.headers) > 0 {
		if err := pctx.SetUpstreamHeaders(srv.headers); err != nil {
			pctx.Record(pipeline.Invocation{Action: pipeline.ActionDeny, Reason: "redirect_failed", Details: details()})
			return pipeline.Deny(codeUnavailable, fmt.Sprintf("inference-router could not send this request to %q: %v", name, err))
		}
	}
	d := details()
	if captured != "" {
		d["captured"] = captured
	}
	pctx.Record(pipeline.Invocation{Action: pipeline.ActionModify, Reason: "routed", Details: d})
	return cont
}

func (p *Router) OnResponse(_ context.Context, _ *pipeline.Context) pipeline.Action {
	return pipeline.Action{Type: pipeline.Continue}
}

// pin is a session's pin: the agent whose session it is, and the server the session
// is on, "" for not routed. See pins for where it is kept.
type pin struct {
	agent  string
	server string
}

// belongsTo reports whether this pin is agent's. The stored spelling is folded
// through pipeline.CanonicalAgent, so a pin recorded under a retired agent name —
// "bob-shell", before that name converged into "bob" — still matches the requests it
// was pinning. Without the fold, a rename reads every existing pin as another
// agent's, unpins the session, and re-decides it mid-conversation: the exact
// mid-conversation switch the pin exists to prevent.
func (pn pin) belongsTo(agent string) bool {
	return pipeline.CanonicalAgent(pn.agent) == agent
}

// pinning is one request's session pin: how it was decided, and for a
// session's first request where to store the outcome once OnRequest knows it.
type pinning struct {
	state string // pinNew, pinExisting or pinNone
	store pins
	key   string
	agent string
	// turn is turnContinuation or turnAside when the request's own turn left an
	// unpinned session unrouted, "" otherwise.
	turn string
	// override is whether a sessions: entry decided the server, and from the
	// server the session's pin named before it, "" for none or not routed.
	override bool
	from     string
}

// moving reports whether this request is the one an override moves its session
// with: from another pin (pinMoved), or from none (pinNew).
func (pn pinning) moving() bool {
	return pn.state == pinMoved || pn.state == pinNew && pn.override
}

// movedFrom is where the session ran before this request moved it: its pin's
// server, or, unrouted, wherever its requests are addressed.
func (pn pinning) movedFrom(addressed string) string {
	if pn.from != "" {
		return pn.from
	}
	return addressed
}

// settle pins a session on its first request to where that request went: server
// when it was redirected there, "" when it stayed where the client sent it. A
// session already pinned keeps its pin, which serverFor renewed. saved is whether
// it saved a pin.
func (pn *pinning) settle(server string) (saved bool) {
	if pn.state == pinNew || pn.state == pinMoved {
		pn.store.save(pn.key, pin{agent: pn.agent, server: server})
		return true
	}
	return false
}

// settle settles pn on server, and renews the session's substitutes there with the
// pin it saves.
func (p *Router) settle(pctx *pipeline.Context, pn *pinning, server string) {
	if pn.settle(server) {
		p.renewSubstitutes(pctx, server)
	}
}

// forgo leaves a session unpinned after a first request that went nowhere, so its
// next request decides again. A session already pinned keeps its pin.
func (pn *pinning) forgo() {
	if pn.state == pinNew || pn.state == pinMoved {
		pn.state = pinNone
	}
}

// serverFor is the server the request's session uses, "" for not routed, and the
// session's pin. It reads the pin store and renews the pin. decideServer makes the
// decision.
func (p *Router) serverFor(pctx *pipeline.Context, captured bool, keyOf string) (string, pinning) {
	agent := agentOf(pctx)
	choice := p.choiceFor(agent, keyOf)
	unpinned := func() (string, string, bool) { return p.unpinned(pctx, agent, choice, captured) }
	var store pins
	if pctx.SessionID != "" && !synthetic(pctx.SessionID) {
		if store = p.pinsFor(pctx); store == nil {
			p.noStore.Do(func() {
				slog.Warn("inference-router: this binary wires no process store, so sessions are not pinned: " +
					"each request follows its agent's current server, and changing it moves running sessions")
			})
		}
	}
	if store == nil {
		server, pn, _ := decideServer(serverFacts{agent: agent, choice: choice}, unpinned)
		return server, pn
	}
	key := pinPrefix + pctx.SessionID
	over, overridden := p.overrideFor(pctx)
	had, pinned := store.load(key)
	server, pn, keep := decideServer(serverFacts{agent: agent, choice: choice, session: true,
		over: over, overridden: overridden, had: had, pinned: pinned}, unpinned)
	if keep {
		p.keepPin(pctx, store, key, had)
	}
	pn.store, pn.key, pn.agent = store, key, agent
	return server, pn
}

// keepPin renews the session's pin and, with it, its reasoning record and its
// substitutes on the pinned server, which must not expire under a pin its session
// keeps alive. settle renews them with a pin it saves.
func (p *Router) keepPin(pctx *pipeline.Context, store pins, key string, pn pin) {
	if store.keep(key, pn) {
		p.renewReasoning(pctx)
		p.renewSubstitutes(pctx, pn.server)
	}
}

// overrideFor is the sessions: entry for pctx's session, when one names it. A
// synthetic session is never overridden, whatever a hand-fed config says: its id
// holds many conversations, not one to move.
func (p *Router) overrideFor(pctx *pipeline.Context) (string, bool) {
	if pctx.SessionID == "" || synthetic(pctx.SessionID) {
		return "", false
	}
	over, ok := p.sessions[pctx.SessionID]
	return over, ok
}

// overrideRoutes reports whether a sessions: entry moves pctx's session to a
// server. An entry to "" stops routing the session, which no capture needs: the
// request is already going where the client sent it.
func (p *Router) overrideRoutes(pctx *pipeline.Context) bool {
	over, ok := p.overrideFor(pctx)
	return ok && over != ""
}

// pinnedToServer reports whether pctx's session holds its agent's pin to a server.
func (p *Router) pinnedToServer(pctx *pipeline.Context) bool {
	if pctx.SessionID == "" || synthetic(pctx.SessionID) {
		return false
	}
	store := p.pinsFor(pctx)
	if store == nil {
		return false
	}
	pn, ok := store.load(pinPrefix + pctx.SessionID)
	return ok && pn.belongsTo(agentOf(pctx)) && pn.server != ""
}

// unpinned is decideUnpinned for pctx: the server for a request in a session its
// agent holds no pin on, and whether the request decides the session's pin.
func (p *Router) unpinned(pctx *pipeline.Context, agent, choice string, captured bool) (server, turn string, decides bool) {
	return decideUnpinned(choice, pctx.Extensions.Inference, captured, func() (string, bool) {
		return p.wentTo(pctx, agent)
	})
}

// wentTo is the server the latest earlier inference request agent sent in the session
// went to, by wentToView's rule. ok is false when there is no such request. When the
// listener passed the store's InferenceHosts table and the store can vouch for it, the
// table answers: it holds the evidence of every event the store and the archive kept,
// trimmed and older ones too, and costs no archive read. Else wentToView scans the view
// and the archive.
func (p *Router) wentTo(pctx *pipeline.Context, agent string) (server string, ok bool) {
	if hosts, known := pctx.InferenceHosts(); known {
		return hosts.LastNamedServer(agent, p.hasServer, p.serverAt)
	}
	return p.wentToView(pctx.Session, agent)
}

// serverAt is the server on host by the current config, as serverOf maps a row's Host. known
// is true when the host has at least one server, and server is "" when it has more than one.
func (p *Router) serverAt(host string) (server string, known bool) {
	names := p.byHost[routerconfig.Key(host)]
	if len(names) == 1 {
		return names[0], true
	}
	return "", len(names) > 0
}

// hasServer reports whether name is a server of the current config.
func (p *Router) hasServer(name string) bool {
	_, ok := p.servers[name]
	return ok
}

// sharedPrefix is the longest endpoint path of the servers names that is a segment prefix of
// path, "" when none is.
func sharedPrefix(servers map[string]route, names []string, path string) string {
	best := ""
	for _, n := range names {
		own := servers[n].endpoint.Path
		rest, ok := strings.CutPrefix(path, own)
		if ok && (rest == "" || rest[0] == '/') && len(own) > len(best) {
			best = own
		}
	}
	return best
}

// wentToView is the server the latest earlier inference request agent sent in the
// session to a server's host went to; ok is false when there is no such request,
// which is what makes a session new. The session's events in memory are read first,
// then, where the process has a session archive, its archived events below the
// oldest one memory holds, up to historyLimit of them; an archive read that fails is
// no evidence.
//
// Only an outbound request row a parser read as inference counts, and only one that
// reached a server. A tunnel row, a count_tokens or a /v1/models request no parser
// claimed, a side request (see session.TurnOf), which decides nothing, and a denied request,
// which went nowhere, say nothing about where the conversation is; nor does a
// request to any other host, which the router never routes (see the package doc).
// Another agent's row says nothing about this agent's conversation, and following it
// would hand this request that agent's server and key. A row's Host is where the
// bytes went, the server's host for a routed request, because the listener records
// it after the redirect; RequestedHost, where the client asked to go, is not where
// the session is.
func (p *Router) wentToView(view *pipeline.SessionView, agent string) (server string, ok bool) {
	// The guard on SessionID does not prove a view: a hand-built Context can set the id alone.
	if view == nil {
		return "", false
	}
	events := view.Events
	for i := len(events) - 1; i >= 0; i-- {
		if server, ok := p.serverOf(&events[i], agent); ok {
			return server, true
		}
	}
	if p.history == nil {
		return "", false
	}
	var before uint64
	if len(events) > 0 {
		before = events[0].Seq
	}
	read := 0
	err := p.history.Earlier(view.ID, before, func(e *pipeline.SessionEvent) bool {
		read++
		server, ok = p.serverOf(e, agent)
		return !ok && read < historyLimit
	})
	if ok {
		return server, true
	}
	if err != nil {
		slog.Warn("inference-router: could not read the session's archived events; deciding it without them",
			"session", view.ID, "error", err)
	}
	return "", false
}

// serverOf is the server e shows agent's session on, by the rule wentToView gives; ok is
// false when e is no evidence.
func (p *Router) serverOf(e *pipeline.SessionEvent, agent string) (server string, ok bool) {
	if e.Direction != pipeline.Outbound || e.Phase != pipeline.SessionRequest || e.Inference == nil ||
		session.TurnOf(e.Inference) == turnAside || pipeline.AgentName(e.Client.Label()) != agent {
		return "", false
	}
	// The routed record names the server. Else the host names it, when one server has the
	// host. A host that several servers share names none, so the row is no evidence.
	if server = pipeline.RoutedServer(e.Invocations); server != "" && p.hasServer(server) {
		return server, true
	}
	if server, known := p.serverAt(e.Host); known {
		return server, server != ""
	}
	// A request the router captures from a routed agent is recorded under its
	// server's host. One recorded where the agent sent it was made while the router
	// was not routing the agent — before it was routed, or under observe — so the
	// session ran unrouted, and moving it now would switch a running conversation.
	if _, captured := session.CapturePath(e.HTTPMethod, e.HTTPPath); captured && e.RequestedHost == "" {
		return "", true
	}
	return "", false
}

// synthetic reports a session id the listener files traffic under when it knows no
// one conversation: the default bucket, or an agent's pending bucket. See the
// package doc for why those are never pinned.
func synthetic(id string) bool {
	return !session.IsConversation(id)
}

// agentOf is the request's agent as the session store and agentop name it, or ""
// when the request carried no User-Agent.
func agentOf(pctx *pipeline.Context) string {
	agent := pipeline.AgentName(pctx.ClientInfo().Label())
	if agent == pipeline.UnknownClientLabel {
		return ""
	}
	return agent
}

// dropProviderCredentials removes from h each header whose name has a credential word
// (redact.CredentialName). Authorization and X-Api-Key stay for setKey, which puts the
// server's key in whichever of them the agent used. The router calls it on a request it
// sends to a server the request did not name.
func dropProviderCredentials(h http.Header) {
	for name := range h {
		switch http.CanonicalHeaderKey(name) {
		case "Authorization", "X-Api-Key":
			continue
		}
		if redact.CredentialName(name) {
			h.Del(name)
		}
	}
}

// setKey puts key in the header the client authenticated with: X-Api-Key when it
// sent one, Authorization otherwise, both when it sent both. That keeps the header
// Claude Code uses whichever of ANTHROPIC_API_KEY or ANTHROPIC_AUTH_TOKEN set it up.
func setKey(pctx *pipeline.Context, key string) {
	if pctx.Headers == nil {
		pctx.Headers = http.Header{}
	}
	h := pctx.Headers
	apiKey := len(h.Values("X-Api-Key")) > 0
	if apiKey {
		h.Set("X-Api-Key", key)
	}
	if !apiKey || len(h.Values("Authorization")) > 0 {
		h.Set("Authorization", "Bearer "+key)
	}
}

var (
	_ pipeline.Plugin         = (*Router)(nil)
	_ pipeline.Configurable   = (*Router)(nil)
	_ pipeline.SchemaProvider = (*Router)(nil)
	_ pipeline.Resender       = (*Router)(nil)
	_ pipeline.Initializer    = (*Router)(nil)
	_ pipeline.Shutdowner     = (*Router)(nil)
	_ storage.StoreConsumer   = (*Router)(nil)
	_ session.HistoryConsumer = (*Router)(nil)
)
