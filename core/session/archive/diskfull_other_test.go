//go:build !windows && !plan9

package archive

import "syscall"

// diskFullErr is a full disk as a write on this platform returns it.
var diskFullErr error = syscall.ENOSPC
