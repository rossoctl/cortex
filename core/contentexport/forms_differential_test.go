package contentexport

import (
	"regexp"
	"sort"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

// The reference: names and terms written out form by form, as before the grouped patterns
// (from the reviews of #2413). The grouped patterns must match exactly what these do.

func refLastFirstForms(parts, seps []string) []string {
	if len(parts) < 2 || len(parts) > 3 {
		return nil
	}
	rest := apostropheForms(parts[0])
	if len(parts) == 3 {
		rest = refJoinedForms(parts[:2])
	}
	var out []string
	for _, last := range apostropheForms(parts[len(parts)-1]) {
		for _, sep := range seps {
			for _, r := range rest {
				out = append(out, last+sep+r)
			}
		}
	}
	return out
}

func refJoinedForms(parts []string) []string {
	var out []string
	var rec func(i int, acc string)
	rec = func(i int, acc string) {
		if i == len(parts) {
			out = append(out, acc)
			return
		}
		for _, f := range apostropheForms(parts[i]) {
			if i == 0 {
				rec(1, f)
				continue
			}
			for _, sep := range nameSeparators {
				rec(i+1, acc+sep+f)
			}
		}
	}
	if len(parts) <= 3 {
		rec(0, "")
		return out
	}
	for _, sep := range nameSeparators {
		var one func(i int, acc string)
		one = func(i int, acc string) {
			if i == len(parts) {
				out = append(out, acc)
				return
			}
			for _, f := range apostropheForms(parts[i]) {
				if i == 0 {
					one(1, f)
				} else {
					one(i+1, acc+sep+f)
				}
			}
		}
		one(0, "")
	}
	return out
}

// refWritten are the strings the old alternation matched for words: each word's mark forms that
// pass its filters, as written and escaped.
func refWritten(words map[string]bool) map[string]bool {
	out := map[string]bool{}
	for w := range words {
		for _, f := range markForms(w) {
			if utf8.RuneCountInString(f) < 3 || commonUserNames[strings.ToLower(f)] {
				continue
			}
			out[f] = true
			l, u := jsonEscaped(f)
			out[l], out[u] = true, true
			l, u = htmlEscaped(f)
			out[l], out[u] = true, true
		}
	}
	return out
}

// refAlternation is the old alternation: every string written out.
func refAlternation(words map[string]bool) *regexp.Regexp {
	var ws []string
	for s := range refWritten(words) {
		ws = append(ws, regexp.QuoteMeta(s))
	}
	sort.Strings(ws)
	return regexp.MustCompile(`^(?:(?i)(?:` + strings.Join(ws, "|") + `))$`)
}

// refMatcher answers what refAlternation matches, by lookup: the alternation is anchored and
// case-insensitive, so a string matches when it equals a written-out string up to case. Matching
// against the alternation is slow at this size; TestRefMatcher_MatchesTheAlternation holds the two
// to the same answers.
type refMatcher map[string]bool

func newRefMatcher(words map[string]bool) refMatcher {
	m := refMatcher{}
	for s := range refWritten(words) {
		m[foldKey(s)] = true
	}
	return m
}

func (m refMatcher) MatchString(s string) bool { return m[foldKey(s)] }

// foldKey replaces each rune of s with the smallest rune of its unicode.SimpleFold orbit, the
// equivalence (?i) matches a literal by.
func foldKey(s string) string {
	var b strings.Builder
	for _, r := range s {
		least := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			least = min(least, f)
		}
		b.WriteRune(least)
	}
	return b.String()
}

// newWritten are the strings the grouped patterns stand for, written out: each template's forms
// with one normalization and one escape applied to every piece.
func newWritten(words map[string]bool, groups []formTemplate) map[string]bool {
	out := refWritten(words)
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
				var applied formTemplate
				for _, alts := range t {
					var as []string
					for _, a := range alts {
						as = append(as, e(n(a)))
					}
					applied = append(applied, as)
				}
				for _, s := range applied.expand() {
					out[s] = true
				}
			}
		}
	}
	return out
}

