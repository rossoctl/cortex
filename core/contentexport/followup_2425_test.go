package contentexport

import (
	"regexp"
	"regexp/syntax"
	"strings"
	"testing"
)

// scanWork is the work of an unanchored scan of text with re, counted, not timed: the
// instructions the matcher's threads visit, summed over the text's runes. Each rune starts a
// thread at the pattern's start and steps every live one, as Go's NFA does. Literal prefixes
// shared by sorted alternatives are merged into one branch; an alternative that starts with a
// group is not, so its branches all stay live after the first letter.
func scanWork(t *testing.T, re *regexp.Regexp, text string) int {
	t.Helper()
	parsed, err := syntax.Parse(re.String(), syntax.Perl)
	if err != nil {
		t.Fatal(err)
	}
	prog, err := syntax.Compile(parsed.Simplify())
	if err != nil {
		t.Fatal(err)
	}
	work := 0
	var add func(set map[uint32]bool, pc uint32)
	add = func(set map[uint32]bool, pc uint32) {
		if set[pc] {
			return
		}
		set[pc] = true
		work++
		switch i := prog.Inst[pc]; i.Op {
		case syntax.InstAlt, syntax.InstAltMatch:
			add(set, i.Out)
			add(set, i.Arg)
		case syntax.InstNop, syntax.InstCapture, syntax.InstEmptyWidth:
			add(set, i.Out)
		}
	}
	live := map[uint32]bool{}
	for _, r := range text {
		add(live, uint32(prog.Start))
		next := map[uint32]bool{}
		for pc := range live {
			i := prog.Inst[pc]
			switch i.Op {
			case syntax.InstRune, syntax.InstRune1, syntax.InstRuneAny, syntax.InstRuneAnyNotNL:
				if i.MatchRune(r) {
					add(next, i.Out)
				}
			}
		}
		live = next
	}
	return work
}

// From the review of #2425: a spaced home folder in a prompt, ended by ">", and with its space
// escaped as a shell or JSON writes it, is replaced whole, with the pseudonym every spelling
// gets. Prose stays as written: a ">" after a space does not end a name, nor does an escaped
// space without a word after it.
func TestIdentity_ASpacedHomeFolderInAPromptOrEscaped(t *testing.T) {
	cfg := IdentityConfig{Users: []string{"alicej"}, Hosts: []string{"devbox1"}}
	idn := identityFor(t, nil, cfg)
	plain := string(idn.apply([]byte(`{"p":"C:/Users/John Smith/x"}`), map[string]int{}))
	pseudonym := strings.TrimSuffix(strings.TrimPrefix(plain, `{"p":"C:/Users/`), `/x"}`)
	if strings.Contains(pseudonym, "Smith") || pseudonym == plain {
		t.Fatalf("the plain spelling: %s", plain)
	}
	for _, c := range []struct{ in, want string }{
		{`{"t":"PS C:\\Users\\John Smith> dir"}`, `{"t":"PS C:\\Users\\` + pseudonym + `> dir"}`},
		{`{"t":"C:\\Users\\John Smith>git status"}`, `{"t":"C:\\Users\\` + pseudonym + `>git status"}`},
		{`cd /c/Users/John\ Smith/x`, `cd /c/Users/` + pseudonym + `/x`},
		{`{"t":"cd /c/Users/John\\ Smith/x"}`, `{"t":"cd /c/Users/` + pseudonym + `/x"}`},
		{`{"t":"{\"c\":\"cd /c/Users/John\\\\ Smith/x\"}"}`, `{"t":"{\"c\":\"cd /c/Users/` + pseudonym + `/x\"}"}`},
	} {
		if got := string(idn.apply([]byte(c.in), map[string]int{})); got != c.want {
			t.Errorf("%s -> %s, want %s", c.in, got, c.want)
		}
	}
	for _, c := range []struct{ in, kept string }{
		{`{"t":"C:\\Users\\bob is home > out.txt"}`, " is home > out.txt"},
		{`{"t":"cd C:\\Users\\bob && dir > x"}`, " && dir > x"},
		{`{"t":"see /home/bob\\  and the rest"}`, `\\  and the rest`},
		{`{"t":"look in /home/bob and the rest"}`, " and the rest"},
	} {
		got := applyOne(t, cfg, c.in)
		if strings.Contains(got, "bob") || !strings.Contains(got, c.kept) {
			t.Errorf("%s -> %s, want bob replaced and %q kept", c.in, got, c.kept)
		}
	}
}

