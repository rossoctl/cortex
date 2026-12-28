package main

// state is the intermediate form between capture and emission: a list of full
// screens, each with the timing and reveal metadata the emitter needs.
//
// Keeping this in the middle is what makes the SVG emitter replaceable. If
// animated SVG ever stops working on GitHub, a GIF encoder consumes exactly this
// and nothing upstream changes.

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Terminal palette. Dark only: a light variant doubles the review surface for a
// demo that is conventionally dark anyway.
const (
	defaultFG = "#c9d1d9"
	defaultBG = "#0d1117"
	dimFG     = "#8b949e"
	promptFG  = "#3fb950"
	cursorFG  = "#58a6ff"
	chromeFG  = "#6e7681"
	titleFG   = "#adbac7"
)

// markColors are the rings a still can draw round what its text points at, by the name
// a MarkSpec's color gives. Red is the default; green tells a second kind of thing apart.
var markColors = map[string]string{
	"":      "#ff4d4d",
	"red":   "#ff4d4d",
	"green": "#3fe06a",
}

// Grid is the terminal size every state is rendered at.
type Grid struct {
	Cols int `yaml:"cols"`
	Rows int `yaml:"rows"`
}

// Reveal says how a row appears once its state is visible.
type Reveal struct {
	// Kind is "instant", "type" (character by character, with a cursor), "fill"
	// (whole row at once, after a delay) or "bar" (a progress bar: columns From to
	// To fill in one cell at a time, with no cursor, then the whole row shows).
	Kind     string
	At       time.Duration // offset from the state's start
	Dur      time.Duration // typing or filling duration; zero for instant and fill
	From, To int           // the columns a bar fills between
}

// Row is one terminal line.
type Row struct {
	Runs   []Run
	Reveal Reveal
	// SolidBlocks draws each █, and each lower block ▁…▇, as a filled cell rather than a glyph. A terminal's
	// cells touch, so block art such as setup's logo reads as solid there; here the
	// line height is taller than the glyph, and drawn as text it reads as stripes.
	// Not for agentop's screens, whose block-drawn bars sit on adjacent rows and
	// would merge into one.
	SolidBlocks bool
}

// Window is the chrome drawn around a group of rows, for the stacked
// mini-terminals of act 3.
type Window struct {
	Title    string
	TopRow   int // first grid row occupied by the chrome
	Height   int // rows including chrome
	Active   bool
	ActiveAt time.Duration
}

// State is one full screen on the timeline.
type State struct {
	Label   string // for diagnostics and the Chrome verification pass
	Alt     string // a still's aria-label; empty on the animated demo
	Rows    []Row
	Windows []Window
	At      time.Duration // absolute offset on the whole timeline
	Dur     time.Duration
	// Final marks the last state on the timeline. It stays on screen to the end
	// of the loop, and it is what a reduced-motion reader is shown instead of the
	// animation — so the still frame is the product, not an install log.
	Final bool
	// Marks are the outlines drawn over the state's rows: see Beat.Marks.
	Marks []Mark
	// Fit makes a still only as tall as its rows, and as wide as its longest, for a
	// command's output, which ends where a full-screen pane does not (fitGrid).
	Fit bool
}

// Mark is one ring, in grid cells: Rows rows from Row and Cols columns from Col, in
// Color.
type Mark struct {
	Row, Col, Rows, Cols int
	Color                string
}

