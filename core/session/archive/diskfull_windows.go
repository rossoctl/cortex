//go:build windows

package archive

import (
	"errors"
	"syscall"

	"golang.org/x/sys/windows"
)

// diskFull reports whether err is a full disk. Windows reports one as ERROR_DISK_FULL (112) or
// ERROR_HANDLE_DISK_FULL (39); Go's syscall.ENOSPC there is a value of its own that no Windows
// call returns, so the archive never paused on a full disk, and a replace-import deleted the old
// copy and then failed its writes. syscall.ENOSPC is checked too, for an error built from it.
func diskFull(err error) bool {
	return errors.Is(err, windows.ERROR_DISK_FULL) || errors.Is(err, windows.ERROR_HANDLE_DISK_FULL) ||
		errors.Is(err, syscall.ENOSPC)
}