// From the review of #2425: only the pseudonyms the export wrote are kept from an account's
// rule. An account whose name is 8 hex digits, written after "user-" or "host-" in the trace, is
// still replaced, and an account named "host" still keeps the host pseudonyms.
func TestIdentity_AHexAccountAfterAPseudonymPrefixIsReplaced(t *testing.T) {
	in := `{"t":"user-deadbeef and host-deadbeef"}`
	if got := applyOne(t, IdentityConfig{Users: []string{"deadbeef"}}, in); strings.Contains(got, "deadbeef") {
		t.Errorf("%s -> %s, the account stays", in, got)
	}
	// A listed host or account that has a pseudonym's shape is replaced too.
	for _, c := range []IdentityConfig{{Hosts: []string{"host-deadbeef"}}, {Users: []string{"user-deadbeef"}}} {
		in := `{"t":"ssh host-deadbeef as user-deadbeef"}`
		got := applyOne(t, c, in)
		if strings.Contains(got, "host-deadbeef") && len(c.Hosts) > 0 || strings.Contains(got, "user-deadbeef") && len(c.Users) > 0 {
			t.Errorf("%+v: %s -> %s, the listed name stays", c, in, got)
		}
	}
	idn := identityFor(t, nil, IdentityConfig{Users: []string{"host"}, HostSuffixes: []string{"corp.example"}})
	got := string(idn.apply([]byte(`{"t":"ssh lab.corp.example"}`), map[string]int{}))
	if want := `{"t":"ssh ` + idn.hostName("lab.corp.example") + `"}`; got != want {
		t.Errorf("an account named host: %s, want %s", got, want)
	}
}

// A name whose forms cannot be grouped is matched by its forms written out, never left out:
// here the composed spelling that a grouped pattern missed (from the review of #2425), through
// the export's rules.
func TestNames_AnUngroupableNameIsStillMatched(t *testing.T) {
	marks := string(rune(0x316)) + " " + string(rune(0x301))
	idn := identityFor(t, nil, IdentityConfig{People: []string{"Dana " + marks}})
	for _, in := range []string{
		`{"t":"ask Dan` + string(rune(0xe1)) + string(rune(0x316)) + ` today"}`,
		`{"t":"ask Dana` + string(rune(0x316)) + string(rune(0x301)) + ` today"}`,
	} {
		if got := string(idn.apply([]byte(in), map[string]int{})); strings.Contains(got, "Dan") {
			t.Errorf("%+q -> %+q, the name stays", in, got)
		}
	}
}

// From the re-review of #2425: the separator that ends a spaced home folder's name can start the
// next one. Consumed with the name, it hid "/home/bob" right after "/home/Ann Mary".
func TestIdentity_HomeFoldersBackToBack(t *testing.T) {
	cfg := IdentityConfig{Users: []string{"alicej"}}
	for _, in := range []string{
		`{"t":"/home/Ann Mary/home/bob"}`,
		`{"t":"C:\\Users\\John Smith\\Users\\bob\\x"}`,
		`{"t":"/home/Ann%20Mary/home/bob/src"}`,
	} {
		if got := applyOne(t, cfg, in); strings.Contains(got, "bob") || strings.Contains(got, "Mary") || strings.Contains(got, "Smith") {
			t.Errorf("%s -> %s, a name stays", in, got)
		}
	}
	// The second folder's root and separators stay as written.
	if got := applyOne(t, cfg, `{"t":"/home/Ann Mary/home/bob/src"}`); !regexp.MustCompile(`^\{"t":"/home/user-[0-9a-f]{8}/home/user-[0-9a-f]{8}/src"\}$`).MatchString(got) {
		t.Errorf("got %s", got)
	}
}

