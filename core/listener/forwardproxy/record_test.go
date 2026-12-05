package forwardproxy

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/rossoctl/cortex/core/listener/egressallow"
	"github.com/rossoctl/cortex/core/listener/skiphost"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
)

// recordedOutcome is one Record call as the test saw it.
type recordedOutcome struct {
	method, host string
	o            pipeline.RequestOutcome
}

// recordBinding is testBinding plus a Record that appends every outcome and
// signals a channel, so a test can wait for the calls that happen after its
// client already has the answer.
type recordBinding struct {
	testBinding
	mu       sync.Mutex
	outcomes []recordedOutcome
	saw      chan struct{} // buffered; one signal per Record
}

func newRecordBinding() *recordBinding {
	return &recordBinding{
		testBinding: testBinding{c: pipeline.Caller{SessionID: "vm-1"}},
		saw:         make(chan struct{}, 64),
	}
}

func (b *recordBinding) Record(r *http.Request, o pipeline.RequestOutcome) {
	b.mu.Lock()
	b.outcomes = append(b.outcomes, recordedOutcome{method: r.Method, host: r.Host, o: o})
	b.mu.Unlock()
	select {
	case b.saw <- struct{}{}:
	default:
	}
}

func (b *recordBinding) snapshot() []recordedOutcome {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]recordedOutcome(nil), b.outcomes...)
}

// awaitOutcomes waits until n Record calls have landed and returns them. It
// blocks on the Record signal alone; go test's own timeout ends a hang.
func (b *recordBinding) awaitOutcomes(t *testing.T, n int) []recordedOutcome {
	t.Helper()
	for {
		got := b.snapshot()
		if len(got) >= n {
			return got
		}
		<-b.saw
	}
}

// recordProxyClient is a client that sends through proxyURL.
func recordProxyClient(t *testing.T, proxyURL string) *http.Client {
	t.Helper()
	pu, err := url.Parse(proxyURL)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}}
}

// A plain forwarded request gets exactly one Record: the upstream status, no
// code, both byte counts, and the address the dial used.
func TestRecord_PlainForwardedRequest(t *testing.T) {
	store := session.New(0, 0, 0)
	defer store.Close()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
		_, _ = io.WriteString(w, "a response body")
	}))
	t.Cleanup(backend.Close)
	_, port, _ := net.SplitHostPort(backend.Listener.Addr().String())

	b := newRecordBinding()
	proxyURL := interceptProxy(t, store, b, nil)
	resp, err := recordProxyClient(t, proxyURL).Post(backend.URL+"/x", "text/plain", strings.NewReader("a request body"))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTeapot || string(body) != "a response body" {
		t.Fatalf("answer = %d %q", resp.StatusCode, body)
	}

	outs := b.awaitOutcomes(t, 1)
	if len(b.snapshot()) != 1 {
		t.Fatalf("Record was called %d times, want exactly 1", len(b.snapshot()))
	}
	o := outs[0]
	if o.method != http.MethodPost {
		t.Errorf("method = %q, want POST", o.method)
	}
	if o.o.Status != http.StatusTeapot {
		t.Errorf("Status = %d, want %d", o.o.Status, http.StatusTeapot)
	}
	if o.o.Code != "" {
		t.Errorf("Code = %q, want empty", o.o.Code)
	}
	if o.o.Tunnel || o.o.Intercepted {
		t.Errorf("Tunnel/Intercepted = %v/%v, want false/false", o.o.Tunnel, o.o.Intercepted)
	}
	if o.o.BytesUp != int64(len("a request body")) {
		t.Errorf("BytesUp = %d, want %d", o.o.BytesUp, len("a request body"))
	}
	if o.o.BytesDown != int64(len("a response body")) {
		t.Errorf("BytesDown = %d, want %d", o.o.BytesDown, len("a response body"))
	}
	if !strings.Contains(o.o.DialAddr, ":"+port) {
		t.Errorf("DialAddr = %q, want it to name the backend port %s", o.o.DialAddr, port)
	}
}

