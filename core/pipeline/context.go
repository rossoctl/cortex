package pipeline

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/cortex/core/capabilities"
	"github.com/rossoctl/cortex/core/intent"
	"github.com/rossoctl/cortex/core/internal/headerlist"
	"github.com/rossoctl/cortex/core/model"
)

// Identity carries the subject identity established by whichever auth
// plugin ran — jwt-validation, SAML, mTLS, custom. Populated by the
// auth plugin via pctx.Identity = <adapter>. Listener reads via these
// methods — not via concrete-type assertion — so plugins can contribute
// any identity shape without the framework caring.
//
// Returning empty-string / nil from any method is valid (e.g., a
// SPIFFE-SVID authenticator may have no "ClientID" concept). Consumers
// that need plugin-specific fields type-assert to a richer interface
// or to the plugin's known concrete type.
type Identity interface {
	Subject() string  // stable subject ID (sub claim / SPIFFE ID / email)
	ClientID() string // registering-client ID, if applicable
	Scopes() []string // granted scopes / roles
}

// SharedStore is a process-scoped key→value store with TTL, injected by the
// listener so plugins can share state across the inbound→outbound request
// boundary (e.g. credential placeholders). Implemented by core/memstore.Store.
type SharedStore interface {
	Put(key string, val any, ttl time.Duration)
	Get(key string) (any, bool)
	Delete(key string)
}

