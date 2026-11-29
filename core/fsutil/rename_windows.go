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

// retryWait waits between attempts; a test replaces it.
var retryWait = time.Sleep

// Rename is os.Rename(from, to), retried while another process has to open: a rename over
// an open file fails with "Access is denied" or a sharing violation. After about 1.3s the
// error is returned as before. A target that refuses for good, such as a read-only file,
// fails the same way after that wait.
func Rename(from, to string) error {
	wait := firstWait
	for attempt := 1; ; attempt++ {
		err := os.Rename(from, to)
		if err == nil || !retryableRename(err) || attempt == attempts {
			return err
		}
		retryWait(wait)
		wait = min(2*wait, maxWait)
	}
}

// Open is os.Open(name), retried the same way on a sharing violation, which an open meets
// while a rename is replacing the file.
func Open(name string) (*os.File, error) {
	wait := firstWait
	for attempt := 1; ; attempt++ {
		f, err := os.Open(name) //nolint:gosec // the caller's path
		if err == nil || !errors.Is(err, windows.ERROR_SHARING_VIOLATION) || attempt == attempts {
			return f, err
		}
		retryWait(wait)
		wait = min(2*wait, maxWait)
	}
}

func retryableRename(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}
