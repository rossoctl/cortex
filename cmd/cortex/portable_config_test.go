package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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

// TestSetupPortable_AReusedDirectoryKeepsItsPortBlock. A reused directory keeps its
// config, and the config holds the addresses. The first cut wrote THIS run's block into
// the listing and the descriptor anyway, so a directory made with --portable-port-base
// and restarted without it bound one block while `exec`, `env` and `observe` looked in
// another -- or found a different Cortex there.
func TestSetupPortable_AReusedDirectoryKeepsItsPortBlock(t *testing.T) {
	t.Chdir(t.TempDir())
	moved := portable.PortsFrom(49200)
	var out strings.Builder
	first, err := setupPortable(&out, strings.NewReader(""), true, moved, true, portable.Request{On: true})
	if err != nil {
		t.Fatalf("first run: %v\n%s", err, out.String())
	}
	if first.Ports != moved {
		t.Fatalf("first run uses %+v, want the requested %+v", first.Ports, moved)
	}

	// Restarted with no flag: the block the config binds, everywhere.
	out.Reset()
	again, err := setupPortable(&out, strings.NewReader(""), true, portable.DefaultPorts(), false, portable.Request{On: true})
	if err != nil {
		t.Fatalf("second run: %v\n%s", err, out.String())
	}
	if again.Ports != moved {
		t.Errorf("a reused directory runs with %+v, want the block its config was written with, %+v",
			again.Ports, moved)
	}
	d, err := portable.ReadDescriptor(again.Paths.Descriptor)
	if err != nil {
		t.Fatal(err)
	}
	if d.PortBase != moved.Base {
		t.Errorf("the descriptor records port_base %d and the config binds %d: every client "+
			"reads the descriptor, so it would look for the proxy in the wrong place", d.PortBase, moved.Base)
	}
	if want := fmt.Sprintf("ports %d-%d", moved.Base, moved.Health); !strings.Contains(out.String(), want) {
		t.Errorf("the listing does not say %q:\n%s", want, out.String())
	}

	// Restarted with a DIFFERENT flag: refused, not silently ignored.
	out.Reset()
	_, err = setupPortable(&out, strings.NewReader(""), true, portable.PortsFrom(49300), true, portable.Request{On: true})
	if err == nil {
		t.Fatal("--portable-port-base 49300 on a directory written for 49200 was accepted, and " +
			"would have been ignored")
	}
	if !strings.Contains(err.Error(), portable.ConfigFile) {
		t.Errorf("the refusal does not name the config to delete: %v", err)
	}
	// The same flag again is fine.
	if _, err := setupPortable(&out, strings.NewReader(""), true, moved, true, portable.Request{On: true}); err != nil {
		t.Errorf("repeating the directory's own --portable-port-base was refused: %v", err)
	}
}

// TestSetupPortable_ADeletedConfigKeepsTheDescriptorsPortBlock (clawgenti on #2478): the
// remedy for a moved directory is to delete config.yaml and start again. setupPortable read
// the block only from the config, so with it gone a directory made on 49200 fell back to the
// default 47800 -- which another portable directory may hold -- and rewrote its descriptor
// with that block. The descriptor's block is kept, and --portable-port-base still decides.
func TestSetupPortable_ADeletedConfigKeepsTheDescriptorsPortBlock(t *testing.T) {
	t.Chdir(t.TempDir())
	moved := portable.PortsFrom(49200)
	var out strings.Builder
	first, err := setupPortable(&out, strings.NewReader(""), true, moved, true, portable.Request{On: true})
	if err != nil {
		t.Fatalf("first run: %v\n%s", err, out.String())
	}
	if err := os.Remove(first.Paths.Config); err != nil {
		t.Fatal(err)
	}
	again, err := setupPortable(&out, strings.NewReader(""), true, portable.DefaultPorts(), false, portable.Request{On: true})
	if err != nil {
		t.Fatalf("restart without config.yaml: %v\n%s", err, out.String())
	}
	if again.Ports != moved {
		t.Errorf("with config.yaml deleted the directory runs on %+v, want the block its descriptor records, %+v",
			again.Ports, moved)
	}
	if kept, err := portableConfigPorts(again.Paths.Config); err != nil || kept != moved {
		t.Errorf("the regenerated config binds %+v (%v), want %+v", kept, err, moved)
	}

	// The flag still moves it.
	if err := os.Remove(first.Paths.Config); err != nil {
		t.Fatal(err)
	}
	other := portable.PortsFrom(49300)
	third, err := setupPortable(&out, strings.NewReader(""), true, other, true, portable.Request{On: true})
	if err != nil {
		t.Fatalf("restart with a new --portable-port-base: %v", err)
	}
	if third.Ports != other {
		t.Errorf("--portable-port-base 49300 with no config ran on %+v", third.Ports)
	}
}