// Context is the shared state passed through the plugin pipeline.
// Plugins read and mutate fields directly — there is no separate mutation API.
type Context struct {
	Direction Direction
	Method    string
	// Scheme is the URL scheme of the request, typically "http" or
	// "https" — future transports ("ws" / "wss" / gRPC-specific
	// schemes) pass through unchanged as free-form strings. Populated
	// by the listener at pctx construction from the transport-native
	// field: the :scheme pseudo-header in ext_proc,
	// r.URL.Scheme in the forward and reverse proxies.
	//
	// Empty when the listener can't determine scheme (legacy test
	// fixtures, an unrecognized transport, etc.). Plugins that need a
	// concrete scheme should pick a default explicitly — treating ""
	// as "assume http" would silently mask missing listener plumbing.
	Scheme string
	Host   string

	// Path is the URL path of the request, never including a query
	// string: the proxy listeners populate it from r.URL.Path, and
	// ext_proc runs the raw request target through the same
	// URL parser (httpx.PathOnly → url.ParseRequestURI), so the value
	// is identical across listener modes — modulo unparseable targets,
	// which net/http rejects with 400 before any pipeline runs and the
	// Envoy-fed listeners keep query-stripped but otherwise raw.
	// Plugins may match, log, or feed Path into policy without
	// stripping a query themselves.
	Path string

	Headers http.Header
	Body    []byte // nil unless at least one plugin declares BodyAccess: true

	// UpgradeStripped names the protocol the client asked to switch to —
	// "websocket" in every case seen so far — on a request whose Upgrade header
	// the forward proxy then removed. Empty on every other request, which is
	// almost all of them: a WebSocket the proxy FORWARDS (#1488) carries no
	// marker, because nothing was stripped.
	//
	// Set by the listener, not a plugin, and purely diagnostic: nothing reads it
	// to change behaviour. It exists because the stripping is CORRECT and its
	// consequence was baffling. RFC 9110 makes Upgrade hop-by-hop, so a proxy
	// must not forward it on an ordinary request; but a stripped upgrade request
	// reaches the origin as a bare GET, and an origin whose endpoint takes a POST
	// or an upgrade and nothing else answers 405. Codex did exactly this against
	// chatgpt.com, retried about five times
	// over roughly six seconds, falls back to HTTPS and works — leaving the user
	// looking at `405 Method Not Allowed` in their agent's output with every
	// reason to think Cortex broke, and an event saying only `backend_error/405`
	// with nothing connecting the two. (Codex no longer reaches that 405 by default:
	// the forward proxy carries a Responses API WebSocket and parses its turns, or
	// answers it 426 itself, which Codex reads as "use HTTPS" at once — see
	// listener.responses_websockets. A declined one keeps the marker, since its
	// upgrade was not forwarded either; a carried one clears it as soon as the origin
	// answers the forwarded upgrade, refusal or not, and a dial that failed keeps it.
	// Every other WebSocket, and a Responses one under forward, is forwarded, and
	// those rows carry no marker.)
	//
	// Recorded on the REQUEST row, where the fact is true, and paired with the
	// response row's status by RequestID — the same split Tunnel/TunnelReason use.
	// Independent of what came back on purpose: that an upgrade was stripped is
	// true whether the origin answered 405, 200 or nothing at all, and a marker
	// that only appeared alongside a failure would be useless for the case where
	// an origin quietly serves the un-upgraded request instead.
	UpgradeStripped string

	// DialedAddr is the address the listener dialed for this request, "ip:port",
	// set when the egress guard is enabled — the resolved address the guard
	// checked, which may differ from Host whenever the destination was named.
	// Read by the recorder onto SessionEvent.DialAddr; moca's egress conformance
	// pins it as the audit trail against DNS rebinding. Listener-set: a plugin
	// has no way to write it, for the same reason it has no way to write Host
	// after the dial.
	DialedAddr string

	// StartedAt is the wall-clock time this context was constructed by the
	// listener at the start of a request. Used on the response path to
	// compute SessionEvent.Duration without walking the event history.
	StartedAt time.Time

	// ResponseHeadersAt is the wall-clock time the upstream's response HEADERS
	// arrived — when client.Do returned (both proxy listeners) or Envoy delivered
	// the response-headers callback (extproc). Set by the listener, once, on the
	// arm that actually got a response; left zero on a failed exchange, so
	// SessionEvent.Ttfb stays absent rather than reporting a figure for a call
	// that never answered (#1251). Together with StartedAt it decomposes a
	// response's Duration: ttfb is how long the origin took to answer, and the
	// remainder is the body — for a streamed completion, how long it took to
	// finish streaming. Duration alone cannot tell a slow-to-answer origin from
	// a slow-to-finish stream, which is the distinction an operator sorting by
	// duration is usually asking the timeline for.
	ResponseHeadersAt time.Time

	// UpstreamSentAt is the wall-clock time the listener handed the request to
	// the upstream: just before the first client.Do (forward proxy, hop path
	// included), just before the reverse proxy's ServeHTTP, or when ext_proc
	// answered the last request-phase message and Envoy forwarded. Set by the
	// listener, once, at the FIRST send: a resend (forward proxy resendIfAsked)
	// comes after an upstream round trip, and counting from it would bill the
	// origin's time to the proxy. StartedAt → UpstreamSentAt is the time the
	// proxy's own request-side work added (SessionEvent.Added). Zero when the
	// request never left (a denial, a refused destination).
	UpstreamSentAt time.Time

	// FirstTokenAt is the wall-clock time the FIRST streamed content delta of the
	// response arrived — the first per-frame OnResponseFrame dispatch a plugin folds,
	// as opposed to ResponseHeadersAt's response-headers arrival. Set once, by
	// MarkFirstToken (first write wins), on the response path; left zero on a
	// non-streamed response (a buffered JSON reply is delivered as one terminal
	// frame, so there is no "first delta" before the end) and on a failed exchange.
	//
	// It is the one timing point pipeline.Context did not already carry: StartedAt
	// (t0), UpstreamSentAt (forward) and ResponseHeadersAt (first response byte) are
	// listener-set, but "first content delta" is recognized inside the response
	// parser, not the listener — so inference-parser's OnResponseFrame marks it on
	// its first non-terminal frame. With UpstreamSentAt it gives the accountant/events
	// §6.4 time.first_token_ms (forward to the first content delta, stream only); see
	// MarkFirstToken for why a plugin, not the listener, sets it.
	//
	// Exported so a §6.4 emit site can read it, like its sibling timing fields, but
	// written only through MarkFirstToken so the first frame wins and the many later
	// frames of the same stream cannot push it forward.
	FirstTokenAt time.Time

	// requestID backs RequestID(), which generates it on first use. See
	// requestid.go for why it is lazy rather than a constructor argument.
	requestID string

	// resendReasons are the reasons Resenders named, in order, for each resend this
	// request has had. See MarkResend.
	resendReasons []string
	// resendable is set by a listener that asks the Resenders after a refused answer. See
	// SetResendable.
	resendable bool

	// client and clientParsed memoize ClientInfo's answer.
	//
	// A separate flag rather than a nil check on client, because nil IS a valid
	// answer — a request with no User-Agent — and a nil-guard memo would re-parse
	// on every call for precisely those requests. Each turn calls this at least
	// twice, once per session event, on the request path.
	//
	// Unexported so this stays ONE resolution with one owner. A plugin that could
	// write it could re-file another program's spend under a name of its choosing,
	// and a listener that could write it would be a second source of a truth the
	// context already holds in Headers.
	//
	// WHEN the memo is filled is part of the guarantee rather than an implementation
	// detail: see ResolveClient, which listeners call at construction so the answer
	// predates every plugin.
	client       *EventClient
	clientParsed bool

	// subagent, parentSubagent and subagentParsed memoize Subagent's and
	// ParentSubagent's answers, on the same terms as client and clientParsed above: a
	// flag because "" is a valid answer, unexported so the one resolution has one
	// owner, and filled by ResolveClient before any plugin runs. ONE flag for both, so
	// the two are always read from the same headers and neither can be pinned without
	// the other.
	subagent       string
	parentSubagent string
	subagentParsed bool
	// bobChild is true when subagent came from Bob's X-Task-Id, not Claude Code's header.
	bobChild bool

	// noRecord and noRecordParsed memoize NoRecord's answer, on the same terms as client
	// and clientParsed: filled by ResolveClient before any plugin runs.
	noRecord       bool
	noRecordParsed bool
	// recordHeaderSeen is true when the client sent model.RecordHeader with any value, so a
	// listener that forwards by explicit mutation (ext_proc) knows to remove it.
	recordHeaderSeen bool

	// attributedProc, namingHeader and attributed hold SetAttribution's pin.
	attributedProc string
	clientProc     string
	namingHeader   string
	attributed     bool
	// namedSession and namedSet hold SetNamedSession's pin.
	namedSession string
	namedSet     bool

	// project and projectSet hold SetProject's pin.
	project    string
	projectSet bool

	// parentSession, parentProject and parentSet hold SetParent's pin.
	parentSession string
	parentProject string
	parentSet     bool

	Agent    *AgentIdentity
	Identity Identity // nil before an auth plugin runs
	Caller   *Caller  // nil for a request with no connection binding

	// Session is the session this request belongs to, and the identity a plugin
	// should key any per-session state on (Redis counters, engine state,
	// correlation). Read-only; see SessionView.
	//
	// Three things a plugin must know about it:
	//
	//   - It may be nil, and nil means "no session identity is known" — not
	//     "sessions are off". A plugin that needs one must decide what to do
	//     without it rather than assume a fallback bucket; being handed a shared
	//     bucket instead would silently pool unrelated traffic under one key.
	//   - Events may be empty while ID is set. A session's first request is
	//     hydrated before its first event is recorded, so an empty view means
	//     "this session, nothing recorded yet". Key on the ID regardless (read
	//     SessionID); treating an empty view as absent skips the first request of
	//     every session.
	//   - ID may be CLIENT-ASSERTED. Listeners resolve it from a client-supplied
	//     header where one is configured (see session.IDFromHeaders), falling
	//     back to the most recently active session and then, for recording only,
	//     a shared default bucket. It is validated but not authenticated, so it
	//     is an observability and correlation key, not an authorization subject.
	Session *SessionView

	// SessionID is Session.ID: the id of the session handed to plugins. It is
	// empty when there is no Session. A listener that sets Session must also set
	// SessionID. Pipeline.Run fills it from Session when it is empty. A plugin
	// that keys state on the session and reads no events reads this field,
	// because it needs no nil check. The same rules as Session.ID apply to it.
	SessionID string

	// SessionSource says how the listener resolved Session, so a plugin that
	// keys security state on it can tell a session the request named from one
	// the listener guessed. Empty when the listener does not record it; treat
	// that as a guess. SessionHeader is the header that named the session when
	// SessionSource is SessionSourceHeader.
	SessionSource SessionSource
	SessionHeader string

	// facts are the store's facts for Session, set by SetSessionFacts. factsSet tells
	// LastIntent and LastInference to return them instead of reading Session.
	facts    SessionFacts
	factsSet bool

	// ChainSession is the session a process above the sender in its process
	// chain named, when the listener can see the chain: the session of the
	// agent that started the sender. It can differ from Session, which follows
	// a session the sender named itself. A plugin keying security state on the
	// session should prefer it, so a child process cannot name a fresh session
	// to leave its parent's.
	ChainSession string

	// OutboundSessionID pins the session bucket the outbound REQUEST event was
	// recorded under, so the paired RESPONSE event lands in the same session.
	// recordOutboundResponseEvent reuses it instead of re-resolving
	// Store.ActiveSession() at response time: ActiveSession() returns the global
	// "most-recently-updated session", which interleaving traffic (e.g. a health
	// probe bucketed under "default") can flip between a streaming request and
	// its response, mis-filing the response into the wrong session. Empty when
	// no request event was recorded (skip_hosts, sessions disabled), in which
	// case the response recorder falls back to ActiveSession().
	//
	// Listeners MUST assign this only after the request pipeline has run, and
	// must not read it back as the source of truth for recording. It is
	// exported, so a plugin can write it; the listener's own resolution is held
	// in a local for exactly that reason, and assigning last means a plugin
	// write is overwritten rather than able to silently re-file this request and
	// its response into a session of the plugin's choosing. Plugins wanting to
	// influence attribution should say so through their own invocation records,
	// where it is visible.
	OutboundSessionID string

	// TLS is the connection state of the inbound TLS handshake when
	// the request arrived over TLS, nil otherwise. Populated by the
	// reverse-proxy listener; nil for plaintext callers (UI, curl,
	// healthchecks), outbound contexts, and any path that doesn't go
	// through the proxy-sidecar reverse-proxy (envoy-sidecar mode
	// terminates TLS in Envoy and never populates this field).
	//
	// Plugins that want per-caller policy use the convenience method
	// PeerCertificate() to get the leaf cert and core/tlsconfig.PeerSPIFFEID
	// to extract the URI SAN. Listeners use it to populate
	// SessionEvent.TLS for the observability surface.
	TLS *tls.ConnectionState

	// Shared is the process-scoped store the listener injects. May be nil
	// when no store is wired; plugins that require it must fail closed.
	Shared SharedStore

	// RequestBytes is how many request-body bytes the listener observed on the
	// wire, the request-side twin of ResponseBytes. The forward proxy wraps the
	// body as it enters the outbound pipeline (see bodycount), so the figure is
	// the client's own bytes, not a plugin's rewrite. Zero means the listener
	// counted nothing, not that the body was empty. Read at the end of the
	// request, through Record, by the audit binding (#2089). Plugins do not
	// write to it.
	RequestBytes int64

	// Response-phase fields (populated by listener before RunResponse).
	// ResponseBody may be nil even during response phase if no plugin declared BodyAccess.
	StatusCode      int
	ResponseHeaders http.Header
	ResponseBody    []byte

	// ResponseBytes is how many response-body bytes the listener observed on the
	// wire, summed across every chunk. SessionEvent.BytesDown is recorded from it,
	// and it is authoritative over len(ResponseBody) — which is a BUFFER, not a
	// tally, and is wrong on three separate paths: extproc REPLACES it per chunk
	// on the SSE arm (so it holds only the trailing chunk), extproc truncates it
	// at the listener's cap, and neither proxy's streaming relay fills it at all.
	// Reading the buffer's length at a record site would report a confident wrong
	// number on exactly the streamed inference traffic the count is wanted for.
	//
	// ON THE WIRE is the part that makes the three listeners agree, and it is not
	// the obvious reading: the proxies' SSE arms handle sseframe PAYLOADS, with
	// the `data: ` prefixes and blank-line separators already stripped, while
	// extproc counts the raw chunks Envoy hands it. Counting what each arm has in
	// hand put the two 32 bytes apart on a four-event fixture. So the proxies
	// count at one choke point per listener (see listener/internal/bodycount) and
	// extproc sums its chunks, and all three report the body the destination sent.
	//
	// Zero means the listener counted nothing — no plugin asked for the body, so
	// it was relayed without passing through a counted path — and NOT that the
	// body was empty. Consumers render that as unknown rather than as 0 B; see
	// SessionEvent.BytesDown.
	//
	// Another goroutine reads it while the body streams: the Timeline's live
	// token estimate (#1861) reads forwardproxy's count through
	// session.Store.StreamBytes, with atomic.LoadInt64. So every write must be
	// atomic (atomic.AddInt64 or atomic.StoreInt64). Extproc's write is still
	// plain, and is safe only because no live stream is tracked for it. Plugins
	// do not write to it.
	ResponseBytes int64

	// ResponseCapture is the response body as the listener read it off the wire, for the
	// session archive's lossless capture (#1494): up to MaxResponseCapture bytes, set by the
	// listener and read when the response row is recorded. Plugins do not use it.
	ResponseCapture *ResponseCapture

	Extensions Extensions

	// responseDelivered says the response has already reached the client, so a refusal
	// recorded after it cannot be in effect; rejectedAfterDelivery remembers that the
	// rejection on record is one of those. See MarkResponseDelivered.
	responseDelivered     bool
	rejectedAfterDelivery bool
	// clientGone says the client hung up before the upstream finished the response. See MarkClientGone.
	clientGone bool

	// currentPlugin, currentPhase, and currentPolicy are framework-owned
	// fields set by Pipeline.Run / RunResponse around each plugin
	// dispatch. They feed the Record / Allow / Skip / Observe / Modify /
	// DenyAndRecord helper methods so plugin code doesn't have to repeat
	// its own Name(), the phase it's in, or the direction on every
	// Invocation literal. currentPolicy is consulted by SetBody /
	// SetResponseBody to suppress mutation propagation when the current
	// plugin runs under ErrorPolicyObserve. Unexported so plugins can
	// only set them indirectly (via the framework).
	currentPlugin string
	currentPhase  InvocationPhase
	currentPolicy ErrorPolicy

	// currentMayRedirect is true while Pipeline.Run dispatches OnRequest into a plugin
	// that declares WritesDestination — the one dispatch Redirect is accepted from.
	currentMayRedirect bool

	// currentMayWriteRequestBody is true while Pipeline.Run dispatches OnRequest into a
	// plugin that declares WritesRequestBody — the one dispatch SetRequestModel is
	// accepted from. SetBody does not consult it; see SetBody.
	currentMayWriteRequestBody bool

	// redirectable is set by a listener that builds the upstream request from this
	// context itself, so a redirect can take effect. See MarkRedirectable.
	redirectable bool

	// redirected says a Redirect took effect; requestedHost is the Host the client
	// named, remembered by the first one. See Redirect and RequestedHost.
	redirected    bool
	requestedHost string

	// redirectScheme and redirectHost are the target the last accepted Redirect
	// validated. Redirect also writes them to Scheme and Host, but those are exported
	// and any later plugin may overwrite them, so the listener applies these instead.
	// See RedirectTarget.
	redirectScheme string
	redirectHost   string
	// redirectPath is the path SetRedirectPath set, "" to keep the client's.
	redirectPath string
	// translateSource, translateTarget and translatePath are what Translate set;
	// translateTarget is "" when no Translate was accepted.
	translateSource, translateTarget, translatePath string
	// upstreamHeaders is the clone SetUpstreamHeaders kept. See UpstreamHeaders.
	upstreamHeaders http.Header

	// bodyMutated / responseBodyMutated flag that some plugin's
	// SetBody / SetResponseBody took effect on this context. Listeners read
	// the flag via BodyMutated() / ResponseBodyMutated() after Run /
	// RunResponse to decide whether to emit a body mutation on the wire.
	// Direction-wide, not per writer: a writer reads its own call's result.
	//
	// Flags (not byte-comparison) because a mutator that rewrites to
	// byte-identical content still wants the Invocation recorded —
	// "tried to redact, nothing matched" is valid telemetry.
	bodyMutated         bool
	responseBodyMutated bool

	// requestMutation and responseMutation are the framework's account of the body
	// writes that took effect, one per direction: the bytes before the first of them,
	// and every writer since, in chain order. emitBodyMutation keeps them and
	// publishes each under the body-mutation key; see bodyMutationEvent.
	requestMutation  *bodyMutationEvent
	responseMutation *bodyMutationEvent

	// dispatched lists the pipeline indices whose OnRequest was actually
	// invoked (including the plugin that denied, if any). Populated by
	// Pipeline.Run before each plugin's OnRequest call; consumed by
	// Pipeline.RunFinish to dispatch OnFinish in LIFO to exactly the set
	// of plugins that "reserved" per-request state.
	//
	// Indices (not plugin pointers) because the pipeline slice is the
	// authoritative owner of plugin identity; pctx avoids holding a back
	// reference so a pctx is safe to pass across pipelines in tests.
	dispatched []int

	// pinned is the *Pipeline this request's Run dispatched on, set by
	// Holder.Run. Every later phase on the same pctx (RunResponse,
	// RunResponseFrame, RunFinish, Resend) runs against it rather than
	// whatever the Holder currently holds: a reload can Store a new
	// pipeline while a request is open (CONNECT tunnels and SSE streams
	// stay open for minutes), and pctx.dispatched holds indexes into the
	// OLD pipeline's plugin slice — indexing the new one with them panics
	// when the new chain is shorter and otherwise runs hooks on plugins
	// that never saw OnRequest. Set by Holder.Run and Holder.Pin, which also
	// hold the pipeline until RunFinish so a reload does not Stop it under
	// the request.
	pinned *Pipeline

	// outcome is populated exactly once by Pipeline.RunFinish immediately
	// before dispatching OnFinish on the first plugin. Nil during OnRequest
	// and OnResponse. Read via Outcome() so the "nil outside OnFinish"
	// invariant is enforced at the call site rather than via a documented
	// zero-value contract.
	outcome *Outcome

	// failure is the explicit failure the listener last reported for this exchange, when it
	// recorded the response row. Nil when the listener reported none. Set by SetFailure, read by
	// Failure.
	failure *EventError

	// inFinish is true while RunFinish is dispatching OnFinish on one
	// of the Finisher plugins. Read by Record / SetBody / SetResponseBody
	// to enforce the "SessionEvent is frozen during OnFinish" contract
	// chosen for the finish hook: plugins that accidentally call
	// Record / SetBody during cleanup hit a WARN log + no-op rather
	// than silently mutating a SessionEvent that has already been
	// published or a response that is already on the wire.
	inFinish bool

	// rejectingPlugin is populated by Pipeline.Run / RunResponse when
	// a plugin returns Action{Type: Reject} under the enforce policy.
	// It is the framework-authoritative source of "which plugin denied
	// this request," freeing OutcomeFromContext from having to walk
	// Invocations (and freeing plugin authors from the obligation to
	// pair Reject with a pctx.Record call). Stays empty on shadow
	// denials (policy == observe) and on allow paths.
	rejectingPlugin string

	// finished is set at RunFinish entry to prevent accidental double
	// dispatch from a buggy listener (two defers registered, a
	// refactor that routes the finish call through two paths). Second
	// call hits a WARN log and early-returns rather than
	// double-releasing every Finisher's state.
	finished bool

	// clientBody is the request body before the first plugin, kept by Pipeline.Run only when
	// the pipeline has an accountant. See ClientBody.
	clientBody []byte
	// clientView maps the client body to the body the accountant reads as the client's. See
	// SetClientView.
	clientView func(client []byte) []byte
	// billed maps the forwarded body to the body the provider bills. See SetBilledBody.
	billed func(forwarded []byte) (billed []byte, unplaced bool)
	// opsMu guards reportedOps and opsSealed: an engine's model calls report from goroutines
	// of their own (OpReporter), beside the request goroutine.
	opsMu sync.Mutex
	// reportedOps are the context operations plugins reported, in call order. See ReportOps.
	reportedOps []accountant.Operation
	// opsSealed is set by Run right before RequestEnd reads the ops. An op reported after it
	// goes to lateOps, or is dropped and counted (lateOpsDropped) when lateOps is nil.
	opsSealed bool
	// lateOps is the accountant's handler for ops reported after the seal (LateOpsAccountant),
	// set with opsSealed under opsMu. Nil when the accountant has none.
	lateOps func([]accountant.Operation) int
	// accountingThread, accountingParent and accountingThreadSet hold SetAccountingThread's
	// choice of thread.
	accountingThread    string
	accountingParent    string
	accountingThreadSet bool
	// threadInherits holds SetThreadInherits's verdict: this request's thread was brand new to
	// the tracker and inherited another thread's content.
	threadInherits bool
	// clientCompaction holds SetClientCompaction's verdict: "" or an accountant.CompactionTrigger.
	clientCompaction accountant.CompactionTrigger
	// billingOverride and billingOverrideSet hold SetBillingOverride's pin.
	billingOverride    accountant.BillingMode
	billingOverrideSet bool
	// billing and billingSet hold BillingSnapshot's answer, captured once by the FIRST
	// Pipeline.Run call on this pctx (inbound or outbound, whichever runs first) — before any
	// plugin, inbound or outbound, can rewrite the credential header the classifier reads
	// (jwt-validation's placeholder_mode, token-exchange) or redirect Host and Path. See
	// BillingSnapshot.
	billing    accountant.Billing
	billingSet bool
}

