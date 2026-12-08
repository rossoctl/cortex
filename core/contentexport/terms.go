package contentexport

import (
	"fmt"
	"log/slog"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// THE EXTRA TERMS LIST (#1921 A2), ported from claude-record's redactor: ~/.cortex/redact-terms.txt,
// one term per line: a GitHub login that is not the person's name, a project's codename, a
// customer. Each is replaced with [REDACTED:term].
//
//   - A line is the term, LITERALLY: only a line that starts with "#" is a comment, so "C#core" is
//     a term, not "C".
//   - In any case, and with its words joined by a space, "-", "_", "." or nothing alike: a term
//     listed as "Project Falcon" matches project_falcon, Project-Falcon and ProjectFalcon too.
//   - As a whole word, where a camelCase or a digit boundary counts as one too: "Zephyr" matches in
//     ZephyrService, myZephyr and Zephyr2, but not in zephyrs.
//   - Its JSON-escaped spelling too, as the names list's (alternation).
//
// A term that would match too much is left out, with a warning: one under 3 characters, a generic
// account word ("admin"), or a word of the export's own markers ("owner", "redacted").

// termsFile is the extra terms list's name in the Cortex directory.
const termsFile = "redact-terms.txt"

// loadTerms reads the extra terms list from dir, literally (see above).
func loadTerms(dir string) ([]string, error) {
	var out []string
	lines, err := readListFile(filepath.Join(dir, termsFile))
	for _, l := range lines {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			out = append(out, l)
		}
	}
	return out, err
}

// markerWords are the words of the export's own markers: a term equal to one would replace a
// marker's word and nest markers.
var markerWords = map[string]bool{"redacted": true, "owner": true, "repo": true, "term": true, "name": true,
	"email": true, "user": true, "host": true, "password": true, "secret": true, "credential": true,
	"api_key": true, "jwt": true, "private_key": true, "encoded": true, "secret_value": true,
	"project": true, "account": true}

// termMatcher replaces the listed terms.
type termMatcher struct {
	re *regexp.Regexp
	// termWhole is re anchored at both ends: is a shorter span at a match's start a term too?
	termWhole *regexp.Regexp
}

func newTermMatcher(terms []string, warn func(string)) *termMatcher {
	words := map[string]bool{}
	var groups []formTemplate
	for _, t := range terms {
		t = strings.TrimSpace(t)
		switch low := strings.ToLower(t); {
		case t == "":
			continue
		case utf8.RuneCountInString(t) < 3:
			warn(fmt.Sprintf("redact-terms entry %q is under 3 characters; it is left out", t))
			continue
		case commonUserNames[low]:
			warn(fmt.Sprintf("redact-terms entry %q is a generic account word; it is left out", t))
			continue
		case markerWords[low]:
			warn(fmt.Sprintf("redact-terms entry %q is a word of the export's markers; it is left out", t))
			continue
		}
		if parts := termParts(t); len(parts) >= 2 {
			addTemplates(joinedTemplates(parts), words, &groups)
		} else {
			words[t] = true
		}
	}
	re := alternation(words, groups, true)
	if re == nil {
		return nil
	}
	return &termMatcher{re: re, termWhole: regexp.MustCompile(`^(?:` + re.String() + `)$`)}
}

// termParts splits a term into its words: at spaces, "-", "_" and ".", and at a camelCase
// boundary ("ProjectFalcon": Project, Falcon).
func termParts(t string) []string {
	var parts []string
	var cur []rune
	var prev rune
	flush := func() {
		if len(cur) > 0 {
			parts = append(parts, string(cur))
			cur = cur[:0]
		}
	}
	for _, r := range t {
		switch {
		case r == ' ' || r == '-' || r == '_' || r == '.':
			flush()
		case unicode.IsUpper(r) && unicode.IsLower(prev):
			flush()
			cur = append(cur, r)
		default:
			cur = append(cur, r)
		}
		prev = r
	}
	flush()
	return parts
}

