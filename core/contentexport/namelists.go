package contentexport

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// THE NAMES AND HOSTS LISTS (#1921 A2), ported from claude-record's redactor (its names and hosts
// lists, with the encoding and name-splitting fixes of its #41):
//   - ~/.cortex/redact-names.txt: other people's names, one full name per line ("Noam Sela",
//     "Sela, Noam", "Dana Levi (IBM Research)", "<dana@x.com> Dana Levi", "Noam Sela/Haifa/IBM").
//     A "#" starts a comment;
//   - ~/.cortex/redact-hosts.txt: internal domains, one per line, added to HostSuffixes
//     ("lab.example.com", "https://a.b.com:8443/x" and "*.a.b.com" are taken as their domain).
//     An entry with no dot is ignored, with a warning.
//
// The lists are read by the process that runs the export, Cortex itself, from the home of the
// account it runs under; no environment variable adds to them (from the review: one set on the
// export command never reached Cortex, and was silently ignored).
//
// A list file is UTF-8, with or without a byte-order mark, or UTF-16 or UTF-32 with one (Windows
// PowerShell 5 writes UTF-16). Anything else, or a NUL in the text (UTF-16 without a mark), is an
// error: guessing a code page could turn a name into other text, and the export refuses rather
// than export unredacted.
//
// A name matches:
//   - whole, in every joined form (space, "-", ".", "_", the Hebrew maqaf or nothing between its
//     parts, so dana.levi and DanaLevi too), in any case;
//   - by its parts alone, each only Capitalized or UPPER ("Will" the name, not "will" the word),
//     and not before a contraction ("Don't"); a possessive ("Dana's") is still the name;
//   - with apostrophes as ', ’ or none (O'Neil, O’Neil, ONeil), composed and decomposed (NFC, NFD);
//   - a Hebrew name after up to three of its one-letter prefixes (ו ה ב כ ל מ ש: "ולדנה").
// A word boundary is any letter or digit in any script, and an escape's letter ("\nDana").
// A name of more than 4 parts is matched whole only, with a warning: it is likely not one name.

// namesFile and hostsFile are the lists' names in the Cortex directory.
const (
	namesFile = "redact-names.txt"
	hostsFile = "redact-hosts.txt"
)

// ErrListFile is a list file that exists but cannot be read, or not as text. The error that
// wraps it names the file and the cause.
var ErrListFile = errors.New("contentexport: a redact list cannot be read")

// ErrListEntry is a list entry the export refuses, such as one with too many forms. The error
// that wraps it names the entry's place in its list and what to do, never the entry itself.
var ErrListEntry = errors.New("contentexport: a redact list entry is refused")

// readListFile returns a list file's lines, or none when it is missing.
func readListFile(path string) ([]string, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // the user's own list
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %s could not be read: %v", ErrListFile, filepath.Base(path), err)
	}
	var text string
	switch {
	case bytes.HasPrefix(raw, []byte{0xff, 0xfe, 0, 0}): // UTF-32 LE, before UTF-16 LE: its mark starts with UTF-16's
		text, err = decode32(raw[4:], false)
	case bytes.HasPrefix(raw, []byte{0, 0, 0xfe, 0xff}):
		text, err = decode32(raw[4:], true)
	case bytes.HasPrefix(raw, []byte{0xff, 0xfe}):
		text, err = decode16(raw[2:], false)
	case bytes.HasPrefix(raw, []byte{0xfe, 0xff}):
		text, err = decode16(raw[2:], true)
	default:
		raw = bytes.TrimPrefix(raw, []byte{0xef, 0xbb, 0xbf})
		if !utf8.Valid(raw) {
			err = errors.New("not UTF-8")
		}
		text = string(raw)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %s (%v); save it as UTF-8", ErrListFile, filepath.Base(path), err)
	}
	if strings.ContainsRune(text, 0) {
		return nil, fmt.Errorf("%w: %s has NUL characters, as UTF-16 without a byte-order mark does; save it as UTF-8",
			ErrListFile, filepath.Base(path))
	}
	return strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n"), nil
}

func decode16(b []byte, big bool) (string, error) {
	if len(b)%2 != 0 {
		return "", errors.New("odd UTF-16 length")
	}
	u := make([]uint16, len(b)/2)
	for i := range u {
		if big {
			u[i] = uint16(b[2*i])<<8 | uint16(b[2*i+1])
		} else {
			u[i] = uint16(b[2*i+1])<<8 | uint16(b[2*i])
		}
	}
	return string(utf16.Decode(u)), nil
}

