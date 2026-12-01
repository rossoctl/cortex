//go:build windows

package tlsbridge

import (
	"errors"
	"syscall"

	"golang.org/x/sys/windows"
)

// readOnlyFS reports whether err is a write refused because the volume is read-only. Windows
// reports one as ERROR_WRITE_PROTECT (19); Go's syscall.EROFS there is a value of its own that no
// Windows call returns. syscall.EROFS is checked too, for an error built from it.
func readOnlyFS(err error) bool {
	return errors.Is(err, windows.ERROR_WRITE_PROTECT) || errors.Is(err, syscall.EROFS)
}
