package contentexport

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

// From the review of b5b52e9f0: the identity rules on a tool call's arguments as a stream sends
// them, cut into two deltas at every point, in each client's framing and in each spelling a
// client writes JSON in. A field rule's change and a text rule's change must both come through,
// with the rest of the arguments (and the stream's framing) kept.
func TestIdentity_StreamedToolArgumentsEveryCut(t *testing.T) {
	id := identityFor(t, map[string]string{termsFile: "Zephyrus\n"}, IdentityConfig{
		Users: []string{"bobsmith"}, Hosts: []string{"buildbox"}, Names: []string{"Dana", "Levi"},
		People: []string{"Noam Sela"}, HostSuffixes: []string{"corp.example"},
	})
	// Beside each identity, in the same string, text that each spelling writes its own way.
	const deco = "北京 café\t\"q\" \x1b"
	type field struct{ key, value string }
	cases := []struct {
		name   string
		fields []field
		gone   []string
	}{
		{"home path", []field{{"path", deco + " /home/bobsmith/x " + deco}}, []string{"bobsmith"}},
		{"windows path", []field{{"path", deco + ` C:\Users\bobsmith\x ` + deco}}, []string{"bobsmith"}},
		{"email", []field{{"note", deco + " mail alice@corp-mail.org " + deco}}, []string{"alice@", "corp-mail"}},
		{"forge url", []field{{"cmd", deco + " git clone https://github.com/alice/secretproj " + deco}}, []string{"alice", "secretproj"}},
		{"gh form", []field{{"cmd", deco + " gh repo clone alice/secretproj " + deco}}, []string{"alice", "secretproj"}},
		{"shorthand", []field{{"dep", deco + " gitlab:bob.smith/secretproj " + deco}}, []string{"bob.smith", "secretproj"}},
		{"pages", []field{{"url", deco + " https://alice.github.io/blog " + deco}}, []string{"alice"}},
		{"internal host", []field{{"url", deco + " https://build.corp.example/x " + deco}}, []string{"build.corp"}},
		{"local host", []field{{"note", deco + " on buildbox today " + deco}}, []string{"buildbox"}},
		{"display name", []field{{"note", deco + " Dana Levi wrote " + deco}}, []string{"Dana", "Levi"}},
		{"person", []field{{"note", deco + " ask Noam Sela " + deco}}, []string{"Noam", "Sela"}},
		{"term", []field{{"note", deco + " the Zephyrus build " + deco}}, []string{"Zephyrus"}},
		{"username", []field{{"username", "alice.smith"}, {"note", deco}}, []string{"alice"}},
		{"login", []field{{"login", "alice"}, {"note", deco}}, []string{"alice"}},
		{"full_name", []field{{"full_name", "alice/secretproj"}, {"note", deco}}, []string{"alice", "secretproj"}},
		{"path_with_namespace", []field{{"path_with_namespace", "alice.smith/team/secretproj"}, {"note", deco}}, []string{"alice", "secretproj"}},
	}
	// The spellings: UTF-8 as it is; \uXXXX for every character past ASCII; and \u00XX in upper
	// case for the quote and the control characters.
	spellings := map[string]func(string) string{
		"utf8":   func(s string) string { return jsonQuote(s, false, false) },
		"uXXXX":  func(s string) string { return jsonQuote(s, true, false) },
		"others": func(s string) string { return jsonQuote(s, false, true) },
	}
	// The framings: Anthropic's input_json_delta and OpenAI's tool_calls arguments.
	framings := map[string]func(string) string{
		"anthropic": func(p string) string {
			b, _ := json.Marshal(p)
			return `data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":` + string(b) + "}}\n\n"
		},
		"openai": func(p string) string {
			b, _ := json.Marshal(p)
			return `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":` + string(b) + "}}]}}]}\n\n"
		},
	}
	for _, c := range cases {
		for sname, spell := range spellings {
			var parts []string
			for _, f := range c.fields {
				parts = append(parts, `"`+f.key+`":"`+spell(f.value)+`"`)
			}
			args := "{" + strings.Join(parts, ",") + "}"
			if !json.Valid([]byte(args)) {
				t.Fatalf("%s %s: test arguments are no JSON: %s", c.name, sname, args)
			}
			for fname, frame := range framings {
				for k := 1; k < len(args); k++ {
					if !utf8.RuneStart(args[k]) {
						continue
					}
					in := frame(args[:k]) + frame(args[k:])
					out := string(id.applyBody([]byte(in), map[string]int{}))
					where := fmt.Sprintf("%s, %s, %s, cut at %d", c.name, sname, fname, k)
					for _, g := range c.gone {
						if strings.Contains(out, g) {
							t.Errorf("%s: %q kept:\n%s", where, g, out)
						}
					}
					if strings.Count(out, "\n\n") != 2 {
						t.Errorf("%s: framing changed:\n%s", where, out)
					}
					for _, l := range strings.Split(strings.TrimSpace(out), "\n\n") {
						if !json.Valid([]byte(strings.TrimPrefix(l, "data: "))) {
							t.Errorf("%s: invalid line %q", where, l)
						}
					}
				}
			}
		}
	}
}

// jsonQuote is s as the inside of a JSON string: with uXXXX, every character past ASCII as a \u
// escape (a surrogate pair past U+FFFF); with others, the quote and the control characters as
// \u00XX in upper case instead of their short escapes.
func jsonQuote(s string, uXXXX, others bool) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case others && (r == '"' || r < 0x20):
			fmt.Fprintf(&b, `\u%04X`, r)
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\n':
			b.WriteString(`\n`)
		case r < 0x20:
			fmt.Fprintf(&b, `\u%04x`, r)
		case uXXXX && r > 0xFFFF:
			r -= 0x10000
			fmt.Fprintf(&b, `\u%04x\u%04x`, 0xD800+(r>>10), 0xDC00+(r&0x3FF))
		case uXXXX && r > 0x7F:
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
