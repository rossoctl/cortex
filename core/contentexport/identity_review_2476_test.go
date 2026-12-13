package contentexport

import (
	"strings"
	"testing"
)

// From the review of #2476: a drive letter before a backslash makes a root Windows's even when a
// JSON escape's letter follows the backslash ("C:\temp"), so an unlisted name ends at its first
// backslash, as on main; and "all" is kept only before the whole word "Users".
func TestIdentity_Review2476(t *testing.T) {
	cfg := IdentityConfig{Users: []string{"alicej"}, Hosts: []string{"devbox1"}}
	for _, in := range []string{
		`{"t":"C:\\temp/Users/zed\\ notes here"}`,
		`{"t":"C:\temp/Users/zed\\ notes here"}`,
		`{"t":"C:\\rest/Users/zed\\ notes here"}`,
	} {
		if got := applyOne(t, cfg, in); strings.Contains(got, "zed") || !strings.HasSuffix(got, `\\ notes here"}`) {
			t.Errorf("%s -> %s, want zed replaced and the rest kept", in, got)
		}
	}
	for _, in := range []string{
		`{"t":"/home/all userspace is ready"}`,
		`{"t":"/home/all users2/x"}`,
		`{"t":"/home/all users-old/x"}`, // from the re-review of #2476
		`{"t":"/home/all users.bak"}`,
		`{"t":"/home/all users-élan/x"}`, // from the re-review of #2486
		`{"t":"/home/all users.été"}`,
	} {
		if got := applyOne(t, cfg, in); strings.Contains(got, "/home/all") {
			t.Errorf("%s -> %s, all stays", in, got)
		}
	}
	for _, in := range []string{
		`{"t":"/home/All Users/x"}`,
		`{"t":"ls /home/all users"}`,
		`{"t":"see /home/all users."}`,
		`{"t":"/home/All Users-/x"}`,
		`{"p":"C:\\Users\\All Users\\x"}`,
	} {
		if got := applyOne(t, cfg, in); got != in {
			t.Errorf("%s -> %s, want it kept", in, got)
		}
	}
}
