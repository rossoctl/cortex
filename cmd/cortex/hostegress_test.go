//go:build unix && include_driver_moca

package main

import (
	"bytes"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/rossoctl/cortex/cmd/cortex/internal/vmcontrol"
	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/listener/forwardproxy"
	"github.com/rossoctl/cortex/core/tlsbridge"
)

// fwdAddrRe reads the forward proxy's address from the child's log:
// bootstrap.ServeHTTPServer's "HTTP server listening" line.
var fwdAddrRe = regexp.MustCompile(`name=forward-proxy addr=(\S+)`)

// The built-in config is offered only with moca's control socket set, needs the allow list
// and the host's addresses, warns about the moca variables it does not read, and binds
// loopback only. claimed() makes main serve exactly this plan.
func TestHostEgressBuiltinConfig(t *testing.T) {
	env := map[string]string{}
	getenv := func(k string) string { return env[k] }
	environ := func() (kv []string) {
		for k, v := range env {
			kv = append(kv, k+"="+v)
		}
		return kv
	}
	addrs := net.InterfaceAddrs
	if _, ok, err := builtinConfig(getenv, environ, addrs); ok || err != nil {
		t.Fatalf("got ok=%v, %v with no control socket; want no built-in config", ok, err)
	}
	env[envControlSock] = "/run/c.sock"
	if _, _, err := builtinConfig(getenv, environ, addrs); err == nil || !strings.Contains(err.Error(), envEgressAllow) {
		t.Fatalf("got %v with no allow list; want an error naming %s", err, envEgressAllow)
	}
	env[envEgressAllow] = "api.github.com:443"
	noAddrs := func() ([]net.Addr, error) { return nil, errors.New("netlink refused") }
	if _, _, err := builtinConfig(getenv, environ, noAddrs); err == nil {
		t.Fatal("started with the host's addresses unreadable")
	}
	env[envCredentialsURL] = "https://creds.test"
	for _, read := range []string{envResolver, envPermitCIDRs, envIdleTimeout, envRespHeaderTimeout} {
		env[read] = "x"
	}
	env["MOCA_EGRESS_FUTURE"] = "x" // still unread: the warning's subject

	var log bytes.Buffer
	restore := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(restore) })
	b, ok, err := builtinConfig(getenv, environ, addrs)
	if !ok || err != nil {
		t.Fatalf("got ok=%v, %v; want the built-in config", ok, err)
	}
	if !strings.Contains(log.String(), "vars=[MOCA_EGRESS_FUTURE]") {
		t.Errorf("no warning names only the unread MOCA_EGRESS_FUTURE: %s", log.String())
	}
	if strings.Contains(log.String(), envCredentialsURL) {
		t.Errorf("warning names %s, which the driver reads: %s", envCredentialsURL, log.String())
	}
	for _, read := range []string{envResolver, envPermitCIDRs, envIdleTimeout, envRespHeaderTimeout} {
		if strings.Contains(log.String(), read) {
			t.Errorf("warning lists %s, which the driver reads: %s", read, log.String())
		}
	}
	cfg, err := config.Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	config.ApplyPreset(cfg)
	if err := config.Validate(cfg); err != nil {
		t.Fatal(err)
	}
	// A moca host has no iptables REDIRECT in front of it, so the plan is
	// built the way main builds it there: no transparent listener.
	plan, err := config.ListenerPlan(cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range plan {
		if l.Name == "transparent-proxy" {
			t.Errorf("plan binds a transparent listener (%s), want none", l.Addr)
		}
	}
	for _, l := range plan {
		if host, _, err := net.SplitHostPort(l.Addr); err != nil || host != "127.0.0.1" {
			t.Errorf("%s binds %q, want 127.0.0.1", l.Name, l.Addr)
		}
	}
}