// diffCorpus: 1 to 4 parts, 0 to 3 apostrophes, straight and curly, hyphens, accents composed
// and not, the URL spellings, and a part that starts with a combining mark (not groupable).
var diffCorpus = []string{
	"Dana Levi", "Rose O'Neil", "Rose O’Neil D'Arcy", "Ma'ya O'Neil D'Arcy", "Anna Maria Rose O'Neil",
	"O'Neil D'Arcy Ma'ya Lo'ra", "Jean-Luc Picard", "Seán Ó'Briain", "José O'Neil", "D'o'r Levi",
	"Levi, Dana", "O'Neil, Rose", "Dana Levi Cohen", "a b'c", "Al Bo", "Ro Ot", "Ad Min", "Qu'a ́Qu'a",
	"Zoë D’Arcy-Smith", "ma'ya o'neil",
	// From the review of #2425: parts that are combining marks alone. NFC composes the "a" with
	// U+0301 across U+0316, a part away.
	"Dana " + string(rune(0x316)) + " " + string(rune(0x301)),
}

// nameWords are a name's written-out words, the old way, and its patterns and templates, the
// grouped way.
func nameWords(name string) (oldWords, newWords map[string]bool, groups []formTemplate) {
	oldWords, newWords = map[string]bool{}, map[string]bool{}
	for _, parts := range namePartLists(name) {
		if len(parts) < 2 {
			continue
		}
		for _, f := range refJoinedForms(parts) {
			oldWords[f] = true
		}
		for _, f := range refLastFirstForms(parts, urlCommaSeparators) {
			oldWords[f] = true
		}
		addTemplates(joinedTemplates(parts), newWords, &groups)
		addTemplates(lastFirstTemplates(parts, urlCommaSeparators), newWords, &groups)
	}
	return oldWords, newWords, groups
}

func TestNames_GroupedPatternsMatchExactlyTheWrittenOutForms(t *testing.T) {
	kinds := map[string]int{}
	for _, name := range diffCorpus {
		oldWords, newWords, groups := nameWords(name)
		if len(oldWords) == 0 {
			continue
		}
		old := newRefMatcher(oldWords)
		newRe := alternation(newWords, groups, true)
		if newRe == nil {
			t.Fatalf("%q: no pattern", name)
		}
		newWhole := regexp.MustCompile(`^(?:` + newRe.String() + `)$`)
		oldSet, newSet := refWritten(oldWords), newWritten(newWords, groups)
		for s := range oldSet {
			if !newWhole.MatchString(s) {
				t.Errorf("%q: the grouped pattern misses %q", name, s)
			}
		}
		for s := range newSet {
			if !old.MatchString(s) {
				t.Errorf("%q: the grouped pattern matches %q, which the written-out forms did not", name, s)
			}
		}
		// Near misses, which both must reject: a part's apostrophes written two ways, a part
		// composed and another decomposed, one part JSON-escaped and another not, a separator
		// that is none, and a letter added.
		// Built from code points: an escape typed in a literal is too easy to get wrong.
		bs, curly, acute := string(rune(92)), string(rune(0x2019)), string(rune(0x301))
		curlyEsc := bs + "u2019"
		eComposed, eDecomposed := string(rune(0xe9)), "e"+acute
		oComposed, oDecomposed := string(rune(0xd3)), "O"+acute
		var near []string
		generic := 0
		for s := range oldSet {
			if strings.Contains(s, "D'o'r") {
				near = append(near, strings.Replace(s, "D'o'r", "D'o"+curly+"r", 1), strings.Replace(s, "D'o'r", "D'o"+curlyEsc+"r", 1))
				kinds["two apostrophe forms in a part"]++
			}
			if strings.HasPrefix(s, "Jos"+eDecomposed) && strings.Contains(s, curly) {
				near = append(near, strings.Replace(s, curly, curlyEsc, 1))
				kinds["one part escaped, the other not"]++
			}
			if strings.HasPrefix(s, "Se"+string(rune(0xe1))) && strings.Contains(s, oComposed) {
				near = append(near, strings.Replace(s, oComposed, oDecomposed, 1))
				kinds["one part composed, the other not"]++
			}
			if strings.HasPrefix(s, "Jos"+eComposed) && strings.Contains(s, "Neil") {
				near = append(near, strings.Replace(s, "Neil", "Ne"+acute+"il", 1))
				kinds["a mark the list does not have"]++
			}
			if generic < 200 {
				generic++
				near = append(near, s+"x", "x"+s, strings.Replace(s, " ", "~", 1)+"~")
			}
		}
		for _, s := range near {
			if o, n := old.MatchString(s), newWhole.MatchString(s); o || n {
				t.Errorf("%q: near miss %+q: written out %v, grouped %v; want both false", name, s, o, n)
			}
		}
		t.Logf("%q: %d forms written out, %d grouped templates, %d patterns", name, len(oldSet), len(groups), len(newWords))
	}
	for _, k := range []string{"two apostrophe forms in a part", "one part escaped, the other not", "one part composed, the other not", "a mark the list does not have"} {
		if kinds[k] == 0 {
			t.Errorf("no near miss of the kind %q was tried", k)
		}
	}
}

