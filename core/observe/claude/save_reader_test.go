package claude

import (
	"path/filepath"
	"testing"
)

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