func decode32(b []byte, big bool) (string, error) {
	if len(b)%4 != 0 {
		return "", errors.New("UTF-32 length not a multiple of 4")
	}
	var sb strings.Builder
	for i := 0; i < len(b); i += 4 {
		var r uint32
		if big {
			r = uint32(b[i])<<24 | uint32(b[i+1])<<16 | uint32(b[i+2])<<8 | uint32(b[i+3])
		} else {
			r = uint32(b[i+3])<<24 | uint32(b[i+2])<<16 | uint32(b[i+1])<<8 | uint32(b[i])
		}
		if r > unicode.MaxRune || r >= 0xd800 && r < 0xe000 {
			return "", errors.New("not a code point")
		}
		sb.WriteRune(rune(r))
	}
	return sb.String(), nil
}

// listed returns a list file's lines, comments ("#" to the line's end) and blank lines removed.
func listed(path string) ([]string, error) {
	lines, err := readListFile(path)
	var out []string
	for _, v := range lines {
		if i := strings.IndexByte(v, '#'); i >= 0 {
			v = v[:i]
		}
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out, err
}

// hostEntry is a hosts-list entry as a bare domain: "https://a.b.com:8443/x", "*.a.b.com" and
// "a.b.com." all become "a.b.com"; "" when it is no domain.
func hostEntry(e string) string {
	e = strings.ToLower(strings.TrimSpace(e))
	if i := strings.Index(e, "://"); i >= 0 {
		e = e[i+3:]
	}
	e = strings.SplitN(e, "/", 2)[0]
	if i := strings.LastIndexByte(e, '@'); i >= 0 {
		e = e[i+1:]
	}
	e = strings.SplitN(e, ":", 2)[0]
	e = strings.Trim(strings.TrimLeft(e, "*"), ".")
	if !hostEntryRe.MatchString(e) {
		return ""
	}
	return e
}

var hostEntryRe = regexp.MustCompile(`^[\w-]+(?:\.[\w-]+)*$`)

// nameApostrophes are the apostrophes a name part may hold: ' ’ ‘ (U+2018, which some keyboards
// and editors write; from the review of #2476: a listed "Rose O‘Neil" was split at it) and the
// Hebrew geresh (ג׳ני).
const nameApostrophes = "'’‘׳"

// inNamePart reports whether r belongs in a name part: a letter, a digit (Mo3ed, R2D2), an
// apostrophe or a combining mark (niqqud, a decomposed accent).
func inNamePart(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune(nameApostrophes, r) || unicode.Is(unicode.M, r)
}

// splitName splits a name into its parts on everything else, so a quote or a backslash never gets
// into a pattern, where it could match JSON's own. An apostrophe at a part's end is a quote, not
// the name's: "‘bob’" is bob, "‘Rose O'Neil’" is Rose and O'Neil (from the review of #2486: with ‘
// an apostrophe, "‘bob’" was no lowercase handle, so "ping bob" was kept). Not the geresh: a Hebrew
// name part may end in one. A geresh typed as ' is trimmed, though, so it stays in the text beside
// the redaction ("[REDACTED:name]'"), and so does the "D' " of a listed "D' Arcy": an apostrophe or
// an initial, the price of reading "‘bob’" as bob.
func splitName(s string) []string {
	var out []string
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return !inNamePart(r) }) {
		if f = strings.Trim(f, "'’‘"); f != "" {
			out = append(out, f)
		}
	}
	return out
}

var nameNotes = regexp.MustCompile(`\([^)]*(?:\)|$)|<[^>]*(?:>|$)`)

// namePartLists returns a name's parts, first name first: "Noam Sela" gives [[Noam Sela]];
// "Sela, Noam" gives [[Noam Sela] [Sela Noam]]. Not part of the name: an address-book suffix
// ("/Haifa/IBM"), and a note in parentheses or an email in angle brackets, wherever they are.
func namePartLists(name string) [][]string {
	name = strings.SplitN(name, "/", 2)[0]
	name = nameNotes.ReplaceAllString(name, " ")
	parts := splitName(name)
	if last, first, ok := strings.Cut(name, ","); ok {
		if swapped := splitName(first + " " + last); !slices.Equal(swapped, parts) {
			return [][]string{swapped, parts}
		}
	}
	return [][]string{parts}
}

