package cli

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/portable"
	"github.com/sigstore/sigstore-go/pkg/root"
)

// The portable self-update suite.
//
// Everything here runs against a LOCAL httptest server standing in for the release host:
// a tarball built in the test, its own checksums.txt, and a stand-in binary that prints
// the version it was built as. So the forced path -- which really does replace a file on
// disk -- is exercised without touching the network and without going near the real
// cortex.

// portableFakeRelease serves one release the way GitHub does: the Latest redirect, the releases
// API, checksums.txt with a Last-Modified, and the tarball.
type portableFakeRelease struct {
	srv          *httptest.Server
	tag          string
	tarball      []byte
	sum          string
	published    time.Time
	tags         []string
	headCount    int
	servedNoTime bool
	// provenanceChecked is each "tag name" the stand-in provenance check was asked about,
	// and provenanceErr what it answers.
	provenanceChecked []string
	provenanceErr     error
}

// newPortableFakeRelease builds a release whose cortex tarball holds bin's bytes.
func newPortableFakeRelease(t *testing.T, tag string, binary []byte, published time.Time) *portableFakeRelease {
	t.Helper()
	f := &portableFakeRelease{tag: tag, published: published, tags: []string{tag}}
	f.tarball = portableTarGzWithBinary(t, proxyBinary, binary)
	d := sha256.Sum256(f.tarball)
	f.sum = hex.EncodeToString(d[:])
	name := proxyBinary + "_" + tag + "_" + runtime.GOOS + "_" + runtime.GOARCH + ".tar.gz"

	mux := http.NewServeMux()
	// The Location carries GitHub's own prefix, because latestRelease cuts exactly that
	// prefix off it. The URL is never fetched -- latestRelease's client returns the
	// redirect rather than following it -- so it does not have to be reachable, and
	// serving a local URL here would make latestRelease answer "" and every row below
	// fail for the wrong reason.
	mux.HandleFunc("/releases/latest", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "https://github.com/rossoctl/cortex/releases/tag/"+f.tag)
		w.WriteHeader(http.StatusFound)
	})
	mux.HandleFunc("/releases/download/"+tag+"/checksums.txt", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			f.headCount++
			if !f.servedNoTime {
				w.Header().Set("Last-Modified", f.published.UTC().Format(http.TimeFormat))
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		fmt.Fprintf(w, "%s  %s\n", f.sum, name)
	})
	mux.HandleFunc("/releases/download/"+tag+"/"+name, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(f.tarball)
	})
	mux.HandleFunc("/api/releases", func(w http.ResponseWriter, _ *http.Request) {
		var out []map[string]any
		for _, tg := range f.tags {
			out = append(out, map[string]any{"tag_name": tg, "draft": false, "prerelease": false})
		}
		out = append(out, map[string]any{"tag_name": "v9.9.9-draft", "draft": true, "prerelease": false})
		out = append(out, map[string]any{"tag_name": "v9.9.8-pre", "draft": false, "prerelease": true})
		_ = json.NewEncoder(w).Encode(out)
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// install points the package's release endpoints at this fake for one test.
func (f *portableFakeRelease) install(t *testing.T) {
	t.Helper()
	prevBase, prevLatest, prevAPI := releaseDownloadBase, latestReleaseURL, portableReleasesAPI
	t.Cleanup(func() {
		releaseDownloadBase, latestReleaseURL, portableReleasesAPI = prevBase, prevLatest, prevAPI
	})
	releaseDownloadBase = f.srv.URL + "/releases/download/"
	latestReleaseURL = f.srv.URL + "/releases/latest"
	portableReleasesAPI = f.srv.URL + "/api/releases"
	// The fake release has no attestation, so the provenance check -- which a portable
	// install runs exactly as `cortex update` does -- is stood in for, and records what it
	// was asked so a test can hold the install to having asked.
	prevCheck := provenanceCheckFn
	t.Cleanup(func() { provenanceCheckFn = prevCheck })
	provenanceCheckFn = func(_ context.Context, name string, _ []byte, tag string) error {
		f.provenanceChecked = append(f.provenanceChecked, tag+" "+name)
		return f.provenanceErr
	}
}

// portableTarGzWithBinary is a .tar.gz holding one executable entry.
func portableTarGzWithBinary(t *testing.T, name string, body []byte) []byte {
	t.Helper()
	var buf strings.Builder
	gz := gzip.NewWriter(&portableStringWriter{&buf})
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{
		Name: name, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return []byte(buf.String())
}

type portableStringWriter struct{ b *strings.Builder }

func (w *portableStringWriter) Write(p []byte) (int, error) { return w.b.Write(p) }

// setPortableVersionForTest sets the package's version, which is what the update logic compares
// against. SetVersion is the production path the host calls.
func setPortableVersionForTest(t *testing.T, v string) {
	t.Helper()
	prevV, prevText, prevRev := version, versionText, revision
	t.Cleanup(func() { version, versionText, revision = prevV, prevText, prevRev })
	SetVersion(v, proxyBinary+" "+v, "")
}

// portableFixedNow pins the clock, so the two windows are tested rather than waited out.
func portableFixedNow(t *testing.T, at time.Time) {
	t.Helper()
	prev := portableNow
	t.Cleanup(func() { portableNow = prev })
	portableNow = func() time.Time { return at }
}

// TestPortableUpdate_TheTwoWindows. "How often to look" and "how old a release must be
// before it is offered" are easy to confuse, and each has a reason that is not obvious.
func TestPortableUpdate_TheTwoWindows(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	t.Run("a release younger than the wait is not offered", func(t *testing.T) {
		f := newPortableFakeRelease(t, "v1.2.0", []byte("new"), now.Add(-1*time.Hour))
		f.install(t)
		portableFixedNow(t, now)
		setPortableVersionForTest(t, "v1.1.0")
		tag, why := portableOfferableRelease(context.Background(), version)
		if tag != "" {
			t.Errorf("offered %s, published 1h ago; a release is offered once it is %s old so "+
				"nothing takes one in the window where it might still be withdrawn", tag, portableReleaseWait)
		}
		if !strings.Contains(why, "withdrawn") {
			t.Errorf("the reason does not say why: %q", why)
		}
	})

	t.Run("a release older than the wait is offered", func(t *testing.T) {
		f := newPortableFakeRelease(t, "v1.2.0", []byte("new"), now.Add(-7*time.Hour))
		f.install(t)
		portableFixedNow(t, now)
		setPortableVersionForTest(t, "v1.1.0")
		if tag, why := portableOfferableRelease(context.Background(), version); tag != "v1.2.0" {
			t.Errorf("did not offer v1.2.0 published 7h ago: %q", why)
		}
	})

	t.Run("an unknown publication time is NOT old enough", func(t *testing.T) {
		f := newPortableFakeRelease(t, "v1.2.0", []byte("new"), now.Add(-7*time.Hour))
		f.servedNoTime = true
		f.install(t)
		portableFixedNow(t, now)
		setPortableVersionForTest(t, "v1.1.0")
		tag, why := portableOfferableRelease(context.Background(), version)
		if tag != "" {
			t.Errorf("offered %s with no publication time. Treating a missing header as "+
				"'old enough' turns it into an instant offer of a release minutes old, which is "+
				"the one thing the wait exists to prevent", tag)
		}
		if !strings.Contains(why, "publication time") {
			t.Errorf("the reason does not name the cause: %q", why)
		}
	})

	t.Run("the 20-hour stamp gates the look", func(t *testing.T) {
		dir := t.TempDir()
		stamp := filepath.Join(dir, portable.UpdateStampFile)
		portableFixedNow(t, now)
		if !portableStampIsDue(stamp) {
			t.Error("a missing stamp is not due; a first run has to check")
		}
		write := func(at time.Time) {
			if err := os.WriteFile(stamp, []byte(at.UTC().Format(time.RFC3339)+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		write(now.Add(-19 * time.Hour))
		if portableStampIsDue(stamp) {
			t.Error("due after 19h; the window is 20h")
		}
		write(now.Add(-21 * time.Hour))
		if !portableStampIsDue(stamp) {
			t.Error("not due after 21h")
		}
		// 20 hours and not 24, so a daily user starting a little later each day does not
		// skip a day every time. Stated as an assertion so the number cannot be
		// "tidied" to 24 without a failure.
		if portableCheckEvery != 20*time.Hour {
			t.Errorf("portableCheckEvery = %s, want 20h: at 24h a user who starts work a little "+
				"later each day skips a day every time, so a sub-daily window is what actually "+
				"gives 'about once a day'", portableCheckEvery)
		}
		write(now.Add(-100 * time.Hour))
		if !portableStampIsDue(stamp) {
			t.Error("not due after 100h")
		}
		if err := os.WriteFile(stamp, []byte("not a time"), 0o600); err != nil {
			t.Fatal(err)
		}
		if !portableStampIsDue(stamp) {
			t.Error("an unreadable stamp must be due, not silently never")
		}
	})
}

// TestPortableUpdateCheck_WritesTheStampBEFORETheRequest is the ordering that a declined
// update depends on.
//
// The install re-executes the binary, so the new process runs this same check. A stamp
// written only on success would be ABSENT there, and a declined update would loop:
// offer, decline, restart, offer. Held by reading the stamp from inside the resolver,
// which is the only place that can see the ordering.
func TestPortableUpdateCheck_WritesTheStampBEFORETheRequest(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	f := newPortableFakeRelease(t, "v1.2.0", []byte("new"), now.Add(-7*time.Hour))
	f.install(t)
	portableFixedNow(t, now)
	setPortableVersionForTest(t, "v1.1.0")

	dir := t.TempDir()
	p := portable.PathsFor(dir)
	stampAtRequest := ""
	prev := portableLatestRelease
	t.Cleanup(func() { portableLatestRelease = prev })
	portableLatestRelease = func() string {
		b, err := os.ReadFile(p.Stamp)
		if err == nil {
			stampAtRequest = strings.TrimSpace(string(b))
		}
		return prev()
	}

	var out strings.Builder
	// Declined, by answering the prompt with "n".
	PortableUpdateCheck(&out, strings.NewReader("n\n"), p, false)
	if stampAtRequest == "" {
		t.Fatalf("the stamp was not written before the network request. A declined update then "+
			"loops: the install re-executes this binary, the new process reaches this same check, "+
			"finds no stamp, and offers again.\noutput:\n%s", out.String())
	}
	if stampAtRequest != now.UTC().Format(time.RFC3339) {
		t.Errorf("the stamp read %q at request time, want %q", stampAtRequest, now.UTC().Format(time.RFC3339))
	}
	if !strings.Contains(out.String(), "Not installed") {
		t.Errorf("a declined update did not say so:\n%s", out.String())
	}
}

// TestPortableUpdateCheck_NeverInstallsUnattended. --yes approves the DIRECTORY LISTING;
// a CI job that agreed to a directory did not agree to have its executable replaced.
func TestPortableUpdateCheck_NeverInstallsUnattended(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	f := newPortableFakeRelease(t, "v1.2.0", []byte("new"), now.Add(-7*time.Hour))
	f.install(t)
	portableFixedNow(t, now)
	setPortableVersionForTest(t, "v1.1.0")

	p := portable.PathsFor(t.TempDir())
	var out strings.Builder
	// An unattended run with a reader that WOULD say yes, to prove the answer is never
	// read rather than that there was nothing to read.
	code, done := PortableUpdateCheck(&out, strings.NewReader("y\ny\ny\n"), p, true)
	if done || code != 0 {
		t.Errorf("an unattended run installed something: code=%d done=%v", code, done)
	}
	s := out.String()
	if !strings.Contains(s, "v1.2.0") || !strings.Contains(s, "unattended") {
		t.Errorf("an unattended run must print one line naming the release and saying why it did "+
			"not install:\n%s", s)
	}
	if !strings.Contains(s, "cortex --portable update") {
		t.Errorf("it does not say how to install it deliberately:\n%s", s)
	}
}

// TestPortableUpdate_ForcedUpdateReallyReplacesTheBinary is the path that replaces an
// executable, run for real: a stand-in binary that prints "old" is replaced by one that
// prints "new", and the test runs both.
//
// It drives portableReplaceSelf through a stand-in rather than the test binary itself,
// because replacing the running test binary would replace the thing reporting the result.
func TestPortableUpdate_ForcedUpdateReallyReplacesTheBinary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the swap is a rename of the running executable, which Windows refuses")
	}
	dir := t.TempDir()
	self := filepath.Join(dir, "cortex")
	writePortableScript(t, self, "old")
	newBin := filepath.Join(dir, "staged-cortex")
	writePortableScript(t, newBin, "new")

	if got := runPortableScript(t, self); got != "old" {
		t.Fatalf("the stand-in prints %q, want \"old\"", got)
	}

	prev := portableSelfPathFn
	t.Cleanup(func() { portableSelfPathFn = prev })
	portableSelfPathFn = func() string { return self }

	var out strings.Builder
	if err := portableReplaceSelf(&out, newBin); err != nil {
		t.Fatalf("portableReplaceSelf: %v\n%s", err, out.String())
	}
	if got := runPortableScript(t, self); got != "new" {
		t.Errorf("after the update %s prints %q, want \"new\": the binary was not replaced", self, got)
	}
	old := self + "-old"
	if got := runPortableScript(t, old); got != "old" {
		t.Errorf("%s prints %q, want \"old\". The previous binary is KEPT because it is the only "+
			"way back if the new one does not start, and a portable install has no package "+
			"manager to reinstall from", old, got)
	}
	if !strings.Contains(out.String(), old) {
		t.Errorf("the output does not name where the previous binary went:\n%s", out.String())
	}
	fi, err := os.Stat(self)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm()&0o111 == 0 {
		t.Errorf("%s is not executable after the swap (mode %s)", self, fi.Mode())
	}
}

// TestPortableUpdate_AFailedSwapPutsTheOldBinaryBack. A failed update must not leave the
// machine with no cortex at all, which is worse than a failed update.
func TestPortableUpdate_AFailedSwapPutsTheOldBinaryBack(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("rename semantics")
	}
	dir := t.TempDir()
	self := filepath.Join(dir, "cortex")
	writePortableScript(t, self, "old")
	prev := portableSelfPathFn
	t.Cleanup(func() { portableSelfPathFn = prev })
	portableSelfPathFn = func() string { return self }

	var out strings.Builder
	// A staged path that does not exist, so the second rename fails.
	if err := portableReplaceSelf(&out, filepath.Join(dir, "does-not-exist")); err == nil {
		t.Fatal("a swap from a missing staged binary succeeded")
	}
	if got := runPortableScript(t, self); got != "old" {
		t.Errorf("after a failed swap %s prints %q, want \"old\": the previous binary was not "+
			"restored, so the user is left with no cortex", self, got)
	}
}

// TestPortableUpdate_StagesInsideTheApprovedDirectory. A download into os.TempDir() would
// be a write outside the one directory portable mode promised to write -- and the swap is
// an os.Rename, which needs the stage on the same filesystem as the binary.
func TestPortableUpdate_StagesInsideTheApprovedDirectory(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	f := newPortableFakeRelease(t, "v1.2.0", []byte("#!/bin/sh\necho new\n"), now.Add(-7*time.Hour))
	f.install(t)
	portableFixedNow(t, now)
	setPortableVersionForTest(t, "v1.1.0")

	run := t.TempDir()
	p := portable.PathsFor(filepath.Join(run, portable.DirName))
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	self := filepath.Join(run, "cortex")
	writePortableScript(t, self, "old")
	prevSelf := portableSelfPathFn
	t.Cleanup(func() { portableSelfPathFn = prevSelf })
	portableSelfPathFn = func() string { return self }

	// A sentinel in the system temp directory, so a stage that landed there is visible.
	tmpBefore, err := os.ReadDir(os.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	if err := portableInstall(context.Background(), &out, p, "v1.2.0"); err != nil {
		t.Fatalf("portableInstall: %v\n%s", err, out.String())
	}
	tmpAfter, err := os.ReadDir(os.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, e := range tmpBefore {
		seen[e.Name()] = true
	}
	for _, e := range tmpAfter {
		if !seen[e.Name()] && strings.HasPrefix(e.Name(), "cortex-stage.") {
			t.Errorf("the update staged %s in the system temp directory; portable mode stages "+
				"inside its own directory, both because it promised to write nothing outside it "+
				"and because the swap is a rename that needs one filesystem", e.Name())
		}
	}
	// And the stage is cleaned up, so the directory still holds only what was listed.
	entries, err := os.ReadDir(p.Dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "cortex-stage.") {
			t.Errorf("the staging directory %s was left behind; the approval prompt did not name "+
				"it, and the prompt is the promise", e.Name())
		}
	}
}

// TestPortableUpdate_CheckExitCodes. --check is for scripts, so the codes are the
// contract: 0 current, 10 available.
func TestPortableUpdate_CheckExitCodes(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	portableFixedNow(t, now)

	t.Run("available", func(t *testing.T) {
		f := newPortableFakeRelease(t, "v1.2.0", []byte("new"), now.Add(-7*time.Hour))
		f.install(t)
		setPortableVersionForTest(t, "v1.1.0")
		var out, errOut strings.Builder
		if code := runPortableUpdate([]string{"--check"}, &out, &errOut); code != portableUpdateExitAvailable {
			t.Errorf("--check with a newer release = %d, want %d\n%s%s",
				code, portableUpdateExitAvailable, out.String(), errOut.String())
		}
	})
	t.Run("current", func(t *testing.T) {
		f := newPortableFakeRelease(t, "v1.2.0", []byte("new"), now.Add(-7*time.Hour))
		f.install(t)
		setPortableVersionForTest(t, "v1.2.0")
		var out, errOut strings.Builder
		if code := runPortableUpdate([]string{"--check"}, &out, &errOut); code != 0 {
			t.Errorf("--check when current = %d, want 0\n%s%s", code, out.String(), errOut.String())
		}
	})
	t.Run("the release list cannot be reached", func(t *testing.T) {
		f := newPortableFakeRelease(t, "v1.2.0", []byte("new"), now.Add(-7*time.Hour))
		f.install(t)
		setPortableVersionForTest(t, "v1.1.0")
		down := httptest.NewServer(http.NotFoundHandler())
		t.Cleanup(down.Close)
		latestReleaseURL = down.URL + "/releases/latest" // f.install's cleanup restores it
		var out, errOut strings.Builder
		// 1, not 0: a script reads 0 as "current, nothing to do".
		if code := runPortableUpdate([]string{"--check"}, &out, &errOut); code != 1 {
			t.Errorf("--check that could not reach the release list = %d, want 1\n%s%s",
				code, out.String(), errOut.String())
		}
	})
	t.Run("--check with --force is a usage error", func(t *testing.T) {
		var out, errOut strings.Builder
		if code := runPortableUpdate([]string{"--check", "--force"}, &out, &errOut); code != 2 {
			t.Errorf("= %d, want 2", code)
		}
	})
	// The usage text quotes the code as a literal, because a const cannot be used in one.
	if !strings.Contains(portableUpdateUsage, fmt.Sprint(portableUpdateExitAvailable)) {
		t.Errorf("the usage text does not name exit code %d, so a script author reading it would "+
			"branch on the wrong number", portableUpdateExitAvailable)
	}
}

// TestPortableUpdate_ListSkipsDraftsAndPrereleases. A prerelease is deliberately not
// installable yet: release-binaries.yaml creates a stable release AS a prerelease and
// release-promote.yaml clears the flag once both smoke workflows pass. Listing one offers
// a release the project has not finished testing.
func TestPortableUpdate_ListSkipsDraftsAndPrereleases(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	f := newPortableFakeRelease(t, "v1.2.0", []byte("new"), now.Add(-7*time.Hour))
	f.tags = []string{"v1.2.0", "v1.1.0"}
	f.install(t)
	portableFixedNow(t, now)
	setPortableVersionForTest(t, "v1.1.0")

	var out, errOut strings.Builder
	if code := runPortableUpdate([]string{"--list"}, &out, &errOut); code != 0 {
		t.Fatalf("--list = %d\n%s%s", code, out.String(), errOut.String())
	}
	s := out.String()
	for _, want := range []string{"v1.2.0", "v1.1.0"} {
		if !strings.Contains(s, want) {
			t.Errorf("--list does not show %s:\n%s", want, s)
		}
	}
	for _, unwanted := range []string{"v9.9.9-draft", "v9.9.8-pre"} {
		if strings.Contains(s, unwanted) {
			t.Errorf("--list shows %s, which is not published:\n%s", unwanted, s)
		}
	}
	if !strings.Contains(s, "latest") || !strings.Contains(s, "this build") {
		t.Errorf("--list does not mark the latest release and the running build:\n%s", s)
	}
}

// TestPortableUpdate_ADevBuildIsNotDowngraded. A dev or main-channel build can be AHEAD
// of every release, so offering to replace it is a downgrade dressed as an update. Only
// an explicit --to takes it.
func TestPortableUpdate_ADevBuildIsNotDowngraded(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	f := newPortableFakeRelease(t, "v1.2.0", []byte("new"), now.Add(-7*time.Hour))
	f.install(t)
	portableFixedNow(t, now)
	for _, v := range []string{"dev", "main-abc1234"} {
		t.Run(v, func(t *testing.T) {
			setPortableVersionForTest(t, v)
			tag, why := portableOfferableRelease(context.Background(), version)
			if tag != "" {
				t.Errorf("offered %s over %s", tag, v)
			}
			if !strings.Contains(why, "--to") {
				t.Errorf("the reason does not say how to install it deliberately: %q", why)
			}
		})
	}
}

// writePortableScript writes an executable that prints word. A shell script, not a Go build: this
// test is about replacing a FILE, and a compile per stand-in would make it minutes long.
func writePortableScript(t *testing.T, path, word string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho "+word+"\n"), 0o755); err != nil { //nolint:gosec // a test stand-in
		t.Fatal(err)
	}
}

// runPortableScript runs it and returns its trimmed output.
func runPortableScript(t *testing.T, path string) string {
	t.Helper()
	out, err := exec.Command(path).Output()
	if err != nil {
		t.Fatalf("running %s: %v", path, err)
	}
	return strings.TrimSpace(string(out))
}

// TestPortableInstall_RunsTheProvenanceCheckAndFailsClosed. A SHA-256 match against
// checksums.txt proves the download is intact, not who built it: anyone who can upload a
// release asset can replace both files. The first cut of portable mode passed
// provenance=false from both callers, so a portable self-update replaced the executable
// on that match alone while `cortex update` refused the same release.
func TestPortableInstall_RunsTheProvenanceCheckAndFailsClosed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the swap is a rename of the running executable, which Windows refuses")
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	f := newPortableFakeRelease(t, "v1.2.0", []byte("#!/bin/sh\necho new\n"), now.Add(-7*time.Hour))
	f.install(t)
	f.provenanceErr = fmt.Errorf("no attestation from the release workflow")

	run := t.TempDir()
	p := portable.PathsFor(filepath.Join(run, portable.DirName))
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	self := filepath.Join(run, "cortex")
	writePortableScript(t, self, "old")
	prevSelf := portableSelfPathFn
	t.Cleanup(func() { portableSelfPathFn = prevSelf })
	portableSelfPathFn = func() string { return self }

	var out strings.Builder
	err := portableInstall(context.Background(), &out, p, "v1.2.0")
	if err == nil {
		t.Fatalf("an update whose provenance check failed was installed:\n%s", out.String())
	}
	want := "v1.2.0 " + proxyBinary + "_v1.2.0_" + runtime.GOOS + "_" + runtime.GOARCH + ".tar.gz"
	if len(f.provenanceChecked) != 1 || f.provenanceChecked[0] != want {
		t.Errorf("provenance was checked for %q, want exactly [%q]", f.provenanceChecked, want)
	}
	if got := runPortableScript(t, self); got != "old" {
		t.Errorf("after a refused update %s prints %q, want \"old\"", self, got)
	}
}

// TestProvenanceTUFOptions_PortableKeepsTheCacheOffDisk. The check's trusted root is
// cached under ~/.sigstore by default, a write outside the portable directory; the
// in-memory loader portable mode uses keeps it off disk, and an installed Cortex keeps
// its cache.
func TestProvenanceTUFOptions_PortableKeepsTheCacheOffDisk(t *testing.T) {
	if provenanceTUFOptions(false).DisableLocalCache {
		t.Error("an installed Cortex lost its TUF cache")
	}
	if !provenanceTUFOptions(true).DisableLocalCache {
		t.Error("the in-memory loader caches the Sigstore trusted root under ~/.sigstore, a " +
			"write outside the one directory portable mode promised to write")
	}
}

// TestPortableUpdateCheck_TheServePathVerifiesInMemoryAndRestartsTheNewBinary drives the
// daily offer through its REAL entry point, PortableUpdateCheck -- what `cortex --portable`
// calls from serve -- with this package's portableReq at its zero value, because on that
// path nothing sets it: Main's interceptPortable acts only when a command follows
// --portable. Two defects lived there:
//
//   - the provenance check read portableReq to decide on the in-memory TUF cache, so an
//     accepted offer cached the Sigstore root under ~/.sigstore;
//   - the restart resolved the executable AFTER the install renamed it to <self>-old,
//     and on Linux /proc/self/exe follows that rename, so it exec'd the previous version.
//
// portableSelfPathFn stands in for /proc/self/exe: once <self>-old exists it names that.
func TestPortableUpdateCheck_TheServePathVerifiesInMemoryAndRestartsTheNewBinary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the swap is a rename of the running executable, which Windows refuses")
	}
	if portableReq.On {
		t.Fatal("precondition: portableReq is set; this test is about the path that leaves it unset")
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	f := newPortableFakeRelease(t, "v1.2.0", []byte("#!/bin/sh\necho new\n"), now.Add(-7*time.Hour))
	f.install(t)
	portableFixedNow(t, now)
	setPortableVersionForTest(t, "v1.1.0")
	var inMemory []bool
	provenanceCheckFn = func(ctx context.Context, _ string, _ []byte, _ string) error {
		inMemory = append(inMemory, provenanceInMemory(ctx))
		return nil
	}

	run := t.TempDir()
	p := portable.PathsFor(filepath.Join(run, portable.DirName))
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	self := filepath.Join(run, "cortex")
	writePortableScript(t, self, "old")
	prevSelf, prevExec := portableSelfPathFn, portableExecFn
	t.Cleanup(func() { portableSelfPathFn, portableExecFn = prevSelf, prevExec })
	portableSelfPathFn = func() string {
		if _, err := os.Stat(self + "-old"); err == nil {
			return self + "-old" // what /proc/self/exe says once the running file is renamed
		}
		return self
	}
	var execd string
	portableExecFn = func(path string, _, _ []string) error {
		execd = path
		return fmt.Errorf("not exec'ing in a test")
	}

	var out strings.Builder
	PortableUpdateCheck(&out, strings.NewReader("y\n"), p, false)

	if len(inMemory) != 1 || !inMemory[0] {
		t.Errorf("the provenance check on the serve path ran with in-memory = %v, want [true]: "+
			"an accepted offer would cache the Sigstore root under ~/.sigstore\n%s", inMemory, out.String())
	}
	if execd != self {
		t.Errorf("the restart exec'd %q, want %q, where the new binary was installed", execd, self)
	}
	if got := runPortableScript(t, self); got != "new" {
		t.Errorf("%s prints %q after the update, want \"new\"", self, got)
	}
}

// TestCheckProvenance_TheInMemoryMarkPicksTheInMemoryLoader. checkProvenance takes the
// cache decision from its context (withProvenanceInMemory), never from a package variable.
func TestCheckProvenance_TheInMemoryMarkPicksTheInMemoryLoader(t *testing.T) {
	fixture, err := os.ReadFile("testdata/provenance/agentop_v0.9.5_darwin_arm64.attestations.json")
	if err != nil {
		t.Fatal(err)
	}
	_, tm, digest := provenanceFixture(t)
	attestationServer(t, http.StatusOK, fixture)
	prevDisk, prevMem := provenanceTrustedMaterial, provenanceTrustedMaterialInMemory
	t.Cleanup(func() { provenanceTrustedMaterial, provenanceTrustedMaterialInMemory = prevDisk, prevMem })
	var used []string
	provenanceTrustedMaterial = func() (root.TrustedMaterial, error) { used = append(used, "disk"); return tm, nil }
	provenanceTrustedMaterialInMemory = func() (root.TrustedMaterial, error) { used = append(used, "memory"); return tm, nil }

	if err := checkProvenance(context.Background(), provenanceFixtureName, digest, "v0.9.5"); err != nil {
		t.Fatal(err)
	}
	if err := checkProvenance(withProvenanceInMemory(context.Background()), provenanceFixtureName, digest, "v0.9.5"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(used, ",") != "disk,memory" {
		t.Errorf("trusted root loaded from %v, want [disk memory]", used)
	}
}

// TestPortableUpdate_ToMustBeAReleaseTag: the tag goes into a file name in the stage and a
// URL path, so it is held to releaseTag the way `cortex update --ref` is.
func TestPortableUpdate_ToMustBeAReleaseTag(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, bad := range []string{"0.10.4", "v1.2", "../v1.2.3", "v1.2.3/x"} {
		var out, errOut strings.Builder
		if code := runPortableUpdate([]string{"--to", bad}, &out, &errOut); code != 2 {
			t.Errorf("--to %q: exit %d, want 2 (a usage error)\n%s", bad, code, errOut.String())
		}
		if _, err := os.Stat(portable.DirName); err == nil {
			t.Fatalf("--to %q created %s before refusing", bad, portable.DirName)
		}
	}
}

// TestPortableUpdate_BeforeTheFirstRunLeavesNoDirectory. An update before the first run
// needs the directory for its stage. Left behind holding only the stamp, it was a
// directory `cortex --portable` refused to adopt and `cortex --portable rm` refused to
// delete, since neither could prove Cortex made it.
func TestPortableUpdate_BeforeTheFirstRunLeavesNoDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the swap is a rename of the running executable, which Windows refuses")
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	f := newPortableFakeRelease(t, "v1.2.0", []byte("#!/bin/sh\necho new\n"), now.Add(-7*time.Hour))
	f.install(t)
	portableFixedNow(t, now)
	setPortableVersionForTest(t, "v1.1.0")
	run := t.TempDir()
	t.Chdir(run)
	self := filepath.Join(run, "cortex")
	writePortableScript(t, self, "old")
	prevSelf := portableSelfPathFn
	t.Cleanup(func() { portableSelfPathFn = prevSelf })
	portableSelfPathFn = func() string { return self }

	for _, c := range []struct {
		name string
		err  error
	}{{"a successful update", nil}, {"a failed update", fmt.Errorf("refused")}} {
		f.provenanceErr = c.err
		var out, errOut strings.Builder
		runPortableUpdate([]string{"--to", "v1.2.0"}, &out, &errOut)
		if want := "replaces " + self; !strings.Contains(out.String(), want) {
			t.Errorf("%s: --to installed without naming the binary it replaces (want %q):\n%s", c.name, want, out.String())
		}
		if _, err := os.Lstat(filepath.Join(run, portable.DirName)); err == nil {
			ents, _ := os.ReadDir(filepath.Join(run, portable.DirName))
			t.Errorf("%s before the first run left %s behind (%d entries), with no descriptor:\n%s%s",
				c.name, portable.DirName, len(ents), out.String(), errOut.String())
		}
	}
}

// TestPortableUpdate_RefusesADirectoryItDidNotMake. A directory with that name and no
// descriptor is somebody else's; an update must not stage or stamp inside it.
func TestPortableUpdate_RefusesADirectoryItDidNotMake(t *testing.T) {
	run := t.TempDir()
	t.Chdir(run)
	dir := filepath.Join(run, portable.DirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	var out, errOut strings.Builder
	if code := runPortableUpdate([]string{"--to", "v1.2.0"}, &out, &errOut); code != 1 {
		t.Errorf("exit %d, want 1\n%s", code, errOut.String())
	}
	if !strings.Contains(errOut.String(), portable.DescriptorFile) {
		t.Errorf("the refusal does not name the missing %s:\n%s", portable.DescriptorFile, errOut.String())
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Errorf("the update wrote into a directory it did not make: %v", ents)
	}
}

// TestPortableAsk_OneReaderAnswersEveryQuestion. One run can ask twice -- create the
// directory, then install an update -- from one stdin. A bufio.Scanner per question
// reads ahead a whole buffer, so from a pipe the first question used up the second
// answer and the update prompt saw EOF. A terminal hides that: each read returns a line.
func TestPortableAsk_OneReaderAnswersEveryQuestion(t *testing.T) {
	// An io.Reader that is not a *bufio.Reader, the way a pipe is, holding both answers.
	pipe := bufio.NewReader(io.MultiReader(strings.NewReader("y\nyes\n")))
	var out strings.Builder
	for i, want := range []bool{true, true} {
		ok, asked := portableAsk(&out, pipe, "? ")
		if !asked || ok != want {
			t.Fatalf("question %d: ok=%v asked=%v, want ok=%v asked=true: an earlier question "+
				"read this one's answer", i+1, ok, asked, want)
		}
	}
	if _, asked := portableAsk(&out, pipe, "? "); asked {
		t.Error("a third question found an answer where the pipe had none left")
	}
	// The last line need not end in a newline.
	if ok, asked := portableAsk(&out, bufio.NewReader(strings.NewReader("y")), "? "); !ok || !asked {
		t.Errorf("an answer without a trailing newline: ok=%v asked=%v", ok, asked)
	}
}

// TestMain_PortableServeVerifiesTheUpdateInMemory is clawgenti's probe made permanent: Main
// with the command lines that reach serve -- `cortex --portable`, `cortex --portable --yes`
// and `cortex serve --portable` -- leaves this package's portableReq at its zero value,
// because interceptPortable acts only when a command follows --portable. serve is stood
// in for the way cmd/cortex's serve calls PortableUpdateCheck, answering yes, and the
// provenance check must still run with the TUF cache in memory.
func TestMain_PortableServeVerifiesTheUpdateInMemory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the swap is a rename of the running executable, which Windows refuses")
	}
	t.Setenv(portable.EnvVar, "")
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	for _, argv := range [][]string{{"--portable"}, {"--portable", "--yes"}, {"serve", "--portable"}} {
		t.Run(strings.Join(argv, " "), func(t *testing.T) {
			f := newPortableFakeRelease(t, "v1.2.0", []byte("#!/bin/sh\necho new\n"), now.Add(-7*time.Hour))
			f.install(t)
			portableFixedNow(t, now)
			setPortableVersionForTest(t, "v1.1.0")
			var inMemory []bool
			provenanceCheckFn = func(ctx context.Context, _ string, _ []byte, _ string) error {
				inMemory = append(inMemory, provenanceInMemory(ctx))
				return fmt.Errorf("stop before the swap")
			}
			prevReq := portableReq
			t.Cleanup(func() { portableReq = prevReq })
			portableReq = portable.Request{}

			run := t.TempDir()
			p := portable.PathsFor(filepath.Join(run, portable.DirName))
			if err := os.MkdirAll(p.Dir, 0o700); err != nil {
				t.Fatal(err)
			}
			prevServe := serve
			t.Cleanup(func() { serve = prevServe })
			var out strings.Builder
			served := false
			SetServe(func([]string) int {
				served = true
				PortableUpdateCheck(&out, strings.NewReader("y\n"), p, false)
				return 0
			})

			Main(nil, argv)
			if !served {
				t.Fatalf("Main(%q) did not reach serve", argv)
			}
			if portableReq.On {
				t.Logf("note: Main(%q) set portableReq; the check must not depend on it either way", argv)
			}
			if len(inMemory) != 1 || !inMemory[0] {
				t.Errorf("Main(%q): the provenance check ran with in-memory = %v, want [true]: an "+
					"accepted offer would cache the Sigstore root under ~/.sigstore\n%s", argv, inMemory, out.String())
			}
		})
	}
}

