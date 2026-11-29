package claude

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A save while another process reads the file: on Windows Go opens a file without delete
// sharing, so a rename over it failed with "Access is denied" for as long as the read held it.
// The save now waits for the reader. Elsewhere the rename never fails here.
func TestSaveMetadata_WhileAReaderHoldsTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session-metadata.json")
	if err := SaveMetadata(path, map[string]SessionMetadata{"a": {Title: "old"}}); err != nil {
		t.Fatal(err)
	}
	r, err := os.Open(path) // a reader, as ReadMetadata opens the file
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- SaveMetadata(path, map[string]SessionMetadata{"a": {Title: "new"}}) }()
	time.AfterFunc(100*time.Millisecond, func() { _ = r.Close() })
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("save while a reader held the file: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("save did not finish")
	}
	_ = r.Close()
	if got := readMetadataFile(t, path)["a"].Title; got != "new" {
		t.Errorf("Title = %q, want the new save", got)
	}
}

// A read while a save holds the file (from the review): on Windows the open met a sharing
// violation and the viewer showed no titles. It now waits for the save.
func TestReadMetadata_WhileASaveRenames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session-metadata.json")
	if err := SaveMetadata(path, map[string]SessionMetadata{"a": {Title: "t"}}); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	saved := make(chan struct{})
	go func() {
		defer close(saved)
		for {
			select {
			case <-stop:
				return
			default:
				_ = SaveMetadata(path, map[string]SessionMetadata{"a": {Title: "t"}})
			}
		}
	}()
	failed := 0
	for range 300 {
		if _, err := ReadMetadata(path); err != nil {
			failed++
		}
	}
	close(stop)
	<-saved
	if failed > 0 {
		t.Errorf("%d of 300 reads failed while saves renamed the file", failed)
	}
}
