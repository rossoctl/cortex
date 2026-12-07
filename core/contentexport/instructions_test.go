package contentexport

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/rossoctl/cortex/core/session"
)

// claudeMdReminder is the shape Claude Code sends, with two files and a date section after them.
const claudeMdReminder = "<system-reminder>\n" +
	"Codebase and user instructions are shown below. Be sure to adhere to these instructions.\n\n" +
	"Contents of C:\\Users\\alice\\.claude\\CLAUDE.md (user's private global instructions for all projects):\n\n" +
	"# Personal\n\n## Build notes\n- Staging host 192.0.2.10, ask in #example-help\n- naïve café\n\n" +
	"Contents of C:\\work\\proj\\CLAUDE.md (project instructions, checked into the codebase):\n\n" +
	"# Project\nUse corp-chat-room.\n" +
	"\n# currentDate\nToday's date is 2026-11-25.\n" +
	"</system-reminder>\nnow fix the bug"

// readAttachment is a file read for the agent: an instruction file and an ordinary one.
const readAttachment = "<system-reminder>\nCalled the Read tool with the following input: {\"file_path\":\"C:\\\\Users\\\\alice\\\\.claude\\\\projects\\\\x\\\\memory\\\\vpn.md\"}\n</system-reminder>\n" +
	"<system-reminder>\nResult of calling the Read tool:\n1\tsecret plan: 192.0.2.10\n</system-reminder>\n" +
	"<system-reminder>\nCalled the Read tool with the following input: {\"file_path\":\"C:\\\\work\\\\main.go\"}\n</system-reminder>\n" +
	"<system-reminder>\nResult of calling the Read tool:\n1\tpackage main\n</system-reminder>"

var personal = []string{"192.0.2.10", "example-help", "corp-chat-room", "Build notes", "naïve", "secret plan"}

func TestFillInstructions_ClaudeMdAndMemoryReads(t *testing.T) {
	for name, text := range map[string]string{"claudeMd": claudeMdReminder, "read": readAttachment} {
		in, _ := json.Marshal(map[string]any{"model": "claude-x", "messages": []any{map[string]any{"role": "user",
			"content": []any{map[string]any{"type": "text", "text": text}}}}})
		out, n := fillInstructions(in)
		if n == 0 || !json.Valid(out) {
			t.Fatalf("%s: n %d, valid %v: %s", name, n, json.Valid(out), out)
		}
		for _, p := range personal {
			if bytes.Contains(out, []byte(p)) {
				t.Errorf("%s: %q survived: %s", name, p, out)
			}
		}
		var b struct {
			Messages []struct {
				Content []struct{ Text string }
			}
		}
		_ = json.Unmarshal(out, &b)
		got := b.Messages[0].Content[0].Text
		// The same length in characters and the same lines.
		if utf8.RuneCountInString(got) != utf8.RuneCountInString(text) || strings.Count(got, "\n") != strings.Count(text, "\n") {
			t.Errorf("%s: length or lines changed: %d vs %d runes", name, utf8.RuneCountInString(got), utf8.RuneCountInString(text))
		}
		// The frame stays: the headers, the reminder tags, the date, the person's own text.
		keep := []string{"<system-reminder>", "</system-reminder>"}
		if name == "claudeMd" {
			keep = append(keep, "Codebase and user instructions", "Contents of C:\\Users\\alice\\.claude\\CLAUDE.md (user's private global instructions for all projects):",
				"# currentDate", "Today's date is 2026-11-25.", "now fix the bug")
		} else {
			keep = append(keep, "Called the Read tool", "package main") // an ordinary file read is the work
		}
		for _, k := range keep {
			if !strings.Contains(got, k) {
				t.Errorf("%s: %q is gone: %q", name, k, got)
			}
		}
	}
	// Nothing to fill: the body comes back as it was.
	in := []byte(`{"messages":[{"role":"user","content":"Contents of the box: shoes"}]}`)
	if out, n := fillInstructions(in); n != 0 || !bytes.Equal(out, in) {
		t.Errorf("changed with no file: %s", out)
	}
}

// From the review: a memory file read for the agent before a "Contents of" block in the same text
// is filled too, not skipped as if inside the block.
func TestFillText_AReadBeforeAContentsBlock(t *testing.T) {
	in := "Called the Read tool with the following input: {\"file_path\":\"/h/x/memory/MEMORY.md\"}\n" +
		"Result of calling the Read tool:\nmemory line one\n</system-reminder>\n" +
		"Contents of /h/x/CLAUDE.md (project instructions):\n\nproject line one\n</system-reminder>"
	out, n := fillText(in)
	if n != 2 || strings.Contains(out, "memory line") || strings.Contains(out, "project line") {
		t.Errorf("n %d: %q", n, out)
	}
}

// From the review: a file's own "# currentDate" heading, or the relevance note's words, do not end
// its filling; the date section Claude Code adds after the last file stays as it was sent.
func TestFillText_AFileWithTheTrailersHeadings(t *testing.T) {
	in := "Contents of /h/x/CLAUDE.md (project instructions):\n\nline one\n# currentDate\nToday's date is my birthday\n" +
		"      IMPORTANT: this context may or may not be relevant, I wrote\nafter the headings\n" +
		"\n# currentDate\nToday's date is 2026-11-25.\n</system-reminder>"
	out, n := fillText(in)
	if n != 1 || strings.Contains(out, "after the headings") || strings.Contains(out, "my birthday") || strings.Contains(out, "I wrote") {
		t.Errorf("the file was not filled whole: %q", out)
	}
	if !strings.HasSuffix(out, "\n# currentDate\nToday's date is 2026-11-25.\n</system-reminder>") {
		t.Errorf("the date section changed: %q", out)
	}
	// Both sections, as Claude Code adds them, stay.
	tail := "\n# currentDate\nToday's date is 2026-11-25.\n\n      IMPORTANT: this context may or may not be relevant to your tasks.\n"
	out, _ = fillText("Contents of /h/x/CLAUDE.md (project instructions):\n\nproject line\n" + tail + "</system-reminder>")
	if strings.Contains(out, "project line") || !strings.HasSuffix(out, tail+"</system-reminder>") {
		t.Errorf("with both sections: %q", out)
	}
}

// Through the export: filled by default and counted; the raw export keeps the files.
func TestWrite_InstructionsFilledByDefault(t *testing.T) {
	body, _ := json.Marshal(map[string]any{"messages": []any{map[string]any{"role": "user", "content": claudeMdReminder}}})
	a := withArchive(t, func(s *session.Store) { call(s, sessA, "r1", string(body), `{"content":[]}`) })
	cfg := IdentityConfig{Users: []string{"nobodyhere"}, Hosts: []string{"nohost"}, ListDir: noListsDir}
	for _, raw := range []bool{false, true} {
		var out bytes.Buffer
		if _, err := Write(a, &out, Filter{Sessions: []string{sessA}, Raw: raw, Identity: cfg}); err != nil {
			t.Fatal(err)
		}
		var line Line
		if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &line); err != nil {
			t.Fatal(err)
		}
		has := bytes.Contains(out.Bytes(), []byte("example-help"))
		if has != raw || !raw && line.Cortex.Redactions["instructions"] != 2 {
			t.Errorf("raw=%v: file text there %v, redactions %v", raw, has, line.Cortex.Redactions)
		}
	}
}