// ClientInfo returns the calling coding agent, parsed from this request's
// User-Agent and memoized.
//
// CLIENT-ASSERTED AND TRIVIALLY SPOOFABLE — an observability and cost-attribution
// key, never an authorization subject. See EventClient, and note that this is NOT
// Identity: that field is the authenticated principal, this one is a self-reported
// software label.
//
// Nil means no User-Agent was sent. Callers do not nil-check: EventClient.Label()
// is nil-safe and answers "unknown".
//
// Resolved HERE — once, on the context — rather than assigned by each listener or
// re-derived by each consumer. That follows the same doctrine Session states: the
// value is resolved in one place and never re-derived downstream, because two
// derivations of one fact are how the two drift apart. Session needs a listener to
// assign it since it comes from a store lookup; this one does not, because Context
// already carries the request headers, so an assignment would be a second source
// of a truth already present. It is also stronger than an assignment for the
// failure that actually happens: a listener-populated field can be forgotten at
// one of several context-construction sites and serialize a clean empty value,
// whereas an accessor over Headers cannot be.
//
// "Once" is a claim about WHICH ANSWER, and on its own it is weaker than it sounds:
// the memo fills on the FIRST CALL, and the first call is at an event-construction
// site downstream of the pipeline. Headers is mutable and plugins write to it, so a
// plugin that rewrote User-Agent would change what an event is attributed to, and
// which recording site asked first would decide the answer. What makes "once" an
// ordering guarantee too is ResolveClient, which the listeners call at construction:
// see there for the guarantee in full, and for what holds on a Context that skips it.
//
// NOT goroutine-safe, and that is correct: a Context belongs to one request and
// the pipeline runs its phases sequentially. Said explicitly because the
// surrounding type does have fields other goroutines read.
//
// THE PIN IS WHAT MAKES THAT SAFE FOR RECORDING SITES, WHICH ARE NOT PIPELINE PHASES. The
// first call writes clientParsed and client, unsynchronised, and the callers are recorders —
// a response-path recorder, and on ext_proc a streaming-response append — so two of them
// reaching a FIRST ClientInfo() on one Context is a data race, not merely a wrong label.
// ResolveClient having already filled the memo is what rules that out: after it, every call
// here is a pure read.
//
// A nil Headers map is fine and answers nil. A nil RECEIVER panics, unlike
// PeerCertificate above, and that difference is deliberate rather than an
// oversight: this mutates the memo, so it cannot be a no-op on nil, and every
// caller is an event-construction site that already dereferences pctx for Host and
// Method on adjacent lines. A guard here would convert a programming error into a
// silently unattributed event instead of a stack trace.
//
// A COPY IS RETURNED, NOT THE MEMO. Every caller is an event-construction site that stores
// the result on a SessionEvent, so handing out the memoized pointer would make ten events
// share one mutable struct, and a single write through it would relabel events already
// appended to the store and already being served by the session API. See snapshotClient: the
// same rule every other extension on that event follows. The memo is what stops the header
// being parsed ten times; it does not escape.
//
// THE COPY IS AN ALLOCATION PER CALL, roughly ten per request, and that is the price of the
// line above. SanitizeControlRunes's fast path is written not to allocate, which bounds what a hostile
// header costs; this one is unconditional and buys the integrity claim instead.
func (c *Context) ClientInfo() *EventClient {
	if c.clientParsed {
		return snapshotClient(c.client)
	}
	c.clientParsed = true
	if c.Headers != nil {
		c.client = ParseUserAgent(c.Headers.Get("User-Agent"))
	}
	return snapshotClient(c.client)
}

