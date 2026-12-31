package contentexport

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// From the hostile review of e9fcb141, one probe per item: the owner and repo go in every
// spelling and context listed; GitHub's own hosts and pages, and look-alikes, stay.
func TestForges_ReviewProbes(t *testing.T) {
	id := identityFor(t, map[string]string{forgesFile: "ghe.corp.example\n"}, IdentityConfig{HostSuffixes: []string{}})
	for in, want := range map[string]string{
		// A port.
		"https://github.com:443/alice/secretproj":      "https://github.com:443/[REDACTED:owner]/[REDACTED:repo]",
		"ssh://git@github.com:22/alice/secretproj.git": "ssh://git@github.com:22/[REDACTED:owner]/[REDACTED:repo].git",
		// Other spellings.
		"github.com./alice/x":                            "github.com./[REDACTED:owner]/[REDACTED:repo]",
		"return_to=https%3A%2F%2Fgithub.com%2Falice%2Fx": "return_to=https%3A%2F%2Fgithub.com%2F[REDACTED:owner]%2F[REDACTED:repo]",
		`{"u":"https:\\\/\\\/github.com\\\/alice\\\/x"}`: `{"u":"https:\\\/\\\/github.com\\\/[REDACTED:owner]\\\/[REDACTED:repo]"}`,
		// A profile and its .keys.
		"see github.com/alice.": "see github.com/[REDACTED:owner].",
		"github.com/alice.keys": "github.com/[REDACTED:owner].keys",
		// Pages that name an owner.
		"https://github.com/orgs/acmeorg/people":        "https://github.com/orgs/[REDACTED:owner]/people",
		"https://github.com/sponsors/alice":             "https://github.com/sponsors/[REDACTED:owner]",
		"GET https://api.github.com/orgs/acmeorg/repos": "GET https://api.github.com/orgs/[REDACTED:owner]/repos",
		// owner/repo with no URL, in the contexts that mean it.
		"gh repo clone alice/x":                             "gh repo clone [REDACTED:owner]/[REDACTED:repo]",
		"gh pr list -R alice/x --state open":                "gh pr list -R [REDACTED:owner]/[REDACTED:repo] --state open",
		`"dep": "github:alice/x"`:                           `"dep": "github:[REDACTED:owner]/[REDACTED:repo]"`,
		`{"full_name":"alice/x","owner":{"login":"alice"}}`: `{"full_name":"[REDACTED:owner]/[REDACTED:repo]","owner":{"login":"[REDACTED:owner]"}}`,
		// An owner in a subdomain, and credentials before the host.
		"https://alice.github.io/blog": "https://[REDACTED:owner].github.io/blog",
		// A listed Enterprise host, and the other public forges.
		"https://ghe.corp.example/team/proj":  "https://ghe.corp.example/[REDACTED:owner]/[REDACTED:repo]",
		"https://gitlab.com/group/proj/-/mr":  "https://gitlab.com/[REDACTED:owner]/[REDACTED:repo]/-/mr",
		"https://bitbucket.org/team/proj/src": "https://bitbucket.org/[REDACTED:owner]/[REDACTED:repo]/src",
		// Kept: GitHub's own hosts and pages, an advisory, the vendor, look-alikes, plain a/b.
		"https://docs.github.com/en/actions":           "https://docs.github.com/en/actions",
		"https://cli.github.com/manual/gh_pr":          "https://cli.github.com/manual/gh_pr",
		"https://github.blog/changelog/2026-01-01":     "https://github.blog/changelog/2026-01-01",
		"https://github.com/advisories/GHSA-abcd-1234": "https://github.com/advisories/GHSA-abcd-1234",
		"https://github.com/anthropics/claude-code":    "https://github.com/anthropics/claude-code",
		"case github.Foo:bar":                          "case github.Foo:bar",
		"the ratio a/b and src/main":                   "the ratio a/b and src/main",
	} {
		if got := string(id.apply([]byte(in), map[string]int{})); got != want {
			t.Errorf("%q\n got %q\nwant %q", in, got, want)
		}
	}
}