// TestSetupPortable_EditedListenersMoveTheBlock: the doctor's remedy for a port block held by
// another directory is to edit the five listener addresses in config.yaml, which keeps the
// servers, script slots and pipeline edits that deleting the file would drop (clawgenti on
// #2478). A restart then runs on the edited block and records it in the descriptor.
func TestSetupPortable_EditedListenersMoveTheBlock(t *testing.T) {
	t.Chdir(t.TempDir())
	var out strings.Builder
	first, err := setupPortable(&out, strings.NewReader(""), true, portable.PortsFrom(49200), true, portable.Request{On: true})
	if err != nil {
		t.Fatalf("first run: %v\n%s", err, out.String())
	}
	body, err := os.ReadFile(first.Paths.Config)
	if err != nil {
		t.Fatal(err)
	}
	edited := string(body)
	for i := 0; i < portable.PortBlockSize; i++ {
		edited = strings.ReplaceAll(edited, portable.Addr(49200+i), portable.Addr(49300+i))
	}
	if err := os.WriteFile(first.Paths.Config, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	again, err := setupPortable(&out, strings.NewReader(""), true, portable.DefaultPorts(), false, portable.Request{On: true})
	if err != nil {
		t.Fatalf("restart after editing the listeners: %v\n%s", err, out.String())
	}
	if want := portable.PortsFrom(49300); again.Ports != want {
		t.Errorf("after editing the five listeners the directory runs on %+v, want %+v", again.Ports, want)
	}
	if d, err := portable.ReadDescriptor(again.Paths.Descriptor); err != nil || d.PortBase != 49300 {
		t.Errorf("the descriptor records port_base %d (%v), want 49300", d.PortBase, err)
	}
}

// TestPortableConfig_TheEnvironmentDoesNotTurnTheMetricsPushOn. Resolve applies the
// METRICS_PUSH* environment after the file, so an exported METRICS_PUSH=true -- left in a
// shell rc for an install -- overrode the generated `enabled: false` and started a push
// to a collector from a run that promised to write one deletable directory.
func TestPortableConfig_TheEnvironmentDoesNotTurnTheMetricsPushOn(t *testing.T) {
	_, cfg := loadPortableConfig(t, false)
	t.Setenv("METRICS_PUSH", "true")
	t.Setenv("METRICS_PUSH_URL", "http://collector.example:4318")
	prev := portableMode
	t.Cleanup(func() { portableMode = prev })

	portableMode = true
	if got := cfg.MetricsPush.Resolve(metricsPushEnv); got.On() {
		t.Errorf("portable mode pushes metrics because the environment said so: %+v", got)
	}
	// With portable mode off the environment still decides, as it always has.
	portableMode = false
	if got := cfg.MetricsPush.Resolve(metricsPushEnv); !got.On() {
		t.Errorf("outside portable mode METRICS_PUSH=true no longer turns the push on: %+v", got)
	}
}

// TestWritePortableDescriptor_RefusesWhileAnotherProcessServes. Both files are written
// before any port is bound, so a second start overwrote the running server's pid with its
// own and then failed on the ports, leaving the pid file naming a process that had exited.
func TestWritePortableDescriptor_RefusesWhileAnotherProcessServes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), portable.DirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := portable.PathsFor(dir)
	other := os.Getpid() + 1
	if err := os.WriteFile(p.PID, []byte(fmt.Sprintf("%d\n", other)), 0o600); err != nil {
		t.Fatal(err)
	}
	prev := portablePIDAliveFn
	t.Cleanup(func() { portablePIDAliveFn = prev })

	portablePIDAliveFn = func(pid int) bool { return pid == other }
	err := writePortableDescriptor(p, portable.DefaultPorts())
	if err == nil || !strings.Contains(err.Error(), p.PID) {
		t.Fatalf("a start while pid %d serves the directory: err = %v, want a refusal naming %s",
			other, err, p.PID)
	}
	if got, _ := portableRecordedPID(p); got != other {
		t.Errorf("the refused start rewrote the pid file to %d; the running server is %d", got, other)
	}
	if _, err := os.Stat(p.Descriptor); err == nil {
		t.Error("the refused start wrote a descriptor")
	}

	// A pid file left by a crash names a dead process, and is simply replaced.
	portablePIDAliveFn = func(int) bool { return false }
	if err := writePortableDescriptor(p, portable.DefaultPorts()); err != nil {
		t.Fatalf("a stale pid file blocked the start: %v", err)
	}
	if got, _ := portableRecordedPID(p); got != os.Getpid() {
		t.Errorf("pid file says %d after the start, want %d", got, os.Getpid())
	}
}

