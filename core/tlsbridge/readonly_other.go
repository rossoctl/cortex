//go:build !windows && !plan9

package tlsbridge

import (
	"errors"
	"syscall"
)

// readOnlyFS reports whether err is a write refused because the file system is mounted read-only.
func readOnlyFS(err error) bool { return errors.Is(err, syscall.EROFS) }
