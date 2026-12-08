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
		// A drive letter makes a root Windows's, where a backslash is a separator, and so does a
		// share written with forward slashes.
		{`{"t":"C:/Users/`, `\\ foo"}`},
		{`{"t":"see //srv/Users/`, `\\ foo"}`},
		// From the fourth review: the share needs no space before it, and may be deeper.
		{`{"t":"a\n//srv/Users/`, `\\ foo"}`},
		{`{"t":"path=//srv/Users/`, `\\ foo"}`},
		{`{"t":"[//srv/share/Users/`, `\\ foo]"}`},
		// From the fifth review: a drive letter or a share further back.
		{`{"t":"D:/backup/Users/`, `\\ foo"}`},
		{`{"t":"x C:/Windows.old/Users/`, `\\ foo"}`},
		{`{"t":"//h/a/b/c/d/Users/`, `\\ foo"}`},
		// From the sixth review: any drive letter or share before the root, however reached.
		{`{"t":"line\nD:/backup/Users/`, `\\ foo"}`},
		{`{"t":"D:/My Files/Users/`, `\\ foo"}`},
		{`{"t":"D:/données/Users/`, `\\ foo"}`},
		{`{"t":"C:/PROGRA~1/x/Users/`, `\\ foo"}`},
		{`{"t":"C:\\work/Users/`, `\\ foo"}`},
		{`{"t":"D:/a/b/c/d/e/f/g/h/i/Users/`, `\\ foo"}`},
		// From the seventh review: a backslash before the root, a lone digit, a drive letter.
		{`{"t":"C:%5Cdata/Users/`, `\\ notes"}`},
		{`{"t":"\\\\srv\\share/Users/`, `\\ notes"}`},
		{`{"t":"cd \\work/Users/`, `\\ notes"}`},
		{`{"t":"..\\backup/Users/`, `\\ notes"}`},
		{`{"t":"ls /home/`, `\\ 2>&1"}`},
		{`{"t":"cp /home/`, `\\ C:/x"}`},
		// From the eighth review: punctuation or a number after an escaped space is not a word.
		{`{"t":"(see /home/`, `\\ 2), then"}`},
		{`{"t":"cd /home/`, `\\ 10>&1"}`},
		{`{"t":"cd /home/`, `\\ 2024"}`},
		// A shell word after an escaped space at a folder's end is not in its name.
		{`{"t":"cd /home/`, `\\ && make"}`},
		{`{"t":"cp /home/`, `\\ $HOME"}`},
		{`{"t":"rsync /home/`, `\\ -av"}`},
	} {
		in := c.before + "zed" + c.after
		got := string(idn.apply([]byte(in), map[string]int{}))
		if want := c.before + idn.userName("zed") + c.after; got != want {
			t.Errorf("%s -> %s, want %s", in, got, want)
		}
	}
	// A joined name ends at punctuation, in every view, and keeps one pseudonym (from the eighth
	// review).
	am := idn.userName("Ann Mary")
	for _, c := range []struct{ in, want string }{
		{`{"t":"cd /home/Ann\\ Mary&& make"}`, `{"t":"cd /home/` + am + `&& make"}`},
		{`{"t":"cd /home/Ann\\ Mary&& make"}`, `{"t":"cd /home/` + am + `&& make"}`},
		{`{"t":"/home/Ann\\ Mary;ls"}`, `{"t":"/home/` + am + `;ls"}`},
		{`{"t":"see /home/Ann\\ Mary: done"}`, `{"t":"see /home/` + am + `: done"}`},
	} {
		if got := string(idn.apply([]byte(c.in), map[string]int{})); got != c.want {
			t.Errorf("%s -> %s, want %s", c.in, got, c.want)
		}
	}
	// A Windows sign at the text's first byte counts.
	for _, s := range []string{`\data/Users/zed\ foo`, `%5Cdata/Users/zed\ foo`} {
		if got := idn.replaceHomes(s, map[string]bool{}, map[string]int{}); !strings.HasSuffix(got, idn.userName("zed")+`\ foo`) {
			t.Errorf("%s -> %s, want zed's folder and then \\ foo", s, got)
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
	for _, in := range []string{`{"t":"cd /home/Ann\\ Mary\\ Lee"}`, `{"t":"/home/Ann\\\\ Mary/x"}`,
		// A scheme's slashes are no share, and its letters before ":/" no drive.
		`{"t":"file:///Users/Ann\\ Mary/x"}`, `{"t":"see https://h/Users/Ann\\ Mary/x"}`, `{"t":"open file:/x/home/Ann\\ Mary"}`} {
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
	// A HOME that is not a user's folder is no account: its name is an ordinary word. The
	// account's own name still is.
	for _, h := range []string{"/tmp", "/workspace", "/opt/app-root/src", `C:\build`, "/srv/home/data"} {
		userHomeDir = func() (string, error) { return h, nil }
		currentUser = func() (*user.User, error) { return &user.User{Username: "qzdef", HomeDir: "/home/qzdef"}, nil }
		got := localUsers()
		for _, w := range []string{"tmp", "workspace", "src", "build", "data"} {
			if containsFold(got, w) {
				t.Errorf("HOME %s: localUsers() = %q, holds %q", h, got, w)
			}
		}
		if !containsFold(got, "qzdef") {
			t.Errorf("HOME %s: localUsers() = %q, lost the account", h, got)
		}
	}
	for _, h := range []string{"/home/qzv", "/var/home/qzv", "/Users/qzv", "/mnt/c/Users/qzv"} {
		userHomeDir = func() (string, error) { return h, nil }
		if got := localUsers(); !containsFold(got, "qzv") {
			t.Errorf("HOME %s: localUsers() = %q, want qzv", h, got)
		}
	}
	// The account's own home folder counts wherever it is, as on main (from the fourth review of
	// #2425's follow-up), but a container's is never matched as a word.
	userHomeDir = func() (string, error) { return "/tmp", nil }
	for _, h := range []string{`D:\Profiles\qx9.CORPX`, "/export/home/qx9.CORPX"} {
		currentUser = func() (*user.User, error) { return &user.User{Username: "qzdef", HomeDir: h}, nil }
		if got := localUsers(); !containsFold(got, "qx9.CORPX") {
			t.Errorf("HomeDir %s: localUsers() = %q, want qx9.CORPX", h, got)
		}
	}
	for _, h := range []string{"/tmp", "/workspace", "/opt/app-root/src"} {
		currentUser = func() (*user.User, error) { return &user.User{Username: "qzdef", HomeDir: h}, nil }
		idn, err := newIdentity(newPseudonyms(), IdentityConfig{Hosts: []string{"nohost"}, ListDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		in := `{"t":"the tmp and workspace src files"}`
		if got := string(idn.apply([]byte(in), map[string]int{})); got != in {
			t.Errorf("HomeDir %s: %s -> %s", h, in, got)
		}
	}
	// A HomeDir with a trailing slash names no folder, as on main (from the eighth review).
	currentUser = func() (*user.User, error) { return &user.User{Username: "qzdef", HomeDir: "/data/"}, nil }
	if got := localUsers(); containsFold(got, "data") {
		t.Errorf("HomeDir /data/: localUsers() = %q", got)
	}
	// Nor through HOME (from the seventh review).
	currentUser = func() (*user.User, error) { return &user.User{Username: "qzdef", HomeDir: "/home/src"}, nil }
	userHomeDir = func() (string, error) { return "/home/src", nil }
	if got := localUsers(); containsFold(got, "src") {
		t.Errorf("HOME /home/src: localUsers() = %q", got)
	}
	userHomeDir = func() (string, error) { return "/tmp", nil }
	// The machine's own account of that name still is one (from the sixth review).
	for _, u := range []string{"tmp", "workspace", "src"} {
		currentUser = func() (*user.User, error) { return &user.User{Username: u, HomeDir: "/home/" + u}, nil }
		if got := localUsers(); !containsFold(got, u) {
			t.Errorf("account %s: localUsers() = %q", u, got)
		}
	}
	// A listed account of that name is still matched, as on main (from the fifth review).
	for _, u := range []string{"tmp", "workspace", "src"} {
		in := `{"t":"cd ` + u + ` && make"}`
		if got := applyOne(t, IdentityConfig{Users: []string{u}}, in); strings.Contains(got, " "+u+" ") {
			t.Errorf("Users %s: %s -> %s", u, in, got)
		}
	}
	currentUser = func() (*user.User, error) {
		return &user.User{Username: `CORPX\jqzx`, Name: "Jon Quill", HomeDir: `C:\Users\Jon Quill`}, nil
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

// From the third review of #2425's follow-up: "home" is never an account, but a listed name,
// person or term spelled Home is still matched. Made-up names.
func TestIdentity_HomeIsMatchedWhereListedAsANameOrTerm(t *testing.T) {
	for _, c := range []struct {
		cfg IdentityConfig
		in  string
	}{
		{IdentityConfig{Users: []string{"alicej"}, Names: []string{"Dana Home"}}, `{"t":"ask Dana Home today"}`},
		{IdentityConfig{Users: []string{"alicej"}, People: []string{"Dana Home"}}, `{"t":"ask Dana Home today"}`},
		{IdentityConfig{Users: []string{"alicej"}, Terms: []string{"Home"}}, `{"t":"the Home project"}`},
	} {
		if got := applyOne(t, c.cfg, c.in); strings.Contains(got, "Home") {
			t.Errorf("%+v: %s -> %s, Home stays", c.cfg, c.in, got)
		}
	}
	// As an account it is a root's name, never replaced.
	if got := applyOne(t, IdentityConfig{Users: []string{"home"}}, `{"t":"cd /home/zed"}`); !strings.Contains(got, "/home/") {
		t.Errorf("Users home: %s", got)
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
