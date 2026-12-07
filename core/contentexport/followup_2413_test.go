package contentexport

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// listedIdentity is an identity with hosts listed, and no local user or host that the test text
// could hold.
func listedIdentity(t *testing.T, hosts string) *identity {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, hostsFile), []byte(hosts), 0o600); err != nil {
		t.Fatal(err)
	}
	id, err := newIdentity(newPseudonyms(), IdentityConfig{Users: []string{"nobodyhere"}, Hosts: []string{"nohost"}, ListDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// From the review of #2413: a listed label may hold "_", which no label character follows, so a
// longest match that fails the end check can hold a shorter listed host that passes it. The
// shorter one is redacted, as it was before matches were leftmost-longest, and the search goes on
// after it.
func TestIdentity_AShorterHostInsideAFailedLongerOne(t *testing.T) {
	for _, c := range []struct{ list, in, gone string }{
		{"example.org\nlab.example.org._internal\n", "ssh lab.example.org._internalx", "lab.example"},
		{"lab.example.org._internal\nexample.org\n", "ssh lab.example.org._internalx", "lab.example"},
		{"example.org\nlab.example.org._internal\n", "ssh lab.example.org._internalx and b.example.org", "b.example"},
		{"example.org\nlab.example.org._internal\n", "lab.example.org._internal-x lab.example.org._internal", "example"},
		// A host that starts in the failed match's tail, after the shorter one.
		{"example.org\nlab.example.org._internal\ninternalx.net\n", "ssh lab.example.org._internalx.net", "internalx"},
	} {
		got := string(listedIdentity(t, c.list).apply([]byte(c.in), map[string]int{}))
		if strings.Contains(got, c.gone) || !strings.Contains(got, "host-") {
			t.Errorf("%q, %q -> %q", c.list, c.in, got)
		}
	}
	// A name that only starts with a listed host is still another host, and is kept.
	id := listedIdentity(t, "example.org\nlab.example.org._internal\n")
	if in := "see lab.example.orgx"; string(id.apply([]byte(in), map[string]int{})) != in {
		t.Errorf("%q was changed", in)
	}
}

// From the review of #2413: Claude Code writes the relevance note after the date, so a file's own
// relevance-note line before the real date section is the file's, and is filled. The real
// sections, in Claude Code's order, are still kept, one or both.
func TestFillText_TrailersAreTakenInClaudeCodesOrder(t *testing.T) {
	const head = "Contents of /h/x/CLAUDE.md (project instructions):\n\nsecret one\n"
	const date = "\n# currentDate\nToday's date is 2026-11-25.\n"
	const note = "\n      IMPORTANT: this context may or may not be relevant to your tasks.\n"
	out, _ := fillText(head + "      IMPORTANT: this context may or may not be relevant SECRETB\n" + date + "</system-reminder>")
	if strings.Contains(out, "SECRETB") || !strings.HasSuffix(out, date+"</system-reminder>") {
		t.Errorf("a file's relevance line before the date:\n%q", out)
	}
	for _, tail := range []string{date + note, date, note} {
		out, _ := fillText(head + tail + "</system-reminder>")
		if strings.Contains(out, "secret one") || !strings.HasSuffix(out, tail+"</system-reminder>") {
			t.Errorf("trailers %q:\n%q", tail, out)
		}
	}
}

// The shorter host is looked for only where a listed domain ends: a failed match with a long run
// of "._x" in a listed label costs one try per such end, not one per earlier end.
func TestIdentity_AFailedHostMatchTriesOnlyListedEnds(t *testing.T) {
	long := "example.org" + strings.Repeat("._x", 2000)
	id := listedIdentity(t, "example.org\n"+long+"\n")
	tries := 0
	hostRetry = func() { tries++ }
	t.Cleanup(func() { hostRetry = nil })
	in := "ssh lab." + long + "y"
	got := string(id.apply([]byte(in), map[string]int{}))
	if strings.Contains(got, "lab.example") || tries > 2 {
		t.Errorf("%d tries, %q...", tries, got[:min(len(got), 40)])
	}
}
