package peerproc

import (
	"log/slog"
	"sync"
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
	if first {
		slog.Warn("process lookup: the kernel refused the executable path of another process of this user, "+
			"so client programs cannot be named; a sandbox around this process is the likely cause. "+
			"A Go program on macOS whose keychain does not trust the bridge CA then fails its first "+
			"connection to each host the bridge terminates, instead of being passed through",
			"pid", pid, "error", err, "allow", advice)
	}
}

// resetExeRefused forgets a recorded refusal, for tests.
func resetExeRefused() {
	exeRefused.mu.Lock()
	defer exeRefused.mu.Unlock()
	exeRefused.r, exeRefused.set = ExeRefusal{}, false
}
