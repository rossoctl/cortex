package vmcontrol

import (
	"bufio"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/rossoctl/cortex/core/listener/forwardproxy"
	"github.com/rossoctl/cortex/core/listener/httpx"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
)

// IdleTimeout is how long a VM's connection may sit idle between requests
// before it is closed and its conn slot freed. The forward proxy's
// BridgedIdleTimeout takes it too, for the tunnels it decrypts, where on
// HTTP/1.1 it also bounds reading headers.
const IdleTimeout = 60 * time.Second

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

	// mu guards aborted and the live-set join below it.
	mu      sync.Mutex
	aborted bool
	live    sync.WaitGroup // in-flight request wrappers
}

func newVMBinding(fp *forwardproxy.Server, sink AuditSink, vmID, sid string, ln net.Listener, maxConns int, requests *sessionRequests) *vmBinding {
	b := &vmBinding{
		vmID: vmID, sid: sid,
		inner: fp.Handler(), sink: sink,
		requests: requests,
	}
	b.ln = newTrackedListener(ln, maxConns, b.refuseConn)
	// ReadHeaderTimeout matches bootstrap's (also gosec G112). Together with
	// IdleTimeout it frees the conn slot of a guest that drips headers or parks
	// idle connections.
	b.srv = &http.Server{Handler: b, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: IdleTimeout}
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
// cap. Over the cap it emits the audit event, answers 429 request_cap naming
// host with the connection closed after it, and reports false. The refusal
// leaves no session-store row; the audit event is its record.
func (b *vmBinding) chargeRequest(w http.ResponseWriter, r *http.Request, host string) bool {
	if b.requests.charge() {
		return true
	}
	e := b.event(r, http.StatusTooManyRequests)
	e.Host, e.Decision = host, DecisionRequestCap
	if r.Method != http.MethodConnect {
		e.Path = RedactPath(r.URL)
	}
	b.sink.Emit(e)
	w.Header().Set("Connection", "close")
	httpx.WriteRejection(w, mocaRefusal(http.StatusTooManyRequests, DecisionRequestCap, host))
	return false
}

var _ pipeline.Binding = (*vmBinding)(nil)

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
		if sw, ok := w.(*statusWriter); ok {
			sw.refused = true
		}
		return pipeline.Caller{}, false
	}
	return pipeline.Caller{SessionID: b.sid}, true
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
	for name := range r.Header {
		if strings.HasPrefix(strings.ToLower(name), "x-moca-") {
			r.Header.Del(name)
		}
	}
}

// Response is the binding's hook on each upstream answer. It changes nothing yet.
func (b *vmBinding) Response(*http.Request, *http.Response) *pipeline.Action { return nil }

// ServeHTTP is the per-VM wrapper around the forward proxy's handler: it
// attaches the binding to the request context, where the forward proxy finds it
// and calls Admit, and emits exactly one terminal audit line per request.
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
		http.Error(w, "egress binding closed", http.StatusServiceUnavailable)
		b.emit(r, http.StatusServiceUnavailable)
		return
	}
	b.live.Add(1)
	b.mu.Unlock()
	defer b.live.Done()

	r = r.WithContext(pipeline.WithBinding(r.Context(), b))
	sw := newStatusWriter(w)
	b.inner.ServeHTTP(sw, r)
	if !sw.refused { // Admit's request_cap line is this request's line
		b.emit(r, sw.status)
	}
}

// emit writes the request's one terminal audit line. A CONNECT that was
// established reports 200: the proxy writes that status itself on the raw
// connection after hijacking, where statusWriter cannot see it.
func (b *vmBinding) emit(r *http.Request, status int) {
	e := b.event(r, status)
	b.mu.Lock()
	aborted := b.aborted
	b.mu.Unlock()
	switch {
	case aborted:
		e.Decision = DecisionAborted
	case r.Method == http.MethodConnect:
		e.Decision = DecisionTunnel
	default:
		e.Decision = DecisionForward
		e.Path = RedactPath(r.URL)
	}
	b.sink.Emit(e)
}

// event is r's audit event, without its decision.
func (b *vmBinding) event(r *http.Request, status int) Event {
	return Event{VMID: b.vmID, SID: b.sid, Host: r.Host, Method: r.Method, Status: status}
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
	status  int
	refused bool // Admit refused the request and emitted its line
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
