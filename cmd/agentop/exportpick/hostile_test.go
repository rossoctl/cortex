package exportpick

import (
	"bytes"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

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

// With no client names set, the list says where to add them, under its header: in the ~/.cortex
// of the account Cortex runs as, which need not be the picker's (from the review of #2402).
func TestPicker_ClientHint(t *testing.T) {
	m := New(nil, "", "x").WithHint(ClientHint())
	m.width = 200
	if v := m.View(); !strings.Contains(v, "No client names set; add yours to export-clients.txt in the ~/.cortex folder of the account Cortex runs as") {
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
	if lines := screenLines(v); lines > 24 || !strings.Contains(v, "Export these sessions?") ||
		!strings.Contains(v, "40 sessions") || !strings.Contains(v, "UNREDACTED") {
		t.Errorf("%d lines:\n%s", lines, v)
	}
}

// screenLines is how many lines bubbletea paints for a view: it splits on "\n", so a trailing
// newline is one more (empty) line, and it keeps only the last height of them.
func screenLines(v string) int { return len(strings.Split(v, "\n")) }

// manyProjects is a picker over n sessions in p projects, every session chosen.
func manyProjects(n, p int, checks string, warnings ...string) Model {
	var sums []session.SessionSummary
	var ids []string
	for i := range n {
		id := fmt.Sprintf("s%02d", i)
		s := sum(id, "", t0.Add(time.Duration(i)*time.Minute))
		s.Projects = []string{fmt.Sprintf("/src/project-%02d", i%p)}
		sums = append(sums, s)
		ids = append(ids, id)
	}
	m := New(Build(sums, labelsFor(ids...), ""), checks, "x.jsonl").WithWarnings(warnings...)
	for _, id := range ids {
		m.chosen[id] = true
	}
	return m
}

// projectsOn is the /src/project-NN names a view shows.
func projectsOn(v string) []string { return projectName.FindAllString(ansi.Strip(v), -1) }

var projectName = regexp.MustCompile(`/src/project-\d\d`)

// The review never grows past the screen, whose top bubbletea would drop, and names every project
// to be exported: those that do not fit are paged, ↑↓ scrolls them, and y exports only once each
// has been on the screen. 40 sessions over 20 projects with both warnings and the checks line at
// 80x24 was 31 lines; then a line counted the projects that did not fit and named none of them
// (from the review of #2402).
func TestPicker_ReviewNeverPastTheScreen(t *testing.T) {
	since := SinceWarning("7d")
	raw := "UNREDACTED (--raw): the file holds every secret these sessions saw. Keep it on this machine."
	paged := 0
	for _, size := range [][2]int{{80, 24}, {60, 20}, {100, 30}, {80, 18}, {120, 50}} {
		m := manyProjects(40, 20, "label checks off (no list in ~/.cortex): marking, client", since, raw)
		next, _ := m.Update(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		m = press(next.(Model), "enter")
		seen := map[string]bool{}
		for range 40 {
			v := m.View()
			if n := screenLines(v); n > size[1] || !strings.Contains(v, "Export these sessions?") ||
				!strings.Contains(v, "40 sessions, 40 model calls") || !strings.Contains(v, " export ") {
				t.Fatalf("%dx%d: %d lines:\n%s", size[0], size[1], n, v)
			}
			for _, p := range projectsOn(v) {
				seen[p] = true
			}
			if len(seen) == 20 {
				break
			}
			if press(m, "y").Confirmed() {
				t.Fatalf("%dx%d: y exported with %d of 20 projects shown:\n%s", size[0], size[1], len(seen), v)
			}
			if !strings.Contains(ansi.Strip(v), " of 20 ") {
				t.Fatalf("%dx%d: projects left off with no line saying so:\n%s", size[0], size[1], v)
			}
			m = press(m, "down")
		}
		if len(seen) != 20 {
			t.Errorf("%dx%d: scrolling showed %d of 20 projects", size[0], size[1], len(seen))
			continue
		}
		if m.reviewTop > 0 {
			paged++
		}
		if !press(m, "y").Confirmed() {
			t.Errorf("%dx%d: y did not export once every project was shown:\n%s", size[0], size[1], m.View())
		}
	}
	if paged == 0 {
		t.Error("no size paged the projects: the test checks nothing")
	}
}

// Jumping to the last page does not count the pages it passed as shown: y still asks to scroll,
// and ↑ back through them lets it export.
func TestPicker_ReviewJumpCountsOnlyTheLastPage(t *testing.T) {
	m := manyProjects(40, 20, "", "UNREDACTED (--raw): test")
	next, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 18})
	m = press(next.(Model), "enter", "end")
	// The newest project is listed first, so the last page holds project-00 and not project-19.
	if v := m.View(); !slices.Contains(projectsOn(v), "/src/project-00") || slices.Contains(projectsOn(v), "/src/project-19") {
		t.Fatalf("end did not show the last page:\n%s", v)
	}
	if r := press(m, "y"); r.Confirmed() || !strings.Contains(r.View(), "see every project") {
		t.Fatalf("y exported after a jump past the middle:\n%s", r.View())
	}
	for range 20 {
		m = press(m, "up")
	}
	if !press(m, "y").Confirmed() {
		t.Errorf("y did not export after ↑ through every page:\n%s", m.View())
	}
}

// A screen too short for the review shows none: only a line asking for a taller window, within
// the screen, and y exports nothing there. n still goes back. At 80x10, 80x12 and 40x14 the review
// was 13 to 17 lines, its title and projects dropped off the top (from the review of #2402).
func TestPicker_ShortScreenShowsNoReview(t *testing.T) {
	raw := "UNREDACTED (--raw): the file holds every secret these sessions saw. Keep it on this machine."
	for _, size := range [][2]int{{80, 10}, {80, 12}, {40, 14}, {80, 3}} {
		m := manyProjects(40, 20, "label checks off (no list in ~/.cortex): marking, client", SinceWarning("7d"), raw)
		next, _ := m.Update(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		m = press(next.(Model), "enter")
		v := m.View()
		words := strings.Join(strings.Fields(ansi.Strip(v)), " ")
		if n := screenLines(v); n > size[1] || strings.Contains(v, "Export these sessions?") || !strings.Contains(words, "Make the window taller to review the export.") {
			t.Errorf("%dx%d: %d lines:\n%s", size[0], size[1], n, v)
		}
		if press(m, "y").Confirmed() {
			t.Errorf("%dx%d: y confirmed an export the screen did not show", size[0], size[1])
		}
		if back := press(m, "n"); back.reviewing {
			t.Errorf("%dx%d: n did not go back", size[0], size[1])
		}
		next, _ = m.Update(tea.WindowSizeMsg{Width: size[0], Height: 40})
		if v := next.(Model).View(); !strings.Contains(v, "Export these sessions?") {
			t.Errorf("%dx%d: no review once the window is taller:\n%s", size[0], size[1], v)
		}
	}
}

// The review counts the subagent sessions its rows bring along apart, so its count matches the
// ids the export names (from the review of #2402); with none, it says nothing of them.
func TestPicker_ReviewCountsSubagents(t *testing.T) {
	groups := []Group{{Project: "/p", Sessions: []Session{
		{ID: "A", Calls: 2, Children: []string{"A1", "A2"}},
		{ID: "B", Calls: 1, Children: []string{"B1"}},
		{ID: "C", Calls: 1},
	}}}
	v := press(New(groups, "", "x"), " ", "enter").View()
	if !strings.Contains(v, "3 sessions (+3 subagent), 4 model calls") {
		t.Errorf("review:\n%s", v)
	}
	if v := press(New(groups, "", "x"), "G", " ", "enter").View(); !strings.Contains(v, "1 sessions, 1 model calls") || strings.Contains(v, "subagent") {
		t.Errorf("review without subagents:\n%s", v)
	}
}

// The --since warning says what the window covers: the call counts and labels, not the tokens and
// duration, which are the whole session's (from the review of #2402).
func TestSinceWarning_SaysWhatItCovers(t *testing.T) {
	if w := SinceWarning("7d"); !strings.Contains(w, "last 7d") || !strings.Contains(w, "the tokens and durations for whole sessions") {
		t.Errorf("warning %q", w)
	}
}

// The list keeps its header on the screen with the checks line, the hint and a note all shown:
// the note line is kept, empty, when there is no note (from the review of #2402).
func TestPicker_ListNeverPastTheScreen(t *testing.T) {
	m := manyProjects(40, 1, "label checks off (no list in ~/.cortex): marking, client")
	m.chosen = map[string]bool{}
	m = m.WithHint(ClientHint())
	for _, size := range [][2]int{{80, 24}, {60, 20}, {100, 12}} {
		next, _ := m.Update(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		for _, keys := range [][]string{{}, {"enter"}, {"G", "enter"}} {
			v := press(next.(Model), keys...).View()
			if n := screenLines(v); n > size[1] || !strings.Contains(v, "Choose the sessions to export") {
				t.Errorf("%dx%d after %v: %d lines:\n%s", size[0], size[1], keys, n, v)
			}
		}
	}
}

// No line is wider than the screen, where bubbletea would cut it with no sign: the warnings wrap,
// so "Keep it on this machine." is never lost, and the other lines end in "…" (from the review of
// #2402).
func TestPicker_LinesFitTheWidth(t *testing.T) {
	raw := "UNREDACTED (--raw): the file holds every secret these sessions saw. Keep it on this machine."
	for _, w := range []int{60, 80} {
		m := manyProjects(3, 1, "label checks off (no list in ~/.cortex): marking, client", raw).WithHint(ClientHint())
		m.groups[0].Sessions[0].Labels = []string{"client-name"}
		next, _ := m.Update(tea.WindowSizeMsg{Width: w, Height: 40})
		m = next.(Model)
		for name, v := range map[string]string{"list": m.View(), "review": press(m, "enter").View()} {
			for _, l := range strings.Split(v, "\n") {
				if ansi.StringWidth(l) > w {
					t.Errorf("%s at %d columns: a line of %d: %q", name, w, ansi.StringWidth(l), l)
				}
			}
			if name == "review" && !strings.Contains(strings.Join(strings.Fields(ansi.Strip(v)), " "), "Keep it on this machine.") {
				t.Errorf("review at %d columns lost the warning's end:\n%s", w, v)
			}
		}
	}
}

// The review shows where the export goes with its control characters replaced: --out is a file
// name, and one can hold an escape sequence (from the review of #2402).
func TestPicker_ReviewCleansTheOutputPath(t *testing.T) {
	m := manyProjects(1, 1, "")
	m.out = "x\x1b]52;c;aGk=\x07\x1b[2J.jsonl"
	if v := press(m, "enter").View(); strings.ContainsAny(v, "\x1b\x07") || !strings.Contains(v, "to x?]52;c;aGk=??[2J.jsonl") {
		t.Errorf("review:\n%q", v)
	}
}

// Two folders that print alike once cleaned are two projects: choosing one project's header
// chooses its sessions only (from the review of #2402).
func TestBuild_ProjectsThatPrintAlikeStayApart(t *testing.T) {
	old := foldPaths
	t.Cleanup(func() { foldPaths = old })
	foldPaths = false
	a, b := sum("a", "", t0), sum("b", "", t0.Add(-time.Minute))
	a.Projects, b.Projects = []string{"/src/a\nb"}, []string{"/src/a?b"}
	groups := Build([]session.SessionSummary{a, b}, labelsFor("a", "b"), "")
	if len(groups) != 2 || groups[0].Project != "/src/a?b" || groups[1].Project != "/src/a?b" {
		t.Fatalf("groups %+v", groups)
	}
	if got := press(New(groups, "", "x"), " ").Chosen(); !slices.Equal(got, []string{"a"}) {
		t.Errorf("one project's header chose %v", got)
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

// Projects are grouped by the folder as recorded, before ~ stands for the home folder: /home/dan/x
// and a folder recorded as ~/x are two projects, though both show as ~/x (from the review of
// #2402). The same folder, recorded twice, is still one.
func TestBuild_HomeAndATildeFolderAreTwoProjects(t *testing.T) {
	// The folded rule, which holds on every host: on Windows filepath.Clean writes /home/dan with
	// backslashes, which the unfolded rule never matches.
	old := foldPaths
	t.Cleanup(func() { foldPaths = old })
	foldPaths = true
	a, b, c := sum("a", "", t0), sum("b", "", t0.Add(-time.Minute)), sum("c", "", t0.Add(-2*time.Minute))
	a.Projects, b.Projects, c.Projects = []string{"/home/dan/x"}, []string{"~/x"}, []string{"/home/dan/x"}
	g := Build([]session.SessionSummary{a, b, c}, labelsFor("a", "b", "c"), "/home/dan")
	if len(g) != 2 || g[0].Project != "~/x" || g[1].Project != "~/x" || len(g[0].Sessions) != 2 || len(g[1].Sessions) != 1 {
		t.Errorf("%+v", g)
	}
}
