//go:build windows

package claude

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/fsutil"
)

// A save while another process reads the file: Go opens a file without delete sharing, so a
// rename over it failed with "Access is denied" for as long as the read held it. The save now
// waits for the reader: here the reader closes when the save first waits to retry.
func TestSaveMetadata_WhileAReaderHoldsTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session-metadata.json")
	if err := SaveMetadata(path, map[string]SessionMetadata{"a": {Title: "old"}}); err != nil {
		t.Fatal(err)
	}
	r, err := os.Open(path) // a reader, as ReadMetadata opens the file
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	waits := 0
	fsutil.RetryWait = func(time.Duration) {
		waits++
		_ = r.Close()
	}
	t.Cleanup(func() { fsutil.RetryWait = time.Sleep })
	if err := SaveMetadata(path, map[string]SessionMetadata{"a": {Title: "new"}}); err != nil {
		t.Fatalf("save while a reader held the file: %v", err)
	}
	if waits == 0 {
		t.Fatal("the rename never met the open reader, so the test shows nothing")
	}
	if got := readMetadataFile(t, path)["a"].Title; got != "new" {
		t.Errorf("Title = %q, want the new save", got)
	}
}
