package exportpick

import (
	"fmt"
	"slices"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// row is one line of the list: a project's header (session < 0) or one of its sessions.
type row struct{ group, session int }

// Model is the picker: a list of the groups' rows to choose from, then a review of the choice.
// Run it with tea.NewProgram; Confirmed and Chosen give the outcome.
type Model struct {
	groups    []Group
	rows      []row
	cursor    int
	top       int // the first row on screen
	chosen    map[string]bool
	reviewing bool
	confirmed bool
	note      string   // a one-line notice under the list, cleared by the next key
	checks    string   // which label checks are off, for the header
	out       string   // where the export goes, for the review
	warnings  []string // shown on the review, above the question: --raw, --since
	hint      string   // one line under the header: what to set up, such as the client list
	width     int
	height    int

	faint, warn, bold lipgloss.Style
}

// New is a picker over groups. checksOff names the label checks that were off ("" when all were
// on), and out where the export will be written.
func New(groups []Group, checksOff, out string) Model {
	m := Model{groups: groups, chosen: map[string]bool{}, checks: checksOff, out: out, width: 100, height: 24,
		faint: lipgloss.NewStyle().Faint(true), warn: lipgloss.NewStyle().Bold(true), bold: lipgloss.NewStyle().Bold(true)}
	for g, gr := range groups {
		m.rows = append(m.rows, row{g, -1})
		for s := range gr.Sessions {
			m.rows = append(m.rows, row{g, s})
		}
	}
	return m
}

// WithHint is m with one line shown under the list's header, such as where to add the client
// names when none are set.
func (m Model) WithHint(line string) Model {
	m.hint = line
	return m
}

// ClientHint is the hint for an empty client list at path: where the person adds their own.
func ClientHint(path string) string {
	return "No client names set; add yours to " + path + " (one per line; it stays on this machine)."
}

// WithWarnings is m with lines the review shows above its question, such as that the export is
// not redacted.
func (m Model) WithWarnings(lines ...string) Model {
	m.warnings = append(slices.Clone(m.warnings), lines...)
	return m
}

// Confirmed reports whether the person confirmed an export.
func (m Model) Confirmed() bool { return m.confirmed }

// Chosen is every session id to export, in list order, each row's subagent sessions after it,
// each id once.
func (m Model) Chosen() []string {
	var out []string
	seen := map[string]bool{}
	for _, g := range m.groups {
		for _, s := range g.Sessions {
			if !m.chosen[s.ID] {
				continue
			}
			for _, id := range s.IDs() {
				if !seen[id] {
					seen[id] = true
					out = append(out, id)
				}
			}
		}
	}
	return out
}

func (m Model) Init() tea.Cmd { return nil }

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.scroll()
		return m, nil
	case tea.KeyMsg:
		m.note = ""
		if m.reviewing {
			switch msg.String() {
			case "y", "Y":
				m.confirmed = true
				return m, tea.Quit
			case "n", "N", "esc", "backspace":
				m.reviewing = false
			case "ctrl+c", "q":
				return m, tea.Quit
			}
			return m, nil
		}
		switch msg.String() {
		case "ctrl+c", "q", "esc":
			return m, tea.Quit
		case "up", "k":
			if m.cursor > 0 {
				m.cursor--
			}
		case "down", "j":
			if m.cursor < len(m.rows)-1 {
				m.cursor++
			}
		case "home", "g":
			m.cursor = 0
		case "end", "G":
			m.cursor = max(0, len(m.rows)-1)
		case " ", "x":
			m.toggle()
		case "enter":
			if len(m.Chosen()) == 0 {
				m.note = "Nothing is chosen yet: press space on a session or a project."
			} else {
				m.reviewing = true
			}
		}
		m.scroll()
	}
	return m, nil
}

