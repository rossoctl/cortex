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
// A cleaner can instead show an escape's text, dropping only its ESC and control runes:
// "token" + "\x1b[31m" + a key shows as "token [31m" + the key, and an OSC's text shows where it
// stood. So the rules also read s as such a cleaner shows it, in two copies, byte for byte
// (shownViews): one with each escape's own bytes as spaces and a string sequence's text kept,
// nested escapes in it as spaces too; and s itself, its C1 controls as spaces and a space before
// a key's known prefix that an escape's leftover is glued to ("[1" + "ghp_...", "(B" + "ghp_...").
// What they find there is replaced too.
func (r *Redactor) StringSkipping(s string) (string, Stats) {
	if _, at := skipInvisible(s); at == nil && shownViews(s) == nil {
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
	views := shownViews(s)
	if at == nil && views == nil {
		return r.Find(s, Context{})
	}
	var mapped []Edit
	if at != nil {
		for _, e := range r.Find(probe, Context{}) {
			end := len(s)
			if e.End < len(probe) {
				end = at[e.End]
			}
			mapped = append(mapped, Edit{Start: at[e.Start], End: end, Cat: e.Cat, Quote: e.Quote})
		}
	} else {
		mapped = r.Find(s, Context{})
	}
	for _, shown := range views {
		// Byte for byte, so its edits are edits of s, whole: a Quote must stay, or a bare value
		// in JSON inside an OSC is replaced with an unquoted marker.
		mapped = append(mapped, r.Find(shown, Context{})...)
	}
	// A C1 CSI (U+009B, parameters, a final byte) inside a key: a cleaner that drops the sequence
	// shows the key whole, and one that drops only the control shows it with the parameters glued
	// in ("ghp_" + 18 letters + "1m" + 18 more). Read both ways; these only add what they find, so
	// a C1 CSI's final letter is never hidden from the other reads. Each way drops the 7-bit
	// escapes too, and a C1 string sequence (OSC, DCS, SOS, PM, APC) whole: a key split by a C1
	// CSI and an "ESC [", or by a C1 OSC, is whole on a screen as well (from the review of #2425).
	if hasC1(s) {
		for _, whole := range []bool{true, false} {
			p, at := skipEscapes(s, whole)
			if at == nil {
				continue
			}
			for _, e := range r.Find(p, Context{}) {
				end := len(s)
				if e.End < len(p) {
					end = at[e.End]
				}
				// The Quote too: a bare JSON value's marker must be a string (from the review of
				// #2425: {"pass" + C1 CSI + "word":4839…} became invalid JSON).
				mapped = append(mapped, Edit{Start: at[e.Start], End: end, Cat: e.Cat, Quote: e.Quote})
			}
		}
	}
	if len(mapped) == 0 {
		return nil
	}
	return merge(mapped)
}

// shownViews is the two copies of s StringSkipping reads as a cleaner that shows an escape's text
// would show it, each the length of s; none when s holds no escape and no C1 control.
func shownViews(s string) []string {
	if !strings.ContainsRune(s, 0x1b) && !hasC1(s) {
		return nil
	}
	blanked := []byte(s)
	blankEscapes(s, blanked, 0, len(s))
	glued := []byte(s)
	for i := 0; i < len(s); i++ {
		c1 := s[i] == 0xc2 && i+1 < len(s) && s[i+1] >= 0x80 && s[i+1] <= 0x9f
		if c1 {
			glued[i], glued[i+1] = ' ', ' '
		}
		if s[i] != 0x1b && !c1 {
			continue
		}
		// An escape's leftover is shown glued to what follows it: a key's prefix just after it,
		// within a few bytes and with no blank between, gets a space before it.
		start := i + 1 // the first byte after the ESC or the C1 control
		if c1 {
			start = i + 2
		}
		for p := start + 1; p < len(s) && p-i <= 16 && s[p-1] > ' ' && s[p-1] < 0x7f; p++ {
			if isTokenByte(s[p-1]) && keyPrefixAtStart.MatchString(s[p:]) {
				glued[p-1] = ' '
				break
			}
		}
	}
	return []string{string(blanked), string(glued)}
}

// skipEscapes returns s as a cleaner shows it that drops its escapes, and for each byte of the
// result its offset in s; a nil map when there were none. With whole, every escape sequence
// escapeAt reads goes whole, by ESC or by a C1 control, and any other C1 control alone. Without,
// a C1 control goes alone, its parameters kept, and a 7-bit CSI or OSC whole. Either way the
// format characters and combining marks go too, as skipInvisible drops them: from the re-review
// of #2425, a key split by a C1 escape and by a zero-width space was whole in neither read.
func skipEscapes(s string, whole bool) (string, []int) {
	var out []byte
	var at []int
	skipped := false
	for i := 0; i < len(s); {
		n := 0
		c1 := s[i] == 0xc2 && i+1 < len(s) && s[i+1] >= 0x80 && s[i+1] <= 0x9f
		switch {
		case whole:
			if n, _, _ = escapeAt(s[i:]); n == 0 && c1 {
				n = 2
			}
		case c1:
			n = 2
		default:
			n = ansiLen(s[i:])
		}
		if n > 0 {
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
	if at == nil {
		at = []int{}
	}
	return string(out), at
}

func hasC1(s string) bool {
	for i := 0; i+1 < len(s); i++ {
		if s[i] == 0xc2 && s[i+1] >= 0x80 && s[i+1] <= 0x9f {
			return true
		}
	}
	return false
}

// blankEscapes makes each escape sequence's own bytes in b[from:to] spaces (b is a copy of s): a
// string sequence's introducer and terminator, with its text kept and the escapes in it blanked
// in turn, and every other sequence's ASCII bytes.
func blankEscapes(s string, b []byte, from, to int) {
	for i := from; i < to; {
		n, bs, be := escapeAt(s[i:to])
		if n == 0 {
			i++
			continue
		}
		if bs < 0 {
			for k := i; k < i+n; k++ {
				if s[k] < 0x80 || k < i+2 {
					b[k] = ' '
				}
			}
		} else {
			for k := i; k < i+bs; k++ {
				b[k] = ' '
			}
			blankEscapes(s, b, i+bs, i+be)
			for k := i + be; k < i+n; k++ {
				b[k] = ' '
			}
		}
		i += n
	}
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
	if at == nil { // all of s was skipped
		at = []int{}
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
//
// It reads only the two kinds above, as before: a wider reader here made the probe and the title
// squeeze hide what was text before (an "ESC x" letter, a charset selection's, a C1 CSI's), and a
// secret's first letter went with it. The wider reader (escapeAt) is used only by the shown views,
// which add what they find and never hide anything.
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

// escapeAt is the length of the escape sequence s starts with, or 0, and for a string sequence
// the offsets of its text (bs, be), else -1:
//   - a CSI: "ESC [" or C1 CSI, parameters, a final byte in @-~, within 256 bytes;
//   - a string sequence (OSC, DCS, SOS, PM, APC, by ESC or C1) to BEL, "ESC \" or C1 ST, within
//     512 bytes;
//   - a charset selection, ESC, an intermediate byte and one more: "ESC ( B";
//   - ESC and one byte in 0-~ ("ESC 7", "ESC c").
func escapeAt(s string) (n, bs, be int) {
	if len(s) < 2 {
		return 0, -1, -1
	}
	kind := s[1]
	switch {
	case s[0] == 0x1b:
	case s[0] == 0xc2:
		switch s[1] {
		case 0x9b:
			kind = '['
		case 0x9d:
			kind = ']'
		case 0x90:
			kind = 'P'
		case 0x98:
			kind = 'X'
		case 0x9e:
			kind = '^'
		case 0x9f:
			kind = '_'
		default:
			return 0, -1, -1
		}
	default:
		return 0, -1, -1
	}
	switch kind {
	case '[':
		for i := 2; i < len(s) && i < 256; i++ {
			if s[i] >= 0x40 && s[i] <= 0x7e {
				return i + 1, -1, -1
			}
		}
		return 0, -1, -1
	case ']', 'P', 'X', '^', '_':
		for i := 2; i < len(s) && i < 512; i++ {
			if s[i] == 0x07 {
				return i + 1, 2, i
			}
			if (s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\') || (s[i] == 0xc2 && i+1 < len(s) && s[i+1] == 0x9c) {
				return i + 2, 2, i
			}
		}
		return 0, -1, -1
	}
	if s[0] != 0x1b {
		return 0, -1, -1
	}
	switch {
	case kind >= 0x20 && kind <= 0x2f:
		if len(s) >= 3 && s[2] >= 0x30 && s[2] <= 0x7e {
			return 3, -1, -1
		}
	case kind >= 0x30 && kind <= 0x7e:
		return 2, -1, -1
	}
	return 0, -1, -1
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

// SecretNameAt reports whether s starts with a secret's name, a word the keyword rules read as
// one (password, PASSWD, api_key), of at most 64 bytes: where a cleaner dropped an escape whose
// final byte is the word's first letter, the word is still a name to a reader.
func SecretNameAt(s string) bool {
	n := 0
	for n < len(s) && n < 64 && (isLetter(s[n]) || s[n] == '_' || n > 0 && s[n] >= '0' && s[n] <= '9') {
		n++
	}
	return n > 1 && nameTier(s[:n]) != tierNone
}

// assignmentAtEnd is a name, an assignment and the start of a value, at the end of a text:
// "DB_PASSWORD=Sun" a clip cut short.
var assignmentAtEnd = regexp.MustCompile(`(?:^|[^A-Za-z0-9_.-])([A-Za-z_][A-Za-z0-9_.-]*(?:@[A-Za-z0-9_-]+)?)["']?[ \t]*(?::=|[:=])[ \t]*["']?([^\s"']+)$`)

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
		op := byte(0)
		if k := strings.IndexAny(s[m[3]:m[4]], ":="); k >= 0 {
			op = s[m[3]+k]
		}
		if t := nameTier(s[m[2]:m[3]]); t != tierNone && !passMetricAt(s[m[2]:m[3]], op) {
			return m[4], t.cat(), true
		}
	}
	return 0, "", false
}
