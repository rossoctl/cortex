package tui

import (
	"strconv"
	"time"
)

// Day separators: the events table's TIME column is a time of day, so a session that spans
// days repeats its times with nothing to say which day a row is on — 13:44 on Nov 24 and
// 13:44 today read the same. A one-cell row, `── Tue Dec 8 ──`, opens each day, the same kind
// of row as a subagent header, so the search finds it (`/Dec 8`).
//
// Only while CHRONOLOGICAL, as the subagent blocks are: under a sort the rows are a ranking,
// and a date between two of them would claim an order they do not have.
//
// The separators follow the MAIN TIMELINE: the top-level rows and each subagent block's
// header, at the block's first row. A session gets them only when that timeline spans more
// than one day, so a session whose top-level rows are on one day gets no extra row. Under a
// separator, the top-level rows are on its day. A tool row, or a row in an open block, can
// run past midnight under the day its exchange or block started: those rows are pulled out
// of the timeline, and a separator between them would break up their group.
//
// A day is the calendar date of the row's own timestamp, in the zone it carries: the date of
// the time the TIME column prints.

// civilDay is a calendar date. The zero value is no day: an event with no timestamp.
type civilDay struct {
	year  int
	month time.Month
	day   int
}

func dayOf(t time.Time) civilDay {
	if t.IsZero() {
		return civilDay{}
	}
	y, mo, d := t.Date()
	return civilDay{y, mo, d}
}

// daySeparatorText is a day separator's row: the weekday and date, with the year when it is
// not now's. Both years are read in t's zone, the one the row's TIME is printed in, so near
// New Year a viewer in another zone does not add a year or leave one out.
func daySeparatorText(t, now time.Time) string {
	layout := "Mon Jan 2"
	if t.Year() != now.In(t.Location()).Year() {
		layout = "Mon Jan 2 2006"
	}
	return "── " + t.Format(layout) + " ──"
}

// dayPin is a separator's pin key. A date can open twice when rows arrive out of order (a
// stitched page), so a later separator for one date carries its count: the pin stays on
// the separator it was on, not the first with that date.
func dayPin(t time.Time, seen map[string]int) string {
	key := t.Format("2006-01-02")
	seen[key]++
	if n := seen[key]; n > 1 {
		key += "#" + strconv.Itoa(n)
	}
	return key
}

// spansDays reports whether the main timeline falls on more than one day: the top-level rows
// and each block's first row, the rows that can open a day. Rows with no timestamp count for
// no day.
func spansDays(ctxs []cellContext, blocks map[string]*subagentBlock) bool {
	var first civilDay
	anchored := map[string]bool{}
	for _, cc := range ctxs {
		if b := blocks[cc.row.event.Subagent]; b != nil {
			if anchored[b.id] {
				continue
			}
			anchored[b.id] = true
		}
		d := dayOf(cc.row.event.At)
		switch {
		case d == civilDay{}:
		case first == civilDay{}:
			first = d
		case d != first:
			return true
		}
	}
	return false
}

// stepOffDayRow moves the events cursor off a day separator that a cursor move landed it
// on: one more row the way it was going (down when down), or back the other way at the
// table's edge. Stepping up onto the top separator and back down leaves the view scrolled
// to the top, so the separator is still on screen. The pipeline pane skips its divider row
// the same way. A search still lands on a separator (`/Dec 8`); only a move steps over it.
func (m *model) stepOffDayRow(down bool) {
	if !m.dayRows[m.eventsTbl.Cursor()] {
		return
	}
	if down {
		m.eventsTbl.MoveDown(1)
	} else {
		m.eventsTbl.MoveUp(1)
	}
	if m.dayRows[m.eventsTbl.Cursor()] {
		if down {
			m.eventsTbl.MoveUp(1)
		} else {
			m.eventsTbl.MoveDown(1)
		}
	}
}
