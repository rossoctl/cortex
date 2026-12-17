package main

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rossoctl/cortex/core/auth"
	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/observe"
)

// Laptop regression test 3 (#2214): the goldens were made at the base commit, so a
// diff here means a change altered what `cortex --local --write-config` writes or
// what /config renders for it.

func checkGolden(t *testing.T, name string, got []byte) {
	t.Helper()
	golden := filepath.Join("testdata", name)
	if *updateGolden {
		if err := os.WriteFile(golden, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s differs (run with -update only at the base commit)\n--- got ---\n%s\n--- want ---\n%s", name, got, want)
	}
}

func writeGoldenLocalConfig(t *testing.T) string {
	t.Helper()
	cortexDir := t.TempDir()
	p, wrote, err := writeLocalConfig(cortexDir, "/golden/ca", true)
	if err != nil || !wrote {
		t.Fatalf("writeLocalConfig: wrote=%v err=%v", wrote, err)
	}
	// events.hash_key_file is derived from cortexDir, which — unlike "/golden/ca" above — must be
	// a real, writable directory (writeLocalConfig creates it and writes config.yaml there), so it
	// cannot be a fixed fake path the way caDir is. Normalize it to one here, after the fact, so
	// the golden files stay stable across runs and machines instead of baking in a fresh t.TempDir()
	// path every time.
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	real := "hash_key_file: " + yamlSingleQuoted(filepath.Join(cortexDir, "events-hash.key"))
	fixed := "hash_key_file: " + yamlSingleQuoted("/golden/events-hash.key")
	norm := strings.Replace(string(raw), real, fixed, 1)
	if norm == string(raw) {
		t.Fatal("writeGoldenLocalConfig: did not find the hash_key_file line to normalize")
	}
	if err := os.WriteFile(p, []byte(norm), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLocalConfig_WriteConfigGolden(t *testing.T) {
	got, err := os.ReadFile(writeGoldenLocalConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	checkGolden(t, "local-config.yaml.golden", got)
}

func TestLocalConfig_ConfigDocGolden(t *testing.T) {
	cfg, err := config.Load(writeGoldenLocalConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	srv := observe.NewStatServer("", func() *config.Config { return cfg }, func() *auth.Stats { return &auth.Stats{} })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	resp, err := http.Get("http://" + ln.Addr().String() + "/config")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/config: %d %s", resp.StatusCode, body)
	}
	checkGolden(t, "local-config.json.golden", body)
}
