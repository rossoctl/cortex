package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/listener/forwardproxy"
	"github.com/rossoctl/cortex/core/plugins"
	"github.com/rossoctl/cortex/core/portable"
)

// The generated portable config, loaded for real and then asked what core DERIVES from
// it. These are the tests the "mandatory keys" list exists for, and they live here rather
// than in core/portable because the derivations do: costLedgerDir, sessionArchiveDir and
// ledgerDefaultOn are cmd/cortex's, and core/portable may not import core/config at all
// (TestPortableIsWriteFree in core/audits forbids it, since config reads files).

// loadPortableConfig writes the generated config into a temp directory and loads it the
// way the proxy does.
func loadPortableConfig(t *testing.T, withContextGuru bool) (portable.Paths, *config.Config) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), portable.DirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := portable.PathsFor(dir)
	body := portable.ConfigYAML(p, portable.DefaultPorts(), func(name string) bool {
		return withContextGuru || name != portable.ContextGuruPlugin
	})
	if err := os.WriteFile(p.Config, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	// config.Load, not config.Parse: Load is what the proxy runs, and it is what applies
	// the role preset -- which is the thing that refills an empty transparent address and
	// the reason half the mandatory keys are mandatory.
	cfg, err := config.Load(p.Config)
	if err != nil {
		t.Fatalf("the generated portable config does not load: %v\n\n%s", err, body)
	}
	return p, cfg
}

// TestPortableConfig_EveryDerivedPathIsInsideTheDirectory is the central assertion of
// portable mode's config.
//
// DERIVED, NOT LISTED: it asks core where each thing will actually go, through the same
// functions the proxy calls, so a key added later with a $HOME default fails here rather
// than passing review. That is how the prototype eventually found context-guru's SQLite
// write, after a config review had missed it.
func TestPortableConfig_EveryDerivedPathIsInsideTheDirectory(t *testing.T) {
	p, cfg := loadPortableConfig(t, true)

	ledger, err := costLedgerDir(cfg)
	if err != nil {
		t.Fatalf("costLedgerDir: %v", err)
	}
	if !p.Inside(ledger) {
		t.Errorf("the cost ledger would write %q, outside %q. cost_ledger.enabled: true with no "+
			"dir writes ~/.cortex/cost on a machine that never installed Cortex", ledger, p.Dir)
	}
	arch, err := sessionArchiveDir(cfg)
	if err != nil {
		t.Fatalf("sessionArchiveDir: %v", err)
	}
	if !p.Inside(arch) {
		t.Errorf("the session archive would write %q, outside %q", arch, p.Dir)
	}
	if !p.Inside(cfg.TLSBridge.CADir) {
		t.Errorf("the bridge CA would be generated in %q, outside %q -- and ~/.cortex/ca is an "+
			"INSTALL's CA and its private key", cfg.TLSBridge.CADir, p.Dir)
	}
	// The ledger has to actually RUN, not merely be pointed inside: a ledger that is off
	// writes nothing, which would pass the assertion above for the wrong reason.
	if !cfg.CostLedger.LedgerEnabled(ledgerDefaultOnValue(cfg, p.Config)) {
		t.Error("the cost ledger is off in the generated config, so the path assertion above " +
			"passes for the wrong reason")
	}
	if runs, why := sessionArchiveRuns(cfg, p.Config); !runs {
		t.Errorf("the session archive does not run in the generated config (%s), so the path "+
			"assertion above passes for the wrong reason", why)
	}
}

// TestPortableConfig_MemoryLimitMatchesTheInstallDefault. memory.limit_mb is mandatory
// here because MemoryLimitBytes answers 0 for anything that is not a local install, and
// portable mode deliberately keeps localInstall FALSE -- so without the key a portable
// run has no soft limit at all. The number is restated in core/portable, which cannot
// import core/config; this is what holds the two in step.
func TestPortableConfig_MemoryLimitMatchesTheInstallDefault(t *testing.T) {
	if portable.DefaultMemoryLimitMB != config.DefaultLocalMemoryLimitMB {
		t.Errorf("portable.DefaultMemoryLimitMB = %d, config.DefaultLocalMemoryLimitMB = %d",
			portable.DefaultMemoryLimitMB, config.DefaultLocalMemoryLimitMB)
	}
	_, cfg := loadPortableConfig(t, true)
	// localInstall=false, which is what a portable run passes.
	limit := cfg.MemoryLimitBytes(false)
	if limit == 0 {
		t.Fatal("MemoryLimitBytes(false) = 0 for the generated config: the memory block is " +
			"missing or zero, so a portable run has no soft memory limit")
	}
	if want := int64(config.DefaultLocalMemoryLimitMB) << 20; limit != want {
		t.Errorf("MemoryLimitBytes(false) = %d, want %d", limit, want)
	}
}