// ResolveClient pins ClientInfo's answer to the User-Agent AS THE CLIENT SENT IT.
//
// Listeners call it immediately after building a Context from the request, and that call
// is the whole of the ordering guarantee: the label is resolved before the pipeline runs,
// so no plugin can change what an event is attributed to, and no recording site can get a
// different answer by asking first or last. Attribution keys cost — see EventClient — and
// "which program spent this" must not depend on call order.
//
// A named call rather than a bare `_ = pctx.ClientInfo()` at each site, so the line reads
// as the invariant it is and a later reader cannot mistake it for a leftover. Deleting it
// is a behaviour change, and the tests in forwardproxy's client_test.go say so.
//
// It does NOT replace the memo, and the memo is deliberately still lazy. An accessor over
// Headers answers correctly at a construction site that forgets this call — one answer,
// for the life of the context, from the headers as they stood when something first asked —
// where a listener-assigned field would have serialized a clean empty value instead.
//
// What a forgotten call costs is TWO things, not one. The ordering half: on such a Context the
// answer is pre-plugin by coincidence rather than by construction. And the concurrency half:
// this call is a pure read only AFTER the memo is filled, so without the pin whichever
// recording site asks first performs the write instead — see ClientInfo.
//
// Call it AFTER Headers is populated. Called before, it pins nil and the request's own
// User-Agent is lost — which is why this is a listener's call to make at construction and
// not something a constructor could do earlier.
//
// WHICH LISTENERS CALL IT, stated precisely because this is the authoritative answer to what
// "unknown" means on a given listener. In THIS change: the forward proxy, at three
// construction sites — serveOutbound, handleConnect and HandleTransparentConn. Arriving with
// the cost work later in this series: ext_proc, at its four, and the reverse proxy, at its
// one.
//
// Until the second half lands, an inbound event records no client and Label() answers
// "unknown" for it — while that string is documented as "this request carried no
// User-Agent". For those events nil means "this listener is not wired yet", which an
// operator reading a per-agent breakdown cannot tell from absence. Read "unknown" on
// inbound traffic as unattributed rather than as absent until then.
//
// It pins Subagent's and ParentSubagent's answers too, for the same two reasons: an
// X-Claude-Code-Agent-Id a plugin rewrote must not re-file a row under another subagent,
// and recorders reading the memo must not be the ones filling it.
//
// It pins NoRecord too, which also removes model.RecordHeader from Headers, so no plugin
// sees it and the forwarded request does not carry it.
//
// Idempotent: the second call is the memo's own no-op.
func (c *Context) ResolveClient() {
	_ = c.ClientInfo()
	_ = c.Subagent()
	_ = c.NoRecord()
}

