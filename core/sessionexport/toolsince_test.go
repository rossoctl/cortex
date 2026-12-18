package sessionexport

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/session/toolpair"
)

// TestWalk_SinceDropsCallsBelowTheFloor is T33, and it is a consequence of Option A rather than
// code written for it — which is why it needs its own test.
//
// Walk STOPS at the first event below a since floor (see Walk's note on why stopping beats
// filtering), so the slice the pairing receives is the session's TAIL. A call whose asking
// response fell below the floor therefore has no start in that slice, and T29 requires every
// record carry one. The pairing's own forward walk handles this correctly without being told:
// a result with no matching call in the window closes nothing, so no record is emitted.
//
// WHAT THIS GUARDS AGAINST is the opposite outcome — a record built from a result alone, carrying
// a zero startedAt. That would place a call at year 1 on a timeline, which is worse than its
// absence, and it is exactly what a projection written to "emit a record per result" would do.
func TestWalk_SinceDropsCallsBelowTheFloor(t *testing.T) {
	a := toolArchive(t)
	// The fixture's turns run at tcBase, +10s and +20s. A floor inside the last turn leaves that
	// turn's result-carrying request in the window while its asking response sits below.
	floor := tcBase.Add(15 * time.Second)

	var buf strings.Builder
	stats, err := Walk(a, NewToolCallWriter(&buf), Filter{Since: floor, ToolNameKey: testKey(t)})
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	if stats.Records == 0 {
		t.Fatal("the floor dropped the whole session; this test needs events above it")
	}
	for _, line := range strings.Split(strings.TrimRight(buf.String(), "\n"), "\n") {
		if !strings.Contains(line, `"kind":"`+ToolCallKind+`"`) {
			continue
		}
		var r ToolCallRecord
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("toolCall line does not decode: %v", err)
		}
		// T29: every exported record is placeable. A record whose start fell below the floor
		// must not appear at all rather than appear with a zero or pre-floor start.
		if r.StartedAt.IsZero() {
			t.Errorf("a record carries a zero startedAt — built from a result whose call was "+
				"below the floor:\n%s", line)
		}
		if r.StartedAt.Before(floor) {
			t.Errorf("a record starts at %s, below the since floor %s: its asking response was "+
				"not in the window, so it should not have been exported\n%s",
				r.StartedAt, floor, line)
		}
	}
}

// TestWalk_ToolCallWriteErrorSurfaces: a write failure on a toolCall line must reach the caller,
// the way an event line's does. Walk's contract is that a failed walk returns an error and its
// stats report what was carried up to it — which is what lets handleExport tell a failure before
// the first record from one after it.
func TestWalk_ToolCallWriteErrorSurfaces(t *testing.T) {
	a := toolArchive(t)
	// Past the event records (the fixture writes 12) and into the toolCall ones, so the failure
	// lands on a line this PR added rather than on one the existing tests already cover.
	w := NewToolCallWriter(&failAfter{w: io.Discard, remain: 13})
	_, err := Walk(a, w, Filter{ToolNameKey: testKey(t)})
	if err == nil {
		t.Fatal("Walk returned nil on a failing writer: a truncated export would read as whole")
	}
}

