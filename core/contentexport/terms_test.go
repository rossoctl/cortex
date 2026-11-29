package contentexport

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rossoctl/cortex/core/session"
)

// identityFor builds the identity rules with the given lists in a fresh Cortex directory.
func identityFor(t *testing.T, files map[string]string, c IdentityConfig) *identity {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if c.Users == nil {
		c.Users = []string{"nobodyhere"}
	}
	if c.Hosts == nil {
		c.Hosts = []string{"nohost"}
	}
	c.ListDir = dir
	id, err := newIdentity(newPseudonyms(), c)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// The extra terms, from the list file and from IdentityConfig.Terms, are replaced in any case as
// whole words; a word that only starts with one is kept.
func TestTerms_ListAndConfig(t *testing.T) {
	id := identityFor(t, map[string]string{termsFile: "# codenames\nProjectFalcon\n# the customer\nacme-corp\nab\n"},
		IdentityConfig{Terms: []string{"zorblax"}})
	for in, want := range map[string]string{
		"ask ProjectFalcon and PROJECTFALCON about acme-corp": "ask [REDACTED:term] and [REDACTED:term] about [REDACTED:term]",
		"the Zorblax build":                       "the [REDACTED:term] build",
		"projectfalconry and acme-corporate stay": "projectfalconry and acme-corporate stay",
		"ab is too short to be a term":            "ab is too short to be a term",
	} {
		if got := string(id.apply([]byte(in), map[string]int{})); got != want {
			t.Errorf("%q\n got %q\nwant %q", in, got, want)
		}
	}
}

// The terms are the list file's only: no environment variable adds to them (Cortex reads the
// lists, not the export command, so one set there never arrived).
func TestTerms_OnlyTheFile(t *testing.T) {
	t.Setenv("CORTEX_REDACT_TERMS", "skunkworks")
	id := identityFor(t, map[string]string{termsFile: "Blue Heron\n"}, IdentityConfig{})
	if got := string(id.apply([]byte("the skunkworks team and blue heron"), map[string]int{})); got != "the skunkworks team and [REDACTED:term]" {
		t.Errorf("got %q", got)
	}
}

// GitHub owner and repo are replaced in URLs and remotes; the rest of the URL stays; GitHub's own
// pages and the vendor's repositories are kept; a look-alike host is no GitHub.
func TestGitHubOwnerAndRepo(t *testing.T) {
	id := identityFor(t, nil, IdentityConfig{HostSuffixes: []string{"example.com"}})
	for in, want := range map[string]string{
		"see https://github.com/alice/secret-repo/pull/12": "see https://github.com/[REDACTED:owner]/[REDACTED:repo]/pull/12",
		"git@github.com:alice/secret-repo.git":             "git@github.com:[REDACTED:owner]/[REDACTED:repo].git",
		"https://www.github.com/alice/secret-repo":         "https://www.github.com/[REDACTED:owner]/[REDACTED:repo]",
		"https://raw.githubusercontent.com/alice/r/main/a": "https://raw.githubusercontent.com/[REDACTED:owner]/[REDACTED:repo]/main/a",
		"GET https://api.github.com/repos/alice/r/pulls":   "GET https://api.github.com/repos/[REDACTED:owner]/[REDACTED:repo]/pulls",
		"https://gist.github.com/alice/abc123":             "https://gist.github.com/[REDACTED:owner]/[REDACTED:repo]",
		"profile: github.com/alice":                        "profile: github.com/[REDACTED:owner]",
		`{"u":"https:\/\/github.com\/alice\/r"}`:           `{"u":"https:\/\/github.com\/[REDACTED:owner]\/[REDACTED:repo]"}`,
		"https://github.com/settings/tokens":               "https://github.com/settings/tokens",
		"https://github.com/anthropics/claude-code/issues": "https://github.com/anthropics/claude-code/issues",
		"notgithub.com/alice/x and alice.github.io/blog":   "notgithub.com/alice/x and [REDACTED:owner].github.io/blog",
	} {
		counts := map[string]int{}
		if got := string(id.apply([]byte(in), counts)); got != want {
			t.Errorf("%q\n got %q\nwant %q", in, got, want)
		}
	}
}

// A github. host under an internal suffix is a forge: its owner and repo go, and the host becomes
// a pseudonym as any internal host does.
func TestGitHubHostUnderAnInternalSuffix(t *testing.T) {
	id := identityFor(t, nil, IdentityConfig{HostSuffixes: []string{"example.com"}})
	got := string(id.apply([]byte("https://github.example.com/team/proj/blob/main/x"), map[string]int{}))
	if strings.Contains(got, "team") || strings.Contains(got, "proj") || !strings.Contains(got, "/[REDACTED:owner]/[REDACTED:repo]/blob/main/x") {
		t.Errorf("got %q", got)
	}
}

// A GitHub Enterprise host under an internal suffix keeps its owner and repo out, and its host
// becomes a pseudonym as before.
func TestGitHubEnterpriseHost(t *testing.T) {
	id := identityFor(t, nil, IdentityConfig{HostSuffixes: []string{"ibm.com"}})
	got := string(id.apply([]byte("git clone git@github.ibm.com:team/proj.git"), map[string]int{}))
	if strings.Contains(got, "team") || strings.Contains(got, "proj") || strings.Contains(got, "ibm.com") {
		t.Errorf("got %q", got)
	}
}

// Through the export: the terms list is read; an unreadable one refuses the export.
func TestWrite_TermsList(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, termsFile), []byte("ProjectFalcon\n"), 0o600)
	a := withArchive(t, func(s *session.Store) {
		call(s, sessA, "r1", `{"messages":[{"role":"user","content":"ship ProjectFalcon from github.com/alice/falcon"}]}`, `{"content":[]}`)
	})
	cfg := IdentityConfig{Users: []string{"nobodyhere"}, Hosts: []string{"nohost"}, ListDir: dir}
	var out bytes.Buffer
	if _, err := Write(a, &out, Filter{Sessions: []string{sessA}, Identity: cfg}); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(out.Bytes(), []byte("ProjectFalcon")) || bytes.Contains(out.Bytes(), []byte("alice")) {
		t.Errorf("export: %s", out.Bytes())
	}
	_ = os.WriteFile(filepath.Join(dir, termsFile), []byte{'Y', 0, 'o', 0}, 0o600)
	if _, err := Write(a, &bytes.Buffer{}, Filter{Sessions: []string{sessA}, Identity: cfg}); !errors.Is(err, ErrListFile) {
		t.Errorf("an unreadable terms list: err %v, want ErrListFile", err)
	}
}
