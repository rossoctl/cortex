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

// From the review of #2425: a home folder in a shell command is read as main reads it, so only
// the user's folder name is replaced and the command after it is kept as written.
func TestIdentity_ACommandAfterAHomeFolderIsKept(t *testing.T) {
	idn := identityFor(t, nil, IdentityConfig{})
	for _, c := range []struct{ before, after string }{
		{`{"command":"cd /home/`, ` && make 2>&1"}`},
		{`{"command":"export HOME=/home/`, ` PATH=/usr/bin"}`},
	} {
		in := c.before + "zed" + c.after
		got := string(idn.apply([]byte(in), map[string]int{}))
		if want := c.before + idn.userName("zed") + c.after; got != want {
			t.Errorf("%s -> %s, want %s", in, got, want)
		}
	}
}

// From the review of #2425: a listed account padded with spaces never takes a home folder's
// root; the folder is kept and the user's name after it is still replaced.
func TestIdentity_APaddedAccountKeepsTheHomeRoot(t *testing.T) {
	for _, u := range []string{" users", "home ", " user "} {
		idn := identityFor(t, nil, IdentityConfig{Users: []string{u}})
		in := `{"p":"C:\\Users\\zed\\x and /home/zed/y"}`
		got := string(idn.apply([]byte(in), map[string]int{}))
		if !strings.Contains(got, `C:\\Users\\`) || !strings.Contains(got, `/home/`) || strings.Contains(got, "zed") {
			t.Errorf("Users %q: %s -> %s", u, in, got)
		}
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