// TestPortableUpdate_RefusesThroughALinkToANonPortableBinary. Run as cortex-portable but
// resolving to cortex, the binary is a link: the update would replace the link's TARGET and
// keep it as cortex-old, which is not portable, and a link to an installed cortex would
// replace the installed binary. Both the deliberate update and the startup offer refuse;
// a copy named cortex-portable updates as before.
func TestPortableUpdate_RefusesThroughALinkToANonPortableBinary(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	f := newPortableFakeRelease(t, "v1.2.0", []byte("#!/bin/sh\necho new\n"), now.Add(-7*time.Hour))
	f.install(t)
	portableFixedNow(t, now)
	setPortableVersionForTest(t, "v1.1.0")
	prevArgs, prevSelf := os.Args, portableSelfPathFn
	t.Cleanup(func() { os.Args, portableSelfPathFn = prevArgs, prevSelf })
	// Isolated from a real install: with a cortex on this machine's PATH or in its
	// ~/.local/bin, the installed-binary refusal would answer first, and that case has its
	// own test (TestPortableUpdate_RefusesAnInstalledCortex).
	t.Setenv("PATH", t.TempDir())
	isolatedHome := t.TempDir()
	t.Setenv("HOME", isolatedHome)
	t.Setenv("USERPROFILE", isolatedHome)

	for _, c := range []struct {
		name, self string
		refused    bool
	}{
		{"a link to a cortex beside it", "/work/bin/cortex", true},
		{"a link to a cortex elsewhere", "/usr/local/bin/cortex", true},
		{"a copy named cortex-portable", "/home/u/bin/cortex-portable", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			run := t.TempDir()
			t.Chdir(run)
			os.Args = []string{"/home/u/bin/cortex-portable"}
			self := c.self
			portableSelfPathFn = func() string { return self }
			f.provenanceChecked = nil

			got := portableUpdateRefusal()
			if (got != "") != c.refused {
				t.Fatalf("portableUpdateRefusal() = %q, want refused=%v", got, c.refused)
			}
			if !c.refused {
				return
			}
			if !strings.Contains(got, "Use a copy instead of a link") {
				t.Errorf("the refusal does not say to use a copy: %s", got)
			}
			var out, errOut strings.Builder
			if code := runPortableUpdate([]string{"--to", "v1.2.0"}, &out, &errOut); code != 1 {
				t.Errorf("update through %s: exit %d, want 1\n%s", c.name, code, errOut.String())
			}
			// --check still answers through a link, and adds why this binary cannot
			// update itself; from a dev build it must not advise the refused `update --to`.
			for _, v := range []string{"v1.1.0", "dev"} {
				setPortableVersionForTest(t, v)
				out.Reset()
				errOut.Reset()
				code := runPortableUpdate([]string{"--check"}, &out, &errOut)
				if want := map[string]int{"v1.1.0": portableUpdateExitAvailable, "dev": 0}[v]; code != want {
					t.Errorf("update --check as %s through %s: exit %d, want %d\n%s%s", v, c.name, code, want, out.String(), errOut.String())
				}
				if strings.Contains(out.String()+errOut.String(), "--to") {
					t.Errorf("update --check as %s through %s advises the refused update --to:\n%s%s", v, c.name, out.String(), errOut.String())
				}
				if !strings.Contains(errOut.String(), "Use a copy instead of a link") {
					t.Errorf("update --check as %s through %s does not say why it cannot update:\n%s", v, c.name, errOut.String())
				}
			}
			setPortableVersionForTest(t, "v1.1.0")
			p := portable.PathsFor(filepath.Join(run, portable.DirName))
			if err := os.MkdirAll(p.Dir, 0o700); err != nil {
				t.Fatal(err)
			}
			out.Reset()
			PortableUpdateCheck(&out, strings.NewReader("y\n"), p, false)
			if !strings.Contains(out.String(), "Update check skipped") {
				t.Errorf("the startup offer ran through %s:\n%s", c.name, out.String())
			}
			// Said once per check window, not on every start: the refusal is stamped.
			out.Reset()
			PortableUpdateCheck(&out, strings.NewReader("y\n"), p, false)
			if out.Len() != 0 {
				t.Errorf("the next start through %s repeated the refusal:\n%s", c.name, out.String())
			}
			if len(f.provenanceChecked) != 0 {
				t.Errorf("an install was attempted through %s: %v", c.name, f.provenanceChecked)
			}
		})
	}
}

