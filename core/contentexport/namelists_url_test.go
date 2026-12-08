package contentexport

import (
	"strings"
	"testing"
)

// A listed name as a URL writes it: "Last, First" with an encoded comma, an encoded apostrophe,
// and a space encoded twice.
func TestNames_AListedNameAsAURLWritesIt(t *testing.T) {
	cfg := IdentityConfig{Users: []string{"alicej"}, Hosts: []string{"devbox1"}, People: []string{"Dana Levi", "Rose O'Neil", "Ann Mary Lee"}}
	for _, c := range []struct{ in, gone string }{
		{`{"u":"https://x.example/?q=levi%2C+dana"}`, "levi"},
		{`{"u":"https://x.example/?q=Levi%2C%20Dana"}`, "Levi"},
		{`{"t":"Levi, Dana wrote"}`, "Levi"},
		{`{"u":"https://x.example/?q=rose+o%27neil"}`, "neil"},
		{`{"u":"https://x.example/?q=O%27Neil%2C+Rose"}`, "Neil"},
		{`{"u":"https://x.example/?q=rose%20o%E2%80%99neil"}`, "neil"},
		{`{"u":"https://x.example/?q=dana%2520levi"}`, "levi"},
		{`{"u":"https://x.example/?q=lee%2C+ann+mary"}`, "mary"},
	} {
		if got := applyOne(t, cfg, c.in); strings.Contains(got, c.gone) {
			t.Errorf("%s -> %s, %q stays", c.in, got, c.gone)
		}
	}
	for _, in := range []string{
		`{"u":"https://x.example/?q=levity%2C+danalyst"}`,
		`{"u":"https://x.example/?q=levi%2C+danalyst"}`,
	} {
		if got := applyOne(t, cfg, in); strings.Contains(got, "[REDACTED") {
			t.Errorf("%s -> %s, want no name found", in, got)
		}
	}
}
