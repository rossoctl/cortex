package vmcontrol

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rossoctl/cortex/core/listener/forwardproxy"
	"github.com/rossoctl/cortex/core/listener/httpx"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
)

// vmBinding is one registered VM: its listener, the http.Server accepting on
// it, and the state Unregister needs to abort it.
type vmBinding struct {
	vmID     string
	sid      string
	inner    http.Handler // the forward proxy's own handler
	sink     AuditSink
	ln       *trackedListener
	srv      *http.Server
	requests *sessionRequests // shared with the session's other VMs
	// tunnel, when set, is what Intercept returns: the seam this package's
	// tests use to hand a binding a ready-made Tunnel.
	tunnel pipeline.Tunnel
	// creds and itls are the credential cache and TLS pieces SetCredentials
	// armed (#2088). Both nil = credentials off: Intercept leaves every
	// CONNECT an opaque tunnel, today's behavior.
	creds *CredCache
	itls  *interceptTLS

	// mu guards aborted and the live-set join below it.
	mu      sync.Mutex
	aborted bool
	live    sync.WaitGroup // in-flight request wrappers
}

func newVMBinding(fp *forwardproxy.Server, sink AuditSink, vmID, sid string, ln net.Listener, maxConns int, idle time.Duration, requests *sessionRequests, creds *CredCache, itls *interceptTLS, now func() time.Time) *vmBinding {
	b := &vmBinding{
		vmID: vmID, sid: sid,
		inner: fp.Handler(), sink: sink,
		requests: requests, creds: creds, itls: itls,
	}
	b.ln = newTrackedListener(ln, maxConns, idle, b.refuseConn, now)
	// ReadHeaderTimeout matches bootstrap's (also gosec G112). Together with
	// IdleTimeout it frees the conn slot of a guest that drips headers or parks
	// idle connections.
	b.srv = &http.Server{Handler: b, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: idle}
	return b
}

// refuseConn turns away a connection over the VM's conn cap. The answer and
// its audit event run off the accept loop, so neither a guest that never
// reads nor a slow sink stalls admission or Unregister. A stalled sink holds
// answer slots instead, and refusals past them close unanswered.
func (b *vmBinding) refuseConn(c net.Conn, d capRefusal) {
	if !d.answer {
		_ = c.Close()
		return
	}
	var report func()
	if d.report {
		report = func() {
			b.sink.Emit(Event{
				VMID: b.vmID, SID: b.sid,
				Status: http.StatusTooManyRequests, Decision: DecisionConnCap,
				Coalesced: d.coalesced,
			})
		}
	}
	go b.ln.answerCap(c, b.vmID, report)
}

// chargeRequest counts r, addressed to host, against the session's request
// cap. Over the cap it answers 429 request_cap naming host with the connection
// closed after it, its audit line beside it (refuseRequest), and reports
// false. The refusal leaves no session-store row; the audit event is its
// record.
func (b *vmBinding) chargeRequest(w http.ResponseWriter, r *http.Request, host string) bool {
	if b.requests.charge() {
		return true
	}
	b.refuseRequest(w, r, host, http.StatusTooManyRequests, DecisionRequestCap)
	return false
}

// refuseRequest answers w in moca's shape and writes the request's one
// terminal audit line itself: a request the driver refuses before the core
// admits it never reaches Record, so its line is the driver's to write, like
// chargeRequest's request_cap.
func (b *vmBinding) refuseRequest(w http.ResponseWriter, r *http.Request, host string, status int, code string) {
	w.Header().Set("Connection", "close")
	httpx.WriteRejection(w, mocaRefusal(status, code, host))
	if sw := lineOf(r); sw != nil {
		b.mu.Lock()
		sw.lined = true // Admit refused the request and emits its line below
		b.mu.Unlock()
	}
	e := b.event(r, status)
	e.Host, e.Decision = auditHost(host), code
	if r.Method != http.MethodConnect {
		e.Path = RedactPath(r.URL)
	}
	b.sink.Emit(e)
}

var _ pipeline.Binding = (*vmBinding)(nil)

