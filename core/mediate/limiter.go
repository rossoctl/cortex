// Limiter is the caps capability: per-session request caps (G3 in #2042's
// security model). Implementations decide where the counters live — in
// process (this file), in an external store, or as a budget carried by
// the caller's grant. The interface is Allow-only, not increment-and-read:
// a budget-in-grant implementation answers from the grant without writing
// anywhere, and an in-process one counts as it answers.
package mediate

import "sync"

// Limiter reports whether one more request from c is within the caller's
// session cap. An implementation that cannot answer must say false: a cap
// that fails open is not a cap.
type Limiter interface {
	Allow(c Caller) bool
}

// SessionLimiter is an in-process per-session counter. The zero value is
// ready to use and caps nothing; set Cap to a positive N and the first N
// requests of each session are allowed. Safe for concurrent use.
//
// It has no eviction: every distinct SessionID adds a map entry for the
// life of the process, so a long-lived host that sees unbounded sessions
// needs its own limiter (or an eviction policy) rather than this one.
//
// The cap is per process: in a shared host it is exact; across replicated
// serving processes it is per-replica (the stated limit of G3 outside one
// process — #2288's budget-in-grant mode exists to close that).
type SessionLimiter struct {
	// Cap is the per-session request allowance. Zero disables the limiter
	// (Allow answers true without counting).
	Cap int

	mu     sync.Mutex
	counts map[string]int
}

// Allow implements Limiter.
func (s *SessionLimiter) Allow(c Caller) bool {
	if s.Cap <= 0 {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.counts == nil {
		s.counts = make(map[string]int)
	}
	if s.counts[c.SessionID] >= s.Cap {
		return false
	}
	s.counts[c.SessionID]++
	return true
}
