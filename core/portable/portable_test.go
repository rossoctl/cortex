package portable

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestPortableOff_ResolutionIsIdentity is requirement 2 of this phase at its narrowest
// point: with no --portable and no CORTEX_PORTABLE, Resolve returns the ZERO VALUE.
//
// An equality assertion against Request{}, not a check of r.On, and that is the point:
// every `if req.On` downstream is then provably dead code in the off case, and a field
// added to Request later cannot acquire a non-zero default that leaks into an ordinary
// run without failing here.
func TestPortableOff_ResolutionIsIdentity(t *testing.T) {
	for _, tc := range []struct {
		name   string
		env    string
		envSet bool
	}{
		{"nothing at all", "", false},
		{"exported but empty", "", true},
		{"explicit false", "false", true},
		{"explicit 0", "0", true},
		{"explicit FALSE", "FALSE", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Resolve(false, false, tc.env, tc.envSet)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if got != (Request{}) {
				t.Errorf("Resolve(off) = %+v, want the zero Request{}: with portable mode not "+
					"asked for, nothing may be carried forward", got)
			}
		})
	}
}

// TestPortableResolve_Precedence is the precedence table from the design note, including
// the row that is the reason the rule is "the flag decides, in both directions":
// CORTEX_PORTABLE=true left in a shell rc, and --portable=false to run the real install
// for one command.
func TestPortableResolve_Precedence(t *testing.T) {
	for _, tc := range []struct {
		name         string
		flagGiven    bool
		flagValue    bool
		env          string
		envSet       bool
		wantOn       bool
		wantOverride bool
	}{
		{name: "neither", wantOn: false},
		{name: "env true alone", env: "true", envSet: true, wantOn: true},
		{name: "env 1 alone", env: "1", envSet: true, wantOn: true},
		{name: "env TRUE alone", env: "TRUE", envSet: true, wantOn: true},
		{name: "flag alone", flagGiven: true, flagValue: true, wantOn: true},
		{name: "flag false alone", flagGiven: true, flagValue: false, wantOn: false},
		{name: "flag and env agree on", flagGiven: true, flagValue: true, env: "true", envSet: true, wantOn: true},
		{name: "flag and env agree off", flagGiven: true, flagValue: false, env: "false", envSet: true, wantOn: false},
		{
			name: "flag false beats env true", flagGiven: true, flagValue: false, env: "true", envSet: true,
			wantOn: false, wantOverride: true,
		},
		{
			name: "flag true beats env false", flagGiven: true, flagValue: true, env: "false", envSet: true,
			wantOn: true, wantOverride: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Resolve(tc.flagGiven, tc.flagValue, tc.env, tc.envSet)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if got.On != tc.wantOn {
				t.Errorf("On = %v, want %v", got.On, tc.wantOn)
			}
			if (got.Override != "") != tc.wantOverride {
				t.Errorf("Override = %q, want set=%v: a disagreement between the flag and the "+
					"environment has to be said out loud, because an exported variable is invisible",
					got.Override, tc.wantOverride)
			}
			if tc.wantOn && got.Why == "" {
				t.Error("Why is empty: a run in portable mode has to be able to say what asked for it")
			}
		})
	}
}

// TestPortableResolve_RefusesAnUnreadableEnvValue holds the decision that
// CORTEX_PORTABLE=yes is an error rather than a silent false. Silently running the
// INSTALLING path on a typo is the surprise this whole mode exists to remove.
func TestPortableResolve_RefusesAnUnreadableEnvValue(t *testing.T) {
	for _, v := range []string{"yes", "on", "please", "2", "true-ish"} {
		if _, err := Resolve(false, false, v, true); err == nil {
			t.Errorf("Resolve(%s=%q) accepted it; want an error naming the variable", EnvVar, v)
		} else if !strings.Contains(err.Error(), EnvVar) {
			t.Errorf("error does not name %s: %v", EnvVar, err)
		}
	}
	// And the flag still wins over a bad value it was never going to read... no: a bad
	// value is refused whatever the flag says, because the user has a typo in their
	// environment and every later run would silently differ. Stated as a test so the
	// choice is deliberate.
	if _, err := Resolve(true, true, "yes", true); err == nil {
		t.Error("a bad CORTEX_PORTABLE was accepted because --portable was given; it must still " +
			"be reported, or the typo survives into every run that does not pass the flag")
	}
}

