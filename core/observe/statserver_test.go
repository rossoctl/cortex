package observe

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/auth"
	"github.com/rossoctl/cortex/core/config"
)

func newTestConfig() *config.Config {
	return &config.Config{
		Mode: "proxy-sidecar",
		Listener: config.ListenerConfig{
			ForwardProxyAddr:    ":15123",
			ReverseProxyAddr:    ":15124",
			ReverseProxyBackend: "http://localhost:8080",
		},
		Stats: config.StatsConfig{
			StatsAddress: ":9093",
		},
	}
}

func serveMux(cfg *config.Config, stats *auth.Stats) http.Handler {
	// Provider closes over a fixed Stats so the tests can control
	// what /stats returns. Production callers pass a provider that
	// merges per-plugin Stats at request time; see main.go's
	// statsProvider closure.
	s := NewStatServer(":0", func() *config.Config { return cfg }, func() *auth.Stats { return stats })
	return s.server.Handler
}

func TestRootHandler(t *testing.T) {
	handler := serveMux(newTestConfig(), auth.NewStats())
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	resp := w.Result()
	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", resp.StatusCode)
	}
	html := string(body)
	if !strings.Contains(html, "/config") {
		t.Error("root page missing /config link")
	}
	if !strings.Contains(html, "/stats") {
		t.Error("root page missing /stats link")
	}
}

// The /config endpoint rendering today emits the runtime config
// verbatim. Per-plugin config subtrees are opaque json.RawMessage
// blobs; operators are expected to keep secrets out of the runtime
// YAML (reference file paths like client_secret_file instead). A
// future redaction pass can walk known-sensitive plugin fields, but
// is not in this PR's scope.
func TestConfigEndpointShape(t *testing.T) {
	cfg := newTestConfig()
	handler := serveMux(cfg, auth.NewStats())

	req := httptest.NewRequest(http.MethodGet, "/config", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /config status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}

	var got config.Config
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatalf("decode config response: %v", err)
	}
	if got.Mode != cfg.Mode {
		t.Errorf("Mode = %q, want %q", got.Mode, cfg.Mode)
	}
	if got.Stats.StatsAddress != cfg.Stats.StatsAddress {
		t.Errorf("Stats.StatsAddress = %q, want %q", got.Stats.StatsAddress, cfg.Stats.StatsAddress)
	}
}

func TestStatsEndpointEmptyStats(t *testing.T) {
	stats := auth.NewStats()
	handler := serveMux(newTestConfig(), stats)

	req := httptest.NewRequest(http.MethodGet, "/stats", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /stats status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}

	body, _ := io.ReadAll(resp.Body)
	var got map[string]map[string]int
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("stats endpoint returned invalid JSON: %v: %s", err, body)
	}

	for _, key := range []string{"inbound_approvals", "inbound_denials", "outbound_approvals", "outbound_denials"} {
		if _, ok := got[key]; !ok {
			t.Errorf("missing key %q in stats response", key)
		}
	}
}

func TestNewStatServerCustomAddr(t *testing.T) {
	s := NewStatServer("127.0.0.1:8888", func() *config.Config { return newTestConfig() }, func() *auth.Stats { return auth.NewStats() })
	if s.server.Addr != "127.0.0.1:8888" {
		t.Errorf("server.Addr = %q, want 127.0.0.1:8888", s.server.Addr)
	}
}

// Close is the stop a local install uses: it releases the port at once rather than
// waiting on requests in flight, so the proxy replacing this one can bind it.
func TestStatServerClose_ReleasesItsPort(t *testing.T) {
	s := NewStatServer(":0", func() *config.Config { return newTestConfig() }, func() *auth.Stats { return auth.NewStats() })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	served := make(chan error, 1)
	go func() { served <- s.Serve(ln) }()

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := <-served; err != http.ErrServerClosed {
		t.Errorf("Serve returned %v, want http.ErrServerClosed", err)
	}
	again, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("port still held after Close: %v", err)
	}
	_ = again.Close()
}

