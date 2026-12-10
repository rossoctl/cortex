package edit

import (
	"os"
	"path/filepath"
	"testing"
)

// TestSetTempDir: the editor's files go in the folder SetTempDir names, created 0700 when first
// needed; a portable Cortex names one inside its own directory (#2474).
func TestSetTempDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".cortex-portable", "edits")
	SetTempDir(dir)
	t.Cleanup(func() { SetTempDir("") })
	f, err := createTemp("agentop-pipeline-*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if filepath.Dir(f.Name()) != dir {
		t.Errorf("wrote %s, want it in %s", f.Name(), dir)
	}
	fi, err := os.Stat(dir)
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("the folder: %v, mode %v; want 0700", err, fi.Mode().Perm())
	}
}

// TestSetTempDir_RefusesASymlink (clawgenti on #2477): a symlinked folder is refused, as y and r
// refuse one, rather than followed to wherever it points.
func TestSetTempDir_RefusesASymlink(t *testing.T) {
	base := t.TempDir()
	outside := filepath.Join(base, "outside")
	if err := os.Mkdir(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "edits")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	SetTempDir(link)
	t.Cleanup(func() { SetTempDir("") })
	if f, err := createTemp("agentop-pipeline-*.yaml"); err == nil {
		_ = f.Close()
		t.Errorf("wrote %s through a symlinked folder", f.Name())
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("a file landed outside: %v", entries)
	}
}

// TestSetTempDir_RefusesASymlinkedParent (CodeRabbit on #2477): a symlinked portable directory
// with an ordinary edits folder inside is refused too; checking only the leaf let it through.
func TestSetTempDir_RefusesASymlinkedParent(t *testing.T) {
	base := t.TempDir()
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(filepath.Join(outside, "edits"), 0o700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, ".cortex-portable")
	if err := os.Symlink(outside, root); err != nil {
		t.Fatal(err)
	}
	SetTempDir(filepath.Join(root, "edits"))
	t.Cleanup(func() { SetTempDir("") })
	if f, err := createTemp("agentop-pipeline-*.yaml"); err == nil {
		_ = f.Close()
		t.Errorf("wrote %s through a symlinked portable directory", f.Name())
	}
	if entries, _ := os.ReadDir(filepath.Join(outside, "edits")); len(entries) != 0 {
		t.Errorf("a file landed outside: %v", entries)
	}
}
