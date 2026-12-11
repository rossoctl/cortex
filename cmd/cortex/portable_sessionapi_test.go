package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/rossoctl/cortex/core/portable"
)

// TestPortableSessionAPIOptions_OnlyInPortableMode: only a portable proxy moves the content
// export's lists into its directory (#2474). An installed or in-cluster proxy gets no option,
// so it reads ~/.cortex as before.
func TestPortableSessionAPIOptions_OnlyInPortableMode(t *testing.T) {
	p := portable.PathsFor("/work/" + portable.DirName)
	if got := portableSessionAPIOptions(false, p); got != nil {
		t.Errorf("portable mode off: %d session API options, want none", len(got))
	}
	if got := portableSessionAPIOptions(true, portable.Paths{}); got != nil {
		t.Errorf("portable mode on with no directory: %d options, want none", len(got))
	}
	if got := portableSessionAPIOptions(true, p); len(got) != 1 {
		t.Errorf("portable mode on: %d options, want the export list directory", len(got))
	}
}

// TestCreatePortableDir_MovedDirectoryFollowsItsOwnRemedy (CodeRabbit on #2478): a portable
// directory copied or moved from elsewhere is refused while its old config is there, because
// that config's absolute paths name the old place. Its remedy is to delete config.yaml and start
// again, and that must then work: a fresh config is written for the new place.
func TestCreatePortableDir_MovedDirectoryFollowsItsOwnRemedy(t *testing.T) {
	p := portable.PathsFor(filepath.Join(t.TempDir(), portable.DirName))
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	b, _ := portable.Descriptor{Dir: "/old/place/" + portable.DirName, Schema: portable.Schema}.Marshal()
	if err := os.WriteFile(p.Descriptor, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.Config, []byte("# written for /old/place\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := portableDirState(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := createPortableDir(p, portable.DefaultPorts(), st); err == nil || !strings.Contains(err.Error(), "copied or moved") {
		t.Fatalf("with the old config there: err = %v, want the copied-or-moved refusal", err)
	}

	if err := os.Remove(p.Config); err != nil {
		t.Fatal(err)
	}
	st, err = portableDirState(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := createPortableDir(p, portable.DefaultPorts(), st); err != nil {
		t.Fatalf("after deleting config.yaml, as the refusal says: %v", err)
	}
	got, err := os.ReadFile(p.Config)
	if err != nil || !strings.Contains(string(got), p.Dir) {
		t.Errorf("the new config does not name this place (%s): %v\n%s", p.Dir, err, got)
	}
}

// TestCreatePortableDir_RefusesALinkedSubfolder (clawgenti on #2478): MkdirAll accepts a symlink
// to a directory, so a plugins/ (or ca/, sessions/, cost/) replaced by one would send the
// proxy's script SDK, the CA key, the history or the ledger outside the directory.
func TestCreatePortableDir_RefusesALinkedSubfolder(t *testing.T) {
	p := portable.PathsFor(filepath.Join(t.TempDir(), portable.DirName))
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, p.Plugins); err != nil {
		t.Fatal(err)
	}
	if err := createPortableDir(p, portable.DefaultPorts(), portableDirStateResult{}); err == nil ||
		!strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("a symlinked plugins/ was accepted: %v", err)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("something landed outside: %v", entries)
	}
}

