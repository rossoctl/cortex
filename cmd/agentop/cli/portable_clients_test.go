package cli

import (
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/rossoctl/cortex/cmd/agentop/internal/testhome"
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
}

// portableClientExempt are the commands in portableWorks the test cannot run, and why.
var portableClientExempt = map[string]string{
	"observe": "a full-screen viewer; its endpoint is portableObserveLocal, and " +
		"TestPortableObserve_TheViewerGetsNothingThatWritesHome holds what it may write",
	"update": "talks to GitHub's release API, not to a running Cortex",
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
	installReaders := []string{"cost", "export", "import", "norecord", "pipeline", "report"}
	for _, name := range names {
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
			got := install["session API"].take()
			install["stats"].take()
			if slices.Contains(installReaders, name) && len(got) == 0 {
				t.Errorf("`cortex %s` with portable mode off did not reach the install's session API, "+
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
		if !slices.Contains(installReaders, name) && name != "exec" && name != "pricing" {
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
	} {
		if got := portableNeedsNoInstance(c.cmd, c.args); got != c.want {
			t.Errorf("portableNeedsNoInstance(%q, %q) = %v, want %v", c.cmd, c.args, got, c.want)
		}
	}
}