// toggle chooses or un-chooses the row under the cursor: a session, or every choosable session
// of a project (all of them when any is not chosen yet, else none).
func (m *Model) toggle() {
	if len(m.rows) == 0 {
		return
	}
	r := m.rows[m.cursor]
	g := m.groups[r.group]
	if r.session >= 0 {
		s := g.Sessions[r.session]
		if s.Blocked != "" {
			m.note = "This session cannot be exported: " + s.Blocked + "."
			return
		}
		m.chosen[s.ID] = !m.chosen[s.ID]
		return
	}
	all := true
	any := false
	for _, s := range g.Sessions {
		if s.Blocked == "" {
			any = true
			all = all && m.chosen[s.ID]
		}
	}
	if !any {
		m.note = "No session of this project can be exported."
		return
	}
	for _, s := range g.Sessions {
		if s.Blocked == "" {
			m.chosen[s.ID] = !all
		}
	}
}

// listHeight is how many rows fit between the header and the footer.
func (m Model) listHeight() int {
	if m.hint != "" {
		return max(3, m.height-7)
	}
	return max(3, m.height-6)
}

func (m *Model) scroll() {
	h := m.listHeight()
	// After a resize the screen may hold more rows than are left below top: fill it.
	m.top = max(0, min(m.top, len(m.rows)-h))
	if m.cursor < m.top {
		m.top = m.cursor
	}
	if m.cursor >= m.top+h {
		m.top = m.cursor - h + 1
	}
}

func (m Model) View() string {
	if m.reviewing {
		return m.review()
	}
	var b strings.Builder
	chosen, calls := m.totals()
	total := 0
	for _, g := range m.groups {
		total += len(g.Sessions)
	}
	fmt.Fprintf(&b, "  %s%s\n", m.bold.Render("Choose the sessions to export"),
		m.faint.Render(fmt.Sprintf("   %d sessions, %d chosen (%s model calls)", total, chosen, Count(calls))))
	if m.checks != "" {
		b.WriteString("  " + m.faint.Render(m.checks) + "\n")
	}
	if m.hint != "" {
		b.WriteString(fit("  "+m.warn.Render(m.hint), m.width) + "\n")
	}
	b.WriteString("\n")
	if len(m.rows) == 0 {
		b.WriteString("  The archive holds no session.\n")
	}
	end := min(len(m.rows), m.top+m.listHeight())
	for i := m.top; i < end; i++ {
		b.WriteString(m.line(i) + "\n")
	}
	b.WriteString("\n")
	if m.note != "" {
		b.WriteString("  " + m.warn.Render(m.note) + "\n")
	}
	b.WriteString("  " + m.faint.Render("space choose   enter review   ↑↓ move   q quit without exporting   ! labelled") + "\n")
	return b.String()
}

// line renders row i, fitted to the width.
func (m Model) line(i int) string {
	r := m.rows[i]
	g := m.groups[r.group]
	cur := "  "
	if i == m.cursor {
		cur = "> "
	}
	var s string
	if r.session < 0 {
		n, c := 0, 0
		for _, x := range g.Sessions {
			if m.chosen[x.ID] {
				n++
			}
			if x.Blocked == "" {
				c++
			}
		}
		box := "[ ]"
		switch {
		case c == 0:
			box = " - "
		case n == c:
			box = "[x]"
		case n > 0:
			box = "[~]"
		}
		name := g.Project
		if name == "" {
			name = "(no project recorded)"
		}
		s = cur + box + " " + m.bold.Render(name) + m.faint.Render(fmt.Sprintf("   %d sessions", len(g.Sessions)))
		return fit(s, m.width)
	}
	x := g.Sessions[r.session]
	box := "[ ]"
	if m.chosen[x.ID] {
		box = "[x]"
	}
	if x.Blocked != "" {
		box = " - "
	}
	mark := " "
	if len(x.Labels) > 0 {
		mark = m.warn.Render("!")
	}
	cols := fmt.Sprintf("%s  %6s  %5s calls  %6s tok", x.Start.Local().Format("Jan 02 15:04"), Duration(x.Duration), Count(x.Calls), Count(x.Tokens))
	tail := x.Title
	if len(x.Labels) > 0 {
		tail = "[" + LabelText(x.Labels) + "] " + tail
	}
	if len(x.Children) > 0 {
		tail = fmt.Sprintf("(+%d subagent) ", len(x.Children)) + tail
	}
	if x.Blocked != "" {
		tail = "(" + x.Blocked + ") " + tail
		return fit(cur+"    "+box+" "+m.faint.Render(cols+"  "+tail), m.width)
	}
	return fit(cur+"    "+box+mark+cols+"  "+tail, m.width)
}

