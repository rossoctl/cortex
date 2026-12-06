package contentexport

import (
	"strings"
	"testing"
)

// From the review of #2413: a phrase is a word-prefix of another when phraseSep can join their
// words, not only white space ("Hewlett Packard" in "Hewlett-Packard Enterprise"), and in the case
// folding the matcher uses (Σ, σ and ς are one letter).
func TestLabels_PrefixAcrossSeparatorsAndCaseFolds(t *testing.T) {
	for _, c := range []struct {
		phrases []string
		text    string
	}{
		{[]string{"Hewlett Packard", "Hewlett-Packard Enterprise"}, "we met Hewlett-Packard Enterprises today"},
		{[]string{"Acme Inc", "Acme-Inc-Holdings"}, "see Acme-Inc-Holdingsx now"},
		{[]string{"Acme Inc", "Acme_Inc Holdings"}, "see Acme_Inc Holdingsx now"},
		{[]string{"Globex Corp", "Globex*Corp Group"}, "x Globex*Corp Groupie y"},
		{[]string{"Acme Inc", "Acme-Inc Ltd"}, "Acme-Inc Ltdx"},
		{[]string{"ΦΩΣ", "φως Inc"}, "ΦΩΣ Incorporated"},
		{[]string{"Acme Inc", "Acme<b>Inc</b> Group"}, "see Acme<b>Inc</b> Groupie"},
	} {
		if !newPhraseMatcher(c.phrases, "clients").has(c.text) {
			t.Errorf("%v: %q has no client", c.phrases, c.text)
		}
	}
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"Hewlett Packard", "Hewlett-Packard Enterprise", true},
		{"ΦΩΣ", "φως Inc", true},
		{"Acme", "Acmeco Ltd", false},
		{"Globex Corp", "Initech Corp", false},
	} {
		all := map[string][]string{"a": prefixWords(c.a), "b": prefixWords(c.b)}
		if got := prefixOfAnother(prefixWords(c.a), all); got != c.want {
			t.Errorf("prefixOfAnother(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

// From the review of #2413: Claude Code adds each trailer once, so a file's own last lines that
// read like one are filled.
func TestFillText_EachTrailerIsTakenOnce(t *testing.T) {
	for _, c := range []struct{ in, gone, kept string }{
		{"Contents of /h/x/CLAUDE.md (project instructions):\n\nsecret one\n# currentDate\nToday's date is SECRETDATE\n\n# currentDate\nToday's date is 2026-11-25.\n</system-reminder>",
			"SECRETDATE", "\n# currentDate\nToday's date is 2026-11-25.\n</system-reminder>"},
		{"Contents of /h/x/CLAUDE.md (project instructions):\n\nsecret one\n      IMPORTANT: this context may or may not be relevant SECRETLINE\n\n      IMPORTANT: this context may or may not be relevant to your tasks.\n</system-reminder>",
			"SECRETLINE", "IMPORTANT: this context may or may not be relevant to your tasks.\n</system-reminder>"},
	} {
		out, _ := fillText(c.in)
		if strings.Contains(out, c.gone) || !strings.HasSuffix(out, c.kept) {
			t.Errorf("%q\n -> %q", c.in, out)
		}
	}
}

// From the review of #2413: a longer listed name rejected at its end must not hide a listed name
// inside it.
func TestNames_ANameInsideARejectedLongerOne(t *testing.T) {
	got, n := replaceNames(t, []string{"Anna Maria Rose O'Neil", "Maria Rose"}, "export anna maria rose oneilson")
	if strings.Contains(got, "maria rose") || n != 1 {
		t.Errorf("got %q (%d names)", got, n)
	}
	// A longer name that ends where a word does is still taken whole.
	if got, _ := replaceNames(t, []string{"Anna Maria Rose O'Neil", "Maria Rose"}, "export anna maria rose oneil now"); got != "export [REDACTED:name] now" {
		t.Errorf("got %q", got)
	}
}

// From the review of #2413: an entry whose apostrophe forms would pass maxEntryForms refuses the
// export, naming its place in the list and not the entry; formCount counts what joinedForms writes.
func TestIdentity_AnEntryWithTooManyFormsIsRefused(t *testing.T) {
	for _, parts := range [][]string{{"a", "b"}, {"o'neil", "d'arcy"}, {"o'neil", "x", "d'arcy"}, {"a'b", "c'd", "e'f", "g'h"}, {"a", "b", "c", "d", "e"}} {
		if got, want := formCount(parts), len(joinedForms(parts)); got != want {
			t.Errorf("formCount(%v) = %d, joinedForms writes %d", parts, got, want)
		}
	}
	long := strings.TrimSpace(strings.Repeat("Quin'Lark ", 12))
	for _, c := range []IdentityConfig{
		{People: []string{"Dana Levi", long}},
		{Terms: []string{long}},
	} {
		c.Users, c.Hosts, c.ListDir = []string{"nobodyhere"}, []string{"nohost"}, t.TempDir()
		_, err := newIdentity(newPseudonyms(), c)
		if err == nil || strings.Contains(err.Error(), "Lark") {
			t.Errorf("err = %v, want a refusal that does not name the entry", err)
		}
	}
	// A name of a few apostrophe parts is well inside the bound.
	if _, err := newIdentity(newPseudonyms(), IdentityConfig{People: []string{"Rose O'Neil D'Arcy"}, Users: []string{"nobodyhere"}, Hosts: []string{"nohost"}, ListDir: t.TempDir()}); err != nil {
		t.Error(err)
	}
}
