//go:build windows

package claude

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

// replaceWait waits between attempts; a test replaces it.
var replaceWait = time.Sleep

// replaceFile is os.Rename(tmp, path), retried while another process has path open. On Windows a
// rename over an open file fails with "Access is denied" (or a sharing violation): Go opens files
// without FILE_SHARE_DELETE, so a reader that does not take the metadata lock (agentop's launch
// check, another process's ReadMetadata) blocks the save for as long as its read takes, a few
// milliseconds. Retried for about 1.3s (12 attempts, waiting 5ms doubling to 200ms), then the
// error is returned as before. A file that is read-only for good fails the same way, after that
// wait.
func replaceFile(tmp, path string) error {
	wait := 5 * time.Millisecond
	for attempt := 1; ; attempt++ {
		err := os.Rename(tmp, path)
		if err == nil || !retryableReplace(err) || attempt == 12 {
			return err
		}
		replaceWait(wait)
		wait = min(2*wait, 200*time.Millisecond)
	}
}

// OpenMetadata is os.Open(path) for the metadata file, retried the same way while a save's
// rename holds it: a read that meets one fails with a sharing violation, and the viewer then
// shows no titles. Exported for the viewer's own reader (tui.LoadSessionMetadata).
func OpenMetadata(path string) (*os.File, error) {
	wait := 5 * time.Millisecond
	for attempt := 1; ; attempt++ {
		f, err := os.Open(path) //nolint:gosec // operator-supplied path
		if err == nil || !errors.Is(err, windows.ERROR_SHARING_VIOLATION) || attempt == 12 {
			return f, err
		}
		replaceWait(wait)
		wait = min(2*wait, 200*time.Millisecond)
	}
}

func retryableReplace(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}
