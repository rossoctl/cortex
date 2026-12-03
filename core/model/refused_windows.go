//go:build windows

package model

import (
	"errors"
	"syscall"

	"golang.org/x/sys/windows"
)

// connRefused reports whether err is a connection the peer refused. Windows reports one as
// WSAECONNREFUSED (10061): Go's syscall.ECONNREFUSED there is a value of its own that no Windows
// call returns, so a refused upstream was recorded as upstream_error. Both are checked, since a
// caller may build the error from syscall.ECONNREFUSED.
func connRefused(err error) bool {
	return errors.Is(err, windows.WSAECONNREFUSED) || errors.Is(err, syscall.ECONNREFUSED)
}