// Record builds moca's audit event for one admitted request's terminal
// outcome (#2089): the decision, the credential's name and subject when the
// tunnel's note carries them, the checked dial address and the byte counts.
// The core calls it exactly once per admitted request; a request Admit or
// chargeRequest refused never reaches it, because the driver wrote that
// request's line itself.
func (b *vmBinding) Record(r *http.Request, o pipeline.RequestOutcome) {
	// Read aborted and set the mark under one lock, so the wrapper sees either
	// this line or none: an Unregister landing after it adds no aborted line.
	b.mu.Lock()
	aborted := b.aborted
	if sw := lineOf(r); sw != nil && !aborted {
		sw.lined = true
	}
	b.mu.Unlock()
	if aborted {
		return // the wrapper writes the request's one aborted line
	}
	// A CONNECT that opened a Tunnel never reaches here: the core marks its
	// tunnelLog noRecord, so only the tunnel's decrypted requests Record
	// (issue #2089, B4).
	note, _ := o.Note.(outboundNote)
	code := o.Code
	if code == "" {
		code = note.code
	}
	if code == "" && r.Method == http.MethodConnect {
		// An Intercept the binding answered itself: its answer never met the
		// core's refusal writer, so the code rides the request.
		code = interceptCode(r)
	}
	e := b.event(r, o.Status)
	e.DialAddr, e.BytesUp, e.BytesDown = o.DialAddr, o.BytesUp, o.BytesDown
	switch {
	case code != "":
		e.Decision = code
	case note.revoked:
		e.Decision = DecisionCredentialRevoked
	case note.credential != "":
		e.Decision = DecisionCredentialInjected
	case o.Tunnel:
		e.Decision = DecisionTunnel
	default:
		e.Decision = DecisionForward
	}
	if r.Method != http.MethodConnect {
		e.Path = RedactPath(r.URL)
	}
	if note.credential != "" {
		e.Credential = note.credential // a name, never a value
	}
	switch e.Decision {
	case DecisionCredentialInjected:
		e.Sub = note.sub
	case CodeUpstreamUnreachable:
		if note.credential != "" && !note.revoked {
			e.Sub = note.sub
		}
	}
	b.sink.Emit(e)
}

// lineKey carries the wrapper's statusWriter on its request, where lineOf
// finds it. A tunnel's decrypted requests are served on contexts of their
// own, so a mark is always its own request's.
type lineKey struct{}

// lineOf is the wrapper's statusWriter for r, or nil off the wrapper.
func lineOf(r *http.Request) *statusWriter {
	sw, _ := r.Context().Value(lineKey{}).(*statusWriter)
	return sw
}

// interceptCodeKey carries an Intercept refusal's code on the CONNECT's
// request, where Record reads it back.
type interceptCodeKey struct{}

// withInterceptCode stores code on r in place, the way net/http itself adopts
// a context: the core keeps its own *http.Request pointer, so a rebinding the
// caller never sees would lose the code.
func withInterceptCode(r *http.Request, code string) {
	*r = *r.WithContext(context.WithValue(r.Context(), interceptCodeKey{}, code))
}

func interceptCode(r *http.Request) string {
	code, _ := r.Context().Value(interceptCodeKey{}).(string)
	return code
}

