package tlsbridge

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/http2"
)

func TestTerminator_AgentTrustingCAHandshakes(t *testing.T) {
	src, _ := NewEphemeralSource()
	m := NewMinter(src, MinterOpts{})
	term := NewTerminator(m)

	c1, c2 := net.Pipe()
	defer func() { _ = c1.Close() }()
	defer func() { _ = c2.Close() }()

	errc := make(chan error, 1)
	go func() {
		tconn, err := term.Terminate(c2, "api.example.com", false, false)
		if err != nil {
			errc <- err
			return
		}
		_ = tconn.Close()
		errc <- nil
	}()

	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(src.CACertPEM())
	client := tls.Client(c1, &tls.Config{ServerName: "api.example.com", RootCAs: pool, NextProtos: []string{"h2", "http/1.1"}})
	if err := client.Handshake(); err != nil {
		t.Fatalf("client handshake failed (agent should trust minted leaf): %v", err)
	}
	if alpn := client.ConnectionState().NegotiatedProtocol; alpn != "h2" && alpn != "http/1.1" {
		t.Errorf("unexpected ALPN %q", alpn)
	}
	// Close the client's underlying pipe before reading <-errc so the
	// server's tconn.Close() close_notify write unblocks immediately
	// (with io.ErrClosedPipe) instead of stalling on its 5s write
	// deadline against a non-reading net.Pipe peer. The deferred
	// c1.Close() still runs (closing twice is harmless).
	_ = c1.Close()
	if err := <-errc; err != nil {
		t.Fatalf("terminator: %v", err)
	}
}

// TestServeConn_HTTP11KeepAlive drives two sequential HTTP/1.1 requests over a
// single terminated TLS conn, proving ServeConn keeps the conn alive between
// requests (the oneConnListener path).
func TestServeConn_HTTP11KeepAlive(t *testing.T) {
	src, _ := NewEphemeralSource()
	m := NewMinter(src, MinterOpts{})
	term := NewTerminator(m)

	c1, c2 := net.Pipe()
	defer func() { _ = c1.Close() }()
	defer func() { _ = c2.Close() }()

	var hits int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("ok"))
	})

	// Server side: terminate, then serve with keep-alive.
	go func() {
		tconn, err := term.Terminate(c2, "api.example.com", false, false)
		if err != nil {
			return
		}
		ServeConn(tconn, handler)
	}()

	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(src.CACertPEM())
	// Force http/1.1 so we exercise the oneConnListener keep-alive path.
	client := tls.Client(c1, &tls.Config{ServerName: "api.example.com", RootCAs: pool, NextProtos: []string{"http/1.1"}})
	if err := client.Handshake(); err != nil {
		t.Fatalf("client handshake failed: %v", err)
	}
	if alpn := client.ConnectionState().NegotiatedProtocol; alpn != "http/1.1" {
		t.Fatalf("expected http/1.1, got %q", alpn)
	}

	br := bufio.NewReader(client)
	for i := 0; i < 2; i++ {
		req, _ := http.NewRequest(http.MethodGet, "https://api.example.com/", nil)
		// Default keep-alive (no Connection: close) so the server reuses the conn.
		if err := req.Write(client); err != nil {
			t.Fatalf("request %d write: %v", i, err)
		}
		resp, err := http.ReadResponse(br, req)
		if err != nil {
			t.Fatalf("request %d read response: %v", i, err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d status %d", i, resp.StatusCode)
		}
		// Fully drain and close the body so the reader is positioned at the
		// start of the next response (chunked encoding leaves a trailer).
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}

	if got := atomic.LoadInt32(&hits); got != 2 {
		t.Fatalf("expected handler to be hit twice on one conn, got %d", got)
	}
}