// TestParseFlagToken_ClaimsOnlyItsOwnSpellings. The interception in cli.Main runs before
// any dispatch, so it must be impossible for it to claim a word it was not meant to.
func TestParseFlagToken_ClaimsOnlyItsOwnSpellings(t *testing.T) {
	for _, tc := range []struct {
		arg       string
		wantOK    bool
		wantValue bool
		wantErr   bool
	}{
		{arg: "--portable", wantOK: true, wantValue: true},
		{arg: "-portable", wantOK: true, wantValue: true},
		{arg: "--portable=true", wantOK: true, wantValue: true},
		{arg: "--portable=false", wantOK: true, wantValue: false},
		{arg: "-portable=0", wantOK: true, wantValue: false},
		{arg: "--portable=maybe", wantOK: true, wantErr: true},
		{arg: "--portable-ish", wantOK: false},
		{arg: "--portableX", wantOK: false},
		{arg: "portable", wantOK: false},
		{arg: "--port", wantOK: false},
		{arg: "serve", wantOK: false},
		{arg: "", wantOK: false},
	} {
		t.Run(tc.arg, func(t *testing.T) {
			v, ok, err := ParseFlagToken(tc.arg)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want error=%v", err, tc.wantErr)
			}
			if tc.wantOK && !tc.wantErr && v != tc.wantValue {
				t.Errorf("value = %v, want %v", v, tc.wantValue)
			}
		})
	}
}

// TestRefuseDir is the table behind `--portable rm` being an os.RemoveAll of a path
// derived from $PWD. Every refusal here is a directory whose deletion would be a
// catastrophe rather than a cleanup.
func TestRefuseDir(t *testing.T) {
	home := filepath.FromSlash("/Users/x")
	cortexDir := filepath.Join(home, ".cortex")
	pwd := filepath.Join(home, "proj")
	ok := filepath.Join(pwd, DirName)

	for _, tc := range []struct {
		name   string
		dir    string
		refuse bool
	}{
		{"the ordinary case", ok, false},
		{"a sibling project", filepath.Join(home, "other", DirName), false},
		{"inside home but not home", filepath.Join(home, "scratch", DirName), false},
		{"home itself IS allowed as the parent", filepath.Join(home, DirName), false},
		{"the working directory itself", pwd, true},
		{"home itself", home, true},
		{"a parent of home", filepath.Dir(home), true},
		{"the root", string(filepath.Separator), true},
		{"one level under the root", filepath.Join(string(filepath.Separator), DirName), true},
		{"an install's own directory", cortexDir, true},
		{"inside an install's directory", filepath.Join(cortexDir, DirName), true},
		{"a ${ in the path", filepath.Join(home, "a${HOME}b", DirName), true},
		{"a newline in the path", filepath.Join(home, "a\nb", DirName), true},
		// The two the prototype refused and this does not: refusing a backslash would
		// refuse every path on Windows, and the template single-quotes the path so a
		// backslash is a plain character. #1520 was the double-quoted version of this.
		{"a double quote in the path", filepath.Join(home, `a"b`, DirName), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := RefuseDir(tc.dir, pwd, home, cortexDir)
			if (got != "") != tc.refuse {
				t.Fatalf("RefuseDir(%q) = %q, want refused=%v", tc.dir, got, tc.refuse)
			}
			// A path holding a newline is quoted with %q in its refusal, deliberately, so
			// the message stays one line; the raw path is then not a substring of it.
			if tc.refuse && !strings.Contains(tc.dir, "\n") &&
				!strings.Contains(got, filepath.Clean(tc.dir)) && !strings.Contains(got, tc.dir) {
				t.Errorf("the refusal does not name the directory it refused: %q", got)
			}
		})
	}
	// A backslash is a path separator on Windows, where "a\b" is two elements; on Unix
	// it is one directory name. Either way it must not be refused.
	t.Run("a backslash in the path", func(t *testing.T) {
		dir := filepath.Join(home, `a\b`, DirName)
		if got := RefuseDir(dir, pwd, home, cortexDir); got != "" {
			t.Errorf("RefuseDir(%q) = %q on %s; a backslash is quoted, not refused",
				dir, got, runtime.GOOS)
		}
	})
}

// TestRefuseDir_WithNoResolvableHome: os.UserHomeDir fails in a bare `env -i` and some
// systemd units. The two rows that need a home drop out; nothing else may.
func TestRefuseDir_WithNoResolvableHome(t *testing.T) {
	pwd := filepath.FromSlash("/srv/proj")
	dir := filepath.Join(pwd, DirName)
	if got := RefuseDir(dir, pwd, "", ""); got != "" {
		t.Errorf("RefuseDir with no home = %q, want accepted: a run with no $HOME is exactly "+
			"the container case portable mode is for", got)
	}
	if got := RefuseDir(pwd, pwd, "", ""); got == "" {
		t.Error("the working directory itself was accepted with no home; that refusal does not " +
			"depend on a home directory and must not go away with it")
	}
}

