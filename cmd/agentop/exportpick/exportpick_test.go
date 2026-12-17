package exportpick

import (
	"bytes"
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/rossoctl/cortex/cmd/agentop/apiclient"
	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/session"
)

var t0 = time.Date(2026, 11, 28, 14, 2, 0, 0, time.UTC)

// The fixture's paths are Windows paths, matched by Windows' rule on every platform the tests run
// on (TestBuild_WindowsPathsGroup checks the other rule).
func init() { foldPaths = true }

// fixture: two projects; a subagent session under s-main; a session with no calls; a session
// the archive does not hold (absent from the labels), which cannot be exported and is not listed.
func fixture() ([]session.SessionSummary, apiclient.ContentLabels) {
	sums := []session.SessionSummary{
		{ID: "s-main", CreatedAt: t0, UpdatedAt: t0.Add(2 * time.Hour), Title: "Fix the\nretry loop", TotalTokens: 41000,
			Projects: []string{`C:\Users\dana\src\payments`}},
		{ID: "s-sub", CreatedAt: t0.Add(time.Hour), UpdatedAt: t0.Add(3 * time.Hour), TotalTokens: 9000,
			ParentSession: model.LenientString("s-main"), Projects: []string{`C:\Users\dana\src\payments`}},
		{ID: "s-old", CreatedAt: t0.Add(-24 * time.Hour), UpdatedAt: t0.Add(-23 * time.Hour), Title: "Add a test",
			Projects: []string{`C:\Users\dana\src\payments`}},
		{ID: "s-tools", CreatedAt: t0.Add(-time.Hour), UpdatedAt: t0.Add(-time.Hour + 35*time.Minute), Title: "Tools work",
			Projects: []string{"/opt/tools"}},
		{ID: "s-empty", CreatedAt: t0.Add(-2 * time.Hour), UpdatedAt: t0.Add(-2 * time.Hour), Projects: []string{"/opt/tools"}},
		{ID: "default", CreatedAt: t0},
	}
	labels := apiclient.ContentLabels{MarkerCheck: true, Sessions: map[string]apiclient.SessionLabels{
		"s-main":  {Calls: 40},
		"s-sub":   {Calls: 2, Labels: []string{"client-name"}},
		"s-old":   {Calls: 12},
		"s-tools": {Calls: 5, Labels: []string{"confidential-marker"}},
		"s-empty": {Calls: 0},
	}}
	return sums, labels
}

func TestBuild_GroupsFoldsAndLabels(t *testing.T) {
	sums, labels := fixture()
	groups := Build(sums, labels, `C:\Users\Dana`)
	if len(groups) != 2 || groups[0].Project != `~\src\payments` || groups[1].Project != "/opt/tools" {
		t.Fatalf("groups %+v", groups)
	}
	main := groups[0].Sessions[0]
	if main.ID != "s-main" || !slices.Equal(main.Children, []string{"s-sub"}) || main.Calls != 42 || main.Tokens != 50000 ||
		!slices.Equal(main.Labels, []string{"client-name"}) || main.Duration != 3*time.Hour || main.Title != "Fix the retry loop" {
		t.Errorf("main row %+v", main)
	}
	if len(groups[0].Sessions) != 2 || groups[0].Sessions[1].ID != "s-old" {
		t.Errorf("payments rows %+v", groups[0].Sessions)
	}
	tools := groups[1].Sessions
	if len(tools) != 2 || tools[1].ID != "s-empty" || tools[1].Blocked == "" || tools[0].Blocked != "" {
		t.Errorf("tools rows %+v", tools)
	}
	for _, g := range groups {
		for _, s := range g.Sessions {
			if s.ID == "default" || s.ID == "s-sub" {
				t.Errorf("%s listed as its own row", s.ID)
			}
		}
	}
}

func key(s string) tea.KeyMsg {
	switch s {
	case "enter":
		return tea.KeyMsg{Type: tea.KeyEnter}
	case "down":
		return tea.KeyMsg{Type: tea.KeyDown}
	case "up":
		return tea.KeyMsg{Type: tea.KeyUp}
	case "pgdown":
		return tea.KeyMsg{Type: tea.KeyPgDown}
	case "end":
		return tea.KeyMsg{Type: tea.KeyEnd}
	case "esc":
		return tea.KeyMsg{Type: tea.KeyEsc}
	case " ":
		return tea.KeyMsg{Type: tea.KeySpace, Runes: []rune(" ")}
	}
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)}
}

