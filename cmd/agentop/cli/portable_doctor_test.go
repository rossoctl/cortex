package cli

import (
	"bytes"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/cortex/cmd/agentop/checklist"
	"github.com/rossoctl/cortex/cmd/agentop/internal/testhome"
	"github.com/rossoctl/cortex/core/portable"
	"github.com/rossoctl/cortex/core/tlsbridge"
)

// portableDoctorDir makes a portable directory in a fresh working directory: its descriptor
// on ports, and its CA files when withCA. It returns the paths.
func portableDoctorDir(t *testing.T, ports portable.Ports, recordedDir string, withCA bool) portable.Paths {
	t.Helper()
	testhome.Set(t, t.TempDir())
	run := t.TempDir()
	t.Chdir(run)
	p := portable.PathsFor(filepath.Join(run, portable.DirName))
	if err := os.MkdirAll(p.CADir, 0o700); err != nil {
		t.Fatal(err)
	}
	if recordedDir == "" {
		recordedDir = p.Dir
	}
	b, _ := portable.Descriptor{Dir: recordedDir, PortBase: ports.Base, Schema: portable.Schema, Version: "v0.0.0-test"}.Marshal()
	if err := os.WriteFile(p.Descriptor, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if withCA {
		for _, n := range []string{"ca.crt", tlsbridge.TrustBundleName} {
			if err := os.WriteFile(filepath.Join(p.CADir, n), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	return p
}

// healthyPortableProxy answers /config, /v1/sessions and /tls-bridge/unread on the block's
// stats and session API ports, as a running portable proxy does.
func healthyPortableProxy(t *testing.T, api, stats net.Listener) {
	t.Helper()
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/config":
			_, _ = w.Write([]byte(`{"listener":{"forward_proxy_addr":"127.0.0.1:1"}}`))
		case "/v1/sessions":
			_, _ = w.Write([]byte(`{"sessions":[]}`))
		case "/tls-bridge/unread":
			_, _ = w.Write([]byte(`{"programs":[],"hosts":[]}`))
		default:
			http.NotFound(w, r)
		}
	})
	for _, l := range []net.Listener{api, stats} {
		srv := &http.Server{Handler: h} //nolint:gosec // a test server on loopback
		go func() { _ = srv.Serve(l) }()
		t.Cleanup(func() { _ = srv.Close() })
	}
}

func doctorOutput(t *testing.T) (string, bool) {
	t.Helper()
	var out bytes.Buffer
	ui := checklist.New(&out, false)
	failed := portableDoctorChecks(ui, time.Now())
	ui.Close()
	return out.String(), failed
}

// TestPortableDoctor (#2474 stage 4): the portable doctor checks this directory's own
// instance and says what to do about each problem.
func TestPortableDoctor(t *testing.T) {
	t.Run("no portable Cortex here", func(t *testing.T) {
		testhome.Set(t, t.TempDir())
		t.Chdir(t.TempDir())
		out, failed := doctorOutput(t)
		if !failed || !strings.Contains(out, "no portable Cortex was started here") {
			t.Errorf("failed=%v, output:\n%s", failed, out)
		}
	})
	t.Run("copied from elsewhere", func(t *testing.T) {
		portableDoctorDir(t, portable.PortsFrom(1), "/somewhere/else/.cortex-portable", true)
		out, failed := doctorOutput(t)
		if !failed || !strings.Contains(out, "copied or moved from /somewhere/else") || !strings.Contains(out, "delete ") {
			t.Errorf("failed=%v, output:\n%s", failed, out)
		}
	})
	t.Run("not running", func(t *testing.T) {
		portableDoctorDir(t, portable.PortsFrom(1), "", true)
		out, failed := doctorOutput(t)
		if !failed || !strings.Contains(out, "not running") {
			t.Errorf("failed=%v, output:\n%s", failed, out)
		}
	})
	t.Run("running and whole", func(t *testing.T) {
		ports, api, stats := freePortableBlock(t)
		healthyPortableProxy(t, api, stats)
		p := portableDoctorDir(t, ports, "", true)
		out, failed := doctorOutput(t)
		if failed {
			t.Errorf("a healthy portable Cortex failed a check:\n%s", out)
		}
		for _, want := range []string{p.Dir, "running on loopback", "session API", "CA", "unread", "update"} {
			if !strings.Contains(out, want) {
				t.Errorf("the output does not mention %q:\n%s", want, out)
			}
		}
	})
	t.Run("no CA", func(t *testing.T) {
		ports, api, stats := freePortableBlock(t)
		healthyPortableProxy(t, api, stats)
		portableDoctorDir(t, ports, "", false)
		out, failed := doctorOutput(t)
		if !failed || !strings.Contains(out, "no ca.crt") {
			t.Errorf("failed=%v, output:\n%s", failed, out)
		}
	})
}