// replace replaces each term in s that stands as a word (termBoundary) with [REDACTED:term]: at
// each start, the longest term that ends at a boundary. A match that cannot start where it does
// is passed by one character only, so a term inside it is still found ("skyblue heron" with
// "Blue Heron" and "Heron" listed); one that cannot end where it does is cut to a shorter term
// that can ("acme corporate" with "acme corp" and "acme" listed).
func (m *termMatcher) replace(s string, counts map[string]int) string {
	var b strings.Builder
	last := 0
	for pos := 0; pos < len(s); {
		l := m.re.FindStringIndex(s[pos:])
		if l == nil {
			break
		}
		i, j := pos+l[0], pos+l[1]
		end := -1
		if termBoundaryBefore(s, i) {
			for k := j; k > i; k-- {
				if (k == len(s) || utf8.RuneStart(s[k])) && termBoundaryAfter(s, k) &&
					(k == j || m.termWhole.MatchString(s[i:k])) {
					end = k
					break
				}
			}
		}
		if end < 0 {
			_, size := utf8.DecodeRuneInString(s[i:])
			pos = i + size
			continue
		}
		b.WriteString(s[last:i])
		b.WriteString("[REDACTED:term]")
		last, pos = end, end
		counts["term"]++
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// A TERM ALIGNS WITH WHOLE PARTS of an identifier, on both sides: a separator, a camelCase part,
// or a short version number. "Zephyr" matches in myZephyr, ZephyrService and Zephyr2, but "art"
// not in smART (ART is no camelCase part of it), and "abc" not in abc1234def or abc12345 (a run of
// letters and digits, as an id or our own host-abc12345 pseudonym is).

// maxVersionDigits is the longest digit run after a term that still reads as its version
// (Zephyr2, Python311).
const maxVersionDigits = 3

// termBoundaryBefore reports whether a term may start at i: a name boundary (nameBoundaryBefore),
// or a camelCase one, a lower-case letter or a digit before a Title-case part ("myZephyr", not
// "smART"). Never inside one of the export's own pseudonyms ("host-" or "user-" and 8 hex digits).
func termBoundaryBefore(s string, i int) bool {
	// A pseudonym's prefix is at a word's start, and its 8 hex digits end the word: ghost-falcon,
	// superuser-falcon and host-falcon are no pseudonyms, and their term counts.
	for _, pre := range []string{"host-", "user-"} {
		if k := i - len(pre); k >= 0 && s[k:i] == pre && (k == 0 || !isAlnum(s[k-1])) && pseudonymHexAt(s, i) {
			return false
		}
	}
	if nameBoundaryBefore(s, i, s[i:]) {
		return true
	}
	p, _ := utf8.DecodeLastRuneInString(s[:i])
	r, size := utf8.DecodeRuneInString(s[i:])
	next, _ := utf8.DecodeRuneInString(s[i+size:])
	return unicode.IsUpper(r) && unicode.IsLower(next) && (unicode.IsLower(p) || unicode.IsDigit(p))
}

// pseudonymHexAt reports whether a pseudonym's 8 lower-case hex digits start at s[i] and end the
// word there (userName, hostName).
func pseudonymHexAt(s string, i int) bool {
	if i+8 > len(s) || (i+8 < len(s) && isAlnum(s[i+8])) {
		return false
	}
	for _, c := range []byte(s[i : i+8]) {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// termBoundaryAfter reports whether a term may end at j: a name boundary, a short version number
// that itself ends the word ("Zephyr2", not "abc1234def"), or a camelCase boundary, a lower-case
// letter before an upper-case one ("ZephyrService").
func termBoundaryAfter(s string, j int) bool {
	if nameBoundaryAfter(s, j) {
		return true
	}
	p, _ := utf8.DecodeLastRuneInString(s[:j])
	r, _ := utf8.DecodeRuneInString(s[j:])
	if unicode.IsDigit(r) {
		k := j
		for k < len(s) && s[k] >= '0' && s[k] <= '9' {
			k++
		}
		return k-j <= maxVersionDigits && nameBoundaryAfter(s, k)
	}
	return unicode.IsUpper(r) && unicode.IsLower(p)
}

// warnTerms is the warning sink of newIdentity's term matcher.
func warnTerms(msg string) { slog.Warn("contentexport: " + msg) }