// SetSessionFacts is for listeners: pass what session.Store.ViewFacts returned. A zero
// SessionFacts reads as FactNone.
func (c *Context) SetSessionFacts(f SessionFacts) {
	c.facts, c.factsSet = f, true
}

// LastIntent is the newest user intent (model.IsIntent) of the request's session. The rules,
// in order:
//  1. Session is nil: FactNoSession, also when the listener set facts.
//  2. The listener called SetSessionFacts: the fact it set.
//  3. Else from Session.Events: FactPresent with Event in Session.Events, or FactNone.
//
// A plugin reads this, not Session.Events.
func (c *Context) LastIntent() SessionFact {
	if c.Session == nil {
		return SessionFact{State: FactNoSession}
	}
	if c.factsSet {
		return c.facts.LastIntent
	}
	return factOf(c.Session.LastIntent())
}

// LastInference is the newest outbound inference request (model.IsInferenceRequest) of the
// request's session, by the same rules as LastIntent.
func (c *Context) LastInference() SessionFact {
	if c.Session == nil {
		return SessionFact{State: FactNoSession}
	}
	if c.factsSet {
		return c.facts.LastInference
	}
	for i := len(c.Session.Events) - 1; i >= 0; i-- {
		if model.IsInferenceRequest(&c.Session.Events[i]) {
			return factOf(&c.Session.Events[i])
		}
	}
	return factOf(nil)
}

// TypedPrompts returns what the human typed in the session's main conversation, oldest first
// (intent.Prompts). The current request when it is a main-agent turn, else the session's
// LastMainTurn: from the listener's facts when set, else the newest such event in
// Session.Events. nil when there is none. shortcut: prompts before a compaction are lost;
// keep a per-session list if measurement shows the first prompt matters after one.
func (c *Context) TypedPrompts() []intent.Prompt {
	if inf := c.Extensions.Inference; intent.MainTurn(c.Subagent(), inf) {
		return intent.Prompts(clientName(c.ClientInfo()), inf)
	}
	if c.Session == nil {
		return nil
	}
	var e *SessionEvent
	if c.factsSet {
		e = c.facts.LastMainTurn.Event
	} else {
		for i := len(c.Session.Events) - 1; i >= 0 && e == nil; i-- {
			if intent.IsMainTurnEvent(&c.Session.Events[i]) {
				e = &c.Session.Events[i]
			}
		}
	}
	if e == nil {
		return nil
	}
	return intent.Prompts(clientName(e.Client), e.Inference)
}

// clientName is the client's Name, or "" for nil.
func clientName(c *EventClient) string {
	if c == nil {
		return ""
	}
	return c.Name
}

// InferenceHosts is the InferenceHosts table of the request's session, and SessionFacts.HostsKnown:
// false means "do not use the table". The rules, in order:
//  1. Session is nil: (nil, false), also when the listener set facts.
//  2. The listener called SetSessionFacts: the table and HostsKnown it set.
//  3. Else (nil, false). A view cannot vouch for a table: it can be a trimmed part of the session.
//
// Do not change the returned slice: every plugin of the request gets the same one.
func (c *Context) InferenceHosts() (InferenceHosts, bool) {
	if c.Session == nil || !c.factsSet {
		return nil, false
	}
	return c.facts.InferenceHosts, c.facts.HostsKnown
}

// factOf is a fact from a view: FactPresent for an event, FactNone for nil.
func factOf(e *SessionEvent) SessionFact {
	if e == nil {
		return SessionFact{State: FactNone}
	}
	return SessionFact{Event: e, State: FactPresent}
}

// PeerCertificate returns the verified peer leaf certificate from
// the TLS connection state, or nil when the connection was plaintext
// or carried no peer cert. Convenience accessor so plugins don't
// have to bounds-check the slice.
func (c *Context) PeerCertificate() *x509.Certificate {
	if c == nil || c.TLS == nil || len(c.TLS.PeerCertificates) == 0 {
		return nil
	}
	return c.TLS.PeerCertificates[0]
}

// SetCurrentPlugin is called by Pipeline.Run / RunResponse immediately
// before dispatching into a plugin's OnRequest / OnResponse. It stamps
// the plugin name and phase onto pctx so the Record family of helpers
// can fill those fields without plugin-side ceremony. Reset with
// ClearCurrentPlugin after dispatch.
//
// Exported (rather than framework-private) because listeners that embed
// pctx in their own dispatch loops (not strictly via Pipeline.Run) need
// to set the same fields to get consistent Invocation attribution.
// Production plugins should never call this directly.
//
// Sets the policy to the default (enforce). Call setCurrent (unexported)
// to stamp a non-default policy — only Pipeline.Run/RunResponse should
// supply a non-default, and they use the unexported path.
func (c *Context) SetCurrentPlugin(name string, phase InvocationPhase) {
	c.setCurrent(name, phase, ErrorPolicyEnforce)
}

// ClearCurrentPlugin resets the framework-owned attribution fields.
// Paired with SetCurrentPlugin.
func (c *Context) ClearCurrentPlugin() {
	c.clearCurrent()
}

// setCurrent stamps the per-dispatch attribution including the current
// plugin's on_error policy. Internal to the pipeline package; exported
// SetCurrentPlugin is the listener-facing entry point and defaults
// policy to enforce.
func (c *Context) setCurrent(name string, phase InvocationPhase, policy ErrorPolicy) {
	c.currentPlugin = name
	c.currentPhase = phase
	c.currentPolicy = policy.Resolved()
}

// clearCurrent zeroes the per-dispatch attribution fields.
func (c *Context) clearCurrent() {
	c.currentPlugin = ""
	c.currentPhase = ""
	c.currentPolicy = ""
	c.currentMayRedirect = false
	c.currentMayWriteRequestBody = false
}

// RejectingPlugin returns the name of the plugin whose Reject action
// stopped the pipeline, or "" if the pipeline allowed end-to-end.
// Populated by Pipeline.Run / RunResponse before they return; callable
// from OnFinish, listener code, or anywhere else that needs to know
// the denier without walking Invocations.
//
// Shadow-mode denials (policy == observe, where the plugin's Reject
// was converted to a pass-through) do not set this field — the
// framework treats shadow rejections as "the pipeline effectively
// allowed," which matches how agentop and the session store classify
// them.
func (c *Context) RejectingPlugin() string { return c.rejectingPlugin }

// CurrentPhase reports the phase of the plugin dispatch currently in
// flight — InvocationPhaseRequest while Pipeline.Run is iterating
// OnRequest, InvocationPhaseResponse while Pipeline.RunResponse is
// iterating OnResponse, and "" outside a dispatch. Plugins read it to
// distinguish request from response without inferring the phase from
// body presence (an empty-bodied 204 response would otherwise look
// like a request). Set by the framework via setCurrent before each
// dispatch; see SetCurrentPlugin.
func (c *Context) CurrentPhase() InvocationPhase { return c.currentPhase }

// setRejectingPlugin records the name of the plugin that returned
// Reject. Framework-internal; callers in Pipeline.Run / RunResponse
// set this once per request, never overwrite (first rejection wins,
// but in practice no plugin runs after Reject so the check is
// defensive).
func (c *Context) setRejectingPlugin(name string) {
	if c.rejectingPlugin == "" {
		c.rejectingPlugin = name
		// Remember that this refusal arrived too late to take effect, so the outcome can say
		// what happened rather than what a plugin wanted. See MarkResponseDelivered.
		c.rejectedAfterDelivery = c.responseDelivered
	}
}

