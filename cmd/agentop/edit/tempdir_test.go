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