// resolveMarks finds each spec's text on the screen, which is cols cells wide. A spec
// whose text is not there, or whose mark would leave the grid on any side, is an
// error: a mark in the wrong place would point the reader at the wrong thing.
//
// Rings of one color and the same columns on rows next to each other become one ring,
// as a hand would draw it round a run of tool rows.
func resolveMarks(rows []Row, cols int, specs []MarkSpec) ([]Mark, error) {
	var marks []Mark
	for _, sp := range specs {
		if sp.Text == "" {
			return nil, fmt.Errorf("a mark needs text")
		}
		color, ok := markColors[sp.Color]
		if !ok {
			return nil, fmt.Errorf("mark %q: color %q is not red or green", sp.Text, sp.Color)
		}
		if sp.All && sp.Nth != 0 {
			return nil, fmt.Errorf("mark %q: all and nth do not go together", sp.Text)
		}
		if sp.To != "" && sp.Width != 0 {
			return nil, fmt.Errorf("mark %q: to and width do not go together", sp.Text)
		}
		if sp.Width < 0 || sp.Down < 0 || sp.Nth < 0 {
			return nil, fmt.Errorf("mark %q: width, down and nth cannot be negative", sp.Text)
		}
		nth := max(sp.Nth, 1)
		w := sp.Width
		if w == 0 {
			w = utf8.RuneCountInString(sp.Text)
		}
		found := 0
	scan:
		for ri := range rows {
			line := PlainText(rows[ri].Runs)
			for from := 0; ; {
				i := strings.Index(line[from:], sp.Text)
				if i < 0 {
					break
				}
				at := from + i
				from = at + len(sp.Text)
				found++
				if !sp.All && found < nth {
					continue
				}
				m := Mark{Row: ri, Col: utf8.RuneCountInString(line[:at]), Rows: 1 + sp.Down, Cols: w, Color: color}
				if m.Row+m.Rows > len(rows) {
					return nil, fmt.Errorf("mark %q: %d rows down leaves the screen", sp.Text, sp.Down)
				}
				if sp.To != "" {
					end := 0
					for _, r := range rows[m.Row : m.Row+m.Rows] {
						l := PlainText(r.Runs)
						if j := strings.LastIndex(l, sp.To); j >= 0 {
							end = max(end, utf8.RuneCountInString(l[:j+len(sp.To)]))
						}
					}
					if end <= m.Col {
						return nil, fmt.Errorf("mark %q: %q is not on its rows, after it", sp.Text, sp.To)
					}
					m.Cols = end - m.Col
				}
				if m.Col+m.Cols > cols {
					return nil, fmt.Errorf("mark %q: %d cells from column %d leaves the %d-column screen", sp.Text, m.Cols, m.Col, cols)
				}
				marks = append(marks, m)
				if !sp.All {
					break scan
				}
			}
		}
		if (sp.All && found == 0) || (!sp.All && found < nth) {
			return nil, fmt.Errorf("mark %q (number %d): not on the screen", sp.Text, nth)
		}
	}
	return mergeMarks(marks), nil
}

// mergeMarks joins rings of one color and the same columns whose rows touch.
func mergeMarks(marks []Mark) []Mark {
	slices.SortStableFunc(marks, func(a, b Mark) int {
		return cmp.Or(cmp.Compare(a.Col, b.Col), cmp.Compare(a.Cols, b.Cols),
			strings.Compare(a.Color, b.Color), cmp.Compare(a.Row, b.Row))
	})
	var out []Mark
	for _, m := range marks {
		if n := len(out); n > 0 {
			last := &out[n-1]
			if last.Col == m.Col && last.Cols == m.Cols && last.Color == m.Color && m.Row <= last.Row+last.Rows {
				last.Rows = max(last.Rows, m.Row+m.Rows-last.Row)
				continue
			}
		}
		out = append(out, m)
	}
	return out
}

// screenRows decodes a captured terminal screen into rows, padded or trimmed to
// the grid height so every state is exactly the same size. A state shorter than
// the grid would let the previous state's rows show through underneath it.
func screenRows(screen string, g Grid) []Row {
	lines := strings.Split(strings.TrimRight(screen, "\n"), "\n")
	rows := make([]Row, 0, g.Rows)
	for i := 0; i < g.Rows; i++ {
		if i < len(lines) {
			rows = append(rows, Row{Runs: DecodeLine(lines[i]), SolidBlocks: true})
			continue
		}
		rows = append(rows, Row{})
	}
	return rows
}

// plainRows is the visible text of a state, one line per row. Used by tests to
// assert on what a captured screen actually says.
func plainRows(s State) string {
	var b strings.Builder
	for _, r := range s.Rows {
		b.WriteString(PlainText(r.Runs))
		b.WriteByte('\n')
	}
	return b.String()
}
