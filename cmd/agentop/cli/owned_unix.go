//go:build !windows

package cli

import (
	"io/fs"
	"os"
	"syscall"
)

// ownedByMe reports whether fi, from an Lstat, is owned by this process's user.
func ownedByMe(fi fs.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}
