//go:build darwin

package cli

import (
	"os"

	"golang.org/x/sys/unix"
)

// procOwnedByMe reports whether process pid runs as this process's user. macOS lets any
// process read any other's kinfo_proc, so peerproc names another user's listener too:
// the uid has to be compared, not inferred from the lookup succeeding.
func procOwnedByMe(pid int32) bool {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", int(pid))
	if err != nil || kp.Proc.P_pid != pid {
		return false
	}
	return int(kp.Eproc.Ucred.Uid) == os.Getuid()
}
