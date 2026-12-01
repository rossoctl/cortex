//go:build windows

package tlsbridge

import (
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

// A write-protected volume is a refused write, as a write returns it on Windows: syscall.EROFS,
// which the check used, is a value no Windows call returns. Another error is not.
func TestIsNotWritable_WindowsWriteProtect(t *testing.T) {
	if !isNotWritable(&os.PathError{Op: "open", Path: "bundle.crt", Err: windows.ERROR_WRITE_PROTECT}) {
		t.Error("a write-protected volume was not read as unwritable")
	}
	if isNotWritable(&os.PathError{Op: "write", Path: "bundle.crt", Err: windows.ERROR_DISK_FULL}) {
		t.Error("a full disk was read as unwritable")
	}
}
