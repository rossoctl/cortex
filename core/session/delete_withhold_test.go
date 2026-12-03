package session

import (
	"slices"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/model"
)

// opsRecorder records the order in which the store tells it of deletes and withholds.
type opsRecorder struct{ ops []string }

func (r *opsRecorder) Record(string, *model.SessionEvent) {}
func (r *opsRecorder) Deleted(id string)                  { r.ops = append(r.ops, "delete "+id) }
func (r *opsRecorder) Withhold(id string)                 { r.ops = append(r.ops, "withhold "+id) }

func noRecordOf(s *Store, id string) bool {
	for _, sum := range s.ListSessions() {
		if sum.ID == id {
			return sum.NoRecord
		}
	}
	return false
}

// DeleteAndWithhold tells the recorders delete, then withhold, so the archive's mark survives
// the delete; the next entry under the id is marked at once. A plain Delete or a Clear removes
// the archive's mark, and the live mark with it. A shared bucket is only deleted.
func TestDeleteAndWithhold(t *testing.T) {
	s := New(0, 0, 0)
	defer s.Close()
	rec := &opsRecorder{}
	s.AddRecorder(rec)
	ev := model.SessionEvent{At: time.Now(), Phase: model.SessionRequest}
	s.Append("s1", ev)
	if !s.DeleteAndWithhold("s1") {
		t.Fatal("memory held s1, but DeleteAndWithhold says not")
	}
	if want := []string{"delete s1", "withhold s1"}; !slices.Equal(rec.ops, want) {
		t.Fatalf("recorders told %v, want %v", rec.ops, want)
	}
	s.Append("s1", ev)
	if !noRecordOf(s, "s1") {
		t.Fatal("the next entry of s1 is not marked")
	}

	s.Delete("s1")
	s.Append("s1", ev)
	if noRecordOf(s, "s1") {
		t.Fatal("after a plain delete s1 is still marked; the archive records it again")
	}
	s.DeleteAndWithhold("s1")
	s.Clear()
	s.Append("s1", ev)
	if noRecordOf(s, "s1") {
		t.Fatal("after a clear s1 is still marked")
	}

	rec.ops = nil
	s.Append(DefaultSessionID, ev)
	s.DeleteAndWithhold(DefaultSessionID)
	if want := []string{"delete " + DefaultSessionID}; !slices.Equal(rec.ops, want) {
		t.Fatalf("default bucket: recorders told %v, want %v", rec.ops, want)
	}
}
