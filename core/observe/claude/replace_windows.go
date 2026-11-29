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
// milliseconds. Retried for about 1.5s (5ms doubling to 200ms, 12 attempts), then the error is
// returned as before. A file that is read-only for good fails the same way, after that wait.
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

func retryableReplace(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}
