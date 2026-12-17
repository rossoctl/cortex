package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/rossoctl/cortex/cmd/agentop/exportpick"
)

// chooseServer answers the session list, the labels and the export, and records the sessions
// the export asked for.
func chooseServer(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/sessions":
			_, _ = w.Write([]byte(`{"sessions":[` +
				`{"id":"s1","createdAt":"2026-11-28T14:02:00Z","updatedAt":"2026-11-28T15:02:00Z","eventCount":4,"active":false,"title":"first","projects":["/src/a"]},` +
				`{"id":"s2","createdAt":"2026-11-27T09:00:00Z","updatedAt":"2026-11-27T09:30:00Z","eventCount":2,"active":false,"title":"second","projects":["/src/b"]}]}`))
		case "/v1/content-labels":
			_, _ = w.Write([]byte(`{"markerCheck":true,"clientCheck":false,"sessions":{"s1":{"calls":3,"labels":["confidential-marker"]},"s2":{"calls":1}}}`))
		case "/v1/content-export":
			mu.Lock()
			asked = r.URL.Query()["session"]
			mu.Unlock()
			_, _ = w.Write([]byte(`{"cortex":{}}` + "\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string { mu.Lock(); defer mu.Unlock(); return asked }
}

// --list prints one row per session, with its labels, and which checks were off.
func TestExportContent_List(t *testing.T) {
	srv, _ := chooseServer(t)
	var stdout, stderr bytes.Buffer
	if code := runExportContent([]string{"--list", "--endpoint", srv.URL}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "s1\t/src/a\t2026-11-28T14:02:00Z\t1h00m\t3\t0\tconfidential-marker\t-\tfirst") ||
		!strings.Contains(out, "s2\t/src/b") || !strings.Contains(stderr.String(), "label checks off (no list in ~/.cortex): client") ||
		!strings.Contains(stderr.String(), "No client names set; add yours to ") || !strings.Contains(stderr.String(), "export-clients.txt") {
		t.Errorf("stdout:\n%s\nstderr:\n%s", out, stderr.String())
	}
}

// --choose exports exactly what the picker confirmed; a picker left without confirming exports
// nothing.
func TestExportContent_Choose(t *testing.T) {
	srv, asked := chooseServer(t)
	oldTerm, oldRun := chooseOnTerminal, runPicker
	t.Cleanup(func() { chooseOnTerminal, runPicker = oldTerm, oldRun })
	chooseOnTerminal = func() bool { return true }
	keys := []string{"down", " ", "enter", "y"}
	runPicker = func(m exportpick.Model) (exportpick.Model, error) {
		for _, k := range keys {
			msg := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)}
			switch k {
			case "down":
				msg = tea.KeyMsg{Type: tea.KeyDown}
			case "enter":
				msg = tea.KeyMsg{Type: tea.KeyEnter}
			case " ":
				msg = tea.KeyMsg{Type: tea.KeySpace, Runes: []rune(" ")}
			}
			next, _ := m.Update(msg)
			m = next.(exportpick.Model)
		}
		return m, nil
	}
	out := filepath.Join(t.TempDir(), "x.jsonl")
	var stdout, stderr bytes.Buffer
	if code := runExportContent([]string{"--choose", "--out", out, "--endpoint", srv.URL}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	if got := asked(); len(got) != 1 || got[0] != "s1" {
		t.Errorf("exported %v, want [s1]", got)
	}
	keys = []string{" ", "q"}
	stderr.Reset()
	if code := runExportContent([]string{"--choose", "--out", out + "2", "--endpoint", srv.URL}, &stdout, &stderr); code != 0 ||
		!strings.Contains(stderr.String(), "nothing exported") {
		t.Errorf("quit: exit %d: %s", code, stderr.String())
	}
}

// An --out that cannot be written is refused before the picker opens, not after the person has
// chosen (from the hostile review).
func TestExportContent_ChooseChecksOutFirst(t *testing.T) {
	srv, _ := chooseServer(t)
	oldTerm, oldRun := chooseOnTerminal, runPicker
	t.Cleanup(func() { chooseOnTerminal, runPicker = oldTerm, oldRun })
	chooseOnTerminal = func() bool { return true }
	ran := false
	runPicker = func(m exportpick.Model) (exportpick.Model, error) { ran = true; return m, nil }
	existing := filepath.Join(t.TempDir(), "x.jsonl")
	if err := os.WriteFile(existing, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"--choose", "--out", existing},
		{"--choose", "--out", existing + ".gz"},
		{"--choose", "--gzip", "--out", existing + "2"},
	} {
		var stdout, stderr bytes.Buffer
		if code := runExportContent(append(args, "--endpoint", srv.URL), &stdout, &stderr); code == 0 || ran {
			t.Errorf("%v: exit %d, picker ran %v: %s", args, code, ran, stderr.String())
		}
	}
}

