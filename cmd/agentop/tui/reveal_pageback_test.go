package tui

import (
	"errors"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
)

// revealWalkModel is olderRowModel with a Timeline reveal of seq that waits for the tail
// snapshot of sess-1.
func revealWalkModel(t *testing.T, seq uint64) *model {
	t.Helper()
	m := olderRowModel(t)
	m.revealSeq, m.revealSess = seq, "sess-1"
	return m
}

func tailSnapshot() snapshotLoadedMsg {
	return snapshotLoadedMsg{id: "sess-1", events: pagedEvents(501, 10), olderNotFetched: 500, serverOldest: 1}
}

func assertRevealCleared(t *testing.T, m *model) {
	t.Helper()
	if m.revealSeq != 0 || m.revealSess != "" {
		t.Errorf("reveal = %d/%q, want it cleared", m.revealSeq, m.revealSess)
	}
}

// startWalk delivers the tail snapshot and checks that it started the first page load.
func startWalk(t *testing.T, m *model) {
	t.Helper()
	_, cmd := m.Update(tailSnapshot())
	if cmd == nil {
		t.Fatalf("a reveal older than the tail started no page load (flash %q)", m.flash)
	}
	if st := m.paging["sess-1"]; st == nil || !st.loading {
		t.Fatal("no page load is in flight")
	}
}

// A linked call can carry the same Seq as the target, in its own bucket's numbering. It must
// not take the cursor, and the target is held, so no page loads.
func TestRevealPageBack_LinkedEventSameSeq(t *testing.T) {
	m := revealWalkModel(t, 505)
	own := pagedEvents(501, 10)
	linked := own[4]
	linked.SessionID = "pending:claude-code@1.1"
	linked.Seq = 505
	events := append([]pipeline.SessionEvent{linked}, own...)

	_, cmd := m.Update(snapshotLoadedMsg{id: "sess-1", events: events, olderNotFetched: 500, serverOldest: 1})
	ev := m.selectedEvent()
	if ev == nil || ev.Seq != 505 || ev.SessionID == linked.SessionID {
		t.Fatalf("cursor on %+v, want the session's own event 505", ev)
	}
	assertRevealCleared(t, m)
	if cmd != nil {
		t.Error("a held target started a page load")
	}
}

// Tests 1-3: the reveal pages back one page at a time and lands on its event.
func TestRevealPageBack_WalksToTheTarget(t *testing.T) {
	m := revealWalkModel(t, 100)
	startWalk(t, m)
	if m.flash != loadingOlder {
		t.Errorf("flash = %q, want %q", m.flash, loadingOlder)
	}
	if m.revealSeq != 100 {
		t.Fatalf("reveal = %d during the walk, want 100", m.revealSeq)
	}

	gen := m.paging["sess-1"].wantGen
	_, cmd := m.Update(olderPageLoadedMsg{id: "sess-1", gen: gen, events: pagedEvents(301, 200), serverOldest: 1})
	st := m.paging["sess-1"]
	if cmd == nil || !st.loading || st.wantGen == gen {
		t.Fatalf("a page without the target did not load the next one (cmd %v, loading %v)", cmd != nil, st.loading)
	}
	if m.revealSeq != 100 {
		t.Fatalf("reveal = %d during the walk, want 100", m.revealSeq)
	}

	_, cmd = m.Update(olderPageLoadedMsg{id: "sess-1", gen: st.wantGen, events: pagedEvents(1, 300), serverOldest: 1})
	if ev := m.selectedEvent(); ev == nil || ev.Seq != 100 {
		t.Fatalf("cursor on %+v, want seq 100", ev)
	}
	assertRevealCleared(t, m)
	if m.paging["sess-1"].loading || cmd != nil {
		t.Error("the walk went on after it found the target")
	}
}

// Test 4: the proxy holds nothing older, so the walk does not start.
func TestRevealPageBack_NoLongerHeld(t *testing.T) {
	m := revealWalkModel(t, 100)
	msg := tailSnapshot()
	msg.olderNotFetched = 0
	_, cmd := m.Update(msg)
	if m.flash != "that event is no longer held by the proxy" {
		t.Errorf("flash = %q", m.flash)
	}
	assertRevealCleared(t, m)
	if cmd != nil || m.paging["sess-1"] != nil {
		t.Error("a page load started")
	}
}

// The first older page reports that the proxy's oldest event is newer than the target.
func TestRevealPageBack_ServerOldestPastTheTarget(t *testing.T) {
	m := revealWalkModel(t, 100)
	startWalk(t, m)
	gen := m.paging["sess-1"].wantGen
	_, cmd := m.Update(olderPageLoadedMsg{id: "sess-1", gen: gen, events: pagedEvents(301, 200), serverOldest: 200})
	if m.flash != "that event is no longer held by the proxy" {
		t.Errorf("flash = %q", m.flash)
	}
	assertRevealCleared(t, m)
	if cmd != nil || m.paging["sess-1"].loading {
		t.Error("the walk went past the proxy's oldest event")
	}
}

