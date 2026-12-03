package main

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/rossoctl/cortex/core/portable"
)

// writePortableDescriptor writes the descriptor and the pid file, from one os.Getpid().
//
// IT REFUSES WHILE ANOTHER PROCESS IS SERVING THE DIRECTORY. Both files are written
// before any port is bound, so a second start used to overwrite the running server's pid
// with its own and then fail on the ports -- leaving files that named a process that had
// exited, while the one serving could no longer be found by them. In a sandbox the pid
// file is the only way to find it.
func writePortableDescriptor(p portable.Paths, ports portable.Ports) error {
	pid, perr := portableRecordedPID(p)
	if perr != nil {
		// Not "no record": a pid file that exists and cannot be read may name the server
		// that is running, and overwriting it is what this guard is for.
		return fmt.Errorf(portable.SpellFormat(os.Args[0], "portable mode: %s cannot be read (%v), so whether another "+
			"`cortex --portable` is serving this directory is unknown. If none is, delete %s"),
			p.PID, perr, p.PID)
	}
	if pid > 0 && pid != os.Getpid() && portablePIDAlive(pid) {
		// Says what is KNOWN: a process with that pid is alive (or cannot be probed). After an
		// unclean exit the OS can reuse the pid for something unrelated, so this names no
		// kill command for a process whose identity is unverified.
		return fmt.Errorf(portable.SpellFormat(os.Args[0], "portable mode: %s records pid %d, and a "+
			"process with that pid is running (or cannot be checked from here). It may be another "+
			"`cortex --portable` serving this directory: if so, stop that one first (Ctrl-C in its "+
			"terminal). If no Cortex is running here, the pid has been reused by something else; "+
			"delete %s and start again"), p.PID, pid, p.PID)
	}
	created := time.Now().UTC()
	if old, err := portable.ReadDescriptor(p.Descriptor); err == nil && !old.CreatedAt.IsZero() {
		created = old.CreatedAt // first creation, never updated
	}
	d := portable.Descriptor{
		Dir:     p.Dir,
		PID:     os.Getpid(),
		Version: version,
		Addresses: map[string]string{
			"forward_proxy":     portable.Addr(ports.Forward),
			"session_api":       portable.Addr(ports.SessionAPI),
			"stats":             portable.Addr(ports.Stats),
			"health":            portable.Addr(ports.Health),
			"transparent_proxy": portable.Addr(ports.Transparent) + " (pinned, never bound)",
		},
		PortBase:  ports.Base,
		CreatedAt: created,
		Schema:    portable.Schema,
	}
	b, err := d.Marshal()
	if err != nil {
		return fmt.Errorf("portable mode: %w", err)
	}
	if err := os.WriteFile(p.Descriptor, b, 0o600); err != nil {
		return fmt.Errorf("portable mode: %w", err)
	}
	// The pid file, named cortex.pid rather than .pid: greppable, says what it belongs
	// to if seen on its own, and a second dotfile inside a dot-directory is a file
	// people stop seeing.
	//
	// It looks redundant beside the descriptor's PID field and is not, because of where
	// this runs: INSIDE A macOS SEATBELT SANDBOX A PROCESS CANNOT SEE PROCESSES OUTSIDE
	// IT, so "find the server and stop it" has no answer from the process table -- `ps
	// -A` prints nothing and `ps -p <pid>` answers "operation not permitted" while the
	// ports are plainly bound. The ports here are pinned, so a stray server does not
	// merely look untidy: it blocks the next start outright.
	if err := os.WriteFile(p.PID, []byte(fmt.Sprintf("%d\n", d.PID)), 0o600); err != nil {
		return fmt.Errorf("portable mode: %w", err)
	}
	return nil
}

// removePortablePIDFile deletes the pid file on a clean shutdown. A file naming a dead
// process -- or worse, a pid the OS has since reused -- misleads more than no file does.
//
// A failure is REPORTED, with the path: a pid file left behind names a process that has
// exited, and the stop command the banner advertised would then aim at a pid the OS may
// reuse.
func removePortablePIDFile(p portable.Paths) {
	if err := os.Remove(p.PID); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("portable mode: could not remove the pid file; delete it before trusting it",
			"path", p.PID, "error", err)
	}
}

// portableRecordedPID is the pid the pid file names, 0 when there is no pid file, and an
// error when there is one that cannot be read. A file that reads but holds no pid is a
// record of nothing, and counts as none.
func portableRecordedPID(p portable.Paths) (int, error) {
	b, err := os.ReadFile(p.PID)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		return 0, nil
	}
	return pid, nil
}

// portablePIDAlive reports whether pid may be a running process. A pid that cannot be
// probed counts as ALIVE: inside a macOS seatbelt sandbox signalling a process outside it
// is "operation not permitted" while that process plainly holds the ports, and a false
// "dead" here is the overwrite this check exists to stop. The refusal names the file to
// delete for the case where that guess is wrong.
func portablePIDAlive(pid int) bool { return portablePIDAliveFn(pid) }

// portablePIDAliveFn is portablePIDAlive's implementation, a var so a test can answer
// for a pid it does not own.
var portablePIDAliveFn = func(pid int) bool {
	proc, err := os.FindProcess(pid)
	if err == nil && runtime.GOOS != "windows" {
		// Unix FindProcess always succeeds; signal 0 is the probe.
		err = proc.Signal(syscall.Signal(0))
	}
	return portablePIDProbeAlive(runtime.GOOS, err)
}

// portablePIDProbeAlive reads a probe's result: ALIVE unless the error says the process
// is known to be absent. On Windows FindProcess itself is the probe, and it fails for a
// process this user may not open (ERROR_ACCESS_DENIED) as well as for one that does not
// exist (ERROR_INVALID_PARAMETER); only the second is absence.
func portablePIDProbeAlive(goos string, err error) bool {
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
