package exportpick

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/rossoctl/cortex/cmd/agentop/apiclient"
	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/session"
)

func sum(id, parent string, at time.Time) session.SessionSummary {
	return session.SessionSummary{ID: id, CreatedAt: at, UpdatedAt: at.Add(time.Minute), ParentSession: model.LenientString(parent),
		Projects: []string{"/src/p"}, TotalTokens: 10}
}

func labelsFor(ids ...string) apiclient.ContentLabels {
	l := apiclient.ContentLabels{Sessions: map[string]apiclient.SessionLabels{}}
	for _, id := range ids {
		l.Sessions[id] = apiclient.SessionLabels{Calls: 1}
	}
	return l
}

func everyID(groups []Group) []string {
	var out []string
	for _, g := range groups {
		for _, s := range g.Sessions {
			out = append(out, s.IDs()...)
		}
	}
	slices.Sort(out)
	return out
}

// A subagent's subagent folds into the topmost session; sessions whose parents loop are each a
// row; a session listed twice is one row, its subagent once; the default and pending buckets are
// left out. Nothing listed is lost (from the hostile review).
func TestBuild_AncestorsLoopsAndDuplicates(t *testing.T) {
	sums := []session.SessionSummary{
		sum("A", "", t0), sum("B", "A", t0.Add(time.Minute)), sum("C", "B", t0.Add(2*time.Minute)),
		sum("X", "Y", t0.Add(-time.Hour)), sum("Y", "X", t0.Add(-2*time.Hour)),
		sum("C", "B", t0.Add(2*time.Minute)), // listed twice
		sum("default", "", t0), sum("pending:123", "", t0),
	}
	groups := Build(sums, labelsFor("A", "B", "C", "X", "Y", "default", "pending:123"), "")
	if got := everyID(groups); !slices.Equal(got, []string{"A", "B", "C", "X", "Y"}) {
		t.Fatalf("ids %v", got)
	}
	var a Session
	for _, s := range groups[0].Sessions {
		if s.ID == "A" {
			a = s
		}
	}
	if !slices.Equal(a.Children, []string{"B", "C"}) || a.Calls != 3 || a.Tokens != 30 {
		t.Errorf("A row %+v", a)
	}
	m := press(New(groups, "", "x"), " ")
	if got := m.Chosen(); len(got) != 5 || !slices.Contains(got, "C") {
		t.Errorf("project chosen %v", got)
	}
}

// Titles, ids and paths reach the terminal with their control and bidi characters replaced: an
// escape sequence from a prompt must not write the clipboard or clear the screen.
func TestBuild_TerminalControlsAreReplaced(t *testing.T) {
	evil := "x\x1b]52;c;aGk=\x07\x1b[2J\u202eboom\x9b31m"
	s := sum("id\x1b[31m", "", t0)
	s.Title, s.Projects = evil, []string{"/src/\x1b[31mp"}
	groups := Build([]session.SessionSummary{s}, labelsFor("id\x1b[31m"), "")
	var list bytes.Buffer
	if err := WriteList(&list, groups); err != nil {
		t.Fatal(err)
	}
	for name, out := range map[string]string{"picker": New(groups, "", "x").View(), "list": list.String(), "review": press(New(groups, "", "x"), " ", "enter").View()} {
		for _, bad := range []string{"\x1b", "\x07", "\u202e", "\x9b"} {
			if strings.Contains(out, bad) {
				t.Errorf("%s holds %q:\n%q", name, bad, out)
			}
		}
	}
	if got := press(New(groups, "", "x"), "down", " ").Chosen(); !slices.Equal(got, []string{"id\x1b[31m"}) {
		t.Errorf("the export must still name the real id: %q", got)
	}
}

// Chosen names each id once, even when rows share a subagent, so the export never writes a
// session's lines twice.
func TestPicker_ChosenNamesEachIDOnce(t *testing.T) {
	groups := []Group{{Project: "/p", Sessions: []Session{
		{ID: "A", Calls: 1, Children: []string{"C", "C"}},
		{ID: "B", Calls: 1, Children: []string{"C"}},
	}}}
	m := press(New(groups, "", "x"), " ")
	if got := m.Chosen(); !slices.Equal(got, []string{"A", "C", "B"}) {
		t.Errorf("chosen %v", got)
	}
}

// With no client names set, the list says where to add them, on one line under its header.
func TestPicker_ClientHint(t *testing.T) {
	m := New(nil, "", "x").WithHint(ClientHint(`C:\Users\x\.cortex\export-clients.txt`))
	if v := m.View(); !strings.Contains(v, `No client names set; add yours to C:\Users\x\.cortex\export-clients.txt`) {
		t.Errorf("view:\n%s", v)
	}
	if v := New(nil, "", "x").View(); strings.Contains(v, "client names") {
		t.Errorf("hint without WithHint:\n%s", v)
	}
}

// A review of many sessions fits the screen, one line per project, so its question stays on it;
// its warnings are shown.
func TestPicker_LongReviewFitsAndWarns(t *testing.T) {
	var sums []session.SessionSummary
	var ids []string
	for i := range 40 {
		id := fmt.Sprintf("s%02d", i)
		sums = append(sums, sum(id, "", t0.Add(time.Duration(i)*time.Minute)))
		ids = append(ids, id)
	}
	m := New(Build(sums, labelsFor(ids...), ""), "", "x").WithWarnings("UNREDACTED (--raw): test")
	next, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m = press(next.(Model), " ", "enter")
	v := m.View()
	if lines := strings.Count(v, "\n"); lines > 24 || !strings.Contains(v, "Export these sessions?") ||
		!strings.Contains(v, "40 sessions") || !strings.Contains(v, "UNREDACTED") {
		t.Errorf("%d lines:\n%s", lines, v)
	}
}

// After shrinking and growing the terminal, the list fills the screen again.
func TestPicker_ResizeRefills(t *testing.T) {
	var sums []session.SessionSummary
	var ids []string
	for i := range 40 {
		id := fmt.Sprintf("s%02d", i)
		sums = append(sums, sum(id, "", t0.Add(time.Duration(i)*time.Minute)))
		ids = append(ids, id)
	}
	var m tea.Model = New(Build(sums, labelsFor(ids...), ""), "", "x")
	m, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	for range 40 {
		m, _ = m.Update(key("down"))
	}
	m, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 2})
	m, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	if rows := strings.Count(m.View(), "calls"); rows < 15 {
		t.Errorf("%d rows shown after a resize:\n%s", rows, m.View())
	}
}

// On Windows a folder written in another case, or with the other slash, is one project.
func TestBuild_WindowsPathsGroup(t *testing.T) {
	old := foldPaths
	t.Cleanup(func() { foldPaths = old })
	foldPaths = true
	a, b, c := sum("a", "", t0), sum("b", "", t0.Add(-time.Minute)), sum("c", "", t0.Add(-2*time.Minute))
	a.Projects, b.Projects, c.Projects = []string{`C:\src\x`}, []string{`c:\SRC\x`}, []string{`C:/src/x`}
	if g := Build([]session.SessionSummary{a, b, c}, labelsFor("a", "b", "c"), ""); len(g) != 1 {
		t.Errorf("%d groups", len(g))
	}
	foldPaths = false
	d := sum("d", "", t0)
	d.Projects = []string{"/home/Dan/x"}
	if g := Build([]session.SessionSummary{d}, labelsFor("d"), "/home/dan"); g[0].Project != "/home/Dan/x" {
		t.Errorf("another user's home shown as ~: %q", g[0].Project)
	}
}
