package forwardproxy

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/rossoctl/cortex/core/auth"
	"github.com/rossoctl/cortex/core/listener/egressguard"
)

// ownListener is a stand-in for one of this process's listeners: it counts
// the requests that reach it.
func ownListener(t *testing.T, network, addr string) (port int, hits *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen(network, addr)
	if err != nil {
		t.Skipf("cannot listen on %s: %v", addr, err)
	}
	hits = &atomic.Int32{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write([]byte("reached"))
	}))
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	return ln.Addr().(*net.TCPAddr).Port, hits
}

// selfProxy is a forward proxy whose own listeners are ports; nil ports: built without the check.
func selfProxy(t *testing.T, ports []int) *httptest.Server {
	t.Helper()
	var opts []Option
	if ports != nil {
		opts = append(opts, WithSelf(egressguard.NewSelf(ports)))
	}
	srv, err := NewServer(outboundPipelineFromAuth(t, auth.New(auth.Config{})), nil, nil, opts...)
	if err != nil {
		t.Fatal(err)
	}
	p := httptest.NewServer(srv.Handler())
	t.Cleanup(p.Close)
	return p
}

// throughProxy sends GET target through proxy as an absolute-form request and returns the
// status (0 when the client could not get one).
func throughProxy(t *testing.T, proxy *httptest.Server, target string) int {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{Proxy: mustParseProxy(proxy)}}
	req, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

// connectStatus opens a CONNECT tunnel to authority through proxy and returns its status.
func connectStatus(t *testing.T, proxy *httptest.Server, authority string) int {
	t.Helper()
	c, err := net.Dial("tcp", proxy.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", authority, authority)
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		return 0
	}
	resp.Body.Close()
	return resp.StatusCode
}

// The forward proxy never relays a client to this process's own listeners, however the
// destination is spelled, by absolute-form request or by CONNECT: the listener sees nothing, and
// the names that do reach it are refused with 403. Without the check every one of them got
// through, which is what makes this test fail without the fix.
func TestOwnListener_NeverRelayed(t *testing.T) {
	port, hits := ownListener(t, "tcp4", "127.0.0.1:0")
	p := strconv.Itoa(port)
	spellings := []struct {
		url  string
		want int // 403 when the name reaches the listener; 0 = any status but 200
	}{
		{"http://127.0.0.1:" + p + "/v1/sessions/victim?norecord=1", http.StatusForbidden},
		{"http://localhost:" + p + "/v1/sessions/victim", http.StatusForbidden},
		{"http://0.0.0.0:" + p + "/v1/sessions/victim", http.StatusForbidden},
		{"http://127.1:" + p + "/v1/sessions/victim", 0},
		{"http://2130706433:" + p + "/v1/sessions/victim", 0},
		{"http://0x7f000001:" + p + "/v1/sessions/victim", 0},
	}
	connects := []string{"127.0.0.1:" + p, "localhost:" + p, "0.0.0.0:" + p}

	unguarded := selfProxy(t, nil)
	if code := throughProxy(t, unguarded, spellings[0].url); code != http.StatusOK || hits.Load() != 1 {
		t.Fatalf("precondition: without the check the relay should reach the listener; got %d, %d hits", code, hits.Load())
	}
	hits.Store(0)

	proxy := selfProxy(t, []int{port})
	for _, s := range spellings {
		code := throughProxy(t, proxy, s.url)
		if code == http.StatusOK || s.want != 0 && code != s.want {
			t.Errorf("%s: %d, want %d", s.url, code, s.want)
		}
	}
	for _, a := range connects {
		if code := connectStatus(t, proxy, a); code != http.StatusForbidden {
			t.Errorf("CONNECT %s: %d, want 403", a, code)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("the own listener was reached %d times through the proxy", n)
	}
}

// IPv6 loopback is this host too.
func TestOwnListener_IPv6Loopback(t *testing.T) {
	port, hits := ownListener(t, "tcp6", "[::1]:0")
	proxy := selfProxy(t, []int{port})
	target := "http://[::1]:" + strconv.Itoa(port) + "/v1/sessions/victim"
	if code := throughProxy(t, proxy, target); code != http.StatusForbidden {
		t.Errorf("%s: %d, want 403", target, code)
	}
	if code := connectStatus(t, proxy, "[::1]:"+strconv.Itoa(port)); code != http.StatusForbidden {
		t.Errorf("CONNECT [::1]: %d, want 403", code)
	}
	if hits.Load() != 0 {
		t.Fatalf("reached %d times", hits.Load())
	}
}

// A loopback service that is not one of this process's listeners (a local model) is relayed as
// before, by request and by CONNECT.
func TestOwnListener_OtherLoopbackPortsStillRelay(t *testing.T) {
	own, _ := ownListener(t, "tcp4", "127.0.0.1:0")
	other, hits := ownListener(t, "tcp4", "127.0.0.1:0")
	proxy := selfProxy(t, []int{own})
	if code := throughProxy(t, proxy, "http://127.0.0.1:"+strconv.Itoa(other)+"/"); code != http.StatusOK || hits.Load() != 1 {
		t.Fatalf("another loopback port: %d, %d hits; want 200 and 1", code, hits.Load())
	}
	if code := connectStatus(t, proxy, "127.0.0.1:"+strconv.Itoa(other)); code != http.StatusOK {
		t.Fatalf("CONNECT to another loopback port: %d, want 200", code)
	}
}
