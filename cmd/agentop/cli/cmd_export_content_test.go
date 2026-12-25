package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/cortex/cmd/agentop/exportpick"
)

// The command refuses what it cannot serve before it asks the proxy anything: no session, a
// stray argument, a .gz file without --gzip, --gzip without --out.
func TestExportContent_Usage(t *testing.T) {
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"no session":      {nil, "--session"},
		"stray argument":  {[]string{"--session", "s1", "out.jsonl"}, "unexpected argument"},
		"gz without flag": {[]string{"--session", "s1", "--out", "x.gz"}, "add --gzip"},
		"gzip to stdout":  {[]string{"--session", "s1", "--gzip"}, "--gzip writes a file"},
		"force to stdout": {[]string{"--session", "s1", "--force"}, "--force is for --out"},
		// --timeout is checked before the proxy or the picker is touched, like the output flags.
		"negative timeout": {[]string{"--session", "s1", "--timeout", "-45m"}, "cannot be negative"},
		"not a duration":   {[]string{"--session", "s1", "--timeout", "soon"}, "invalid value"},
		// --project is a fourth way to pick the sessions, refused beside the other three.
		"project with session": {[]string{"--session", "s1", "--project", "x"}, "drop --session"},
		"project with choose":  {[]string{"--project", "x", "--choose", "--out", "f"}, "use one"},
		// --request-body is checked before the proxy is asked, in the case written only.
		"bad request body":  {[]string{"--session", "s1", "--request-body", "translated"}, "forwarded, original or both"},
		"request body case": {[]string{"--session", "s1", "--request-body", "Original"}, "forwarded, original or both"},
		// --list writes no export, so --timeout is refused beside the flags it cannot use.
		"list with timeout": {[]string{"--list", "--timeout", "5m"}, "and --timeout"},
	} {
		var stdout, stderr bytes.Buffer
		if code := runExportContent(tc.args, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), tc.want) {
			t.Errorf("%s: exit %d, stderr %q; want 2 and %q", name, code, stderr.String(), tc.want)
		}
	}
}

// The progress printer says where a streaming export is at most once per interval, and only
// once new lines have arrived: a fast export says nothing, a record still incomplete says
// nothing (zero complete lines is not progress, though its bytes are arriving), a stalled
// stream repeats nothing, and the clock is the test's, not the machine's.
func TestProgressPrinter(t *testing.T) {
	start := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	now := start
	var b bytes.Buffer
	p := newProgressPrinter(&b)
	p.now = func() time.Time { return now }
	p.last = start

	// A first record still incomplete past the interval says nothing.
	p.report(0, 500)
	now = now.Add(31 * time.Second)
	p.report(0, 800)
	if b.Len() != 0 {
		t.Errorf("no complete line: %q", b.String())
	}

	// The first complete line, past the interval, says so.
	p.report(1, 900)
	if got, want := b.String(), "  1 lines, 900B so far\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}

	// New lines inside the interval are held…
	b.Reset()
	now = now.Add(10 * time.Second)
	p.report(2, 1000)
	if b.Len() != 0 {
		t.Errorf("inside the interval: %q", b.String())
	}
	// …until it passes, and nothing new has arrived keeps it silent even past it.
	now = now.Add(25 * time.Second)
	p.report(3, 1100)
	if got, want := b.String(), "  3 lines, 1.1kB so far\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	b.Reset()
	now = now.Add(31 * time.Second)
	p.report(3, 1100)
	if b.Len() != 0 {
		t.Errorf("nothing new: %q", b.String())
	}
}

// lineCounter tells its progress hook the running counts, so the printer sees every write.
func TestLineCounterReportsProgress(t *testing.T) {
	var seen [][2]int64
	var b bytes.Buffer
	l := &lineCounter{w: &b, progress: func(lines, bytes int64) { seen = append(seen, [2]int64{lines, bytes}) }}
	if _, err := l.Write([]byte("one\ntwo\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Write([]byte("three\n")); err != nil {
		t.Fatal(err)
	}
	want := [][2]int64{{2, 8}, {3, 14}}
	if len(seen) != len(want) {
		t.Fatalf("reports %v", seen)
	}
	for i, w := range want {
		if seen[i] != w {
			t.Errorf("report %d is %v, want %v", i, seen[i], w)
		}
	}
}

// --project checks --out before it asks the proxy anything, as --choose does: the labels it
// reads first take minutes on a large archive, and an --out that cannot be written would fail
// after them.
func TestExportContent_ProjectChecksOutFirst(t *testing.T) {
	existing := filepath.Join(t.TempDir(), "x.jsonl")
	if err := os.WriteFile(existing, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := runExportContent([]string{"--project", "~/src/app", "--out", existing}, &stdout, &stderr); code != 1 ||
		!strings.Contains(stderr.String(), "already exists; --force overwrites it") {
		t.Errorf("exit %d: %s", code, stderr.String())
	}
}

// A window that left a session's calls uncounted says so: they are older than it, not absent.
func TestBlockedWhyNamesTheWindow(t *testing.T) {
	rows := []exportpick.Session{{ID: "s1", Blocked: "no model calls"}, {ID: "s2", Blocked: "no model calls"}}
	if got := blockedWhy(rows, ""); !slices.Equal(got, []string{"no model calls"}) {
		t.Errorf("no window: %v", got)
	}
	if got := blockedWhy(rows, "7d"); !slices.Equal(got, []string{"no model calls within --since"}) {
		t.Errorf("window: %v", got)
	}
}
