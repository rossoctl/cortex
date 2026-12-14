package timeline

import (
	"testing"

	"github.com/rossoctl/cortex/core/session/toolpair"
)

// TestLostForFailsClosedOnAnUnknownReason is the guard on the mapping's DIRECTION.
//
// lostFor used to name the no-result reasons, so a reason added to toolpair later matched none
// of them and read as "not lost" — and a call that ended without a result then rendered as
// still running, forever, on a pane whose job is showing what finished. Deriving it from HasEnd
// inverts that: an unknown reason is lost until someone says otherwise. A future reason must
// not need an edit here, and this test fails if the derivation goes back to a list.
func TestLostForFailsClosedOnAnUnknownReason(t *testing.T) {
	// hasResult is irrelevant to every reason but ReasonStranded, so the unknown-reason guard
	// asserts both ways: a new reason must read as lost whether or not a result arrived.
	for _, hasResult := range []bool{false, true} {
		if !lostFor(toolpair.EndReason("some_reason_added_later"), hasResult) {
			t.Errorf("lostFor(unknown, hasResult=%v) = false, want true: an unrecognised reason must read as lost, not as open", hasResult)
		}
		// The zero reason is the one exception: still open is not a kind of loss.
		if lostFor("", hasResult) {
			t.Errorf(`lostFor("", hasResult=%v) = true, want false: an open call has no end at all`, hasResult)
		}
		for _, r := range []toolpair.EndReason{toolpair.ReasonResult, toolpair.ReasonBackground} {
			if lostFor(r, hasResult) {
				t.Errorf("lostFor(%q, hasResult=%v) = true, want false: it carries an end", r, hasResult)
			}
		}
		for _, r := range []toolpair.EndReason{toolpair.ReasonEndedRun, toolpair.ReasonStopped, toolpair.ReasonAbandoned} {
			if !lostFor(r, hasResult) {
				t.Errorf("lostFor(%q, hasResult=%v) = false, want true", r, hasResult)
			}
		}
	}
}

// TestLostForStrandedTurnsOnTheResult pins the one reason where HasEnd cannot answer alone.
//
// A stranded call has an end — the failed dial — whatever happened to its result, so HasEnd says
// "not lost" for both. But Tool.Lost means NO RESULT, which is what agentop decodes: its status
// cell tests Lost and otherwise falls through to "ok". Without this split, a call the agent
// finished and never reported back would display as successful.
//
// Mutation check: make lostFor ignore hasResult for ReasonStranded and the first case fails.
func TestLostForStrandedTurnsOnTheResult(t *testing.T) {
	if !lostFor(toolpair.ReasonStranded, false) {
		t.Error("lostFor(stranded, no result) = false, want true: no result arrived, which is what Lost states — agentop would otherwise show it as ok")
	}
	if lostFor(toolpair.ReasonStranded, true) {
		t.Error("lostFor(stranded, late result) = true, want false: a result did arrive; the duration still ends at the dial, and resultSeq carries the result's existence")
	}
}
