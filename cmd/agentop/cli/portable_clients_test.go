package cli

import (
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/rossoctl/cortex/cmd/agentop/edit"
	"github.com/rossoctl/cortex/cmd/agentop/internal/testhome"
	"github.com/rossoctl/cortex/cmd/agentop/tui"
	"github.com/rossoctl/cortex/core/portable"
)

// recordingServer is a stand-in Cortex endpoint that records every request path it is sent
// and answers 503, so a command stops after its first request instead of going on.
type recordingServer struct {
	mu    sync.Mutex
	paths []string
}

func (s *recordingServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.paths = append(s.paths, r.Method+" "+r.URL.Path)
	s.mu.Unlock()
	http.Error(w, "stand-in", http.StatusServiceUnavailable)
}

func (s *recordingServer) take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.paths
	s.paths = nil
	return out
}

// serveOn starts a recordingServer on l, stopped at the end of the test.
func serveOn(t *testing.T, l net.Listener) *recordingServer {
	t.Helper()
	rs := &recordingServer{}
	srv := &http.Server{Handler: rs} //nolint:gosec // a test server on loopback
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	return rs
}

// freePortableBlock finds a port block whose session API and stats ports (base+1, base+2)
// are free on the loopback address portable mode dials, and returns their listeners.
func freePortableBlock(t *testing.T) (portable.Ports, net.Listener, net.Listener) {
	t.Helper()
	for range 50 {
		ports := portable.PortsFrom(40000 + rand.IntN(20000)) //nolint:gosec // picking a port
		api, err := net.Listen("tcp", portable.Addr(ports.SessionAPI))
		if err != nil {
			continue
		}
		stats, err := net.Listen("tcp", portable.Addr(ports.Stats))
		if err != nil {
			_ = api.Close()
			continue
		}
		return ports, api, stats
	}
	t.Fatal("no free port block on loopback")
	return portable.Ports{}, nil, nil
}

// portableClientCases are the arguments each command that portable mode allows is run with
// here: enough that it makes its request to the Cortex. A command added to portableWorks
// must have a case, or a reason in portableClientExempt.
var portableClientCases = map[string][]string{
	"exec":     {"--print"},
	"cost":     {"--window", "7d"},
	"report":   {"sessions"},
	"export":   nil,
	"norecord": {"0105740a-7abd-466b-bc17-dbcabc96a05c"},
	"pricing":  nil,
	"pipeline": {"get"},
	"import":   {"--dry-run"},
	// With no action server lists the servers in the config, and checks that the proxy which
	// reloads it is up: a request to the stats port.
	"server":         nil,
	"export-content": {"--list"},
	// list reads the config's slots and, with Cortex running, how many scripts loaded.
	"script": {"list"},
	// doctor checks this directory's own instance: its ports from portable.json.
	"doctor": nil,
}

// portableClientExempt are the commands in portableWorks the test cannot run, and why.
var portableClientExempt = map[string]string{
	"observe": "a full-screen viewer; its endpoint is portableObserveLocal, and " +
		"TestPortableObserve_TheViewerGetsNothingThatWritesHome holds what it may write",
	"update": "talks to GitHub's release API, not to a running Cortex",
	"tools": "reads agents' logs and talks to no Cortex; --write takes the config to change " +
		"as an argument, so it never picks the install's by itself",
}

