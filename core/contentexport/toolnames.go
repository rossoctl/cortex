package contentexport

import (
	"bytes"
	"regexp"
	"strings"

	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/redact/content"
)

// TOOL NAMES ARE REDACTED AS TEXT, IN EVERY PART. An MCP tool's name is mcp__<server>__<tool>,
// and both parts come from the person's config: a server named for a host, a user, or with a
// token or an email in it. The rules match a secret or an email at a word start and end, and
// "_" is a word character, so "mcp__x__ghp_..." was matched by none of them, in the body or in
// cortex.toolCalls. So a name is read in pieces, each as text of its own:
//   - each tail of the whole name that starts after a "_", "-" or ".": a secret that holds
//     "__" is seen whole;
//   - each "__" part, and each tail of a part: a part's end is an end for the rules too
//     ("...@corp.net" before "__send"), and a match stays inside its part;
//   - last the whole name.
//
// What no rule matches keeps its place, so a name keeps its mcp__<server>__ shape where nothing
// in it is a secret.
//
// The body's copies of a name are replaced before the body's own passes, by the same function,
// so the body and toolCalls show the same name. Not only where a name is a JSON string of its
// own (the request's tools, a tool_use block, a stream's content_block_start, an OpenAI
// function name): prose names tools too (Claude Code's deferred-tools reminder, "I will call
// mcp__x__..."), and so does a JSON string inside a string (a settings permissions list in a
// tool result). So every run of tool-name characters that starts "mcp__", wherever it stands,
// and every copy of the call's other tool names that toolName changes.
//
// A name is redacted once per export: the same tools list comes with every request.

// maxToolNameScan bounds the per-piece passes: a tool name is short, and a longer one is
// redacted whole only, as any other value is.
const maxToolNameScan = 128

// maxToolNamesKept bounds the names kept for the rest of an export; past it a name is redacted
// again each time it is met.
const maxToolNamesKept = 4096

// mcpName is an MCP tool name wherever it stands: "mcp__" and the characters a name is made
// of, with "." "@" "+" for an email in it. A JSON escape ends it ("\"", "\n"), as a quote does.
var mcpName = regexp.MustCompile(`mcp__[A-Za-z0-9_.@+-]{1,256}`)

// namedTool is a tool name's redaction, kept for the rest of the export.
type namedTool struct {
	out   string
	stats content.Stats
}

// toolName returns name redacted, and adds what it replaced to counts.
func toolName(name string, red *content.Redactor, ps *pseudonyms, counts content.Stats) string {
	if done, ok := ps.toolNames[name]; ok {
		addStats(counts, done.stats)
		return done.out
	}
	got := content.Stats{}
	pass := func(s string) string {
		if out, st := red.String(s); len(st) > 0 {
			s = out
			addStats(got, st)
		}
		if ps.idn != nil {
			s = ps.idn.applyMeta(s, got)
		}
		return s
	}
	tails := func(s string) string {
		for i := 1; i < len(s); i++ {
			if !toolNameSep(s[i-1]) || toolNameSep(s[i]) {
				continue
			}
			if rest := pass(s[i:]); rest != s[i:] {
				s = s[:i] + rest
			}
		}
		return s
	}
	out := name
	if len(name) <= maxToolNameScan {
		out = tails(out)
		parts := strings.Split(out, "__")
		for p := range parts {
			parts[p] = tails(pass(parts[p]))
		}
		out = strings.Join(parts, "__")
	}
	out = pass(out)
	if ps.toolNames == nil {
		ps.toolNames = map[string]namedTool{}
	}
	if len(ps.toolNames) < maxToolNamesKept {
		ps.toolNames[name] = namedTool{out: out, stats: got}
	}
	addStats(counts, got)
	return out
}

func toolNameSep(c byte) bool { return c == '_' || c == '-' || c == '.' }

// toolNamesIn replaces the tool names in a request or response body with toolName's: every MCP
// name wherever it stands, and every copy of names (the call's tool names, as its events name
// them) that toolName changes, where it stands as a name of its own.
func toolNamesIn(body []byte, names []string, red *content.Redactor, ps *pseudonyms, counts content.Stats) []byte {
	if bytes.Contains(body, []byte("mcp__")) {
		body = mcpName.ReplaceAllFunc(body, func(m []byte) []byte {
			name := string(m)
			if out := toolName(name, red, ps, counts); out != name {
				return []byte(out)
			}
			return m
		})
	}
	for _, name := range names {
		if name == "" || strings.HasPrefix(name, "mcp__") || !bytes.Contains(body, []byte(name)) {
			continue // the MCP names are done above
		}
		found := content.Stats{}
		out := toolName(name, red, ps, found)
		if out == name {
			continue
		}
		var n int
		body, n = replaceWholeName(body, name, out)
		for k, v := range found {
			counts[k] += v * n
		}
	}
	return body
}

// replaceWholeName replaces each copy of name in body that stands as a name of its own: no
// tool-name character just before or after it ("search" is not replaced in "research"). A JSON
// escape's letter before it ("\nsearch") is not part of a word. It returns how many it replaced.
func replaceWholeName(body []byte, name, out string) ([]byte, int) {
	var b bytes.Buffer
	n, last := 0, 0
	for i := 0; ; {
		j := bytes.Index(body[i:], []byte(name))
		if j < 0 {
			break
		}
		at, end := i+j, i+j+len(name)
		before := at == 0 || !toolNameChar(body[at-1]) || at >= 2 && body[at-2] == '\\' && isJSONEscapeLetter(body[at-1])
		after := end == len(body) || !toolNameChar(body[end])
		if before && after {
			b.Write(body[last:at])
			b.WriteString(out)
			last = end
			n++
		}
		i = at + 1
	}
	if n == 0 {
		return body, 0
	}
	b.Write(body[last:])
	return b.Bytes(), n
}

func toolNameChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-'
}

func isJSONEscapeLetter(c byte) bool { return strings.IndexByte("nrtbf", c) >= 0 }

// toolNamesOf is the names a call's events give its tools: the request's tools, and the tool
// calls its response asked for.
func toolNamesOf(req, resp *model.SessionEvent) []string {
	var names []string
	for _, e := range []*model.SessionEvent{req, resp} {
		if e == nil || e.Inference == nil {
			continue
		}
		for _, t := range e.Inference.Tools {
			names = append(names, t.Name)
		}
		for _, c := range e.Inference.ToolCalls {
			names = append(names, c.Name)
		}
	}
	return names
}