// nameSeparators join a full name's parts: space, "-", ".", "_", the Hebrew maqaf, a space as a
// URL writes it ("+", "%20", and "%2520" encoded twice), a "+" as a URL writes it ("%2B", as in
// "dana%2Blevi"; from the review of #2476), or nothing.
var nameSeparators = []string{" ", "-", ".", "_", "־", "+", "%20", "%2520", "%2B", ""}

// urlCommaSeparators join "Last, First" as a URL writes it ("levi%2C+dana"), matched in any
// case. Not as text writes it: in any case, "a rose is green, Rose agreed" would hold "Rose
// Green", and "Levi, Dana" is matched already, each part Capitalized on its own. A URL in a
// URL's query encodes its comma twice ("levi%252C+dana", "Levi%252C%2520Dana"), from the review
// of #2425.
var urlCommaSeparators = []string{",+", ",%20", "%2C", "%2C+", "%2C%20",
	"%252C", "%252C+", "%252C%20", "%252C%2520"}

// apostropheForms are a part with its apostrophes as ', ’ or ‘ (U+2018, which some keyboards
// and editors write), or left out, or URL-encoded ("o%27neil", "o%E2%80%99neil"), the plain one
// twice too ("o%2527neil"; that and ‘ from the review of #2425). Not ’ encoded twice
// ("o%25E2%2580%2599neil"): every form is written into each pattern that holds the part, and
// that one would take a name's patterns past 10 KB.
func apostropheForms(p string) []string {
	if !strings.ContainsAny(p, "'’‘") {
		return []string{p}
	}
	base := strings.NewReplacer("’", "'", "‘", "'").Replace(p)
	return []string{base, strings.ReplaceAll(base, "'", "’"), strings.ReplaceAll(base, "'", "‘"),
		strings.ReplaceAll(base, "'", ""), strings.ReplaceAll(base, "'", "%27"),
		strings.ReplaceAll(base, "'", "%E2%80%99"), strings.ReplaceAll(base, "'", "%2527")}
}

// formTemplate is a set of a full name's forms: pieces in order, each the strings that may stand
// there (a part in its apostrophe forms, or one separator). Its forms are every choice of one
// string per piece. A part's apostrophes are all written alike ("d'o'r", never "d'o’r"), so a part
// is one piece, not one per apostrophe.
type formTemplate [][]string

// lastFirstTemplates are a name of 2 or 3 parts written "Last, First": its last part, a comma in
// any of seps, then the rest joined as joinedTemplates joins them. One template, every comma and
// separator a piece's alternatives, where that is groupable (see oneOrEach).
func lastFirstTemplates(parts, seps []string) []formTemplate {
	if len(parts) < 2 || len(parts) > 3 {
		return nil
	}
	last := apostropheForms(parts[len(parts)-1])
	rest := []formTemplate{{apostropheForms(parts[0])}}
	if len(parts) == 3 {
		rest = joinedEach(parts[:2])
	}
	var out []formTemplate
	for _, sep := range seps {
		for _, r := range rest {
			out = append(out, append(formTemplate{last, {sep}}, r...))
		}
	}
	return oneOrEach(append(formTemplate{last, seps}, joinedOne(parts[:len(parts)-1])...), out)
}

// joinedTemplates are a full name with every separator between its parts (mixed too) for up to 3
// parts; a longer name gets one separator throughout. Each part in all its apostrophe forms (from
// the review: only the first form was, so "anna maria rose oneil" kept a four-part O'Neil). Up to
// 3 parts, one template with every separator a piece's alternatives, where that is groupable.
func joinedTemplates(parts []string) []formTemplate {
	each := joinedEach(parts)
	if len(parts) > 3 {
		return each
	}
	return oneOrEach(joinedOne(parts), each)
}

// joinedOne is parts with every separator between each two: the forms of joinedEach's templates
// for up to 3 parts, as one template.
func joinedOne(parts []string) formTemplate {
	t := formTemplate{apostropheForms(parts[0])}
	for _, p := range parts[1:] {
		t = append(t, nameSeparators, apostropheForms(p))
	}
	return t
}

// oneOrEach is one, when it is groupable, or each: the same forms, one template per choice of the
// separators. One grouped template is a few patterns where each is dozens (from the review of
// #2425: 100 listed three-part names with an apostrophe built a 4 MB pattern). The checks
// groupable makes are each of a pair of pieces, a shortest form or a spelling, so one is
// groupable exactly when every one of each is; otherwise each keeps grouping those it can.
func oneOrEach(one formTemplate, each []formTemplate) []formTemplate {
	if one.groupable() {
		return []formTemplate{one}
	}
	return each
}