// TestPaths_EveryPathIsInsideTheDirectory. The derivation, not the config: if PathsFor
// ever produces something outside, every other guarantee in this mode is reading a path
// that is already wrong.
func TestPaths_EveryPathIsInsideTheDirectory(t *testing.T) {
	dir := t.TempDir()
	p := PathsFor(dir)
	for name, q := range map[string]string{
		"Config": p.Config, "CADir": p.CADir, "Sessions": p.Sessions, "Cost": p.Cost,
		"StateDB": p.StateDB, "StateDBWAL": p.StateDBWAL, "StateDBSHM": p.StateDBSHM,
		"Descriptor": p.Descriptor, "PID": p.PID, "Stamp": p.Stamp, "GitIgnore": p.GitIgnore,
	} {
		if !p.Inside(q) {
			t.Errorf("%s = %q is not inside %q", name, q, dir)
		}
	}
	// And the other direction, so Inside is not a function that answers yes to
	// everything: the test above would pass against `return true`.
	for _, q := range []string{
		filepath.Dir(dir), filepath.Join(filepath.Dir(dir), "sibling"), "",
		filepath.Join(dir+"-not-this-one", "x"),
	} {
		if p.Inside(q) {
			t.Errorf("Inside(%q) = true, want false", q)
		}
	}
}

// TestPortableConfig_SetsEveryMandatoryKey. Each key in MandatoryKeys is one whose
// absence writes outside the directory, binds something unintended, or sends something
// unintended. A generated config missing one is the bug this mode cannot ship with.
func TestPortableConfig_SetsEveryMandatoryKey(t *testing.T) {
	p := PathsFor(filepath.Join(t.TempDir(), DirName))
	body := ConfigYAML(p, DefaultPorts(), everyPlugin)
	for _, key := range MandatoryKeys {
		// The last element is the YAML key; the prefix is its block, which the flush-left
		// template indents. Checking the leaf plus a colon is what a line-oriented test
		// can say without parsing, and the companion test below loads the file for real.
		leaf := key
		if i := strings.LastIndex(key, "."); i >= 0 {
			leaf = key[i+1:]
		}
		if !strings.Contains(body, leaf+":") {
			t.Errorf("the generated config does not set %s (looked for %q)", key, leaf+":")
		}
	}
}

// TestPortableConfig_NamesNoPathOutsideTheDirectory scans the generated YAML for an
// absolute path and asserts every one of them is inside. A blunt instrument on purpose:
// it catches a key somebody adds later with a $HOME-derived default, which is how the
// prototype found context-guru's SQLite write in the first place.
func TestPortableConfig_NamesNoPathOutsideTheDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), DirName)
	p := PathsFor(dir)
	body := ConfigYAML(p, DefaultPorts(), everyPlugin)
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue // prose, including the line that names the directory itself
		}
		_, val, ok := strings.Cut(trimmed, ": ")
		if !ok {
			continue
		}
		val = strings.Trim(strings.TrimSpace(val), "'")
		if !filepath.IsAbs(val) {
			continue
		}
		if !p.Inside(val) {
			t.Errorf("the generated config names %q, which is outside %q\n  line: %s", val, dir, line)
		}
	}
}

// TestPortableConfig_TurnsTheMetricsPushOff. A deliberate difference from --local's
// template, and the one most likely to be "fixed" by somebody syncing the two.
func TestPortableConfig_TurnsTheMetricsPushOff(t *testing.T) {
	body := ConfigYAML(PathsFor(filepath.Join(t.TempDir(), DirName)), DefaultPorts(), everyPlugin)
	if !strings.Contains(body, "metrics_push:\n  enabled: false\n") {
		t.Error("the portable config does not turn the metrics push off. A trial that was told " +
			"it writes one directory it can delete did not agree to a periodic push to a central " +
			"collector; --local's template turns it ON and says so, and this one must not")
	}
}

// TestPortableConfig_ContextGuruIsOptionalAndCarriesItsStatePath. The plugin is only in
// a build that was given its tag, and it is usable here ONLY because state_db_path now
// exists upstream -- without that key it writes os.UserCacheDir() and fails open to
// memory, so the write is silent either way.
func TestPortableConfig_ContextGuruIsOptionalAndCarriesItsStatePath(t *testing.T) {
	p := PathsFor(filepath.Join(t.TempDir(), DirName))
	with := ConfigYAML(p, DefaultPorts(), everyPlugin)
	if !strings.Contains(with, "- name: context-guru") {
		t.Fatal("context-guru was asked for and is not in the pipeline")
	}
	if !strings.Contains(with, "state_db_path: "+YAMLSingleQuoted(p.StateDB)) {
		t.Error("context-guru is enabled without state_db_path: it would keep its SQLite state " +
			"outside this directory and fail open to memory, so nothing would say so")
	}
	without := ConfigYAML(p, DefaultPorts(), allBut(ContextGuruPlugin))
	if strings.Contains(without, "context-guru") {
		t.Error("a build without the context-guru tag got a config naming it; a config that names " +
			"an unregistered plugin is rejected at boot")
	}
	if strings.Contains(without, "state_db_path") {
		t.Error("state_db_path without the plugin that reads it")
	}
}

