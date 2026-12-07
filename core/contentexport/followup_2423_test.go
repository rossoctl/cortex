package contentexport

import (
	"regexp"
	"strings"
	"testing"
)

// From the review of #2423: Windows keeps an account folder's last dot as the short name's
// extension, so "john.smith" is JOHN~1.SMI, which shipped unchanged. A dotted name already in
// 8.3 form has no short name; the names without a dot keep theirs.
func TestShortName_KeepsTheExtension(t *testing.T) {
	for _, c := range []struct {
		user string
		hits []string // short names Windows writes for it
		miss []string // what must not match
	}{
		{"john.smith", []string{"JOHN~1.SMI", "john~2.smi"}, []string{"JOHNSM~1", "JOHN~1.SMX"}},
		{"a.b.cdefgh", []string{"AB~1.CDE"}, []string{"ABCDEF~1"}},
		{"mary.ann smith", []string{"MARY~1.ANN"}, []string{"MARYAN~1"}},
		{"Jane Doe", []string{"JANEDO~1"}, nil},
		{"nicolasxyz", []string{"NICOLA~1"}, nil},
	} {
		re := shortNamePattern(c.user)
		if re == nil {
			t.Errorf("%q: no short name", c.user)
			continue
		}
		for _, h := range c.hits {
			if !re.MatchString(`C:\Users\` + h + `\x`) {
				t.Errorf("%q: %s not matched by %s", c.user, h, re)
			}
		}
		for _, m := range c.miss {
			if re.MatchString(`C:\Users\` + m + `\x`) {
				t.Errorf("%q: %s matched by %s", c.user, m, re)
			}
		}
	}
	for _, u := range []string{"jane.doe", "ab.c"} {
		if re := shortNamePattern(u); re != nil {
			t.Errorf("%q is 8.3 already, got %s", u, re)
		}
	}
	// Through the export's rules: the whole short name goes, the extension too.
	id, err := newIdentity(newPseudonyms(), IdentityConfig{Users: []string{"john.smith"}, Hosts: []string{"nohost"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := string(id.apply([]byte(`dir C:\Users\JOHN~1.SMI\AppData`), map[string]int{})); strings.Contains(got, "JOHN") || strings.Contains(got, "SMI") {
		t.Errorf("got %q", got)
	}
}

// From the review of #2423: the host rules run before the account rules, so an account named
// "host" must not rewrite the host pseudonyms they wrote ("user" is a common name, never an
// account rule). The word on its own is still the account's.
func TestIdentity_AnAccountNamedHostKeepsTheHostPseudonyms(t *testing.T) {
	id, err := newIdentity(newPseudonyms(), IdentityConfig{Users: []string{"host"}, Hosts: []string{"nohost"}, HostSuffixes: []string{"corp.example"}})
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	got := string(id.apply([]byte("ssh lab.corp.example; host said hi"), counts))
	if !regexp.MustCompile(`^ssh host-[0-9a-f]{8}; user-[0-9a-f]{8} said hi$`).MatchString(got) || counts["host"] != 1 || counts["user"] != 1 {
		t.Errorf("%q, counts %v", got, counts)
	}
}