// From the re-review of #2425: words joined by escaped or encoded spaces alone are a home folder's
// name with no separator after them, as a shell writes "cd /c/Users/John\ Smith", and get the
// pseudonym the plain spelling gets. Under a Windows root a backslash is a separator, so the prose
// after "C:\Users\bob\ " stays.
func TestIdentity_AnEscapedSpaceAtTheEndOfAName(t *testing.T) {
	idn := identityFor(t, nil, IdentityConfig{Users: []string{"alicej"}})
	plain := string(idn.apply([]byte(`{"p":"C:/Users/John Smith/x"}`), map[string]int{}))
	pseudonym := strings.TrimSuffix(strings.TrimPrefix(plain, `{"p":"C:/Users/`), `/x"}`)
	if strings.Contains(pseudonym, "Smith") || pseudonym == plain {
		t.Fatalf("the plain spelling: %s", plain)
	}
	for _, c := range []struct{ in, want string }{
		{`cd /c/Users/John\ Smith`, `cd /c/Users/` + pseudonym},
		{`cd /c/Users/John\ Smith; ls`, `cd /c/Users/` + pseudonym + `; ls`},
		{`$ cd /Users/John\ Smith && git status`, `$ cd /Users/` + pseudonym + ` && git status`},
		{`{"t":"cd /c/Users/John\\ Smith"}`, `{"t":"cd /c/Users/` + pseudonym + `"}`},
		{`{"t":"open file:///Users/John%20Smith"}`, `{"t":"open file:///Users/` + pseudonym + `"}`},
	} {
		if got := string(idn.apply([]byte(c.in), map[string]int{})); got != c.want {
			t.Errorf("%s -> %s, want %s", c.in, got, c.want)
		}
	}
	// From the re-review of #2425: three and four words, where the backslash of a later escaped
	// space was taken for a separator.
	for _, words := range []string{"Ann Mary Lee", "Ann Mary Lee Ko"} {
		plain := string(idn.apply([]byte(`{"p":"C:/Users/`+words+`/x"}`), map[string]int{}))
		want := strings.TrimSuffix(strings.TrimPrefix(plain, `{"p":"C:/Users/`), `/x"}`)
		shell := strings.ReplaceAll(words, " ", `\ `)
		for _, c := range []struct{ in, want string }{
			{`cd /c/Users/` + shell, `cd /c/Users/` + want},
			{`cd /c/Users/` + shell + ` && make`, `cd /c/Users/` + want + ` && make`},
			{`cd /c/Users/` + strings.Replace(shell, `\ `, " ", 1), `cd /c/Users/` + want},
			{`{"t":"cd /c/Users/` + strings.ReplaceAll(words, " ", `\\ `) + `"}`, `{"t":"cd /c/Users/` + want + `"}`},
			{`{"t":"{\"c\":\"cd /home/` + strings.ReplaceAll(words, " ", `\\\\ `) + `\"}"}`, `{"t":"{\"c\":\"cd /home/` + want + `\"}"}`},
		} {
			if got := string(idn.apply([]byte(c.in), map[string]int{})); got != c.want {
				t.Errorf("%s -> %s, want %s", c.in, got, c.want)
			}
		}
	}
	// A shell's ";" ends a one-word name too.
	if got, want := string(idn.apply([]byte(`cd /home/bob; ls`), map[string]int{})), `cd /home/`+idn.userName("bob")+`; ls`; got != want {
		t.Errorf("%s, want %s", got, want)
	}
	// A ";" inside a folder's name is in it (from the re-review of #2425).
	for _, in := range []string{`{"cwd":"/home/bob;smith/src"}`, `cd /home/bob;smith`, `{"cwd":"/home/bob;;smith/src"}`} {
		if got := string(idn.apply([]byte(in), map[string]int{})); strings.Contains(got, "smith") {
			t.Errorf("%s -> %s, the name stays", in, got)
		}
	}
	got := string(idn.apply([]byte(`{"t":"C:\\Users\\bob\\ then more"}`), map[string]int{}))
	if want := `{"t":"C:\\Users\\` + idn.userName("bob") + `\\ then more"}`; got != want {
		t.Errorf("a Windows root: %s, want %s", got, want)
	}
}

