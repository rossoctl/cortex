package cli

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// cutLines is three records in the shape both export endpoints write a line in.
const cutLines = `{"schema":1,"sessionId":"s1","seq":1}
{"schema":1,"sessionId":"s1","seq":2}
{"schema":1,"sessionId":"s1","seq":3}
`

// partLine is the start of a record the stream stops in the middle of.
const partLine = `{"schema":1,"sessionId":"s1","se`

// cutServer writes cutLines, then partLine, then ends as hang says: a reset connection (what the
// proxy does when a walk dies past its first line), or nothing more until the client gives up.
func cutServer(t *testing.T, hang bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = io.WriteString(w, cutLines+partLine)
		w.(http.Flusher).Flush()
		if hang {
			<-r.Context().Done()
			return
		}
		panic(http.ErrAbortHandler)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// exportCmd is one of the two commands, run the way a person runs it.
type exportCmd struct {
	name string
	run  func(args []string, stdout, stderr io.Writer) int
	args []string
}

var exportCmds = []exportCmd{
	{"export", runExport, nil},
	{"export-content", runExportContent, []string{"--session", "s1"}},
}

// readExport reads what an export wrote: a plain file as it is, a gzip file through gzip,
// returning the error reading it ended on.
func readExport(t *testing.T, path string, gz bool) (string, error) {
	t.Helper()
	if !gz {
		b, err := os.ReadFile(path)
		return string(b), err
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("gzip.NewReader(%s): %v", path, err)
	}
	b, err := io.ReadAll(zr)
	return string(b), err
}

// checkCut is what a cut export must leave: exit 1, the whole lines before the cut and not the
// part line, every line parsing, and a gzip file that reads as incomplete.
func checkCut(t *testing.T, c exportCmd, code int, stderr, path string, gz bool) {
	t.Helper()
	if code != 1 {
		t.Fatalf("exit %d, want 1 for a cut export; stderr:\n%s", code, stderr)
	}
	got, rerr := readExport(t, path, gz)
	if got != cutLines {
		t.Fatalf("file holds %q, want the whole lines before the cut and not the part line", got)
	}
	if gz && rerr == nil {
		t.Fatal("reading the gzip file: no error, want the missing trailer to show it is incomplete")
	}
	sc := bufio.NewScanner(strings.NewReader(got))
	for sc.Scan() {
		if !json.Valid(sc.Bytes()) {
			t.Fatalf("line %q does not parse", sc.Text())
		}
	}
	// Both summaries ("N records, … → F", "N lines, … → F") carry the arrow; no failure line does.
	if strings.Contains(stderr, "→") {
		t.Fatalf("stderr = %q, want no success summary over a cut export", stderr)
	}
	if !strings.Contains(stderr, "the export stopped part-way") {
		t.Fatalf("stderr = %q, want the stop named, not blamed on the walk", stderr)
	}
	if c.name != "export-content" {
		return
	}
	want := "holds the 3 complete lines before it"
	if gz {
		want = "holds the 3 complete lines before that point; gzip -dc '" + path + "' recovers them"
	}
	if !strings.Contains(stderr, want) {
		t.Fatalf("stderr = %q, want %q", stderr, want)
	}
}

// A STREAM CUT MID-LINE LEAVES ONLY WHOLE LINES, for both commands, plain and gzip. The proxy
// ends a failed walk between lines, but a connection broken on the way can fall in the middle of
// one, which this server stands for: the file then ended in a part line. A gzip file keeps its documented shape, a stream without its
// trailer, now ending on a whole line, and export-content's message says what gzip -dc recovers.
func TestExport_CutMidLineLeavesWholeLines(t *testing.T) {
	for _, c := range exportCmds {
		for _, gz := range []bool{false, true} {
			name := c.name
			if gz {
				name += "/gzip"
			}
			t.Run(name, func(t *testing.T) {
				srv := cutServer(t, false)
				// A name with a space, so the recovery command has to quote it.
				out := filepath.Join(t.TempDir(), "my export.jsonl")
				args := append([]string{"--endpoint", srv.URL, "--out", out}, c.args...)
				if gz {
					out += ".gz"
					args = append([]string{"--endpoint", srv.URL, "--out", out, "--gzip"}, c.args...)
				}
				var stdout, stderr strings.Builder
				code := c.run(args, &stdout, &stderr)
				checkCut(t, c, code, stderr.String(), out, gz)
			})
		}
	}
}

// AN EXPORT CUT BY ITS OWN BUDGET LEAVES ONLY WHOLE LINES. --timeout ends the request wherever
// the stream is, here in the middle of a line that will never finish.
func TestExportContent_TimeoutMidLineLeavesWholeLines(t *testing.T) {
	c := exportCmds[1]
	for _, gz := range []bool{false, true} {
		name := "plain"
		if gz {
			name = "gzip"
		}
		t.Run(name, func(t *testing.T) {
			srv := cutServer(t, true)
			out := filepath.Join(t.TempDir(), "my export.jsonl")
			args := []string{"--endpoint", srv.URL, "--session", "s1", "--timeout", "2s"}
			if gz {
				out += ".gz"
				args = append(args, "--gzip")
			}
			args = append(args, "--out", out)
			var stdout, stderr strings.Builder
			code := c.run(args, &stdout, &stderr)
			checkCut(t, c, code, stderr.String(), out, gz)
		})
	}
}

// A CLEAN STREAM KEEPS ITS LAST LINE WITHOUT A NEWLINE: it ended, so the line is whole. The file
// holds it, and the summary counts it, lines and bytes, for both commands, plain and gzip; a
// single such line is one line, not "no model calls".
func TestExport_CleanEndWithoutNewlineKeepsAndCountsTheLine(t *testing.T) {
	const last = `{"schema":1,"sessionId":"s1","seq":4}`
	for _, body := range []struct {
		name, text string
		lines      int
	}{{"after whole lines", cutLines + last, 4}, {"alone", last, 1}} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, body.text)
		}))
		t.Cleanup(srv.Close)
		for _, c := range exportCmds {
			unit := "lines"
			if c.name == "export" {
				unit = "records"
			}
			for _, gz := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/gzip=%v", body.name, c.name, gz), func(t *testing.T) {
					out := filepath.Join(t.TempDir(), "export.jsonl")
					args := append([]string{"--endpoint", srv.URL}, c.args...)
					if gz {
						out += ".gz"
						args = append(args, "--gzip")
					}
					var stdout, stderr strings.Builder
					if code := c.run(append(args, "--out", out), &stdout, &stderr); code != 0 {
						t.Fatalf("exit %d, want 0; stderr:\n%s", code, stderr.String())
					}
					got, rerr := readExport(t, out, gz)
					if rerr != nil || got != body.text {
						t.Fatalf("file holds %q (%v), want every line, the last too", got, rerr)
					}
					want := fmt.Sprintf("  %d %s, %dB →", body.lines, unit, len(body.text))
					if !strings.Contains(stderr.String(), want) {
						t.Fatalf("summary %q, want the last line counted (%q)", stderr.String(), want)
					}
					if strings.Contains(stderr.String(), "no model calls") {
						t.Fatalf("stderr %q, want no 'no model calls' over a line that was written", stderr.String())
					}
				})
			}
		}
	}
}

