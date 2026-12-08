package contentexport

import (
	"strings"
	"testing"
)

// A home folder whose name holds a space is replaced whole: a listed account's in any spelling,
// and another's where its spaces are encoded or escaped. The shared folders with a space are kept.
func TestIdentity_AHomeFolderWithASpace(t *testing.T) {
	cfg := IdentityConfig{Users: []string{"alicej", "John Smith", "Jane Doe", "Ann Mary Lee"}, Hosts: []string{"devbox1"}}
	for _, c := range []struct{ in, gone string }{
		{`{"p":"C:\\Users\\John Smith\\work\\a.go"}`, "Smith"},
		{`{"p":"C:/Users/John Smith/work"}`, "Smith"},
		{`{"u":"file:///C:/Users/Jane%20Doe/work/a.go"}`, "Doe"},
		{`{"u":"file:///C:%2FUsers%2FJane%20Doe%2Fwork"}`, "Doe"},
		{`{"p":"/home/Ann Mary Lee/src"}`, "Lee"},
	} {
		got := applyOne(t, cfg, c.in)
		if strings.Contains(got, c.gone) {
			t.Errorf("%s -> %s, %q stays", c.in, got, c.gone)
		}
	}
	// Not listed: encoded or escaped spaces still join a name; a plain space ends it, as on main.
	other := IdentityConfig{Users: []string{"alicej"}, Hosts: []string{"devbox1"}}
	for _, in := range []string{`{"u":"file:///Users/Kim%20Ode/x"}`, `{"t":"cd /c/Users/Kim\\ Ode"}`} {
		if got := applyOne(t, other, in); strings.Contains(got, "Ode") {
			t.Errorf("%s -> %s, Ode stays", in, got)
		}
	}
	if got := applyOne(t, other, `{"p":"/home/Kim Ode/src"}`); strings.Contains(got, "Kim") || !strings.HasSuffix(got, ` Ode/src"}`) {
		t.Errorf("a plain space, not listed: %s, want main's reading", got)
	}
	// The same name in either spelling gets one pseudonym (in one export: each has its own).
	idn := identityFor(t, nil, cfg)
	a := string(idn.apply([]byte(`{"p":"C:/Users/Jane Doe/x"}`), map[string]int{}))
	b := string(idn.apply([]byte(`{"p":"C:/Users/Jane%20Doe/x"}`), map[string]int{}))
	if a != b {
		t.Errorf("two pseudonyms: %s and %s", a, b)
	}
	for _, in := range []string{
		`{"p":"C:\\Users\\All Users\\x"}`,
		`{"p":"C:\\Users\\Default User\\x"}`,
		`{"t":"see /home/ and C:\\Users\\Public\\x"}`,
	} {
		if got := applyOne(t, cfg, in); got != in {
			t.Errorf("%s -> %s, want it kept", in, got)
		}
	}
	// Prose after a home folder is not part of its name.
	in := `{"t":"look in /home/bob and the rest"}`
	got := applyOne(t, cfg, in)
	if strings.Contains(got, "bob") || !strings.Contains(got, " and the rest") {
		t.Errorf("%s -> %s", in, got)
	}
}