// Started as moca starts its egress proxy: no arguments, moca's variables alone, no PATH
// or HOME. It warns about unread moca variables but not its empty pipelines or rates, tells
// systemd it is ready, accepts on the control socket, and on SIGTERM stops at once, without
// a drain, and exits 0.
func TestHostEgressStartsFromEnvironment(t *testing.T) {
	// Under /tmp: a socket path has a limit near 104 bytes, and t.TempDir on macOS is long.
	dir, err := os.MkdirTemp("/tmp", "hostegress")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	notifyPath, ctrlPath := filepath.Join(dir, "n.sock"), filepath.Join(dir, "c.sock")
	notify, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: notifyPath, Net: "unixgram"})
	if err != nil {
		// The macOS seatbelt sandbox refuses Unix binds; CI's runners bind fine.
		t.Skipf("unix socket bind unavailable in this environment: %v", err)
	}
	defer notify.Close()

	// The credentials URL needs a readable token file and a leaf-signing CA
	// pair now that the driver reads them (#2088); placeholders, no lookup or
	// interception happens in this test.
	tokenFile := filepath.Join(dir, "egress-token")
	if err := os.WriteFile(tokenFile, []byte("test-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	caCert, caKey := filepath.Join(dir, "egress-ca.crt"), filepath.Join(dir, "egress-ca.key")
	if _, err := tlsbridge.NewGeneratedFileSource(caCert, caKey, filepath.Join(dir, "trust.pem")); err != nil {
		t.Fatalf("write the leaf CA: %v", err)
	}
	c := startChildEnv(t, os.Args[0], []string{
		runMainEnv + "=main",
		envControlSock + "=" + ctrlPath,
		envControlUIDs + "=" + strconv.Itoa(os.Getuid()),
		envEgressAllow + "=api.github.com:443",
		envCredentialsURL + "=https://creds.test",
		envCredentialsTokenFile + "=" + tokenFile,
		envCACertFile + "=" + caCert,
		envCAKeyFile + "=" + caKey,
		"NOTIFY_SOCKET=" + notifyPath,
	})
	ready := make(chan string, 1)
	go func() {
		buf := make([]byte, 64)
		n, _ := notify.Read(buf)
		ready <- string(buf[:n])
	}()
	select {
	case msg := <-ready:
		if msg != "READY=1" {
			t.Fatalf("notify socket got %q, want READY=1", msg)
		}
	case err := <-c.done:
		c.done <- err
		t.Fatalf("the child exited (%v) before it was ready:\n%s", err, c.out.String())
	}

	// A READY sent before the control socket binds fails this dial on most runs, not all.
	ctrl, err := net.Dial("unix", ctrlPath)
	if err != nil {
		t.Fatalf("control socket: %v", err)
	}
	ctrl.Close()

	// The forward proxy refuses every request no VM sent: 403 no_binding,
	// and the upstream is never dialed.
	out := c.await(t, "the forward proxy's address", func(out string) bool {
		return fwdAddrRe.FindStringSubmatch(out) != nil
	})
	m := fwdAddrRe.FindStringSubmatch(out)
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Errorf("the upstream was dialed")
	}))
	defer upstream.Close()
	req, _ := http.NewRequest(http.MethodGet, upstream.URL, nil)
	client := &http.Client{
		Transport: &http.Transport{Proxy: func(*http.Request) (*url.URL, error) {
			return url.Parse("http://" + m[1])
		}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, rerr := client.Do(req)
	if rerr != nil {
		t.Fatalf("request through the forward proxy: %v", rerr)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("status = %d, want 403", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Cortex-Egress-Error"); got != "no_binding" {
		t.Errorf("X-Cortex-Egress-Error = %q, want no_binding", got)
	}

	if err := syscall.Kill(c.cmd.Process.Pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := c.wait(); err != nil {
		t.Fatalf("exit after SIGTERM: %v", err)
	}
	out = c.out.String()
	if !strings.Contains(out, "drain=false") {
		t.Errorf("the shutdown is not logged as drain=false:\n%s", out)
	}
	if strings.Contains(out, envCredentialsURL) {
		t.Errorf("warning names %s, which the driver reads:\n%s", envCredentialsURL, out)
	}
	var byDesign []string
	for _, w := range []string{"pipeline has no plugins", "VENDOR LIST"} {
		if strings.Contains(out, w) {
			byDesign = append(byDesign, w)
		}
	}
	if len(byDesign) > 0 {
		t.Errorf("warned %q, which the built-in config has by design:\n%s", byDesign, out)
	}
}

// startVMControl arms the forward proxy's binding requirement — a request no
// VM sent is refused — and no longer touches the bridge's idle timeout, which
// each VM connection's own idle timer now bounds.
func TestStartVMControlSetsRequireBinding(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "vmctrl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	ctrlPath := filepath.Join(dir, "c.sock")
	fp, ferr := forwardproxy.NewServer(nil, nil, nil)
	if ferr != nil {
		t.Fatal(ferr)
	}
	srv := startVMControl(controlConfig{
		Socket:      ctrlPath,
		AllowedUIDs: []int{os.Getuid()},
		Limits:      vmcontrol.Limits{IdleTimeout: vmcontrol.DefaultIdleTimeout},
	}, fp)
	defer srv.Close()
	if !fp.RequireBinding {
		t.Error("fp.RequireBinding is false, want true")
	}
	if fp.BridgedIdleTimeout != 0 {
		t.Errorf("fp.BridgedIdleTimeout = %v, want 0: the VM connections' idle timer bounds tunnels", fp.BridgedIdleTimeout)
	}
}