// Credentials before the host: the user is an owner too. (The password is the secret rules'; here
// the email rule also hides what follows the colon.)
func TestForges_CredentialsBeforeTheHost(t *testing.T) {
	id := identityFor(t, nil, IdentityConfig{HostSuffixes: []string{}})
	got := string(id.apply([]byte("https://alice:tok@github.com/acme/x"), map[string]int{}))
	if strings.Contains(got, "alice") || strings.Contains(got, "acme") || !strings.HasPrefix(got, "https://[REDACTED:owner]:") {
		t.Errorf("got %q", got)
	}
}

// From the re-check of 68fc9e5d: the API under /api/v3, gh api paths, any github./gitlab./ghe.
// host, an owner made of digits after an scp colon, raw.github.<host>, Windows module paths,
// GH_REPO and more gh forms, nameWithOwner and an escaped slash in full_name, GitLab subgroups,
// double percent-encoding; and gh's -R is not cp's -r.
func TestForges_RecheckProbes(t *testing.T) {
	id := identityFor(t, nil, IdentityConfig{HostSuffixes: []string{}})
	for in, want := range map[string]string{
		"https://github.acme.example/api/v3/repos/alice/x/pulls": "https://github.acme.example/api/v3/repos/[REDACTED:owner]/[REDACTED:repo]/pulls",
		"https://github.acme.example/api/v3/orgs/acmeorg":        "https://github.acme.example/api/v3/orgs/[REDACTED:owner]",
		"gh api repos/alice/x/pulls":                             "gh api repos/[REDACTED:owner]/[REDACTED:repo]/pulls",
		"gh api /repos/alice/x/issues":                           "gh api /repos/[REDACTED:owner]/[REDACTED:repo]/issues",
		"gh api users/alice":                                     "gh api users/[REDACTED:owner]",
		"https://github.acme-corp.com/alice/x":                   "https://github.acme-corp.com/[REDACTED:owner]/[REDACTED:repo]",
		"git@github.com:1password/x.git":                         "git@github.com:[REDACTED:owner]/[REDACTED:repo].git",
		"https://raw.github.acme.example/alice/x/main/a.go":      "https://raw.github.acme.example/[REDACTED:owner]/[REDACTED:repo]/main/a.go",
		`C:\go\pkg\mod\github.com\alice\x@v1.2.0\a.go`:           `C:\go\pkg\mod\github.com\[REDACTED:owner]\[REDACTED:repo]@v1.2.0\a.go`,
		`{"p":"C:\\go\\pkg\\mod\\github.com\\alice\\x@v1"}`:      `{"p":"C:\\go\\pkg\\mod\\github.com\\[REDACTED:owner]\\[REDACTED:repo]@v1"}`,
		"GH_REPO=alice/x gh pr list":                             "GH_REPO=[REDACTED:owner]/[REDACTED:repo] gh pr list",
		"gh repo create alice/x --private":                       "gh repo create [REDACTED:owner]/[REDACTED:repo] --private",
		"gh repo list alice --limit 5":                           "gh repo list [REDACTED:owner] --limit 5",
		`{"nameWithOwner":"alice/x"}`:                            `{"nameWithOwner":"[REDACTED:owner]/[REDACTED:repo]"}`,
		`{"full_name":"alice\/x"}`:                               `{"full_name":"[REDACTED:owner]\/[REDACTED:repo]"}`,
		"https://gitlab.com/grp/subgrp/proj/-/merge_requests/3":  "https://gitlab.com/[REDACTED:owner]/[REDACTED:repo]/[REDACTED:repo]/-/merge_requests/3",
		"u=https%253A%252F%252Fgithub.com%252Falice%252Fx":       "u=https%253A%252F%252Fgithub.com%252F[REDACTED:owner]%252F[REDACTED:repo]",
		"gh pr checkout 5 then cp -r foo/bar":                    "gh pr checkout 5 then cp -r foo/bar",
		"case github.Foo:bar":                                    "case github.Foo:bar",
	} {
		if got := string(id.apply([]byte(in), map[string]int{})); got != want {
			t.Errorf("%q\n got %q\nwant %q", in, got, want)
		}
	}
}

