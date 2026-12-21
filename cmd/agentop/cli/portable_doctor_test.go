package cli

import (
	"bytes"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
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
	"github.com/rossoctl/cortex/core/portable/embedca"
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
		// A real certificate: the doctor parses the files (CodeRabbit on #2478).
		cert, err := embedca.Certificate()
		if err != nil {
			t.Fatal(err)
		}
		body := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
		for _, n := range []string{"ca.crt", tlsbridge.TrustBundleName} {
			if err := os.WriteFile(filepath.Join(p.CADir, n), body, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	return p
}

// proxyWithCADir answers /config, /v1/sessions and /tls-bridge/unread on the block's stats and
// session API ports, as a running portable proxy does, its /config naming caDir as its TLS
// bridge's CA directory; "" names none.
func proxyWithCADir(t *testing.T, api, stats net.Listener, caDir string) {
	t.Helper()
	doc := map[string]any{"listener": map[string]any{"forward_proxy_addr": "127.0.0.1:1"}}
	if caDir != "" {
		// Encoded, not concatenated: a temp path can hold a quote (CodeRabbit on #2478).
		doc["tls_bridge"] = map[string]any{"mode": "enabled", "ca_dir": caDir}
	}
	cfgBytes, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	cfg := string(cfgBytes)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/config":
			_, _ = w.Write([]byte(cfg))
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
		// A copy keeps the original's block, so the remedy names the flag (clawgenti on #2478).
		if !strings.Contains(out, "ports 1-5") || !strings.Contains(out, "--portable-port-base N instead") {
			t.Errorf("the copied-directory remedy does not name the block or the flag:\n%s", out)
		}
	})
	t.Run("copied, with no port_base recorded", func(t *testing.T) {
		// The block a start then binds is the default; the remedy says that, not "ports 0-4"
		// (clawgenti on #2478).
		portableDoctorDir(t, portable.Ports{}, "/somewhere/else/.cortex-portable", true)
		out, _ := doctorOutput(t)
		want := fmt.Sprintf("ports %d-%d", portable.DefaultPortBase, portable.DefaultPortBase+portable.PortBlockSize-1)
		if !strings.Contains(out, want) {
			t.Errorf("the remedy does not name the default block %q:\n%s", want, out)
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
		p := portableDoctorDir(t, ports, "", true)
		proxyWithCADir(t, api, stats, p.CADir)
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
	t.Run("a directory where the bundle should be", func(t *testing.T) {
		ports, api, stats := freePortableBlock(t)
		p := portableDoctorDir(t, ports, "", true)
		proxyWithCADir(t, api, stats, p.CADir)
		bundle := filepath.Join(p.CADir, tlsbridge.TrustBundleName)
		if err := os.Remove(bundle); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(bundle, 0o700); err != nil {
			t.Fatal(err)
		}
		out, failed := doctorOutput(t)
		if !failed || !strings.Contains(out, "is not a file") {
			t.Errorf("failed=%v, output:\n%s", failed, out)
		}
	})
	t.Run("another directory's Cortex on these ports", func(t *testing.T) {
		ports, api, stats := freePortableBlock(t)
		proxyWithCADir(t, api, stats, "/work/a/.cortex-portable/ca")
		portableDoctorDir(t, ports, "", true)
		out, failed := doctorOutput(t)
		if !failed || !strings.Contains(out, "another Cortex holds ports") || !strings.Contains(out, "/work/a/.cortex-portable") {
			t.Errorf("failed=%v, output:\n%s", failed, out)
		}
		// The remedy that keeps the config comes first (clawgenti on #2478).
		if !strings.Contains(out, "four under listener: and stats.address") || !strings.Contains(out, "drops the servers") {
			t.Errorf("the remedy does not offer editing the listeners, or say what deleting drops:\n%s", out)
		}
	})
	t.Run("a Cortex that names no CA directory", func(t *testing.T) {
		// Every portable config names one, so a proxy without one is not this directory's;
		// nothing to compare is not a match (CodeRabbit on #2478).
		ports, api, stats := freePortableBlock(t)
		proxyWithCADir(t, api, stats, "")
		portableDoctorDir(t, ports, "", true)
		out, failed := doctorOutput(t)
		if !failed || !strings.Contains(out, "another Cortex holds ports") || !strings.Contains(out, "an unknown place") {
			t.Errorf("failed=%v, output:\n%s", failed, out)
		}
	})
	t.Run("its own Cortex, named by its CA directory", func(t *testing.T) {
		ports, api, stats := freePortableBlock(t)
		p := portableDoctorDir(t, ports, "", true)
		proxyWithCADir(t, api, stats, p.CADir)
		if out, failed := doctorOutput(t); failed {
			t.Errorf("its own proxy failed a check:\n%s", out)
		}
	})
	t.Run("copied: stops before the ports", func(t *testing.T) {
		ports, api, stats := freePortableBlock(t)
		p := portableDoctorDir(t, ports, "/somewhere/else/.cortex-portable", true)
		proxyWithCADir(t, api, stats, p.CADir)
		out, failed := doctorOutput(t)
		if !failed || strings.Contains(out, "running on loopback") {
			t.Errorf("checked the original directory's proxy after the copied failure:\n%s", out)
		}
	})
	t.Run("an empty ca.crt", func(t *testing.T) {
		// It opens, but holds no certificate (CodeRabbit on #2478).
		ports, api, stats := freePortableBlock(t)
		p := portableDoctorDir(t, ports, "", true)
		proxyWithCADir(t, api, stats, p.CADir)
		if err := os.WriteFile(filepath.Join(p.CADir, "ca.crt"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		out, failed := doctorOutput(t)
		if !failed || !strings.Contains(out, "holds no certificate") {
			t.Errorf("failed=%v, output:\n%s", failed, out)
		}
	})
	t.Run("a root in the bundle that Go refuses", func(t *testing.T) {
		// macOS ships EC-ACC, whose serial is negative (#2562).
		ports, api, stats := freePortableBlock(t)
		p := portableDoctorDir(t, ports, "", true)
		proxyWithCADir(t, api, stats, p.CADir)
		root, _ := pem.Decode(genTestCA(t, "a platform root"))
		// The serial, 8 bytes, follows the version, which is 2: set its sign bit.
		root.Bytes[bytes.Index(root.Bytes, []byte{2, 1, 2, 2, 8})+5] |= 0x80
		if _, err := x509.ParseCertificate(root.Bytes); err == nil || !strings.Contains(err.Error(), "negative serial") {
			t.Fatalf("the test's root is refused with %v, want a negative serial", err)
		}
		f, err := os.OpenFile(filepath.Join(p.CADir, tlsbridge.TrustBundleName), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(pem.Encode(f, root), f.Close()); err != nil {
			t.Fatal(err)
		}
		if out, failed := doctorOutput(t); failed {
			t.Errorf("a healthy portable Cortex failed a check:\n%s", out)
		}
	})
	t.Run("a bundle without the CA", func(t *testing.T) {
		ports, api, stats := freePortableBlock(t)
		p := portableDoctorDir(t, ports, "", true)
		proxyWithCADir(t, api, stats, p.CADir)
		if err := os.WriteFile(filepath.Join(p.CADir, tlsbridge.TrustBundleName), genTestCA(t, "another CA"), 0o600); err != nil {
			t.Fatal(err)
		}
		out, failed := doctorOutput(t)
		if !failed || !strings.Contains(out, "does not hold the certificate in ca.crt") {
			t.Errorf("failed=%v, output:\n%s", failed, out)
		}
	})
	t.Run("no CA", func(t *testing.T) {
		ports, api, stats := freePortableBlock(t)
		p := portableDoctorDir(t, ports, "", false)
		proxyWithCADir(t, api, stats, p.CADir)
		out, failed := doctorOutput(t)
		if !failed || !strings.Contains(out, "no ca.crt") {
			t.Errorf("failed=%v, output:\n%s", failed, out)
		}
	})
}