// TestWalk_SinceNeverLabelsAMidSessionTurnAsFirst is T24's meaning, and the bug it guards is
// one this PR shipped twice.
//
// `gapKind: "first"` means THE AGENT'S FIRST TURN, and T24 reserves an absent `gapMs` for
// exactly that case. But turnTables only sees the events the walk handed it, and that slice
// starts mid-session in three ways: a `--since` floor stops the read, maxPairedEvents drops the
// oldest events, and a pruned archive simply has no older segments. In each one an agent's
// first IN-WINDOW turn looked like its first turn ever, so a call that had been waiting on a
// tool for eight seconds exported as the start of the session with no gap at all.
//
// That breaks two things a consumer reasonably does: counting agents per session from `first`,
// and building a duty cycle from a `--since` export — which is the common case, not the corner.
// It also makes the export non-reproducible, since the same call answers differently depending
// on the window.
func TestWalk_SinceNeverLabelsAMidSessionTurnAsFirst(t *testing.T) {
	a := toolArchive(t)
	floor := tcBase.Add(5 * time.Second)

	var buf strings.Builder
	if _, err := Walk(a, NewToolCallWriter(&buf), Filter{Since: floor, ToolNameKey: testKey(t)}); err != nil {
		t.Fatalf("Walk: %v", err)
	}
	var seen int
	for _, line := range strings.Split(strings.TrimRight(buf.String(), "\n"), "\n") {
		if !strings.Contains(line, `"kind":"`+ToolCallKind+`"`) {
			continue
		}
		var r ToolCallRecord
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("toolCall line does not decode: %v", err)
		}
		seen++
		if r.GapKind == GapFirst {
			t.Errorf("a floored export labelled callSeq %d as the agent's first turn: the "+
				"slice starts mid-session, so this agent may have been working for hours\n%s",
				r.CallSeq, line)
		}
	}
	if seen == 0 {
		t.Fatal("no toolCall records above the floor; this test needs some")
	}
}

// TestWalk_EventBoundAlsoSuppressesFirst covers the second of the three ways a slice can start
// mid-session, which the --since test does not reach.
//
// The event bound drops a session's OLDEST events, so the same "no predecessor in this slice"
// condition arises with no filter set at all — and it arrives beside a truncation marker, so a
// consumer can see that the export was capped. Both facts are asserted here because the fix was
// written against one trigger (`--since`) and has to hold for all three.
func TestWalk_EventBoundAlsoSuppressesFirst(t *testing.T) {
	// Shrink the bound for this test only; the fixture holds 12 events.
	t.Cleanup(func(old int) func() { return func() { maxPairedEvents = old } }(maxPairedEvents))
	maxPairedEvents = 6

	var buf strings.Builder
	stats, err := Walk(toolArchive(t), NewToolCallWriter(&buf), Filter{ToolNameKey: testKey(t)})
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	if stats.Truncated == 0 {
		t.Fatal("the bound did not fire; this test needs it to")
	}
	var calls, markers int
	for _, line := range strings.Split(strings.TrimRight(buf.String(), "\n"), "\n") {
		switch {
		case strings.Contains(line, `"kind":"`+MarkerKind+`"`):
			markers++
			if !strings.Contains(line, `"droppedEvents"`) {
				t.Errorf("marker does not report dropped events: %s", line)
			}
		case strings.Contains(line, `"kind":"`+ToolCallKind+`"`):
			calls++
			var r ToolCallRecord
			if err := json.Unmarshal([]byte(line), &r); err != nil {
				t.Fatalf("toolCall line does not decode: %v", err)
			}
			if r.GapKind == GapFirst {
				t.Errorf("callSeq %d labelled first under the event bound: the oldest events "+
					"were dropped, so this is not the agent's first turn\n%s", r.CallSeq, line)
			}
		}
	}
	if markers == 0 {
		t.Error("no truncation marker: a capped session must say so in band")
	}
	if calls == 0 {
		t.Error("no toolCall records survived the bound; this test needs some")
	}
}