// Admit is the VM's pipeline.Binding: the forward proxy calls it once per plain
// request, CONNECT and decrypted request. It strips the guest's identity headers
// and charges r, addressed to host, to the session's request cap. Over the cap it
// answers w and reports false; the request_cap line is then its one audit line.
//
// A decrypted request never passes through ServeHTTP: tlsbridge.ServeConn parses
// the decrypted bytes into fresh requests, so the headers ServeHTTP stripped were a
// different header set. Admit is what keeps a guest's X-Claude-Code-Session-Id
// from filing them in any session it likes. Pinned by
// TestBridgedRequestKeepsTheVMBinding (#1569 review).
func (b *vmBinding) Admit(w http.ResponseWriter, r *http.Request, host string) (pipeline.Caller, bool) {
	stripGuestHeaders(r)
	if !b.chargeRequest(w, r, host) {
		return pipeline.Caller{}, false
	}
	// moca-egress speaks HTTP/1.1 only. Any protocol other than HTTP/1.1,
	// HTTP/2 included: a bridged VM connection negotiates h2 with Terminate,
	// and those decrypted requests reach here too.
	if r.ProtoMajor != 1 || r.ProtoMinor != 1 {
		b.refuseRequest(w, r, host, http.StatusBadRequest, CodeBadRequest)
		return pipeline.Caller{}, false
	}
	// The decrypted-request rules of #2088 T7, scoped to this driver's own
	// intercepted tunnels: r.TLS is set on every request the proxy decrypted,
	// including one the general tls_bridge feature took, and those are not
	// moca's to police. A plain VM request or a CONNECT carries no TLS state.
	if _, onTunnel := forwardproxy.TunnelFrom(r.Context()); onTunnel {
		// Origin-form only: the request-target as the guest spelled it
		// (RequestURI) must start with a slash. r.URL's scheme and host are
		// already the core's rewrite here, so they say nothing about the
		// target's form.
		if !strings.HasPrefix(r.RequestURI, "/") {
			b.refuseRequest(w, r, host, http.StatusBadRequest, CodeBadRequest)
			return pipeline.Caller{}, false
		}
		// No method that echoes the request back to the guest.
		if r.Method == http.MethodTrace || strings.EqualFold(r.Method, "TRACK") {
			b.refuseRequest(w, r, host, http.StatusMethodNotAllowed, CodeBadRequest)
			return pipeline.Caller{}, false
		}
		// An intercepted connection never upgrades: the core must not start a
		// WebSocket on one. Non-intercepted VM connections keep the deliberate
		// forwarding (#1488).
		dropTunnelUpgrade(r.Header)
	} else if r.TLS == nil && r.Method != http.MethodConnect && b.creds != nil {
		// A plain request to a port that holds a credential for this host
		// would carry the credential's secret in the clear: refuse it, dial
		// nothing. A lookup error is an unknown credential state, which is
		// never a tunnel either (moca I5): refuse 503, dial nothing.
		creds, err := b.creds.Get(r.Context(), b.sid, host)
		if err != nil {
			b.refuseRequest(w, r, host, http.StatusServiceUnavailable, CodeCredentialUnavailable)
			return pipeline.Caller{}, false
		}
		if port := plainRequestPort(r); port != 0 {
			for _, c := range creds {
				if c.Port == port {
					b.refuseRequest(w, r, host, http.StatusForbidden, CodePlaintextCredential)
					return pipeline.Caller{}, false
				}
			}
		}
	}
	return pipeline.Caller{SessionID: b.sid}, true
}

// dropTunnelUpgrade removes the Upgrade pair stripMocaHeaders kept: on an
// intercepted connection the core must not key its WebSocket forwarding on it.
func dropTunnelUpgrade(h http.Header) {
	h.Del("Upgrade")
	var keep []string
	for _, v := range h.Values("Connection") {
		for _, tok := range strings.Split(v, ",") {
			if t := strings.TrimSpace(tok); t != "" && !strings.EqualFold(t, "upgrade") {
				keep = append(keep, t)
			}
		}
	}
	h.Del("Connection")
	for _, t := range keep {
		h.Add("Connection", t)
	}
}

// plainRequestPort is the port a plain (non-TLS, non-CONNECT) request is
// addressed to, or 0 when it does not spell one that parses.
func plainRequestPort(r *http.Request) int {
	p := r.URL.Port()
	if p == "" {
		return 80
	}
	n, err := strconv.Atoi(p)
	if err != nil {
		return 0
	}
	return n
}

// guestStrippedHeaders are the client-asserted identity headers a VM guest
// cannot be allowed to speak. Session headers would otherwise be honored by
// the proxy's own header bucketing; Proxy-Authorization reaches nothing that
// authenticates a VM (the forward proxy deletes it too, but the guest's copy
// must not survive even to the pipeline). X-Moca-* is stripped by prefix below.
var guestStrippedHeaders = []string{
	"Proxy-Authorization",
	session.ClaudeCodeSessionHeader,
	session.BobSessionHeader,
	session.SessionIDHeader,
	session.CodexSessionHeader,
}

