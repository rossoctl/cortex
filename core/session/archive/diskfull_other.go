//go:build !windows && !plan9

package archive

import (
	"errors"
	"syscall"
)

// diskFull reports whether err is a full disk.
func diskFull(err error) bool { return errors.Is(err, syscall.ENOSPC) }
