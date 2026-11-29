package content

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// SKIPPING INVISIBLE RUNES, for text that is shown cleaned (a session title): an ANSI escape
// sequence, a format character (a zero-width space, a soft hyphen, a bidi mark) or a combining
// mark inside a secret hides it from the rules, and a cleaner that strips them afterwards puts it
// back together: "ghp_" + "\x1b[1m" + the rest reads as two pieces here and as one key on screen.

// StringSkipping is String for such text: the rules run on s with those runes left out, and each
// secret found is replaced in s whole, the runes inside it included. Text with none of them is
// redacted as String does.
//
// A cleaner can instead show an escape's text, dropping only its ESC (and an OSC's terminator):
// "token" + "\x1b[31m" + a key shows as "token [31m" + the key, and an OSC's text shows where it
// stood. So the rules also read s as such a cleaner shows it, with an escape's own bytes as
// spaces and an OSC's text kept, line breaks and all (shownEscapes); what they find there is
// replaced too.
func (r *Redactor) StringSkipping(s string) (string, Stats) {
	if _, at := skipInvisible(s); at == nil {
		return r.String(s)
	}
	mapped := r.FindSkipping(s)
	if len(mapped) == 0 {
		return s, Stats{}
	}
	return Apply(s, mapped), Count(mapped)
}

// FindSkipping is Find, with no context, reading s as StringSkipping does (without its ANSI
// escapes, format characters and combining marks, and as a cleaner shows its escapes): the
// edits are of s, each covering what it skipped inside the secret.
func (r *Redactor) FindSkipping(s string) []Edit {
	probe, at := skipInvisible(s)
	if at == nil {
		return r.Find(s, Context{})
	}
	edits := r.Find(probe, Context{})
	mapped := make([]Edit, 0, len(edits))
	for _, e := range edits {
		end := len(s)
		if e.End < len(probe) {
			end = at[e.End]
		}
		mapped = append(mapped, Edit{Start: at[e.Start], End: end, Cat: e.Cat})
	}
	if shown, ok := shownEscapes(s); ok {
		// Byte for byte, so its edits are edits of s.
		for _, e := range r.Find(shown, Context{}) {
			mapped = append(mapped, Edit{Start: e.Start, End: e.End, Cat: e.Cat})
		}
	}
	if len(mapped) == 0 {
		return nil
	}
	return merge(mapped)
}

// shownEscapes is s with each ANSI escape sequence's own bytes made spaces, byte for byte: all of
// a CSI's, and an OSC's "ESC ]" and terminator, its text kept. ok is false when s holds none.
func shownEscapes(s string) (string, bool) {
	var b []byte
	for i := 0; i < len(s); {
		n := ansiLen(s[i:])
		if n == 0 {
			i++
			continue
		}
		if b == nil {
			b = []byte(s)
		}
		seq := b[i : i+n]
		if s[i+1] == ']' {
			seq[0], seq[1] = ' ', ' '
			seq[n-1] = ' '
			if seq[n-1-1] == 0x1b { // ESC \
				seq[n-2] = ' '
			}
		} else {
			for k := range seq {
				if seq[k] < 0x80 {
					seq[k] = ' '
				}
			}
		}
		i += n
	}
	if b == nil {
		return s, false
	}
	return string(b), true
}

// skipInvisible returns s without its ANSI escape sequences, format characters and combining
// marks, and, for each byte of the result, its offset in s; a nil map when there were none.
func skipInvisible(s string) (string, []int) {
	var out []byte
	var at []int
	skipped := false
	for i := 0; i < len(s); {
		if n := ansiLen(s[i:]); n > 0 {
			skipped = true
			i += n
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) {
			skipped = true
			i += size
			continue
		}
		for k := 0; k < size; k++ {
			out = append(out, s[i+k])
			at = append(at, i+k)
		}
		i += size
	}
	if !skipped {
		return s, nil
	}
	return string(out), at
}

// ansiLen is the length of the ANSI escape sequence s starts with, or 0: a CSI ("ESC [", then
// parameters, then a final byte in @-~) or an OSC ("ESC ]" to BEL or "ESC \").
func ansiLen(s string) int {
	return ANSILen(s)
}

// ANSILen is the length of the ANSI escape sequence s starts with, as StringSkipping reads one,
// or 0: a cleaner that keeps escapes for it to skip must keep each one whole.
func ANSILen(s string) int {
	if len(s) < 2 || s[0] != 0x1b {
		return 0
	}
	switch s[1] {
	case '[':
		for i := 2; i < len(s) && i < 64; i++ {
			if s[i] >= 0x40 && s[i] <= 0x7e {
				return i + 1
			}
		}
	case ']':
		for i := 2; i < len(s) && i < 512; i++ {
			if s[i] == 0x07 {
				return i + 1
			}
			if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
				return i + 2
			}
		}
	}
	return 0
}

