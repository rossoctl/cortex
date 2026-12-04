//go:build !include_driver_moca

package main

import (
	"bytes"
	"log/slog"
	"net"
	"os"
	"strings"
	"testing"
)

// A build without the moca driver leaves the channel off whatever the
// environment says, rather than refusing a setting it cannot serve, and says so.
func TestResolveControlConfigIgnoresMocaEnv(t *testing.T) {
	var buf bytes.Buffer
	restore := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(restore) })

	getenv := func(string) string { return "/run/c.sock" }
	cc, err := resolveControlConfig(getenv)
	if err != nil || cc.Socket != "" {
		t.Fatalf("got %+v, %v; want the channel off and no error", cc, err)
	}
	// MOCA_EGRESS_ALLOW is set too (getenv answers every name), and is ignored.
	if got := egressAllowEntries(nil, cc); got != nil {
		t.Fatalf("egressAllowEntries(nil) = %v; want nil, MOCA_EGRESS_ALLOW ignored", got)
	}
	if got := egressAllowEntries([]string{"a.test:443"}, cc); len(got) != 1 || got[0] != "a.test:443" {
		t.Fatalf("egressAllowEntries(config) = %v; want the config list", got)
	}
	if _, ok, _ := builtinConfig(getenv, os.Environ, net.InterfaceAddrs); ok {
		t.Fatal("offered a built-in config, so --config would not be required")
	}
	if !strings.Contains(buf.String(), "hostegress") {
		t.Fatalf("no warning naming the hostegress profile; log: %q", buf.String())
	}
	if !strings.Contains(buf.String(), "MOCA_EGRESS_ALLOW is set") {
		t.Fatalf("no warning that MOCA_EGRESS_ALLOW is ignored; log: %q", buf.String())
	}
}
