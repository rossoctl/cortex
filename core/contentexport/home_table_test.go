package contentexport

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestIdentity_HomeFolderSpellings runs one home folder's name through every root, word count,
// join, ending and depth of JSON this rule reads, with and without the name configured. No word of
// the name may survive where the rule can tell where the name ends: a configured name, words
// joined by escaped or encoded spaces alone, or a separator after the name. Where plain spaces join
// the words and no separator follows, the words after the first read as prose and stay, but the
// first is replaced. The text after a separator always stays as written.
func TestIdentity_HomeFolderSpellings(t *testing.T) {
	all := []string{"Zed", "Quill", "Marr", "Toft", "Vane"}
	type root struct {
		name, prefix, sep, second string
		windows, url              bool
	}
	roots := []root{
		{name: "home", prefix: "/home/", sep: "/", second: "/home/Kimbo"},
		{name: "Users", prefix: "/Users/", sep: "/", second: "/Users/Kimbo"},
		{name: "c-Users", prefix: "/c/Users/", sep: "/", second: "/c/Users/Kimbo"},
		{name: "windows", prefix: `C:\Users\`, sep: `\`, second: `\Users\Kimbo`, windows: true},
		{name: "file-url", prefix: "file:///Users/", sep: "/", second: "/Users/Kimbo", url: true},
	}
	joins := map[string]func(i int) string{
		"space":   func(int) string { return " " },
		"escaped": func(int) string { return `\ ` },
		"%20":     func(int) string { return "%20" },
		"plain-then-escaped": func(i int) string {
			if i == 0 {
				return " "
			}
			return `\ `
		},
		"escaped-then-plain": func(i int) string {
			if i == 0 {
				return `\ `
			}
			return " "
		},
	}
	type ending struct {
		tail string
		sep  bool // the tail starts with a separator that ends the name
	}
	endings := func(r root) map[string]ending {
		return map[string]ending{
			"end":       {"", false},
			"separator": {r.sep + "src", true},
			// Under a Windows root, "\ " is a separator and a space, not an escaped space.
			"separator-then-prose": {r.sep + " then more", true},
			// A ">" ends a name in a Windows prompt; elsewhere it may be a redirect.
			"prompt":      {"> dir", r.windows},
			"second-root": {r.second + r.sep + "x", true},
			"semicolon":   {"; ls", false},
			"and-and":     {" && make", false},
			"quote":       {`" next`, false},
			"newline":     {"\n next", false},
			// Commands after the name, as a shell writes them (from the review of #2425): none
			// of them is taken into the name, and each is kept as written.
			"cmd-and-redirect": {" && make 2>&1", false},
			"cmd-assign":       {" PATH=/usr/bin", false},
			"cmd-redirect":     {" foo>bar", false},
			"cmd-pipe":         {" | grep x", false},
			"cmd-stderr":       {" 2>/dev/null", false},
			"cmd-flag":         {" -C src", false},
			"cmd-var":          {" $HOME/x", false},
			"cmd-or":           {" || true", false},
		}
	}
	// depth 0 is the text as a shell writes it; 1 is that text in a JSON string, its backslashes
	// doubled; 2 is JSON in a JSON string, quadrupled.
	wrap := func(s string, depth int) string {
		for range depth {
			b, _ := json.Marshal(map[string]string{"t": s})
			s = string(b)
		}
		return s
	}
	unwrap := func(t *testing.T, s string, depth int) string {
		for range depth {
			var v map[string]string
			if err := json.Unmarshal([]byte(s), &v); err != nil {
				t.Fatalf("not JSON: %s", s)
			}
			s = v["t"]
		}
		return s
	}
	rows := 0
	for n := 1; n <= len(all); n++ {
		words := all[:n]
		full := strings.Join(words, " ")
		for _, configured := range []bool{false, true} {
			cfg := IdentityConfig{Users: []string{"alicej"}}
			if configured {
				cfg.Users = []string{full}
			}
			idn := identityFor(t, nil, cfg)
			for _, r := range roots {
				for jn, join := range joins {
					if n == 1 && jn != "space" || n < 3 && strings.Contains(jn, "-then-") {
						continue // one spelling of a one-word name; a mix needs two joins
					}
					// A Windows path writes no escaped space (its backslash is a separator), and
					// a URL encodes its spaces.
					if r.windows && strings.Contains(jn, "escaped") || r.url && jn != "%20" && n > 1 {
						continue
					}
					name := words[0]
					plain := false
					for i, w := range words[1:] {
						j := join(i)
						plain = plain || j == " " || j == "%20" // a URL writes %20 between any words
						name += j + w
					}
					for en, e := range endings(r) {
						if r.url && (en == "prompt" || en == "semicolon" || strings.HasPrefix(en, "cmd-")) {
							continue
						}
						// Under a Windows root, "foo>bar" is a prompt's shape: "C:\Users\Zed foo>".
						if r.windows && en == "cmd-redirect" {
							continue
						}
						in := "cd " + r.prefix + name + e.tail
						// A plain space ends an unconfigured name, as on main: "/home/zed src/x"
						// and "/home/John Smith/x" look alike. A configured one is read whole.
						whole := configured || !plain
						for depth := 0; depth <= 2; depth++ {
							rows++
							got := unwrap(t, string(idn.apply([]byte(wrap(in, depth)), map[string]int{})), depth)
							if strings.Contains(got, words[0]) {
								t.Errorf("%d words, %s, %s, %s, configured %v, depth %d: %q -> %q, the first word stays", n, r.name, jn, en, configured, depth, in, got)
								continue
							}
							if whole {
								for _, w := range words[1:] {
									if strings.Contains(got, w) {
										t.Errorf("%d words, %s, %s, %s, configured %v, depth %d: %q -> %q, %s stays", n, r.name, jn, en, configured, depth, in, got, w)
									}
								}
								if want := idn.userName(full); !strings.Contains(got, want) {
									t.Errorf("%d words, %s, %s, %s, configured %v, depth %d: %q -> %q, want the pseudonym %s", n, r.name, jn, en, configured, depth, in, got, want)
								}
							}
							if strings.Contains(got, "Kimbo") {
								t.Errorf("%d words, %s, %s, %s, configured %v, depth %d: %q -> %q, the second folder stays", n, r.name, jn, en, configured, depth, in, got)
							}
							tail := strings.ReplaceAll(e.tail, "Kimbo", "")
							if en == "second-root" {
								tail = r.sep + "x"
							}
							if !strings.HasSuffix(got, tail) {
								t.Errorf("%d words, %s, %s, %s, configured %v, depth %d: %q -> %q, want %q kept", n, r.name, jn, en, configured, depth, in, got, tail)
							}
						}
					}
				}
			}
		}
	}
	t.Logf("%d rows", rows)
}