// TestSetupPortable_TakesTheBlockFromTheConfigNotTheDescriptor. The proxy binds what the
// config says, so a reused directory's block comes from there: a descriptor that
// disagrees -- written by an older build, or left from before a hand edit that moved the
// whole block -- is corrected rather than trusted, and a config whose listeners are not
// one block is refused, since the descriptor can only record a block.
func TestSetupPortable_TakesTheBlockFromTheConfigNotTheDescriptor(t *testing.T) {
	t.Chdir(t.TempDir())
	var out strings.Builder
	first, err := setupPortable(&out, strings.NewReader(""), true, portable.PortsFrom(49200), true, portable.Request{On: true})
	if err != nil {
		t.Fatalf("first run: %v\n%s", err, out.String())
	}
	p := first.Paths

	// A descriptor that says the default block while the config binds 49200.
	if err := writePortableDescriptor(p, portable.DefaultPorts()); err != nil {
		t.Fatal(err)
	}
	again, err := setupPortable(&out, strings.NewReader(""), true, portable.DefaultPorts(), false, portable.Request{On: true})
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	if again.Ports.Base != 49200 {
		t.Errorf("a stale descriptor decided the block: %d, but the config binds 49200", again.Ports.Base)
	}
	if d, _ := portable.ReadDescriptor(p.Descriptor); d.PortBase != 49200 {
		t.Errorf("the descriptor still records %d after a run on 49200", d.PortBase)
	}

	// One listener moved by hand: not a block, so refused, naming the key.
	body, err := os.ReadFile(p.Config)
	if err != nil {
		t.Fatal(err)
	}
	edited := strings.Replace(string(body), "health_addr: "+portable.Addr(49204), "health_addr: "+portable.Addr(49999), 1)
	if edited == string(body) {
		t.Fatal("the test could not find health_addr in the generated config")
	}
	if err := os.WriteFile(p.Config, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = setupPortable(&out, strings.NewReader(""), true, portable.DefaultPorts(), false, portable.Request{On: true})
	if err == nil || !strings.Contains(err.Error(), "listener.health_addr") {
		t.Errorf("a config with one listener moved out of the block: err = %v, want a refusal naming "+
			"listener.health_addr", err)
	}
}

// TestSetupPortable_RefusesAReusedConfigOffLoopback. The descriptor advertises 127.0.0.1
// for every listener. A reused config edited to bind_loopback_only: false with
// forward_proxy_addr 127.0.0.2:49200 was accepted -- clients went to an address the proxy
// did not bind -- and 0.0.0.0 put the proxy on every interface.
func TestSetupPortable_RefusesAReusedConfigOffLoopback(t *testing.T) {
	for _, tc := range []struct{ name, forward string }{
		{"another loopback address", "127.0.0.2:49200"},
		{"every interface", "0.0.0.0:49200"},
		{"an empty host", ":49200"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			var out strings.Builder
			first, err := setupPortable(&out, strings.NewReader(""), true, portable.PortsFrom(49200), true, portable.Request{On: true})
			if err != nil {
				t.Fatal(err)
			}
			body, err := os.ReadFile(first.Paths.Config)
			if err != nil {
				t.Fatal(err)
			}
			edited := strings.Replace(string(body), "bind_loopback_only: true", "bind_loopback_only: false", 1)
			edited = strings.Replace(edited, "forward_proxy_addr: "+portable.Addr(49200), "forward_proxy_addr: "+tc.forward, 1)
			if edited == string(body) || !strings.Contains(edited, tc.forward) {
				t.Fatal("the test could not edit the generated config")
			}
			if err := os.WriteFile(first.Paths.Config, []byte(edited), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err = setupPortable(&out, strings.NewReader(""), true, portable.DefaultPorts(), false, portable.Request{On: true})
			if err == nil {
				t.Fatalf("a reused config binding %s with bind_loopback_only off was accepted", tc.forward)
			}
			if !strings.Contains(err.Error(), "bind_loopback_only") {
				t.Errorf("the refusal does not name bind_loopback_only: %v", err)
			}
		})
	}
}

// TestWritePortableDescriptor_AnUnreadablePIDFileIsNotNoPIDFile. A pid file that exists
// and cannot be read may name the running server; reading it as "no record" let a second
// start overwrite both files before it failed on the ports.
func TestWritePortableDescriptor_AnUnreadablePIDFileIsNotNoPIDFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes do not deny the owner a read on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads a 0000 file")
	}
	dir := filepath.Join(t.TempDir(), portable.DirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := portable.PathsFor(dir)
	if err := os.WriteFile(p.PID, []byte("12345\n"), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(p.PID, 0o600) })
	err := writePortableDescriptor(p, portable.DefaultPorts())
	if err == nil || !strings.Contains(err.Error(), p.PID) {
		t.Fatalf("an unreadable pid file: err = %v, want a refusal naming %s", err, p.PID)
	}
	if _, serr := os.Stat(p.Descriptor); serr == nil {
		t.Error("the refused start wrote a descriptor")
	}
}

