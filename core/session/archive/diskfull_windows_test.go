//go:build windows

package archive

import (
	"errors"
	"os"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

// diskFullErr is a full disk as a write on this platform returns it: on Windows ERROR_DISK_FULL
// in a *os.PathError, not syscall.ENOSPC, which no Windows call returns.
var diskFullErr error = &os.PathError{Op: "write", Path: "segment.jsonl.zst", Err: windows.ERROR_DISK_FULL}

// Both of Windows' full-disk codes count, wrapped as a write returns them; another error does not.
func TestDiskFull_WindowsCodes(t *testing.T) {
	for _, code := range []syscall.Errno{windows.ERROR_DISK_FULL, windows.ERROR_HANDLE_DISK_FULL} {
		if err := (&os.PathError{Op: "write", Path: "x", Err: code}); !diskFull(err) {
			t.Errorf("%v is not read as a full disk", err)
		}
	}
	if diskFull(&os.PathError{Op: "write", Path: "x", Err: windows.ERROR_ACCESS_DENIED}) || diskFull(errors.New("disk full")) {
		t.Error("an error that is no full disk was read as one")
	}
}