// SetFailure records the explicit failure the listener reports for this exchange: the same fail
// it gives the response row (sessionevent.Response). nil means the listener reports none, and
// clears an earlier value, so a resent request does not keep the failure of the attempt before.
//
// A LISTENER'S STATEMENT, made where it records the response row, before RunFinish. The response
// row needs a session store, but a Finisher reads this with or without one: inference-parser maps
// it to the accountant.request event's resp.error_kind (events_emit.go).
//
// Only a failure after inference-parser's response pass reaches that event today: a stream that
// broke, or a WebSocket turn. A request that failed before any response pass (a failed client.Do,
// a request-phase deny, a buffered body over the limit) owes no event, so this value is read by
// no one there yet: see rossoctl/cortex#2599. Only the forward proxy sets it.
func (c *Context) SetFailure(fail *EventError) { c.failure = fail }

// Failure is the explicit failure the listener reported with SetFailure, or nil. It is not
// DeriveError: a status the upstream sent is not a failure of the exchange.
func (c *Context) Failure() *EventError { return c.failure }

// MarkResponseDelivered records that the response has already gone downstream, so any refusal
// from here on cannot take effect.
//
// A LISTENER'S STATEMENT OF FACT, and only a listener can make it: the pipeline has no idea
// whether bytes reached a client. ext_proc calls it before its teardown flush — Envoy has
// finished with the stream by then — and the proxies' finalization paths are the same shape.
//
// WHAT IT CHANGES IS THE OUTCOME, NOT THE RECORD. Invocations appended afterwards are still
// recorded, and still say deny; they are marked Late so a reader can tell "a plugin refused
// this" from "this request was refused". What stops being true is the outcome:
// OutcomeFromContext no longer reports OutcomeDeny on the strength of a refusal that arrived
// after the response, because a request answered with a 200 was not denied — and every Finisher,
// every audit row and every dashboard that reads the outcome would otherwise say it was.
//
// Idempotent, and one-way: a response cannot become undelivered.
func (c *Context) MarkResponseDelivered() { c.responseDelivered = true }

// ResponseDelivered reports whether the response has already gone downstream.
func (c *Context) ResponseDelivered() bool { return c.responseDelivered }

// MarkClientGone records that the client hung up before the upstream finished the response.
// The forward proxy sets it on a stream it relays, before the last frame reaches the plugins.
func (c *Context) MarkClientGone() { c.clientGone = true }

// ClientGone reports whether the client hung up before the upstream finished the response.
func (c *Context) ClientGone() bool { return c.clientGone }

// MarkFirstToken stamps FirstTokenAt with the current time on the FIRST call and
// is a no-op on every call after it: a streamed response is folded frame by frame,
// so the parser reaches this once per frame, and only the first frame is the first
// content delta. First-write-wins rather than a plain assignment for exactly that
// reason — a later frame assigning the field would move "first token" to the middle
// of the stream.
//
// A PLUGIN CALLS IT, not the listener, and that is the one difference from the
// sibling timing fields (StartedAt, UpstreamSentAt, ResponseHeadersAt), which the
// listener sets. "First content delta" is not a point the listener can see: it
// relays opaque SSE frames and does not parse them, so it cannot tell a content
// delta from a role-only or keep-alive event. inference-parser's OnResponseFrame is
// the first code that recognizes a streamed response's content, so it is the right
// home for the mark — see its first non-terminal-frame call. A non-streamed
// response never reaches a non-terminal frame, so FirstTokenAt stays zero there,
// which is correct: there is no first delta before the whole body arrives at once.
//
// Idempotent and monotonic in intent: the stored time is the earliest observed, and
// a zero receiver is not expected on the response path, so this does not guard nil.
func (c *Context) MarkFirstToken() {
	if c.FirstTokenAt.IsZero() {
		c.FirstTokenAt = time.Now()
	}
}

// Record appends an Invocation to pctx under the current pipeline
// direction and framework-stamped plugin + phase. The author supplies
// only what's specific to this call (Action, Reason, plus any
// diagnostic fields like ExpectedIssuer, RouteHost, CacheHit); Plugin,
// Phase, and Path are populated automatically from pctx.
//
// Authors may set Plugin, Phase, or Path on the argument explicitly to
// override the framework defaults — useful for test helpers or for a
// plugin synthesizing an invocation on behalf of a delegated sub-plugin.
// In normal plugin code, leave those fields zero.
//
// For the bare (Action, Reason) case, prefer the convenience wrappers
// (Allow / Skip / Observe / Modify) below — one line each.
func (c *Context) Record(inv Invocation) {
	if c.inFinish {
		slog.Warn("pipeline: plugin called pctx.Record during OnFinish — dropped",
			"plugin", inv.Plugin,
			"action", inv.Action,
			"reason", inv.Reason)
		return
	}
	if inv.Plugin == "" {
		inv.Plugin = c.currentPlugin
	}
	if inv.Phase == "" {
		inv.Phase = c.currentPhase
	}
	if inv.Path == "" {
		inv.Path = c.Path
	}
	// Stamped by the framework, like Shadow, and for the same reason: plugin code is identical
	// before and after delivery, so the plugin cannot know. Recorded rather than dropped —
	// "a plugin refused this after it shipped" is a real fact about a rollout — and read by
	// OutcomeFromContext, which must not turn it into a denial.
	if c.responseDelivered {
		inv.Late = true
	}
	c.appendInvocation(inv)
}

// Allow records an Invocation with Action=allow and the given Reason.
// Convenience for gate plugins on the approved branch.
func (c *Context) Allow(reason string) {
	c.Record(Invocation{Action: ActionAllow, Reason: reason})
}

// Skip records an Invocation with Action=skip. Convenience for plugins
// that ran but didn't act on this message (path bypass, no route match,
// parser skipping a non-matching body).
func (c *Context) Skip(reason string) {
	c.Record(Invocation{Action: ActionSkip, Reason: reason})
}

// Observe records an Invocation with Action=observe. Convenience for
// parsers that successfully extracted diagnostic data without
// modifying the message.
func (c *Context) Observe(reason string) {
	c.Record(Invocation{Action: ActionObserve, Reason: reason})
}

// Observing reports whether the plugin being dispatched runs under
// ErrorPolicyObserve: nothing it does this pass takes effect, so a plugin that
// would write state a later enforce pass applies — a pin recorded, an origin
// kept — must not. Redirect consults the same policy; this is for the paths that
// return before any redirect is attempted.
func (c *Context) Observing() bool {
	return c.currentPolicy == ErrorPolicyObserve
}

// Modify records an Invocation with Action=modify. Convenience for
// plugins that mutated the message (token-exchange replacing the
// Authorization header, a header-rewriter).
func (c *Context) Modify(reason string) {
	c.Record(Invocation{Action: ActionModify, Reason: reason})
}

// DenyAndRecord records an Invocation with Action=deny AND returns a
// Reject Action. Bundles the two steps a gate plugin always does
// together on the deny path — emit the diagnostic record, then return
// the Action that changes control flow.
//
// code/message become the pipeline.Violation that the listener
// serializes to an HTTP response. Reason becomes the Invocation's
// machine-stable reason code.
//
// If the plugin has richer diagnostic data to attach to the Invocation
// (ExpectedIssuer, TokenScopes, etc.), use the two-step form: call
// pctx.Record(Invocation{...}) explicitly, then return pipeline.Deny.
func (c *Context) DenyAndRecord(reason, code, message string) Action {
	c.Record(Invocation{Action: ActionDeny, Reason: reason})
	return Deny(code, message)
}

