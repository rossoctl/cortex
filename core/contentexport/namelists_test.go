package contentexport

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/rossoctl/cortex/core/session"

	"golang.org/x/text/unicode/norm"
)

// noListsDir is a folder with no lists in it, so the tests never read the machine's own.
var noListsDir = filepath.Join(os.TempDir(), "cortex-contentexport-tests-no-lists")

func replaceNames(t *testing.T, names []string, in string) (string, int) {
	t.Helper()
	m := newNameMatcher(names, func(string) {})
	if m == nil {
		t.Fatal("no matcher")
	}
	counts := map[string]int{}
	return m.replace(in, counts), counts["name"]
}

func TestNames_FormsAndCases(t *testing.T) {
	names := []string{"Noam Sela", "Mary-Jane O'Neil", "Sela, Dana", "Rose Green", "Will Smith"}
	for in, want := range map[string]string{
		"ask Noam Sela or noam.sela or NOAM_SELA or noamsela": "ask [REDACTED:name] or [REDACTED:name] or [REDACTED:name] or [REDACTED:name]",
		"Noam said, then Sela's review":                       "[REDACTED:name] said, then [REDACTED:name]'s review",
		"mary-jane o’neil and maryjane.oneil":                 "[REDACTED:name] and [REDACTED:name]",
		"dana.sela and sela.dana":                             "[REDACTED:name] and [REDACTED:name]",
		"a rose is green, Rose agreed":                        "a rose is green, [REDACTED:name] agreed",
		"we will see; Will's PR; Don't; WILL":                 "we will see; [REDACTED:name]'s PR; Don't; [REDACTED:name]",
		"Noams and Selaenberg stay":                           "Noams and Selaenberg stay",
		"{\"t\":\"hi\\nNoam\"}":                               "{\"t\":\"hi\\n[REDACTED:name]\"}",
	} {
		if got, _ := replaceNames(t, names, in); got != want {
			t.Errorf("%q\n got %q\nwant %q", in, got, want)
		}
	}
	// "Will" before a contraction-looking 't is the word: Will't is no name.
	if got, _ := replaceNames(t, []string{"Will Smith"}, "Will't"); got != "Will't" {
		t.Errorf("Will't -> %q", got)
	}
}

// From the review: a one-word entry written in lowercase is a login or a handle. Only its
// Capitalized and UPPER forms were matched, so it stayed where it was written as listed.
func TestNames_ALowercaseLoginInAnyCase(t *testing.T) {
	for in, want := range map[string]string{
		"ping jdoe about it":     "ping [REDACTED:name] about it",
		"github.com/jdoe/repo":   "github.com/[REDACTED:name]/repo",
		"Jdoe and JDOE and JDoe": "[REDACTED:name] and [REDACTED:name] and [REDACTED:name]",
		"jdoes and xjdoe stay":   "jdoes and xjdoe stay",
	} {
		if got, _ := replaceNames(t, []string{"jdoe"}, in); got != want {
			t.Errorf("%q\n got %q\nwant %q", in, got, want)
		}
	}
	// A Capitalized one-word entry is still a name that may be a word: only as written.
	if got, _ := replaceNames(t, []string{"Will"}, "we will see, Will"); got != "we will see, [REDACTED:name]" {
		t.Errorf("Will: %q", got)
	}
}

// From the review: a URL escape before a part was read as the digit it ends with, so the part
// had no boundary before it and stayed.
func TestNames_AfterAURLEscape(t *testing.T) {
	for in, want := range map[string]string{
		"q=Dana%20Levi&x=1":    "q=[REDACTED:name]&x=1",
		"q=dana+levi&x=1":      "q=[REDACTED:name]&x=1",
		"q=dana%20levi":        "q=[REDACTED:name]",
		"search?q=Dana%2BLevi": "search?q=[REDACTED:name]",
		"search?q=dana%2blevi": "search?q=[REDACTED:name]", // a "+" as a URL writes it, from the review of #2476
		"q=dana%2Blevi&x=1":    "q=[REDACTED:name]&x=1",
		"q=dana%2Bfoo":         "q=dana%2Bfoo",
		"cafe%C3%A9Levi stays": "cafe%C3%A9Levi stays",
		"a%2FLevi%2Fb":         "a%2F[REDACTED:name]%2Fb",
	} {
		if got, _ := replaceNames(t, []string{"Dana Levi"}, in); got != want {
			t.Errorf("%q\n got %q\nwant %q", in, got, want)
		}
	}
}