// A FAILED WRITE BLAMES THE DISK, NOT THE EXPORT: a short write can stop mid-line, so "the
// complete lines before it" would be wrong. The server is healthy and sends the whole export.
func TestExportContent_FailedWriteDoesNotBlameTheExport(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, cutLines)
	}))
	t.Cleanup(srv.Close)
	var stderr strings.Builder
	code := runExportContent([]string{"--endpoint", srv.URL, "--session", "s1"},
		errWriter{errors.New("no space left on device")}, &stderr)
	if code != 1 {
		t.Fatalf("exit %d, want 1 when the write fails; stderr:\n%s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "no space left") || !strings.Contains(stderr.String(), "may end in a part line") {
		t.Fatalf("stderr = %q, want the write error and the part-line warning", stderr.String())
	}
	if strings.Contains(stderr.String(), "complete lines") {
		t.Fatalf("stderr = %q, want no whole-lines promise over a failed write", stderr.String())
	}
}

// THE PROGRESS LINE COUNTS ONLY WHOLE LINES WRITTEN. lineCounter sits after wholeLines, so a
// part line still arriving reaches neither the file nor the count, lines or bytes.
func TestExportContent_ProgressSeesOnlyWholeLines(t *testing.T) {
	var file strings.Builder
	var gotLines, gotBytes int64
	counted := &lineCounter{w: &file, progress: func(l, b int64) { gotLines, gotBytes = l, b }}
	lines := &wholeLines{w: counted}
	for _, p := range []string{`{"a":1}` + "\n" + `{"b":`, `2}` + "\n" + `{"c":`} {
		if _, err := lines.Write([]byte(p)); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}
	want := `{"a":1}` + "\n" + `{"b":2}` + "\n"
	if file.String() != want || gotLines != 2 || gotBytes != int64(len(want)) {
		t.Fatalf("file %q, progress %d lines %d bytes; want %q, 2 lines, %d bytes",
			file.String(), gotLines, gotBytes, want, len(want))
	}
}

// wholeLines passes on whole lines however the writes split them, holds the rest, and Close
// writes a last line without its newline.
func TestWholeLines_HoldsThePartLine(t *testing.T) {
	var b strings.Builder
	l := &wholeLines{w: &b}
	for _, p := range []string{"ab", "c\nde", "f\ng", "h\n", "ij"} {
		if n, err := l.Write([]byte(p)); n != len(p) || err != nil {
			t.Fatalf("Write(%q) = %d, %v", p, n, err)
		}
	}
	if b.String() != "abc\ndef\ngh\n" || len(l.held) != 2 {
		t.Fatalf("before Close: %q with %d held, want the three whole lines and 2 held", b.String(), len(l.held))
	}
	if tail, err := l.Close(); err != nil || !tail || b.String() != "abc\ndef\ngh\nij" {
		t.Fatalf("after Close: %q, tail %v, %v, want the last line too", b.String(), tail, err)
	}
	if tail, err := l.Close(); err != nil || tail {
		t.Fatalf("second Close: tail %v, %v, want nothing left to write", tail, err)
	}
}
