//go:build windows

package fsutil

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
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

// setOpen replaces openFile for one test.
func setOpen(t *testing.T, f func(string) (*os.File, error)) {
	t.Helper()
	openFile = f
	t.Cleanup(func() { openFile = os.Open })
}

// Open retries a sharing violation, waiting as Rename does, and returns the file once the
// open succeeds. The violations are injected, so this holds on every machine.
func TestOpen_RetriesASharingViolation(t *testing.T) {
	_, target := twoFiles(t)
	refusals := 3
	setOpen(t, func(name string) (*os.File, error) {
		if refusals > 0 {
			refusals--
			return nil, &os.PathError{Op: "open", Path: name, Err: windows.ERROR_SHARING_VIOLATION}
		}
		return os.Open(name) //nolint:gosec // the test's own file
	})
	var waited []time.Duration
	setWait(t, func(d time.Duration) { waited = append(waited, d) })
	f, err := Open(target)
	if err != nil {
		t.Fatalf("Open after 3 sharing violations: %v", err)
	}
	_ = f.Close()
	if want := []time.Duration{firstWait, 2 * firstWait, 4 * firstWait}; !slices.Equal(waited, want) {
		t.Errorf("waits = %v, want %v", waited, want)
	}
}

// A sharing violation that never clears: Open gives up after its attempts and returns it.
func TestOpen_GivesUpOnASharingViolationThatStays(t *testing.T) {
	setOpen(t, func(name string) (*os.File, error) {
		return nil, &os.PathError{Op: "open", Path: name, Err: windows.ERROR_SHARING_VIOLATION}
	})
	var waited []time.Duration
	setWait(t, func(d time.Duration) { waited = append(waited, d) })
	if _, err := Open("held"); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("Open = %v, want a sharing violation", err)
	}
	if len(waited) != attempts-1 || waited[len(waited)-1] != maxWait {
		t.Errorf("waits = %v, want %d of them up to %v", waited, attempts-1, maxWait)
	}
}

// Against the real OS: an open meets a sharing violation while another handle holds the file
// without read sharing, as a rename replacing it does, and Open waits for it. Here the handle
// closes when Open first waits, so nothing is timed.
//
// Whether the OS refuses that open depends on the machine: a CI runner was seen to allow it.
// The test first checks with a plain os.Open; where that succeeds there is no violation to
// retry, Open is os.Open there, and the test says so and skips rather than claim a result.
// TestOpen_RetriesASharingViolation covers the retry on every machine.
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
	if f, err := os.Open(target); err == nil { //nolint:gosec // the test's own file
		_ = f.Close()
		t.Skip("this machine lets an open through while another handle holds the file without read sharing, so there is no violation to retry")
	} else if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("a plain open while the file was held = %v, want a sharing violation", err)
	}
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
		t.Fatal("the open met no sharing violation although a plain open just did")
	}
}