func press(m Model, keys ...string) Model {
	for _, k := range keys {
		next, _ := m.Update(key(k))
		m = next.(Model)
	}
	return m
}

func picker() Model {
	sums, labels := fixture()
	return New(Build(sums, labels, `C:\Users\Dana`), ChecksOff(true, false), "x.jsonl")
}

// Nothing is chosen at first, and enter with nothing chosen does not move to the review.
func TestPicker_NothingChosenAtFirst(t *testing.T) {
	m := press(picker(), "enter")
	if len(m.Chosen()) != 0 || m.reviewing || !strings.Contains(m.View(), "Nothing is chosen yet") {
		t.Errorf("chosen %v, reviewing %v:\n%s", m.Chosen(), m.reviewing, m.View())
	}
}

// Space on a project chooses every choosable session in it, subagents included; again clears
// them. A session that cannot be exported is never chosen.
func TestPicker_ProjectToggle(t *testing.T) {
	m := press(picker(), " ")
	if got := m.Chosen(); !slices.Equal(got, []string{"s-main", "s-sub", "s-old"}) {
		t.Errorf("project chosen %v", got)
	}
	m = press(m, " ")
	if len(m.Chosen()) != 0 {
		t.Errorf("second press left %v", m.Chosen())
	}
	// The tools project: header at row 3, then s-tools, then s-empty.
	m = press(m, "down", "down", "down", " ")
	if got := m.Chosen(); !slices.Equal(got, []string{"s-tools"}) {
		t.Errorf("tools project chosen %v", got)
	}
	m = press(m, "down", "down", " ")
	if got := m.Chosen(); !slices.Equal(got, []string{"s-tools"}) || !strings.Contains(m.View(), "cannot be exported") {
		t.Errorf("a blocked session was chosen: %v", got)
	}
}

// Enter shows the review with the chosen sessions and their labels; n goes back, y confirms.
// q quits without confirming.
func TestPicker_ReviewThenConfirm(t *testing.T) {
	m := press(picker(), "down", " ", "enter")
	v := m.View()
	if !m.reviewing || !strings.Contains(v, "Export these sessions?") || !strings.Contains(v, "! client") ||
		!strings.Contains(v, "1 of them are labelled") || !strings.Contains(v, "x.jsonl") || !strings.Contains(v, "label checks off") {
		t.Errorf("review:\n%s", v)
	}
	m = press(m, "n")
	if m.reviewing || m.Confirmed() {
		t.Error("n did not go back")
	}
	m = press(m, "enter", "y")
	if !m.Confirmed() || !slices.Equal(m.Chosen(), []string{"s-main", "s-sub"}) {
		t.Errorf("confirmed %v, chosen %v", m.Confirmed(), m.Chosen())
	}
	if q := press(picker(), " ", "q"); q.Confirmed() {
		t.Error("q confirmed an export")
	}
}

// A labelled session is marked in the list, with its labels.
func TestPicker_ListMarksLabelled(t *testing.T) {
	v := picker().View()
	if !strings.Contains(v, "[client]") || !strings.Contains(v, "[marking]") || !strings.Contains(v, "(+1 subagent)") ||
		!strings.Contains(v, "(no model calls)") || !strings.Contains(v, "0 chosen") {
		t.Errorf("list:\n%s", v)
	}
}

// The checks off are the content checks only: the picker checks no gateway, and never says so
// as if one were off.
func TestChecksOff_ContentChecksOnly(t *testing.T) {
	if got := ChecksOff(false, false); got != "label checks off (no list in ~/.cortex): marking, client" {
		t.Errorf("both off: %q", got)
	}
	if got := ChecksOff(true, true); got != "" {
		t.Errorf("both on: %q", got)
	}
	if LabelText([]string{"confidential-marker", "client-name"}) != "marking,client" {
		t.Errorf("labels %q", LabelText([]string{"confidential-marker", "client-name"}))
	}
}

func TestWriteList(t *testing.T) {
	sums, labels := fixture()
	var b bytes.Buffer
	if err := WriteList(&b, Build(sums, labels, `C:\Users\Dana`)); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(b.String()), "\n")
	if len(lines) != 5 || !strings.HasPrefix(lines[0], "SESSION\tPROJECT") ||
		lines[1] != "s-main\t~\\src\\payments\t2026-11-28T14:02:00Z\t3h00m\t42\t50000\tclient-name\ts-sub\tFix the retry loop" ||
		!strings.Contains(lines[4], "not exportable: no model calls") {
		t.Errorf("list:\n%s", b.String())
	}
}

