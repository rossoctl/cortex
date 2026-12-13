package exportpick

import (
	"cmp"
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
	// reviewTop is the first project line on a paged review's screen, and reviewSeen which of the
	// projects have been on it: y exports only once every project has been shown.
	reviewTop  int
	reviewSeen []bool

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

// WithHint is m with a line shown under the list's header (wrapped to the width), such as where
// to add the client names when none are set.
func (m Model) WithHint(line string) Model {
	m.hint = line
	return m
}

// ClientHint is the hint for an empty client list: where the person adds their own. Cortex reads
// the list from the ~/.cortex folder of the account it runs as, which need not be the account
// that runs the picker, so the hint names that folder and no path from this account's home.
func ClientHint() string {
	return ClientHintIn("the ~/.cortex folder of the account Cortex runs as")
}

// ClientHintIn is ClientHint naming where the list goes: a portable Cortex reads it from its own
// directory (#2474).
func ClientHintIn(folder string) string {
	return "No client names set; add yours to export-clients.txt in " + folder + " (one per line; it stays on this machine)."
}

// SinceWarning is the review's warning for --since: the call counts and labels cover the window,
// but a row's tokens and duration come from its whole session (from the review of #2402).
func SinceWarning(since string) string {
	return "Only the calls of the last " + since + " are exported (--since); the call counts and labels are for those, the tokens and durations for whole sessions."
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
		if m.reviewing {
			m.markSeen()
		}
		return m, nil
	case tea.KeyMsg:
		m.note = ""
		if m.reviewing {
			_, window, _ := m.reviewPage()
			switch msg.String() {
			case "y", "Y":
				if !m.reviewFits() {
					return m, nil // nothing is confirmed that the screen could not show
				}
				if !m.reviewAllSeen() {
					m.note = "Scroll (↑↓) to see every project before you export."
					return m, nil
				}
				m.confirmed = true
				return m, tea.Quit
			case "n", "N", "esc", "backspace":
				m.reviewing = false
				return m, nil
			case "ctrl+c", "q":
				return m, tea.Quit
			case "up", "k":
				m.reviewTop--
			case "down", "j":
				m.reviewTop++
			case "pgup", "b":
				m.reviewTop -= window
			case "pgdown", " ", "f":
				m.reviewTop += window
			case "home", "g":
				m.reviewTop = 0
			case "end", "G":
				m.reviewTop = len(m.chosenGroups())
			}
			m.markSeen()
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
				m.reviewing, m.reviewTop, m.reviewSeen = true, 0, nil
				m.markSeen()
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

// listHeight is how many rows fit with the rest of the list's view: the header, the checks and
// hint lines when shown, a blank line above and below the rows, the note line (kept even when
// empty, so a note does not push the header off) and the key help.
func (m Model) listHeight() int {
	fixed := 5 + len(m.hintLines())
	if m.checks != "" {
		fixed++
	}
	return max(3, m.height-fixed)
}

// hintLines is the hint as the list shows it, wrapped to the width; none when there is no hint.
func (m Model) hintLines() []string {
	if m.hint == "" {
		return nil
	}
	return m.wrap(m.hint, m.warn)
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

// View is the list, or the review once enter is pressed. Its lines are joined with no newline
// after the last: bubbletea paints a trailing empty line as one more line, and keeps only the
// last height lines of a view, so a view one line too long loses its top.
func (m Model) View() string {
	if m.reviewing {
		return m.review()
	}
	chosen, calls := m.totals()
	total := 0
	for _, g := range m.groups {
		total += len(g.Sessions)
	}
	lines := []string{fit("  "+m.bold.Render("Choose the sessions to export")+
		m.faint.Render(fmt.Sprintf("   %d sessions, %d chosen (%s model calls)", total, chosen, Count(calls))), m.width)}
	if m.checks != "" {
		lines = append(lines, fit("  "+m.faint.Render(m.checks), m.width))
	}
	lines = append(lines, m.hintLines()...)
	lines = append(lines, "")
	if len(m.rows) == 0 {
		lines = append(lines, "  The archive holds no session.")
	}
	end := min(len(m.rows), m.top+m.listHeight())
	for i := m.top; i < end; i++ {
		lines = append(lines, m.line(i))
	}
	note := ""
	if m.note != "" {
		note = fit("  "+m.warn.Render(m.note), m.width)
	}
	lines = append(lines, "", note,
		fit("  "+m.faint.Render("space choose   enter review   ↑↓ move   q quit without exporting   ! labelled"), m.width))
	return strings.Join(lines, "\n")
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

// chosenGroup is a project's chosen sessions, for the review.
type chosenGroup struct {
	name            string
	rows            []Session
	calls, labelled int
}

func (m Model) chosenGroups() []chosenGroup {
	var out []chosenGroup
	for _, g := range m.groups {
		c := chosenGroup{name: cmp.Or(g.Project, "(no project recorded)")}
		for _, s := range g.Sessions {
			if m.chosen[s.ID] {
				c.rows = append(c.rows, s)
				c.calls += s.Calls
				if len(s.Labels) > 0 {
					c.labelled++
				}
			}
		}
		if len(c.rows) > 0 {
			out = append(out, c)
		}
	}
	return out
}

// review is the last screen before the export: what is chosen, the warnings, and the question.
// It never grows past the screen, whose top bubbletea would drop. The warnings, the totals and
// the question always show; the chosen sessions show one per line when they fit, else one line
// per project, and when even those do not fit, a page of projects that ↑↓ scrolls, with a line
// saying which of them are shown. Every project is named, and y exports only once each has been
// on the screen (from the review of #2402: a line counting the rest named none of them). A screen
// too short for that (reviewFits) shows no review, only a line asking for a taller window, and y
// does nothing there.
func (m Model) review() string {
	head, foot, groups := m.reviewFrame()
	if m.reviewFits() {
		return strings.Join(slices.Concat(head, m.reviewBody(groups, m.height-len(head)-len(foot)), foot), "\n")
	}
	lines := m.wrap("Make the window taller to review the export.", m.warn)
	if len(lines)+2 <= m.height {
		lines = append(lines, "")
	}
	lines = append(lines, fit("  "+m.bold.Render("n")+" go back   q quit without exporting", m.width))
	return strings.Join(lines, "\n")
}

// reviewFits reports whether the review fits the screen with at least one line for what is
// chosen, and two when its projects are paged: one of them and the line saying which.
func (m Model) reviewFits() bool {
	room, _, paged := m.reviewPage()
	return room >= 1 && (!paged || room >= 2)
}

// reviewPage is the review's room for what is chosen, how many project lines a page shows, and
// whether the projects are paged: neither a line per session nor a line per project fits.
func (m Model) reviewPage() (room, window int, paged bool) {
	head, foot, groups := m.reviewFrame()
	room = m.height - len(head) - len(foot)
	perSession := 0
	for _, g := range groups {
		perSession += 1 + len(g.rows)
	}
	if perSession <= room || len(groups) <= room {
		return room, len(groups), false
	}
	return room, max(1, room-1), true
}

// pageTop is the first project line on the page: reviewTop, kept within the projects.
func (m Model) pageTop(n, window int) int {
	return max(0, min(m.reviewTop, n-window))
}

// markSeen keeps reviewTop within the projects and marks the projects now shown as seen. A jump
// (end, a page down) marks only the page it lands on, not the ones it passed.
func (m *Model) markSeen() {
	n := len(m.chosenGroups())
	_, window, paged := m.reviewPage()
	top, end := 0, n
	if paged {
		m.reviewTop = m.pageTop(n, window)
		top, end = m.reviewTop, m.reviewTop+window
	} else {
		m.reviewTop = 0
	}
	if !m.reviewFits() {
		return
	}
	seen := make([]bool, n) // a copy: an earlier Model keeps what it had seen
	copy(seen, m.reviewSeen)
	for i := top; i < end; i++ {
		seen[i] = true
	}
	m.reviewSeen = seen
}

// reviewAllSeen reports whether every chosen project has been on the review's screen.
func (m Model) reviewAllSeen() bool {
	n := len(m.chosenGroups())
	return len(m.reviewSeen) >= n && !slices.Contains(m.reviewSeen[:n], false)
}

// reviewFrame is the review's lines above and below the chosen sessions, and those sessions by
// project.
func (m Model) reviewFrame() (head, foot []string, groups []chosenGroup) {
	n, calls := m.totals()
	groups = m.chosenGroups()
	labelled := 0
	for _, g := range groups {
		labelled += g.labelled
	}
	head = []string{fit("  "+m.bold.Render("Export these sessions?"), m.width), ""}
	if len(m.warnings) > 0 {
		foot = append(foot, "")
		for _, w := range m.warnings {
			foot = append(foot, m.wrap(w, m.warn)...)
		}
	}
	foot = append(foot, "")
	// The subagent sessions folded into the chosen rows are exported too: counted apart, so the
	// count matches the ids the export names.
	sessions := fmt.Sprintf("%d sessions", n)
	if sub := len(m.Chosen()) - n; sub > 0 {
		sessions += fmt.Sprintf(" (+%d subagent)", sub)
	}
	foot = append(foot, m.wrap(fmt.Sprintf("%s, %s model calls, to %s", sessions, Count(calls), Clean(m.out)), lipgloss.NewStyle())...)
	if labelled > 0 {
		foot = append(foot, m.wrap(fmt.Sprintf("%d of them are labelled. The labels go into the file with them; a dataset may leave labelled sessions out.", labelled), m.warn)...)
	}
	if m.checks != "" {
		foot = append(foot, m.wrap(m.checks, m.faint)...)
	}
	if m.note != "" {
		foot = append(foot, m.wrap(m.note, m.warn)...)
	}
	foot = append(foot, "", fit("  "+m.bold.Render("y")+" export   "+m.bold.Render("n")+" go back   q quit without exporting", m.width))
	return head, foot, groups
}

// reviewBody is the chosen sessions in at most room lines (one line when room is less).
func (m Model) reviewBody(groups []chosenGroup, room int) []string {
	perSession := 0
	for _, g := range groups {
		perSession += 1 + len(g.rows)
	}
	var out []string
	if perSession <= room {
		for _, g := range groups {
			out = append(out, fit("  "+m.bold.Render(g.name), m.width))
			for _, s := range g.rows {
				l := ""
				if len(s.Labels) > 0 {
					l = "  " + m.warn.Render("! "+LabelText(s.Labels))
				}
				out = append(out, fit(fmt.Sprintf("    %s  %s calls  %s%s", s.Start.Local().Format("Jan 02 15:04"), Count(s.Calls), s.Title, l), m.width))
			}
		}
		return out
	}
	top, end := 0, len(groups)
	paged := len(groups) > room
	if paged {
		window := max(1, room-1) // the last line says which projects are shown
		top = m.pageTop(len(groups), window)
		end = top + window
	}
	for _, g := range groups[top:end] {
		l := ""
		if g.labelled > 0 {
			l = "  " + m.warn.Render(fmt.Sprintf("! %d labelled", g.labelled))
		}
		out = append(out, fit(fmt.Sprintf("  %s  %d sessions, %s calls%s", m.bold.Render(g.name), len(g.rows), Count(g.calls), l), m.width))
	}
	if paged && room >= 2 {
		page := fmt.Sprintf("  projects %d-%d of %d   ↑↓ scroll", top+1, end, len(groups))
		if !m.reviewAllSeen() {
			page += "   (see them all before y)"
		}
		out = append(out, fit(m.faint.Render(page), m.width))
	}
	return out
}

// wrap is plain text s in lines that fit the width, each indented by two spaces and rendered in
// st: a warning cut at the edge of the screen would lose its end.
func (m Model) wrap(s string, st lipgloss.Style) []string {
	var out []string
	for _, l := range strings.Split(ansi.Wrap(s, max(20, m.width-2), ""), "\n") {
		out = append(out, "  "+st.Render(l))
	}
	return out
}

// fit cuts s to width columns, as the terminal shows them, keeping its colour codes whole.
func fit(s string, width int) string {
	if width <= 0 {
		return s
	}
	return ansi.Truncate(s, width, "…")
}
