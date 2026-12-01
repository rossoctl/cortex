package tui

import (
	"path/filepath"
	"testing"

	"github.com/rossoctl/cortex/core/observe/claude"
)

// The viewer's read while a harvest or a rename saves the file: on Windows a plain open met the
// save's rename as a sharing violation, and the launch showed no titles. It now waits for the
// save (fsutil.Open).
func TestLoadSessionMetadata_WhileASaveRenames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session-metadata.json")
	meta := map[string]claude.SessionMetadata{"a": {Title: "t"}}
	if err := claude.SaveMetadata(path, meta); err != nil {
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
				if err := claude.SaveMetadata(path, meta); err != nil {
					errs = append(errs, err)
				}
			}
		}
	}()
	empty := 0
	for range 300 {
		if got := LoadSessionMetadata(path); got["a"].Title != "t" {
			empty++
		}
	}
	close(stop)
	if errs := <-saveErrs; len(errs) > 0 {
		t.Errorf("%d saves failed while loads opened the file, first: %v", len(errs), errs[0])
	}
	if empty > 0 {
		t.Errorf("%d of 300 loads came back without the title while saves renamed the file", empty)
	}
}