// From the re-review of #2425: a configured account is still matched as written when its spaces
// are a run, a tab or a no-break space, in text and in a home folder. An account of spaces alone
// is left out, and its pattern is never empty: an empty one held the scan in place.
func TestIdentity_AConfiguredNameAsWritten(t *testing.T) {
	for _, u := range []string{"Ann  Mary", "Ann\tMary", "Ann Mary"} {
		idn := identityFor(t, nil, IdentityConfig{Users: []string{u}})
		for _, in := range []string{"hi " + u + " there", "/home/" + u + "/x"} {
			got := string(idn.apply([]byte(in), map[string]int{}))
			if strings.Contains(got, "Mary") || !strings.Contains(got, idn.userName(u)) {
				t.Errorf("account %q: %q -> %q, want it replaced whole", u, in, got)
			}
		}
	}
	idn := identityFor(t, nil, IdentityConfig{Users: []string{"   ", "alicej"}})
	if in, got := `{"t":"a -   - b"}`, string(idn.apply([]byte(`{"t":"a -   - b"}`), map[string]int{})); got != in {
		t.Errorf("an account of spaces: %q -> %q, want it unchanged", in, got)
	}
	// Checked on the pattern, not by running the scan: an empty pattern never ends it.
	for _, u := range []string{"   ", "\t", "Ann Mary"} {
		if spacedWord(u).MatchString("") {
			t.Errorf("spacedWord(%q) matches the empty string", u)
		}
	}
}

// madeUpNames are n made-up three-part names; with apostrophe, the first and last parts have
// one, so both the joined and the "Last, First" templates start with a part's apostrophe forms.
func madeUpNames(n int, apostrophe bool) []string {
	out := make([]string, n)
	for i := range n {
		s := string(rune('a'+i/26%26)) + string(rune('a'+i%26))
		first, last := "Dannq"+s, "Oneilq"+s
		if apostrophe {
			first, last = "D'Annq"+s, "O'Neilq"+s
		}
		out[i] = first + " Maryq" + s + " " + last
	}
	return out
}

// From the review of #2425: grouped templates whose first piece is a part's apostrophe forms
// were each a branch of their own at every byte, so 10 listed names with an apostrophe made the
// scan 20 times slower, and 100 of them 300 times. A name with an apostrophe now costs about what
// the same name without one costs, and its pattern stays small: a template per separator choice
// built 39 KB of pattern per name, so 100 names took seconds to compile.
func TestNames_ApostrophesDoNotMultiplyTheScan(t *testing.T) {
	prose := strings.Repeat("Our old ops notes: the overnight job opens one log, or so. ", 16)
	for _, n := range []int{10, 100} {
		plain := newNameMatcher(madeUpNames(n, false), func(string) {})
		quoted := newNameMatcher(madeUpNames(n, true), func(string) {})
		wp, wq := scanWork(t, plain.anyCase, prose), scanWork(t, quoted.anyCase, prose)
		size := len(quoted.anyCase.String())
		t.Logf("%d names, %d bytes: work %d without apostrophes, %d with (x%.1f); pattern %d bytes", n, len(prose), wp, wq, float64(wq)/float64(wp), size)
		if wq > 2*wp {
			t.Errorf("%d names: scan work %d with apostrophes against %d without: each apostrophe form stays a branch after the first letter", n, wq, wp)
		}
		if size > n*10_000 {
			t.Errorf("%d names: a %d-byte pattern, over 10 KB a name", n, size)
		}
	}
}
