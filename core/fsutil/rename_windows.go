//go:build windows

package fsutil

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

// The retry: 12 attempts, waiting 5ms doubling to 200ms between them, about 1.3s in all.
const (
	attempts  = 12
	firstWait = 5 * time.Millisecond
	maxWait   = 200 * time.Millisecond
)

// Rename is os.Rename(from, to), retried while another process has it open: a rename over
// an open file fails with "Access is denied" or a sharing violation. After about 1.3s the
// error is returned as before. A target that refuses for good, a directory or a read-only
// file, gives the same "Access is denied" and is not waited on.
func Rename(from, to string) error {
	wait := firstWait
	for attempt := 1; ; attempt++ {
		err := os.Rename(from, to)
		if err == nil || !retryableRename(err, to) || attempt == attempts {
			return err
		}
		RetryWait(wait)
		wait = min(2*wait, maxWait)
	}
}

// openFile is os.Open; a test replaces it to meet a sharing violation on demand, since whether
// the OS refuses an open of a file held without read sharing depends on the machine.
var openFile = os.Open

// Open is os.Open(name), retried the same way on a sharing violation, which an open meets
// while a rename is replacing the file.
func Open(name string) (*os.File, error) {
	wait := firstWait
	for attempt := 1; ; attempt++ {
		f, err := openFile(name) //nolint:gosec // the caller's path
		if err == nil || !errors.Is(err, windows.ERROR_SHARING_VIOLATION) || attempt == attempts {
			return f, err
		}
		RetryWait(wait)
		wait = min(2*wait, maxWait)
	}
}

// retryableRename is whether a failed rename onto to may succeed once a reader lets go. Access
// is denied for an open target, but also for a directory or a read-only file there, which no
// wait changes: those are returned at once, so a save on a hot path (a keypress) does not
// stall on them.
func retryableRename(err error, to string) bool {
	if errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		return true
	}
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return false
	}
	st, serr := os.Lstat(to)
	if serr != nil {
		return true
	}
	return !st.IsDir() && st.Mode().Perm()&0o200 != 0
}
