// Package exportpick is cortex export-content's session picker (--choose) and list (--list): the
// sessions the archive holds, grouped by project, each with its date, length, model calls,
// tokens and labels, for the person to choose what goes into a content export.
//
// NOTHING IS CHOSEN AT FIRST: every session, or every project, is a deliberate choice. A
// subagent's session is folded under the session that started it and goes with it, so an export
// never holds one without the other. A session with no model calls is shown and cannot be chosen.
package exportpick

import (
	"cmp"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/rossoctl/cortex/cmd/agentop/apiclient"
	"github.com/rossoctl/cortex/core/session"
)

// Session is one row: a session with its subagents' sessions folded in.
type Session struct {
	ID       string
	Project  string // the folder it ran in, with the home folder as ~; "" when none was recorded
	Title    string
	Start    time.Time
	Duration time.Duration
	Calls    int
	Tokens   int
	Labels   []string
	// Children are the subagent sessions folded into this one, exported with it.
	Children []string
	// Blocked says why the session cannot be chosen, "" when it can.
	Blocked string
}

// IDs are the session's id and its children's: what choosing it exports.
func (s Session) IDs() []string { return append([]string{s.ID}, s.Children...) }

// Group is one project's sessions, newest first.
type Group struct {
	Project  string
	Sessions []Session
	// raw is the project folder as the archive recorded it, before ~ stands for the home
	// folder: what a full path is matched against (PickProject), so a folder recorded
	// literally as ~/x is not the home's x.
	raw string
}

// Build groups the sessions the archive holds (those labels names; others cannot be exported)
// by project, newest first, folding each subagent session into its topmost listed ancestor, so
// a subagent's subagent goes with the session that started them all. A session whose ancestors
// loop is its own row: nothing listed is ever hidden. The default and pending buckets are no
// one session's and are left out. A session listed twice is one row. home is the home folder,
// shown as ~.
func Build(sums []session.SessionSummary, labels apiclient.ContentLabels, home string) []Group {
	byID := map[string]session.SessionSummary{}
	var ids []string // in list order, each once
	for _, s := range sums {
		if _, ok := labels.Sessions[s.ID]; !ok || s.ID == "default" || strings.HasPrefix(s.ID, "pending:") {
			continue
		}
		if _, dup := byID[s.ID]; !dup {
			ids = append(ids, s.ID)
		}
		byID[s.ID] = s
	}
	// root is the topmost listed ancestor of id: itself when its parent is not listed, or when
	// walking up comes back to a session already seen (a loop).
	root := func(id string) string {
		seen := map[string]bool{id: true}
		cur := id
		for {
			p := string(byID[cur].ParentSession)
			if _, listed := byID[p]; p == "" || !listed {
				return cur
			}
			if seen[p] {
				return id // a loop: this session is its own row
			}
			seen[p] = true
			cur = p
		}
	}
	rootOf := map[string]string{}
	for _, id := range ids {
		rootOf[id] = root(id)
	}
	// A root that is itself in a loop names another session as its root only if that one also
	// roots at itself; otherwise the session stands alone.
	for _, id := range ids {
		if r := rootOf[id]; rootOf[r] != r {
			rootOf[id] = id
		}
	}
	rows := map[string]*Session{}
	// Each row's project key, from its path as recorded, before ~ stands for the home folder: a
	// folder recorded as ~/x is not the home's x (from the review of #2402).
	keys := map[string]string{}
	// Each row's project as recorded, for the same reason: what a full path matches.
	raws := map[string]string{}
	var order []string
	for _, id := range ids {
		if rootOf[id] != id {
			continue
		}
		s := byID[id]
		rows[id] = &Session{ID: id, Project: Clean(project(s, home)), Title: Clean(oneLine(s.Title)), Start: s.CreatedAt,
			Duration: s.UpdatedAt.Sub(s.CreatedAt), Tokens: s.TotalTokens}
		keys[id] = projectKey(project(s, ""))
		raws[id] = project(s, "")
		order = append(order, id)
	}
	labelSets := map[string]map[string]bool{}
	add := func(row *Session, id string) {
		l := labels.Sessions[id]
		row.Calls += l.Calls
		if labelSets[row.ID] == nil {
			labelSets[row.ID] = map[string]bool{}
		}
		for _, x := range l.Labels {
			labelSets[row.ID][x] = true
		}
	}
	for _, id := range ids {
		row := rows[rootOf[id]]
		add(row, id)
		if id == row.ID {
			continue
		}
		s := byID[id]
		row.Children = append(row.Children, id)
		row.Tokens += s.TotalTokens
		if end := s.UpdatedAt; end.After(row.Start.Add(row.Duration)) {
			row.Duration = end.Sub(row.Start)
		}
	}
	groups := map[string]*Group{}
	var names []string
	for _, id := range order {
		r := rows[id]
		r.Labels = sortedKeys(labelSets[id])
		if r.Calls == 0 {
			r.Blocked = "no model calls"
		}
		k := keys[id]
		g := groups[k]
		if g == nil {
			g = &Group{Project: r.Project, raw: raws[id]}
			groups[k] = g
			names = append(names, k)
		}
		g.Sessions = append(g.Sessions, *r)
	}
	out := make([]Group, 0, len(names))
	for _, n := range names {
		g := groups[n]
		slices.SortStableFunc(g.Sessions, func(a, b Session) int { return b.Start.Compare(a.Start) })
		out = append(out, *g)
	}
	slices.SortStableFunc(out, func(a, b Group) int { return b.Sessions[0].Start.Compare(a.Sessions[0].Start) })
	return out
}