// Terms are joined as names are (no "Last, First"): the same check over a terms corpus.
func TestTerms_GroupedPatternsMatchExactlyTheWrittenOutForms(t *testing.T) {
	for _, term := range []string{"Project Falcon", "ProjectFalcon", "O'Brien-Labs", "blue_heron.v2", "Ma'ya O'Neil D'Arcy Labs", "ro-ot", "a b"} {
		parts := termParts(term)
		if len(parts) < 2 {
			t.Fatalf("%q: %d parts", term, len(parts))
		}
		oldWords, newWords := map[string]bool{}, map[string]bool{}
		var groups []formTemplate
		for _, f := range refJoinedForms(parts) {
			oldWords[f] = true
		}
		addTemplates(joinedTemplates(parts), newWords, &groups)
		old, newRe := newRefMatcher(oldWords), alternation(newWords, groups, true)
		newWhole := regexp.MustCompile(`^(?:` + newRe.String() + `)$`)
		for s := range refWritten(oldWords) {
			if !newWhole.MatchString(s) {
				t.Errorf("%q: the grouped pattern misses %q", term, s)
			}
		}
		for s := range newWritten(newWords, groups) {
			if !old.MatchString(s) {
				t.Errorf("%q: the grouped pattern matches %q, which the written-out forms did not", term, s)
			}
		}
	}
}

// refMatcher answers as refAlternation does, on names with curly apostrophes and accents composed
// and not: over the grouped forms in either case, with ſ for s and İ for i, which fold unlike
// lowercasing, and with a letter added or a space replaced.
func TestRefMatcher_MatchesTheAlternation(t *testing.T) {
	for _, name := range []string{"Rose O’Neil", "Seán Ó'Briain", "Zoë D’Arcy-Smith", "Levi, Dana"} {
		oldWords, newWords, groups := nameWords(name)
		re, m := refAlternation(oldWords), newRefMatcher(oldWords)
		var probes []string
		for s := range newWritten(newWords, groups) {
			probes = append(probes, s, strings.ToUpper(s), strings.ToLower(s), strings.ReplaceAll(s, "s", "ſ"),
				strings.ReplaceAll(s, "i", "İ"), s+"x", strings.Replace(s, " ", "~", 1))
		}
		matched := 0
		for _, s := range probes {
			want := re.MatchString(s)
			if got := m.MatchString(s); got != want {
				t.Errorf("%q: %+q: lookup %v, alternation %v", name, s, got, want)
			}
			if want {
				matched++
			}
		}
		if matched == 0 || matched == len(probes) {
			t.Errorf("%q: %d of %d probes matched; want both outcomes tried", name, matched, len(probes))
		}
	}
}
