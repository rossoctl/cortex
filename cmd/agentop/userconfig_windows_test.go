//go:build windows

package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rossoctl/cortex/cmd/agentop/tui"
	"github.com/rossoctl/cortex/core/fsutil"
)

// A settings save while another agentop window reads the file: on Windows the rename over it
// failed with "Access is denied" for as long as the read held it, and the keypress that saved
// flashed "could not save". The save now waits for the reader: here the reader closes when the
// save first waits to retry.
func TestSaveUserConfig_WhileAReaderHoldsTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agentop-config.yaml")
	if err := saveUserConfig(path, tui.UserSettings{}); err != nil {
		t.Fatal(err)
	}
	r, err := os.Open(path) // another window reading its settings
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
	if err := saveUserConfig(path, tui.UserSettings{}); err != nil {
		t.Fatalf("save while a reader held the file: %v", err)
	}
	if waits == 0 {
		t.Fatal("the rename never met the open reader, so the test shows nothing")
	}
}