// ServeConnIdle closes a connection left idle before its first request or
// between requests, on both the HTTP/1.1 and the h2 path, and returns. A case
// that sends a request sets a long header bound, so only idle can close it.
func TestServeConnIdle_ClosesIdleConn(t *testing.T) {
	src, _ := NewEphemeralSource()
	term := NewTerminator(NewMinter(src, MinterOpts{}))
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(src.CACertPEM())
	ok := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})

	for _, tc := range []struct {
		proto, sends string
		header       time.Duration
	}{
		{"http/1.1", "nothing", 0}, // ServeConnIdle's own header bound
		{"http/1.1", "a request", time.Hour},
		{"h2", "the preface", time.Hour},
	} {
		proto := tc.proto
		t.Run(proto+" after "+tc.sends, func(t *testing.T) {
			c1, c2 := net.Pipe()
			defer func() { _ = c1.Close() }()
			served := make(chan struct{})
			go func() {
				defer close(served)
				if tconn, err := term.Terminate(c2, "api.example.com", false, false); err == nil {
					if tc.header == 0 {
						ServeConnIdle(tconn, ok, time.Millisecond)
					} else {
						serveConn(tconn, ok, time.Millisecond, tc.header)
					}
				}
			}()
			client := tls.Client(c1, &tls.Config{ServerName: "api.example.com", RootCAs: pool, NextProtos: []string{proto}})
			if err := client.Handshake(); err != nil {
				t.Fatal(err)
			}
			drained := make(chan struct{})
			switch {
			case tc.sends == "nothing":
				go func() { _, _ = io.Copy(io.Discard, client); close(drained) }()
			case proto == "h2":
				// The h2 idle clock starts once the client preface is read. An idle
				// server says GOAWAY and waits for the client to hang up.
				go func() {
					defer close(drained)
					fr := http2.NewFramer(nil, client)
					for {
						f, err := fr.ReadFrame()
						if err != nil {
							return
						}
						if ga, ok := f.(*http2.GoAwayFrame); ok {
							if ga.ErrCode != http2.ErrCodeNo {
								t.Errorf("GOAWAY %v, want NO_ERROR for an idle close", ga.ErrCode)
							}
							_ = c1.Close()
						}
					}
				}()
				_, _ = io.WriteString(client, http2.ClientPreface)
				_ = http2.NewFramer(client, nil).WriteSettings()
			default:
				// The HTTP/1.1 idle clock starts after a response.
				req, _ := http.NewRequest(http.MethodGet, "https://api.example.com/", nil)
				_ = req.Write(client)
				br := bufio.NewReader(client)
				resp, err := http.ReadResponse(br, req)
				if err != nil {
					t.Fatal(err)
				}
				_ = resp.Body.Close()
				go func() { _, _ = io.Copy(io.Discard, br); close(drained) }()
			}
			<-drained
			<-served
		})
	}
}

// With exactSNI, the SNI must name the host Terminate was given, as DNS compares
// names; an absent SNI mints for that host.
func TestTerminator_ExactSNI(t *testing.T) {
	src, _ := NewEphemeralSource()
	term := NewTerminator(NewMinter(src, MinterOpts{}))
	for _, tc := range []struct {
		sni     string
		refused bool
	}{
		{"evil.test", true},
		{"API.Example.com.", false},
		{"", false},
	} {
		c1, c2 := net.Pipe()
		errc := make(chan error, 1)
		go func() {
			tconn, err := term.Terminate(c2, "api.example.com", true, false)
			if err == nil {
				_ = tconn.Close()
			}
			_ = c2.Close()
			errc <- err
		}()
		client := tls.Client(c1, &tls.Config{ServerName: tc.sni, InsecureSkipVerify: true})
		cerr := client.Handshake()
		_ = c1.Close()
		serr := <-errc
		if tc.refused {
			if cerr == nil || !errors.Is(serr, ErrSNIMismatch) {
				t.Errorf("SNI %q: client err %v, server err %v, want a refusal with ErrSNIMismatch", tc.sni, cerr, serr)
			}
			continue
		}
		if cerr != nil || serr != nil {
			t.Errorf("SNI %q: client err %v, server err %v, want a handshake", tc.sni, cerr, serr)
		}
	}
}