// stripGuestHeaders removes everything from r that could move the request to
// another session or assert an identity the connection did not establish.
func stripGuestHeaders(r *http.Request) {
	for _, name := range guestStrippedHeaders {
		r.Header.Del(name)
	}
	stripMocaHeaders(r.Header)
}

// stripMocaHeaders removes the headers a VM's leg of the proxy never speaks:
// every Proxy-* header (moca-egress is not a hop the guest may address), every
// X-Moca-* header (the proxy's own wire, a guest or upstream must not forge
// it), and every header the Connection header names (hop-by-hop by RFC 9110).
// It runs on the guest's request and, through Response, on the upstream's
// answer.
//
// The WebSocket pair is the exception (#1488, the forward proxy's own rule):
// a Connection token of "upgrade" names the Upgrade header, and deleting it
// would turn every VM WebSocket handshake into a plain request whose origin
// answer is a 502 — the forward proxy keys its upgrade forwarding on the pair
// (UpgradesToWebSocket), so the pair must still be there to be seen. Only a
// websocket handshake keeps it; any other upgrade token is dropped like the
// hop-by-hop header it names.
func stripMocaHeaders(h http.Header) {
	for name := range h {
		ln := strings.ToLower(name)
		if strings.HasPrefix(ln, "proxy-") || strings.HasPrefix(ln, "x-moca-") {
			h.Del(name)
		}
	}
	ws := forwardproxy.UpgradesToWebSocket(h)
	for _, v := range h.Values("Connection") {
		for _, tok := range strings.Split(v, ",") {
			if t := strings.TrimSpace(tok); t != "" {
				if ws && strings.EqualFold(t, "upgrade") {
					continue
				}
				h.Del(textproto.CanonicalMIMEHeaderKey(t))
			}
		}
	}
}

// Response is the binding's hook on each upstream answer: it strips the
// headers the guest must not see from the upstream's copy, X-Moca-Egress-Error
// among them, so only the proxy's own refusals set that header.
func (b *vmBinding) Response(r *http.Request, resp *http.Response) *pipeline.Action {
	stripMocaHeaders(resp.Header)
	// No upgrade answer on an intercepted connection: an upstream 1xx there is
	// a 502, the core closes the body and writes this through Refusal (#2088
	// T7). A 101 on a non-intercepted connection stays the core's own splice.
	if _, ok := forwardproxy.TunnelFrom(r.Context()); ok {
		if resp.StatusCode == http.StatusSwitchingProtocols || (resp.StatusCode >= 100 && resp.StatusCode < 200) {
			a := mocaRefusal(http.StatusBadGateway, CodeUpstreamUnreachable, auditHost(r.Host))
			return &a
		}
	}
	return nil
}

// Intercept decides an admitted CONNECT (#2088): the session's credentials
// for the host decide it. A lookup error answers 503 credential_unavailable
// in moca's shape and nothing is dialed. With no credential for the CONNECT's
// port the tunnel stays opaque — the core does not consult tls_bridge for it.
// With one, a CA that is not valid now answers 503 leaf_unavailable here,
// where the guest has not yet been told 200; past this point a mint failure
// ends the connection instead.
func (b *vmBinding) Intercept(w http.ResponseWriter, r *http.Request, host string, port int, _ string) (pipeline.Tunnel, bool) {
	if b.tunnel != nil {
		return b.tunnel, true // this package's test seam
	}
	if b.creds == nil || b.itls == nil {
		return nil, true // credentials off: an opaque tunnel, today's behavior
	}
	creds, err := b.creds.Get(r.Context(), b.sid, host)
	if err != nil {
		withInterceptCode(r, CodeCredentialUnavailable)
		httpx.WriteRejection(w, mocaRefusal(http.StatusServiceUnavailable, CodeCredentialUnavailable, host))
		return nil, false
	}
	for _, c := range creds {
		if c.Port != port {
			continue
		}
		if _, err := b.itls.minter.GetCertificateForHost(host); err != nil {
			withInterceptCode(r, CodeLeafUnavailable)
			httpx.WriteRejection(w, mocaRefusal(http.StatusServiceUnavailable, CodeLeafUnavailable, host))
			return nil, false
		}
		return &vmTunnel{
			sid: b.sid, host: host, port: port,
			cache: b.creds, itls: b.itls, injected: map[string]injectedCred{},
		}, true
	}
	return nil, true
}