// TestPortableConfig_QuotingMatchesTheLocalTemplate: YAMLSingleQuoted is a second copy of
// cmd/cortex's yamlSingleQuoted, because core cannot import cmd/cortex. #1520 is what a
// drift here costs -- a Windows path double-quoted into YAML turned \U into an escape
// sequence and a fresh install's config did not load.
func TestPortableConfig_QuotingMatchesTheLocalTemplate(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{`/Users/x/.cortex-portable`, `'/Users/x/.cortex-portable'`},
		{`C:\Users\me\.cortex-portable\ca`, `'C:\Users\me\.cortex-portable\ca'`},
		{`/tmp/it's here`, `'/tmp/it''s here'`},
		{`/tmp/a"b`, `'/tmp/a"b'`},
	} {
		if got := YAMLSingleQuoted(tc.in); got != tc.want {
			t.Errorf("YAMLSingleQuoted(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestListing_MatchesThePathsThatAreDerived. The approval prompt is a promise:
// everything it lists is everything that exists. This holds the two halves of the
// listing to each other -- the printed names and the derived paths -- so a path added to
// PathsFor without a line in Listing() fails here, before the end-to-end test that walks
// a real directory gets the chance.
func TestListing_MatchesThePathsThatAreDerived(t *testing.T) {
	dir := filepath.Join(t.TempDir(), DirName)
	p := PathsFor(dir)
	derived := map[string]bool{}
	for _, q := range []string{p.Config, p.CADir, p.Sessions, p.Cost, p.StateDB,
		p.StateDBWAL, p.StateDBSHM, p.Descriptor, p.PID, p.Stamp, p.GitIgnore,
		p.SessionMetadata, p.SessionMetadataLock, p.Events, p.Edits, p.Plugins} {
		rel, err := filepath.Rel(dir, q)
		if err != nil {
			t.Fatalf("Rel(%q): %v", q, err)
		}
		derived[rel] = true
	}
	listed := map[string]bool{}
	for _, rel := range ListedPaths(true) {
		listed[rel] = true
	}
	for rel := range derived {
		if !listed[rel] {
			t.Errorf("PathsFor derives %q, which the approval listing does not name. Add the "+
				"line: the prompt is the promise", rel)
		}
	}
	for rel := range listed {
		if !derived[rel] {
			t.Errorf("the approval listing names %q, which PathsFor does not derive", rel)
		}
	}
	for _, e := range Listing(true) {
		if e.What == "" || e.Mode == "" {
			t.Errorf("listing entry %q has no mode or no description; the prompt has to say what "+
				"a file holds, not just that it exists", e.Rel)
		}
	}
}

// TestPorts_AreOneBlockClearOfAnInstall. 47800-47804 against an install's 47600-47604,
// so both can be up at once and a port in lsof names which one it belongs to.
func TestPorts_AreOneBlockClearOfAnInstall(t *testing.T) {
	ports := []int{ForwardProxyPort, SessionAPIPort, StatsPort, TransparentProxyPort, HealthPort}
	seen := map[int]bool{}
	for _, p := range ports {
		if seen[p] {
			t.Errorf("port %d is used twice", p)
		}
		seen[p] = true
		if p < 47800 || p > 47804 {
			t.Errorf("port %d is outside the 47800-47804 block this mode reserves", p)
		}
		// The install's block, from cmd/cortex's builtinConfigYAML. A collision means an
		// install and a portable run cannot be up at the same time, which is the whole
		// reason for a separate block.
		if p >= 47600 && p <= 47604 {
			t.Errorf("port %d collides with an install's block", p)
		}
	}
	if got := Addr(ForwardProxyPort); got != "127.0.0.1:47800" {
		t.Errorf("Addr = %q, want 127.0.0.1:47800: every address is loopback", got)
	}
}

// TestPortsFrom_MovesTheWholeBlock. Pinned ports mean one portable run per machine;
// --portable-port-base is what lets a second project directory, or a run beside the
// prototype that pinned this same block, start at all.
func TestPortsFrom_MovesTheWholeBlock(t *testing.T) {
	if got := DefaultPorts(); got != PortsFrom(DefaultPortBase) {
		t.Errorf("DefaultPorts() = %+v, want PortsFrom(%d)", got, DefaultPortBase)
	}
	if got := DefaultPorts(); got.Forward != ForwardProxyPort || got.SessionAPI != SessionAPIPort ||
		got.Stats != StatsPort || got.Transparent != TransparentProxyPort || got.Health != HealthPort {
		t.Errorf("DefaultPorts() = %+v does not match the named constants; the two must stay one "+
			"block, or a client reading the constants and a server reading the struct disagree", got)
	}
	p := PortsFrom(50000)
	for name, got := range map[string]int{
		"Forward": p.Forward, "SessionAPI": p.SessionAPI, "Stats": p.Stats,
		"Transparent": p.Transparent, "Health": p.Health,
	} {
		if got < 50000 || got > 50000+PortBlockSize-1 {
			t.Errorf("%s = %d is outside the block starting at 50000", name, got)
		}
	}
	// Adjacent and distinct, so a port in lsof names which run it belongs to.
	seen := map[int]bool{}
	for _, q := range []int{p.Forward, p.SessionAPI, p.Stats, p.Transparent, p.Health} {
		if seen[q] {
			t.Errorf("port %d is used twice in one block", q)
		}
		seen[q] = true
	}
	if len(seen) != PortBlockSize {
		t.Errorf("a block has %d distinct ports, want %d", len(seen), PortBlockSize)
	}
}

// TestValidPortBase. The high end matters as much as the low: net.Listen's error for a
// port past 65535 names the port, not the base, which sends the reader looking for a
// config key they did not set.
func TestValidPortBase(t *testing.T) {
	for _, tc := range []struct {
		base   int
		refuse bool
	}{
		{DefaultPortBase, false},
		{1024, false},
		{50000, false},
		{65531, false},
		{65532, true}, // 65532+4 = 65536
		// A base read from a descriptor can be anything; base+4 overflowed and passed
		// (CodeRabbit on #2478).
		{math.MaxInt, true},
		{math.MaxInt - 3, true},
		{0, true},
		{-1, true},
		{80, true},
		{1023, true},
	} {
		if why := ValidPortBase(tc.base); (why != "") != tc.refuse {
			t.Errorf("ValidPortBase(%d) = %q, want refused=%v", tc.base, why, tc.refuse)
		}
	}
}

// TestPortableConfig_UsesTheBlockItWasGiven. A generated config that ignored the base
// would bind the default block while the descriptor claimed another: the client would
// then read the wrong port, and `exec` would hand a child a proxy that is not there.
func TestPortableConfig_UsesTheBlockItWasGiven(t *testing.T) {
	p := PathsFor(filepath.Join(t.TempDir(), DirName))
	body := ConfigYAML(p, PortsFrom(50100), everyPlugin)
	for _, want := range []string{
		"forward_proxy_addr: 127.0.0.1:50100",
		"session_api_addr: 127.0.0.1:50101",
		"address: 127.0.0.1:50102",
		"transparent_proxy_addr: 127.0.0.1:50103",
		"health_addr: 127.0.0.1:50104",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the generated config does not contain %q", want)
		}
	}
	if strings.Contains(body, "4780") {
		t.Error("the generated config still names a port from the default block")
	}
}

// TestPortableConfig_EveryAddressIsLoopback. The first of the three independent places
// loopback-only is held (the config, bind_loopback_only, and the listener plan). A
// wildcard bind on a laptop exposes an open forward proxy, the stats endpoint and the
// UNAUTHENTICATED session API -- which carries decrypted bodies -- to the network.
func TestPortableConfig_EveryAddressIsLoopback(t *testing.T) {
	body := ConfigYAML(PathsFor(filepath.Join(t.TempDir(), DirName)), DefaultPorts(), everyPlugin)
	if !strings.Contains(body, "bind_loopback_only: true") {
		t.Error("bind_loopback_only is not set: it is what makes a listener this config does not " +
			"name, or one added in a later version, safe here")
	}
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		key, val, ok := strings.Cut(trimmed, ": ")
		if !ok || !(strings.HasSuffix(key, "_addr") || key == "address") {
			continue
		}
		if !strings.HasPrefix(strings.TrimSpace(val), Loopback+":") {
			t.Errorf("%s = %s is not on %s", key, val, Loopback)
		}
	}
}

// TestDescriptor_RoundTripsAndRefusesAnotherSchema. The descriptor is the proof of
// authorship behind an os.RemoveAll of a $PWD-derived path, so a descriptor this build
// cannot read must make the directory UNADOPTABLE rather than be ignored.
func TestDescriptor_RoundTripsAndRefusesAnotherSchema(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, DescriptorFile)
	d := Descriptor{Dir: dir, PID: 42, Version: "v1.2.3", PortBase: 50200, Schema: Schema}
	b, err := d.Marshal()
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadDescriptor(path)
	if err != nil {
		t.Fatalf("ReadDescriptor: %v", err)
	}
	if got.Dir != dir || got.PID != 42 || got.PortBase != 50200 {
		t.Errorf("round trip lost something: %+v", got)
	}
	if got.PortsOf() != PortsFrom(50200) {
		t.Errorf("PortsOf() = %+v, want the block from the recorded base", got.PortsOf())
	}
	// A descriptor from a build that recorded no base can only have used the default.
	if (Descriptor{}).PortsOf() != DefaultPorts() {
		t.Error("a descriptor with no port base must answer the default block")
	}
	for _, body := range []string{
		`{"dir":"/x","schema":999}`, // a schema this build does not write
		`{"dir":"","schema":1}`,     // no directory recorded
		`not json at all`,
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadDescriptor(path); err == nil {
			t.Errorf("ReadDescriptor accepted %q; a directory whose descriptor this build cannot "+
				"read must not be adoptable, because an adopted directory is one `rm` would delete", body)
		}
	}
}

