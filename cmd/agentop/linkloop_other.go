//go:build !windows

package main

import (
	"errors"
	"syscall"
)

// resolveLoop reports whether err is the kernel giving up on a chain of links (ELOOP).
func resolveLoop(err error) bool { return errors.Is(err, syscall.ELOOP) }
