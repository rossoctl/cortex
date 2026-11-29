package main

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The guard table and the heap-profile shape are pprofx.RegisterPprof's, pinned
// in its own package. This pins the viewer's wiring of it: pprofMux must mount
// the guarded surface, not an empty mux — a loopback Host is answered with a
// real profile and a rebound one with the guard's 403.
func TestPprofMuxMountsTheGuardedSurface(t *testing.T) {
	handler := pprofMux()

	req := httptest.NewRequest(http.MethodGet, "/debug/pprof/heap", nil)
	req.Host = "127.0.0.1:47603"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if resp := w.Result(); resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/octet-stream" {
		t.Errorf("GET /debug/pprof/heap on a loopback Host = %d %q, want 200 application/octet-stream",
			resp.StatusCode, resp.Header.Get("Content-Type"))
	}

	req = httptest.NewRequest(http.MethodGet, "/debug/pprof/heap", nil)
	req.Host = "evil.example:47603"
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Result().StatusCode != http.StatusForbidden {
		t.Errorf("GET /debug/pprof/heap on a rebound Host = %d, want 403", w.Result().StatusCode)
	}
}

// startPprof must land on loopback or refuse: the Host and Origin guards stop
// browsers, not a curl that sets Host: localhost, so a bind on every interface
// (":47603", "0.0.0.0:47603") would hand the heap — the session content the
// viewer is displaying — to anyone on the network. Checked on the resolved
// address, not the string, so a name that resolves to loopback still works.
//
// An empty host or a literal non-loopback IP is refused before any bind: the
// listen seam fails the test if it is reached, so this test never opens a
// socket on every interface (which, on Windows, raises a firewall prompt).
func TestStartPprofRefusesANonLoopbackBind(t *testing.T) {
	orig := pprofListen
	t.Cleanup(func() { pprofListen = orig })
	pprofListen = func(_ string, a *net.TCPAddr) (net.Listener, error) {
		t.Errorf("startPprof bound %s before refusing it", a)
		return nil, errors.New("not bound")
	}
	for _, addr := range []string{
		"0.0.0.0:0", ":0", ":47603", "[::]:0", "[::%1]:0", "[::ffff:0.0.0.0]:0",
		"192.0.2.1:0", "[2001:db8::1]:0",
	} {
		// The pre-bind refusal's own words: the backstop after a bind ("did not land on a
		// loopback address") names loopback too, so "loopback" alone would pass without the check.
		if _, _, err := startPprof(addr); err == nil || !strings.Contains(err.Error(), "is not a loopback address") {
			t.Errorf("startPprof on %s = %v, want the refusal before the bind", addr, err)
		}
	}
}

// The literal loopback addresses, v4 and v6, still bind and serve.
func TestStartPprofAcceptsLoopbackLiterals(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:0", "[::1]:0"} {
		bound, stop, err := startPprof(addr)
		if err != nil {
			if addr == "[::1]:0" && !strings.Contains(err.Error(), "loopback") { // no IPv6 here: a socket or bind error
				t.Logf("no IPv6 loopback on this machine: %v", err)
				continue
			}
			t.Errorf("startPprof on %s: %v", addr, err)
			continue
		}
		stop()
		host, port, err := net.SplitHostPort(bound)
		if ip := net.ParseIP(host); err != nil || port == "0" || ip == nil || !ip.IsLoopback() {
			t.Errorf("startPprof on %s bound %q, want a loopback host with a real port", addr, bound)
		}
	}
}

// The other half of "checked on the bound address, not the string": a name
// that is not a loopback literal still binds, because the check runs on what
// the listener landed on. Asserted on the parsed address rather than a 127.
// prefix — localhost:0 may bind [::1] on a v6-first stack, which is loopback
// too. A check on the input string (say HasPrefix "127.0.0.1") fails red here.
func TestStartPprofAcceptsANameThatResolvesToLoopback(t *testing.T) {
	bound, stop, err := startPprof("localhost:0")
	if err != nil {
		t.Fatalf("startPprof on localhost:0: %v", err)
	}
	defer stop()
	host, port, err := net.SplitHostPort(bound)
	if err != nil || port == "0" {
		t.Fatalf("bound address = %q, want a loopback host with the :0 resolved", bound)
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		t.Errorf("bound host %q is not a loopback address", host)
	}
}

// startPprof serves pprofMux, never DefaultServeMux (a nil Handler would) —
// pinned end to end over a real socket, which is also what makes the :0
// announce honest: the returned address is the one bound, port resolved.
func TestStartPprofServesTheGuardedMux(t *testing.T) {
	bound, stop, err := startPprof("127.0.0.1:0")
	if err != nil {
		t.Fatalf("startPprof on 127.0.0.1:0: %v", err)
	}
	defer stop()
	if strings.HasSuffix(bound, ":0") || !strings.HasPrefix(bound, "127.0.0.1:") {
		t.Errorf("bound address = %q, want 127.0.0.1:<real port>", bound)
	}

	for _, tc := range []struct {
		name string
		host string
		want int
	}{
		{"rebound Host", "evil.example", http.StatusForbidden},
		{"loopback Host", "127.0.0.1", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, "http://"+bound+"/debug/pprof/heap", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Host = tc.host
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Errorf("GET /debug/pprof/heap Host %q = %d, want %d", tc.host, resp.StatusCode, tc.want)
			}
		})
	}
}
