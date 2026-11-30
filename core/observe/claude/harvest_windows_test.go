//go:build windows

package claude

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// TestHarvest_UnreadableMetadataIsRefusedNotRebuilt on Windows, where no mode bit makes a file
// unreadable: another process's exclusive open (share mode 0) does. The harvest fails and the
// file is left as it was, byte for byte, not rebuilt.
//
// The behaviour is asserted, not which error: Windows machines differ on a share-mode-0 open.
// Here the read is refused (ErrCorruptMetadata); on CI's Windows runner the read went through
// and the save's rename was refused instead. Either way nothing may replace the file.
func TestHarvest_ExclusivelyOpenMetadataIsRefusedNotRebuilt(t *testing.T) {
	metadataHome(t)
	cfg := filepath.Join(t.TempDir(), "claude")
	writeSessionTranscript(t, filepath.Join(cfg, "projects", "-p"), "s1.jsonl",
		`{"type":"ai-title","aiTitle":"t"}`)
	const body = `{"old":{"title":"keep me"}}`
	path := writeMetadataFile(t, body)
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	res, herr := Harvest(Options{ConfigDir: cfg, Merge: true})
	_ = windows.CloseHandle(h)
	if herr == nil {
		t.Fatal("the harvest succeeded over a file another process held exclusively")
	}
	if !errors.Is(herr, ErrCorruptMetadata) {
		t.Logf("the read went through and a later step was refused: %v", herr)
	}
	if res.Rebuilt {
		t.Error("Rebuilt = true: an unreadable file must not be rebuilt over")
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != body {
		t.Errorf("the file is %q (%v), want it untouched: %q", got, err, body)
	}
}