func TestStatServer_TLSBridgeUnread(t *testing.T) {
	served := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"programs":[],"hosts":[]}`)) })
	s := NewStatServer(":0", func() *config.Config { return newTestConfig() }, func() *auth.Stats { return auth.NewStats() },
		WithTLSBridgeUnread(served))
	w := httptest.NewRecorder()
	s.server.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/tls-bridge/unread", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"programs"`) {
		t.Errorf("GET /tls-bridge/unread = %d %q", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	s.server.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(w.Body.String(), "/tls-bridge/unread") {
		t.Error("the index does not link /tls-bridge/unread")
	}

	// Without the option there is no such endpoint: the index page must not answer for it.
	bare := serveMux(newTestConfig(), auth.NewStats())
	w = httptest.NewRecorder()
	bare.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/tls-bridge/unread", nil))
	if strings.Contains(w.Body.String(), `"programs"`) {
		t.Error("a server built without the option served the report")
	}
}

func serveMuxOpts(cfg *config.Config, stats *auth.Stats, opts ...Option) http.Handler {
	s := NewStatServer(":0", func() *config.Config { return cfg }, func() *auth.Stats { return stats }, opts...)
	return s.server.Handler
}

// WithPprof mounts Go's net/http/pprof handlers. The profiles expose the
// process's internals, so it must be possible to build the server without
// them, which is the default.
func TestStatServerPprofOffByDefault(t *testing.T) {
	handler := serveMux(newTestConfig(), auth.NewStats())
	req := httptest.NewRequest(http.MethodGet, "/debug/pprof/heap", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	resp := w.Result()
	body, _ := io.ReadAll(resp.Body)
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("GET /debug/pprof/heap without WithPprof served %q, want the HTML index", ct)
	}
	if strings.Contains(string(body), "/debug/pprof/") {
		t.Error("index page links /debug/pprof/ without WithPprof")
	}
}

func TestStatServerPprofServesProfiles(t *testing.T) {
	handler := serveMuxOpts(newTestConfig(), auth.NewStats(), WithPprof(true))
	req := httptest.NewRequest(http.MethodGet, "/debug/pprof/heap", nil)
	req.Host = "localhost:47802" // a loopback Host, as a local client sends
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	resp := w.Result()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /debug/pprof/heap status = %d, want 200", resp.StatusCode)
	}
	// A gzip stream is what pprof serves; the HTML index or an error page is not.
	if len(body) < 2 || body[0] != 0x1f || body[1] != 0x8b {
		t.Error("GET /debug/pprof/heap did not return a gzip profile stream")
	}
}

// /debug/pprof/block and /mutex answer 200 but stay empty forever unless the
// runtime is told to record contention — the handlers exist either way. WithPprof
// turns the recorders on with the handlers, so the endpoints can show something.
func TestStatServerPprofEnablesContentionProfiles(t *testing.T) {
	handler := serveMuxOpts(newTestConfig(), auth.NewStats(), WithPprof(true))

	// Mutex has a getter; block does not, so block is proven by recording one
	// event: at an unbuffered rendezvous whichever side arrives first waits, and
	// at rate 0 that wait would never reach the profile. done orders the
	// sender's record before the read.
	ch, done := make(chan struct{}), make(chan struct{})
	go func() { ch <- struct{}{}; close(done) }()
	<-ch
	<-done

	req := httptest.NewRequest(http.MethodGet, "/debug/pprof/block?debug=1", nil)
	req.Host = "localhost:47802" // a loopback Host, as a local client sends
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	// The blocked receive's stack names this test; an empty profile carries only
	// the header lines.
	if !strings.Contains(w.Body.String(), "TestStatServerPprofEnablesContentionProfiles") {
		t.Error("a blocked channel operation is absent from /debug/pprof/block: the recorder is off")
	}
	if prev := runtime.SetMutexProfileFraction(1); prev == 0 {
		t.Error("WithPprof left mutex profiling off: /debug/pprof/mutex would stay empty")
	}
}

// A page can rebind a DNS name to 127.0.0.1 and have a browser read a loopback
// port, so the profiles refuse any Host that is not exactly loopback — the same
// defense as the session API's erase guards.
func TestStatServerPprofRefusesReboundHost(t *testing.T) {
	handler := serveMuxOpts(newTestConfig(), auth.NewStats(), WithPprof(true))
	for _, host := range []string{"evil.example:47802", "127.0.0.1.evil.example", "[::1].evil.example"} {
		req := httptest.NewRequest(http.MethodGet, "/debug/pprof/heap", nil)
		req.Host = host
		w := httptest.NewRecorder()

		handler.ServeHTTP(w, req)

		if w.Result().StatusCode != http.StatusForbidden {
			t.Errorf("GET /debug/pprof/heap with Host %q = %d, want 403", host, w.Result().StatusCode)
		}
	}
	// The loopback names themselves still pass.
	for _, host := range []string{"localhost:47802", "127.0.0.1:47802", "[::1]:47802"} {
		req := httptest.NewRequest(http.MethodGet, "/debug/pprof/heap", nil)
		req.Host = host
		w := httptest.NewRecorder()

		handler.ServeHTTP(w, req)

		if w.Result().StatusCode != http.StatusOK {
			t.Errorf("GET /debug/pprof/heap with Host %q = %d, want 200", host, w.Result().StatusCode)
		}
	}
}