// TestTurnTables_OverlappingRequestDoesNotInflateTheNextGap is the request-order hazard.
//
// res.Turns is in REQUEST order, and a client can have two requests of one agent in flight, so
// a turn later in that order can finish EARLIER. Tracking "the last end seen" let a short
// overlapping request replace a later end with an earlier one, and the next turn's gap absorbed
// the difference as phantom idle time — the direction that matters, since a duty cycle built on
// `user` gaps would read idleness that never happened.
//
// Fixture: A runs 0-10s, B runs 1-2s (overlapping, finishing first), C asks at 11s. C's real
// idle interval is 1s — from A's end at 10s — not 9s from B's end at 2s.
func TestTurnTables_OverlappingRequestDoesNotInflateTheNextGap(t *testing.T) {
	at := func(s int) time.Time { return tcBase.Add(time.Duration(s) * time.Second) }
	req := func(seq uint64, start time.Time) *model.SessionEvent {
		return &model.SessionEvent{
			Seq: seq, At: start, Direction: model.Outbound, Phase: model.SessionRequest,
			Inference: &model.InferenceExtension{AgentRole: model.AgentRoleMain},
		}
	}
	resp := func(seq uint64, dur time.Duration) *model.SessionEvent {
		return &model.SessionEvent{
			Seq: seq, Direction: model.Outbound, Phase: model.SessionResponse, Duration: dur,
			Inference: &model.InferenceExtension{AgentRole: model.AgentRoleMain},
		}
	}
	res := toolpair.Result{Turns: []toolpair.Turn{
		// A: asks at 0s, response takes 10s → ends at 10s.
		{Req: req(1, at(0)), Resp: resp(2, 10*time.Second), Agent: toolpair.MainAgent},
		// B: asks at 1s, response takes 1s → ends at 2s. Later in request order, earlier end.
		{Req: req(3, at(1)), Resp: resp(4, 1*time.Second), Agent: toolpair.MainAgent},
		// C: asks at 11s. Its gap runs from A's end (10s), so 1s.
		{Req: req(5, at(11)), Resp: resp(6, 1*time.Second), Agent: toolpair.MainAgent},
	}}

	_, gaps := turnTables(res, true)
	g, ok := gaps[6]
	if !ok || g.ms == nil {
		t.Fatalf("no gap recorded for the third turn: %+v", g)
	}
	if *g.ms != 1000 {
		t.Errorf("gapMs = %d, want 1000: the overlapping request's earlier end replaced the "+
			"later one, so the gap absorbed %dms of idleness that never happened",
			*g.ms, *g.ms-1000)
	}
}

// TestProjectToolCalls_FirstOnlyWhenTheSliceStartsAtSeqOne pins the rule directly, both ways:
// a slice that starts at the session's start still reports `first`, and one that does not
// reports neither field.
func TestProjectToolCalls_FirstOnlyWhenTheSliceStartsAtSeqOne(t *testing.T) {
	full := toolSession(
		[]model.InferenceToolCall{{ID: "t1", Name: "Bash"}},
		[]model.InferenceToolResult{{ToolUseID: "t1", Content: "ok"}},
	)
	if full[0].Seq != 1 {
		t.Fatalf("fixture starts at seq %d, want 1", full[0].Seq)
	}
	recs, _ := projectToolCalls(full, "s", testKey(t))
	if len(recs) != 1 || recs[0].GapKind != GapFirst {
		t.Fatalf("a slice from seq 1 must still report first: %+v", recs)
	}

	// The same events renumbered so the slice starts above 1, as a floored or pruned read does.
	mid := toolSession(
		[]model.InferenceToolCall{{ID: "t1", Name: "Bash"}},
		[]model.InferenceToolResult{{ToolUseID: "t1", Content: "ok"}},
	)
	for i := range mid {
		mid[i].Seq += 100
	}
	recs, _ = projectToolCalls(mid, "s", testKey(t))
	if len(recs) != 1 {
		t.Fatalf("got %d records, want 1", len(recs))
	}
	if recs[0].GapKind != "" {
		t.Errorf("gapKind = %q for a slice starting at seq %d, want absent",
			recs[0].GapKind, mid[0].Seq)
	}
	if recs[0].GapMs != nil {
		t.Errorf("gapMs = %v for a mid-session slice, want absent", *recs[0].GapMs)
	}
}