// --- TerminateGuest (bound-tunnel guest termination) ---

// TerminateGuest enforces the bound-tunnel SNI rule, stricter than Terminate's
// exactSNI: an empty SNI is acceptable only when the CONNECT target is an IP
// literal, because for a name there is no way to tell which host the guest
// thinks it is reaching.
func TestTerminateGuest_SNI(t *testing.T) {
	src, _ := NewEphemeralSource()
	m := NewMinter(src, MinterOpts{})
	var minted atomic.Value // string: the name Certificate was called with
	cert := func(host string) (*tls.Certificate, error) {
		minted.Store(host)
		return m.GetCertificateForHost(host)
	}
	for _, tc := range []struct {
		name, host, sni string
		refused         bool
		wantName        string // the name the leaf was minted for, when not refused
	}{
		{"matching SNI", "api.example.com", "api.example.com", false, "api.example.com"},
		{"SNI for another host", "api.example.com", "evil.test", true, ""},
		{"empty SNI for a name", "api.example.com", "", true, ""},
		{"empty SNI for an IP literal", "10.0.0.5", "", false, "10.0.0.5"},
		{"empty SNI for an IP literal with port", "10.0.0.5:443", "", false, "10.0.0.5"},
		// A Go client sends no SNI for an IP literal, so the port-stripping of the
		// SNI rule needs a name: SNI "api.example.com" against host:port.
		{"SNI naming the port-stripped host", "api.example.com:443", "api.example.com", false, "api.example.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c1, c2 := net.Pipe()
			defer func() { _ = c1.Close() }()
			errc := make(chan error, 1)
			go func() {
				tconn, err := TerminateGuest(c2, tc.host, GuestTLSOptions{
					Certificate: cert, NextProtos: []string{"http/1.1"}, MinVersion: tls.VersionTLS12,
				})
				if err == nil {
					_ = tconn.Close()
				}
				_ = c2.Close()
				errc <- err
			}()
			client := tls.Client(c1, &tls.Config{ServerName: tc.sni, InsecureSkipVerify: true, MinVersion: tls.VersionTLS12})
			cerr := client.Handshake()
			_ = c1.Close()
			serr := <-errc
			if tc.refused {
				if cerr == nil || !errors.Is(serr, ErrSNIMismatch) {
					t.Errorf("client err %v, server err %v, want a refusal with ErrSNIMismatch", cerr, serr)
				}
				return
			}
			if cerr != nil || serr != nil {
				t.Errorf("client err %v, server err %v, want a handshake", cerr, serr)
			}
			if got, _ := minted.Load().(string); got != tc.wantName {
				t.Errorf("leaf minted for %q, want %q: a port must not reach the minted name", got, tc.wantName)
			}
		})
	}
}

// MinVersion is honored: a guest that cannot reach it does not handshake.
func TestTerminateGuest_MinVersion(t *testing.T) {
	src, _ := NewEphemeralSource()
	m := NewMinter(src, MinterOpts{})
	c1, c2 := net.Pipe()
	defer func() { _ = c1.Close() }()
	errc := make(chan error, 1)
	go func() {
		_, err := TerminateGuest(c2, "api.example.com", GuestTLSOptions{
			Certificate: m.GetCertificateForHost, NextProtos: []string{"http/1.1"},
			MinVersion: tls.VersionTLS13,
		})
		_ = c2.Close()
		errc <- err
	}()
	client := tls.Client(c1, &tls.Config{
		ServerName: "api.example.com", InsecureSkipVerify: true,
		MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12,
	})
	if err := client.Handshake(); err == nil {
		t.Error("a TLS 1.2-only guest handshaked against MinVersion TLS 1.3")
	}
	<-errc
}
