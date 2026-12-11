package cli

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"github.com/rossoctl/cortex/core/peerproc"
	"github.com/rossoctl/cortex/core/tlsbridge"
	"io/fs"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/observe"
	"github.com/rossoctl/cortex/core/portable"
	"github.com/rossoctl/cortex/core/portable/embedca"
	"github.com/rossoctl/cortex/core/redact"
)

// #2377: an agent in a sandbox reaches the proxy but cannot read the CA files the proxy
// names. These tests stand the sandbox in with a ca_dir this process cannot open
// (chmod 000) and check the child still gets a CA it can read, from the right source,
// asked for when it must be.

// genTestCA is a real CA certificate, PEM: the fingerprint and the bundle builder parse it.
func genTestCA(t *testing.T, name string) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// sandboxedCA is a started Cortex's ca_dir holding caPEM and a bundle, made unreadable
// from this process the way a sandbox makes it: the directory cannot be opened.
func sandboxedCA(t *testing.T, caPEM []byte) (cfgPath, caPath string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("chmod 000 does not make a directory unreadable on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads a chmod 000 directory")
	}
	dir := t.TempDir()
	caDir := filepath.Join(dir, "ca")
	cfgPath = filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(strings.Replace(cortexCfg, "CADIR", caDir, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(caDir, 0o755); err != nil {
		t.Fatal(err)
	}
	caPath = filepath.Join(caDir, "ca.crt")
	if err := os.WriteFile(caPath, caPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(caDir, "bundle.crt"), caPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(caDir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(caDir, 0o755) })
	return cfgPath, caPath
}

// trustStats is a running Cortex's stats server: /config from cfgPath, and its CA and
// fingerprint unless serveCA is false (a proxy older than #2377, whose index page answers
// every unknown path with 200).
func trustStats(t *testing.T, cfgPath string, caPEM []byte, serveCA bool) (url string, fetched *int) {
	t.Helper()
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/config":
			raw, _ := json.Marshal(cfg)
			_, _ = w.Write(redact.JSON(raw))
		case serveCA && r.URL.Path == observe.TLSBridgeCAPath:
			n++
			_, _ = w.Write(caPEM)
		case serveCA && r.URL.Path == observe.TLSBridgeCAFingerprintPath:
			_, _ = w.Write([]byte(observe.CAFingerprint(caPEM) + "\n"))
		default:
			_, _ = w.Write([]byte("<!doctype html><title>stats</title>"))
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/", &n
}

// trustScene pins what the copies are measured against: an empty working directory, a
// watched private directory standing in for $TMPDIR's, platform roots so the bundle can
// be built, and a proxy that counts as this user's.
func trustScene(t *testing.T) (work, private string) {
	t.Helper()
	work = t.TempDir()
	private = filepath.Join(t.TempDir(), "cortex-test")
	t.Chdir(work)
	prevDirs, prevOwned := execTrustDirs, execProxyOwned
	t.Cleanup(func() { execTrustDirs, execProxyOwned = prevDirs, prevOwned })
	execTrustDirs = func() []execTrustDir {
		return []execTrustDir{{dir: private, private: true}, {dir: ".", prefix: "."}}
	}
	execProxyOwned = func(string) error { return nil }
	roots := filepath.Join(t.TempDir(), "roots.pem")
	if err := os.WriteFile(roots, genTestCA(t, "a platform root"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", roots)
	return work, private
}

func entries(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range es {
		names = append(names, e.Name())
	}
	return names
}

func withPortable(t *testing.T, on bool) {
	t.Helper()
	prev := portableReq
	t.Cleanup(func() { portableReq = prev })
	portableReq = portable.Request{On: on}
}

func mustEval(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// The case #2377 was filed for. A portable Cortex signs with the CA built into cortex, so
// from a sandbox that cannot read its directory the child trusts the built-in CA, nothing
// is fetched, and the working directory and the copies' directory are left as they were.
func TestRunExec_SandboxedPortableUsesTheBuiltInCA(t *testing.T) {
	builtIn, err := embedca.CertPEM()
	if err != nil {
		t.Fatal(err)
	}
	cfgPath, caPath := sandboxedCA(t, builtIn)
	stats, fetched := trustStats(t, cfgPath, builtIn, true)
	work, private := trustScene(t)
	withPortable(t, true)

	var stdout, stderr bytes.Buffer
	code := runExec([]string{"--cortex-stats-url", stats, "--", "/bin/sh", "-c",
		`cat "$NODE_EXTRA_CA_CERTS"; echo ===; cat "$SSL_CERT_FILE"`}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	ca, bundle, _ := strings.Cut(stdout.String(), "===\n")
	if ca != string(builtIn) {
		t.Errorf("the child's NODE_EXTRA_CA_CERTS is not the built-in CA:\n%s", ca)
	}
	if !strings.HasPrefix(bundle, string(builtIn)) || !strings.Contains(bundle, "platform roots") {
		t.Errorf("the child's bundle is not the built-in CA followed by this machine's roots:\n%s", bundle)
	}
	if *fetched != 0 {
		t.Error("fetched the CA from the proxy although the built-in one is in force")
	}
	if !strings.Contains(stderr.String(), caPath) || !strings.Contains(stderr.String(), "built into cortex") {
		t.Errorf("the note does not say what was unreadable and what the child trusts instead:\n%s", stderr.String())
	}
	if e := entries(t, work); len(e) != 0 {
		t.Errorf("wrote into the working directory: %v", e)
	}
	if e := entries(t, private); len(e) != 0 {
		t.Errorf("left copies behind after the child exited: %v", e)
	}
}

// A Cortex whose CA is not the built-in one (a directory an earlier release made, or an
// install): its CA is read from it, checked against its fingerprint, with no question.
func TestExecTrust_AnotherCAIsFetchedWithoutAsking(t *testing.T) {
	other := genTestCA(t, "a generated CA")
	cfgPath, _ := sandboxedCA(t, other)
	stats, fetched := trustStats(t, cfgPath, other, true)
	work, _ := trustScene(t)
	inject, _, err := execEnv(stats)
	if err != nil {
		t.Fatal(err)
	}
	files, _, err := execTrust(inject, execTrustOptions{statsURL: stats})
	defer files.cleanup()
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(inject[envCACerts]); !bytes.Equal(got, other) {
		t.Errorf("the child's CA is not the one fetched: %s", got)
	}
	if *fetched != 1 {
		t.Errorf("fetched the CA %d times, want 1", *fetched)
	}
	if e := entries(t, work); len(e) != 0 {
		t.Errorf("saved something in the working directory: %v", e)
	}
}

// Loopback is shared by every user of the machine: a proxy whose port another user holds
// is not trusted for a CA, built-in or fetched, and nothing is read from it.
func TestExecTrust_AProxyThatIsNotThisUsersIsRefused(t *testing.T) {
	builtIn, _ := embedca.CertPEM()
	cfgPath, _ := sandboxedCA(t, builtIn)
	stats, fetched := trustStats(t, cfgPath, builtIn, true)
	trustScene(t)
	execProxyOwned = func(string) error { return errors.New("the process listening is not one of this user's") }
	inject, _, err := execEnv(stats)
	if err != nil {
		t.Fatal(err)
	}
	files, _, err := execTrust(inject, execTrustOptions{statsURL: stats})
	defer files.cleanup()
	if err == nil || !strings.Contains(err.Error(), "not one of this user's") {
		t.Errorf("err = %v, want the proxy refused as another user's", err)
	}
	if *fetched != 0 {
		t.Error("read a CA from a proxy that is not this user's")
	}
}

// A fingerprint that could not be read is not "this proxy publishes none": a timeout or
// a 500 must not be taken for an old proxy.
func TestExecTrust_AFingerprintThatCannotBeReadIsAnError(t *testing.T) {
	cfgPath, _ := sandboxedCA(t, genTestCA(t, "a CA"))
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/config" {
			raw, _ := json.Marshal(cfg)
			_, _ = w.Write(redact.JSON(raw))
			return
		}
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	trustScene(t)
	inject, _, err := execEnv(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := execTrust(inject, execTrustOptions{statsURL: srv.URL + "/"}); err == nil ||
		!strings.Contains(err.Error(), "500") {
		t.Errorf("err = %v, want the failed fingerprint read reported", err)
	}
}

// clawgenti's must-fix on #2378: a kept copy's name is predictable, so in a shared $TMPDIR
// another user could plant it. The copies go in a private directory; a symlink planted at
// a kept name is replaced, not followed, so the file it points at is untouched.
func TestExecTrust_AKeptCopyDoesNotFollowAPlantedSymlink(t *testing.T) {
	_, private := trustScene(t)
	if err := os.MkdirAll(private, 0o700); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("the user's own file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	data := genTestCA(t, "a CA")
	sum := sha256.Sum256(data)
	planted := filepath.Join(private, "cortex-ca-"+hex.EncodeToString(sum[:8])+".crt")
	if err := os.Symlink(victim, planted); err != nil {
		t.Fatal(err)
	}
	files := &execTrustFiles{keep: true}
	got, err := files.write("cortex-ca-*.crt", data)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "the user's own file\n" {
		t.Errorf("the write followed the planted symlink and replaced its target with %q", b)
	}
	fi, err := os.Lstat(got)
	if err != nil || !fi.Mode().IsRegular() {
		t.Errorf("%s is not a regular file of its own after the write (%v, %v)", got, fi, err)
	}
	if b, _ := os.ReadFile(got); !bytes.Equal(b, data) {
		t.Error("the kept copy does not hold the CA")
	}
}

// A directory that is not this user's private one -- here, one others can write, as a
// shared $TMPDIR's would be if another user made it first -- is not used for the copies;
// they go to the next place, dotfiles in the working directory.
func TestExecTrust_ADirectoryOthersCanWriteIsNotUsed(t *testing.T) {
	work, private := trustScene(t)
	if err := os.MkdirAll(private, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(private, 0o777); err != nil { //nolint:gosec // the point of the test
		t.Fatal(err)
	}
	files := &execTrustFiles{}
	got, err := files.write("cortex-ca-*.crt", genTestCA(t, "a CA"))
	defer files.cleanup()
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(got) == private || filepath.Dir(got) == mustEval(t, private) {
		t.Errorf("wrote %s into a directory others can write", got)
	}
	if !strings.HasPrefix(filepath.Base(got), ".cortex-ca-") || filepath.Dir(mustEval(t, got)) != mustEval(t, work) {
		t.Errorf("the copy is %s, want a .cortex-ca- dotfile in the working directory", got)
	}
}

// A sandbox profile can point TMPDIR at a directory nothing has made yet (nono's
// "TMPDIR": "$WORKDIR/.tmp"). It is created, private, and the copy goes into it rather
// than into the working directory as a dotfile.
func TestExecTrust_AMissingTempDirIsCreated(t *testing.T) {
	work, _ := trustScene(t)
	tmp := filepath.Join(t.TempDir(), "missing", "tmp")
	private := filepath.Join(tmp, "cortex-test")
	execTrustDirs = func() []execTrustDir {
		return []execTrustDir{{dir: private, private: true, createParent: true}, {dir: ".", prefix: "."}}
	}
	files := &execTrustFiles{}
	got, err := files.write("cortex-ca-*.crt", genTestCA(t, "a CA"))
	defer files.cleanup()
	if err != nil {
		t.Fatal(err)
	}
	if mustEval(t, filepath.Dir(got)) != mustEval(t, private) {
		t.Errorf("the copy is %s, want it in %s", got, private)
	}
	if fi, err := os.Stat(tmp); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("the created $TMPDIR: %v, %v; want a 0700 directory", fi, err)
	}
	if e := entries(t, work); len(e) != 0 {
		t.Errorf("the working directory got %v, want nothing", e)
	}
}

// huang195's sandbox: $TMPDIR cannot be written, so the working directory is the one
// place both exec and the child can reach. The copies go there as dotfiles, and those of
// a command are deleted when it exits.
func TestRunExec_WithNoWritableTempDirUsesDotfilesInTheWorkingDirectory(t *testing.T) {
	builtIn, _ := embedca.CertPEM()
	cfgPath, _ := sandboxedCA(t, builtIn)
	stats, _ := trustStats(t, cfgPath, builtIn, true)
	work, _ := trustScene(t)
	// sandboxedCA has already skipped as root, who writes into a read-only directory too.
	// A parent that cannot be written, rather than one that is missing: a missing $TMPDIR
	// is created (TestExecTrust_AMissingTempDirIsCreated).
	readOnly := t.TempDir()
	if err := os.Chmod(readOnly, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(readOnly, 0o700) })
	execTrustDirs = func() []execTrustDir {
		return []execTrustDir{{dir: filepath.Join(readOnly, "tmp", "cortex-test"), private: true, createParent: true},
			{dir: ".", prefix: "."}}
	}
	var stdout, stderr bytes.Buffer
	code := runExec([]string{"--cortex-stats-url", stats, "--", "/bin/sh", "-c", `printf %s "$NODE_EXTRA_CA_CERTS"`},
		&stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	if p := stdout.String(); !strings.HasPrefix(filepath.Base(p), ".cortex-ca-") {
		t.Errorf("NODE_EXTRA_CA_CERTS = %q, want a .cortex-ca- dotfile in the working directory", p)
	}
	if e := entries(t, work); len(e) != 0 {
		t.Errorf("the dotfiles were not deleted when the child exited: %v", e)
	}
}

// A proxy older than #2377 answers the CA path with its index page and a 200. That is not
// a CA, and must not become the child's trust store.
func TestExecTrust_AnIndexPageIsNotACA(t *testing.T) {
	other := genTestCA(t, "a CA")
	cfgPath, _ := sandboxedCA(t, other)
	stats, _ := trustStats(t, cfgPath, other, false)
	trustScene(t)
	inject, _, err := execEnv(stats)
	if err != nil {
		t.Fatal(err)
	}
	files, _, err := execTrust(inject, execTrustOptions{statsURL: stats})
	defer files.cleanup()
	if err == nil || !strings.Contains(err.Error(), "fingerprint") {
		t.Errorf("err = %v, want an old proxy reported as publishing no fingerprint", err)
	}
}

// A path that can be read is left exactly as it is: the normal case writes, fetches and
// checks nothing.
func TestExecTrust_ReadableFilesAreUntouched(t *testing.T) {
	cfgPath, caPath := execCfg(t)
	stats, fetched := trustStats(t, cfgPath, []byte(testCAPEM), true)
	_, private := trustScene(t)
	execProxyOwned = func(string) error { t.Error("checked the proxy's owner for readable files"); return nil }
	inject, _, err := execEnv(stats)
	if err != nil {
		t.Fatal(err)
	}
	files, notes, err := execTrust(inject, execTrustOptions{statsURL: stats})
	defer files.cleanup()
	if err != nil || len(notes) != 0 || inject[envCACerts] != caPath || *fetched != 0 {
		t.Errorf("err %v, notes %q, CA %s, fetched %d; want nothing changed", err, notes, inject[envCACerts], *fetched)
	}
	if e := entries(t, private); len(e) != 0 {
		t.Errorf("wrote copies: %v", e)
	}
}

// env (exec --print) takes the CA from the same sources as exec: in a sandbox it prints a
// path to the built-in CA that the shell can read and keep. The copy outlives the
// command, is not in the working directory, and a second env gets the same path.
func TestRunExec_SandboxedPortablePrintGivesTheShellAReadableCA(t *testing.T) {
	builtIn, err := embedca.CertPEM()
	if err != nil {
		t.Fatal(err)
	}
	cfgPath, caPath := sandboxedCA(t, builtIn)
	stats, fetched := trustStats(t, cfgPath, builtIn, true)
	work, private := trustScene(t)
	withPortable(t, true)

	printed := func() map[string]string {
		var stdout, stderr bytes.Buffer
		if code := runExec([]string{"--cortex-stats-url", stats, "--print"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit %d: %s", code, stderr.String())
		}
		got := map[string]string{}
		for _, line := range strings.Split(stdout.String(), "\n") {
			k, v, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
			if ok {
				got[k] = strings.Trim(v, "'")
			}
		}
		return got
	}
	first := printed()
	ca := first[envCACerts]
	if ca == caPath || ca == "" {
		t.Fatalf("%s = %q: still the path the shell cannot read", envCACerts, ca)
	}
	if b, err := os.ReadFile(ca); err != nil || !bytes.Equal(b, builtIn) {
		t.Errorf("%s does not hold the built-in CA after env exited: %v", ca, err)
	}
	for _, k := range bundleKeys {
		if v, ok := first[k]; ok {
			if b, err := os.ReadFile(v); err != nil || !bytes.HasPrefix(b, builtIn) {
				t.Errorf("%s = %q is not a readable bundle starting with the built-in CA: %v", k, v, err)
			}
		}
	}
	if d := filepath.Dir(ca); d != private && d != mustEval(t, private) {
		t.Errorf("the copy %s is not in the private directory %s", ca, private)
	}
	if fi, err := os.Lstat(private); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("the copies' directory is not 0700: %v %v", fi, err)
	}
	if e := entries(t, work); len(e) != 0 {
		t.Errorf("env wrote into the working directory: %v", e)
	}
	if second := printed(); second[envCACerts] != ca {
		t.Errorf("a second env printed %s, want the same %s", second[envCACerts], ca)
	}
	if n := len(entries(t, private)); n != 2 {
		t.Errorf("the private directory holds %d files after two runs, want one CA and one bundle: %v", n, entries(t, private))
	}
	if *fetched != 0 {
		t.Error("fetched the CA although the built-in one is in force")
	}
}

// execProxyOwned refuses what is not a loopback address of this machine, and accepts a
// listener of this process's own.
func TestExecProxyOwned(t *testing.T) {
	if err := execProxyOwned("http://192.0.2.1:47802/"); err == nil {
		t.Error("a non-loopback stats URL was accepted")
	}
	// A port that does not fit in 16 bits is refused, not wrapped onto another port
	// (65536+47802 would otherwise name 47802). CodeQL on #2378.
	for _, u := range []string{"http://127.0.0.1:113338/", "http://127.0.0.1:0/", "http://127.0.0.1/"} {
		if err := execProxyOwned(u); err == nil {
			t.Errorf("%s was accepted", u)
		}
	}
	if _, err := peerproc.New(); err != nil {
		t.Skipf("listener lookups do not work here: %v", err)
	}
	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	if err := execProxyOwned(srv.URL + "/"); err != nil {
		t.Errorf("a listener of this process's own was refused: %v", err)
	}
}

// huang195 on #2377: `claude-code enable` writes the CA paths into settings.json, and
// Claude Code applies that over the environment, so the copy exec gave the child was
// replaced by a path it cannot read. exec passes the CA with --settings, which wins.
func TestExecClaudeSettings_PassesTheCAOverASettingsFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Chdir(t.TempDir())
	settings := filepath.Join(home, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(settings), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settings, []byte(`{"env":{"NODE_EXTRA_CA_CERTS":"/home/u/.cortex/ca/ca.crt"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	inject := map[string]string{envCACerts: "/tmp/cortex-1/cortex-ca-x.crt", envProxy: "http://127.0.0.1:47800"}
	var stderr bytes.Buffer
	got := execClaudeSettings([]string{"claude", "--resume"}, inject, func(string) string { return "" }, &stderr)
	if len(got) != 4 || got[1] != "--settings" || got[3] != "--resume" {
		t.Fatalf("argv = %q, want claude --settings JSON --resume", got)
	}
	var doc struct{ Env map[string]string }
	if err := json.Unmarshal([]byte(got[2]), &doc); err != nil || doc.Env[envCACerts] != inject[envCACerts] {
		t.Errorf("--settings %s does not carry the CA exec gives the child (%v)", got[2], err)
	}
	if !strings.Contains(stderr.String(), settings) {
		t.Errorf("the note does not name the settings file:\n%s", stderr.String())
	}
	// The user's own --settings is not overridden, and they are told.
	stderr.Reset()
	own := []string{"claude", "--settings", "mine.json"}
	if out := execClaudeSettings(own, inject, func(string) string { return "" }, &stderr); !slices.Equal(out, own) ||
		!strings.Contains(stderr.String(), "its own --settings") {
		t.Errorf("argv = %q, note %q: want it left alone, with a note", out, stderr.String())
	}
	// A settings file that agrees with exec, and a child that is not Claude Code, change nothing.
	agree := map[string]string{envCACerts: "/home/u/.cortex/ca/ca.crt"}
	if out := execClaudeSettings([]string{"claude"}, agree, func(string) string { return "" }, &stderr); len(out) != 1 {
		t.Errorf("argv = %q for settings that agree, want unchanged", out)
	}
	if out := execClaudeSettings([]string{"curl", "-s"}, inject, func(string) string { return "" }, &stderr); len(out) != 2 {
		t.Errorf("argv = %q for curl, want unchanged", out)
	}
}

// huang195 on #2377: a refused handshake makes the bridge pass the program through
// unread, and nothing says so. exec says it after the child exits.
func TestExecUnreadNote_SaysWhenTheBridgePassedTheChildThrough(t *testing.T) {
	started := time.Now().Add(-time.Minute)
	seen, until := time.Now(), time.Now().Add(30*time.Second)
	prev := fetchUnreadReport
	t.Cleanup(func() { fetchUnreadReport = prev })
	fetchUnreadReport = func(string) (tlsbridge.UnreadReport, bool) {
		return tlsbridge.UnreadReport{Programs: []tlsbridge.UnreadProgram{{
			Program: "/opt/bin/claude", Reason: tlsbridge.UnreadProgramRefused, Connections: 3,
			LastSeen: &seen, Until: &until,
		}}}, true
	}
	note := execUnreadNote("http://127.0.0.1:47802/", []string{"claude"}, started)
	if !strings.Contains(note, "did not read claude's traffic") || !strings.Contains(note, "3 connection") ||
		!strings.Contains(note, "passes every claude through until") {
		t.Errorf("note = %q", note)
	}
	if !strings.Contains(note, "run `cortex doctor`") {
		t.Errorf("the install's note does not name cortex doctor: %q", note)
	}
	// Portable mode names its own doctor, not the install's (bingo run on #2478).
	prevReq := portableReq
	t.Cleanup(func() { portableReq = prevReq })
	portableReq = portable.Request{On: true}
	if n := execUnreadNote("http://127.0.0.1:47802/", []string{"claude"}, started); !strings.Contains(n, "run `cortex --portable doctor`") {
		t.Errorf("portable: note = %q, want it to name cortex --portable doctor", n)
	}
	portableReq = prevReq
	if n := execUnreadNote("http://127.0.0.1:47802/", []string{"curl"}, started); n != "" {
		t.Errorf("a refusal of another program was reported for curl: %q", n)
	}
	if n := execUnreadNote("http://127.0.0.1:47802/", []string{"claude"}, time.Now().Add(time.Minute)); n != "" {
		t.Errorf("a refusal from before the child started was reported: %q", n)
	}
}

// procOwnedByMe compares uids, because on macOS peerproc names another user's listener as
// readily as this user's own: this process is ours, and pid 1 (launchd or init, root's)
// is not, unless the test runs as root.
func TestProcOwnedByMe(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("no uid lookup on this platform")
	}
	if !procOwnedByMe(int32(os.Getpid())) { //nolint:gosec // a pid
		t.Error("this process is not taken for this user's")
	}
	if os.Geteuid() != 0 && procOwnedByMe(1) {
		t.Error("pid 1, root's, was taken for this user's: another user's Cortex would pass the check")
	}
}

// #2463: exec fell back to an installed Cortex older than #2377, whose CA file it cannot
// read and which publishes no fingerprint. The error names that Cortex and its process,
// says why it was used and what the CA is, and lists each fix that applies. The address is
// host:port: "http://127.0.0.1:47602/ publishes ..." was read by nono as the path "/ ...".
func TestExecTrust_ACACannotBeHadSaysWhichCortexAndHowToFix(t *testing.T) {
	cfgPath, caPath := sandboxedCA(t, genTestCA(t, "a CA"))
	stats, _ := trustStats(t, cfgPath, nil, false)
	trustScene(t)
	prevProc, prevBorrowed := execProxyProcess, portableBorrowedInstall
	t.Cleanup(func() { execProxyProcess, portableBorrowedInstall = prevProc, prevBorrowed })
	execProxyProcess = func(string) (peerproc.Proc, bool) { return peerproc.Proc{PID: 4242, Exe: "/opt/old/cortex"}, true }
	portableBorrowedInstall = true

	inject, _, err := execEnv(stats)
	if err != nil {
		t.Fatal(err)
	}
	files, _, err := execTrust(inject, execTrustOptions{statsURL: stats})
	defer files.cleanup()
	if err == nil {
		t.Fatal("exec trusted a CA it could neither read nor fetch")
	}
	msg := err.Error()
	t.Logf("the error:\n%s", msg)
	addr := strings.TrimSuffix(strings.TrimPrefix(stats, "http://"), "/")
	for _, want := range []string{
		"exec did not start the command",
		"the installed Cortex on " + addr + ", pid 4242 (/opt/old/cortex)",
		"used because no portable Cortex answers on 127.0.0.1:47802",
		"the certificate this Cortex signs its TLS bridge with",
		caPath + " cannot be read from here",
		"Start the portable Cortex you meant to use",
		"Update that Cortex, so exec can fetch its CA",
		"Let this process read " + caPath,
		"`kill 4242`",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("the error lacks %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "http://") || strings.Contains(msg, addr+"/") {
		t.Errorf("the error names the stats URL, not host:port:\n%s", msg)
	}
}

// Without a fallback, the Cortex is the one the user asked for, so the error neither
// says which portable Cortex to start nor tells them to stop this one.
func TestExecTrust_ACACannotBeHadOffersNoStopForTheCortexAskedFor(t *testing.T) {
	cfgPath, _ := sandboxedCA(t, genTestCA(t, "a CA"))
	stats, _ := trustStats(t, cfgPath, nil, false)
	trustScene(t)
	prevProc, prevBorrowed := execProxyProcess, portableBorrowedInstall
	t.Cleanup(func() { execProxyProcess, portableBorrowedInstall = prevProc, prevBorrowed })
	execProxyProcess = func(string) (peerproc.Proc, bool) { return peerproc.Proc{}, false }
	portableBorrowedInstall = false

	inject, _, err := execEnv(stats)
	if err != nil {
		t.Fatal(err)
	}
	files, _, err := execTrust(inject, execTrustOptions{statsURL: stats})
	defer files.cleanup()
	if err == nil {
		t.Fatal("exec trusted a CA it could neither read nor fetch")
	}
	msg := err.Error()
	if !strings.Contains(msg, "the Cortex on ") || !strings.Contains(msg, "Update that Cortex") {
		t.Errorf("the error lacks the Cortex or the update fix:\n%s", msg)
	}
	for _, not := range []string{"installed Cortex", "Start the portable Cortex", "Stop that Cortex", "pid "} {
		if strings.Contains(msg, not) {
			t.Errorf("the error says %q for the Cortex the user asked for:\n%s", not, msg)
		}
	}
}

// fakeCAStats is a stats server for cfgPath that publishes wantFP as its CA fingerprint
// and answers the CA path with body: what a proxy restarted between the two reads, or
// something other than that Cortex on its port, would look like.
func fakeCAStats(t *testing.T, cfgPath, wantFP string, body []byte) string {
	t.Helper()
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/config":
			raw, _ := json.Marshal(cfg)
			_, _ = w.Write(redact.JSON(raw))
		case observe.TLSBridgeCAFingerprintPath:
			_, _ = w.Write([]byte(wantFP + "\n"))
		case observe.TLSBridgeCAPath:
			_, _ = w.Write(body)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/"
}

// A CA that does not match the published fingerprint is refused, and the error shows the
// certificate the proxy returned: who it names, when it was made, and both fingerprints,
// so the user can tell a restarted Cortex from something else answering on its port.
func TestExecTrust_AMismatchedCAIsShownInTheError(t *testing.T) {
	cfgPath, _ := sandboxedCA(t, genTestCA(t, "a CA"))
	published := genTestCA(t, "the CA it publishes")
	served := genTestCA(t, "some other CA")
	stats := fakeCAStats(t, cfgPath, observe.CAFingerprint(published), served)
	trustScene(t)
	inject, _, err := execEnv(stats)
	if err != nil {
		t.Fatal(err)
	}
	files, _, err := execTrust(inject, execTrustOptions{statsURL: stats})
	defer files.cleanup()
	if err == nil {
		t.Fatal("exec trusted a CA that does not match the published fingerprint")
	}
	msg := err.Error()
	t.Logf("the error:\n%s", msg)
	for _, want := range []string{
		"does not match the fingerprint it publishes",
		"Subject:  CN=some other CA",
		"Created:  ",
		"Expires:  ",
		"Is a CA:  true",
		"SHA-256:  " + observe.CAFingerprint(served),
		"Expected: " + observe.CAFingerprint(published),
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("the error lacks %q:\n%s", want, msg)
		}
	}
}

// A CA path that answers with something other than a certificate is described by what it
// returned, not by a certificate it does not have.
func TestExecTrust_ANonCertificateIsDescribedInTheError(t *testing.T) {
	cfgPath, _ := sandboxedCA(t, genTestCA(t, "a CA"))
	stats := fakeCAStats(t, cfgPath, observe.CAFingerprint(genTestCA(t, "x")), []byte("<!doctype html><title>stats</title>"))
	trustScene(t)
	inject, _, err := execEnv(stats)
	if err != nil {
		t.Fatal(err)
	}
	files, _, err := execTrust(inject, execTrustOptions{statsURL: stats})
	defer files.cleanup()
	if err == nil {
		t.Fatal("exec trusted a CA path that returned a web page")
	}
	msg := err.Error()
	for _, want := range []string{"did not return a CA certificate", "HTTP 200", "bytes that are not a certificate", "<!doctype html>"} {
		if !strings.Contains(msg, want) {
			t.Errorf("the error lacks %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "Subject:") {
		t.Errorf("the error describes a certificate that was not returned:\n%s", msg)
	}
}