// TestPortableWorks_ClientsReachThePortableCortexNotTheInstall is #2474's guard, and the
// reason portableWorks can grow at all. A command was refused in portable mode because,
// run from a portable directory, it read ~/.cortex/config.yaml and so talked to an
// INSTALLED Cortex: the user saw the install's sessions and spend, or changed it, while
// looking at a directory of their own (the comment on portableRefusesCommand).
//
// So each allowed command runs here, through Main, with BOTH a portable directory and an
// install present, each answered by a recording stand-in, and must reach the portable
// Cortex and never the install, and write nothing under the home directory. A control
// run with portable mode off proves the install is really there to be reached.
func TestPortableWorks_ClientsReachThePortableCortexNotTheInstall(t *testing.T) {
	for _, name := range portableWorks {
		_, hasCase := portableClientCases[name]
		if _, exempt := portableClientExempt[name]; !hasCase && !exempt {
			t.Errorf("%q is in portableWorks with no case in portableClientCases: add one, "+
				"so it is shown to reach the portable Cortex and not the install", name)
		}
	}
	for name := range portableClientCases {
		if !slices.Contains(portableWorks, name) {
			t.Errorf("portableClientCases has %q, which portableWorks does not allow", name)
		}
	}

	// Main sets argvPrefix from its first argument, and later tests in this process read it
	// (setup's "re-run cortex setup"), so it is put back too.
	prevReq, prevResolved, prevArgv := portableReq, portableResolved, argvPrefix
	t.Cleanup(func() { portableReq, portableResolved, argvPrefix = prevReq, prevResolved, prevArgv })
	noCortexAnswers(t)

	// The install: two stand-ins, named by ~/.cortex/config.yaml under a decoy home.
	installAPI, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	installStats, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	install := map[string]*recordingServer{
		"session API": serveOn(t, installAPI),
		"stats":       serveOn(t, installStats),
	}
	home := t.TempDir()
	testhome.Set(t, home) // HOME, and USERPROFILE, which os.UserHomeDir reads on Windows
	if err := os.MkdirAll(filepath.Join(home, ".cortex"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := fmt.Sprintf("listener:\n  session_api_addr: %s\nstats:\n  address: %s\n",
		installAPI.Addr(), installStats.Addr())
	if err := os.WriteFile(filepath.Join(home, ".cortex", "config.yaml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	// The portable directory: a descriptor naming a block whose two ports are stand-ins.
	ports, pAPI, pStats := freePortableBlock(t)
	portableSrv := map[string]*recordingServer{
		"session API": serveOn(t, pAPI),
		"stats":       serveOn(t, pStats),
	}
	run := t.TempDir()
	t.Chdir(run)
	p := portable.PathsFor(filepath.Join(run, portable.DirName))
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	b, _ := portable.Descriptor{Dir: p.Dir, PortBase: ports.Base, Schema: portable.Schema}.Marshal()
	if err := os.WriteFile(p.Descriptor, b, 0o600); err != nil {
		t.Fatal(err)
	}
	// Its config, which server reads and changes in portable mode.
	pcfg := fmt.Sprintf("listener:\n  session_api_addr: %s\nstats:\n  address: %s\n",
		portable.Addr(ports.SessionAPI), portable.Addr(ports.Stats))
	if err := os.WriteFile(p.Config, []byte(pcfg), 0o600); err != nil {
		t.Fatal(err)
	}

	names := make([]string, 0, len(portableClientCases))
	for name := range portableClientCases {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		args := portableClientCases[name]
		t.Run(name, func(t *testing.T) {
			before := portableFingerprint(t, home)
			portableReq, portableResolved = portable.Request{}, nil
			Main([]string{"/usr/local/bin/cortex"}, append([]string{"--portable", name}, args...))

			reached := 0
			for _, srv := range portableSrv {
				reached += len(srv.take())
			}
			if reached == 0 {
				t.Errorf("`cortex --portable %s` sent nothing to the portable Cortex (ports %d-%d)",
					name, ports.Base, ports.Base+4)
			}
			for role, srv := range install {
				if got := srv.take(); len(got) > 0 {
					t.Errorf("`cortex --portable %s` reached the INSTALLED Cortex's %s: %v", name, role, got)
				}
			}
			if after := portableFingerprint(t, home); !mapsEqual(before, after) {
				t.Errorf("`cortex --portable %s` changed the home directory, outside the portable one", name)
			}
		})
	}

	// Control, and the promise that this is a PORTABLE change only: with portable mode off,
	// every command behaves as before #2474. Those that find their Cortex through
	// ~/.cortex/config.yaml reach the install's stand-in and never the portable one, and
	// pricing and exec keep their fixed default, the install's stats port. Without this, an
	// install config that failed to load would also pass every case above for the wrong
	// reason.
	installReaders := []string{"cost", "export", "export-content", "import", "norecord", "pipeline", "report", "script", "server"}
	// The install's doctor plans setup's steps against a real machine (launchd, the shell
	// profile, agent settings); its own tests cover it, and it reads no portable Cortex.
	offSkip := map[string]bool{"doctor": true}
	for _, name := range names {
		if offSkip[name] {
			continue
		}
		args := portableClientCases[name]
		t.Run("portable mode off: "+name, func(t *testing.T) {
			portableReq, portableResolved = portable.Request{}, nil
			Main([]string{"/usr/local/bin/cortex"}, append([]string{name}, args...))
			for role, srv := range portableSrv {
				if got := srv.take(); len(got) > 0 {
					t.Errorf("`cortex %s` reached the PORTABLE Cortex's %s with portable mode off: %v",
						name, role, got)
				}
			}
			got := append(install["session API"].take(), install["stats"].take()...)
			if slices.Contains(installReaders, name) && len(got) == 0 {
				t.Errorf("`cortex %s` with portable mode off did not reach the install's Cortex, "+
					"as it did before this change", name)
			}
		})
	}
	t.Run("portable mode off: the stats-port defaults are the install's", func(t *testing.T) {
		portableReq = portable.Request{}
		if got := portableOrDefaultStatsURL(); got != defaultCortexStatsURL {
			t.Errorf("portableOrDefaultStatsURL() = %q, want %q", got, defaultCortexStatsURL)
		}
		if got, want := clientSessionEndpoint(), localSessionEndpoint(); got != want {
			t.Errorf("clientSessionEndpoint() = %q, want localSessionEndpoint()'s %q", got, want)
		}
		if got, want := clientConfigProblem(), localConfigProblem(); got != want {
			t.Errorf("clientConfigProblem() = %q, want localConfigProblem()'s %q", got, want)
		}
	})
	for _, name := range names {
		if !slices.Contains(installReaders, name) && name != "exec" && name != "pricing" && !offSkip[name] {
			t.Errorf("%q has no portable-mode-off control: add it to installReaders, or say why not", name)
		}
	}
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

// TestPortableNeedsNoInstance_LocalOnlyActions (CodeRabbit on #2475): an action that prints
// only local output -- a positional help, pipeline's usage, report's column list -- needs no
// portable Cortex, so Main does not look for one and fail where none runs. Actions that fetch
// from the proxy still do.
func TestPortableNeedsNoInstance_LocalOnlyActions(t *testing.T) {
	for _, c := range []struct {
		cmd  string
		args []string
		want bool
	}{
		{"pipeline", []string{"help"}, true},
		{"pipeline", nil, true},
		{"pipeline", []string{"get"}, false},
		{"pipeline", []string{"get", "--json"}, false},
		{"report", []string{"help"}, true},
		{"report", nil, true},
		{"report", []string{"sessions", "--columns", "list"}, true},
		{"report", []string{"events", "--columns=list"}, true},
		{"report", []string{"sessions", "--columns=list", "--columns=TOKENS"}, false},
		{"report", []string{"sessions", "--columns", "TOKENS", "--columns", "list"}, true},
		{"report", []string{"sessions"}, false},
		{"report", []string{"events", "--session", "s1"}, false},
		{"report", []string{"sessions", "--columns", "TOKENS,COST"}, false},
		{"cost", []string{"--window", "7d"}, false},
		{"cost", []string{"--help"}, true},
		{"export", []string{"--endpoint", "http://127.0.0.1:1"}, true},
		// Only pipeline and report read a positional help (clawgenti on #2475): for the others
		// the lookup must still run, so its "no portable Cortex has run here" is what is said.
		{"cost", []string{"help"}, false},
		{"norecord", []string{"help"}, false},
		{"export", []string{"help"}, false},
		{"import", []string{"help"}, false},
		// server --config names its file, so it needs no Cortex (clawgenti on #2477).
		{"server", []string{"--config", "./x.yaml"}, true},
		{"server", []string{"help"}, true}, // as --help is (CodeRabbit on #2477)
		{"server", []string{"list"}, false},
		{"server", []string{"list", "--config=./x.yaml"}, true},
		{"server", []string{"--config="}, false},
		{"server", nil, false},
		{"script", []string{"list", "--config", "./x.yaml"}, true},
		{"script", []string{"list"}, false},
	} {
		if got := portableNeedsNoInstance(c.cmd, c.args); got != c.want {
			t.Errorf("portableNeedsNoInstance(%q, %q) = %v, want %v", c.cmd, c.args, got, c.want)
		}
	}
}

// TestPortableObserveOptions_OwnDirectoryKeepsRYAndEInside is #2474's stage 3 for the viewer.
// With THIS directory's portable Cortex, `r` and `y` are on and write inside
// ./.cortex-portable, and `e` edits its config once its stats server answers. With a Cortex
// borrowed from elsewhere there is no directory here to write into, so all three stay off.
func TestPortableObserveOptions_OwnDirectoryKeepsRYAndEInside(t *testing.T) {
	prevReq, prevOwn, prevResolved := portableReq, portableOwnDir, portableResolved
	t.Cleanup(func() {
		portableReq, portableOwnDir, portableResolved = prevReq, prevOwn, prevResolved
		tui.SetStateDir("")
		edit.SetTempDir("")
	})
	portableReq = portable.Request{On: true}
	p := portable.PathsFor(filepath.Join(t.TempDir(), portable.DirName))
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		t.Fatal(err)
	}

	t.Run("borrowed: r, y and e stay off", func(t *testing.T) {
		tui.SetStateDir("")
		portableOwnDir = func() (portable.Paths, bool) { return portable.Paths{}, false }
		var opts tui.RunOptions
		portableObserveOptions(&opts, false)
		if opts.NoYank == "" || opts.NoRename == "" || opts.LocalConfigPath != "" {
			t.Errorf("a borrowed Cortex left y, r or e on: %+v", opts)
		}
		if got, _ := tui.SessionMetadataPath(); strings.HasPrefix(got, p.Dir) {
			t.Errorf("nicknames would be written to %s for a borrowed Cortex", got)
		}

		// The viewer's Other-row hint says where to change a borrowed Cortex (CodeRabbit on
		// #2477); only a borrowed one, so an install's hint is unchanged (clawgenti on #2477).
		prevBorrowed, prevInstall := portableBorrowed, portableBorrowedInstall
		t.Cleanup(func() {
			portableBorrowed, portableBorrowedInstall = prevBorrowed, prevInstall
			tui.SetServerBorrowed(false)
			tui.SetServerCommand("")
		})
		portableBorrowed = "using the portable Cortex in /elsewhere"
		portableObserveOptions(&tui.RunOptions{}, false)
		if !tui.ServerBorrowed() {
			t.Error("a borrowed Cortex did not tell the viewer it is borrowed")
		}
		portableBorrowed = ""
		portableObserveOptions(&tui.RunOptions{}, false)
		if tui.ServerBorrowed() {
			t.Error("no borrowed Cortex, and the viewer was told it is borrowed")
		}
		if !strings.Contains(tui.ServerCommand(), "--portable") {
			t.Errorf("portable mode's server hint is %q, want the portable command", tui.ServerCommand())
		}
		// Fallen back to the INSTALLED Cortex: not "started in another directory", and the
		// hint names the install's command, which is what changes it (clawgenti on #2477).
		portableBorrowed, portableBorrowedInstall = "using the installed Cortex on 127.0.0.1:47600", true
		portableObserveOptions(&tui.RunOptions{}, false)
		if tui.ServerBorrowed() || tui.ServerCommand() != "cortex server" {
			t.Errorf("the installed Cortex: borrowed=%v, server hint %q; want false and cortex server",
				tui.ServerBorrowed(), tui.ServerCommand())
		}
	})

	t.Run("own: r and y write inside, e waits for the proxy", func(t *testing.T) {
		portableOwnDir = func() (portable.Paths, bool) { return p, true }
		portableResolved = &portable.Ports{Stats: 1} // nothing answers: e stays off
		var opts tui.RunOptions
		portableObserveOptions(&opts, false)
		if opts.NoYank != "" || opts.NoRename != "" {
			t.Errorf("this directory's Cortex left y or r off: %q %q", opts.NoYank, opts.NoRename)
		}
		if got, _ := tui.SessionMetadataPath(); got != p.SessionMetadata {
			t.Errorf("nicknames go to %q, want %q, inside the portable directory", got, p.SessionMetadata)
		}
		if opts.LocalConfigPath != "" {
			t.Errorf("e offered with no proxy answering: %q", opts.LocalConfigPath)
		}
	})

	t.Run("own, proxy up: e edits this directory's config", func(t *testing.T) {
		l, err := net.Listen("tcp", portable.Addr(0))
		if err != nil {
			t.Fatal(err)
		}
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { //nolint:gosec // a test server
			_, _ = w.Write([]byte(`{"reloads_ok":0}`))
		})}
		go func() { _ = srv.Serve(l) }()
		t.Cleanup(func() { _ = srv.Close() })
		portableOwnDir = func() (portable.Paths, bool) { return p, true }
		portableResolved = &portable.Ports{Stats: l.Addr().(*net.TCPAddr).Port}
		var opts tui.RunOptions
		portableObserveOptions(&opts, false)
		if opts.LocalConfigPath != p.Config {
			t.Errorf("e edits %q, want this directory's config %q", opts.LocalConfigPath, p.Config)
		}

		// A config.yaml linked elsewhere -- an installed Cortex's, say -- turns e, r and y off:
		// e would write through the link (CodeRabbit on #2477).
		target := filepath.Join(t.TempDir(), "installed.yaml")
		if err := os.WriteFile(target, []byte("mode: proxy-sidecar\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, p.Config); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(p.Config) })
		tui.SetStateDir("")
		opts = tui.RunOptions{}
		portableObserveOptions(&opts, false)
		if opts.LocalConfigPath != "" || opts.NoYank == "" || opts.NoRename == "" {
			t.Errorf("a symlinked config.yaml left e, r or y on: %+v", opts)
		}
	})
}

// TestServerTarget_PortableRefusesALinkedConfigAndKeepsItsTempFiles (CodeRabbit on #2477): a
// default portable server command refuses a config.yaml or portable directory that is a
// symlink, since the write would go through it, and checks a change in this directory's
// edits/ rather than the system temp directory. --config may still name a link.
func TestServerTarget_PortableRefusesALinkedConfigAndKeepsItsTempFiles(t *testing.T) {
	prevReq, prevOwn := portableReq, portableOwnDir
	t.Cleanup(func() { portableReq, portableOwnDir = prevReq, prevOwn; edit.SetTempDir("") })
	portableReq = portable.Request{On: true}
	p := portable.PathsFor(filepath.Join(t.TempDir(), portable.DirName))
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	portableOwnDir = func() (portable.Paths, bool) { return p, true }
	body := "mode: proxy-sidecar\nstats:\n  address: \"127.0.0.1:1\"\n"
	if err := os.WriteFile(p.Config, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, path, _, err := serverTarget(""); err != nil || path != p.Config {
		t.Fatalf("an ordinary portable config: path %q, err %v", path, err)
	}
	if got := edit.TempDir(); got != p.Edits {
		t.Errorf("a server change is checked in %q, want %q", got, p.Edits)
	}

	target := filepath.Join(t.TempDir(), "installed.yaml")
	if err := os.WriteFile(target, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(p.Config); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, p.Config); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := serverTarget(""); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Errorf("a config.yaml linked outside was accepted: %v", err)
	}
	if _, path, _, err := serverTarget(p.Config); err != nil || path != p.Config {
		t.Errorf("--config naming the link was refused: %v", err)
	}
}

// TestPortableOwnDir_OnlyThisDirectorysOwnInstance: a borrowed Cortex, or none resolved, is
// not this directory's, and neither is a directory without a readable descriptor.
func TestPortableOwnDir_OnlyThisDirectorysOwnInstance(t *testing.T) {
	prevResolved, prevBorrowed := portableResolved, portableBorrowed
	t.Cleanup(func() { portableResolved, portableBorrowed = prevResolved, prevBorrowed })
	run := t.TempDir()
	t.Chdir(run)
	p := portable.PathsFor(filepath.Join(run, portable.DirName))

	portableResolved, portableBorrowed = &portable.Ports{}, ""
	if _, ok := portableOwnDir(); ok {
		t.Error("a directory with no descriptor counted as this directory's own instance")
	}
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	b, _ := portable.Descriptor{Dir: p.Dir, Schema: portable.Schema}.Marshal()
	if err := os.WriteFile(p.Descriptor, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, ok := portableOwnDir(); !ok || got.Dir != p.Dir {
		t.Errorf("portableOwnDir() = %+v, %v; want this directory's", got, ok)
	}
	portableBorrowed = "using the portable Cortex at ..."
	if _, ok := portableOwnDir(); ok {
		t.Error("a borrowed Cortex counted as this directory's own")
	}
	portableResolved, portableBorrowed = nil, ""
	if _, ok := portableOwnDir(); ok {
		t.Error("no resolved instance counted as this directory's own")
	}
}

// TestPortableExportListFolder: the export's hints name the folder the Cortex in use reads its
// lists from. Unchanged (~/.cortex) with portable mode off and for a borrowed install; this
// directory's .cortex-portable for its own Cortex (#2474).
func TestPortableExportListFolder(t *testing.T) {
	prevReq, prevOwn, prevInstall, prevResolved := portableReq, portableOwnDir, portableBorrowedInstall, portableResolved
	prevNamed := exportNamedEndpoint
	t.Cleanup(func() {
		portableReq, portableOwnDir, portableBorrowedInstall, portableResolved = prevReq, prevOwn, prevInstall, prevResolved
		exportNamedEndpoint = prevNamed
	})
	// runExportContent sets exportNamedEndpoint for its run and leaves it set, so an
	// export-content test with --endpoint that ran earlier in this process would make
	// every case below report the install's wording.
	exportNamedEndpoint = false
	own := func(ok bool) func() (portable.Paths, bool) {
		return func() (portable.Paths, bool) { return portable.Paths{}, ok }
	}
	cases := []struct {
		name         string
		on, install  bool
		ownDir       bool
		want         string
		wantPortable bool
	}{
		{"portable mode off", false, false, false, "", false},
		{"a borrowed install", true, true, false, "", false},
		{"this directory's Cortex", true, false, true, "./" + portable.DirName, true},
		{"a portable Cortex elsewhere", true, false, false, "the " + portable.DirName + " folder of the portable Cortex in use", true},
	}
	for _, c := range cases {
		portableReq, portableBorrowedInstall, portableOwnDir = portable.Request{On: c.on}, c.install, own(c.ownDir)
		portableResolved = &portable.Ports{}
		got, ok := portableExportListFolder()
		if got != c.want || ok != c.wantPortable {
			t.Errorf("%s: portableExportListFolder() = %q, %v; want %q, %v", c.name, got, ok, c.want, c.wantPortable)
		}
	}
	// --endpoint, with this directory's own descriptor resolved: the proxy named may still read
	// ~/.cortex (CodeRabbit on #2478).
	portableReq, portableBorrowedInstall, portableOwnDir, portableResolved = portable.Request{On: true}, false, own(true), &portable.Ports{}
	exportNamedEndpoint = true
	if got, ok := portableExportListFolder(); ok {
		t.Errorf("--endpoint in an owned directory: portableExportListFolder() = %q, want the install's wording", got)
	}
	exportNamedEndpoint = false
	// --endpoint: Main resolved no instance, and the proxy named may read ~/.cortex.
	portableReq, portableBorrowedInstall, portableOwnDir, portableResolved = portable.Request{On: true}, false, own(false), nil
	if got, ok := portableExportListFolder(); ok {
		t.Errorf("with --endpoint (no instance resolved): portableExportListFolder() = %q, want the install's wording", got)
	}
}

// TestPortableServerUsage: server --help says where portable mode writes (clawgenti on #2477),
// and is the install's text, unchanged, with portable mode off.
func TestPortableServerUsage(t *testing.T) {
	prev := portableReq
	t.Cleanup(func() { portableReq = prev })
	portableReq = portable.Request{}
	if got := portableServerUsage(); got != serverUsage {
		t.Error("portable mode off: server's usage changed")
	}
	portableReq = portable.Request{On: true}
	got := portableServerUsage()
	if !strings.Contains(got, portable.DirName+"/config.yaml") {
		t.Errorf("portable mode: server's usage does not say it writes ./%s/config.yaml:\n%s", portable.DirName, got)
	}
	// The body too (bingo run on #2478): the portable command, and no "kept in ~/.cortex".
	if !strings.Contains(got, "cortex --portable server add <name>") || strings.Contains(got, "kept in\n~/.cortex") {
		t.Errorf("portable mode: server's usage body still reads as the install's:\n%s", got)
	}
}

// TestServerCmd: server's hints name a command that changes this directory's config in
// portable mode, and the install's command otherwise (clawgenti on #2477).
func TestServerCmd(t *testing.T) {
	prev := portableReq
	t.Cleanup(func() { portableReq = prev })
	portableReq = portable.Request{}
	if got := serverCmd("add gw <url>"); got != "cortex server add gw <url>" {
		t.Errorf("portable mode off: serverCmd = %q", got)
	}
	portableReq = portable.Request{On: true}
	if got := serverCmd("add gw <url>"); !strings.Contains(got, "--portable server add gw <url>") &&
		!strings.Contains(got, "cortex-portable server add gw <url>") {
		t.Errorf("portable mode: serverCmd = %q, want the portable spelling", got)
	}
}

// TestPortableReport_ReadsThePortableNicknames (CodeRabbit on #2478): with this directory's own
// portable Cortex, report reads the nicknames `r` saved in ./.cortex-portable, not
// ~/.cortex's; and it still names no session from Claude Code's transcripts.
func TestPortableReport_ReadsThePortableNicknames(t *testing.T) {
	prevReq, prevOwn := portableReq, portableOwnDir
	t.Cleanup(func() { portableReq, portableOwnDir = prevReq, prevOwn; tui.SetStateDir("") })
	p := portable.PathsFor(filepath.Join(t.TempDir(), portable.DirName))
	portableReq = portable.Request{On: true}
	portableOwnDir = func() (portable.Paths, bool) { return p, true }
	tui.SetStateDir("")
	f := addReportFlags(flag.NewFlagSet("report", flag.ContinueOnError))
	*f.endpoint = "http://127.0.0.1:1"
	o, code := f.options("cortex report", io.Discard)
	if code != 0 {
		t.Fatalf("options: exit %d", code)
	}
	if got, _ := tui.SessionMetadataPath(); got != p.SessionMetadata {
		t.Errorf("report reads nicknames from %q, want %q", got, p.SessionMetadata)
	}
	if o.Harvest != nil {
		t.Error("portable report harvests Claude Code's transcripts into ~/.cortex")
	}
}

// TestScriptRoot_PortableUsesItsOwnPluginsFolder: script install copies into
// ./.cortex-portable/plugins in portable mode, where a portable proxy looks (#2474);
// ~/.cortex/plugins with portable mode off; and refuses a Cortex borrowed from elsewhere.
func TestScriptRoot_PortableUsesItsOwnPluginsFolder(t *testing.T) {
	prevReq, prevOwn := portableReq, portableOwnDir
	t.Cleanup(func() { portableReq, portableOwnDir = prevReq, prevOwn })
	home := t.TempDir()
	testhome.Set(t, home)
	p := portable.PathsFor(filepath.Join(t.TempDir(), portable.DirName))
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		t.Fatal(err)
	}

	portableReq = portable.Request{}
	if got, err := scriptRoot(); err != nil || got != filepath.Join(home, ".cortex", "plugins") {
		t.Errorf("portable mode off: scriptRoot() = %q, %v; want ~/.cortex/plugins", got, err)
	}
	portableReq = portable.Request{On: true}
	portableOwnDir = func() (portable.Paths, bool) { return p, true }
	if got, err := scriptRoot(); err != nil || got != p.Plugins {
		t.Errorf("this directory's Cortex: scriptRoot() = %q, %v; want %q", got, err, p.Plugins)
	}
	// A plugins/ that is a symlink is refused: install copies into it (clawgenti on #2478).
	if err := os.Symlink(t.TempDir(), p.Plugins); err != nil {
		t.Fatal(err)
	}
	if got, err := scriptRoot(); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Errorf("a symlinked plugins/: scriptRoot() = %q, %v; want a refusal", got, err)
	}
	portableOwnDir = func() (portable.Paths, bool) { return portable.Paths{}, false }
	if got, err := scriptRoot(); err == nil {
		t.Errorf("a borrowed Cortex: scriptRoot() = %q, want a refusal", got)
	}
}

// TestScriptCmd: script's hints name the portable command in portable mode, and the
// install's otherwise, as server's do.
func TestScriptCmd(t *testing.T) {
	prev := portableReq
	t.Cleanup(func() { portableReq = prev })
	portableReq = portable.Request{}
	if got := scriptCmd("list"); got != "cortex script list" {
		t.Errorf("portable mode off: scriptCmd = %q", got)
	}
	portableReq = portable.Request{On: true}
	if got := scriptCmd("list"); !strings.Contains(got, "--portable script list") && !strings.Contains(got, "cortex-portable script list") {
		t.Errorf("portable mode: scriptCmd = %q", got)
	}
}

// TestScriptAndConfigUsage_NameThePortableDirectory (clawgenti on #2478): script's --help and
// the --config help of script and server name the portable directory in portable mode, and
// are unchanged with it off.
func TestScriptAndConfigUsage_NameThePortableDirectory(t *testing.T) {
	prev := portableReq
	t.Cleanup(func() { portableReq = prev })
	portableReq = portable.Request{}
	if portableScriptUsage() != scriptUsage || !strings.Contains(configFlagUsage(), "~/.cortex/config.yaml") {
		t.Error("portable mode off: script's usage or --config's help changed")
	}
	portableReq = portable.Request{On: true}
	if got := portableScriptUsage(); !strings.Contains(got, portable.DirName+"/plugins/<name>/") ||
		!strings.Contains(got, "cortex --portable script install <name>") || strings.Contains(got, "~/.cortex/plugins/<name>/") {
		t.Errorf("portable: script's usage does not name ./%s/plugins:\n%s", portable.DirName, got)
	}
	if got := configFlagUsage(); !strings.Contains(got, portable.DirName+"/config.yaml") {
		t.Errorf("portable: --config's help is %q", got)
	}
}

// TestScriptActionHelp_IsScriptsUsage (clawgenti on #2478): an action's --help, and a bad
// flag, print script's usage, not server's. They parsed through serverFlags, which printed
// server's help, so in portable mode `script list --help` described server's config writes
// and never named the plugins folder. Through runScript, the entry point, in both modes.
func TestScriptActionHelp_IsScriptsUsage(t *testing.T) {
	prev := portableReq
	t.Cleanup(func() { portableReq = prev })
	for _, on := range []bool{false, true} {
		portableReq = portable.Request{On: on}
		for _, args := range [][]string{{"list", "--help"}, {"install", "-h"}, {"remove", "--help"}, {"list", "--bogus"}} {
			var out, errb strings.Builder
			code := runScript(args, &out, &errb)
			got := out.String() + errb.String()
			if !strings.HasSuffix(strings.TrimSpace(got), strings.TrimSpace(portableScriptUsage())) {
				t.Errorf("portable=%v script %v (exit %d) did not print script's usage:\n%s", on, args, code, got)
			}
			if strings.Contains(got, strings.TrimSpace(strings.SplitN(serverUsage, "\n", 2)[0])) {
				t.Errorf("portable=%v script %v printed server's usage:\n%s", on, args, got)
			}
			if on && !strings.Contains(got, portable.DirName+"/plugins/<name>/") {
				t.Errorf("portable script %v does not name ./%s/plugins:\n%s", args, portable.DirName, got)
			}
		}
	}
}

// TestLoadScriptTarget_PortableConfigMustBeThisDirectorys (CodeRabbit on #2478): in portable
// mode the plugins folder is always this directory's, so --config naming another Cortex's
// file (an install's) is refused rather than paired with it; this directory's own config is
// accepted, named or not.
func TestLoadScriptTarget_PortableConfigMustBeThisDirectorys(t *testing.T) {
	prevReq, prevOwn := portableReq, portableOwnDir
	t.Cleanup(func() { portableReq, portableOwnDir = prevReq, prevOwn; edit.SetTempDir("") })
	portableReq = portable.Request{On: true}
	p := portable.PathsFor(filepath.Join(t.TempDir(), portable.DirName))
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	portableOwnDir = func() (portable.Paths, bool) { return p, true }
	body := "mode: proxy-sidecar\nstats:\n  address: \"127.0.0.1:1\"\n"
	other := filepath.Join(t.TempDir(), "config.yaml")
	for _, f := range []string{p.Config, other} {
		if err := os.WriteFile(f, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The relative spelling of the same file is this directory's config too (CodeRabbit on
	// #2478), and every accepted form checks its change in this directory's edits/.
	t.Chdir(filepath.Dir(p.Dir))
	for _, cfg := range []string{"", p.Config, filepath.Join(".", portable.DirName, portable.ConfigFile)} {
		edit.SetTempDir("")
		if tg, err := loadScriptTarget(cfg); err != nil || tg.root != p.Plugins {
			t.Errorf("--config %q: root %q, err %v; want this directory's plugins", cfg, tg.root, err)
		}
		if got := edit.TempDir(); got != p.Edits {
			t.Errorf("--config %q: a change is checked in %q, want %q", cfg, got, p.Edits)
		}
	}
	if _, err := loadScriptTarget(other); err == nil || !strings.Contains(err.Error(), "not this directory's config") {
		t.Errorf("--config naming another Cortex's file was accepted: %v", err)
	}
}

// TestPortableUsageText (bingo run on #2478): in portable mode a usage or hint text names
// each command portable mode runs as the portable command, and leaves the ones it refuses,
// and words that only start like a command, alone. Unchanged with portable mode off.
func TestPortableUsageText(t *testing.T) {
	prev := portableReq
	t.Cleanup(func() { portableReq = prev })
	in := "cortex report events --session ID; cortex export-content; cortex setup; cortex reports; cortex --portable rm"
	portableReq = portable.Request{}
	if got := portableUsageText(in); got != in {
		t.Errorf("portable mode off: %q", got)
	}
	portableReq = portable.Request{On: true}
	want := "cortex --portable report events --session ID; cortex --portable export-content; cortex setup; cortex reports; cortex --portable rm"
	if got := portableUsageText(in); got != want {
		t.Errorf("portable:\n got %q\nwant %q", got, want)
	}
}

// TestPortableHelp_NamesThePortableCommand (bingo run on #2478): each portable command's
// --help, run through its entry point, names itself as the portable command and never as
// the install's `cortex <command>`, which run as printed would act on ~/.cortex.
func TestPortableHelp_NamesThePortableCommand(t *testing.T) {
	prev := portableReq
	t.Cleanup(func() { portableReq = prev })
	portableReq = portable.Request{On: true}
	for _, c := range []struct {
		cmd string
		run func(args []string, stdout, stderr io.Writer) int
		arg []string
	}{
		{"cost", runCost, []string{"--help"}},
		{"export", runExport, []string{"--help"}},
		{"import", runImport, []string{"--help"}},
		{"export-content", runExportContent, []string{"--help"}},
		{"pricing", runPricing, []string{"--help"}},
		{"norecord", runNoRecord, []string{"--help"}},
		{"report", runReport, []string{"--help"}},
		{"report events", runReport, []string{"events", "--help"}},
		{"report sessions", runReport, []string{"sessions", "--help"}},
		{"tools", runTools, []string{"--help"}},
		{"tools scan", runTools, []string{"scan", "--help"}},
		{"pipeline", runPipeline, []string{"--help"}},
		{"server", func(a []string, o, e io.Writer) int { return runServer(a, strings.NewReader(""), o, e) }, []string{"--help"}},
	} {
		var out, errb strings.Builder
		c.run(c.arg, &out, &errb)
		got := out.String() + errb.String()
		if !strings.Contains(got, "cortex --portable "+c.cmd) {
			t.Errorf("%s --help does not name cortex --portable %s:\n%s", c.cmd, c.cmd, got)
		}
		if regexp.MustCompile(`\bcortex ` + regexp.QuoteMeta(c.cmd) + `\b`).MatchString(got) {
			t.Errorf("%s --help still names the install's cortex %s:\n%s", c.cmd, c.cmd, got)
		}
	}
}

// TestPortableScriptsHint (clawgenti on #2478): in portable mode a script that did not run is
// explained by the consent a portable Cortex asks for at start; with it off there is no hint.
func TestPortableScriptsHint(t *testing.T) {
	prev := portableReq
	t.Cleanup(func() { portableReq = prev })
	portableReq = portable.Request{}
	if h := portableScriptsHint(); h != "" {
		t.Errorf("portable mode off: %q", h)
	}
	portableReq = portable.Request{On: true}
	if h := portableScriptsHint(); !strings.Contains(h, "--portable-scripts") || !strings.Contains(h, "cortex --portable") {
		t.Errorf("portable: %q", h)
	}
}
