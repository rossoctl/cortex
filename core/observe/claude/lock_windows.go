//go:build windows

package claude

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/windows"
)

// lockTimeout, lockPoll and lockWait are lock_unix.go's, for the same reasons: see there.
var lockTimeout = 30 * time.Second

const lockPoll = 20 * time.Millisecond

var lockWait = time.Sleep

// lockMetadata is lock_unix.go's lockMetadata on Windows: an exclusive LockFileEx on the same
// sibling lock file, polled to lockTimeout, then the caller proceeds unlocked. Without it two
// harvests (two agentop windows, or a launch's harvest while a rename saves) race: the second
// rename can erase the first's entries, and on Windows a rename over a file another harvest is
// reading fails outright ("Access is denied").
func lockMetadata(path string) (func(), error) {
	lockPath := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".lock")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // path derived from the metadata path
	if err != nil {
		return nil, err
	}
	h := windows.Handle(f.Fd())
	// One byte at offset 0 is the whole lock: every holder asks for the same range.
	deadline := time.Now().Add(lockTimeout)
	for {
		ol := new(windows.Overlapped)
		err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, ol)
		if err == nil {
			break
		}
		// ERROR_LOCK_VIOLATION is the one retryable answer: held, not broken.
		if !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			_ = f.Close()
			return nil, err
		}
		if !time.Now().Before(deadline) {
			_ = f.Close()
			return nil, fmt.Errorf("%w after %s", ErrLockTimeout, lockTimeout)
		}
		lockWait(lockPoll)
	}
	return func() {
		_ = windows.UnlockFileEx(h, 0, 1, 0, new(windows.Overlapped))
		_ = f.Close()
	}, nil
}
