//go:build windows

package main

import (
	"errors"
	"syscall"

	"golang.org/x/sys/windows"
)

// resolveLoop reports whether err is the file system giving up on a chain of links. Windows
// reports one as ERROR_CANT_RESOLVE_FILENAME (1921); Go's syscall.ELOOP there is a value of its
// own that no Windows call returns. syscall.ELOOP is checked too, for an error built from it.
func resolveLoop(err error) bool {
	return errors.Is(err, windows.ERROR_CANT_RESOLVE_FILENAME) || errors.Is(err, syscall.ELOOP)
}
