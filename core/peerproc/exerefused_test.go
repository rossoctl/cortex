package peerproc

import (
	"errors"
	"testing"
)

// The first refusal is the one kept: every later one says the same, and replacing it
// would move the time the report gives for when naming stopped.
func TestNoteExeRefused_KeepsTheFirst(t *testing.T) {
	resetExeRefused()
	t.Cleanup(resetExeRefused)
	if _, ok := ExeRefused(); ok {
		t.Fatal("a refusal before any was noted")
	}
	first := errors.New("operation not permitted")
	noteExeRefused(41, first, "allow it")
	noteExeRefused(42, errors.New("later"), "other advice")
	r, ok := ExeRefused()
	if !ok || r.PID != 41 || !errors.Is(r.Err, first) || r.Advice != "allow it" || r.At.IsZero() {
		t.Fatalf("ExeRefused() = %+v, %v; want pid 41's refusal, with its advice and a time", r, ok)
	}
}