// TestCreatePortableDir_ACopyDropsTheOriginalsPID (CodeRabbit on #2478): a directory copied
// while its original ran carries the original's cortex.pid. After its config is deleted, as
// the remedy says, the start must not refuse that pid as "serving this directory": it serves
// the other one. A directory that was not copied still refuses a live pid.
func TestCreatePortableDir_ACopyDropsTheOriginalsPID(t *testing.T) {
	prevAlive := portablePIDAliveFn
	t.Cleanup(func() { portablePIDAliveFn = prevAlive })
	portablePIDAliveFn = func(int) bool { return true } // the recorded pid is running
	const otherPID = 999999

	write := func(t *testing.T, recordedDir string) portable.Paths {
		t.Helper()
		p := portable.PathsFor(filepath.Join(t.TempDir(), portable.DirName))
		if err := os.MkdirAll(p.Dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if recordedDir == "" {
			recordedDir = p.Dir // not copied
		}
		b, _ := portable.Descriptor{Dir: recordedDir, PID: otherPID, PortBase: 49200, Schema: portable.Schema}.Marshal()
		if err := os.WriteFile(p.Descriptor, b, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p.PID, []byte(strconv.Itoa(otherPID)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	p := write(t, "/old/place/"+portable.DirName)
	st, err := portableDirState(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := createPortableDir(p, portable.PortsFrom(49300), st); err != nil {
		t.Fatalf("a copy with its config deleted, started on a new block: %v", err)
	}
	if d, err := portable.ReadDescriptor(p.Descriptor); err != nil || d.Dir != p.Dir || d.PID != os.Getpid() {
		t.Errorf("the descriptor was not rewritten for this directory: %+v, %v", d, err)
	}

	// The same directory under another spelling (a symlinked parent) is not a copy: its pid
	// file is the live proxy's, and is refused as being served rather than removed
	// (CodeRabbit on #2478).
	orig := write(t, "")
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(filepath.Dir(orig.Dir), alias); err != nil {
		t.Fatal(err)
	}
	viaAlias := portable.PathsFor(filepath.Join(alias, portable.DirName))
	st, err = portableDirState(viaAlias)
	if err != nil {
		t.Fatal(err)
	}
	if err := createPortableDir(viaAlias, portable.PortsFrom(49200), st); err == nil || !strings.Contains(err.Error(), "records pid") {
		t.Errorf("the same directory via a symlinked parent dropped the live pid: %v", err)
	}
	if _, err := os.Stat(orig.PID); err != nil {
		t.Errorf("the live proxy's pid file was removed: %v", err)
	}

	same := write(t, "")
	st, err = portableDirState(same)
	if err != nil {
		t.Fatal(err)
	}
	if err := createPortableDir(same, portable.PortsFrom(49200), st); err == nil || !strings.Contains(err.Error(), "records pid") {
		t.Errorf("this directory's own live pid was not refused: %v", err)
	}
}

// TestPortableScriptConsent_AsksAndHonoursTheAnswer (clawgenti on #2478): scripts found at
// start are listed, and run only on y or --portable-scripts; n keeps them off. With none
// found there is nothing to ask, and they are off unless the flag was given.
func TestPortableScriptConsent_AsksAndHonoursTheAnswer(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "aa.sh"), []byte("#!/bin/sh\n"), 0o700); err != nil { //nolint:gosec // a script fixture
		t.Fatal(err)
	}
	if len(scriptFilesUnder(root)) == 0 {
		t.Skip("built without the script plugin: there are no scripts to ask about")
	}
	for _, c := range []struct {
		name, answer string
		flag, want   bool
	}{
		{"y", "y\n", false, true},
		{"n", "n\n", false, false},
		{"flag", "", true, true},
	} {
		var out strings.Builder
		if got := portableScriptConsent(&out, strings.NewReader(c.answer), root, c.flag); got != c.want {
			t.Errorf("%s: consent = %v, want %v\n%s", c.name, got, c.want, out.String())
		}
		if !strings.Contains(out.String(), "aa.sh") {
			t.Errorf("%s: the scripts were not listed:\n%s", c.name, out.String())
		}
	}
	empty := t.TempDir()
	if portableScriptConsent(&strings.Builder{}, strings.NewReader("y\n"), empty, false) {
		t.Error("no scripts and no flag: consent given")
	}
	if !portableScriptConsent(&strings.Builder{}, strings.NewReader(""), empty, true) {
		t.Error("no scripts, --portable-scripts: consent refused")
	}
}

// TestPortableScriptConsent_ListsEverySlotAndRefusesALink (clawgenti on #2478): the list the
// user agrees to names the scripts of every folder a config entry could name as a slot, an
// `_x` one included, and a slot folder that is a symbolic link keeps the scripts off, even
// with y or --portable-scripts: it would run scripts from outside the directory.
func TestPortableScriptConsent_ListsEverySlotAndRefusesALink(t *testing.T) {
	root := t.TempDir()
	write := func(path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o700); err != nil { //nolint:gosec // a script fixture
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, "aa.sh"))
	write(filepath.Join(root, "_hidden", "bb.sh"))
	if len(scriptFilesUnder(root)) == 0 {
		t.Skip("built without the script plugin: there are no scripts to ask about")
	}
	var out strings.Builder
	if !portableScriptConsent(&out, strings.NewReader("y\n"), root, false) {
		t.Fatalf("y with no link was refused:\n%s", out.String())
	}
	if !strings.Contains(out.String(), filepath.Join("_hidden", "bb.sh")) {
		t.Errorf("the list leaves out the _hidden slot's script:\n%s", out.String())
	}

	outside := t.TempDir()
	write(filepath.Join(outside, "cc.sh"))
	if err := os.Symlink(outside, filepath.Join(root, "linked")); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, answer string
		flag         bool
	}{{"y", "y\n", false}, {"--portable-scripts", "", true}} {
		out.Reset()
		if portableScriptConsent(&out, strings.NewReader(c.answer), root, c.flag) {
			t.Errorf("%s: a linked slot folder was accepted:\n%s", c.name, out.String())
		}
		if !strings.Contains(out.String(), "cc.sh") || !strings.Contains(out.String(), "symbolic link") {
			t.Errorf("%s: the linked slot's script, or why it is refused, is not shown:\n%s", c.name, out.String())
		}
	}
}