// joinedEach are joinedTemplates' templates, one per choice of the separators.
func joinedEach(parts []string) []formTemplate {
	var out []formTemplate
	var rec func(i int, acc formTemplate)
	rec = func(i int, acc formTemplate) {
		if i == len(parts) {
			out = append(out, slices.Clone(acc))
			return
		}
		for _, sep := range nameSeparators {
			rec(i+1, append(acc, []string{sep}, apostropheForms(parts[i])))
		}
	}
	first := formTemplate{apostropheForms(parts[0])}
	if len(parts) <= 3 {
		rec(1, first)
		return out
	}
	for _, sep := range nameSeparators {
		t := slices.Clone(first)
		for _, p := range parts[1:] {
			t = append(t, []string{sep}, apostropheForms(p))
		}
		out = append(out, t)
	}
	return out
}

// count is how many forms t has, saturated just past maxEntryForms.
func (t formTemplate) count() int {
	n := 1
	for _, alts := range t {
		n = min(n*len(alts), maxEntryForms+1)
	}
	return n
}

// expand writes t's forms.
func (t formTemplate) expand() []string {
	out := []string{""}
	for _, alts := range t {
		next := make([]string, 0, len(out)*len(alts))
		for _, acc := range out {
			for _, a := range alts {
				next = append(next, acc+a)
			}
		}
		out = next
	}
	return out
}

// markNorms are the normalizations markForms writes a word in: as it is, NFC and NFD.
var markNorms = []func(string) string{func(s string) string { return s }, norm.NFC.String, norm.NFD.String}

// groupable reports whether alternation may write t as one pattern of groups and still match
// exactly the forms it would match written out one by one. Each form is written composed and
// decomposed, so each piece's normalization must not reach into the next one's ("e" then a
// combining accent); and the filters alternation puts on each form must not apply to any of
// them: none under 3 characters, and none a generic account word.
func (t formTemplate) groupable() bool {
	for i, alts := range t {
		for _, a := range alts {
			if a == "" {
				continue
			}
			// A piece of combining marks alone ("̖") lets normalization reach through it
			// to the pieces on both sides, which the pairs below never compare: NFC composes
			// "Dana" + U+0316 + U+0301 into "Daná" + U+0316 (from the review of #2425).
			if i > 0 && (norm.NFC.FirstBoundaryInString(a) < 0 || norm.NFD.FirstBoundaryInString(a) < 0) {
				return false
			}
			for j := i + 1; j < len(t); j++ {
				for _, b := range t[j] {
					if b == "" {
						continue
					}
					for _, n := range markNorms[1:] {
						if n(a+b) != n(a)+n(b) {
							return false
						}
					}
				}
				if !slices.Contains(t[j], "") {
					break
				}
			}
		}
	}
	for _, n := range markNorms {
		short := 0
		for _, alts := range t {
			least := -1
			for _, a := range alts {
				if l := utf8.RuneCountInString(n(a)); least < 0 || l < least {
					least = l
				}
			}
			short += least
		}
		if short < 3 {
			return false
		}
		for c := range commonUserNames {
			if t.spells(c, func(s string) string { return strings.ToLower(n(s)) }) {
				return false
			}
		}
	}
	return true
}

// spells reports whether one of t's forms, each piece put through f, is w.
func (t formTemplate) spells(w string, f func(string) string) bool {
	at := map[int]bool{0: true}
	for _, alts := range t {
		next := map[int]bool{}
		for p := range at {
			for _, a := range alts {
				if s := f(a); strings.HasPrefix(w[p:], s) {
					next[p+len(s)] = true
				}
			}
		}
		at = next
	}
	return at[len(w)]
}

// maxEntryForms bounds the patterns one list entry adds (formCount). Written out, each part with
// an apostrophe multiplied an entry's forms (five each), so an entry of many such parts ("O'Neil"
// twelve times) built millions of strings and one huge pattern (from the reviews of #2413). A
// groupable template is one pattern whatever its apostrophes, so only one that is not grouped
// can reach the bound.
const maxEntryForms = 2000