// An opaque CONNECT gets one Record when the tunnel ends: Tunnel true, the
// checked address, and the tunnel's byte counts.
func TestRecord_OpaqueConnectTunnel(t *testing.T) {
	store := session.New(0, 0, 0)
	defer store.Close()
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = echo.Close() })
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(c, c); _ = c.Close() }()
		}
	}()
	_, port, _ := net.SplitHostPort(echo.Addr().String())

	b := newRecordBinding()
	proxyURL := interceptProxy(t, store, b, nil)
	raw, _, resp := interceptConnect(t, proxyURL, echo.Addr().String())
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT answered %d, want 200", resp.StatusCode)
	}
	if _, err := raw.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(raw, buf); err != nil {
		t.Fatalf("read the echo: %v", err)
	}
	_ = raw.Close()

	outs := b.awaitOutcomes(t, 1)
	if len(b.snapshot()) != 1 {
		t.Fatalf("Record was called %d times, want exactly 1", len(b.snapshot()))
	}
	o := outs[0]
	if !o.o.Tunnel {
		t.Errorf("Tunnel = false, want true")
	}
	if o.o.Intercepted {
		t.Errorf("Intercepted = true, want false")
	}
	if o.o.Status != http.StatusOK {
		t.Errorf("Status = %d, want 200", o.o.Status)
	}
	if !strings.Contains(o.o.DialAddr, ":"+port) {
		t.Errorf("DialAddr = %q, want it to name the tunnel port %s", o.o.DialAddr, port)
	}
	if o.o.BytesUp != 4 || o.o.BytesDown != 4 {
		t.Errorf("bytes = %d up / %d down, want 4 / 4", o.o.BytesUp, o.o.BytesDown)
	}
}

// Each decrypted request on an intercepted connection gets one Record with
// Intercepted set and the note its Tunnel.Outbound returned; the CONNECT
// itself records nothing.
func TestRecord_DecryptedRequestsOnInterceptedTunnel(t *testing.T) {
	store := session.New(0, 0, 0)
	defer store.Close()
	origin := newInterceptOrigin(t, nil)
	tun, guestRoots := newTunnelFor(t, origin.roots)
	tun.note = "the outbound note"
	b := newRecordBinding()
	b.intercept = func(_ http.ResponseWriter, _ *http.Request, _ string, _ int, _ string) (pipeline.Tunnel, bool) {
		return tun, true
	}
	proxyURL := interceptProxy(t, store, b, func(s *Server) {
		s.Client = &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: x509.NewCertPool()}}}
	})
	raw, _, resp := interceptConnect(t, proxyURL, strings.TrimPrefix(origin.url, "https://"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT answered %d, want 200", resp.StatusCode)
	}
	tc := guestTLS(t, raw, guestRoots, "127.0.0.1")
	for _, path := range []string{"/a", "/b"} {
		r := guestGet(t, tc, origin.url+path)
		body, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if string(body) != "ok" {
			t.Errorf("GET %s: answer %q, want ok", path, body)
		}
	}

	outs := b.awaitOutcomes(t, 2)
	if len(b.snapshot()) != 2 {
		t.Fatalf("Record was called %d times, want exactly 2 (the CONNECT itself records nothing)", len(b.snapshot()))
	}
	for _, o := range outs {
		if !o.o.Intercepted {
			t.Errorf("Intercepted = false, want true")
		}
		if o.o.Tunnel {
			t.Errorf("Tunnel = true, want false")
		}
		if o.o.Status != http.StatusOK {
			t.Errorf("Status = %d, want 200", o.o.Status)
		}
		if o.o.Note != "the outbound note" {
			t.Errorf("Note = %v, want the outbound note", o.o.Note)
		}
		if !strings.HasPrefix(o.o.DialAddr, "127.0.0.1:") {
			t.Errorf("DialAddr = %q, want the tunnel's upstream address", o.o.DialAddr)
		}
	}
}