// TestTurnTables_GapKindFollowsThePreviousResponse: a failed response opens a `failed` gap, or
// `rateLimited` for a 429, so a stall never reads as a person's wait. Tools that ran outrank the
// failure, since the agent was running them.
func TestTurnTables_GapKindFollowsThePreviousResponse(t *testing.T) {
	asks := &model.InferenceExtension{ToolCalls: []model.InferenceToolCall{{ID: "t1", Name: "Bash"}}}
	stopped := &model.EventError{Kind: "client_canceled"}
	// The asking request is seq 2, its response 5 and the next request 6. result is the seq a
	// tool's result came back on: 6 is the next request, 3 a request sent while the reply still
	// streamed, 1 or 2 an earlier call's result under a reused tool id, and 0 none.
	for _, tc := range []struct {
		name    string
		prev    model.SessionEvent
		result  uint64
		wantGap GapKind
	}{
		{"an answer", model.SessionEvent{StatusCode: 200}, 0, GapUser},
		{"a tool request", model.SessionEvent{StatusCode: 200, Inference: asks}, 6, GapTool},
		{"a 429", model.SessionEvent{StatusCode: 429}, 0, GapRateLimited},
		{"a 429 that asked for tools", model.SessionEvent{StatusCode: 429, Inference: asks}, 0, GapRateLimited},
		{"a 500", model.SessionEvent{StatusCode: 500}, 0, GapFailed},
		{"a denial", model.SessionEvent{Phase: model.SessionDenied, StatusCode: 403, Error: &model.EventError{Kind: "policy"}}, 0, GapFailed},
		{"a cut stream", model.SessionEvent{StatusCode: 200, Error: &model.EventError{Kind: "upstream_error"}}, 0, GapFailed},
		{"a Responses reply that ended failed", model.SessionEvent{StatusCode: 200, Inference: &model.InferenceExtension{FinishReason: "failed"}}, 0, GapFailed},
		{"a failed tool request whose tool ran", model.SessionEvent{StatusCode: 500, Inference: asks}, 6, GapTool},
		{"a failed tool request whose tool ran mid-stream", model.SessionEvent{StatusCode: 200, Error: &model.EventError{Kind: "upstream_error"}, Inference: asks}, 3, GapTool},
		{"a failed tool request whose tool did not run", model.SessionEvent{StatusCode: 500, Inference: asks}, 0, GapFailed},
		{"a failed tool request with an earlier call's result", model.SessionEvent{StatusCode: 500, Inference: asks}, 1, GapFailed},
		{"a failed tool request whose result rode in the asking request", model.SessionEvent{StatusCode: 500, Inference: asks}, 2, GapFailed},
		{"a reply the person stopped", model.SessionEvent{StatusCode: 200, Error: stopped}, 0, GapUser},
		{"a request the client abandoned", model.SessionEvent{StatusCode: 499, Error: stopped}, 0, GapUser},
		{"an interrupted Codex turn", model.SessionEvent{StatusCode: 200, Error: &model.EventError{Kind: model.ErrorKindTurnInterrupted}}, 0, GapUser},
		{"a cancelled Responses reply that asked for tools", model.SessionEvent{StatusCode: 200, Inference: &model.InferenceExtension{FinishReason: "cancelled", ToolCalls: asks.ToolCalls}}, 0, GapUser},
		{"a stopped tool request whose tool did not run", model.SessionEvent{StatusCode: 200, Error: stopped, Inference: asks}, 0, GapUser},
		{"a stopped tool request whose tool ran", model.SessionEvent{StatusCode: 200, Error: stopped, Inference: asks}, 6, GapTool},
		{"a stream that ended with no finish reason", model.SessionEvent{StatusCode: 200, Inference: &model.InferenceExtension{StreamedResponse: true}}, 0, GapFailed},
		{"an unfinished stream that asked for tools", model.SessionEvent{StatusCode: 200, Inference: &model.InferenceExtension{StreamedResponse: true, ToolCalls: asks.ToolCalls}}, 0, GapFailed},
		{"an unfinished stream whose tools ran", model.SessionEvent{StatusCode: 200, Inference: &model.InferenceExtension{StreamedResponse: true, ToolCalls: asks.ToolCalls}}, 6, GapTool},
		{"a stream the person stopped", model.SessionEvent{StatusCode: 200, Error: stopped, Inference: &model.InferenceExtension{StreamedResponse: true}}, 0, GapUser},
		{"a buffered reply with no finish reason", model.SessionEvent{StatusCode: 200, Inference: &model.InferenceExtension{}}, 0, GapUser},
		{"a finished stream", model.SessionEvent{StatusCode: 200, Inference: &model.InferenceExtension{StreamedResponse: true, FinishReason: "end_turn"}}, 0, GapUser},
	} {
		at := func(s int) time.Time { return tcBase.Add(time.Duration(s) * time.Second) }
		prev := tc.prev
		prev.Seq, prev.Direction, prev.Duration = 5, model.Outbound, time.Second
		if prev.Phase == 0 {
			prev.Phase = model.SessionResponse
		}
		req := func(seq uint64, s int) *model.SessionEvent {
			return &model.SessionEvent{Seq: seq, At: at(s), Direction: model.Outbound, Phase: model.SessionRequest,
				Inference: &model.InferenceExtension{AgentRole: model.AgentRoleMain}}
		}
		res := toolpair.Result{Turns: []toolpair.Turn{
			{Req: req(2, 0), Resp: &prev, Agent: toolpair.MainAgent},
			{Req: req(6, 5), Resp: &model.SessionEvent{Seq: 7, Direction: model.Outbound, Phase: model.SessionResponse}, Agent: toolpair.MainAgent},
		}}
		if tc.result != 0 {
			res.Calls = []toolpair.Call{{CallSeq: 5, ResultSeq: tc.result}}
		}
		_, gaps := turnTables(res, true)
		if got := gaps[7].kind; got != tc.wantGap {
			t.Errorf("after %s: gapKind = %q, want %q", tc.name, got, tc.wantGap)
		}
	}
}

