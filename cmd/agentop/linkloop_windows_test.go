//go:build windows

package main

import (
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

// A chain of links Windows cannot resolve is a loop, as Lstat returns it there: syscall.ELOOP,
// which the check used, is a value no Windows call returns. A missing file is not.
func TestResolveLoop_WindowsCode(t *testing.T) {
	if !resolveLoop(&os.PathError{Op: "lstat", Path: "claude", Err: windows.ERROR_CANT_RESOLVE_FILENAME}) {
		t.Error("an unresolvable link chain was not read as a loop")
	}
	if resolveLoop(&os.PathError{Op: "lstat", Path: "claude", Err: windows.ERROR_FILE_NOT_FOUND}) {
		t.Error("a missing file was read as a loop")
	}
}
