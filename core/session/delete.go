package session

// Deleter is optionally implemented by a Recorder that keeps state keyed by session id: the
// usage aggregator's per-session figures, the archive's numbering and files. Delete tells each
// one, under the store's write lock and after the store has dropped the session, so no append
// can land between the two halves and be kept by one side only.
//
// Deleted runs in front of live traffic, like Record: it must not block. Work that takes time —
// the archive's file deletion — is queued for the Deleter's own goroutine.
type Deleter interface {
	Deleted(sessionID string)
}

// Delete removes one session — its entry, owner and adoption records, and the active-session
// mark if it holds it — tells every Deleter, and reports whether memory held it.
//
// THE DELETERS ARE TOLD EVEN WHEN MEMORY DID NOT HOLD THE ID. The archive keeps sessions the
// store has evicted, and startup replays the archive into the usage ring, so either can hold a
// session alone; a delete that skipped them would leave it listed.
//
// Memory is touched only when it holds the id. An adopted pending id has no entry but still has
// its adoption, which redirects the response in flight at adoption time (followAdoptedLocked);
// dropping it would let that response re-create the pending bucket as a stray row.
//
// Process claims stay, as eviction leaves them: resolution ignores a claim on an id that is not
// live (see newestClaimLocked). The next append to the id starts a new session.
func (s *Store) Delete(sessionID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.withheld, sessionID) // a delete removes the archive's mark too: the session records again
	return s.deleteLocked(sessionID)
}

func (s *Store) deleteLocked(sessionID string) bool {
	_, held := s.sessions[sessionID]
	if held {
		s.removeLocked(sessionID)
	}
	for _, r := range s.recorders {
		if d, ok := r.(Deleter); ok {
			d.Deleted(sessionID)
		}
	}
	return held
}

// DeleteAndWithhold erases one session as Delete does, and keeps it out of the archive from then
// on (#1923, mid-session): the person at the machine asked to stop recording it and to erase what
// it holds. It reports whether memory held it.
//
// ONE STEP UNDER THE STORE'S WRITE LOCK. Every Deleter is told, then every Withholder (the
// archive). A delete removes the archive's opt-out mark, so the withhold must come after it, and
// nothing in between: an append takes the same lock, so no row of the session can reach the
// archive between the erase and the mark. The archive queues the two in that order (a withhold
// that finds the queue full is kept at its place, after the delete: optOutLocked).
//
// No own-session check, unlike the X-Cortex-Record header: that header is client-asserted, so a
// request may only withhold its own session from then on. This is the erase's own route, behind
// its guards (sessionapi.clearRefusal), for the local user who may already erase any session.
//
// A conversation's id only, as MarkNoRecord: the default and pending buckets hold other clients'
// calls. For any other id it is Delete.
func (s *Store) DeleteAndWithhold(sessionID string) bool {
	if !IsConversation(sessionID) {
		return s.Delete(sessionID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	held := s.deleteLocked(sessionID)
	for _, r := range s.recorders {
		if w, ok := r.(Withholder); ok {
			w.Withhold(sessionID)
		}
	}
	// The next entry under the id shows the opt-out at once: its rows carry no flag, and the
	// archive's mark is not read back for an entry numbered from the start.
	if s.withheld == nil {
		s.withheld = map[string]bool{}
	}
	if len(s.withheld) < maxWithheld {
		s.withheld[sessionID] = true
	}
	return held
}

// ValidSessionID reports whether id is one a client's session-id header can name: no longer than
// MaxSessionIDLen, valid UTF-8, no control character. A longer id is filed under a cut one, so
// stopping its recording would mark an id no call is filed under.
func ValidSessionID(id string) bool { return validHeaderSessionID(id) }

// maxWithheld bounds the ids DeleteAndWithhold remembers for the live view. Past it a new entry
// shows no opt-out mark; the archive still withholds it.
const maxWithheld = 4096