// byFirstPiece is t as one template per string of its first piece. The regexp compiler merges
// alternatives only by a literal prefix they share, so a pattern that starts with a group stays
// a branch of its own after the first letter, at every place in the text: 100 listed names with
// an apostrophe in their first piece made the scan thousands of times the work (from the review
// of #2425). Starting with a literal, the patterns join the prefix tree. Each is a subset of t,
// so it is groupable when t is, and together they match t's forms.
func (t formTemplate) byFirstPiece() []formTemplate {
	if len(t) == 0 || len(t[0]) < 2 {
		return []formTemplate{t}
	}
	out := make([]formTemplate, 0, len(t[0]))
	for _, a := range t[0] {
		out = append(out, append(formTemplate{{a}}, t[1:]...))
	}
	return out
}

// formCount is how many patterns an entry of parts adds, saturated just past maxEntryForms: one
// per string of a groupable template's first piece, and each form of one that is written out.
// Apostrophes elsewhere no longer multiply them, but a template that cannot be grouped still
// does. withLastFirst counts a name's "Last, First" forms too.
func formCount(parts []string, withLastFirst bool) int {
	ts := joinedTemplates(parts)
	if withLastFirst {
		ts = append(ts, lastFirstTemplates(parts, urlCommaSeparators)...)
	}
	n := 0
	for _, t := range ts {
		if t.groupable() {
			n += len(t.byFirstPiece())
		} else {
			n += t.count()
		}
		n = min(n, maxEntryForms+1)
	}
	return n
}

// addTemplates adds ts to a matcher's words: as grouped patterns, each starting with a literal
// (byFirstPiece), where that matches the same forms (groupable), otherwise written out.
func addTemplates(ts []formTemplate, words map[string]bool, groups *[]formTemplate) {
	for _, t := range ts {
		if t.groupable() {
			*groups = append(*groups, t.byFirstPiece()...)
			continue
		}
		for _, f := range t.expand() {
			words[f] = true
		}
	}
}

// checkFormCounts refuses a names or terms entry whose forms would pass maxEntryForms. The export
// refuses rather than go out with that entry unmatched, and the error gives the entry's place in
// its list, not the entry: the list may be confidential.
func checkFormCounts(names, terms []string) error {
	for i, n := range names {
		for _, parts := range namePartLists(n) {
			if len(parts) >= 2 && formCount(parts, len(parts) <= 4) > maxEntryForms {
				return fmt.Errorf("%w: names entry %d (People first, then redact-names.txt) has %d parts with apostrophes enough to need over %d forms; write it with fewer parts", ErrListEntry, i+1, len(parts), maxEntryForms)
			}
		}
	}
	for i, t := range terms {
		if parts := termParts(strings.TrimSpace(t)); len(parts) >= 2 && formCount(parts, false) > maxEntryForms {
			return fmt.Errorf("%w: terms entry %d (Terms first, then redact-terms.txt) has %d parts with apostrophes enough to need over %d forms; write it with fewer parts", ErrListEntry, i+1, len(parts), maxEntryForms)
		}
	}
	return nil
}

// markForms are a word composed (NFC) and decomposed (NFD), so a list and a trace that encode
// an accent or niqqud differently still match.
func markForms(w string) []string {
	return []string{w, norm.NFC.String(w), norm.NFD.String(w)}
}

// nameMatcher finds the listed people's names in text.
type nameMatcher struct {
	anyCase *regexp.Regexp // full names, matched in any case
	cased   *regexp.Regexp // single parts, Capitalized or UPPER, matched as written
	// The same, anchored at both ends: is a shorter span at a match's start a name too (replace)?
	anyCaseWhole, casedWhole *regexp.Regexp
}

// whole is re anchored at both ends, or nil.
func whole(re *regexp.Regexp) *regexp.Regexp {
	if re == nil {
		return nil
	}
	return regexp.MustCompile(`^(?:` + re.String() + `)$`)
}