// TestListing_MatchesTheBuild. Plugins are opt-in build tags, so a build without
// context-guru generates a config that does not name it and will never write its state
// database. The prompt must not name three files that cannot appear: it is a promise
// about what will exist, and over-declaring tells somebody evaluating this that a
// database of summaries made from their conversation is about to be written when nothing
// will write one.
func TestListing_MatchesTheBuild(t *testing.T) {
	with, without := ListedPaths(true), ListedPaths(false)
	if len(with) != len(without)+3 {
		t.Fatalf("with context-guru the listing has %d paths and without it %d; the difference "+
			"must be exactly the three SQLite files", len(with), len(without))
	}
	for _, name := range []string{StateDBFile, StateDBWALFile, StateDBSHMFile} {
		if !contains(with, name) {
			t.Errorf("a build WITH context-guru does not list %s", name)
		}
		if contains(without, name) {
			t.Errorf("a build WITHOUT context-guru lists %s, which it can never create", name)
		}
	}
	// Everything else is in both: the rest of the directory does not depend on a plugin.
	for _, p := range without {
		if !contains(with, p) {
			t.Errorf("%q is listed without context-guru but not with it", p)
		}
	}
	// And the ordering keeps the content files first in both, because somebody reading
	// this prompt is deciding whether to approve it and "raw prompts and completions" is
	// the line that decides, not ".gitignore".
	for _, l := range [][]string{with, without} {
		if l[0] != ConfigFile || l[1] != SessionsDirRel || l[2] != CostDirRel {
			t.Errorf("the listing starts %v; the config and the two content directories come first", l[:3])
		}
		if l[len(l)-1] != GitIgnoreFile {
			t.Errorf("the listing ends with %q, want %q", l[len(l)-1], GitIgnoreFile)
		}
	}
}