// The Host check alone does not stop a browser: a simple no-cors GET from a
// page carries a loopback Host and no preflight. Browsers always send Origin,
// so its presence is the refusal — the erase guards' third check.
func TestStatServerPprofRefusesBrowserOrigin(t *testing.T) {
	handler := serveMuxOpts(newTestConfig(), auth.NewStats(), WithPprof(true))
	req := httptest.NewRequest(http.MethodGet, "/debug/pprof/heap", nil)
	req.Host = "127.0.0.1:47802"
	req.Header.Set("Origin", "https://evil.example")
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	if w.Result().StatusCode != http.StatusForbidden {
		t.Errorf("GET /debug/pprof/heap with Origin = %d, want 403", w.Result().StatusCode)
	}
}

// /config can hold a secret under a key name redact does not know, so with
// WithLoopbackOnly every route refuses a rebound Host and a browser Origin.
func TestStatServerLoopbackOnlyGuardsEveryRoute(t *testing.T) {
	handler := serveMuxOpts(newTestConfig(), auth.NewStats(), WithLoopbackOnly(true))
	for _, path := range []string{"/", "/config", "/stats"} {
		for _, tc := range []struct {
			host, origin string
			want         int
		}{
			{"evil.example:47602", "", http.StatusForbidden},
			{"127.0.0.1:47602", "https://evil.example", http.StatusForbidden},
			{"localhost:47602", "", http.StatusOK},
		} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Host = tc.host
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Errorf("GET %s Host %q Origin %q = %d, want %d", path, tc.host, tc.origin, w.Code, tc.want)
			}
		}
	}
	// Off (a cluster deployment): a pod's own name is a fine Host.
	req := httptest.NewRequest(http.MethodGet, "/config", nil)
	req.Host = "weather-agent.team1.svc:9093"
	w := httptest.NewRecorder()
	serveMuxOpts(newTestConfig(), auth.NewStats()).ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("GET /config with a pod Host and no WithLoopbackOnly = %d, want 200", w.Code)
	}
}

// The bridge CA's certificate is served for a client that can reach the proxy but cannot
// read ca_dir (a sandboxed agent). The certificate, and nothing else: not the key.
func TestStatServer_TLSBridgeCA(t *testing.T) {
	pem := []byte("-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n")
	h := serveMuxOpts(newTestConfig(), auth.NewStats(), WithTLSBridgeCA(pem))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, TLSBridgeCAPath, nil))
	if w.Code != http.StatusOK || w.Body.String() != string(pem) {
		t.Errorf("GET %s = %d %q, want 200 and the PEM", TLSBridgeCAPath, w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/x-pem-file" {
		t.Errorf("Content-Type = %q", ct)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, TLSBridgeCAPath, nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST %s = %d, want 405", TLSBridgeCAPath, w.Code)
	}

	// Without the option the path falls to the index page, as every unknown path does.
	// That is why the client parses what it gets rather than trusting a 200.
	w = httptest.NewRecorder()
	serveMux(newTestConfig(), auth.NewStats()).ServeHTTP(w, httptest.NewRequest(http.MethodGet, TLSBridgeCAPath, nil))
	if strings.Contains(w.Body.String(), "BEGIN CERTIFICATE") {
		t.Error("a server built without the option served a certificate")
	}
}

// The fingerprint lets a client with a CA of its own learn whether that CA is the one in
// force without fetching this one.
func TestStatServer_TLSBridgeCAFingerprint(t *testing.T) {
	_, _, certPEM := newSelfSignedForTest(t)
	h := serveMuxOpts(newTestConfig(), auth.NewStats(), WithTLSBridgeCA(certPEM))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, TLSBridgeCAFingerprintPath, nil))
	want := CAFingerprint(certPEM)
	if len(want) != 64 {
		t.Fatalf("CAFingerprint = %q, want 64 hex characters", want)
	}
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != want {
		t.Errorf("GET %s = %d %q, want %s", TLSBridgeCAFingerprintPath, w.Code, w.Body.String(), want)
	}
	if CAFingerprint([]byte("not a certificate")) != "" {
		t.Error("CAFingerprint of something that is not a certificate is not empty")
	}
}

func newSelfSignedForTest(t *testing.T) (*x509.Certificate, *ecdsa.PrivateKey, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return cert, key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}