// TestPortableConfig_PlansNoTransparentListener. The pinned transparent address and the
// listener plan's argument are TWO halves of one guarantee: the pin makes the file safe
// wherever it is launched from, and the argument is what stops the socket.
//
// The companion assertion -- that without the argument it WOULD plan a fifth listener --
// is what keeps this from rotting: without it the test would still pass if ListenerPlan
// stopped planning transparent listeners at all.
func TestPortableConfig_PlansNoTransparentListener(t *testing.T) {
	_, cfg := loadPortableConfig(t, true)

	// The pin survived the preset. ApplyPreset refills an EMPTY value with ":8082", so
	// this is the assertion that the key is doing its job.
	if got, want := cfg.Listener.TransparentProxyAddr, portable.Addr(portable.TransparentProxyPort); got != want {
		t.Errorf("transparent_proxy_addr = %q after the preset, want %q. An empty value is "+
			"refilled with \":8082\" -- every interface, on a port real dev servers use", got, want)
	}

	plan, err := config.ListenerPlan(cfg, true) // true = nothing redirects to us
	if err != nil {
		t.Fatalf("ListenerPlan: %v", err)
	}
	var names []string
	for _, l := range plan {
		names = append(names, l.Name)
		if l.Name == "transparent-proxy" {
			t.Error("a portable run plans a transparent listener. Nothing REDIRECTs to it, so it " +
				"would be an idle socket -- and the address it binds is the one thing a laptop " +
				"cannot afford to get wrong")
		}
		// Every planned address is loopback: the third of the three independent places
		// this is held, after the config's explicit addresses and bind_loopback_only.
		if l.Addr != "" && !hasLoopbackPrefix(l.Addr) {
			t.Errorf("planned listener %s binds %q, which is not loopback. The session API "+
				"carries decrypted prompts and completions and has no authentication", l.Name, l.Addr)
		}
	}
	if len(plan) != 4 {
		t.Errorf("a portable run plans %d listeners (%v), want 4: forward proxy, session API, "+
			"stats and health", len(plan), names)
	}
	with, err := config.ListenerPlan(cfg, false)
	if err != nil {
		t.Fatalf("ListenerPlan(false): %v", err)
	}
	if len(with) != len(plan)+1 {
		t.Errorf("with a redirect in front the plan has %d listeners and without it %d; the "+
			"difference must be exactly the transparent one, or this config no longer exercises "+
			"it and the assertion above proves nothing", len(with), len(plan))
	}
}

// hasLoopbackPrefix reports whether addr binds loopback explicitly. A bare ":port" or an
// empty host means every interface, which is what this is looking for.
func hasLoopbackPrefix(addr string) bool {
	return len(addr) > len(portable.Loopback) && addr[:len(portable.Loopback)+1] == portable.Loopback+":"
}

// TestPortableConfig_BuildsAPipelineInThisBinary runs the config THIS build generates
// through the same pipeline build the proxy's boot does, whatever profile the test was
// built with. Under `lite`, `hostegress` or no tags it is the regression test for a
// constant plugin list: "unknown plugin" there was a log.Fatalf at boot.
func TestPortableConfig_BuildsAPipelineInThisBinary(t *testing.T) {
	dir := filepath.Join(t.TempDir(), portable.DirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := portable.PathsFor(dir)
	body := portable.ConfigYAML(p, portable.DefaultPorts(), portablePluginRegistered)
	if err := os.WriteFile(p.Config, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(p.Config)
	if err != nil {
		t.Fatalf("the generated portable config does not load: %v\n\n%s", err, body)
	}
	config.ApplyPreset(cfg)
	if err := config.Validate(cfg); err != nil {
		t.Fatalf("the generated portable config does not validate: %v\n\n%s", err, body)
	}
	pipe, err := plugins.BuildWithDeps(cfg.Pipeline.Outbound.Plugins,
		plugins.Deps{Listener: forwardproxy.Support(false)})
	if err != nil {
		t.Fatalf("this build cannot start the config it generates: %v\n\n%s", err, body)
	}
	pipe.Stop(t.Context())
}
