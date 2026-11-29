//go:build windows

package fsutil

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// setWait replaces RetryWait for one test.
func setWait(t *testing.T, f func(time.Duration)) {
	t.Helper()
	RetryWait = f
	t.Cleanup(func() { RetryWait = time.Sleep })
}

// twoFiles writes a target holding "old" and a temp holding "new" beside it.
func twoFiles(t *testing.T) (tmp, target string) {
	t.Helper()
	dir := t.TempDir()
	tmp, target = filepath.Join(dir, "f.tmp"), filepath.Join(dir, "f")
	if err := os.WriteFile(target, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tmp, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	return tmp, target
}

// A rename over a file another reader has open fails with "Access is denied" until the
// reader closes it; Rename waits for that. Here the reader closes when Rename first waits.
func TestRename_WhileAReaderHoldsTheTarget(t *testing.T) {
	tmp, target := twoFiles(t)
	r, err := os.Open(target)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	waits := 0
	setWait(t, func(time.Duration) {
		waits++
		_ = r.Close()
	})
	if err := Rename(tmp, target); err != nil {
		t.Fatalf("Rename while a reader held the target: %v", err)
	}
	if waits == 0 {
		t.Fatal("the rename never met the open reader, so the test shows nothing")
	}
	if b, _ := os.ReadFile(target); string(b) != "new" {
		t.Errorf("target = %q, want the new contents", b)
	}
}

// A reader that never lets go: Rename gives up after its attempts and returns the error.
func TestRename_GivesUpOnATargetHeldOpen(t *testing.T) {
	tmp, target := twoFiles(t)
	r, err := os.Open(target)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	var waited []time.Duration
	setWait(t, func(d time.Duration) { waited = append(waited, d) })
	err = Rename(tmp, target)
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("Rename = %v, want access denied", err)
	}
	if len(waited) != attempts-1 || waited[0] != firstWait || waited[len(waited)-1] != maxWait {
		t.Errorf("waits = %v, want %d of them from %v up to %v", waited, attempts-1, firstWait, maxWait)
	}
}

// A read-only target or a directory also gives "Access is denied", and no wait changes
// either: Rename returns at once, so a save on a keypress does not stall on it.
func TestRename_DoesNotWaitOnATargetThatRefusesForGood(t *testing.T) {
	setWait(t, func(time.Duration) { t.Fatal("Rename waited on a target no reader holds") })

	tmp, target := twoFiles(t)
	if err := os.Chmod(target, 0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(target, 0o600) })
	if err := Rename(tmp, target); !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Errorf("Rename over a read-only file = %v, want access denied", err)
	}

	tmp, target = twoFiles(t)
	dir := target + ".d"
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := Rename(tmp, dir); !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Errorf("Rename over a directory = %v, want access denied", err)
	}
}

// Other errors are returned at once.
func TestRename_DoesNotRetryOtherErrors(t *testing.T) {
	setWait(t, func(time.Duration) { t.Fatal("Rename waited on an error it cannot outlast") })
	dir := t.TempDir()
	if err := Rename(filepath.Join(dir, "missing"), filepath.Join(dir, "f")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Rename = %v, want not exist", err)
	}
}

// An open meets a sharing violation while another handle holds the file without read
// sharing, as a rename replacing it does; Open waits for that. Here the handle closes when
// Open first waits.
func TestOpen_WhileTheFileIsHeldExclusively(t *testing.T) {
	_, target := twoFiles(t)
	name, err := windows.UTF16PtrFromString(target)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	closeH := func() {
		if !closed {
			closed = true
			_ = windows.CloseHandle(h)
		}
	}
	defer closeH()
	waits := 0
	setWait(t, func(time.Duration) {
		waits++
		closeH()
	})
	f, err := Open(target)
	if err != nil {
		t.Fatalf("Open while the file was held: %v", err)
	}
	_ = f.Close()
	if waits == 0 {
		t.Fatal("the open never met the exclusive handle, so the test shows nothing")
	}
}