// SetBody replaces the request body with newBody. A plugin that calls it
// must declare WritesRequestBody: true in its Capabilities — the listener
// consults pctx.BodyMutated() after Run to decide whether to emit the new
// bytes on the wire.
//
// It reports whether THIS write took effect. True means pctx.Body is now
// newBody. From OnRequest those are the bytes the listener sends, or the bytes
// a later writer starts from and may rewrite in turn; from OnResponse the
// request has already been sent, so they replace pctx.Body and go nowhere.
// False means pctx.Body is unchanged: the calling plugin runs under
// on_error: observe, so this was a shadow write, or the call was dropped in
// OnFinish. A writer that
// reports or counts its own outcome — applied or only measured — reads this
// result, never BodyMutated(): that one answers for the request, so after an
// earlier writer's bytes took effect it says true for a shadow write too.
// Callers that need neither may ignore the result.
//
// NOTE — the capability is a contract, not an enforcement. SetBody sets
// bodyMutated unconditionally outside observe mode, and the listeners gate
// purely on pctx.BodyMutated(), so a plugin that calls SetBody WITHOUT
// declaring the capability still reaches the wire. This divergence is
// documented rather than closed: adding the enforcement silently would
// break any out-of-tree plugin relying on today's behaviour, so it needs
// its own compatibility review. Do not read it as licence to skip the
// declaration in order to keep response streaming — declaring
// WritesRequestBody costs no streaming (see PluginCapabilities).
//
// Under ErrorPolicyObserve (shadow mode) SetBody is a NO-OP on bytes:
// the in-memory body is not replaced, this call does not set bodyMutated,
// and downstream plugins continue to see the body as it was. A modify
// Invocation is still recorded — with Shadow=true — so operators can
// count "would have redacted" on the rollout dashboard. Plugin code
// therefore looks identical under enforce and observe; only the result
// differs.
//
// SetBody auto-emits a modify-action Invocation with Reason
// "body_rewritten" and publishes a plugin-public event under
// "body-mutation/event" carrying the before/after length and sha256 —
// never the body content. The session store has no auth, so raw bodies
// would be a privacy / credential leak.
//
// Callers should NOT assign pctx.Body directly — the listener wouldn't
// know to propagate the change, and the Invocation wouldn't be emitted.
func (c *Context) SetBody(newBody []byte) bool {
	if c.inFinish {
		slog.Warn("pipeline: plugin called pctx.SetBody during OnFinish — dropped (response already sent)",
			"plugin", c.currentPlugin,
			"new_len", len(newBody))
		return false
	}
	if c.currentPolicy == ErrorPolicyObserve {
		c.recordShadowBodyMutation("request", c.Body, newBody)
		return false
	}
	old := c.Body
	c.Body = newBody
	c.bodyMutated = true
	c.emitBodyMutation("request", old, newBody)
	return true
}

// SetResponseBody is the response-side analogue of SetBody. Used by
// plugins that redact or rewrite the upstream response (prompt-safety
// guardrails on LLM output, content filters, DLP). Same contract —
// Invocation + body-mutation/event emitted; never logs the body —
// and the same observe-mode suppression: under ErrorPolicyObserve the
// response body is untouched and the Invocation is marked Shadow=true.
//
// It reports whether this write took effect, as SetBody does: true when
// pctx.ResponseBody is now newBody — which the client gets when the call
// comes from OnResponse, since the listener fills ResponseBody from the
// upstream only after the request pass — false for a shadow
// write under on_error: observe or a call dropped in OnFinish.
// ResponseBodyMutated() answers for the response, not for the caller.
//
// A plugin that calls this must declare WritesResponseBody: true. That
// declaration is what makes listeners buffer the response instead of
// relaying SSE frames incrementally, so it must not be omitted.
func (c *Context) SetResponseBody(newBody []byte) bool {
	if c.inFinish {
		slog.Warn("pipeline: plugin called pctx.SetResponseBody during OnFinish — dropped (response already sent)",
			"plugin", c.currentPlugin,
			"new_len", len(newBody))
		return false
	}
	if c.currentPolicy == ErrorPolicyObserve {
		c.recordShadowBodyMutation("response", c.ResponseBody, newBody)
		return false
	}
	old := c.ResponseBody
	c.ResponseBody = newBody
	c.responseBodyMutated = true
	c.emitBodyMutation("response", old, newBody)
	return true
}

// recordShadowBodyMutation emits the would-mutate Invocation for a
// SetBody / SetResponseBody call that was suppressed under observe
// mode. Mirrors emitBodyMutation's telemetry (length + sha256 delta)
// so dashboards get the same shape they see under enforce, just with
// Shadow=true and no wire-level effect.
//
// The would-be record is published only while no write in that direction has
// taken effect: a shadow write sent nothing upstream, so it never displaces the
// record of one that did. A write that takes effect later replaces it.
func (c *Context) recordShadowBodyMutation(phase string, oldBody, newBody []byte) {
	c.Record(Invocation{
		Action: ActionModify,
		Reason: "body_rewritten",
		Shadow: true,
	})
	if *c.mutationRecord(phase) != nil {
		return
	}
	c.publishBodyMutation(bodyMutationEvent{
		Phase:        phase,
		Plugin:       c.currentPlugin,
		Plugins:      []string{c.currentPlugin},
		LengthBefore: len(oldBody),
		LengthAfter:  len(newBody),
		SHA256Before: hashHex(oldBody),
		SHA256After:  hashHex(newBody),
	})
}

// BodyMutated reports whether some plugin's SetBody took effect during this
// request. Listeners check this after Run to decide whether to emit a
// body mutation on the wire. Stream-scoped — a new Context starts with
// false regardless of what a previous request did.
//
// REQUEST-WIDE, not the caller's: with several writers it is true once any
// of them took effect, including for a later writer whose own call was a
// shadow under on_error: observe. A writer learns whether its own write
// applied from SetBody's result.
func (c *Context) BodyMutated() bool { return c.bodyMutated }

// RecordStrippedUpgrade notes that h carried an Upgrade header the caller is about
// to remove, so the session event can say so — see UpgradeStripped for why that is
// worth recording. A no-op when h has no Upgrade, which is almost every request.
// Call it BEFORE stripping, since it reads the value it records.
//
// It lives here rather than in the listener so the value goes through the same
// sanitize-then-cap a User-Agent does: Upgrade is client-controlled and lands in a
// JSON event an operator reads in a terminal, so a "protocol name" made of escape
// sequences must not survive the trip. The bound is maxClientLen, shared with the
// User-Agent deliberately — a protocol token needs far less, and a second constant
// would be one more thing to keep in step for no gain. The ORDER of the two steps
// is load-bearing in the same direction as ParseUserAgent's: a substitution can
// grow the string, so capping first would let a short header become a long field.
//
// Records the WHOLE list, not the first element. RFC 9110 allows a list —
// "Upgrade: HTTP/2.0, websocket" — and which element the origin would have picked
// is not ours to guess, so this stays a statement about what the client asked for
// rather than a prediction about what it would have got.
//
// The list is read with headerlist.Elements, the same parse the forward proxy's
// UpgradesToWebSocket uses to decide what to do with this request, so the row and
// the decision cannot disagree about what the client sent. That includes a list
// sent on repeated lines, which h.Get cuts to its first line: with h.Get, a request
// sending "Upgrade: h2c" and "Upgrade: websocket" on two lines was declined as a
// WebSocket while its row said only "h2c" was not forwarded. The elements are
// joined with ", ", so the value has one spelling however the client spaced it.
func (c *Context) RecordStrippedUpgrade(h http.Header) {
	v := strings.Join(headerlist.Elements(h, "Upgrade"), ", ")
	if v == "" {
		return
	}
	c.UpgradeStripped = capUA(SanitizeControlRunes(strings.ReplaceAll(v, "\t", " ")))
}

// ResponseBodyMutated is the response-side analogue of BodyMutated, and
// answers for the response the same way.
func (c *Context) ResponseBodyMutated() bool { return c.responseBodyMutated }

// ContentSources returns every protocol extension on this Context that
// implements capabilities.ContentSource. Guardrail plugins call this to
// iterate inspectable text across whatever protocol a request happens
// to carry, without importing any specific parser package:
//
//	for _, src := range pctx.ContentSources() {
//	    for _, f := range src.Fragments() {
//	        if f.Role == capabilities.RoleUser { scan(f.Text) }
//	    }
//	}
//
// Order is A2A, MCP, Inference — but guardrails shouldn't rely on it;
// treat the result as an unordered set. Returns an empty slice when no
// parser produced an extension or when none of the populated extensions
// implement ContentSource.
func (c *Context) ContentSources() []capabilities.ContentSource {
	out := make([]capabilities.ContentSource, 0, 3)
	if c.Extensions.A2A != nil {
		out = append(out, c.Extensions.A2A)
	}
	if c.Extensions.MCP != nil {
		out = append(out, c.Extensions.MCP)
	}
	if c.Extensions.Inference != nil {
		out = append(out, c.Extensions.Inference)
	}
	return out
}