func contains(l []string, s string) bool {
	for _, v := range l {
		if v == s {
			return true
		}
	}
	return false
}

// everyPlugin is a binary that registered every plugin the portable config can name.
func everyPlugin(string) bool { return true }

// allBut is a binary that registered every plugin except the named ones.
func allBut(missing ...string) func(string) bool {
	return func(name string) bool {
		for _, m := range missing {
			if m == name {
				return false
			}
		}
		return true
	}
}

// TestPortableConfig_NamesOnlyRegisteredPlugins: a config naming a plugin the binary did
// not register is a log.Fatalf at the first pipeline build, so a constant plugin list is
// a portable mode the `lite` and `hostegress` profiles cannot start. That shipped in the
// first cut of this phase, with inference-parser, mcp-parser and a2a-parser written
// unconditionally.
func TestPortableConfig_NamesOnlyRegisteredPlugins(t *testing.T) {
	p := PathsFor(filepath.Join(t.TempDir(), DirName))
	all := append(append([]string{}, OutboundParsers...), ContextGuruPlugin)

	none := ConfigYAML(p, DefaultPorts(), func(string) bool { return false })
	for _, name := range all {
		if strings.Contains(none, "- name: "+name) {
			t.Errorf("a build with no plugins got a config naming %s, which it rejects at boot", name)
		}
	}
	if !strings.Contains(none, "  outbound:\n    plugins: []\n") {
		t.Errorf("a build with no plugins should get an explicitly empty outbound list:\n%s", none)
	}

	// Each plugin alone: named when registered, and nothing else is.
	for _, only := range all {
		body := ConfigYAML(p, DefaultPorts(), func(name string) bool { return name == only })
		for _, name := range all {
			if got := strings.Contains(body, "- name: "+name); got != (name == only) {
				t.Errorf("registered only %s: config names %s = %v", only, name, got)
			}
		}
	}

	every := ConfigYAML(p, DefaultPorts(), everyPlugin)
	last := -1
	for _, name := range all {
		at := strings.Index(every, "- name: "+name)
		if at < 0 {
			t.Fatalf("a build with every plugin got a config without %s", name)
		}
		if at < last {
			t.Errorf("%s is out of pipeline order", name)
		}
		last = at
	}
}