// TestPortableUpdate_RefusesAnInstalledCortex. `cortex --portable` from an installed
// cortex -- the one on PATH, or ~/.local/bin/cortex -- is the binary the install's service
// runs. Updating it would replace it outside the portable directory and write
// <install>-old beside it, so both the deliberate update and the startup offer refuse. A
// downloaded cortex on neither updates as before. Real files, since the check compares
// them with os.SameFile.
func TestPortableUpdate_RefusesAnInstalledCortex(t *testing.T) {
	t.Setenv(portable.EnvVar, "") // the advice depends on it; set below where it is the case
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	f := newPortableFakeRelease(t, "v1.2.0", []byte("#!/bin/sh\necho new\n"), now.Add(-7*time.Hour))
	f.install(t)
	portableFixedNow(t, now)
	setPortableVersionForTest(t, "v1.1.0")
	prevArgs, prevSelf := os.Args, portableSelfPathFn
	t.Cleanup(func() { os.Args, portableSelfPathFn = prevArgs, prevSelf })

	root := t.TempDir()
	home := filepath.Join(root, "home")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	onPath := filepath.Join(root, "onpath")
	nowhere := filepath.Join(root, "nowhere")
	for _, d := range []string{filepath.Join(home, ".local", "bin"), onPath, nowhere, filepath.Join(root, "dl")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	exe := proxyBinary
	if runtime.GOOS == "windows" {
		exe += ".exe" // what LookPath finds there
	}
	for _, c := range []struct {
		name, self, path string
		refused          bool
		viaLink          bool // run as a cortex-portable symlink to self
	}{
		{"the install.sh binary", filepath.Join(home, ".local", "bin", exe), nowhere, true, false},
		{"the cortex on PATH", filepath.Join(onPath, exe), onPath, true, false},
		{"a downloaded cortex", filepath.Join(root, "dl", exe), nowhere, false, false},
		// ln -s "$(command -v cortex)" ~/bin/cortex-portable: the link resolves to the
		// installed binary, so this is the installed case - silent at startup, refused by
		// update - not the link case, whose advice would rm a link to the install.
		{"a cortex-portable link to the cortex on PATH", filepath.Join(onPath, exe), onPath, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			writePortableScript(t, c.self, "installed")
			t.Setenv("PATH", c.path)
			run := t.TempDir()
			t.Chdir(run)
			os.Args = []string{proxyBinary}
			if c.viaLink {
				if runtime.GOOS == "windows" {
					t.Skip("symlinks need privileges on Windows")
				}
				link := filepath.Join(t.TempDir(), "cortex-portable")
				if err := os.Symlink(c.self, link); err != nil {
					t.Fatal(err)
				}
				os.Args = []string{link}
			}
			self := c.self
			portableSelfPathFn = func() string { return self }
			f.provenanceChecked = nil

			got := portableUpdateRefusal()
			if (got != "") != c.refused {
				t.Fatalf("portableUpdateRefusal() = %q, want refused=%v", got, c.refused)
			}
			if !c.refused {
				return
			}
			if !strings.Contains(got, "`cortex update`") {
				t.Errorf("the refusal does not point at `cortex update`: %s", got)
			}
			if strings.Contains(got, "("+self+")") {
				t.Errorf("the refusal prints %s twice: %s", self, got)
			}
			// With the environment turning portable mode on, a bare `cortex update` would
			// be a portable update and reach this refusal again.
			t.Setenv(portable.EnvVar, "true")
			if again := portableUpdateRefusal(); !strings.Contains(again, "`cortex --portable=false update`") {
				t.Errorf("with %s=true the refusal does not advise --portable=false: %s", portable.EnvVar, again)
			}
			t.Setenv(portable.EnvVar, "")
			var out, errOut strings.Builder
			if code := runPortableUpdate([]string{"--to", "v1.2.0"}, &out, &errOut); code != 1 {
				t.Errorf("update of %s: exit %d, want 1\n%s%s", c.name, code, out.String(), errOut.String())
			}
			p := portable.PathsFor(filepath.Join(run, portable.DirName))
			if err := os.MkdirAll(p.Dir, 0o700); err != nil {
				t.Fatal(err)
			}
			// The startup offer says NOTHING for an installed cortex: `cortex update` covers
			// that binary, and a paragraph about it on every start is noise. No stamp
			// either -- nothing was checked.
			for i := 0; i < 2; i++ {
				out.Reset()
				PortableUpdateCheck(&out, strings.NewReader("y\n"), p, false)
				if out.Len() != 0 {
					t.Errorf("start %d of %s printed:\n%s", i+1, c.name, out.String())
				}
			}
			if _, err := os.Lstat(p.Stamp); err == nil {
				t.Errorf("the skipped offer for %s wrote %s", c.name, p.Stamp)
			}
			if len(f.provenanceChecked) != 0 {
				t.Errorf("an install was attempted over %s: %v", c.name, f.provenanceChecked)
			}
			if _, err := os.Lstat(self + "-old"); err == nil {
				t.Errorf("the update wrote %s-old beside the installed binary", self)
			}
		})
	}
}

