package portable

import (
	"errors"
	"math"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// RecordedPID is the pid the pid file at path names, 0 when there is no pid file, and an
// error when there is one that cannot be read. A file that reads but holds no pid is a
// record of nothing, and counts as none.
//
// Read-only, so both halves use it: the start refuses to overwrite a running server's
// records, and `rm` refuses to delete a directory a running server would write back into.
func RecordedPID(path string) (int, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	pid, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil || pid <= 0 || pid > maxPID(runtime.GOOS) || pid > math.MaxInt {
		// Out of the platform's pid range is a record of nothing too. Probed, it would be
		// truncated to some OTHER pid -- Windows' FindProcess takes a uint32 -- and a live
		// process there would block rm and the start in the name of a pid that is not it.
		return 0, nil
	}
	return int(pid), nil
}

// maxPID is the largest pid goos can have: a DWORD on Windows, a signed 32-bit pid_t on
// Unix.
func maxPID(goos string) int64 {
	if goos == "windows" {
		return math.MaxUint32
	}
	return math.MaxInt32
}

// PIDAlive reports whether pid may be a running process. A pid that cannot be probed
// counts as ALIVE: inside a macOS seatbelt sandbox signalling a process outside it is
// "operation not permitted" while that process plainly holds the ports, and a false
// "dead" is the overwrite (or the deletion) the callers' checks exist to stop. They name
// the file to delete for the case where that guess is wrong.
//
// Signal 0 delivers nothing: the probe changes no state.
func PIDAlive(pid int) bool {
	proc, err := os.FindProcess(pid)
	if err == nil && runtime.GOOS != "windows" {
		// Unix FindProcess always succeeds; signal 0 is the probe.
		err = proc.Signal(syscall.Signal(0))
	}
	return PIDProbeAlive(runtime.GOOS, err)
}

// PIDProbeAlive reads a probe's result: ALIVE unless the error says the process is known
// to be absent. On Windows FindProcess itself is the probe, and it fails for a process
// this user may not open (ERROR_ACCESS_DENIED) as well as for one that does not exist
// (ERROR_INVALID_PARAMETER); only the second is absence.
func PIDProbeAlive(goos string, err error) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, os.ErrProcessDone):
		return false
	case goos != "windows" && errors.Is(err, syscall.ESRCH):
		return false
	case goos == "windows" && errors.Is(err, windowsErrorInvalidParameter):
		return false
	}
	return true
}

// windowsErrorInvalidParameter is ERROR_INVALID_PARAMETER, what Windows' OpenProcess
// returns for a pid that names no process. A literal, so this file needs no build tag.
const windowsErrorInvalidParameter = syscall.Errno(87)