// newNameMatcher builds the matcher for names, or nil when there are none. warn gets a note
// for a name it only half trusts.
func newNameMatcher(names []string, warn func(string)) *nameMatcher {
	anyCase, cased := map[string]bool{}, map[string]bool{}
	var groups []formTemplate
	for _, n := range names {
		for _, parts := range namePartLists(n) {
			if len(parts) == 0 {
				continue
			}
			if len(parts) > 4 {
				warn(fmt.Sprintf("redact-names entry %q has %d parts; it is matched whole only", n, len(parts)))
				addTemplates(joinedTemplates(parts), anyCase, &groups)
				continue
			}
			if len(parts) >= 2 {
				addTemplates(joinedTemplates(parts), anyCase, &groups)
				addTemplates(lastFirstTemplates(parts, urlCommaSeparators), anyCase, &groups)
			}
			// A one-word entry written in lowercase is a login or a handle ("jdoe"), not a name
			// that is also a word: it is matched in any case, as written too (from the review:
			// only Jdoe and JDOE were, so "ping jdoe" kept it).
			if r, _ := utf8.DecodeRuneInString(parts[0]); len(parts) == 1 && unicode.IsLower(r) {
				for _, f := range apostropheForms(parts[0]) {
					if f != "" {
						anyCase[f] = true
					}
				}
				continue
			}
			for _, p := range parts {
				for _, f := range apostropheForms(p) {
					if f == "" {
						continue
					}
					r, size := utf8.DecodeRuneInString(f)
					cased[string(unicode.ToUpper(r))+strings.ToLower(f[size:])] = true
					cased[strings.ToUpper(f)] = true
					if strings.IndexFunc(f[size:], unicode.IsUpper) >= 0 {
						cased[f] = true // inner capitals as written: McDonald, D'Angelo
					}
				}
			}
		}
	}
	m := &nameMatcher{anyCase: alternation(anyCase, groups, true), cased: alternation(cased, nil, false)}
	if m.anyCase == nil && m.cased == nil {
		return nil
	}
	m.anyCaseWhole, m.casedWhole = whole(m.anyCase), whole(m.cased)
	return m
}

// alternation is one pattern matching any of words, the longest where several start at one
// place, or nil. Words under 3 characters and generic ones are left out. Each word with a
// non-ASCII letter is also matched as JSON writes it with every such letter escaped
// (backslash, "u", four hex digits per letter: Python's json.dumps does so by default).
//
// Sorted lexicographically, not by length, and leftmost-longest: words that share a prefix sit
// next to each other, where the regexp compiler merges them, so a long list stays one shared
// prefix tree instead of a flat scan per word.
//
// groups are templates (groupable ones) written as one pattern each, a group per piece, in each
// form alternation writes a word in: as it is, NFC and NFD, each as written, JSON-escaped and
// HTML-escaped. The escapes and normalizations are of the whole form, so each pattern applies
// one of them to every piece: it matches exactly the template's forms, written out one by one.
func alternation(words map[string]bool, groups []formTemplate, ignoreCase bool) *regexp.Regexp {
	var ws []string
	seen := map[string]bool{}
	add := func(f string) {
		if !seen[f] {
			seen[f] = true
			ws = append(ws, regexp.QuoteMeta(f))
		}
	}
	addPattern := func(p string) {
		if !seen["\x00"+p] {
			seen["\x00"+p] = true
			ws = append(ws, p)
		}
	}
	escapes := []func(string) string{
		func(s string) string { return s },
		func(s string) string { l, _ := jsonEscaped(s); return l },
		func(s string) string { _, u := jsonEscaped(s); return u },
		func(s string) string { l, _ := htmlEscaped(s); return l },
		func(s string) string { _, u := htmlEscaped(s); return u },
	}
	for _, t := range groups {
		for _, n := range markNorms {
			for _, e := range escapes {
				var b strings.Builder
				for _, alts := range t {
					qs := make([]string, 0, len(alts))
					for _, a := range alts {
						if q := regexp.QuoteMeta(e(n(a))); !slices.Contains(qs, q) {
							qs = append(qs, q)
						}
					}
					if len(qs) == 1 {
						b.WriteString(qs[0])
						continue
					}
					sort.Strings(qs)
					b.WriteString("(?:" + strings.Join(qs, "|") + ")")
				}
				addPattern(b.String())
			}
		}
	}
	for w := range words {
		for _, f := range markForms(w) {
			if utf8.RuneCountInString(f) < 3 || commonUserNames[strings.ToLower(f)] {
				continue
			}
			add(f)
			if lower, upper := jsonEscaped(f); lower != f {
				add(lower)
				add(upper)
			}
			if lower, upper := htmlEscaped(f); lower != f {
				add(lower)
				add(upper)
			}
		}
	}
	if len(ws) == 0 {
		return nil
	}
	sort.Strings(ws)
	flags := ""
	if ignoreCase {
		flags = "(?i)"
	}
	re := regexp.MustCompile(flags + "(?:" + strings.Join(ws, "|") + ")")
	re.Longest()
	return re
}