// An Intercept-refused CONNECT keeps its outcome: one Record with Tunnel set,
// the refusal's status and code, and the address the core had checked.
func TestRecord_InterceptRefusedConnect(t *testing.T) {
	store := session.New(0, 0, 0)
	defer store.Close()
	b := newRecordBinding()
	b.intercept = func(http.ResponseWriter, *http.Request, string, int, string) (pipeline.Tunnel, bool) {
		return nil, false // answers nothing: the core writes the 403
	}
	proxyURL := interceptProxy(t, store, b, nil)
	raw, _, resp := interceptConnect(t, proxyURL, "example.test:443")
	_ = raw.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("CONNECT answered %d, want the core's 403", resp.StatusCode)
	}
	outs := b.awaitOutcomes(t, 1)
	if len(b.snapshot()) != 1 {
		t.Fatalf("Record was called %d times, want exactly 1", len(b.snapshot()))
	}
	o := outs[0].o
	if !o.Tunnel || o.Intercepted {
		t.Errorf("Tunnel/Intercepted = %v/%v, want true/false", o.Tunnel, o.Intercepted)
	}
	if o.Status != http.StatusForbidden {
		t.Errorf("Status = %d, want 403", o.Status)
	}
	if o.Code != "intercept_refused" {
		t.Errorf("Code = %q, want intercept_refused", o.Code)
	}
	if o.DialAddr == "" {
		t.Errorf("DialAddr is empty, want the address the core had checked")
	}
}

// A binding that answered a refused CONNECT itself sets the outcome's Status,
// but not its Code: the core never ran refuse, so there is no refusal code to
// read, and the driver's own answer is the only attribution it gets.
func TestRecord_InterceptRefusedConnectWithBindingAnswer(t *testing.T) {
	store := session.New(0, 0, 0)
	defer store.Close()
	b := newRecordBinding()
	b.intercept = func(w http.ResponseWriter, _ *http.Request, _ string, _ int, _ string) (pipeline.Tunnel, bool) {
		http.Error(w, "the binding's own answer", http.StatusTeapot)
		return nil, false
	}
	proxyURL := interceptProxy(t, store, b, nil)
	raw, _, resp := interceptConnect(t, proxyURL, "example.test:443")
	_ = raw.Close()
	if resp.StatusCode != http.StatusTeapot {
		t.Fatalf("CONNECT answered %d, want the binding's 418", resp.StatusCode)
	}
	outs := b.awaitOutcomes(t, 1)
	o := outs[0].o
	if o.Status != http.StatusTeapot {
		t.Errorf("Status = %d, want the binding's 418", o.Status)
	}
	if o.Code != "" {
		t.Errorf("Code = %q, want empty: refuse never ran, so no code exists", o.Code)
	}
	if !o.Tunnel {
		t.Errorf("Tunnel = false, want true")
	}
}

// A request Admit refused gets no Record: the driver already wrote its own
// line for the cap.
func TestRecord_AdmitRefusalRecordsNothing(t *testing.T) {
	store := session.New(0, 0, 0)
	defer store.Close()
	b := newRecordBinding()
	b.refuse = true
	proxyURL := interceptProxy(t, store, b, nil)
	resp, err := recordProxyClient(t, proxyURL).Get("http://example.invalid/x")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("answer = %d, want the binding's 403", resp.StatusCode)
	}
	if got := len(b.snapshot()); got != 0 {
		t.Fatalf("Record was called %d times, want 0", got)
	}
}

// A request with no binding in context records nothing and panics nowhere.
func TestRecord_NoBindingIsANoOp(t *testing.T) {
	store := session.New(0, 0, 0)
	defer store.Close()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(backend.Close)
	proxyURL := interceptProxy(t, store, nil, nil)
	resp, err := recordProxyClient(t, proxyURL).Get(backend.URL + "/x")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("answer = %d, want 200", resp.StatusCode)
	}
}