// keyPrefixes are the known prefixes of the provider keys in apiKeys (rules.go), and a JWT's
// "eyJ": kept in step with that list.
const keyPrefixes = `gh[pousr]_|github_pat_|sk-|[sr]k_(?:live|test)_|AKIA|ASIA|ABIA|ACCA|AIza|xox[abeprs][.-]|xapp-|` +
	`glpat-|gldt-|hf_|npm_|pypi-|SG\.|dapi|eyJ`

// keyFragmentAtEnd is a provider key's known prefix and what follows it, at the end of a text: a
// key a clip cut short, too short for its rule to find.
var keyFragmentAtEnd = regexp.MustCompile(`(?:^|[^A-Za-z0-9_-])((?:` + keyPrefixes + `)[A-Za-z0-9_.-]*)$`)

// keyPrefixAtStart matches a known key prefix at the start of a text.
var keyPrefixAtStart = regexp.MustCompile(`^(?:` + keyPrefixes + `)`)

// KeyPrefixAt reports whether a known provider key's prefix starts s: where a cleaner dropped a
// rune just before it, a reader sees the key start there, glued to the word before.
func KeyPrefixAt(s string) bool { return keyPrefixAtStart.MatchString(s) }

// assignmentAtEnd is a name, an assignment and the start of a value, at the end of a text:
// "DB_PASSWORD=Sun" a clip cut short.
var assignmentAtEnd = regexp.MustCompile(`(?:^|[^A-Za-z0-9_.-])([A-Za-z_][A-Za-z0-9_.-]*)["']?[ \t]*(?::=|[:=])[ \t]*["']?([^\s"']+)$`)

// urlPasswordAtEnd is a URL cut inside its credentials: "scheme://user:" (the user may be
// empty, redis://:pw) and the start of a password, with no "@" yet, at the end of a text. A
// bracketed IPv6 host ("http://[::1]:8080") is no user: "[" cannot start one.
var urlPasswordAtEnd = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://([^\s/@:?#\[\]]*):([^\s/@?#]+)$`)

// isPort reports whether what follows "host:" is a port: 1 to 5 digits, at most 65535. With no
// "@" yet, "mysql://db:3306" and "mysql://root:1234" look the same, so digits are kept whatever
// comes before them; the URL rule still takes a numeric password once its "@" is there.
func isPort(v string) bool {
	if len(v) == 0 || len(v) > 5 || strings.Trim(v, "0123456789") != "" {
		return false
	}
	n := 0
	for _, c := range v {
		n = n*10 + int(c-'0')
	}
	return n >= 1 && n <= 65535
}

// RedactCutWord is for text a scan window cut: RedactCutKey, and where that finds nothing, s
// without its last word, from its last space, line break or ">" (where markup a cleaner strips
// ends). The window may have cut a secret of any shape short of its rule (a URL's password, a
// bearer token), and a title needs no part of a word. Text with none of those is one word, kept:
// a title shows its head, and the window's end is far past it.
func RedactCutWord(s string) string {
	if r, ok := RedactCutKey(s); ok {
		return r
	}
	if i := strings.LastIndexAny(s, " \n>"); i >= 0 {
		return s[:i+1]
	}
	return s
}

// RedactCutKey replaces what a clip cut short at the end of s and is too short for its rule: a
// URL's password before its "@" ("https://admin:S3cr"), with the password marker; a
// key's known prefix and what follows it, with the api_key marker; or the start of a value
// assigned to a secret's name ("DB_PASSWORD=Sun"), with its tier's marker. Only for text known to
// be cut there: in whole text, "sk-" and "eyJ" at the end are not a key.
func RedactCutKey(s string) (string, bool) {
	if start, cat, ok := cutKeyAt(s); ok {
		return s[:start] + marker(cat), true
	}
	return s, false
}

// cutKeyAt is where RedactCutKey's replacement of s starts, and its category.
func cutKeyAt(s string) (start int, cat string, ok bool) {
	if m := urlPasswordAtEnd.FindStringSubmatchIndex(s); m != nil && !isPort(s[m[4]:m[5]]) {
		// The URL rule's form: the scheme and the user kept, the password a marker.
		return m[4], catPassword, true
	}
	if m := keyFragmentAtEnd.FindStringSubmatchIndex(s); m != nil {
		return m[2], catAPIKey, true
	}
	if m := assignmentAtEnd.FindStringSubmatchIndex(s); m != nil {
		if t := nameTier(s[m[2]:m[3]]); t != tierNone {
			return m[4], t.cat(), true
		}
	}
	return 0, "", false
}
