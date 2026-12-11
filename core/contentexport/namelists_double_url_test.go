package contentexport

import (
	"strings"
	"testing"
)

// From the review of #2425: a listed name in a URL in a URL's query has its comma and its
// apostrophe encoded twice, and ‘ (U+2018) is an apostrophe too. Each is replaced whole.
func TestNames_ADoublyEncodedURLAndALeftQuote(t *testing.T) {
	idn := identityFor(t, nil, IdentityConfig{People: []string{"Dana Levi", "Rose O'Neil"}})
	for _, c := range []struct{ in, kept string }{
		{`{"u":"?q=Levi%252C%2520Dana"}`, "Dana"},
		{`{"u":"?q=levi%252C+dana"}`, "levi"},
		{`{"u":"?q=levi%252Cdana"}`, "levi"},
		{`{"u":"?q=levi%252C%20dana"}`, "levi"},
		{`{"u":"?q=Rose+O%2527Neil"}`, "Neil"},
		{`{"u":"?q=rose+o%2527neil"}`, "neil"},
		{`{"u":"?q=rose%2520o%2527neil"}`, "neil"},
		{`{"u":"?q=o%2527neil%252C+rose"}`, "rose"},
		{`{"t":"ask Rose O‘Neil today"}`, "Neil"},
		{`{"t":"ask rose o‘neil today"}`, "neil"},
	} {
		got := string(idn.apply([]byte(c.in), map[string]int{}))
		if strings.Contains(got, c.kept) {
			t.Errorf("%s -> %s, %q stays", c.in, got, c.kept)
		}
	}
	// Prose with a comma before a listed first name is not taken for "Last, First".
	in := `{"t":"a rose is green, Rose agreed"}`
	if got := string(idn.apply([]byte(in), map[string]int{})); !strings.Contains(got, "green") {
		t.Errorf("%s -> %s, green is taken", in, got)
	}
}
