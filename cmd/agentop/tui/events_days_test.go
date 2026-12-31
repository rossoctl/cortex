package tui

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/rossoctl/cortex/core/pipeline"
)

// est is the zone the day tests' timestamps carry, as a laptop's events do.
var est = time.FixedZone("EST", -5*3600)

// dayNow is the tests' clock: Dec 8 2026, the day the last fixture row is on.
func dayNow() time.Time { return time.Date(2026, time.December, 8, 14, 0, 0, 0, est) }

// dayReq is a request row at the given time, in est.
func dayReq(id string, mo time.Month, d, h, mi int) pipeline.SessionEvent {
	return pipeline.SessionEvent{
		Direction: pipeline.Outbound, Phase: pipeline.SessionRequest, Host: "h", RequestID: id,
		At: time.Date(2026, mo, d, h, mi, 0, 0, est),
	}
}

// newDayModel is the events pane over events, with the clock at dayNow.
func newDayModel(t *testing.T, events ...pipeline.SessionEvent) *model {
	t.Helper()
	m := newSearchEventsModel(t)
	m.now = dayNow
	m.events["s"] = events
	m.rebuildEventsTable()
	return m
}

// rowShape names each rendered row: a separator by its text, a header by "header", and an
// exchange by its request id.
func rowShape(m *model) []string {
	var out []string
	for i, vr := range m.visibleRows {
		switch {
		case m.dayRows[i]:
			out = append(out, m.eventsTbl.Rows()[i][0])
		case m.headerRows[i] != nil:
			out = append(out, "header "+m.headerRows[i].id)
		case vr.event != nil:
			out = append(out, vr.event.RequestID)
		default:
			out = append(out, "?")
		}
	}
	return out
}

// The case that asked for this: 13:44 on Nov 24 and 13:44 on Dec 8 read the same in the TIME
// column. A session that spans days opens each day with a separator, the first day included.
func TestDays_ASeparatorOpensEachDay(t *testing.T) {
	m := newDayModel(t,
		dayReq("n1", time.November, 24, 13, 40),
		dayReq("n2", time.November, 24, 13, 44),
		dayReq("d1", time.December, 8, 13, 44),
	)
	want := []string{"── Tue Nov 24 ──", "n1", "n2", "── Tue Dec 8 ──", "d1"}
	if got := rowShape(m); !slices.Equal(got, want) {
		t.Fatalf("rows = %q, want %q", got, want)
	}
	kinds := m.eventRowKinds(len(m.eventsTbl.Rows()))
	if kinds[0] != eventRowDay || kinds[3] != eventRowDay || kinds[1] == eventRowDay {
		t.Errorf("kinds = %v, want the separators at 0 and 3", kinds)
	}
}

// A session on one day gets no extra row: the separator answers a question it does not raise.
func TestDays_OneDayHasNoSeparator(t *testing.T) {
	m := newDayModel(t,
		dayReq("a", time.December, 8, 9, 0),
		dayReq("b", time.December, 8, 13, 0),
	)
	if got, want := rowShape(m), []string{"a", "b"}; !slices.Equal(got, want) {
		t.Fatalf("rows = %q, want %q", got, want)
	}
	if m.dayRows != nil {
		t.Errorf("dayRows = %v, want none", m.dayRows)
	}
}

// A sort ranks the rows, so a date between two of them would claim an order they do not have.
func TestDays_SortDropsTheSeparators(t *testing.T) {
	m := newDayModel(t,
		dayReq("n1", time.November, 24, 13, 40),
		dayReq("d1", time.December, 8, 13, 44),
	)
	m.sortCol, m.sortDesc = colTime, true
	m.rebuildEventsTable()
	if got, want := rowShape(m), []string{"d1", "n1"}; !slices.Equal(got, want) {
		t.Fatalf("sorted rows = %q, want %q", got, want)
	}
}

