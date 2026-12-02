// Package upstreamproxy sends Cortex's own egress through a parent HTTP
// proxy (listener.upstream_proxy). The forward proxy, the TLS bridge client
// and cmd/cortex use it. It is a separate package so that tlsbridge does not
// import forwardproxy.
package upstreamproxy

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/http/httpproxy"
)

// Parent is a parent HTTP proxy. A nil *Parent is not valid. Callers keep
// a nil pointer to mean "no parent".
type Parent struct {
	url   *url.URL
	addr  string
	proxy func(*url.URL) (*url.URL, error)
}

// New builds a Parent from raw, the validated listener.upstream_proxy value.
// It reads NO_PROXY, else no_proxy, through getenv one time only.
func New(raw string, getenv func(string) string) (*Parent, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("upstream proxy %q: %w", raw, err)
	}
	if _, _, err := net.SplitHostPort(u.Host); err != nil {
		return nil, fmt.Errorf("upstream proxy %q: %w", raw, err)
	}
	noProxy := getenv("NO_PROXY")
	if noProxy == "" {
		noProxy = getenv("no_proxy")
	}
	return &Parent{
		url:   u,
		addr:  u.Host,
		proxy: (&httpproxy.Config{HTTPProxy: raw, HTTPSProxy: raw, NoProxy: noProxy}).ProxyFunc(),
	}, nil
}

// Addr returns the parent host:port.
func (p *Parent) Addr() string { return p.addr }

// Proxy is for http.Transport.Proxy. It returns nil for a loopback IP,
// localhost and *.localhost, whatever NO_PROXY says.
func (p *Parent) Proxy(req *http.Request) (*url.URL, error) {
	return p.proxyFor(req.URL)
}

// Bypass reports whether a connection to hostport goes direct.
func (p *Parent) Bypass(hostport string) bool {
	u, err := p.proxyFor(&url.URL{Scheme: "https", Host: hostport})
	return err == nil && u == nil
}

func (p *Parent) proxyFor(u *url.URL) (*url.URL, error) {
	host := strings.ToLower(u.Hostname())
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return nil, nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil, nil
	}
	return p.proxy(u)
}

// DialTunnel opens a CONNECT tunnel to target through the parent. timeout
// bounds the dial and the handshake. Bytes that the parent sends after the
// 200 header block are tunnel bytes, and the returned conn yields them first.
func (p *Parent) DialTunnel(target string, timeout time.Duration) (net.Conn, error) {
	c, err := net.DialTimeout("tcp", p.addr, timeout)
	if err != nil {
		return nil, fmt.Errorf("upstream proxy %s: %w", p.addr, err)
	}
	fail := func(err error) (net.Conn, error) {
		_ = c.Close()
		return nil, fmt.Errorf("upstream proxy %s: %w", p.addr, err)
	}
	if err := c.SetDeadline(time.Now().Add(timeout)); err != nil {
		return fail(err)
	}
	if _, err := fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target); err != nil {
		return fail(err)
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		return fail(err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return fail(fmt.Errorf("CONNECT %s: %s", target, resp.Status))
	}
	if err := c.SetDeadline(time.Time{}); err != nil {
		return fail(err)
	}
	if br.Buffered() == 0 {
		return c, nil
	}
	return &bufferedConn{Conn: c, r: br}, nil
}

// bufferedConn reads first from the bufio.Reader that parsed the CONNECT
// answer, so that no tunnel byte stays in its buffer.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufferedConn) Read(p []byte) (int, error) { return b.r.Read(p) }

// DialContext wraps guarded so that a dial to the parent itself uses a plain
// net.Dialer. Every other address goes to guarded, or to a plain net.Dialer
// when guarded is nil.
func (p *Parent) DialContext(guarded func(ctx context.Context, network, addr string) (net.Conn, error)) func(ctx context.Context, network, addr string) (net.Conn, error) {
	var d net.Dialer
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr == p.addr || guarded == nil {
			return d.DialContext(ctx, network, addr)
		}
		return guarded(ctx, network, addr)
	}
}
