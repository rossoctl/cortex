package contentexport

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// From the reviews of #2413, where a filter on which phrases to try missed each of these: a
// shorter listed phrase is found inside a longer one's failed match, whatever joins its words and
// however its letters are cased, and an entry with no words is no panic.
func TestLabels_AShorterPhraseInsideAFailedLongerOne(t *testing.T) {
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
		{[]string{"Acme", "Acme-"}, "see Acme-x"},
		{[]string{"Acme Inc", `Acme\nInc Ltd`}, `Acme\nInc Ltdx`},
		{[]string{"---", "Acme"}, "see Acme"},
		{[]string{"Acme", "***"}, "see Acme"},
	} {
		if !newPhraseMatcher(c.phrases, "clients").has(c.text) {
			t.Errorf("%q: %q has no client", c.phrases, c.text)
		}
	}
}

// From the second review of #2413: a shorter listed host after a label inside a longer listed one
// ("example.org" in "lab.example.org.uk") no longer hides it, in either list order.
func TestIdentity_AListedHostInsideALongerOne(t *testing.T) {
	for _, c := range []struct{ list, in, gone string }{
		{"example.org\nlab.example.org.uk\n", "ssh lab.example.org.uk", "example"},
		{"lab.example.org.uk\nexample.org\n", "ssh lab.example.org.uk", "example"},
		{"example.org\nlab.example.org.uk\n", "ssh build.lab.example.org.uk", "example"},
		{"corp.io\nx.corp.io.internal\n", "curl https://y.x.corp.io.internal/a", "corp"},
		{"example.org\nlab.example.org.uk\n", "ssh lab.example.org", "example"},
		{"corp.io\nx.corp.io.internal\n", "curl https://a.corp.io/a", "corp"},
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, hostsFile), []byte(c.list), 0o600); err != nil {
			t.Fatal(err)
		}
		id, err := newIdentity(newPseudonyms(), IdentityConfig{Users: []string{"nobodyhere"}, Hosts: []string{"nohost"}, ListDir: dir})
		if err != nil {
			t.Fatal(err)
		}
		if got := string(id.apply([]byte(c.in), map[string]int{})); strings.Contains(got, c.gone) {
			t.Errorf("%q, %q -> %q", c.list, c.in, got)
		}
	}
	// A name that only starts with a listed host is another host, and is kept.
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, hostsFile), []byte("example.org\nlab.example.org.uk\n"), 0o600)
	id, err := newIdentity(newPseudonyms(), IdentityConfig{Users: []string{"nobodyhere"}, Hosts: []string{"nohost"}, ListDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if in := "see lab.example.org.ukx"; string(id.apply([]byte(in), map[string]int{})) != in {
		t.Errorf("%q was changed", in)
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

// From the reviews of #2413: an entry's apostrophes no longer multiply its patterns (a part is
// one group of its forms), so long apostrophe names are matched; one whose forms must still be
// written out past maxEntryForms refuses the export, naming its place in the list, not the entry.
func TestIdentity_AnEntryWithTooManyFormsIsRefused(t *testing.T) {
	cfg := func(c IdentityConfig) IdentityConfig {
		c.Users, c.Hosts, c.ListDir = []string{"nobodyhere"}, []string{"nohost"}, t.TempDir()
		return c
	}
	long := strings.TrimSpace(strings.Repeat("Quin'Lark ", 12))
	for _, c := range []IdentityConfig{
		{People: []string{"Dana Levi", long, "Rose O'Neil D'Arcy", "Ma'ya O'Neil D'Arcy", strings.TrimSpace(strings.Repeat("Qu'arLark ", 7))}},
		{Terms: []string{long}},
	} {
		id, err := newIdentity(newPseudonyms(), cfg(c))
		if err != nil {
			t.Fatal(err)
		}
		in := "see " + strings.ToLower(strings.ReplaceAll(long, "'", "%27")) + " and ma’ya-o%E2%80%99neil-d'arcy"
		if got := string(id.apply([]byte(in), map[string]int{})); strings.Contains(strings.ToLower(got), "lark") || len(c.People) > 0 && strings.Contains(got, "arcy") {
			t.Errorf("%q -> %q", in, got)
		}
	}
	// The joined forms are one template and the "Last, First" forms another, each one pattern per
	// apostrophe form of its first part (from the reviews of #2425): 7 + 7.
	if n := formCount([]string{"ma'ya", "o'neil", "d'arcy"}, true); n != 14 {
		t.Errorf("three apostrophe parts: %d patterns, want 14", n)
	}
	// A part that starts with a combining mark joins the one before it when nothing separates
	// them, so that form is written out, apostrophes and all: seven such parts are 5^7 forms.
	odd := strings.TrimSpace(strings.Repeat("Qu'a ́Lark'a ", 4))
	if n := formCount(splitName(odd), false); n != maxEntryForms+1 {
		t.Errorf("an ungroupable entry: formCount %d, want it saturated at %d", n, maxEntryForms+1)
	}
	for _, c := range []IdentityConfig{{People: []string{"Dana Levi", odd}}, {Terms: []string{odd}}} {
		_, err := newIdentity(newPseudonyms(), cfg(c))
		if err == nil || strings.Contains(err.Error(), "Lark") {
			t.Errorf("err = %v, want a refusal that does not name the entry", err)
		}
	}
}