// With the session store off, a tunnel and a misdirected request still get
// their Record.
func TestRecord_StoreOffStillRecords(t *testing.T) {
	origin := newInterceptOrigin(t, nil)
	tun, guestRoots := newTunnelFor(t, origin.roots)

	t.Run("tunnel", func(t *testing.T) {
		b := newRecordBinding()
		proxyURL := interceptProxy(t, nil, b, nil)
		raw, _, resp := interceptConnect(t, proxyURL, strings.TrimPrefix(origin.url, "https://"))
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("CONNECT answered %d, want 200", resp.StatusCode)
		}
		_ = raw.Close()
		outs := b.awaitOutcomes(t, 1)
		if !outs[0].o.Tunnel {
			t.Errorf("Tunnel = false, want true")
		}
	})

	t.Run("misdirected", func(t *testing.T) {
		b := newRecordBinding()
		b.intercept = func(_ http.ResponseWriter, _ *http.Request, _ string, _ int, _ string) (pipeline.Tunnel, bool) {
			return tun, true
		}
		proxyURL := interceptProxy(t, nil, b, func(s *Server) {
			s.Client = &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: x509.NewCertPool()}}}
		})
		raw, _, resp := interceptConnect(t, proxyURL, strings.TrimPrefix(origin.url, "https://"))
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("CONNECT answered %d, want 200", resp.StatusCode)
		}
		tc := guestTLS(t, raw, guestRoots, "127.0.0.1")
		// A Host that names another authority than the tunnel's: 421, and a
		// Record with the misdirected code even with the store off.
		req, _ := http.NewRequest(http.MethodGet, origin.url+"/a", nil)
		req.Host = "other.example:443"
		if err := req.Write(tc); err != nil {
			t.Fatal(err)
		}
		rsp, err := http.ReadResponse(bufio.NewReader(tc), req)
		if err != nil {
			t.Fatalf("read the answer: %v", err)
		}
		_ = rsp.Body.Close()
		if rsp.StatusCode != http.StatusMisdirectedRequest {
			t.Fatalf("answer = %d, want 421", rsp.StatusCode)
		}
		outs := b.awaitOutcomes(t, 1)
		o := outs[0]
		if o.o.Code != "misdirected_request" {
			t.Errorf("Code = %q, want misdirected_request", o.o.Code)
		}
		if o.o.Status != http.StatusMisdirectedRequest {
			t.Errorf("Status = %d, want 421", o.o.Status)
		}
	})
}

// An empty-body POST keeps its Content-Length: 0 and no Transfer-Encoding
// upstream: net/http hands a zero-length body to the handler as http.NoBody,
// and wrapping that in the byte counter would turn every empty-body
// POST/PUT/PATCH into a chunked request no upstream asked for.
func TestRecord_EmptyBodyPostKeepsZeroContentLength(t *testing.T) {
	store := session.New(0, 0, 0)
	defer store.Close()
	var (
		gotCL int64
		gotTE []string
	)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCL = r.ContentLength
		gotTE = r.TransferEncoding
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(backend.Close)

	proxyURL := interceptProxy(t, store, nil, nil)
	resp, err := recordProxyClient(t, proxyURL).Post(backend.URL+"/x", "text/plain", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("answer = %d, want 200", resp.StatusCode)
	}
	if gotCL != 0 {
		t.Errorf("backend ContentLength = %d, want 0", gotCL)
	}
	if len(gotTE) != 0 {
		t.Errorf("backend TransferEncoding = %v, want none", gotTE)
	}
}

// A CONNECT the egress allow list refuses after admission still gets its one
// Record: Tunnel set, the refusal's 403 and code, and no dial address — the
// refusal precedes any dial.
func TestRecord_EgressAllowRefusedConnect(t *testing.T) {
	store := session.New(0, 0, 0)
	defer store.Close()
	allow, err := egressallow.New([]string{"on.test:443"})
	if err != nil {
		t.Fatalf("egressallow.New: %v", err)
	}
	b := newRecordBinding()
	proxyURL := interceptProxy(t, store, b, func(s *Server) {
		s.EgressAllow = allow
	})
	raw, _, resp := interceptConnect(t, proxyURL, "off.test:443")
	_ = raw.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("CONNECT answered %d, want 403", resp.StatusCode)
	}

	outs := b.awaitOutcomes(t, 1)
	if got := len(b.snapshot()); got != 1 {
		t.Fatalf("Record was called %d times, want exactly 1", got)
	}
	o := outs[0].o
	if !o.Tunnel || o.Intercepted {
		t.Errorf("Tunnel/Intercepted = %v/%v, want true/false", o.Tunnel, o.Intercepted)
	}
	if o.Status != http.StatusForbidden {
		t.Errorf("Status = %d, want 403", o.Status)
	}
	if o.Code != "destination_denied" {
		t.Errorf("Code = %q, want destination_denied", o.Code)
	}
	if o.DialAddr != "" {
		t.Errorf("DialAddr = %q, want empty: the refusal precedes the dial", o.DialAddr)
	}
}