// jsonEscaped is s with every non-ASCII character written as a JSON \u escape (a surrogate pair
// above U+FFFF), in lower- and upper-case hex.
func jsonEscaped(s string) (lower, upper string) {
	var lo, up strings.Builder
	for _, r := range s {
		if r < utf8.RuneSelf {
			lo.WriteRune(r)
			up.WriteRune(r)
			continue
		}
		units := []rune{r}
		if r > 0xffff {
			a, b := utf16.EncodeRune(r)
			units = []rune{a, b}
		}
		for _, u := range units {
			fmt.Fprintf(&lo, `\u%04x`, u)
			fmt.Fprintf(&up, `\u%04X`, u)
		}
	}
	return lo.String(), up.String()
}

// htmlEscaped is s with "&", "<" and ">" written as JSON \u escapes, in lower- and upper-case
// hex, as Go's encoding/json (and the clients built on it) writes them by default: AT\u0026T.
// Such a writer keeps other characters as they are, so this is a form of its own beside
// jsonEscaped's.
func htmlEscaped(s string) (lower, upper string) {
	if !strings.ContainsAny(s, "&<>") {
		return s, s
	}
	lo := strings.NewReplacer("&", "\\u0026", "<", "\\u003c", ">", "\\u003e").Replace(s)
	up := strings.NewReplacer("&", "\\u0026", "<", "\\u003C", ">", "\\u003E").Replace(s)
	return lo, up
}

// escapedRuneBefore and escapedRuneAfter decode a JSON \u escape that ends at i or starts at j,
// so a name written escaped has its word boundaries checked on the letters, not on the hex.
func escapedRuneBefore(s string, i int) (rune, bool) {
	if i < 6 || s[i-6] != '\\' || s[i-5] != 'u' {
		return 0, false
	}
	return hexRune(s[i-4 : i])
}

func escapedRuneAfter(s string, j int) (rune, bool) {
	if j+6 > len(s) || s[j] != '\\' || s[j+1] != 'u' {
		return 0, false
	}
	return hexRune(s[j+2 : j+6])
}

func hexRune(h string) (rune, bool) {
	var r rune
	for i := 0; i < len(h); i++ {
		c := h[i]
		switch {
		case c >= '0' && c <= '9':
			r = r<<4 | rune(c-'0')
		case c >= 'a' && c <= 'f':
			r = r<<4 | rune(c-'a'+10)
		case c >= 'A' && c <= 'F':
			r = r<<4 | rune(c-'A'+10)
		default:
			return 0, false
		}
	}
	return r, true
}

// hebrewPrefixes are the one-letter prefixes Hebrew attaches to a word.
const hebrewPrefixes = "ובכלמשה"

// replace replaces the names in s with [REDACTED:name], counting them.
func (m *nameMatcher) replace(s string, counts map[string]int) string {
	for _, re := range []*regexp.Regexp{m.anyCase, m.cased} {
		if re == nil {
			continue
		}
		cased := re == m.cased
		whole := m.anyCaseWhole
		if cased {
			whole = m.casedWhole
		}
		ok := func(i, j int) bool {
			return nameBoundaryBefore(s, i, s[i:j]) && nameBoundaryAfter(s, j) &&
				!(cased && (contractionAfter(s, j) || underscoreBeside(s, i, j)))
		}
		var b strings.Builder
		last := 0
		// One match at a time, not FindAllStringIndex: a match rejected here must not hide a name
		// that starts inside it (from the review: with "Anna Maria Rose O'Neil" and "Maria Rose"
		// listed, "anna maria rose oneilson" kept "maria rose"). After a rejection the search goes
		// on one rune after the match's start; after a name, at the name's end.
		for off := 0; off < len(s); {
			loc := re.FindStringIndex(s[off:])
			if loc == nil {
				break
			}
			l := []int{off + loc[0], off + loc[1]}
			end := l[1]
			if !ok(l[0], end) {
				// The longest name here does not end at a boundary; a shorter one may (from the
				// review: with "Dana Levi Cohen" listed too, "dana levi cohenberg" kept "dana levi").
				end = -1
				for k := l[1] - 1; k > l[0]; k-- {
					if nameBoundaryAfter(s, k) && whole.MatchString(s[l[0]:k]) && ok(l[0], k) {
						end = k
						break
					}
				}
				if end < 0 {
					_, size := utf8.DecodeRuneInString(s[l[0]:])
					off = l[0] + max(size, 1)
					continue
				}
			}
			off = end
			b.WriteString(s[last:l[0]])
			b.WriteString("[REDACTED:name]")
			last = end
			counts["name"]++
		}
		if last > 0 {
			b.WriteString(s[last:])
			s = b.String()
		}
	}
	return s
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.Is(unicode.M, r)
}