// TestPortableLinkToCopy_TheAdviceWorks RUNS the advice the link refusal prints, in a
// temporary directory against a real symlinked cortex-portable, rather than checking its
// text. `cp target link` onto an existing link writes through it to the target ("are
// identical (not copied)") and leaves the link; the advice has to remove the link first.
// Paths with a space, so the quoting is exercised too.
func TestPortableLinkToCopy_TheAdviceWorks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the advice is POSIX shell")
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skipf("no sh: %v", err)
	}
	dir := filepath.Join(t.TempDir(), "with space")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "cortex")
	if err := os.WriteFile(target, []byte("#!/bin/sh\necho cortex\n"), 0o755); err != nil { //nolint:gosec // an executable stand-in
		t.Fatal(err)
	}
	link := filepath.Join(dir, "cortex-portable")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	advice := portableLinkToCopy(link, target)
	if out, err := exec.Command(sh, "-c", advice).CombinedOutput(); err != nil {
		t.Fatalf("the advice %q failed: %v\n%s", advice, err, out)
	}
	fi, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.Mode().IsRegular() {
		t.Errorf("after the advice %s is %s, want a regular file (a copy)", link, fi.Mode())
	}
	got, _ := os.ReadFile(link)
	want, _ := os.ReadFile(target)
	if string(got) != string(want) {
		t.Errorf("the copy holds %q, want the target's %q", got, want)
	}
	if tfi, err := os.Lstat(target); err != nil || !tfi.Mode().IsRegular() {
		t.Errorf("the target changed: %v %v", tfi, err)
	}
}