// totals are the chosen sessions (rows) and their model calls.
func (m Model) totals() (sessions, calls int) {
	for _, g := range m.groups {
		for _, s := range g.Sessions {
			if m.chosen[s.ID] {
				sessions++
				calls += s.Calls
			}
		}
	}
	return sessions, calls
}

func (m Model) review() string {
	var b strings.Builder
	n, calls := m.totals()
	b.WriteString("  " + m.bold.Render("Export these sessions?") + "\n\n")
	// Each session on its own line when they fit on the screen with the rest of the review; else
	// one line per project, so the question and the warnings are never scrolled off.
	perSession := n+m.chosenProjects()+10+len(m.warnings) <= m.height
	labelled := 0
	for _, g := range m.groups {
		var rows []Session
		for _, s := range g.Sessions {
			if m.chosen[s.ID] {
				rows = append(rows, s)
			}
		}
		if len(rows) == 0 {
			continue
		}
		name := g.Project
		if name == "" {
			name = "(no project recorded)"
		}
		gl, gc := 0, 0
		for _, s := range rows {
			gc += s.Calls
			if len(s.Labels) > 0 {
				gl++
			}
		}
		labelled += gl
		if !perSession {
			l := ""
			if gl > 0 {
				l = "  " + m.warn.Render(fmt.Sprintf("! %d labelled", gl))
			}
			b.WriteString(fit(fmt.Sprintf("  %s  %d sessions, %s calls%s", m.bold.Render(name), len(rows), Count(gc), l), m.width) + "\n")
			continue
		}
		b.WriteString("  " + m.bold.Render(name) + "\n")
		for _, s := range rows {
			l := ""
			if len(s.Labels) > 0 {
				l = "  " + m.warn.Render("! "+LabelText(s.Labels))
			}
			b.WriteString(fit(fmt.Sprintf("    %s  %s calls  %s%s", s.Start.Local().Format("Jan 02 15:04"), Count(s.Calls), s.Title, l), m.width) + "\n")
		}
	}
	for _, w := range m.warnings {
		b.WriteString("\n  " + m.warn.Render(w))
	}
	if len(m.warnings) > 0 {
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "\n  %d sessions, %s model calls, to %s\n", n, Count(calls), m.out)
	if labelled > 0 {
		b.WriteString("  " + m.warn.Render(fmt.Sprintf("%d of them are labelled.", labelled)) +
			" The labels go into the file with them; a dataset may leave labelled sessions out.\n")
	}
	if m.checks != "" {
		b.WriteString("  " + m.faint.Render(m.checks) + "\n")
	}
	b.WriteString("\n  " + m.bold.Render("y") + " export   " + m.bold.Render("n") + " go back   q quit without exporting\n")
	return b.String()
}

// chosenProjects is how many projects hold a chosen session.
func (m Model) chosenProjects() int {
	n := 0
	for _, g := range m.groups {
		for _, s := range g.Sessions {
			if m.chosen[s.ID] {
				n++
				break
			}
		}
	}
	return n
}

// fit cuts s to width columns, as the terminal shows them, keeping its colour codes whole.
func fit(s string, width int) string {
	if width <= 0 {
		return s
	}
	return ansi.Truncate(s, width, "…")
}