// A subagent block opens its day at its header, the day it started. Its members render under
// the header, outside the chronology, so an open block takes no separator inside it even when
// a member is on a later day.
func TestDays_ABlockSitsUnderTheDayItStarted(t *testing.T) {
	sub := func(id string, mo time.Month, d int) pipeline.SessionEvent {
		e := dayReq(id, mo, d, 23, 50)
		e.Subagent = "a1"
		return e
	}
	m := newDayModel(t,
		dayReq("n1", time.November, 24, 13, 40),
		sub("s1", time.November, 24),
		sub("s2", time.December, 8),
		dayReq("d1", time.December, 8, 13, 44),
	)
	if got, want := rowShape(m), []string{"── Tue Nov 24 ──", "n1", "header a1", "── Tue Dec 8 ──", "d1"}; !slices.Equal(got, want) {
		t.Fatalf("collapsed rows = %q, want %q", got, want)
	}
	m.subagentOpen = map[string]bool{"a1": true}
	m.rebuildEventsTable()
	if got, want := rowShape(m), []string{"── Tue Nov 24 ──", "n1", "header a1", "s1", "s2", "── Tue Dec 8 ──", "d1"}; !slices.Equal(got, want) {
		t.Fatalf("open rows = %q, want %q", got, want)
	}

	// A block that starts on the later day opens it at its header.
	m = newDayModel(t,
		dayReq("n1", time.November, 24, 13, 40),
		sub("s2", time.December, 8),
		dayReq("d1", time.December, 8, 23, 55),
	)
	if got, want := rowShape(m), []string{"── Tue Nov 24 ──", "n1", "── Tue Dec 8 ──", "header a1", "d1"}; !slices.Equal(got, want) {
		t.Fatalf("rows = %q, want %q", got, want)
	}
}

// The search covers a separator's text, so `/Dec 8` lands on the day.
func TestDays_SearchFindsTheDay(t *testing.T) {
	m := newDayModel(t,
		dayReq("n1", time.November, 24, 13, 40),
		dayReq("d1", time.December, 8, 13, 44),
	)
	m.search = map[paneID]string{paneEvents: "dec 8"}
	m.rebuildEventsTable()
	if got := m.eventsTbl.Matches(); !slices.Equal(got, []int{2}) {
		t.Errorf("matches = %v, want the Dec 8 separator at 2", got)
	}
}

// A separator keeps the search's full values parallel to the rows. The table drops them when
// the counts differ, and a value cut to "…" then stops matching on every row of the session.
func TestDays_SearchStillMatchesACutValueBelowASeparator(t *testing.T) {
	d1 := dayReq("d1", time.December, 8, 13, 44)
	d1.Host = "ete-litellm.ai-models.vpc-int.res.example.com"
	m := newDayModel(t, dayReq("n1", time.November, 24, 13, 40), d1)
	if strings.Contains(strings.Join(m.eventsTbl.Rows()[3], " "), "res.example") {
		t.Fatalf("setup: the host is not cut: %q", m.eventsTbl.Rows()[3])
	}
	m.search = map[paneID]string{paneEvents: "res.example"}
	m.rebuildEventsTable()
	if got := m.eventsTbl.Matches(); !slices.Equal(got, []int{3}) {
		t.Errorf("matches = %v, want d1 at 3 by its whole host", got)
	}
}

// Enter on a separator opens nothing: the row holds no event. Before the guard it opened an
// empty detail page.
func TestDays_EnterOnASeparatorStays(t *testing.T) {
	m := newDayModel(t,
		dayReq("n1", time.November, 24, 13, 40),
		dayReq("d1", time.December, 8, 13, 44),
	)
	setCursorVisible(&m.eventsTbl, 2)
	press(m, tea.KeyEnter)
	if m.pane != paneEvents {
		t.Fatalf("Enter on a separator moved to pane %v", m.pane)
	}
	// The row under it still opens.
	setCursorVisible(&m.eventsTbl, 3)
	press(m, tea.KeyEnter)
	if m.pane != paneDetail {
		t.Errorf("Enter on the row below the separator: pane %v, want detail", m.pane)
	}
}

// The year shows only when it is not this one, so a session that crosses New Year says so.
func TestDays_SeparatorTextNamesTheYearOnlyWhenItIsNotNow(t *testing.T) {
	now := dayNow()
	if got := daySeparatorText(time.Date(2026, time.December, 8, 1, 0, 0, 0, est), now); got != "── Tue Dec 8 ──" {
		t.Errorf("this year = %q", got)
	}
	if got := daySeparatorText(time.Date(2025, time.December, 31, 1, 0, 0, 0, est), now); got != "── Wed Dec 31 2025 ──" {
		t.Errorf("last year = %q", got)
	}
}

// A row with no timestamp is on no day: it neither opens one nor makes a session span two.
func TestDays_ARowWithNoTimeIsOnNoDay(t *testing.T) {
	untimed := pipeline.SessionEvent{Direction: pipeline.Outbound, Phase: pipeline.SessionRequest, Host: "h", RequestID: "z"}
	// Each order: an untimed row first is skipped before any day is known, one after a timed
	// row is compared against it.
	for _, events := range [][]pipeline.SessionEvent{
		{untimed, dayReq("d1", time.December, 8, 13, 44)},
		{dayReq("d1", time.December, 8, 13, 44), untimed},
	} {
		if m := newDayModel(t, events...); m.dayRows != nil {
			t.Errorf("one day and an untimed row: rows = %q, want no separator", rowShape(m))
		}
	}
	// Across days, the untimed row sits under the day before it and opens none.
	m := newDayModel(t, dayReq("n1", time.November, 24, 13, 40), untimed, dayReq("d1", time.December, 8, 13, 44))
	if got, want := rowShape(m), []string{"── Tue Nov 24 ──", "n1", "z", "── Tue Dec 8 ──", "d1"}; !slices.Equal(got, want) {
		t.Errorf("rows = %q, want %q", got, want)
	}
}

