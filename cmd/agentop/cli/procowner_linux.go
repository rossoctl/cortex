//go:build linux

package cli

import (
	"os"
	"strconv"
	"syscall"
)

// procOwnedByMe reports whether process pid runs as this process's user: /proc/<pid> is
// owned by the process's effective uid.
func procOwnedByMe(pid int32) bool {
	fi, err := os.Stat("/proc/" + strconv.Itoa(int(pid)))
	if err != nil {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}