// PickProject takes what space on a project's header chooses: every session of the named
// project, subagents' sessions included, in list order — the name as --list prints it or as the
// archive recorded it — and leaves out rows that cannot be exported, returning them to be said.
func TestPickProject(t *testing.T) {
	sums, labels := fixture()
	groups := Build(sums, labels, `C:\Users\Dana`)
	for name, tc := range map[string]struct {
		project string
		ids     []string
		blocked int
	}{
		"as the list prints it":                            {`~\src\payments`, []string{"s-main", "s-sub", "s-old"}, 0},
		"as the archive recorded it":                       {`C:\Users\dana\src\payments`, []string{"s-main", "s-sub", "s-old"}, 0},
		"a trailing separator, as tab completion adds one": {"/opt/tools/", []string{"s-tools"}, 1},
		"rows that cannot be exported are left out":        {"/opt/tools", []string{"s-tools"}, 1},
		"no match": {"/nope", nil, 0},
	} {
		ids, blocked := PickProject(groups, tc.project)
		if !slices.Equal(ids, tc.ids) || len(blocked) != tc.blocked {
			t.Errorf("%s: ids %v blocked %d, want %v and %d", name, ids, len(blocked), tc.ids, tc.blocked)
		}
		if len(blocked) > 0 && blocked[0].ID != "s-empty" {
			t.Errorf("%s: blocked %+v", name, blocked)
		}
	}
}

// The name --project matches has edges the fixture above cannot hold, because Build folds and
// cleans it first: "-" is the sessions with no project; a full path matches only the folder as
// recorded, so a folder recorded literally as ~/x is not the home's x; an id is never taken
// twice; and on the non-Windows rule a path matches exactly, case and all.
func TestPickProject_Edges(t *testing.T) {
	groups := []Group{
		{Project: "", raw: ""},
		{Project: "~/x", raw: "~/x"}, // recorded literally, not the home's x
		{Project: "~/src/app", raw: "/home/u/src/app"},
		{Project: "/srv/data", raw: "/srv/data"},
		{Project: "/srv/data", raw: "/alt/srv"}, // two folders that print the same name
	}
	groups[0].Sessions = []Session{{ID: "s-none"}}
	groups[2].Sessions = []Session{{ID: "s-app", Children: []string{"s-sub"}}}
	groups[3].Sessions = []Session{{ID: "s-data", Children: []string{"s-sub"}}} // shares s-sub
	groups[4].Sessions = []Session{{ID: "s-alt"}}

	// "-" is how --list prints a session with no project.
	if ids, _ := PickProject(groups, "-"); !slices.Equal(ids, []string{"s-none"}) {
		t.Errorf("'-': ids %v", ids)
	}
	// A full path names the folder as recorded, never a ~ name: /home/u/x is not ~/x.
	if ids, _ := PickProject(groups, "/home/u/x"); ids != nil {
		t.Errorf("full path matched a literal ~: %v", ids)
	}
	if ids, _ := PickProject(groups, "/home/u/src/app"); !slices.Equal(ids, []string{"s-app", "s-sub"}) {
		t.Errorf("full path: ids %v", ids)
	}
	// Two groups that print the same name are both taken, and a subagent's session shared by
	// their rows is exported once, as Chosen() kept.
	if ids, _ := PickProject(groups, "/srv/data/"); !slices.Equal(ids, []string{"s-data", "s-sub", "s-alt"}) {
		t.Errorf("shared child: ids %v", ids)
	}

	// The non-Windows rule: same case, same slash, or no match. (The fixture above runs under
	// the Windows rule the package's init sets; this is the rule a Mac or Linux runner uses.)
	old := foldPaths
	foldPaths = false
	t.Cleanup(func() { foldPaths = old })
	if ids, _ := PickProject(groups, "/home/u/SRC/app"); ids != nil {
		t.Errorf("case matched exactly: %v", ids)
	}
	if ids, _ := PickProject(groups, "/home/u/src/app/"); !slices.Equal(ids, []string{"s-app", "s-sub"}) {
		t.Errorf("trailing separator: ids %v", ids)
	}
}