// Test 5: a failed page ends the walk.
func TestRevealPageBack_FailedPageClearsTheReveal(t *testing.T) {
	m := revealWalkModel(t, 100)
	startWalk(t, m)
	gen := m.paging["sess-1"].wantGen
	m.Update(olderPageFailedMsg{id: "sess-1", gen: gen, err: errors.New("boom")})
	assertRevealCleared(t, m)

	m.eventsTbl.SetCursor(3)
	before := m.eventsTbl.Cursor()
	if _, cmd := m.Update(tailSnapshot()); cmd != nil {
		t.Error("a later snapshot started a page load")
	}
	if got := m.eventsTbl.Cursor(); got != before {
		t.Errorf("a later snapshot moved the cursor from %d to %d", before, got)
	}
}

// Test 6: [G] during the walk ends it.
func TestRevealPageBack_ReturnToTailClearsTheReveal(t *testing.T) {
	m := revealWalkModel(t, 100)
	startWalk(t, m)
	gen := m.paging["sess-1"].wantGen
	m.Update(olderPageLoadedMsg{id: "sess-1", gen: gen, events: pagedEvents(301, 200), serverOldest: 1})
	if m.returnToTail() == nil {
		t.Fatal("returnToTail asked for nothing")
	}
	assertRevealCleared(t, m)
	if _, cmd := m.Update(tailSnapshot()); cmd != nil {
		t.Error("the tail snapshot started a page load")
	}
}

// Test 7: a cursor move during the walk ends it, and the page in flight still lands.
func TestRevealPageBack_CursorMoveClearsTheReveal(t *testing.T) {
	keys := map[string]tea.KeyMsg{
		"down":   {Type: tea.KeyDown},
		"g":      {Type: tea.KeyRunes, Runes: []rune("g")},
		"pgup":   {Type: tea.KeyPgUp},
		"pgdown": {Type: tea.KeyPgDown},
		"b":      {Type: tea.KeyRunes, Runes: []rune("b")},
		"f":      {Type: tea.KeyRunes, Runes: []rune("f")},
	}
	moves := map[string]func(m *model){
		"search step": func(m *model) { eventsSurface{m}.reveal(0) },
	}
	for name, k := range keys {
		moves[name] = func(m *model) { m.handleKey(k) }
	}
	for name, move := range moves {
		t.Run(name, func(t *testing.T) {
			m := revealWalkModel(t, 100)
			startWalk(t, m)
			gen := m.paging["sess-1"].wantGen
			move(m)
			assertRevealCleared(t, m)
			_, cmd := m.Update(olderPageLoadedMsg{id: "sess-1", gen: gen, events: pagedEvents(301, 200), serverOldest: 1})
			if cmd != nil || m.paging["sess-1"].loading {
				t.Error("the walk went on after a cursor move")
			}
		})
	}
}

// Test 8: the target is in a closed subagent block on an older page.
func TestRevealPageBack_OpensTheTargetsBlock(t *testing.T) {
	m := revealWalkModel(t, 350)
	startWalk(t, m)
	page := pagedEvents(301, 200)
	for i := 40; i < 60; i++ {
		page[i].Subagent = "agent-x"
	}
	gen := m.paging["sess-1"].wantGen
	m.Update(olderPageLoadedMsg{id: "sess-1", gen: gen, events: page, serverOldest: 1})
	if !m.subagentOpen["agent-x"] {
		t.Error("the target's block is closed")
	}
	if ev := m.selectedEvent(); ev == nil || ev.Seq != 350 {
		t.Fatalf("cursor on %+v, want seq 350", ev)
	}
	assertRevealCleared(t, m)
}

// Test 9: loadOlderPage refuses, and its message is the only one.
func TestRevealPageBack_ProxyTooOld(t *testing.T) {
	m := revealWalkModel(t, 100)
	msg := tailSnapshot()
	for i := range msg.events {
		msg.events[i].Seq = 0
	}
	_, cmd := m.Update(msg)
	if m.flash != "this proxy is too old to page back" {
		t.Errorf("flash = %q", m.flash)
	}
	assertRevealCleared(t, m)
	if cmd != nil || m.paging["sess-1"] != nil {
		t.Error("a page load started")
	}
}