// TestIsPortableExecutable holds which names make a binary portable by itself. The name
// check runs before any dispatch, on every invocation, so a name it was not meant to claim
// would turn an ordinary cortex into a portable one: the false cases matter as much as
// the true ones.
func TestIsPortableExecutable(t *testing.T) {
	for _, tc := range []struct {
		argv0 string
		want  bool
	}{
		{"cortex-portable", true},
		{"./cortex-portable", true},
		{"/Users/me/bin/cortex-portable", true},
		{"cortex-portable.exe", true},
		{"cortex-portable.EXE", true},
		// The rollback a portable update leaves beside itself (<self>-old), on both
		// spellings of self: it has to stay portable, or rolling back reaches an install.
		{"cortex-portable-old", true},
		{"cortex-portable.exe-old", true},

		{"cortex", false},
		{"/usr/local/bin/cortex", false},
		{"agentop", false},
		{"cortex-old", false},
		{"cortex-portable-dev", false},
		{"my-cortex-portable", false},
		{"cortex-portable2", false},
		{"cortex-portable.sh", false},
		{"cortex-portable-old-old", false},
		{"Cortex-Portable", false},
		{"/tmp/cortex-portable/cortex", false}, // the DIRECTORY's name is not the binary's
		{"", false},
	} {
		if got := IsPortableExecutable(tc.argv0); got != tc.want {
			t.Errorf("IsPortableExecutable(%q) = %v, want %v", tc.argv0, got, tc.want)
		}
	}
}

// TestPortableResolveNamed_TheNameAlwaysTurnsItOn: under ExecutableName portable mode is
// on whatever the environment says, and an explicit --portable=false is refused rather
// than obeyed (it would run the installing path from a binary whose name promises not to)
// or ignored (the person would believe they had reached an install).
func TestPortableResolveNamed_TheNameAlwaysTurnsItOn(t *testing.T) {
	const self = "/home/me/bin/cortex-portable"
	for _, tc := range []struct {
		name         string
		flagGiven    bool
		flagValue    bool
		env          string
		envSet       bool
		wantErr      string
		wantOverride bool
	}{
		{name: "nothing else"},
		{name: "flag true", flagGiven: true, flagValue: true},
		{name: "env true", env: "true", envSet: true},
		{name: "env empty is unset", env: "", envSet: true},
		{name: "env false is overridden, out loud", env: "false", envSet: true, wantOverride: true},
		{name: "env 0 is overridden, out loud", env: "0", envSet: true, wantOverride: true},
		{name: "flag false is refused", flagGiven: true, flagValue: false, wantErr: "run cortex instead"},
		{
			name: "flag false is refused over env true", flagGiven: true, flagValue: false,
			env: "true", envSet: true, wantErr: "run cortex instead",
		},
		{name: "bad env is still refused", env: "yes", envSet: true, wantErr: EnvVar},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveNamed(self, tc.flagGiven, tc.flagValue, tc.env, tc.envSet)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("ResolveNamed = %+v, nil; want an error containing %q", got, tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error %q does not contain %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveNamed: %v", err)
			}
			if !got.On {
				t.Fatal("On = false: a binary named cortex-portable must always run portable mode")
			}
			if !strings.Contains(got.Why, ExecutableName) {
				t.Errorf("Why = %q; want it to name %s, so the prompt and the log line say what "+
					"asked for portable mode", got.Why, ExecutableName)
			}
			if (got.Override != "") != tc.wantOverride {
				t.Errorf("Override = %q, want set=%v", got.Override, tc.wantOverride)
			}
		})
	}
}

// TestPortableResolveNamed_AnyOtherNameIsResolve: for every name that is not
// ExecutableName, ResolveNamed is exactly Resolve. This is the off case's guarantee
// carried through the new entry point -- every existing precedence rule, unchanged.
func TestPortableResolveNamed_AnyOtherNameIsResolve(t *testing.T) {
	type in struct {
		flagGiven, flagValue bool
		env                  string
		envSet               bool
	}
	var inputs []in
	for _, fg := range []bool{false, true} {
		for _, fv := range []bool{false, true} {
			for _, e := range []struct {
				v   string
				set bool
			}{{"", false}, {"", true}, {"true", true}, {"false", true}, {"yes", true}} {
				inputs = append(inputs, in{fg, fv, e.v, e.set})
			}
		}
	}
	for _, argv0 := range []string{"cortex", "/usr/local/bin/cortex", "agentop", "cortex-portable-dev", ""} {
		for _, i := range inputs {
			want, wantErr := Resolve(i.flagGiven, i.flagValue, i.env, i.envSet)
			got, gotErr := ResolveNamed(argv0, i.flagGiven, i.flagValue, i.env, i.envSet)
			if got != want || (gotErr == nil) != (wantErr == nil) {
				t.Errorf("ResolveNamed(%q, %+v) = %+v, %v; Resolve = %+v, %v",
					argv0, i, got, gotErr, want, wantErr)
			}
		}
	}
}

