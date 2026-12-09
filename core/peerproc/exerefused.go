package peerproc

import (
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

// ExeRefusal is the first time the kernel refused this process the executable path of
// another process of the same user. A lookup is refused like that by a sandbox around
// this process, not by ownership: on macOS a seatbelt profile that denies
// process-info-pidinfo for (target others) refuses proc_pidpath for every process but
// this one, while kinfo_proc still names them. Proc.Exe is then "" for every client, and
// whatever depends on naming a client's program quietly stops working (#2448).
//
// New's self-test cannot see it: it looks up this process, which (target others) does
// not cover.
type ExeRefusal struct {
	PID int32
	Err error
	At  time.Time
	// Advice is how to allow the lookup, for the platform that refused it.
	Advice string
}

var exeRefused struct {
	mu  sync.Mutex
	r   ExeRefusal
	set bool
}

// warnExeRefused is whether noteExeRefused logs the first refusal. Off by default:
// procInfo serves CLI commands as well as the proxy (cortex exec's ownership check, the
// opencode probe in configure status), and there a WARN about client programs and the
// bridge CA means nothing. The proxy turns it on with WarnExeRefusals.
var warnExeRefused atomic.Bool

// WarnExeRefusals makes the first refused executable lookup log a warning, for a process
// that names its clients' programs: the proxy. Every process records the refusal either
// way, for ExeRefused.
func WarnExeRefusals() { warnExeRefused.Store(true) }

// ExeRefused reports the first refused executable lookup since this process started,
// and false when there has been none.
func ExeRefused() (ExeRefusal, bool) {
	exeRefused.mu.Lock()
	defer exeRefused.mu.Unlock()
	return exeRefused.r, exeRefused.set
}

// noteExeRefused records a refused lookup and, the first time only, logs a warning. Later
// refusals change nothing: the first says all there is to say, and a proxy refused once
// is refused for every client.
func noteExeRefused(pid int32, err error, advice string) {
	exeRefused.mu.Lock()
	first := !exeRefused.set
	if first {
		exeRefused.r = ExeRefusal{PID: pid, Err: err, At: time.Now(), Advice: advice}
		exeRefused.set = true
	}
	exeRefused.mu.Unlock()
	if first && warnExeRefused.Load() {
		slog.Warn("process lookup: the kernel refused the executable path of another process of this user, "+
			"so client programs cannot be named; a sandbox around this process is the likely cause. "+
			"A Go program on macOS whose keychain does not trust the bridge CA then fails its first "+
			"connection to each host the bridge terminates, instead of being passed through",
			"pid", pid, "error", err, "allow", advice)
	}
}

// resetExeRefused forgets a recorded refusal and turns the warning off, for tests.
func resetExeRefused() {
	exeRefused.mu.Lock()
	defer exeRefused.mu.Unlock()
	exeRefused.r, exeRefused.set = ExeRefusal{}, false
	warnExeRefused.Store(false)
}
