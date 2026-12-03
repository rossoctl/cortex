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
	saveErrs := make(chan []error, 1)
	go func() {
		var errs []error
		defer func() { saveErrs <- errs }()
		for {
			select {
			case <-stop:
				return
			default:
				if err := SaveMetadata(path, map[string]SessionMetadata{"a": {Title: "t"}}); err != nil {
					errs = append(errs, err)
				}
			}
		}
	}()
	failed := 0
	for range 300 {
		if got, err := ReadMetadata(path); err != nil || got["a"].Title != "t" {
			failed++
		}
	}
	close(stop)
	if errs := <-saveErrs; len(errs) > 0 {
		t.Errorf("%d saves failed while reads opened the file, first: %v", len(errs), errs[0])
	}
	if failed > 0 {
		t.Errorf("%d of 300 reads failed or lost the title while saves renamed the file", failed)
	}
}