// nameBoundaryBefore reports whether a name may start at i: no letter or digit before it, an
// escape's letter before it, or, for a Hebrew name, up to three prefix letters at a word start.
func nameBoundaryBefore(s string, i int, match string) bool {
	if i == 0 || escapeLetter(s, i-1) {
		return true
	}
	// An escaped letter before it continues the word (an escaped Hebrew prefix is not looked
	// through: an escaped vav before an escaped name stays, the conservative way); an escaped quote or
	// punctuation mark is a boundary.
	if r, ok := escapedRuneBefore(s, i); ok {
		return !isWordRune(r)
	}
	// A URL escape before it is the byte it stands for: "q=Dana%20Levi" has a space before Levi,
	// not the digit 0 (from the review). An escaped byte of a longer UTF-8 letter continues it.
	if i >= 3 && s[i-3] == '%' && isHexByte(s[i-2]) && isHexByte(s[i-1]) {
		b := unhex(s[i-2])<<4 | unhex(s[i-1])
		return b < 0x80 && !isWordRune(rune(b))
	}
	r, _ := utf8.DecodeLastRuneInString(s[:i])
	if !isWordRune(r) {
		return true
	}
	first, _ := utf8.DecodeRuneInString(match)
	if first < 0x590 || first > 0x5ff {
		return false
	}
	j := i
	for n := 0; n < 3 && j > 0; n++ {
		r, size := utf8.DecodeLastRuneInString(s[:j])
		if !strings.ContainsRune(hebrewPrefixes, r) {
			break
		}
		j -= size
		if j == 0 {
			return true
		}
		if p, _ := utf8.DecodeLastRuneInString(s[:j]); !isWordRune(p) {
			return true
		}
	}
	return false
}

func isHexByte(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// unhex is a hex digit's value; c is one (isHexByte).
func unhex(c byte) byte {
	switch {
	case c <= '9':
		return c - '0'
	case c >= 'a':
		return c - 'a' + 10
	}
	return c - 'A' + 10
}

func nameBoundaryAfter(s string, j int) bool {
	if j >= len(s) {
		return true
	}
	if r, ok := escapedRuneAfter(s, j); ok {
		return !isWordRune(r) // an escaped letter after an escaped name continues the word
	}
	r, _ := utf8.DecodeRuneInString(s[j:])
	return !isWordRune(r)
}

// underscoreBeside reports an "_" just before or after s[i:j]. A single part is a name where it
// stands alone; beside "_" it is part of an identifier (MARK_DONE, DANA_URL), and a full name
// joined with "_" is the any-case pattern's, which this does not apply to.
func underscoreBeside(s string, i, j int) bool {
	return i > 0 && s[i-1] == '_' || j < len(s) && s[j] == '_'
}

// contractionAfter reports a 't after a name part: "Don't", "Won't" are words of Claude
// Code's own prompt. A possessive ("Dana's") is still the name.
func contractionAfter(s string, j int) bool {
	rest := s[j:]
	for _, a := range []string{"'", "’"} {
		if t, ok := strings.CutPrefix(rest, a); ok && (strings.HasPrefix(t, "t") || strings.HasPrefix(t, "T")) {
			return nameBoundaryAfter(t, 1)
		}
	}
	return false
}

// loadLists reads the names and hosts lists from dir (the Cortex directory). A hosts entry that
// is no domain is left out with a warning.
func loadLists(dir string) (names, hostSuffixes []string, err error) {
	warn := func(msg string) { slog.Warn("contentexport: " + msg) }
	names, err = listed(filepath.Join(dir, namesFile))
	if err != nil {
		return nil, nil, err
	}
	hosts, err := listed(filepath.Join(dir, hostsFile))
	if err != nil {
		return nil, nil, err
	}
	for _, h := range hosts {
		if e := hostEntry(h); strings.Contains(e, ".") {
			hostSuffixes = append(hostSuffixes, e)
		} else {
			warn(fmt.Sprintf("redact-hosts entry %q is not a domain name (one per line, with a dot, like corp.example.com); it is ignored", h))
		}
	}
	return names, hostSuffixes, nil
}