// The detail page's section titles carry the date, which the events table's TIME column does
// not.
func TestSectionTitle_CarriesTheDate(t *testing.T) {
	e := dayReq("d1", time.December, 8, 13, 44)
	e.At = e.At.Add(11*time.Second + 820*time.Millisecond)
	if got := sectionTitle("REQUEST", &e, nil); !strings.Contains(got, "Dec 8 13:44:11.82") {
		t.Errorf("title = %q, want the date before the time", got)
	}
}

// A cursor on a separator stays on that day's separator when a row lands above it, as a
// header's does (#2450). Without a pin it kept its row index and moved to another row.
func TestDays_SeparatorPinSurvivesRowsAbove(t *testing.T) {
	m := newDayModel(t,
		dayReq("n1", time.November, 24, 13, 40),
		dayReq("d1", time.December, 8, 13, 44),
		dayReq("d2", time.December, 8, 13, 50),
	)
	m.eventsTbl.SetCursor(2)
	m.selectedEventKey = m.selectedPinKey()

	n0 := dayReq("n0", time.November, 24, 13, 30)
	m.events["s"] = append([]pipeline.SessionEvent{n0}, m.events["s"]...)
	m.rebuildEventsTable()

	if c := m.eventsTbl.Cursor(); !m.dayRows[c] || m.eventsTbl.Rows()[c][0] != "── Tue Dec 8 ──" {
		t.Fatalf("cursor %d is on %q, want the Dec 8 separator (rows %q)", c, m.eventsTbl.Rows()[c], rowShape(m))
	}
}

// A sort removes the separators, so a separator pin finds no row: the pin clears.
func TestDays_SeparatorPinUnderASortClears(t *testing.T) {
	m := newDayModel(t,
		dayReq("n1", time.November, 24, 13, 40),
		dayReq("d1", time.December, 8, 13, 44),
	)
	m.eventsTbl.SetCursor(2)
	m.selectedEventKey = m.selectedPinKey()
	if m.selectedEventKey == (eventKey{}) {
		t.Fatal("a separator gives no pin key")
	}
	m.sortCol = colDuration
	m.rebuildEventsTable()
	if m.selectedEventKey != (eventKey{}) {
		t.Errorf("pin = %+v, want cleared", m.selectedEventKey)
	}
}

// A cursor move steps over a separator, the way the pipeline pane steps over its divider:
// Enter on one opens nothing, so a stop there would be a dead row. At the top, k turns back.
func TestDays_CursorStepsOverASeparator(t *testing.T) {
	m := newDayModel(t,
		dayReq("n1", time.November, 24, 13, 40),
		dayReq("d1", time.December, 8, 13, 44),
	)
	setCursorVisible(&m.eventsTbl, 1)
	for _, step := range []struct {
		key  rune
		want int
	}{{'j', 3}, {'k', 1}, {'k', 1}} {
		m.Update(keyRune(step.key))
		if c := m.eventsTbl.Cursor(); c != step.want {
			t.Fatalf("%c: cursor %d, want %d (rows %q)", step.key, c, step.want, rowShape(m))
		}
	}
	if !strings.Contains(m.eventsTbl.View(), "── Tue Nov 24 ──") {
		t.Errorf("k at the top scrolled the first separator off screen")
	}
}

// `g` and a session opened at the oldest end land on the first row, not on the separator
// above it, which stays on screen.
func TestDays_TheOldestEndIsTheFirstRow(t *testing.T) {
	events := []pipeline.SessionEvent{
		dayReq("n1", time.November, 24, 13, 40),
		dayReq("d1", time.December, 8, 13, 44),
	}
	m := newDayModel(t, events...)
	m.Update(keyRune('g'))
	if c := m.eventsTbl.Cursor(); c != 1 {
		t.Errorf("g: cursor %d, want the first row at 1", c)
	}

	m = newSearchEventsModel(t)
	Settings.Events.OpenAtOldest = true
	m.now = dayNow
	m.events["s"] = events
	m.rebuildEventsTable()
	if c := m.eventsTbl.Cursor(); c != 1 {
		t.Errorf("opened at the oldest end: cursor %d, want the first row at 1", c)
	}
	if !strings.Contains(m.eventsTbl.View(), "── Tue Nov 24 ──") {
		t.Errorf("the first separator is off screen")
	}
}

