package sessionapi

import (
	"sync"
	"time"

	"github.com/rossoctl/cortex/core/model"
)

// eraseMarkTTL is how long an erase mark is kept: longer than a line can wait in the
// gateway's emitter queue.
const eraseMarkTTL = 10 * time.Minute

// eraseMarks remembers recent erases, so a line queued before an erase cannot bring the
// erased session back (praxis mode only). It is a store recorder: Deleted and Cleared run
// under the store's write lock, so they take only mu and never call the store.
type eraseMarks struct {
	mu        sync.Mutex
	now       func() time.Time
	ids       map[string]time.Time
	lastClear time.Time
	// forget, when set, is told each erase after mu is released: a session id, or "" for
	// a clear. It must not call the store.
	forget func(sessionID string)
}

func newEraseMarks() *eraseMarks {
	return &eraseMarks{now: time.Now, ids: map[string]time.Time{}}
}

func (m *eraseMarks) Record(string, *model.SessionEvent) {}

func (m *eraseMarks) Deleted(sessionID string) {
	m.mark(sessionID)
	if m.forget != nil {
		m.forget(sessionID)
	}
}

func (m *eraseMarks) mark(sessionID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	for id, at := range m.ids {
		if now.Sub(at) > eraseMarkTTL {
			delete(m.ids, id)
		}
	}
	m.ids[sessionID] = now
}

func (m *eraseMarks) Cleared() {
	m.mu.Lock()
	m.lastClear = m.now()
	clear(m.ids) // the clear's mark is later than each of them
	m.mu.Unlock()
	if m.forget != nil {
		m.forget("")
	}
}

// eraseSlack is how far after its mark an erase still covers a line's start. The mark is
// Cortex's wall clock, which on Windows moves in ticks of up to about 16ms, so it can read
// earlier than the erase; the gateway stamps startedAt from a finer clock. Without the slack, a
// request that started just before the erase could carry a time after the mark, and its line,
// with the request's whole prompt history, would bring the erased session back. A line that
// truly starts within the slack after an erase is dropped too, the safe side for an erase.
const eraseSlack = 100 * time.Millisecond

// erasedAfter reports whether sid was erased, by a delete or a clear, after startedAt, within
// eraseSlack of the mark, and within the last eraseMarkTTL.
func (m *eraseMarks) erasedAfter(sid string, startedAt time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	for _, at := range []time.Time{m.ids[sid], m.lastClear} {
		if !at.IsZero() && now.Sub(at) <= eraseMarkTTL && !at.Add(eraseSlack).Before(startedAt) {
			return true
		}
	}
	return false
}

// setClock replaces the clock, for tests.
func (m *eraseMarks) setClock(now func() time.Time) {
	m.mu.Lock()
	m.now = now
	m.mu.Unlock()
}
