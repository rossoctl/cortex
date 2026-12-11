package contentexport

import (
	"strings"
	"testing"
)

// From the review of #2476: a listed name written with ‘ (U+2018) is not split at it, and a URL
// escape before a short listed account ("%2F", "%5C", "%20") is a word's start, as the byte is.
func TestNames_Review2476(t *testing.T) {
	rose := IdentityConfig{Users: []string{"alicej"}, Hosts: []string{"devbox1"}, People: []string{"Rose O‘Neil"}}
	for _, in := range []string{
		`{"t":"rose o‘neil said"}`,
		`{"t":"Rose O‘Neil said"}`,
		`{"t":"Rose O'Neil said"}`,
		`{"t":"rose o’neil said"}`,
		`{"t":"Rose ONeil said"}`,
	} {
		if got := applyOne(t, rose, in); strings.Contains(strings.ToLower(got), "neil") {
			t.Errorf("%s -> %s, Neil stays", in, got)
		}
	}
	ann := IdentityConfig{Users: []string{"alicej", "Ann Lee", "bob"}, Hosts: []string{"devbox1"}}
	for _, c := range []struct{ in, gone string }{
		{`{"u":"file:///C:%2FUsers%2FAnn%20Lee%2Fx"}`, "Lee"},
		{`{"u":"file:///C:%5CUsers%5CAnn%20Lee%5Cx"}`, "Lee"},
		{`{"u":"?q=cd%20%2Fsrv%2Fbob%2Fx"}`, "bob"},
		{`{"u":"?q=hi%20bob%20there"}`, "bob"},
	} {
		if got := applyOne(t, ann, c.in); strings.Contains(got, c.gone) {
			t.Errorf("%s -> %s, %q stays", c.in, got, c.gone)
		}
	}
	// Inside a word, or after an escape of a letter or digit, it is no account's.
	for _, in := range []string{
		`{"u":"see xAnn%20Lee/x"}`,
		`{"u":"?q=%2Fbobcat"}`,
		`{"u":"?q=%41bob"}`,
		`{"t":"thebob said"}`,
	} {
		if got := applyOne(t, ann, in); got != in {
			t.Errorf("%s -> %s, want it kept", in, got)
		}
	}
}
