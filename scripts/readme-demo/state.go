package main

// state is the intermediate form between capture and emission: a list of full
// screens, each with the timing and reveal metadata the emitter needs.
//
// Keeping this in the middle is what makes the SVG emitter replaceable. If
// animated SVG ever stops working on GitHub, a GIF encoder consumes exactly this
// and nothing upstream changes.

import (
	"fmt"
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
	// markFG is the outline a still draws round what its text points at.
	markFG = "#f85149"
)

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
}

// Mark is one outline, in grid cells: Rows rows from Row and Cols columns from Col.
type Mark struct {
	Row, Col, Rows, Cols int
}

// resolveMarks finds each spec's text on the screen. A spec whose text is not there,
// or whose outline would leave the grid, is an error: an outline in the wrong place
// would point the reader at the wrong thing.
func resolveMarks(rows []Row, specs []MarkSpec) ([]Mark, error) {
	marks := make([]Mark, 0, len(specs))
	for _, sp := range specs {
		if sp.Text == "" {
			return nil, fmt.Errorf("a mark needs text")
		}
		nth := max(sp.Nth, 1)
		found := false
		for ri := 0; ri < len(rows) && !found; ri++ {
			line := PlainText(rows[ri].Runs)
			for from := 0; ; {
				i := strings.Index(line[from:], sp.Text)
				if i < 0 {
					break
				}
				at := from + i
				if nth--; nth == 0 {
					w := sp.Width
					if w == 0 {
						w = utf8.RuneCountInString(sp.Text)
					}
					m := Mark{Row: ri, Col: utf8.RuneCountInString(line[:at]), Rows: 1 + sp.Down, Cols: w}
					if m.Row+m.Rows > len(rows) {
						return nil, fmt.Errorf("mark %q: %d rows down leaves the screen", sp.Text, sp.Down)
					}
					marks = append(marks, m)
					found = true
					break
				}
				from = at + len(sp.Text)
			}
		}
		if !found {
			return nil, fmt.Errorf("mark %q (number %d): not on the screen", sp.Text, max(sp.Nth, 1))
		}
	}
	return marks, nil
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
