package tlsbridge

import (
	"errors"
	"io/fs"
	"log/slog"
	"sync"
	"time"
)

// NamingProblem is a reason the bridge cannot name a client's program, or cannot tell
// what that program trusts, which a sandbox around the proxy causes and nothing else
// reports (#2448). The bridge keeps working: it decides by host alone for such clients,
// so a Go program on macOS whose keychain does not trust the CA is shown a leaf it
// rejects instead of being passed through (os-trust-only).
type NamingProblem struct {
	// Kind is NamingExeRefused or NamingExeUnreadable.
	Kind string `json:"kind"`
	// Detail names what failed: the process, or the executable's path, and the error.
	Detail string `json:"detail"`
	// Advice is how to allow it, where there is one rule that does.
	Advice string    `json:"advice,omitempty"`
	At     time.Time `json:"at"`
}

const (
	// NamingExeRefused is the kernel refusing the proxy another process's executable
	// path (peerproc.ExeRefused): no client's program can be named.
	NamingExeRefused = "exe-path-refused"
	// NamingExeUnreadable is the proxy unable to read a client's executable file, so it
	// cannot tell whether that program is a Go program that trusts only the OS.
	NamingExeUnreadable = "exe-unreadable"
)

// NamingReporter is a Trust that can say what stopped it judging a program, for the
// unread report. ClientTrust is one.
type NamingReporter interface {
	NamingProblems() []NamingProblem
}

// unreadableExe records the first client executable that could not be read for a reason
// other than its absence. A missing file is a binary replaced under a running process,
// which is ordinary; a refused one is a sandbox, and is refused for every client alike,
// so the first is all there is to say.
type unreadableExe struct {
	mu   sync.Mutex
	p    NamingProblem
	path string
	set  bool
}

// note records err for path, and logs a warning the first time only. A nil err, or one
// for a file that does not exist, records nothing.
func (u *unreadableExe) note(path string, err error) {
	if u == nil || err == nil || errors.Is(err, fs.ErrNotExist) {
		return
	}
	u.mu.Lock()
	first := !u.set
	if first {
		u.p = NamingProblem{Kind: NamingExeUnreadable, Detail: path + ": " + err.Error(), At: time.Now()}
		u.path, u.set = path, true
	}
	u.mu.Unlock()
	if first {
		slog.Warn("tls-bridge: cannot read a client's executable, so cannot tell whether it is a Go program "+
			"that trusts only the OS; a sandbox that limits what this process may read is the likely cause. "+
			"Such a program is shown a leaf instead of being passed through, and, if the OS does not trust the CA, "+
			"fails its first connection to each host",
			"path", path, "error", err)
	}
}

// clear forgets the recorded refusal when it is for path, which has now been read. A
// refusal recorded for another path stays: that file has not been read since.
func (u *unreadableExe) clear(path string) {
	if u == nil {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.set && u.path == path {
		u.p, u.path, u.set = NamingProblem{}, "", false
	}
}

func (u *unreadableExe) problems() []NamingProblem {
	if u == nil {
		return nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.set {
		return nil
	}
	return []NamingProblem{u.p}
}
