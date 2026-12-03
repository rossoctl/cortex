package session

import (
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/model"
)

// listedNoRecord is id's NoRecord in s's list, and whether s lists id.
func listedNoRecord(s *Store, id string) (noRecord, found bool) {
	for _, sum := range s.ListSessions() {
		if sum.ID == id {
			return sum.NoRecord, true
		}
	}
	return false, false
}

// The opt-out is sticky per session id (#1923), not per store entry: when the entry is evicted
// and the session comes back unflagged (claude --continue, with no header), the new entry is
// still listed as not recorded. A DELETE turns recording back on; a CLEAR does too.
func TestNoRecord_StickyPerSessionIDAcrossEntries(t *testing.T) {
	s := New(time.Hour, 0, 1) // one session: the next one evicts the first
	defer s.Close()
	s.Append("s1", model.SessionEvent{Phase: model.SessionRequest, NoRecord: true})
	s.Append("s2", model.SessionEvent{Phase: model.SessionRequest}) // evicts s1
	s.Append("s1", model.SessionEvent{Phase: model.SessionRequest}) // continued, unflagged
	if noRec, found := listedNoRecord(s, "s1"); !found || !noRec {
		t.Fatalf("s1 after eviction: listed %v, NoRecord %v; want it listed as not recorded", found, noRec)
	}
	s.Delete("s1")
	s.Append("s1", model.SessionEvent{Phase: model.SessionRequest})
	if noRec, _ := listedNoRecord(s, "s1"); noRec {
		t.Fatal("s1 after a DELETE is still listed as not recorded")
	}

	s.MarkNoRecord("s3") // praxis mode, before the entry exists
	s.Append("s3", model.SessionEvent{Phase: model.SessionRequest})
	if noRec, _ := listedNoRecord(s, "s3"); !noRec {
		t.Fatal("s3, marked before its entry existed, is not listed as not recorded")
	}
	s.Clear()
	s.Append("s3", model.SessionEvent{Phase: model.SessionRequest})
	if noRec, _ := listedNoRecord(s, "s3"); noRec {
		t.Fatal("s3 after a CLEAR is still listed as not recorded")
	}
}

// After a restart the store remembers nothing, so it asks the archive, whose marker keeps the
// opt-out on disk (MarkKeeper). A session the archive does not mark is not listed as withheld.
func TestNoRecord_ANewEntryShowsTheArchivesMark(t *testing.T) {
	s := New(time.Hour, 0, 0)
	defer s.Close()
	s.AddRecorder(&markKeeper{marked: map[string]bool{"s1": true}})
	s.Append("s1", model.SessionEvent{Phase: model.SessionRequest})
	s.Append("s2", model.SessionEvent{Phase: model.SessionRequest})
	if noRec, _ := listedNoRecord(s, "s1"); !noRec {
		t.Fatal("s1, marked in the archive, is not listed as not recorded")
	}
	if noRec, _ := listedNoRecord(s, "s2"); noRec {
		t.Fatal("s2, not marked anywhere, is listed as not recorded")
	}
}

// The own-session rule holds for the sticky mark: a flag on a shared bucket (where a fallback-filed
// request lands) never makes any id sticky, and an unflagged event never does either. So a
// request that named no session cannot keep another session out of the archive.
func TestNoRecord_OnlyAnOwnFlagMakesAnIDSticky(t *testing.T) {
	s := New(time.Hour, 0, 1)
	defer s.Close()
	pending := PendingSessionID("claude-code")
	s.Append(DefaultSessionID, model.SessionEvent{Phase: model.SessionRequest, NoRecord: true})
	s.Append(pending, model.SessionEvent{Phase: model.SessionRequest, NoRecord: true})
	s.Append("s1", model.SessionEvent{Phase: model.SessionRequest})
	s.Append("s2", model.SessionEvent{Phase: model.SessionRequest}) // evicts s1
	s.Append("s1", model.SessionEvent{Phase: model.SessionRequest})
	s.Append(DefaultSessionID, model.SessionEvent{Phase: model.SessionRequest})
	for _, sum := range s.ListSessions() {
		if sum.NoRecord {
			t.Fatalf("%s is listed as not recorded", sum.ID)
		}
	}
	s.mu.RLock()
	n := len(s.withheld)
	s.mu.RUnlock()
	if n != 0 {
		t.Fatalf("the store holds %d sticky marks, want none", n)
	}
}

// A rename moves the store's sticky mark with the session: the new id stays withheld after its
// entry is evicted, and the store no longer marks the old id. (Where the archive keeps history
// under the old id, a refused or partial rename, it also keeps its mark there, and the list shows
// that through MarkKeeper.)
func TestNoRecord_ARenameMovesTheStickyMark(t *testing.T) {
	s := New(time.Hour, 0, 1)
	defer s.Close()
	s.Append("s1", model.SessionEvent{Phase: model.SessionRequest, NoRecord: true})
	s.Rekey("s1", "s9")
	s.Append("s2", model.SessionEvent{Phase: model.SessionRequest}) // evicts s9
	s.Append("s9", model.SessionEvent{Phase: model.SessionRequest})
	if noRec, _ := listedNoRecord(s, "s9"); !noRec {
		t.Fatal("s9, renamed from a withheld session, is not listed as not recorded")
	}
	s.Append("s1", model.SessionEvent{Phase: model.SessionRequest})
	if noRec, _ := listedNoRecord(s, "s1"); noRec {
		t.Fatal("s1, the old id, is still marked by the store")
	}
}

// markKeeper is a Recorder that also implements MarkKeeper, as the archive does.
type markKeeper struct{ marked map[string]bool }

func (m *markKeeper) Record(string, *model.SessionEvent) {}
func (m *markKeeper) Withheld(id string) bool            { return m.marked[id] }
