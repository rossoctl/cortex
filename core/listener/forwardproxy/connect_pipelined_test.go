package forwardproxy

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/session"
	"github.com/rossoctl/cortex/core/tlsbridge"
)

// connectHead is the CONNECT request head for target.
func connectHead(target string) string {
	return fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
}

// dialPipelined dials the proxy and writes the CONNECT head for target plus after in
// one Write, so net/http reads after into its buffer with the head. It does not read
// the 200.
func dialPipelined(t *testing.T, proxyAddr, target string, after []byte) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if _, err := c.Write(append([]byte(connectHead(target)), after...)); err != nil {
		t.Fatalf("write CONNECT and pipelined bytes: %v", err)
	}
	return c
}

// pipelineConn is the client side of a CONNECT whose first application write (the
// TLS ClientHello) goes on the socket in the same Write as the CONNECT head. Its
// first Read consumes the proxy's 200; later reads replay what that read buffered.
type pipelineConn struct {
	net.Conn
	head   string
	wrote  bool
	br     *bufio.Reader
	readOK bool
}

func (c *pipelineConn) Write(p []byte) (int, error) {
	if c.wrote {
		return c.Conn.Write(p)
	}
	c.wrote = true
	if _, err := c.Conn.Write(append([]byte(c.head), p...)); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *pipelineConn) Read(p []byte) (int, error) {
	if !c.readOK {
		c.readOK = true
		resp, err := http.ReadResponse(c.br, nil)
		if err != nil {
			return 0, err
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return 0, fmt.Errorf("CONNECT status = %d, want 200", resp.StatusCode)
		}
	}
	return c.br.Read(p)
}

func TestHandleConnect_KeepsPipelinedBytes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		engine func(t *testing.T) *tlsbridge.Engine
	}{
		{"bridge off", func(*testing.T) *tlsbridge.Engine { return nil }},
		{"bridge on, port not bridged", func(t *testing.T) *tlsbridge.Engine { return bridgeEngine(t, 443, nil) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := bytes.Repeat([]byte("p"), 64)
			origin, got := serveOnce(t, func(c net.Conn) string {
				b, err := io.ReadAll(c)
				if err != nil {
					return err.Error()
				}
				return string(b)
			})
			store := session.New(5*time.Minute, 100, 0)
			defer store.Close()
			s := connectServer(t, store, tc.engine(t))
			addr, done := connectProxy(t, s)

			c := dialPipelined(t, addr, origin, payload)
			if err := c.(*net.TCPConn).CloseWrite(); err != nil {
				t.Fatalf("half-close client: %v", err)
			}
			resp, err := http.ReadResponse(bufio.NewReader(c), nil)
			if err != nil {
				t.Fatalf("read CONNECT response: %v", err)
			}
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("CONNECT status = %d, want 200", resp.StatusCode)
			}
			if body := <-got; body != string(payload) {
				t.Errorf("origin got %q, want %q", body, payload)
			}
			_ = c.Close()
			waitDone(t, done)
		})
	}

	t.Run("bridge on, port bridged", func(t *testing.T) {
		origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/x" {
				_, _ = io.WriteString(w, "OK-PIPELINED")
			}
		}))
		defer origin.Close()
		target := strings.TrimPrefix(origin.URL, "https://")
		engine := bridgeEngine(t, portOf(target), certPEM(origin))

		store := session.New(5*time.Minute, 100, 0)
		defer store.Close()
		s := connectServer(t, store, engine)
		addr, done := connectProxy(t, s)

		raw, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("dial proxy: %v", err)
		}
		t.Cleanup(func() { _ = raw.Close() })
		// A failure guard, not a wait: a lost ClientHello fails the handshake here
		// instead of hanging the package until its -timeout.
		_ = raw.SetDeadline(time.Now().Add(10 * time.Second))

		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(engine.CAPEM) {
			t.Fatal("bridge CA PEM did not parse")
		}
		tconn := tls.Client(&pipelineConn{Conn: raw, head: connectHead(target), br: bufio.NewReader(raw)}, &tls.Config{
			ServerName: "127.0.0.1",
			RootCAs:    pool,
			NextProtos: []string{"http/1.1"},
		})
		if err := tconn.Handshake(); err != nil {
			t.Fatalf("pipelined TLS handshake through the bridge: %v", err)
		}

		req, err := http.NewRequest(http.MethodGet, "https://"+target+"/x", nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		// Write from a goroutine: the bridge does an upstream round trip between
		// reading the request and answering, as in TestConnectBridge.
		writeErr := make(chan error, 1)
		go func() { writeErr <- req.Write(tconn) }()
		resp, err := http.ReadResponse(bufio.NewReader(tconn), req)
		if err != nil {
			t.Fatalf("read response over the bridged connection: %v", err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		if werr := <-writeErr; werr != nil {
			t.Fatalf("write request over the bridged connection: %v", werr)
		}
		if string(body) != "OK-PIPELINED" {
			t.Errorf("body = %q, want OK-PIPELINED", body)
		}
		_ = tconn.Close()
		waitDone(t, done)
	})
}