// An --out that cannot even be looked at (here a name the system refuses) is refused before the
// picker opens: only a file that is not there is free (from the review of #2402).
func TestExportContent_ChooseRefusesAnOutItCannotInspect(t *testing.T) {
	srv, _ := chooseServer(t)
	oldTerm, oldRun := chooseOnTerminal, runPicker
	t.Cleanup(func() { chooseOnTerminal, runPicker = oldTerm, oldRun })
	chooseOnTerminal = func() bool { return true }
	ran := false
	runPicker = func(m exportpick.Model) (exportpick.Model, error) { ran = true; return m, nil }
	bad := filepath.Join(t.TempDir(), "x\x00y.jsonl")
	var stdout, stderr bytes.Buffer
	if code := runExportContent([]string{"--choose", "--out", bad, "--endpoint", srv.URL}, &stdout, &stderr); code != 1 || ran {
		t.Errorf("exit %d, picker ran %v: %s", code, ran, stderr.String())
	}
}

// The sessions chosen from one proxy's list are exported from that proxy: the local proxy is
// found once, even if its configuration changes while the picker is open (from the review of
// #2402).
func TestExportContent_ChooseExportsFromTheListedProxy(t *testing.T) {
	listed, askedListed := chooseServer(t)
	other, askedOther := chooseServer(t)
	oldTerm, oldRun, oldEnd := chooseOnTerminal, runPicker, exportEndpoint
	t.Cleanup(func() { chooseOnTerminal, runPicker, exportEndpoint = oldTerm, oldRun, oldEnd })
	chooseOnTerminal = func() bool { return true }
	calls := 0
	exportEndpoint = func() string {
		calls++
		if calls == 1 {
			return listed.URL
		}
		return other.URL // the configuration changed
	}
	runPicker = func(m exportpick.Model) (exportpick.Model, error) {
		for _, k := range []tea.KeyMsg{{Type: tea.KeyDown}, {Type: tea.KeySpace, Runes: []rune(" ")}, {Type: tea.KeyEnter},
			{Type: tea.KeyRunes, Runes: []rune("y")}} {
			next, _ := m.Update(k)
			m = next.(exportpick.Model)
		}
		return m, nil
	}
	var stdout, stderr bytes.Buffer
	out := filepath.Join(t.TempDir(), "x.jsonl")
	if code := runExportContent([]string{"--choose", "--out", out}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	if got := askedListed(); len(got) != 1 || got[0] != "s1" || askedOther() != nil || calls != 1 {
		t.Errorf("listed proxy exported %v, the other %v; endpoint found %d times", got, askedOther(), calls)
	}
}

// The client hint names the ~/.cortex of the account Cortex runs as, never a path from this
// command's home, which Cortex need not read (from the review of #2402).
func TestExportContent_ClientHintNamesCortexsAccount(t *testing.T) {
	srv, _ := chooseServer(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	var stdout, stderr bytes.Buffer
	if code := runExportContent([]string{"--list", "--endpoint", srv.URL}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	if e := stderr.String(); strings.Contains(e, home) || !strings.Contains(e, "the account Cortex runs as") {
		t.Errorf("stderr:\n%s", e)
	}
}

// The flags that do not go with --list or --choose are refused, and --choose needs a terminal.
func TestExportContent_ChooseAndListFlags(t *testing.T) {
	old := chooseOnTerminal
	t.Cleanup(func() { chooseOnTerminal = old })
	chooseOnTerminal = func() bool { return false }
	for args, want := range map[string]string{
		"--list --choose --out x": "use one",
		"--list --session s1":     "drop --session",
		"--list --out x":          "--list writes no export",
		"--choose":                "give it with --out",
		"--choose --out x":        "needs a terminal",
	} {
		var stdout, stderr bytes.Buffer
		if code := runExportContent(strings.Fields(args), &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), want) {
			t.Errorf("%s: exit %d: %s", args, code, stderr.String())
		}
	}
}

// projectServer answers the session list, the labels and the export for the --project tests:
// two sessions in /src/a (one with no model calls) and one in /src/b.
func projectServer(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/sessions":
			_, _ = w.Write([]byte(`{"sessions":[` +
				`{"id":"s1","createdAt":"2026-11-28T14:02:00Z","updatedAt":"2026-11-28T15:02:00Z","eventCount":4,"active":false,"title":"first","projects":["/src/a"]},` +
				`{"id":"s9","createdAt":"2026-11-27T10:00:00Z","updatedAt":"2026-11-27T10:10:00Z","eventCount":1,"active":false,"title":"empty","projects":["/src/a"]},` +
				`{"id":"s2","createdAt":"2026-11-27T09:00:00Z","updatedAt":"2026-11-27T09:30:00Z","eventCount":2,"active":false,"title":"second","projects":["/src/b"]}]}`))
		case "/v1/content-labels":
			_, _ = w.Write([]byte(`{"markerCheck":true,"clientCheck":true,"sessions":{"s1":{"calls":3},"s9":{"calls":0},"s2":{"calls":1}}}`))
		case "/v1/content-export":
			mu.Lock()
			asked = r.URL.Query()["session"]
			mu.Unlock()
			_, _ = w.Write([]byte(`{"cortex":{}}` + "\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string { mu.Lock(); defer mu.Unlock(); return asked }
}

// --project exports every session of the named project — as space on its row in --choose would —
// and leaves out the rows that cannot be exported, saying so.
func TestExportContent_Project(t *testing.T) {
	srv, asked := projectServer(t)
	out := filepath.Join(t.TempDir(), "p.jsonl")
	var stdout, stderr bytes.Buffer
	if code := runExportContent([]string{"--project", "/src/a", "--out", out, "--endpoint", srv.URL}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	if got := asked(); len(got) != 1 || got[0] != "s1" {
		t.Errorf("exported %v, want [s1]", got)
	}
	if e := stderr.String(); !strings.Contains(e, "1 of the project's sessions left out, not exportable (no model calls)") {
		t.Errorf("stderr:\n%s", e)
	}
}

// A --project that names nothing the archive holds lists what it holds, so the right spelling is
// on the screen to copy; a project whose sessions are all unexportable says so instead.
func TestExportContent_ProjectNoMatchAndAllBlocked(t *testing.T) {
	srv, _ := projectServer(t)
	var stdout, stderr bytes.Buffer
	if code := runExportContent([]string{"--project", "/nope", "--endpoint", srv.URL}, &stdout, &stderr); code != 1 ||
		!strings.Contains(stderr.String(), `no project matches "/nope"`) ||
		!strings.Contains(stderr.String(), "  /src/a\n") || !strings.Contains(stderr.String(), "  /src/b") {
		t.Errorf("no match: exit %d:\n%s", code, stderr.String())
	}
	stderr.Reset()
	blocked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/sessions":
			_, _ = w.Write([]byte(`{"sessions":[{"id":"s0","createdAt":"2026-11-28T14:02:00Z","updatedAt":"2026-11-28T15:02:00Z","eventCount":4,"active":false,"projects":["/src/c"]}]}`))
		case "/v1/content-labels":
			_, _ = w.Write([]byte(`{"markerCheck":true,"clientCheck":true,"sessions":{"s0":{"calls":0}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(blocked.Close)
	if code := runExportContent([]string{"--project", "/src/c", "--endpoint", blocked.URL}, &stdout, &stderr); code != 1 ||
		!strings.Contains(stderr.String(), "every session of /src/c is not exportable (no model calls)") {
		t.Errorf("all blocked: exit %d:\n%s", code, stderr.String())
	}
}