// TestPortableInvokedPath_FindsTheLinkThroughPATH. Run by bare name through PATH, argv0
// is just "cortex-portable"; the advice built from it runs `rm`, so a relative name would
// act on a file of that name in the current directory. The path is looked up and made
// absolute -- and it is the LINK's path, not its target's.
func TestPortableInvokedPath_FindsTheLinkThroughPATH(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX links and PATH lookup")
	}
	bin := t.TempDir()
	target := filepath.Join(bin, "cortex")
	if err := os.WriteFile(target, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // an executable stand-in
		t.Fatal(err)
	}
	link := filepath.Join(bin, portable.ExecutableName)
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	t.Setenv("PATH", bin)
	work := t.TempDir()
	t.Chdir(work)
	decoy := filepath.Join(work, portable.ExecutableName) // a file of the same name HERE
	if err := os.WriteFile(decoy, []byte("not yours"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, found := portableInvokedPath(portable.ExecutableName)
	gotReal, _ := filepath.EvalSymlinks(filepath.Dir(got))
	wantReal, _ := filepath.EvalSymlinks(bin)
	if !found || filepath.Base(got) != portable.ExecutableName || gotReal != wantReal {
		t.Errorf("portableInvokedPath(%q) = (%q, %v), want the link in %s (not ./%s, and not the target)",
			portable.ExecutableName, got, found, bin, portable.ExecutableName)
	}
	if rel, _ := portableInvokedPath("./" + portable.ExecutableName); !filepath.IsAbs(rel) {
		t.Errorf("a relative argv0 stayed relative: %q", rel)
	}
}

// TestPortableInvokedPath_ARelativePATHEntry. PATH=bin finds bin/cortex-portable with
// exec.ErrDot, and that is still the file that ran: the path is made absolute, not
// dropped for ./cortex-portable, where a different file of that name would be the one
// the advice's `rm` deletes. A name the lookup does not find has no known path, and the
// refusal then prints no command that deletes anything.
func TestPortableInvokedPath_ARelativePATHEntry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX links and PATH lookup")
	}
	work := t.TempDir()
	t.Chdir(work)
	bin := filepath.Join(work, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(bin, portable.ExecutableName)
	if err := os.WriteFile(link, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // an executable stand-in
		t.Fatal(err)
	}
	decoy := filepath.Join(work, portable.ExecutableName)
	if err := os.WriteFile(decoy, []byte("not yours"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "bin")
	got, found := portableInvokedPath(portable.ExecutableName)
	gotReal, _ := filepath.EvalSymlinks(got)
	wantReal, _ := filepath.EvalSymlinks(link)
	if !found || !filepath.IsAbs(got) || gotReal != wantReal {
		t.Errorf("portableInvokedPath(%q) with PATH=bin = (%q, %v), want %s", portable.ExecutableName, got, found, link)
	}

	// Not on PATH at all: no path is known, and the refusal deletes nothing.
	t.Setenv("PATH", t.TempDir())
	if _, found := portableInvokedPath(portable.ExecutableName); found {
		t.Errorf("portableInvokedPath(%q) claimed a path for a name PATH does not hold", portable.ExecutableName)
	}
	prevArgs, prevSelf := os.Args, portableSelfPathFn
	t.Cleanup(func() { os.Args, portableSelfPathFn = prevArgs, prevSelf })
	os.Args = []string{portable.ExecutableName}
	portableSelfPathFn = func() string { return "/work/bin/cortex" }
	why := portableUpdateRefusal()
	if why == "" || strings.Contains(why, "rm ") {
		t.Errorf("the refusal for a link with no known path = %q, want one with no `rm`", why)
	}
}

// TestPortableReleaseTags_ReadsAListLargerThanAMebibyte. A page of 100 releases was 1.7 MB
// by v0.11.0-rc.1, each carrying its notes and assets, and the list was read through a
// 1 MiB limit: the JSON ended mid-document and `--list` failed with "unexpected EOF".
func TestPortableReleaseTags_ReadsAListLargerThanAMebibyte(t *testing.T) {
	notes := strings.Repeat("release notes ", 2000) // about 28 KB a release
	var rels []map[string]any
	for i := 60; i > 0; i-- {
		rels = append(rels, map[string]any{"tag_name": fmt.Sprintf("v0.%d.0", i), "body": notes})
	}
	body, err := json.Marshal(rels)
	if err != nil {
		t.Fatal(err)
	}
	if len(body) <= 1<<20 {
		t.Fatalf("the fixture is %d bytes; it must exceed 1 MiB to test this", len(body))
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }))
	t.Cleanup(srv.Close)
	prev := portableReleasesAPI
	t.Cleanup(func() { portableReleasesAPI = prev })
	portableReleasesAPI = srv.URL

	tags, err := portableReleaseTags(context.Background())
	if err != nil {
		t.Fatalf("portableReleaseTags on a %d-byte list: %v", len(body), err)
	}
	if len(tags) != 60 || tags[0] != "v0.60.0" {
		t.Errorf("got %d tags starting %q, want 60 starting v0.60.0", len(tags), tags[0])
	}
}