// Classification reports the request's protocol classification, aggregated
// across every populated protocol extension on Extensions:
//
//   - anyAction is true if at least one populated extension has IsAction=true
//     (e.g. mcp-parser saw "tools/call"; inference-parser saw any inference call).
//   - anyBypass is true if at least one populated extension has IsAction=false
//     (e.g. mcp-parser saw "tools/list" or a $transport/* synthetic event).
//
// Both false means no parser populated anything and the request is
// unclassified — guardrails treating IBAC-style defense in depth (only
// fire on traffic a parser claimed) should pass through.
//
// Parser-disjointness assumption. The current in-tree parsers fire on
// disjoint request shapes — mcp-parser on JSON-RPC bodies (or body-
// less MCP-shaped requests on configured paths), a2a-parser on A2A
// JSON-RPC bodies, inference-parser on /v1/{chat/,}completions paths
// — so a single request typically populates at most one extension.
// The aggregation above is defensive (handles the multi-extension
// case if a future hybrid transport ever does double-claim), but
// parser authors should not rely on the aggregation as a feature: a
// parser that populates an extension on a request another parser
// already classified breaks the contract that classification belongs
// to whichever parser owns the wire shape.
//
// Conflict resolution. If anyAction && anyBypass both end up true,
// callers decide their own precedence:
//
//   - Defense-in-depth gates (IBAC, rate limiters): treat anyBypass
//     as winning — skip first. Safer default when you can't tell who
//     to trust.
//   - Audit-style guardrails: probably want to log the action even
//     if some extension said bypass; flip the precedence.
//
// Either choice is valid; the contract here just provides both signals.
// In practice the question rarely comes up because of the disjointness
// above.
func (c *Context) Classification() (anyAction, anyBypass bool) {
	if ext := c.Extensions.MCP; ext != nil {
		if ext.IsAction {
			anyAction = true
		} else {
			anyBypass = true
		}
	}
	if ext := c.Extensions.A2A; ext != nil {
		if ext.IsAction {
			anyAction = true
		} else {
			anyBypass = true
		}
	}
	if ext := c.Extensions.Inference; ext != nil {
		if ext.IsAction {
			anyAction = true
		} else {
			anyBypass = true
		}
	}
	return anyAction, anyBypass
}

// emitBodyMutation records the Invocation and publishes the
// plugin-public event carrying length delta + sha256 before/after.
// Never logs raw body bytes — the session store is unauthenticated.
//
// With several writers in one direction the event describes the chain, not the
// last call: before is the body as it was before the first write took effect —
// for a request, the bytes the client sent, since readers precede every mutator —
// after is the body now, and plugins lists every writer whose write took effect,
// in order. Each writer's own modify/body_rewritten Invocation is recorded above.
func (c *Context) emitBodyMutation(phase string, oldBody, newBody []byte) {
	c.Record(Invocation{Action: ActionModify, Reason: "body_rewritten"})

	rec := c.mutationRecord(phase)
	if *rec == nil {
		*rec = &bodyMutationEvent{Phase: phase, LengthBefore: len(oldBody), SHA256Before: hashHex(oldBody)}
	}
	r := *rec
	r.Plugin = c.currentPlugin
	r.Plugins = append(r.Plugins, c.currentPlugin)
	r.LengthAfter, r.SHA256After = len(newBody), hashHex(newBody)
	c.publishBodyMutation(*r)
}

// mutationRecord is the record for phase's direction: "request" or "response".
func (c *Context) mutationRecord(phase string) **bodyMutationEvent {
	if phase == "response" {
		return &c.responseMutation
	}
	return &c.requestMutation
}

// publishBodyMutation puts ev in Extensions.Custom under the framework's
// body-mutation key, with a Plugins slice of its own, so a later write appending
// to the record cannot reach an event already published from it.
//
// The key carries a synthetic "body-mutation" plugin name rather than a real
// one. Per the convention in extensions.go, keys MUST be the plugin's Name(); the
// framework (not a specific plugin) owns this event, so a switch of plugin names
// in a future refactor shouldn't break operators' dashboards.
func (c *Context) publishBodyMutation(ev bodyMutationEvent) {
	ev.Plugins = slices.Clone(ev.Plugins)
	if c.Extensions.Custom == nil {
		c.Extensions.Custom = map[string]any{}
	}
	c.Extensions.Custom["body-mutation"+PluginEventSuffix] = ev
}

// bodyMutationEvent is the public payload shape under the
// body-mutation/event key. Purely observational — no raw body bytes.
// Consumers (agentop, audit systems) can render a per-mutation timeline
// with these fields alone.
//
// One record per direction per request, however many plugins wrote: before is
// the body ahead of the first write, after the body the last one left, and
// Plugins the writers in chain order. Plugin is the last of them, the field's
// meaning when there was only ever one. While no write in the direction has
// taken effect, the record is the latest shadow write's would-be rewrite
// instead, and both name that observed writer.
type bodyMutationEvent struct {
	Phase  string `json:"phase"`  // "request" | "response"
	Plugin string `json:"plugin"` // the last plugin whose write took effect, or the observed writer (see Plugins)
	// Plugins is every plugin whose write took effect, in order — or, while none
	// has, the observed writer whose would-be rewrite this describes (its
	// invocation carries shadow: true).
	Plugins      []string `json:"plugins"`
	LengthBefore int      `json:"length_before"`
	LengthAfter  int      `json:"length_after"`
	SHA256Before string   `json:"sha256_before"`
	SHA256After  string   `json:"sha256_after"`
}

func hashHex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// appendInvocation routes an Invocation to the right direction bucket
// based on pctx.Direction. Private — plugins call Record or the
// Allow/Skip/Observe/Modify helpers above. Not exported so external
// plugin authors discover the ergonomic API first and only drop to the
// full Invocation struct when they need diagnostic fields.
func (c *Context) appendInvocation(inv Invocation) {
	if c.Extensions.Invocations == nil {
		c.Extensions.Invocations = &Invocations{}
	}
	switch c.Direction {
	case Inbound:
		c.Extensions.Invocations.Inbound = append(c.Extensions.Invocations.Inbound, inv)
	case Outbound:
		c.Extensions.Invocations.Outbound = append(c.Extensions.Invocations.Outbound, inv)
	}
}

// AgentIdentity carries the agent's own workload identity.
type AgentIdentity struct {
	ClientID    string
	WorkloadID  string
	TrustDomain string
}

// markLastInvocationShadow finds the most recent Invocation authored
// by pluginName in the given phase (within the current direction
// bucket) and flips its Shadow flag to true. Returns true when a
// matching record was found. Used by the pipeline to retroactively
// tag a plugin's deny record as shadow once Pipeline.Run has observed
// that the plugin returned Reject under ErrorPolicyObserve.
//
// Walking backwards and matching on Plugin+Phase is O(N) in the
// worst case but typically short-circuits at index -1 — plugins
// almost always Record right before returning Reject, so the last
// entry matches.
func (c *Context) markLastInvocationShadow(pluginName string, phase InvocationPhase) bool {
	if c.Extensions.Invocations == nil {
		return false
	}
	var list []Invocation
	switch c.Direction {
	case Inbound:
		list = c.Extensions.Invocations.Inbound
	case Outbound:
		list = c.Extensions.Invocations.Outbound
	default:
		return false
	}
	for i := len(list) - 1; i >= 0; i-- {
		if list[i].Plugin != pluginName || list[i].Phase != phase {
			continue
		}
		list[i].Shadow = true
		return true
	}
	return false
}