// From the review: a name of four parts is matched without its apostrophe too, and in any case.
func TestNames_FourPartsInEveryApostropheForm(t *testing.T) {
	for _, in := range []string{"anna maria rose oneil", "Anna Maria Rose O'Neil", "anna.maria.rose.o’neil"} {
		if got, _ := replaceNames(t, []string{"Anna Maria Rose O'Neil"}, in); got != "[REDACTED:name]" {
			t.Errorf("%q -> %q", in, got)
		}
	}
}

// From the review: when the longest listed name at a place runs into a longer word, a shorter
// listed name there that ends at a boundary is still replaced.
func TestNames_AShorterNameWhenTheLongestRunsOn(t *testing.T) {
	names := []string{"Dana Levi", "Dana Levi Cohen"}
	for in, want := range map[string]string{
		"dana levi cohenberg":      "[REDACTED:name] cohenberg",
		"dana levi cohen and more": "[REDACTED:name] and more",
		"dana levin stays":         "dana levin stays",
	} {
		if got, _ := replaceNames(t, names, in); got != want {
			t.Errorf("%q\n got %q\nwant %q", in, got, want)
		}
	}
}

// From the review: a listed host that another listed host starts with no longer hides the longer
// one, whichever comes first in the list.
func TestIdentity_ListedHostThatStartsAnother(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, hostsFile), []byte("lab.example.org\nlab.example.org.uk\n"), 0o600)
	id, err := newIdentity(newPseudonyms(), IdentityConfig{Users: []string{"nobodyhere"}, Hosts: []string{"nohost"}, ListDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range []string{"ssh lab.example.org.uk", "ssh build.lab.example.org.uk", "ssh lab.example.org"} {
		if got := string(id.apply([]byte(in), map[string]int{})); strings.Contains(got, "example") {
			t.Errorf("%q -> %q", in, got)
		}
	}
}

// From the review: the lists are Cortex's own files, read by the process that runs the export.
// No environment variable adds to them: one set on the export command never reached Cortex.
func TestLists_OnlyTheFilesAreRead(t *testing.T) {
	t.Setenv("CORTEX_REDACT_NAMES", "Dana Levi")
	t.Setenv("CORTEX_REDACT_HOSTS", "corp.example.com")
	names, hosts, err := loadLists(t.TempDir())
	if err != nil || len(names) != 0 || len(hosts) != 0 {
		t.Errorf("names %q, hosts %q, err %v: want none from the environment", names, hosts, err)
	}
}

func TestNames_HebrewPrefixesMarksAndNotes(t *testing.T) {
	names := []string{"דנה לוי", "Seán Ó Briain", "Dana Levi (IBM Research)", "<dana@x.com> Avi Cohen", "Noam Sela/Haifa/IBM"}
	for in, want := range map[string]string{
		"ולדנה כתבה":                  "ול[REDACTED:name] כתבה", // two prefixes: and, to
		"שלוי אמר":                    "ש[REDACTED:name] אמר",
		"מדנהלה":                      "מדנהלה", // inside a longer word
		norm.NFD.String("Seán wrote"): "[REDACTED:name] wrote",
		"Dana Levi and IBM Research":  "[REDACTED:name] and IBM Research",
		"Avi Cohen":                   "[REDACTED:name]",
		"Noam Sela in Haifa":          "[REDACTED:name] in Haifa",
	} {
		if got, _ := replaceNames(t, names, in); got != want {
			t.Errorf("%q\n got %q\nwant %q", in, got, want)
		}
	}
}

// A name written with JSON \u escapes (Python's json.dumps writes every non-ASCII letter so) is
// the name too, with its boundaries read on the escaped letters.
func TestNames_JSONEscaped(t *testing.T) {
	names := []string{"דנה לוי", "Seán Ó Briain", "Mary O’Neil"}
	// esc writes each code point (hex) as JSON's backslash-u escape. Built, not written out, so
	// the escapes in this test cannot be decoded by an editor on the way into the file.
	esc := func(cps ...string) string {
		var b strings.Builder
		for _, cp := range cps {
			b.WriteString(`\` + "u" + cp)
		}
		return b.String()
	}
	dana, levi := esc("05d3", "05e0", "05d4"), esc("05dc", "05d5", "05d9")
	if !strings.Contains(dana, `\`) || len(dana) != 18 {
		t.Fatalf("esc built %q", dana)
	}
	for in, want := range map[string]string{
		`{"t":"ask ` + dana + ` ` + levi + ` now"}`:                              `{"t":"ask [REDACTED:name] now"}`,
		`{"t":"` + esc("05D3", "05E0", "05D4") + ` wrote"}`:                      `{"t":"[REDACTED:name] wrote"}`,
		`{"t":"Se` + esc("00e1") + `n said"}`:                                    `{"t":"[REDACTED:name] said"}`,
		`{"t":"` + esc("201c") + `O` + esc("2019") + `Neil` + esc("201d") + `"}`: `{"t":"` + esc("201c") + `[REDACTED:name]` + esc("201d") + `"}`,
		// Inside a longer escaped word: not the name.
		`{"t":"` + dana + esc("05dc", "05d4") + `"}`: `{"t":"` + dana + esc("05dc", "05d4") + `"}`,
		`{"t":"` + esc("05de") + dana + `"}`:         `{"t":"` + esc("05de") + dana + `"}`,
	} {
		got, _ := replaceNames(t, names, in)
		if got != want {
			t.Errorf("%s\n got %s\nwant %s", in, got, want)
		}
		if !json.Valid([]byte(got)) {
			t.Errorf("%s: not valid JSON after redaction: %s", in, got)
		}
	}
}

// A name part beside "_" is an identifier's, not the name; the full name joined with "_" still is.
func TestNames_UnderscoreIdentifiers(t *testing.T) {
	for in, want := range map[string]string{
		"MARK_DONE and DANA_URL stay":     "MARK_DONE and DANA_URL stay",
		"Mark wrote; MARK_COHEN; Dana":    "[REDACTED:name] wrote; [REDACTED:name]; [REDACTED:name]",
		"mark_cohen in a path, Dana Levi": "[REDACTED:name] in a path, [REDACTED:name]",
	} {
		if got, _ := replaceNames(t, []string{"Mark Cohen", "Dana Levi"}, in); got != want {
			t.Errorf("%q\n got %q\nwant %q", in, got, want)
		}
	}
}

// Where a name and a longer one start at the same place, the longer is replaced, once.
func TestNames_LongestWins(t *testing.T) {
	got, n := replaceNames(t, []string{"Dana Levi", "Dana Levi Cohen"}, "met Dana Levi Cohen today")
	if got != "met [REDACTED:name] today" || n != 1 {
		t.Errorf("got %q, %d replacements", got, n)
	}
}

func TestNames_ManyPartsWarn(t *testing.T) {
	var warned []string
	m := newNameMatcher([]string{"A1 Bee Cee Dee Eee"}, func(s string) { warned = append(warned, s) })
	if len(warned) != 1 || m == nil {
		t.Errorf("warned %v", warned)
	}
}

func TestReadListFile_Encodings(t *testing.T) {
	dir := t.TempDir()
	want := []string{"דנה לוי", "Noam Sela"}
	u16 := utf16.Encode([]rune(strings.Join(want, "\n")))
	le, be := []byte{0xff, 0xfe}, []byte{0xfe, 0xff}
	for _, u := range u16 {
		le = append(le, byte(u), byte(u>>8))
		be = append(be, byte(u>>8), byte(u))
	}
	var u32 []byte = []byte{0xff, 0xfe, 0, 0}
	for _, r := range strings.Join(want, "\n") {
		u32 = append(u32, byte(r), byte(r>>8), byte(r>>16), byte(r>>24))
	}
	for name, raw := range map[string][]byte{
		"utf8":     []byte(strings.Join(want, "\n")),
		"utf8-bom": append([]byte{0xef, 0xbb, 0xbf}, []byte(strings.Join(want, "\r\n"))...),
		"utf16le":  le,
		"utf16be":  be,
		"utf32le":  u32,
	} {
		p := filepath.Join(dir, name+".txt")
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := readListFile(p)
		if err != nil || strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
	for name, raw := range map[string][]byte{
		"ansi":         {0xe3, 0xf0, 0xe4, '\n'}, // cp1255 Hebrew
		"utf16-no-bom": {'Y', 0, 'o', 0, 'a', 0, 'v', 0},
	} {
		p := filepath.Join(dir, name+".txt")
		_ = os.WriteFile(p, raw, 0o600)
		if _, err := readListFile(p); !errors.Is(err, ErrListFile) {
			t.Errorf("%s: err %v, want ErrListFile", name, err)
		}
	}
	if got, err := readListFile(filepath.Join(dir, "missing.txt")); got != nil || err != nil {
		t.Errorf("missing: %q, %v", got, err)
	}
}

func TestHostEntry(t *testing.T) {
	for in, want := range map[string]string{
		"https://a.b.com:8443/x": "a.b.com", "*.a.b.com": "a.b.com", "a.b.com.": "a.b.com",
		"user@lab.example.com": "lab.example.com", "corp": "corp", "not a host": "",
	} {
		if got := hostEntry(in); got != want {
			t.Errorf("hostEntry(%q) = %q, want %q", in, got, want)
		}
	}
}

// Through the export: the lists in the Cortex directory are read, the names and hosts are
// gone, the JSON stays valid; an unreadable list refuses the export.
func TestWrite_NamesAndHostsLists(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, namesFile), []byte("# colleagues\nNoam Sela  # teammate\n"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, hostsFile), []byte("lab.example.org\ncorp\n"), 0o600)
	a := withArchive(t, func(s *session.Store) {
		call(s, sessA, "r1", `{"messages":[{"role":"user","content":"ask noam.sela about build.lab.example.org"}]}`, `{"content":[]}`)
	})
	cfg := IdentityConfig{Users: []string{"nobodyhere"}, Hosts: []string{"nohost"}, ListDir: dir}
	var out bytes.Buffer
	if _, err := Write(a, &out, Filter{Sessions: []string{sessA}, Identity: cfg}); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(out.Bytes(), []byte("noam")) || bytes.Contains(out.Bytes(), []byte("lab.example.org")) ||
		!json.Valid(bytes.TrimSpace(out.Bytes())) {
		t.Errorf("export: %s", out.Bytes())
	}
	_ = os.WriteFile(filepath.Join(dir, namesFile), []byte{'Y', 0, 'o', 0}, 0o600)
	if _, err := Write(a, &bytes.Buffer{}, Filter{Sessions: []string{sessA}, Identity: cfg}); !errors.Is(err, ErrListFile) {
		t.Errorf("an unreadable list: err %v, want ErrListFile", err)
	}
}

// A listed host is hidden on its own ("ssh lab.example.org") as well as under it, and only as a
// whole host: a longer name that merely starts or ends with it is another host.
func TestIdentity_ListedHostAlone(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, hostsFile), []byte("lab.example.org\n"), 0o600)
	id, err := newIdentity(newPseudonyms(), IdentityConfig{Users: []string{"nobodyhere"}, Hosts: []string{"nohost"}, ListDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	for in, wantGone := range map[string]bool{
		"ssh lab.example.org":            true,
		"https://lab.example.org:8443/x": true,
		"build.lab.example.org.":         true,
		`{"u":"\nlab.example.org"}`:      true,
		"LAB.Example.ORG":                true,
		"lab.example.organic":            false,
		"xlab.example.org":               false,
		"lab.example.org.evil.com":       false,
		// From the review: a leading dot, a wildcard and a URL-escaped slash before it.
		"NO_PROXY=localhost,.lab.example.org":   true,
		"cert for *.lab.example.org":            true,
		"domain=.lab.example.org; path=/":       true,
		"url=https%3A%2F%2Flab.example.org%2Fx": true,
	} {
		counts := map[string]int{}
		got := string(id.apply([]byte(in), counts))
		if gone := !strings.Contains(strings.ToLower(got), "lab.example.org"); gone != wantGone {
			t.Errorf("%q -> %q (hosts %d)", in, got, counts["host"])
		}
	}
	// A match that starts on an escape's hex digits leaves them to the escape (from the review:
	// "%2F%2Fwiki…" became "%2F%host-…").
	for _, in := range []string{"url=https%3A%2F%2Fwiki.lab.example.org", "url=https%3A%2F%2Fw3.ibm.com"} {
		if got := string(id.apply([]byte(in), map[string]int{})); !strings.HasPrefix(got, "url=https%3A%2F%2Fhost-") {
			t.Errorf("%q -> %q: want the escape kept whole", in, got)
		}
	}
	// A default suffix still needs a label: w3.ibm.com goes, the bare domain stays.
	if got := string(id.apply([]byte("see w3.ibm.com; ibm.com"), map[string]int{})); strings.Contains(got, "w3.ibm.com") || !strings.HasSuffix(got, "; ibm.com") {
		t.Errorf("default suffix: %q", got)
	}
}