// A skip_hosts CONNECT gets no session rows, but its outcome is still owed:
// one Record at the tunnel's close, with the bytes it carried.
func TestRecord_SkipHostsConnectRecords(t *testing.T) {
	store := session.New(0, 0, 0)
	defer store.Close()
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = echo.Close() })
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(c, c); _ = c.Close() }()
		}
	}()
	_, port, _ := net.SplitHostPort(echo.Addr().String())
	skip, err := skiphost.New([]string{"127.0.0.1"})
	if err != nil {
		t.Fatalf("skiphost.New: %v", err)
	}
	b := newRecordBinding()
	proxyURL := interceptProxy(t, store, b, func(s *Server) {
		s.SkipHosts = skip
	})
	raw, _, resp := interceptConnect(t, proxyURL, echo.Addr().String())
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT answered %d, want 200", resp.StatusCode)
	}
	if _, err := raw.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(raw, buf); err != nil {
		t.Fatalf("read the echo: %v", err)
	}
	_ = raw.Close()

	outs := b.awaitOutcomes(t, 1)
	if got := len(b.snapshot()); got != 1 {
		t.Fatalf("Record was called %d times, want exactly 1", got)
	}
	o := outs[0].o
	if !o.Tunnel || o.Intercepted {
		t.Errorf("Tunnel/Intercepted = %v/%v, want true/false", o.Tunnel, o.Intercepted)
	}
	if o.Status != http.StatusOK {
		t.Errorf("Status = %d, want 200", o.Status)
	}
	if !strings.Contains(o.DialAddr, ":"+port) {
		t.Errorf("DialAddr = %q, want it to name the tunnel port %s", o.DialAddr, port)
	}
	if o.BytesUp != 4 || o.BytesDown != 4 {
		t.Errorf("bytes = %d up / %d down, want 4 / 4", o.BytesUp, o.BytesDown)
	}
}

// An intercepted CONNECT whose upstream dial fails still gets its one Record:
// no decrypted request exists to carry the outcome, so the CONNECT records it
// itself. noRecord is armed only once the tunnel is bridged and its requests
// take over (B4).
func TestRecord_InterceptedConnectDialFailureRecords(t *testing.T) {
	store := session.New(0, 0, 0)
	defer store.Close()
	b := newRecordBinding()
	b.intercept = func(_ http.ResponseWriter, _ *http.Request, _ string, _ int, _ string) (pipeline.Tunnel, bool) {
		return &fakeTunnel{}, true
	}
	proxyURL := interceptProxy(t, store, b, nil)
	// Port 1 on the loopback: nothing listens there, so the tunnel's upstream
	// dial fails before any TLS is spoken.
	raw, _, resp := interceptConnect(t, proxyURL, "127.0.0.1:1")
	_ = raw.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("CONNECT answered %d, want 502", resp.StatusCode)
	}

	outs := b.awaitOutcomes(t, 1)
	if got := len(b.snapshot()); got != 1 {
		t.Fatalf("Record was called %d times, want exactly 1", got)
	}
	o := outs[0].o
	if !o.Tunnel || o.Intercepted {
		t.Errorf("Tunnel/Intercepted = %v/%v, want true/false", o.Tunnel, o.Intercepted)
	}
	if o.Status != http.StatusBadGateway {
		t.Errorf("Status = %d, want 502", o.Status)
	}
	if o.Code != "upstream_unreachable" {
		t.Errorf("Code = %q, want upstream_unreachable", o.Code)
	}
}