// A held target that the view does not show is not an old event.
func TestRevealPageBack_HeldButNotShown(t *testing.T) {
	m := revealWalkModel(t, 999)
	if _, cmd := m.Update(tailSnapshot()); cmd != nil {
		t.Error("a page load started")
	}
	if m.flash != "that event is not shown in this view" {
		t.Errorf("flash = %q", m.flash)
	}
	assertRevealCleared(t, m)
}

// A page that applyOlderPage refuses ends the walk and keeps its message: asking again with
// the same cursor gets the same page.
func TestRevealPageBack_RefusedPageEndsTheWalk(t *testing.T) {
	for _, tc := range []struct {
		name  string
		page  []pipeline.SessionEvent
		flash string
	}{
		// A re-created session answers with its new tail: low Seq, later timestamps.
		{"session restarted", pagedEventsAt(1, 200, pagingEpoch.Add(time.Hour)), "session restarted — [G] for the tail"},
		{"empty page", nil, "at the beginning of the session"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := revealWalkModel(t, 100)
			startWalk(t, m)
			gen := m.paging["sess-1"].wantGen
			_, cmd := m.Update(olderPageLoadedMsg{id: "sess-1", gen: gen, events: tc.page, serverOldest: 1})
			if cmd != nil {
				t.Error("a refused page started another page load")
			}
			if m.flash != tc.flash {
				t.Errorf("flash = %q, want %q", m.flash, tc.flash)
			}
			assertRevealCleared(t, m)
		})
	}
}

// A page from a superseded request leaves the walk to the request in flight.
func TestRevealPageBack_StalePageKeepsTheWalk(t *testing.T) {
	m := revealWalkModel(t, 100)
	startWalk(t, m)
	gen := m.paging["sess-1"].wantGen
	if _, cmd := m.Update(olderPageLoadedMsg{id: "sess-1", gen: gen - 1, events: pagedEvents(301, 200), serverOldest: 1}); cmd != nil {
		t.Error("a stale page started a page load")
	}
	if m.revealSeq != 100 || !m.paging["sess-1"].loading {
		t.Fatalf("a stale page ended the walk (reveal %d)", m.revealSeq)
	}
	m.Update(olderPageLoadedMsg{id: "sess-1", gen: gen, events: pagedEvents(1, 500), serverOldest: 1})
	if ev := m.selectedEvent(); ev == nil || ev.Seq != 100 {
		t.Fatalf("cursor on %+v, want seq 100", ev)
	}
}

// A failed page from a superseded request leaves the walk to the request in flight.
func TestRevealPageBack_StaleFailureKeepsTheWalk(t *testing.T) {
	m := revealWalkModel(t, 100)
	startWalk(t, m)
	gen := m.paging["sess-1"].wantGen
	m.Update(olderPageFailedMsg{id: "sess-1", gen: gen - 1, err: errors.New("boom")})
	if m.revealSeq != 100 || !m.paging["sess-1"].loading {
		t.Fatalf("a stale failure ended the walk (reveal %d)", m.revealSeq)
	}
	m.Update(olderPageLoadedMsg{id: "sess-1", gen: gen, events: pagedEvents(1, 500), serverOldest: 1})
	if ev := m.selectedEvent(); ev == nil || ev.Seq != 100 {
		t.Fatalf("cursor on %+v, want seq 100", ev)
	}
}

// A second Timeline enter on an event the walk already loaded lands at once. The tail snapshot
// that the enter also asks for must not take that event away again.
func TestRevealPageBack_SecondEnterKeepsThePagedEvent(t *testing.T) {
	m := revealWalkModel(t, 100)
	m.sessions = []session.SessionSummary{{ID: "sess-1"}}
	startWalk(t, m)
	gen := m.paging["sess-1"].wantGen
	m.Update(olderPageLoadedMsg{id: "sess-1", gen: gen, events: pagedEvents(1, 500), serverOldest: 1})
	if ev := m.selectedEvent(); ev == nil || ev.Seq != 100 {
		t.Fatalf("first enter: cursor on %+v, want seq 100", ev)
	}

	if asksForSnapshot(m.openEventsAtSeq("sess-1", 150)) {
		m.Update(tailSnapshot()) // what the request would deliver
	}
	if ev := m.selectedEvent(); ev == nil || ev.Seq != 150 {
		t.Fatalf("second enter: cursor on %+v, want seq 150", ev)
	}
}

// asksForSnapshot runs cmd against the unreachable test client and reports whether one of its
// requests was the snapshot of sess-1.
func asksForSnapshot(cmd tea.Cmd) bool {
	if cmd == nil {
		return false
	}
	switch msg := cmd().(type) {
	case tea.BatchMsg:
		for _, c := range msg {
			if asksForSnapshot(c) {
				return true
			}
		}
	case errMsg:
		return msg.where == "snapshot sess-1"
	}
	return false
}
