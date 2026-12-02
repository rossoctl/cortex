package upstreamproxy

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// fakeParent listens on 127.0.0.1:0. For each conn it reads the CONNECT
// request, sends reply, then echoes the rest of the stream.
func fakeParent(t *testing.T, reply string) (addr string, gotTarget <-chan string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	targets := make(chan string, 4)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				br := bufio.NewReader(c)
				req, err := http.ReadRequest(br)
				if err != nil {
					return
				}
				targets <- req.Method + " " + req.Host
				if _, err := io.WriteString(c, reply); err != nil {
					return
				}
				_, _ = io.Copy(c, br)
			}(c)
		}
	}()
	return ln.Addr().String(), targets
}

func newParent(t *testing.T, raw string, env map[string]string) *Parent {
	t.Helper()
	p, err := New(raw, func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDialTunnel_Echo(t *testing.T) {
	addr, targets := fakeParent(t, "HTTP/1.1 200 Connection established\r\n\r\n")
	p := newParent(t, "http://"+addr, nil)
	c, err := p.DialTunnel("example.test:443", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if got := <-targets; got != "CONNECT example.test:443" {
		t.Fatalf("parent saw %q", got)
	}
	if _, err := io.WriteString(c, "ping"); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(c, buf); err != nil {
		t.Fatal(err)
	}
	if string(buf) != "ping" {
		t.Fatalf("echo = %q", buf)
	}
}

func TestDialTunnel_Refused(t *testing.T) {
	addr, _ := fakeParent(t, "HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n")
	p := newParent(t, "http://"+addr, nil)
	c, err := p.DialTunnel("example.test:443", 5*time.Second)
	if err == nil {
		c.Close()
		t.Fatal("want error")
	}
	if !strings.Contains(err.Error(), "upstream proxy") || !strings.Contains(err.Error(), "403") {
		t.Fatalf("err = %v", err)
	}
}

func TestDialTunnel_GarbageBeforeStatus(t *testing.T) {
	addr, _ := fakeParent(t, "hello\r\n")
	p := newParent(t, "http://"+addr, nil)
	c, err := p.DialTunnel("example.test:443", 5*time.Second)
	if err == nil {
		c.Close()
		t.Fatal("want error")
	}
	if !strings.Contains(err.Error(), "upstream proxy "+addr) {
		t.Fatalf("err = %v", err)
	}
}

func TestDialTunnel_KeepsBytesAfterThe200(t *testing.T) {
	addr, _ := fakeParent(t, "HTTP/1.1 200 OK\r\n\r\nBANNER")
	p := newParent(t, "http://"+addr, nil)
	c, err := p.DialTunnel("example.test:443", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// A hang guard only: a lost banner must fail the test, not block it.
	if err := c.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 6)
	if _, err := io.ReadFull(c, buf); err != nil {
		t.Fatal(err)
	}
	if string(buf) != "BANNER" {
		t.Fatalf("read %q", buf)
	}
}

func TestParent_LoopbackNeverProxied(t *testing.T) {
	p := newParent(t, "http://parent.test:3128", map[string]string{"NO_PROXY": ""})
	for _, hp := range []string{"127.0.0.1:80", "[::1]:443", "localhost:8080", "api.localhost:443"} {
		if !p.Bypass(hp) {
			t.Errorf("Bypass(%q) = false", hp)
		}
		req, _ := http.NewRequest("GET", "http://"+hp+"/", nil)
		if u, err := p.Proxy(req); err != nil || u != nil {
			t.Errorf("Proxy(%q) = %v, %v", hp, u, err)
		}
	}
	if p.Bypass("example.test:443") {
		t.Error("Bypass(example.test:443) = true")
	}
	req, _ := http.NewRequest("GET", "http://example.test/", nil)
	if u, err := p.Proxy(req); err != nil || u == nil || u.Host != "parent.test:3128" {
		t.Errorf("Proxy(example.test) = %v, %v", u, err)
	}
}

func TestParent_NoProxyPatterns(t *testing.T) {
	cases := []struct {
		name   string
		env    map[string]string
		target string
		bypass bool
	}{
		{"wildcard suffix", map[string]string{"NO_PROXY": "*.internal"}, "api.internal:443", true},
		{"wildcard suffix other host", map[string]string{"NO_PROXY": "*.internal"}, "example.test:443", false},
		{"star", map[string]string{"NO_PROXY": "*"}, "example.test:443", true},
		{"lowercase when upper empty", map[string]string{"no_proxy": "*.internal"}, "api.internal:443", true},
		{"upper wins", map[string]string{"NO_PROXY": "other.test", "no_proxy": "*.internal"}, "api.internal:443", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newParent(t, "http://parent.test:3128", tc.env)
			if got := p.Bypass(tc.target); got != tc.bypass {
				t.Fatalf("Bypass(%q) = %v, want %v", tc.target, got, tc.bypass)
			}
		})
	}
}

func TestParent_ReadsEnvOnce(t *testing.T) {
	calls := 0
	p, err := New("http://parent.test:3128", func(string) string { calls++; return "" })
	if err != nil {
		t.Fatal(err)
	}
	if calls < 1 || calls > 2 {
		t.Fatalf("New made %d getenv calls", calls)
	}
	calls = 0
	p.Bypass("example.test:443")
	req, _ := http.NewRequest("GET", "http://example.test/", nil)
	_, _ = p.Proxy(req)
	if calls != 0 {
		t.Fatalf("%d getenv calls after New", calls)
	}
}

func TestParent_DialContextSkipsGuardForParent(t *testing.T) {
	addr, _ := fakeParent(t, "HTTP/1.1 200 OK\r\n\r\n")
	p := newParent(t, "http://"+addr, nil)
	if p.Addr() != addr {
		t.Fatalf("Addr() = %q, want %q", p.Addr(), addr)
	}
	var guarded []string
	errGuard := errors.New("guard")
	dial := p.DialContext(func(_ context.Context, _, a string) (net.Conn, error) {
		guarded = append(guarded, a)
		return nil, errGuard
	})
	c, err := dial(context.Background(), "tcp", addr)
	if err != nil {
		t.Fatalf("dial parent: %v", err)
	}
	c.Close()
	if len(guarded) != 0 {
		t.Fatalf("guard called for parent: %v", guarded)
	}
	if _, err := dial(context.Background(), "tcp", "example.test:443"); !errors.Is(err, errGuard) {
		t.Fatalf("dial other: %v", err)
	}
	if len(guarded) != 1 || guarded[0] != "example.test:443" {
		t.Fatalf("guarded = %v", guarded)
	}
}
