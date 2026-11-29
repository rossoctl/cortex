//go:build windows

package claude

import (
	"errors"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// TestHarvest_UnreadableMetadataIsRefusedNotRebuilt on Windows, where no mode bit makes a file
// unreadable: another process's exclusive open (share mode 0) does. The harvest is refused and
// the file is left as it was.
func TestHarvest_ExclusivelyOpenMetadataIsRefusedNotRebuilt(t *testing.T) {
	metadataHome(t)
	cfg := filepath.Join(t.TempDir(), "claude")
	writeSessionTranscript(t, filepath.Join(cfg, "projects", "-p"), "s1.jsonl",
		`{"type":"ai-title","aiTitle":"t"}`)
	path := writeMetadataFile(t, `{"old":{"title":"keep me"}}`)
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
	if !errors.Is(herr, ErrCorruptMetadata) {
		t.Fatalf("err = %v, want it to wrap ErrCorruptMetadata", herr)
	}
	if res.Rebuilt {
		t.Error("Rebuilt = true: an unreadable file must not be rebuilt over")
	}
	if got := readMetadataFile(t, path)["old"].Title; got != "keep me" {
		t.Errorf("Title = %q, want the untouched entry: the file was replaced", got)
	}
}