// TestSetupPortable_RefusesANonLoopbackForwardHostWithTheSwitchOn exercises the host
// comparison on its own: bind_loopback_only stays true, so only the full-address check on
// forward_proxy_addr can refuse. The config as written must be what the descriptor
// describes, even where the preset would later rewrite the host.
func TestSetupPortable_RefusesANonLoopbackForwardHostWithTheSwitchOn(t *testing.T) {
	for _, forward := range []string{"0.0.0.0:49200", "127.0.0.2:49200", ":49200"} {
		t.Run(forward, func(t *testing.T) {
			t.Chdir(t.TempDir())
			var out strings.Builder
			first, err := setupPortable(&out, strings.NewReader(""), true, portable.PortsFrom(49200), true, portable.Request{On: true})
			if err != nil {
				t.Fatal(err)
			}
			body, err := os.ReadFile(first.Paths.Config)
			if err != nil {
				t.Fatal(err)
			}
			edited := strings.Replace(string(body), "forward_proxy_addr: "+portable.Addr(49200), "forward_proxy_addr: "+forward, 1)
			if !strings.Contains(edited, "bind_loopback_only: true") || !strings.Contains(edited, "forward_proxy_addr: "+forward) {
				t.Fatal("the test could not edit the generated config")
			}
			if err := os.WriteFile(first.Paths.Config, []byte(edited), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err = setupPortable(&out, strings.NewReader(""), true, portable.DefaultPorts(), false, portable.Request{On: true})
			if err == nil || !strings.Contains(err.Error(), "listener.forward_proxy_addr") {
				t.Errorf("forward_proxy_addr %s with bind_loopback_only on: err = %v, want a refusal "+
					"naming listener.forward_proxy_addr", forward, err)
			}
		})
	}
}

// TestSetupPortable_RefusesASymlinkedRoot. RefuseDir judges the path string, so a
// .cortex-portable that links to an empty directory elsewhere passed, and setup chmod'd
// the target and wrote the config, CA and history there.
func TestSetupPortable_RefusesASymlinkedRoot(t *testing.T) {
	run := t.TempDir()
	t.Chdir(run)
	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(run, portable.DirName)); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	var out strings.Builder
	_, err := setupPortable(&out, strings.NewReader(""), true, portable.DefaultPorts(), false, portable.Request{On: true})
	if err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("a symlinked %s: err = %v, want a refusal naming the link", portable.DirName, err)
	}
	if ents, _ := os.ReadDir(elsewhere); len(ents) != 0 {
		t.Errorf("setup wrote through the link into %s: %v", elsewhere, ents)
	}
}
