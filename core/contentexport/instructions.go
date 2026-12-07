package contentexport

import (
	"bytes"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// PERSONAL INSTRUCTION FILES DO NOT TRAVEL (#1921 A2). Claude Code puts the person's own files in
// its requests: CLAUDE.md (global, project, local), the auto-memory index MEMORY.md, and memory
// files. They hold whatever the person wrote for their agent: contacts, hosts, habits, politics.
// The export replaces each file's content with filler of the same length, keeping the lines that
// frame it, so a replay sees the same structure and close to the same number of tokens.
//
// THE SHAPES, as recorded (Claude Code 2.x):
//   - a <system-reminder> in a user message: "Codebase and user instructions are shown below…",
//     then for each file a header line "Contents of <path> (<what it is>):", a blank line, the
//     file, and the next header or the reminder's end;
//   - a file read for the agent: "Called the Read tool with the following input:
//     {"file_path":…}", then "Result of calling the Read tool:" and the file, up to the
//     reminder's end. Only an instruction or memory file's (instructionPath) is filled: the
//     agent's other reads are the work.
//
// THE FILLER is "the word " repeated, cut to each line's length in characters, so lines keep
// their lengths and the text keeps its line breaks. English prose runs about 4 characters per
// token; "the word " is two tokens per 9 characters, about 4.5, so the token count stays close
// (a little lower).

const filler = "the word "

// instructionPath is a file the person writes for their agent: CLAUDE.md, CLAUDE.local.md,
// AGENTS.md, MEMORY.md, or a file in a memory folder.
var instructionPath = regexp.MustCompile(`(?i)(?:^|[\\/])(?:claude(?:\.local)?\.md|agents\.md|memory\.md)$|[\\/]memory[\\/][^\\/]+\.md$`)

var (
	contentsHeader = regexp.MustCompile(`(?m)^Contents of [^\n]*\):[ \t]*$`)
	readCall       = regexp.MustCompile(`Called the Read tool with the following input: (\{[^\n]*\})`)
	readResult     = "Result of calling the Read tool:"
	reminderEnd    = "</system-reminder>"
	// trailers are the sections Claude Code puts after the last file in some versions (the date,
	// the relevance note). Only the last of each in the last block is one: a file may hold the
	// same heading itself (from the review: a CLAUDE.md with a "# currentDate" line stopped
	// filling there).
	trailers = []string{"\n# currentDate\nToday's date is ", "\n      IMPORTANT: this context may or may not be relevant"}
)

// fillInstructions fills the instruction files in a request body's string values. Only the
// values that hold one change, each re-encoded as a JSON string; every other byte stays. It
// returns the body and how many files it filled.
func fillInstructions(body []byte) ([]byte, int) {
	if !bytes.Contains(body, []byte("Contents of ")) && !bytes.Contains(body, []byte(readResult)) {
		return body, 0
	}
	var b bytes.Buffer
	last, total := 0, 0
	for _, sp := range stringValues(body) {
		raw := body[sp[0]:sp[1]]
		if !bytes.Contains(raw, []byte("Contents of ")) && !bytes.Contains(raw, []byte(readResult)) {
			continue
		}
		var s string
		if json.Unmarshal(raw, &s) != nil {
			continue
		}
		out, n := fillText(s)
		if n == 0 {
			continue
		}
		var enc bytes.Buffer
		e := json.NewEncoder(&enc)
		e.SetEscapeHTML(false) // "<system-reminder>" stays as it was sent
		if e.Encode(out) != nil {
			continue
		}
		b.Write(body[last:sp[0]])
		b.Write(bytes.TrimSuffix(enc.Bytes(), []byte("\n")))
		last = sp[1]
		total += n
	}
	if total == 0 {
		return body, 0
	}
	b.Write(body[last:])
	return b.Bytes(), total
}

// fillText fills the instruction files in one decoded text and counts them.
func fillText(s string) (string, int) {
	type span struct{ start, end int }
	var spans []span
	// "Contents of …:" blocks: each runs to the next header or the reminder's end.
	hs := contentsHeader.FindAllStringIndex(s, -1)
	for i, h := range hs {
		end, last := len(s), true
		if i+1 < len(hs) {
			end, last = hs[i+1][0], false
		}
		if k := strings.Index(s[h[1]:end], reminderEnd); k >= 0 {
			end, last = h[1]+k, true
		}
		if last {
			end = h[1] + trailersStart(s[h[1]:end])
		}
		spans = append(spans, span{h[1], end})
	}
	// A Read attachment of an instruction or memory file.
	for _, m := range readCall.FindAllStringSubmatchIndex(s, -1) {
		var in struct {
			FilePath string `json:"file_path"`
		}
		if json.Unmarshal([]byte(s[m[2]:m[3]]), &in) != nil || !instructionPath.MatchString(in.FilePath) {
			continue
		}
		r := strings.Index(s[m[1]:], readResult)
		if r < 0 {
			continue
		}
		start := m[1] + r + len(readResult)
		end := len(s)
		if k := strings.Index(s[start:], reminderEnd); k >= 0 {
			end = start + k
		}
		spans = append(spans, span{start, end})
	}
	if len(spans) == 0 {
		return s, 0
	}
	// In order of their start (from the review: a Read attachment before a "Contents of" block was
	// skipped as if inside it). A span that overlaps the one before fills only its rest.
	slices.SortStableFunc(spans, func(a, b span) int { return a.start - b.start })
	var b strings.Builder
	last, n := 0, 0
	for _, sp := range spans {
		if sp.end <= last {
			continue // inside a span already filled
		}
		start := max(sp.start, last)
		b.WriteString(s[last:start])
		b.WriteString(fillLines(s[start:sp.end]))
		last = sp.end
		n++
	}
	b.WriteString(s[last:])
	return b.String(), n
}

// trailersStart is where the sections Claude Code adds after the last file begin in block, or
// len(block). They are taken from the end in the reverse of their order in trailers, the order
// Claude Code writes them in, each only when its own one line is all that follows it (beside the
// sections already taken), and each at most once: Claude Code adds one of each, so a file's own
// heading of the same words is not one (from the review). A relevance-note line before the date
// section is the file's: Claude Code writes the note after the date (from the review of #2413).
func trailersStart(block string) int {
	end := len(block)
	for i := len(trailers) - 1; i >= 0; i-- {
		k := strings.LastIndex(block[:end], trailers[i])
		if k >= 0 && !strings.Contains(strings.TrimSpace(block[k+len(trailers[i]):end]), "\n") {
			end = k
		}
	}
	return end
}

// fillLines replaces each line's characters with the filler, keeping the line breaks, the
// leading and trailing blank lines, and each line's length in characters.
func fillLines(s string) string {
	var b strings.Builder
	for i, line := range strings.Split(s, "\n") {
		if i > 0 {
			b.WriteByte('\n')
		}
		n := utf8.RuneCountInString(strings.TrimRight(line, "\r"))
		for k := 0; k < n; k++ {
			b.WriteByte(filler[k%len(filler)])
		}
		if strings.HasSuffix(line, "\r") {
			b.WriteByte('\r')
		}
	}
	return b.String()
}

// stringValues returns the byte spans of a JSON document's string values (not its keys),
// quotes included, in order. It scans; a malformed document yields what was found before.
func stringValues(body []byte) [][2]int {
	var out [][2]int
	for i := 0; i < len(body); i++ {
		if body[i] != '"' {
			continue
		}
		j := i + 1
		for j < len(body) && body[j] != '"' {
			if body[j] == '\\' {
				j++
			}
			j++
		}
		if j >= len(body) {
			return out
		}
		k := j + 1
		for k < len(body) && (body[k] == ' ' || body[k] == '\t' || body[k] == '\n' || body[k] == '\r') {
			k++
		}
		if k >= len(body) || body[k] != ':' {
			out = append(out, [2]int{i, j + 1})
		}
		i = j
	}
	return out
}