// PickProject is --project's selection: the ids of every session in the groups whose project is
// name — what space on that project's header chooses in the picker, subagents' sessions included,
// in list order, each id once. name matches the project as --list prints it (the home folder as
// ~, or - for the sessions with no project) and as the archive recorded it (the full path),
// either with a trailing separator tolerated (Clean): tab completion adds one. Two folders that
// print the same name are two groups in the picker, and both are taken: the name, not one
// folder, is what was asked for. But a full path matches only the folder as recorded, never a
// cleaned name, so it cannot quietly pull in a folder the person did not name. Rows that cannot
// be exported are left out and returned as blocked, for the command to say so.
func PickProject(groups []Group, name string) (ids []string, blocked []Session) {
	cleaned := filepath.Clean(name)
	matches := func(g Group) bool {
		if name == "-" { // how --list prints a session with no project
			return g.Project == ""
		}
		for _, s := range []string{name, cleaned} {
			if samePath(s, g.Project) || samePath(s, g.raw) {
				return true
			}
		}
		return false
	}
	seen := map[string]bool{}
	for _, g := range groups {
		if !matches(g) {
			continue
		}
		for _, row := range g.Sessions {
			if row.Blocked != "" {
				blocked = append(blocked, row)
				continue
			}
			for _, id := range row.IDs() {
				if !seen[id] { // a safeguard Chosen() kept: no id twice, however the rows fold
					seen[id] = true
					ids = append(ids, id)
				}
			}
		}
	}
	return ids, blocked
}

// project is a session's most recent project folder, the home folder as ~, as recorded: two
// folders that print alike once cleaned (a\nb and a?b) are still two projects. Clean it to show it.
func project(s session.SessionSummary, home string) string {
	if len(s.Projects) == 0 {
		return ""
	}
	p := s.Projects[0]
	if home != "" {
		h := filepath.Clean(home)
		if len(p) >= len(h) && samePath(p[:len(h)], h) && (len(p) == len(h) || p[len(h)] == '/' || p[len(h)] == '\\') {
			p = "~" + p[len(h):]
		}
	}
	return p
}

// foldPaths says paths compare without case and with either slash: Windows' rule. A var so tests
// can run both rules.
var foldPaths = runtime.GOOS == "windows"

func samePath(a, b string) bool {
	if foldPaths {
		return strings.EqualFold(strings.ReplaceAll(a, "/", `\`), strings.ReplaceAll(b, "/", `\`))
	}
	return a == b
}

// projectKey is the key a project is grouped by: on Windows, one folder written in another case
// or with the other slash is the same group.
func projectKey(p string) string {
	if foldPaths {
		return strings.ToLower(strings.ReplaceAll(p, "/", `\`))
	}
	return p
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// Clean is s safe to print on a terminal: control characters (escape sequences start with one)
// and the bidirectional controls that reorder what is shown are each replaced with "?". A title
// is the first prompt as sent, and a session id or a path is the client's choice.
func Clean(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case unicode.IsControl(r), r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069, r == 0x200e, r == 0x200f, r == 0x061c:
			return '?'
		}
		return r
	}, s)
}

func sortedKeys(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// shortLabels are the labels as a row shows them.
var shortLabels = map[string]string{"confidential-marker": "marking", "client-name": "client"}

// LabelText is a row's labels, short, comma-separated.
func LabelText(labels []string) string {
	var out []string
	for _, l := range labels {
		out = append(out, cmp.Or(shortLabels[l], l))
	}
	return strings.Join(out, ",")
}

// Duration is a length as the rows show it: 45s, 35m, 2h10m.
func Duration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	default:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
}

// Count is a number as the rows show it: 950, 12k, 1.2M.
func Count(n int) string {
	switch {
	case n < 1000:
		return fmt.Sprint(n)
	case n < 1_000_000:
		return fmt.Sprintf("%dk", n/1000)
	default:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	}
}
