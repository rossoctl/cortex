package main

import (
	"os"
	"path/filepath"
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