// ServeHTTP is the per-VM wrapper around the forward proxy's handler: it
// attaches the binding to the request context, where the forward proxy finds
// it, calls Admit and reports the request's one terminal outcome through
// Record. The wrapper's own line is the aborted one; every refusal Admit or
// chargeRequest writes carries its line with it.
func (b *vmBinding) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Join the live set under mu, or refuse: an Add racing Unregister's Wait
	// could be missed and hang nothing but its own accounting. Past this gate,
	// Unregister's closeAll is what wakes the inner handler (its connections
	// are closed under it), and live.Wait does not return until the aborted
	// line below has been emitted.
	b.mu.Lock()
	if b.aborted {
		b.mu.Unlock()
		// The binding is gone and no request ran — but a bare return is not how
		// to say so. net/http would send an empty 200 OK on a connection that is
		// still open in the window between close() setting aborted and closeAll()
		// closing the conns, so the guest reads "success" for a request that
		// never left, and the one-terminal-line-per-request promise has a hole
		// exactly where the audit matters. 503 with Connection: close says it to
		// the guest, and the line says it to the operator (#1569 review).
		w.Header().Set("Connection", "close")
		sw := newStatusWriter(w)
		http.Error(sw, "egress binding closed", http.StatusServiceUnavailable)
		b.abortedLine(sw, r)
		return
	}
	b.live.Add(1)
	b.mu.Unlock()
	defer b.live.Done()

	sw := newStatusWriter(w)
	r = r.WithContext(context.WithValue(pipeline.WithBinding(r.Context(), b), lineKey{}, sw))
	b.inner.ServeHTTP(sw, r)
	// The request's terminal line is the core's Record call (#2089); the
	// wrapper's own line is the aborted one — a request Unregister cut down
	// mid-flight has its Record dropped as aborted, so this is its one line.
	// A request whose line is out already (sw.lined) gets no second one, even
	// when Unregister lands after it.
	b.mu.Lock()
	owed := b.aborted && !sw.lined
	b.mu.Unlock()
	if owed {
		b.abortedLine(sw, r)
	}
}

// abortedLine is the wrapper's own terminal line: an aborted binding's one
// record for a request it owned.
func (b *vmBinding) abortedLine(sw *statusWriter, r *http.Request) {
	e := b.event(r, sw.status)
	e.Decision = DecisionAborted
	b.sink.Emit(e)
}

// event is r's audit event, without its decision.
func (b *vmBinding) event(r *http.Request, status int) Event {
	return Event{VMID: b.vmID, SID: b.sid, Host: auditHost(r.Host), Method: r.Method, Status: status}
}

// auditHost normalizes a request's host for the audit line: no port, no
// brackets, lower case, no trailing dot — moca-egress's shape.
func auditHost(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	} else {
		host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	}
	host = strings.TrimSuffix(host, ".")
	return strings.ToLower(host)
}

func (b *vmBinding) close() {
	b.mu.Lock()
	b.aborted = true
	b.mu.Unlock()
	b.ln.closeAll() // wakes every in-flight handler, hijacked tunnels included
	b.live.Wait()   // the aborted lines are emitted before Unregister returns
	_ = b.srv.Close()
}

// statusWriter captures the status the client saw. It forwards Hijack — an
// opaque CONNECT tunnel is the one request shape whose bytes never pass
// through it — and Flush, so streaming responses keep streaming.
type statusWriter struct {
	http.ResponseWriter
	status int
	lined  bool // the request's terminal line is emitted; guarded by the binding's mu
}

func newStatusWriter(w http.ResponseWriter) *statusWriter {
	return &statusWriter{ResponseWriter: w, status: http.StatusOK}
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("vmcontrol: inner ResponseWriter does not support Hijack")
	}
	return h.Hijack()
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