// TestTurnTables_AFailureLabelsOnlyItsOwnAgentsGap: a subagent's 429 leaves the main agent's gap
// as it was, since a gap is classified by the same agent's previous response.
func TestTurnTables_AFailureLabelsOnlyItsOwnAgentsGap(t *testing.T) {
	at := func(s int) time.Time { return tcBase.Add(time.Duration(s) * time.Second) }
	ev := func(seq uint64, s int, phase model.SessionPhase, status int) *model.SessionEvent {
		return &model.SessionEvent{Seq: seq, At: at(s), Direction: model.Outbound, Phase: phase, StatusCode: status,
			Inference: &model.InferenceExtension{AgentRole: model.AgentRoleMain}}
	}
	res := toolpair.Result{Turns: []toolpair.Turn{
		{Req: ev(1, 0, model.SessionRequest, 0), Resp: ev(2, 1, model.SessionResponse, 200), Agent: toolpair.MainAgent},
		{Req: ev(3, 2, model.SessionRequest, 0), Resp: ev(4, 3, model.SessionResponse, 429), Agent: "sub"},
		{Req: ev(5, 9, model.SessionRequest, 0), Resp: ev(6, 10, model.SessionResponse, 200), Agent: toolpair.MainAgent},
	}}
	_, gaps := turnTables(res, true)
	if got := gaps[6].kind; got != GapUser {
		t.Errorf("main agent's gap = %q after its own answer, want user despite the subagent's 429", got)
	}
}

// TestTurnTables_AStreamingRequestWithNoFinishReasonFailed: a request that asked for a stream and
// got a reply with no finish reason did not finish, even when the reply came buffered.
func TestTurnTables_AStreamingRequestWithNoFinishReasonFailed(t *testing.T) {
	at := func(s int) time.Time { return tcBase.Add(time.Duration(s) * time.Second) }
	ev := func(seq uint64, s int, phase model.SessionPhase, inf *model.InferenceExtension) *model.SessionEvent {
		return &model.SessionEvent{Seq: seq, At: at(s), Direction: model.Outbound, Phase: phase, StatusCode: 200, Inference: inf}
	}
	main := func(stream bool) *model.InferenceExtension {
		return &model.InferenceExtension{AgentRole: model.AgentRoleMain, Stream: stream}
	}
	res := toolpair.Result{Turns: []toolpair.Turn{
		{Req: ev(1, 0, model.SessionRequest, main(true)), Resp: ev(2, 1, model.SessionResponse, &model.InferenceExtension{}), Agent: toolpair.MainAgent},
		{Req: ev(3, 5, model.SessionRequest, main(false)), Resp: ev(4, 6, model.SessionResponse, &model.InferenceExtension{FinishReason: "end_turn"}), Agent: toolpair.MainAgent},
	}}
	_, gaps := turnTables(res, true)
	if got := gaps[4].kind; got != GapFailed {
		t.Errorf("gapKind = %q after a streaming request's unfinished reply, want failed", got)
	}
}
