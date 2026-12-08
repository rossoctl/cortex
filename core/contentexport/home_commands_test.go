package contentexport

import (
	"strings"
	"testing"
)

// From the review of #2425: a command after a single-word home folder is not taken into the
// folder's name. Only the user's folder name is replaced, as on main, and the command is kept.
func TestIdentity_ACommandAfterAHomeFolderIsKept(t *testing.T) {
	idn := identityFor(t, nil, IdentityConfig{})
	for _, c := range []struct{ before, after string }{
		{`{"command":"cd /home/`, ` && make 2>&1"}`},
		{`{"command":"export HOME=/home/`, ` PATH=/usr/bin"}`},
		{`{"command":"ls /home/`, ` foo>bar"}`},
	} {
		in := c.before + "zed" + c.after
		got := string(idn.apply([]byte(in), map[string]int{}))
		if want := c.before + idn.userName("zed") + c.after; got != want {
			t.Errorf("%s -> %s, want %s", in, got, want)
		}
	}
	// A spaced name is still read whole where a separator or a Windows prompt ends it.
	for _, c := range []struct{ in, name, rest string }{
		{`{"t":"PS C:\\Users\\John Smith> dir"}`, "John Smith", `> dir"}`},
		{`{"t":"cd /home/Ann%20Mary>log"}`, "Ann Mary", `>log"}`},
		{`{"t":"cd /home/Ann Mary/src && make"}`, "Ann Mary", `/src && make"}`},
	} {
		got := string(idn.apply([]byte(c.in), map[string]int{}))
		if !strings.Contains(got, idn.userName(c.name)+c.rest) {
			t.Errorf("%s -> %s, want %q's pseudonym then %s", c.in, got, c.name, c.rest)
		}
	}
}

// From the review of #2425: a listed account padded with spaces is read without them, so it
// never takes a home folder's root, and its match is not hidden by the padding.
func TestIdentity_APaddedAccountKeepsTheHomeRoot(t *testing.T) {
	for _, u := range []string{" users", "home ", " user ", " home"} {
		idn := identityFor(t, nil, IdentityConfig{Users: []string{u}})
		in := `{"p":"C:\\Users\\zed\\x and /home/zed/y"}`
		got := string(idn.apply([]byte(in), map[string]int{}))
		if !strings.Contains(got, `C:\\Users\\`) || !strings.Contains(got, `/home/`) || strings.Contains(got, "zed") {
			t.Errorf("Users %q: %s -> %s", u, in, got)
		}
	}
	idn := identityFor(t, nil, IdentityConfig{Users: []string{"bob "}})
	if got := string(idn.apply([]byte(`{"t":"bob is bob"}`), map[string]int{})); strings.Contains(got, "bob") {
		t.Errorf(`Users "bob ": bob is bob -> %s`, got)
	}
}