// From the final re-check of 3d30b627: Windows module paths whose segments start with an escape's
// letter, gh flags with values, a remote with no user on a forge, and hosts kept.
func TestForges_FinalProbes(t *testing.T) {
	id := identityFor(t, nil, IdentityConfig{HostSuffixes: []string{}})
	for in, want := range map[string]string{
		`C:\go\pkg\mod\github.com\bob\secretproj@v1.0.0\a.go`:               `C:\go\pkg\mod\github.com\[REDACTED:owner]\[REDACTED:repo]@v1.0.0\a.go`,
		`C:\go\pkg\mod\github.com\alice\tools@v1\x.go`:                      `C:\go\pkg\mod\github.com\[REDACTED:owner]\[REDACTED:repo]@v1\x.go`,
		`{"p":"C:\\mod\\github.com\\nick\\secretproj@v1"}`:                  `{"p":"C:\\mod\\github.com\\[REDACTED:owner]\\[REDACTED:repo]@v1"}`,
		"gh api -X GET users/alice":                                         "gh api -X GET users/[REDACTED:owner]",
		"gh api -H 'Accept: x' repos/alice/x/pulls":                         "gh api -H 'Accept: x' repos/[REDACTED:owner]/[REDACTED:repo]/pulls",
		"git clone github.com:alice/x":                                      "git clone github.com:[REDACTED:owner]/[REDACTED:repo]",
		"https://github.community/t/topic/123":                              "https://github.community/t/topic/123",
		"https://github.githubassets.com/assets/a.js":                       "https://github.githubassets.com/assets/a.js",
		`{"t":"see github.com\nThe next line"}`:                             `{"t":"see github.com\nThe next line"}`,
		`{"t":"see github.com\tThe x\rX\bY\fZ"}`:                            `{"t":"see github.com\tThe x\rX\bY\fZ"}`,
		`{"t":"C:\\tmp\ngithub.com/alice/x"}`:                               `{"t":"C:\\tmp\ngithub.com/[REDACTED:owner]/[REDACTED:repo]"}`,
		`{"t":"line1\nline2"}`:                                              `{"t":"line1\nline2"}`,
		`C:\new\file`:                                                       `C:\new\file`,
		`{"q":"say \"github.com\\bob\\x\""}`:                                `{"q":"say \"github.com\\[REDACTED:owner]\\[REDACTED:repo]\""}`,
		"gh api -H 'Accept: application/json' -X POST repos/alice/x/issues": "gh api -H 'Accept: application/json' -X POST repos/[REDACTED:owner]/[REDACTED:repo]/issues",
		"case github.Foo:bar":                                               "case github.Foo:bar",
	} {
		got := string(id.apply([]byte(in), map[string]int{}))
		if got != want {
			t.Errorf("%q\n got %q\nwant %q", in, got, want)
		}
	}
	// A term after a word that only ends in host- or user- counts, and so does one after host-
	// that is no pseudonym (those end in 8 hex digits); a pseudonym's digits stay.
	m := newTermMatcher([]string{"falcon", "deadbeef"}, func(string) {})
	for in, want := range map[string]string{
		"ghost-falcon and superuser-falcon": "ghost-[REDACTED:term] and superuser-[REDACTED:term]",
		"host-falcon":                       "host-[REDACTED:term]",
		"host-deadbeef and user-deadbeef":   "host-deadbeef and user-deadbeef",
		"see deadbeef":                      "see [REDACTED:term]",
	} {
		if got := m.replace(in, map[string]int{}); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
}

// From the review of 994740998: owners with "." and "_" (GitLab, Bitbucket, a GitHub Enterprise
// Managed User) in URLs, remotes and shorthands; a GitLab shorthand's groups; a repo that starts
// with "."; two Pages hosts in a row; a login state in raw text; git@ kept only on a forge; and
// GitLab namespaces deeper than 8.
func TestForges_OwnerAlphabetProbes(t *testing.T) {
	id := identityFor(t, nil, IdentityConfig{HostSuffixes: []string{}})
	for in, want := range map[string]string{
		"https://gitlab.com/bob.smith/secret_proj":                               "https://gitlab.com/[REDACTED:owner]/[REDACTED:repo]",
		"git@gitlab.com:bob.smith/secret_proj.git":                               "git@gitlab.com:[REDACTED:owner]/[REDACTED:repo].git",
		"https://gitlab.com/acme.corp/team.alpha/secret_proj/-/merge_requests/3": "https://gitlab.com/[REDACTED:owner]/[REDACTED:repo]/[REDACTED:repo]/-/merge_requests/3",
		"https://bitbucket.org/bob_smith/proj":                                   "https://bitbucket.org/[REDACTED:owner]/[REDACTED:repo]",
		"https://github.com/bob-smith_acme/proj":                                 "https://github.com/[REDACTED:owner]/[REDACTED:repo]",
		"https://github.com/anthropics_team/proj":                                "https://github.com/[REDACTED:owner]/[REDACTED:repo]",
		"github.com/bob.keys and github.com/bob.gpg":                             "github.com/[REDACTED:owner].keys and github.com/[REDACTED:owner].gpg",
		`"dep": "gitlab:bob.smith/proj"`:                                         `"dep": "gitlab:[REDACTED:owner]/[REDACTED:repo]"`,
		`"dep": "bitbucket:bob_smith/proj"`:                                      `"dep": "bitbucket:[REDACTED:owner]/[REDACTED:repo]"`,
		`"dep": "gitlab:grp/subgrp/proj"`:                                        `"dep": "gitlab:[REDACTED:owner]/[REDACTED:repo]/[REDACTED:repo]"`,
		"gh repo clone bob-smith_acme/proj":                                      "gh repo clone [REDACTED:owner]/[REDACTED:repo]",
		"gh repo clone alice/.github":                                            "gh repo clone [REDACTED:owner]/[REDACTED:repo]",
		`{"full_name":"alice/.github"}`:                                          `{"full_name":"[REDACTED:owner]/[REDACTED:repo]"}`,
		`{"full_name":"bob_smith/proj"}`:                                         `{"full_name":"[REDACTED:owner]/[REDACTED:repo]"}`,
		"alice.github.io bob.github.io":                                          "[REDACTED:owner].github.io [REDACTED:owner].github.io",
		"Result:\n{\"login\":\"success\"} and {\"login\":\"alice\"}":             "Result:\n{\"login\":\"success\"} and {\"login\":\"[REDACTED:owner]\"}",
		"git@private-mail.org and git+alice@private-mail.org":                    "[REDACTED:email] and [REDACTED:email]",
		"git@github.com:alice/x.git":                                             "git@github.com:[REDACTED:owner]/[REDACTED:repo].git",
		// A raw gist (from the review of b5b52e9f0).
		"curl -fsSL https://gist.githubusercontent.com/alice/abc123/raw/x.sh": "curl -fsSL https://gist.githubusercontent.com/[REDACTED:owner]/[REDACTED:repo]/raw/x.sh",
	} {
		if got := string(id.apply([]byte(in), map[string]int{})); got != want {
			t.Errorf("%q\n got %q\nwant %q", in, got, want)
		}
	}
	// A JSON field's rule (applyBody): a GitLab namespace 8 groups deep.
	in := `{"path_with_namespace":"g1/g2/g3/g4/g5/g6/g7/g8/proj"}`
	want := `{"path_with_namespace":"` + strings.Repeat("[REDACTED:owner]/", 8) + `[REDACTED:repo]"}`
	if got := string(id.applyBody([]byte(in), map[string]int{})); got != want {
		t.Errorf("%q\n got %q\nwant %q", in, got, want)
	}
	// A term inside a longer one that fails its boundaries still goes: at the same start, or
	// inside the span.
	m := newTermMatcher([]string{"acme corp", "acme", "Blue Heron", "Heron"}, func(string) {})
	for in, want := range map[string]string{
		"acme corporate": "[REDACTED:term] corporate",
		"skyblue heron":  "skyblue [REDACTED:term]",
		"acme corp ok":   "[REDACTED:term] ok",
	} {
		if got := m.replace(in, map[string]int{}); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
}

// From the light check of 3cdb3c47: JSON in JSON, the form a streamed or written tool input takes.
// At the second level "\\n" and "\\t" are escapes, not a path's separators: the host after them is
// a forge host, and its owner and repo go. The identity rules run on decoded values (applyBody).
func TestForges_JSONInJSON(t *testing.T) {
	id := identityFor(t, nil, IdentityConfig{HostSuffixes: []string{}})
	gone := func(t *testing.T, how, in, out string) {
		t.Helper()
		if strings.Contains(out, "alice") || strings.Contains(out, "secretproj") || !strings.Contains(out, "[REDACTED:owner]") {
			t.Errorf("%s: %q\n-> %q", how, in, out)
		}
	}
	for _, in := range []string{
		`{"partial_json":"{\"content\":\"require (\\n\\tgithub.com/alice/secretproj v1.0.0\\n)\"}"}`,
		`{"command":"go get x\\ngithub.com/alice/secretproj"}`,
		`{"t":"a\\\\n\\\\tgithub.com/alice/secretproj"}`, // a third level
	} {
		out := string(id.applyBody([]byte(in), map[string]int{}))
		gone(t, "applyBody", in, out)
		if !json.Valid([]byte(out)) || !strings.Contains(out, "require (") && strings.Contains(in, "require (") {
			t.Errorf("not kept: %q", out)
		}
		gone(t, "apply", in, string(id.apply([]byte(in), map[string]int{}))) // the raw fallback too
	}
	// A stream: the tool input whole in one delta, and cut so that it is no JSON of its own.
	sse := "event: content_block_delta\r\n" +
		`data: {"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"{\"content\":\"require (\\n\\tgithub.com/alice/secretproj v1\"}"}}` + "\r\n\r\n" +
		`data: {"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"\"require (\\n\\tgithub.com/alice/secretproj"}}` + "\n\n"
	out := string(id.applyBody([]byte(sse), map[string]int{}))
	gone(t, "sse", sse, out)
	if strings.Count(out, "[REDACTED:owner]") != 2 || strings.Count(out, "\r\n") != 3 || !strings.HasPrefix(out, "event: content_block_delta\r\ndata: {") {
		t.Errorf("sse framing or count: %q", out)
	}
	// A decoded value's quotes are the text's own: the path after one is still a path.
	if out := string(id.applyBody([]byte(`{"q":"say \"C:\\go\\github.com\\bob\\secretproj\" now"}`), map[string]int{})); strings.Contains(out, "bob") || strings.Contains(out, "secretproj") {
		t.Errorf("odd quote in a value: %q", out)
	}
	// Kept: a newline before a host that is no forge, and no host at all.
	for _, in := range []string{`{"t":"x\\ndocs.github.com/en"}`, `{"t":"line1\\nline2"}`} {
		if out := string(id.applyBody([]byte(in), map[string]int{})); out != in {
			t.Errorf("%q changed: %q", in, out)
		}
	}
}

// From the light check of f017f01f: keys name paths and modules too (~/.claude.json keys its
// projects by path, a lock file its packages by module path), so they go through the rules,
// stay unique, and leave the key rules reading the key as written.
func TestIdentity_JSONKeys(t *testing.T) {
	id := identityFor(t, map[string]string{termsFile: "zephyr\n"}, IdentityConfig{Users: []string{"bobsmith"}, Names: []string{"Dana", "Levi"}, Hosts: []string{"x"}, HostSuffixes: []string{"example.com"}})
	in := `{"projects":{"C:\\Users\\bobsmith\\src\\zephyr":{}},"github.com/alice/secretproj":"v1","Dana Levi":1,"build.lab.example.com":2,"full_name":"alice/x"}`
	out := string(id.applyBody([]byte(in), map[string]int{}))
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil || len(got) != 5 {
		t.Fatalf("not valid, or keys lost: %v %s", err, out)
	}
	for _, gone := range []string{"bobsmith", "zephyr", "alice", "secretproj", "Dana", "Levi", "build.lab"} {
		if strings.Contains(out, gone) {
			t.Errorf("%q kept: %s", gone, out)
		}
	}
	if got["full_name"] != "[REDACTED:owner]/[REDACTED:repo]" || got["projects"] == nil {
		t.Errorf("key rules or plain keys: %s", out)
	}
	// Two paths with one pseudonym stay two keys.
	out = string(id.applyBody([]byte(`{"C:\\Users\\bobsmith\\a":1,"C:\\Users\\BOBSMITH\\a":2}`), map[string]int{}))
	var two map[string]any
	if err := json.Unmarshal([]byte(out), &two); err != nil || len(two) != 2 || strings.Contains(strings.ToLower(out), "bobsmith") {
		t.Errorf("collision: %v %s", err, out)
	}
}

// The JSON layer reads an array of strings as one command line and a {"name":..,"value":..}
// pair together, for the secret rules. The identity rules still see each element and each value
// on its own: an argv and a Kubernetes env entry with a home path and a GitHub owner.
func TestIdentity_ArgvAndNameValuePairs(t *testing.T) {
	id := identityFor(t, nil, IdentityConfig{Users: []string{"bobsmith"}, HostSuffixes: []string{}})
	for _, in := range []string{
		`{"command":["git","clone","https://github.com/alice/secretproj","/home/bobsmith/src/x"]}`,
		`{"args":["--config","C:\\Users\\bobsmith\\.kube\\config","--repo","github.com/alice/secretproj"]}`,
		`{"env":[{"name":"HOME","value":"/home/bobsmith"},{"name":"REPO","value":"github.com/alice/secretproj"}]}`,
		`{"env":[{"name":"DB_PASSWORD","value":"/home/bobsmith/.pw"}]}`,
		// gh's forms need the whole command line (from the hostile review of 94b575bb).
		`{"command":["gh","repo","clone","alice/secretproj"]}`,
		`{"command":["gh","api","repos/alice/secretproj/pulls"]}`,
		`{"command":["gh","pr","list","-R","alice/secretproj"]}`,
		// With a blank or an empty element beside it (from the re-check).
		`{"command":["gh","pr","create","-R","alice/secretproj","--title","Fix the bug","--body",""]}`,
	} {
		out := string(id.applyBody([]byte(in), map[string]int{}))
		if !json.Valid([]byte(out)) {
			t.Errorf("not valid: %s", out)
		}
		for _, gone := range []string{"bobsmith", "alice", "secretproj"} {
			if strings.Contains(out, gone) {
				t.Errorf("%q kept:\n%s\n-> %s", gone, in, out)
			}
		}
	}
}

// A value the stream cut across deltas is seen whole: a streamed tool call's URL, an email cut
// mid-word, a home path (from the hostile review). The stream's lines and framing stay.
func TestIdentity_ValuesSplitAcrossDeltas(t *testing.T) {
	id := identityFor(t, nil, IdentityConfig{Users: []string{"bobsmith"}, HostSuffixes: []string{}})
	tool := func(s string) string {
		b, _ := json.Marshal(s)
		return `data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":` + string(b) + "}}\n\n"
	}
	text := func(s string) string {
		b, _ := json.Marshal(s)
		return `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":` + string(b) + "}}\n\n"
	}
	for _, in := range []string{
		tool(`{"command":"git clone https://github.com/`) + tool(`alice/secretproj"}`),
		text("Mail ali") + text("ce@corp-mail.org today"),
		text(`see C:\Users\bo`) + text(`bsmith\x and /home/bob`) + text("smith/y"),
		text("gh repo clone ali") + text("ce/secretproj"),
		// JSON fields of a tool call's arguments, cut across deltas (from the review of 994740998).
		tool(`{"username":"ali`) + tool(`ce.smith","path_with_namespace":"alice.smith/team/secretproj"}`),
		// Two values far apart in one block (from the re-check).
		text("Mail ali") + text("ce@corp-mail.org. "+strings.Repeat("more prose ", 140)) + text("see /home/bo") + text("bsmith/y"),
	} {
		out := string(id.applyBody([]byte(in), map[string]int{}))
		for _, gone := range []string{"alice", "secretproj", "bobsmith", "smith", "ali", "ce@corp"} {
			if strings.Contains(out, gone) {
				t.Errorf("%q kept:\n%s\n-> %s", gone, in, out)
			}
		}
		if strings.Count(out, "\n\n") != strings.Count(in, "\n\n") {
			t.Errorf("framing changed:\n%s", out)
		}
		for _, l := range strings.Split(strings.TrimSpace(out), "\n\n") {
			if !json.Valid([]byte(strings.TrimPrefix(l, "data: "))) {
				t.Errorf("invalid line %q", l)
			}
		}
	}
}

// GitLab's API fields name owners and projects too, and "login" or "username" holding a state is
// no account (from the hostile review).
func TestIdentity_GitLabFieldsAndLoginStates(t *testing.T) {
	id := identityFor(t, nil, IdentityConfig{HostSuffixes: []string{}})
	for _, in := range []string{
		`{"path_with_namespace":"alice/team/secretproj","username":"alice"}`,
		`{"path_with_namespace":"alice.smith/secret_proj.js","username":"alice.smith"}`,
	} {
		out := string(id.applyBody([]byte(in), map[string]int{}))
		if strings.Contains(out, "alice") || strings.Contains(out, "secret") || !json.Valid([]byte(out)) {
			t.Errorf("%s\n-> %s", in, out)
		}
	}
	for _, in := range []string{`{"type":"login","login":"success"}`, `{"username":"required"}`, `{"full_path":"src/cmd/agent"}`} {
		if out := string(id.applyBody([]byte(in), map[string]int{})); out != in {
			t.Errorf("%s changed: %s", in, out)
		}
	}
}

// The probes that are JSON give the same values through applyBody (decoded, then encoded again)
// as through apply.
func TestForges_ProbesThroughApplyBody(t *testing.T) {
	id := identityFor(t, nil, IdentityConfig{HostSuffixes: []string{}})
	for in, want := range map[string]string{
		`{"u":"https:\\\/\\\/github.com\\\/alice\\\/x"}`:    `{"u":"https:\\\/\\\/github.com\\\/[REDACTED:owner]\\\/[REDACTED:repo]"}`,
		`{"full_name":"alice/x","owner":{"login":"alice"}}`: `{"full_name":"[REDACTED:owner]/[REDACTED:repo]","owner":{"login":"[REDACTED:owner]"}}`,
		`{"nameWithOwner":"alice/x"}`:                       `{"nameWithOwner":"[REDACTED:owner]/[REDACTED:repo]"}`,
		`{"full_name":"alice\/x"}`:                          `{"full_name":"[REDACTED:owner]/[REDACTED:repo]"}`,
		`{"full_name":"anthropics/claude-code"}`:            `{"full_name":"anthropics/claude-code"}`,
		`{"p":"C:\\go\\pkg\\mod\\github.com\\alice\\x@v1"}`: `{"p":"C:\\go\\pkg\\mod\\github.com\\[REDACTED:owner]\\[REDACTED:repo]@v1"}`,
		`{"p":"C:\\mod\\github.com\\nick\\secretproj@v1"}`:  `{"p":"C:\\mod\\github.com\\[REDACTED:owner]\\[REDACTED:repo]@v1"}`,
		`{"t":"see github.com\nThe next line"}`:             `{"t":"see github.com\nThe next line"}`,
		`{"t":"see github.com\tThe x\rX\bY\fZ"}`:            `{"t":"see github.com\tThe x\rX\bY\fZ"}`,
		`{"t":"C:\\tmp\ngithub.com/alice/x"}`:               `{"t":"C:\\tmp\ngithub.com/[REDACTED:owner]/[REDACTED:repo]"}`,
		`{"q":"say \"github.com\\bob\\x\""}`:                `{"q":"say \"github.com\\[REDACTED:owner]\\[REDACTED:repo]\""}`,
		`"dep: github:alice/x"`:                             `"dep: github:[REDACTED:owner]/[REDACTED:repo]"`,
	} {
		var got, exp any
		out := id.applyBody([]byte(in), map[string]int{})
		if json.Unmarshal(out, &got) != nil || json.Unmarshal([]byte(want), &exp) != nil || !reflect.DeepEqual(got, exp) {
			t.Errorf("%q\n got %s\nwant %s", in, out, want)
		}
	}
}

// A hostile run of near-URLs costs work in proportion to its length: 4x the input takes well
// under 16x the work (a quadratic would). The work is the thread's CPU work (workGrowth), so a
// loaded machine's waits do not count.
func TestForges_LinearOnNearURLs(t *testing.T) {
	id := identityFor(t, nil, IdentityConfig{HostSuffixes: []string{}})
	small := []byte(strings.Repeat("github.com:1", 16<<10/12))
	large := []byte(strings.Repeat("github.com:1", 64<<10/12))
	ws, wl, ratio := workGrowth(func() { id.apply(small, map[string]int{}) }, func() { id.apply(large, map[string]int{}) }, len(small), len(large), 4)
	t.Logf("work %d at %d bytes, %d at %d (x%.1f for 4 times the input; raw x%.1f)", ws, len(small), wl, len(large), ratio, float64(wl)/float64(max(ws, 1)))
	if ratio > 12 {
		t.Errorf("4x the input took x%.1f the work (%d against %d): not linear", ratio, wl, ws)
	}
}

// A version pin after a repo is no email.
func TestForges_VersionPinIsNoEmail(t *testing.T) {
	id := identityFor(t, nil, IdentityConfig{HostSuffixes: []string{}})
	got := string(id.apply([]byte("pip install git+https://github.com/alice/r.git@v1.2"), map[string]int{}))
	if want := "pip install git+https://github.com/[REDACTED:owner]/[REDACTED:repo].git@v1.2"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// Terms: words joined any way, camelCase and digit boundaries, literal lines, and warnings for the
// terms left out.
func TestTerms_ReviewProbes(t *testing.T) {
	var warned []string
	m := newTermMatcher([]string{"Project Falcon", "Zephyr", "C#core", "admin", "owner", "ab"}, func(s string) { warned = append(warned, s) })
	for in, want := range map[string]string{
		"project falcon, Project-Falcon, project_falcon, ProjectFalcon": "[REDACTED:term], [REDACTED:term], [REDACTED:term], [REDACTED:term]",
		"ZephyrService, myZephyr and Zephyr2":                           "[REDACTED:term]Service, my[REDACTED:term] and [REDACTED:term]2",
		"zephyrs stay":                                                  "zephyrs stay",
		"the C#core module":                                             "the [REDACTED:term] module",
	} {
		if got := m.replace(in, map[string]int{}); got != want {
			t.Errorf("%q\n got %q\nwant %q", in, got, want)
		}
	}
	for _, in := range []string{"abc1234def", "host-abc12345", "smART"} {
		mm := newTermMatcher([]string{"abc", "art"}, func(string) {})
		if got := mm.replace(in, map[string]int{}); got != in {
			t.Errorf("%q over-matched: %q", in, got)
		}
	}
	if len(warned) != 3 || !strings.Contains(strings.Join(warned, "|"), "admin") || !strings.Contains(strings.Join(warned, "|"), "owner") {
		t.Errorf("warnings = %q, want admin, owner and ab", warned)
	}
	// "#" starts a comment only at a line's start.
	id := identityFor(t, map[string]string{termsFile: "# a comment\nC#core\n"}, IdentityConfig{})
	if got := string(id.apply([]byte("the C#core module"), map[string]int{})); got != "the [REDACTED:term] module" {
		t.Errorf("a literal line: %q", got)
	}
}