// Rows hidden in a closed block do not make the main timeline span days: a session whose
// top-level rows are on one day gets no lone separator for a block that ran past midnight.
func TestDays_AClosedBlockPastMidnightOpensNoDay(t *testing.T) {
	sub := func(id string, d, h, mi int) pipeline.SessionEvent {
		e := dayReq(id, time.December, d, h, mi)
		e.Subagent = "a1"
		return e
	}
	m := newDayModel(t,
		dayReq("m1", time.December, 8, 9, 0),
		sub("s1", 8, 23, 50),
		sub("s2", 9, 0, 5),
	)
	if m.dayRows != nil {
		t.Errorf("rows = %q, want no separator", rowShape(m))
	}
}

// The year is judged in the row's zone. A UTC row at 00:30 on Jan 1 2027, read at 19:30 on
// Dec 31 in EST, is in the year it says, so it carries no year.
func TestDays_TheYearIsReadInTheRowsZone(t *testing.T) {
	row := time.Date(2027, time.January, 1, 0, 30, 0, 0, time.UTC)
	now := time.Date(2026, time.December, 31, 19, 30, 0, 0, est)
	if got := daySeparatorText(row, now); got != "── Fri Jan 1 ──" {
		t.Errorf("got %q, want no year", got)
	}
}

// Out-of-order rows can open one date twice. Each separator has its own pin, so a cursor on
// the later one is not pulled up to the earlier one by the next rebuild.
func TestDays_ADateOpenedTwiceKeepsEachPin(t *testing.T) {
	m := newDayModel(t,
		dayReq("d1", time.December, 8, 13, 44),
		dayReq("n1", time.November, 24, 13, 40),
		dayReq("d2", time.December, 8, 13, 50),
	)
	want := []string{"── Tue Dec 8 ──", "d1", "── Tue Nov 24 ──", "n1", "── Tue Dec 8 ──", "d2"}
	if got := rowShape(m); !slices.Equal(got, want) {
		t.Skipf("the rows are not kept out of order (%q), so a date cannot open twice", got)
	}
	m.eventsTbl.SetCursor(4)
	m.selectedEventKey = m.selectedPinKey()
	m.events["s"] = append([]pipeline.SessionEvent{dayReq("d0", time.December, 8, 8, 0)}, m.events["s"]...)
	m.rebuildEventsTable()
	if c := m.eventsTbl.Cursor(); c != 5 {
		t.Errorf("cursor %d, want the second Dec 8 separator at 5 (rows %q)", c, rowShape(m))
	}
}

// Every path that drops the rendered rows drops what indexes them.
func TestDays_ResetsDropTheSeparators(t *testing.T) {
	for name, reset := range map[string]func(*model){
		"clear":     (*model).resetAfterClear,
		"pods pane": (*model).backToPodsPane,
	} {
		m := newDayModel(t, dayReq("n1", time.November, 24, 13, 40), dayReq("d1", time.December, 8, 13, 44))
		m.parentCtx = context.Background()
		if m.dayRows == nil {
			t.Fatal("setup: no separators")
		}
		reset(m)
		if m.dayRows != nil || m.headerRows != nil {
			t.Errorf("%s: dayRows %v, headerRows %v after the rows were dropped", name, m.dayRows, m.headerRows)
		}
	}
}

// When the pinned row is evicted, the cursor clamps to the oldest end, and there to the first
// row rather than the separator above it.
func TestDays_AnEvictionClampLandsOnTheFirstRow(t *testing.T) {
	m := newDayModel(t,
		dayReq("n1", time.November, 24, 13, 40),
		dayReq("d1", time.December, 8, 13, 44),
		dayReq("d2", time.December, 8, 13, 50),
	)
	setCursorVisible(&m.eventsTbl, 3)
	m.selectedEventKey = m.selectedPinKey()
	if got := m.selectedEvent(); got == nil || got.RequestID != "d1" {
		t.Fatalf("setup: cursor on %v, want d1", got)
	}
	m.events["s"] = slices.DeleteFunc(m.events["s"], func(e pipeline.SessionEvent) bool { return e.RequestID == "d1" })
	m.rebuildEventsTable()
	if c := m.eventsTbl.Cursor(); c != 1 {
		t.Errorf("cursor %d, want the first row at 1 (rows %q)", c, rowShape(m))
	}
}
