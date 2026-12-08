package contentexport

import (
	"os/user"
	"strings"
	"testing"
)

// From the reviews of #2425: a command or prose after a single-word home folder is not taken
// into the folder's name. Only the user's folder name is replaced, as on main, and the rest is
// kept as written.
func TestIdentity_ACommandAfterAHomeFolderIsKept(t *testing.T) {
	idn := identityFor(t, nil, IdentityConfig{Users: []string{"alicej"}})
	for _, c := range []struct{ before, after string }{
		{`{"command":"cd /home/`, ` && make 2>&1"}`},
		{`{"command":"export HOME=/home/`, ` PATH=/usr/bin"}`},
		{`{"command":"ls /home/`, ` foo>bar"}`},
		{`{"command":"ls /home/`, ` src/main.go"}`},
		{`{"command":"grep foo /home/`, ` lib/"}`},
		{`{"command":"dir C:\\Users\\`, ` foo\\bar"}`},
		{`{"t":"Saved to /home/`, ` today.\nNext"}`},
		{`{"t":"echo /home/`, ` done\tok"}`},
		{`{"t":"see \"/home/`, ` now\" ok"}`},
		{`{"t":"{\"u\":\"/home/`, ` docs\\nmore\"}"}`},
		// A URL writes %20 between any words (from the second review of #2425's follow-up).
		{`{"u":"https://example.com/search?q=ls%20%2Fhome%2F`, `%20src%2Fmain.go"}`},
		{`{"u":"https://example.com/s?q=cat%20/home/`, `%20notes%20today"}`},
		{`{"u":"file:///home/`, `%20notes.txt"}`},
		// A drive letter makes a root Windows's, where a backslash is a separator.
		{`{"t":"C:/Users/`, `\\ foo"}`},
	} {
		in := c.before + "zed" + c.after
		got := string(idn.apply([]byte(in), map[string]int{}))
		if want := c.before + idn.userName("zed") + c.after; got != want {
			t.Errorf("%s -> %s, want %s", in, got, want)
		}
	}
	// One user, one pseudonym, however many times the folder is named.
	in := `{"command":"cp /home/zed/a /home/zed b/c"}`
	if got, want := string(idn.apply([]byte(in), map[string]int{})), `{"command":"cp /home/`+idn.userName("zed")+`/a /home/`+idn.userName("zed")+` b/c"}`; got != want {
		t.Errorf("%s -> %s, want %s", in, got, want)
	}
}

// A listed account with a space is replaced whole wherever a path or a prompt writes it, and
// words joined only by escaped spaces are one name even unlisted.
func TestIdentity_ASpacedHomeFolderIsReplacedWhole(t *testing.T) {
	idn := identityFor(t, nil, IdentityConfig{Users: []string{"John Smith"}})
	for _, in := range []string{
		`{"t":"PS C:\\Users\\John Smith> dir"}`,
		`{"t":"cd /c/Users/John Smith/src && make"}`,
		`{"t":"cd /c/Users/John\\ Smith"}`,
		`{"t":"file:///Users/John%20Smith/x"}`,
	} {
		if got := string(idn.apply([]byte(in), map[string]int{})); strings.Contains(got, "Smith") {
			t.Errorf("%s -> %s, Smith stays", in, got)
		}
	}
	for _, in := range []string{`{"t":"cd /home/Ann\\ Mary\\ Lee"}`, `{"t":"/home/Ann\\\\ Mary/x"}`} {
		if got := string(idn.apply([]byte(in), map[string]int{})); strings.Contains(got, "Mary") {
			t.Errorf("%s -> %s, Mary stays", in, got)
		}
	}
	// The shared folders are kept.
	for _, in := range []string{`{"t":"C:\\Users\\All Users\\x"}`, `{"t":"C:\\Users\\Default User\\x"}`} {
		if got := string(idn.apply([]byte(in), map[string]int{})); got != in {
			t.Errorf("%s -> %s, a shared folder", in, got)
		}
	}
}

// From the review of #2425's follow-up: on Windows the profile folder's name may differ from the
// account's (account jsmith, folder "C:\Users\Jon Quill"). The folder's name is the machine's
// own, so it is read whole in every spelling, as a listed account is. Made-up account and folder.
func TestIdentity_TheLocalProfileFolderIsALocalUser(t *testing.T) {
	cu, hd := currentUser, userHomeDir
	t.Cleanup(func() { currentUser, userHomeDir = cu, hd })
	currentUser = func() (*user.User, error) {
		return &user.User{Username: `CORPX\jqzx`, Name: "Jon Quill", HomeDir: `C:\Users\Jon Quill`}, nil
	}
	userHomeDir = func() (string, error) { return `C:\Users\jqzx.CORPX\`, nil }
	t.Setenv("USERNAME", "jqzx")
	t.Setenv("USER", "")
	got := localUsers()
	for _, want := range []string{"jqzx", "Jon Quill", "jqzx.CORPX"} {
		if !containsFold(got, want) {
			t.Errorf("localUsers() = %q, want %q in it", got, want)
		}
	}
	// A HOME that is not a user's folder is no account: its name is an ordinary word.
	for _, h := range []string{"/tmp", "/workspace", "/opt/app-root/src", `C:\build`} {
		userHomeDir = func() (string, error) { return h, nil }
		got := localUsers()
		for _, w := range []string{"tmp", "workspace", "src", "build"} {
			if containsFold(got, w) {
				t.Errorf("HOME %s: localUsers() = %q, holds %q", h, got, w)
			}
		}
	}
	userHomeDir = func() (string, error) { return `C:\Users\jqzx.CORPX\`, nil }
	// Users left empty, so the export reads the machine's (made-up here) accounts.
	idn, err := newIdentity(newPseudonyms(), IdentityConfig{Hosts: []string{"nohost"}, ListDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range []string{
		`{"t":"cd C:\\Users\\Jon Quill\\src"}`,
		`{"t":"ls /c/Users/Jon Quill/src"}`,
		`{"t":"ls /mnt/c/Users/Jon\\ Quill/src"}`,
		`{"t":"see C:\\Users\\jqzx.CORPX\\x"}`,
	} {
		out := string(idn.apply([]byte(in), map[string]int{}))
		if strings.Contains(out, "Quill") || strings.Contains(out, "jqzx") {
			t.Errorf("%s -> %s, the local user stays", in, out)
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
