package portable

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// TestPIDProbeAlive_OnlyKnownAbsenceIsDead. A probe that fails for any other
// reason -- Windows' ERROR_ACCESS_DENIED for a process this user may not open, EPERM in
// a sandbox -- counts as alive, because a false "dead" is the overwrite of a running
// server's records that the guard exists to stop.
func TestPIDProbeAlive_OnlyKnownAbsenceIsDead(t *testing.T) {
	accessDenied := &os.SyscallError{Syscall: "OpenProcess", Err: syscall.Errno(5)}
	invalidParam := &os.SyscallError{Syscall: "OpenProcess", Err: windowsErrorInvalidParameter}
	for _, c := range []struct {
		goos string
		err  error
		want bool
	}{
		{"linux", nil, true},
		{"linux", os.ErrProcessDone, false},
		{"linux", syscall.ESRCH, false},
		{"darwin", syscall.EPERM, true},
		{"windows", nil, true},
		{"windows", invalidParam, false},
		{"windows", accessDenied, true},
		{"windows", errors.New("anything else"), true},
	} {
		if got := PIDProbeAlive(c.goos, c.err); got != c.want {
			t.Errorf("PIDProbeAlive(%s, %v) = %v, want %v", c.goos, c.err, got, c.want)
		}
	}
}

// TestRecordedPID: no file is no record, a file that holds no pid is a record of nothing,
// and one that cannot be read is an error -- it may name the server that is running.
func TestRecordedPID(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, PIDFile)
	if pid, err := RecordedPID(path); pid != 0 || err != nil {
		t.Errorf("no pid file: (%d, %v), want (0, nil)", pid, err)
	}
	for body, want := range map[string]int{"4242\n": 4242, "junk\n": 0, "-3\n": 0, "": 0} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if pid, err := RecordedPID(path); pid != want || err != nil {
			t.Errorf("pid file %q: (%d, %v), want (%d, nil)", body, pid, err, want)
		}
	}
	// Out of the platform's range: probed, it would be truncated to another pid.
	for body, want := range map[string]int{"4294967296\n": 0, "99999999999999999999\n": 0} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if pid, err := RecordedPID(path); pid != want || err != nil {
			t.Errorf("pid file %q: (%d, %v), want (%d, nil)", body, pid, err, want)
		}
	}
	if maxPID("linux") != 1<<31-1 || maxPID("windows") != 1<<32-1 {
		t.Errorf("maxPID: linux %d, windows %d", maxPID("linux"), maxPID("windows"))
	}
	if pid, err := RecordedPID(dir); err == nil {
		t.Errorf("a pid file that cannot be read (a directory): (%d, nil), want an error", pid)
	}
}
