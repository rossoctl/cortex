package cli

import (
	"bytes"
	"strings"
	"testing"
	"time"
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
	} {
		var stdout, stderr bytes.Buffer
		if code := runExportContent(tc.args, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), tc.want) {
			t.Errorf("%s: exit %d, stderr %q; want 2 and %q", name, code, stderr.String(), tc.want)
		}
	}
}

// The progress printer says where a streaming export is at most once per interval, and only
// once new lines have arrived: a fast export says nothing, a stalled stream repeats nothing,
// and the clock is the test's, not the machine's.
func TestProgressPrinter(t *testing.T) {
	start := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	now := start
	var b bytes.Buffer
	p := &progressPrinter{w: &b, now: func() time.Time { return now }, last: start, lines: -1}

	// Lines arrive inside the interval: nothing, the summary line will be the report.
	p.report(1, 100)
	p.report(5, 500)
	if b.Len() != 0 {
		t.Errorf("inside the interval: %q", b.String())
	}

	// The interval has passed and lines have arrived: one line.
	now = now.Add(31 * time.Second)
	p.report(6, 600)
	if got, want := b.String(), "  6 lines, 600B so far\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}

	// New lines inside the interval are held…
	b.Reset()
	now = now.Add(10 * time.Second)
	p.report(7, 700)
	if b.Len() != 0 {
		t.Errorf("inside the interval: %q", b.String())
	}
	// …until it passes, and nothing new has arrived keeps it silent even past it.
	now = now.Add(25 * time.Second)
	p.report(8, 800)
	if got, want := b.String(), "  8 lines, 800B so far\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	b.Reset()
	now = now.Add(31 * time.Second)
	p.report(8, 800)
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