// TestCommand_SpellsWhatWasTyped: under the portable name the advice is the path the user
// typed, so it works when copied -- someone who ran ./cortex-portable has no
// cortex-portable on PATH -- and under any other name it is the flag spelling.
func TestCommand_SpellsWhatWasTyped(t *testing.T) {
	for argv0, want := range map[string]string{
		"cortex-portable":             "cortex-portable",
		"./cortex-portable":           "./cortex-portable",
		"/opt/x/cortex-portable":      "/opt/x/cortex-portable",
		"cortex-portable-old":         "cortex-portable-old",
		"cortex":                      FlagCommand,
		"/usr/local/bin/cortex":       FlagCommand,
		"/tmp/cortex-portable/cortex": FlagCommand,
	} {
		if got := Command(argv0); got != want {
			t.Errorf("Command(%q) = %q, want %q", argv0, got, want)
		}
	}
	if FlagCommand != "cortex --portable" {
		t.Errorf("FlagCommand = %q: every portable message is written in this spelling, so "+
			"changing it changes what Spell finds", FlagCommand)
	}
}

// TestSpell_RewritesEveryOccurrenceAndOnlyUnderTheName.
func TestSpell_RewritesEveryOccurrenceAndOnlyUnderTheName(t *testing.T) {
	const msg = "run `cortex --portable rm`, then `cortex --portable` again; `cortex doctor` is the install's"
	if got := Spell("/usr/local/bin/cortex", msg); got != msg {
		t.Errorf("Spell under an ordinary name changed the text:\n got %q\nwant %q", got, msg)
	}
	want := "run `./cortex-portable rm`, then `./cortex-portable` again; `cortex doctor` is the install's"
	if got := Spell("./cortex-portable", msg); got != want {
		t.Errorf("Spell under the portable name:\n got %q\nwant %q", got, want)
	}
}

// TestSpellFormat_KeepsAPercentInThePathLiteral: the substituted spelling is a path the
// user typed, and a % in it must not become a verb that eats the next argument.
func TestSpellFormat_KeepsAPercentInThePathLiteral(t *testing.T) {
	const argv0 = "/tmp/100%d/cortex-portable"
	got := fmt.Sprintf(SpellFormat(argv0, "cortex --portable rm: %v"), "boom")
	if want := argv0 + " rm: boom"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if f := SpellFormat("cortex", "cortex --portable rm: %v"); f != "cortex --portable rm: %v" {
		t.Errorf("SpellFormat under an ordinary name changed the format: %q", f)
	}
}

// TestCommand_QuotesAPathThatWouldNotSurviveAPaste. The spelling goes into copy-paste
// advice (eval "$(cortex --portable env)"), so a typed path with a space or another shell
// metacharacter is quoted; a plain one is left alone.
func TestCommand_QuotesAPathThatWouldNotSurviveAPaste(t *testing.T) {
	for _, c := range []struct{ goos, in, want string }{
		{"darwin", "/Users/Jane Doe/Downloads/cortex-portable", `'/Users/Jane Doe/Downloads/cortex-portable'`},
		{"linux", "/tmp/it's/cortex-portable", `'/tmp/it'\''s/cortex-portable'`},
		{"linux", "./cortex-portable", "./cortex-portable"},
		{"linux", "~/bin/cortex-portable", "~/bin/cortex-portable"},
		{"windows", `C:\Users\Jane Doe\cortex-portable.exe`, `"C:\Users\Jane Doe\cortex-portable.exe"`},
		{"windows", `C:\bin\cortex-portable.exe`, `C:\bin\cortex-portable.exe`},
		{"windows", `C:\a&b\cortex-portable.exe`, `"C:\a&b\cortex-portable.exe"`},
		{"windows", `C:\x(1)\cortex-portable.exe`, `"C:\x(1)\cortex-portable.exe"`},
	} {
		if got := shellQuoteFor(c.goos, c.in); got != c.want {
			t.Errorf("shellQuoteFor(%s, %q) = %s, want %s", c.goos, c.in, got, c.want)
		}
	}
	if runtime.GOOS != "windows" {
		if got := Command("/Users/Jane Doe/Downloads/cortex-portable"); got != `'/Users/Jane Doe/Downloads/cortex-portable'` {
			t.Errorf("Command did not quote a path with a space: %s", got)
		}
	}
}
