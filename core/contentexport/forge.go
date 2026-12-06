package contentexport

import (
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// OWNER AND REPO ON CODE FORGES (#1921 A2), ported from claude-record's redactor: a repository's
// owner and name say whose work it is, so they become [REDACTED:owner] and [REDACTED:repo]. The
// rest of the URL (/pull/12, /blob/main/x.go) stays, so a reader still sees what kind of link it
// was.
//
// WHERE:
//   - URLs and git remotes on a forge host: https://github.com/<owner>/<repo>,
//     git@github.com:<owner>/<repo>.git, ssh://git@host:22/<owner>/<repo>, with a port (only
//     before a "/": in git@host:1password/x the digits are the owner's), a trailing dot on the
//     host, credentials before it (their user is the owner too), and the separators written as
//     "\/" (raw JSON, at any depth), "%2F" or "%252F" (a URL inside a query), or "\" (a Windows
//     path: ...\mod\github.com\<owner>\<repo>@v1, raw or JSON-escaped);
//   - pages that name an owner: /orgs/<owner>, /sponsors/<owner>, /users/<owner>, and the API's
//     /repos/<owner>/<repo>, also under a GitHub Enterprise host's /api/v3/;
//   - GitLab's subgroups: every segment up to "/-/" (gitlab.com/<group>/<subgroup>/<project>);
//   - an owner's GitHub Pages site, <owner>.github.io;
//   - owner/repo where no URL is written, in the forms that mean it: gh repo clone|view|create|...
//     <owner>/<repo>, gh repo list <owner>, gh ... -R|--repo <owner>/<repo>, gh api
//     repos/<owner>/<repo> (orgs/, users/), GH_REPO=<owner>/<repo>, the npm shorthand
//     "github:<owner>/<repo>" (gitlab:, bitbucket:), and the API's JSON fields "full_name",
//     "nameWithOwner" and "login".
//
// FORGE HOSTS are github.com (www., api., raw.githubusercontent.com, gist., gist.githubusercontent.com, codeload.), gitlab.com
// and bitbucket.org; any host whose first label (after raw., api., gist., www. or codeload.) is
// github, gitlab or ghe (github.ibm.com, github.acme-corp.com, raw.github.corp.example); and the
// hosts of a forges list, ~/.cortex/redact-forges.txt (ghe by another name). Not forges: docs.github.com, cli.github.com, github.blog, <owner>.github.io (its owner is
// the subdomain, above).
//
// KEPT: github.com's own pages (/settings, /marketplace, /advisories/GHSA-... — an advisory id
// matters to an eval), and an agent vendor's repositories (anthropics/...).
//
// LINEAR: every repetition in these patterns is bounded, so a hostile run of near-URLs
// ("github.com:1" repeated) costs time in proportion to its length.
//
// The rules run on each JSON string value decoded (identity.applyBody), so JSON in JSON is read
// as text, not guessed at through its escapes.
//
// OWNERS may hold "." and "_" besides GitHub's letters, digits and "-": GitLab's bob.smith,
// Bitbucket's bob_smith, a GitHub Enterprise Managed User's bob_acme.
//
// KNOWN LIMIT: raw text that is not JSON, with an odd number of double quotes before a Windows
// path, keeps that path's owner and repo (identity.applyBody).

// forgesFile is the forges list's name in the Cortex directory.
const forgesFile = "redact-forges.txt"

// loadForges reads the forges list from dir, as bare host names.
func loadForges(dir string) ([]string, error) {
	entries, err := listed(filepath.Join(dir, forgesFile))
	var hosts []string
	for _, e := range entries {
		if h := hostEntry(e); strings.Contains(h, ".") {
			hosts = append(hosts, h)
		}
	}
	return hosts, err
}

// knownForges are the public forge hosts.
var knownForges = map[string]bool{
	"github.com": true, "www.github.com": true, "api.github.com": true, "raw.githubusercontent.com": true,
	"gist.github.com": true, "codeload.github.com": true, "gist.githubusercontent.com": true,
	"gitlab.com": true, "www.gitlab.com": true, "bitbucket.org": true, "www.bitbucket.org": true, "api.bitbucket.org": true,
}

// githubCom are github.com's own hosts: the ones its own pages (keptGitHubPages) are kept on.
var githubCom = map[string]bool{"github.com": true, "www.github.com": true}

// forges decides which hosts carry owner/repo.
type forges struct {
	listed map[string]bool // the forges list's hosts
}

// forgePrefixes come before a forge's first label on its service hosts.
var forgePrefixes = []string{"raw.", "api.", "gist.", "www.", "codeload."}

func (f *forges) is(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(host), ".")
	if h == "github.io" || strings.HasSuffix(h, ".github.io") || h == "github.blog" || h == "github.community" ||
		h == "github.githubassets.com" || strings.HasSuffix(h, ".githubassets.com") {
		return false
	}
	if knownForges[h] || f.listed[h] {
		return true
	}
	base := h
	for _, p := range forgePrefixes {
		if strings.HasPrefix(base, p) {
			base = base[len(p):]
			break
		}
	}
	first, rest, ok := strings.Cut(base, ".")
	return ok && rest != "" && (first == "github" || first == "gitlab" || first == "ghe")
}

// isGitLab reports a GitLab host: its path's subgroups are the project's.
func isGitLab(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(host), ".")
	return h == "gitlab.com" || h == "www.gitlab.com" || strings.HasPrefix(h, "gitlab.")
}

// keptGitHubPages are github.com's own pages: a first path segment that is no owner.
var keptGitHubPages = map[string]bool{
	"settings": true, "marketplace": true, "features": true, "apps": true, "login": true, "logout": true,
	"join": true, "signup": true, "about": true, "pricing": true, "topics": true, "explore": true,
	"trending": true, "collections": true, "notifications": true, "pulls": true, "issues": true,
	"search": true, "enterprise": true, "codespaces": true, "copilot": true, "security": true, "site": true,
	"contact": true, "customer-stories": true, "readme": true, "events": true, "blog": true, "account": true,
	"dashboard": true, "new": true, "advisories": true, "sessions": true, "watching": true, "stars": true,
}

// ownerPages name an owner in the segment after them: /orgs/<owner>, /sponsors/<owner>, /users/<owner>.
var ownerPages = map[string]bool{"orgs": true, "sponsors": true, "users": true}

// keptRepoOwners are owners whose repositories an agent's own prompts name: its vendor's.
var keptRepoOwners = map[string]bool{"anthropics": true}

// forgeURLRe finds a host and the path after it, in the decoded copy (decodeForURLs): an optional
// userinfo (group 1, its user), the host (group 2), the separator (group 3 a port and "/", group
// 4 "/", group 5 ":" of an scp-style remote), and the path (group 6). Every repetition is bounded.
var forgeURLRe = regexp.MustCompile(`(?i)(?:^|[^a-z0-9._~-])(?:([a-z0-9._~-]{1,64})(?::[^/@\s"']{0,256})?@)?` +
	`((?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.){1,8}[a-z]{2,24}\.?)` +
	`(?:(:\d{1,5}/)|(/)|(:))([a-z0-9][a-z0-9._/-]{0,400})?`)

// pagesOwnerRe is an owner's GitHub Pages site. Its end is checked after the match (pagesEnd), so
// the separator after it stays free to start the next one ("alice.github.io bob.github.io").
var pagesOwnerRe = regexp.MustCompile(`(?i)(?:^|[^a-z0-9.-])([a-z0-9][a-z0-9-]{0,38})\.github\.io`)

// pagesEnd reports whether a Pages host ending at s[e] ends there: "alice.github.iox" and
// "alice.github.io-x" are other hosts.
func pagesEnd(s string, e int) bool {
	return e == len(s) || !(isAlnum(s[e]) || s[e] == '-')
}

const (
	// ownerPat is any forge's owner (see OWNERS above); a match is trimmed by cleanOwner.
	ownerPat = `([A-Za-z0-9][A-Za-z0-9._-]{0,99})`
	// repoPat is a repo, which may start with "." (.github); a match is trimmed by cleanRepo.
	repoPat = `([A-Za-z0-9._-][A-Za-z0-9._-]{0,99})`
	// gitlabReposPat is a GitLab project with the groups above it (up to 20): group 2, split at "/".
	gitlabReposPat = `([A-Za-z0-9._-][A-Za-z0-9._/-]{0,999})`
	// ghFlags are gh's flags before the argument, each with its value if it takes one ("-X GET",
	// "-H 'Accept: x'" as one word): a value never holds "/", so the path is not taken for one.
	ghFlags = `(?:-[^\s]{1,40}(?:[ \t]+(?:'[^'\n]{0,120}'|"[^"\n]{0,120}"|[^\s/'"-][^\s/]{0,60}))?[ \t]+){0,8}`
)

// loginFieldRe is a "login" field in raw text: group 1 its value, kept when it is a state
// (loginWords), as the JSON walker keeps it.
var loginFieldRe = regexp.MustCompile(`\\{0,3}"login\\{0,3}"[ \t]*:[ \t]*\\{0,3}"` + ownerPat + `\\{0,3}"`)

// bareRepoRes are owner/repo written with no URL, in the forms that mean it: group 1 the owner,
// group 2 (where present) the repo, or a GitLab project with its groups ("a/b/c", one repo each).
// Flags are matched in their own case: gh's -R is not cp's -r.
var bareRepoRes = []*regexp.Regexp{
	regexp.MustCompile(`\bgh[ \t]+repo[ \t]+(?:clone|view|fork|create|delete|edit|sync|archive|unarchive|rename|set-default)[ \t]+` + ghFlags + ownerPat + `/` + repoPat),
	regexp.MustCompile(`\bgh[ \t]+repo[ \t]+list[ \t]+` + ghFlags + ownerPat + `(?:$|[^A-Za-z0-9._/-])`),
	regexp.MustCompile(`\bgh[ \t][^\n|;&]{0,300}?(?:-R|--repo)(?:[ \t]+|=)` + ownerPat + `/` + repoPat),
	regexp.MustCompile(`\bgh[ \t]+api[ \t]+` + ghFlags + `/?repos/` + ownerPat + `/` + repoPat),
	regexp.MustCompile(`\bgh[ \t]+api[ \t]+` + ghFlags + `/?(?:orgs|users)/` + ownerPat),
	regexp.MustCompile(`\bGH_REPO=["']?` + ownerPat + `/` + repoPat),
	regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:github|bitbucket):` + ownerPat + `/` + repoPat),
	regexp.MustCompile(`(?i)(?:^|[^a-z0-9])gitlab:` + ownerPat + `/` + gitlabReposPat),
	regexp.MustCompile(`\\{0,3}"(?:full_name|nameWithOwner)\\{0,3}"[ \t]*:[ \t]*\\{0,3}"` + ownerPat + `\\{0,3}/` + repoPat + `\\{0,3}"`),
	loginFieldRe,
}

// decodeForURLs is s with the spellings a URL hides its separators in made plain: "%2F", "%3A"
// and their double encodings "%252F" and "%253A"; "\/" at any depth of JSON escaping; and a
// Windows path's "\" (one or two, as JSON escapes it) before a letter or digit, by the rule in
// the loop below. at maps each byte of the result to its offset in s; one past the end is len(s)
// (forgeEdits). Each byte of the result stands for at least one byte of s, so at never outgrows
// len(s).
//
// quoted says whether s is raw bytes whose double quotes open and close JSON strings (a body
// that is not JSON, or a test's input). A string value the JSON walker has already decoded
// (identity.applyBody) is not: its quotes are the text's own ("say "github.com\bob\x""), and a
// backslash in it is a character, so it is read as raw text outside a string.
func (f *forges) decodeForURLs(s string, quoted bool) (string, []int) {
	var b strings.Builder
	at := make([]int, 0, len(s))
	put := func(i int, c byte) { at = append(at, i); b.WriteByte(c) }
	pct := func(i int) (byte, int) { // a percent-encoded "/" or ":" at i, once or twice encoded
		j := i
		if strings.HasPrefix(s[j:], "%25") {
			j += 3
		} else if s[j] == '%' {
			j++
		} else {
			return 0, 0
		}
		switch {
		case strings.HasPrefix(s[j:], "2F") || strings.HasPrefix(s[j:], "2f"):
			return '/', j + 2 - i
		case strings.HasPrefix(s[j:], "3A") || strings.HasPrefix(s[j:], "3a"):
			return ':', j + 2 - i
		}
		return 0, 0
	}
	// A Windows path's "\" is told from a JSON escape by where it stands, not by the letter after
	// it. Inside a double-quoted string (JSON, or a JSON line of a stream) a lone "\" with its
	// letter is ALWAYS an escape ("\n" is a newline, whatever follows), and only an even run
	// ("\\", "\\\\" in JSON-in-JSON), an escaped backslash, is a path's separator. Outside a
	// string, in raw text (C:\go\pkg\mod\github.com\bob\x), any "\" before a letter or digit is.
	//
	// At any depth and in either mode, a backslash run and an escape's letter (n, t, r, b, f)
	// directly before a forge host are an escape and a boundary, never part of the host: a
	// go.mod written through a tool ("require (\\n\\tgithub.com/alice/x" in JSON in JSON) has its
	// host after a newline and a tab, not "ngithub.com" or "tgithub.com", which no path holds.
	inString := false
	for i := 0; i < len(s); {
		if s[i] == '"' && quoted {
			inString = !inString // an escaped quote is consumed with its backslash run below
		}
		if s[i] == '%' {
			if c, n := pct(i); n > 0 {
				put(i, c)
				i += n
				continue
			}
		}
		if s[i] == '\\' {
			j := i
			for j < len(s) && s[j] == '\\' {
				j++
			}
			switch {
			case j < len(s) && s[j] == '/':
				put(i, '/')
				i = j + 1
				continue
			case j < len(s) && strings.IndexByte("nrtbf", s[j]) >= 0 && f.hostAt(s, j+1):
				for ; i < j; i++ {
					put(i, '\\')
				}
				put(j, ' ') // the escape's letter, read as a boundary
				i = j + 1
				continue
			case j < len(s) && isAlnum(s[j]) && (!inString || (j-i)%2 == 0):
				put(i, '/') // a Windows path's separator
				i = j
				continue
			}
			run := j - i
			for ; i < j; i++ {
				put(i, '\\')
			}
			switch {
			case j < len(s) && s[j] == '"' && run%2 == 1:
				put(j, '"') // an escaped quote: it neither opens nor closes a string
				i = j + 1
			case inString && run%2 == 1 && j < len(s) && strings.IndexByte("nrtbfu", s[j]) >= 0:
				// An escape's letter is the escape's, not the start of a word: the probe reads it
				// as a space, a boundary ("\ngithub.com" is a newline, then the host).
				put(j, ' ')
				i = j + 1
			}
			continue
		}
		put(i, s[i])
		i++
	}
	return b.String(), at
}

// hostAt reports whether a forge host starts at s[k]: the run of host characters there (at most
// 253, so a scan stops at the next backslash or after that many) is one.
func (f *forges) hostAt(s string, k int) bool {
	e := k
	for e < len(s) && e-k < 253 && (isAlnum(s[e]) || s[e] == '.' || s[e] == '-') {
		e++
	}
	return e > k && strings.Contains(s[k:e], ".") && f.is(s[k:e])
}

// forgeEdit is one span of s to replace with a marker.
type forgeEdit struct {
	start, end int
	marker     string
}

// ownerSuffixes are what GitHub serves an owner's keys and feed under (/alice.keys, /alice.gpg,
// /alice.atom), and a remote's ".git": not part of the owner.
var ownerSuffixes = []string{".keys", ".gpg", ".atom", ".git"}

// cleanOwner is the owner part of a segment, which may hold "." and "_" (bob.smith, bob_smith):
// the segment without an ownerSuffixes suffix and trailing dots ("alice.keys", "alice." give
// alice).
func cleanOwner(seg string) string {
	seg = strings.TrimRight(seg, ".")
	for _, suf := range ownerSuffixes {
		if len(seg) > len(suf) && strings.EqualFold(seg[len(seg)-len(suf):], suf) {
			seg = seg[:len(seg)-len(suf)]
			break
		}
	}
	return strings.TrimRight(seg, ".")
}

// cleanRepo is the repo part of a segment: without a version pin ("@v1.2"), a ".git" suffix and
// trailing dots.
func cleanRepo(seg string) string {
	if i := strings.IndexByte(seg, '@'); i >= 0 {
		seg = seg[:i]
	}
	seg = strings.TrimRight(seg, ".")
	if len(seg) > 4 && strings.EqualFold(seg[len(seg)-4:], ".git") {
		seg = seg[:len(seg)-4]
	}
	return strings.TrimRight(seg, ".")
}

var apiVersion = regexp.MustCompile(`(?i)^v[0-9]{1,2}$`)

// forgeEdits finds the owner and repo spans in s; quoted as for decodeForURLs.
func (f *forges) forgeEdits(s string, quoted bool) []forgeEdit {
	var edits []forgeEdit
	probe, at := f.decodeForURLs(s, quoted)
	span := func(ps, pe int, marker string) {
		if pe <= ps {
			return
		}
		end := len(s) // pe is one past the end of probe
		if pe < len(at) {
			end = at[pe]
		}
		edits = append(edits, forgeEdit{at[ps], end, marker})
	}
	for _, m := range forgeURLRe.FindAllStringSubmatchIndex(probe, -1) {
		host := probe[m[4]:m[5]]
		if !f.is(host) {
			continue
		}
		hasUser := m[2] >= 0
		if m[10] >= 0 && !hasUser {
			// "host:owner/repo" with no user is a remote through an ssh Host alias only on a
			// known or listed forge, and with an owner and a repo ("case github.Foo:bar" is none).
			hl := strings.TrimSuffix(strings.ToLower(host), ".")
			if !(knownForges[hl] || f.listed[hl]) || m[12] < 0 || !strings.Contains(probe[m[12]:m[13]], "/") {
				continue
			}
		}
		if hasUser {
			if user := probe[m[2]:m[3]]; !strings.EqualFold(user, "git") {
				span(m[2], m[3], "[REDACTED:owner]")
			}
		}
		if m[12] < 0 {
			continue
		}
		// The path's segments, with their offsets in probe.
		type seg struct {
			start int
			text  string
		}
		var segs []seg
		for off, p := m[12], probe[m[12]:m[13]]; p != ""; {
			k := strings.IndexByte(p, '/')
			if k < 0 {
				k = len(p)
			}
			if k > 0 {
				segs = append(segs, seg{off, p[:k]})
			}
			if k == len(p) {
				break
			}
			off, p = off+k+1, p[k+1:]
		}
		i := 0
		if len(segs) > 2 && strings.EqualFold(segs[0].text, "api") && apiVersion.MatchString(segs[1].text) {
			i = 2 // a GitHub Enterprise API: /api/v3/...
		}
		if i >= len(segs) {
			continue
		}
		hostL := strings.TrimSuffix(strings.ToLower(host), ".")
		first := strings.ToLower(segs[i].text)
		owner, repos := i, []int{i + 1}
		switch {
		case first == "repos":
			owner, repos = i+1, []int{i + 2}
		case ownerPages[first]:
			owner, repos = i+1, nil
		case keptGitHubPages[first] && githubCom[hostL]:
			continue
		case isGitLab(host):
			repos = nil
			for k := i + 1; k < len(segs) && segs[k].text != "-"; k++ {
				repos = append(repos, k)
			}
		}
		if owner >= len(segs) {
			continue
		}
		o := cleanOwner(segs[owner].text)
		if o == "" || keptRepoOwners[strings.ToLower(o)] {
			continue
		}
		span(segs[owner].start, segs[owner].start+len(o), "[REDACTED:owner]")
		for _, r := range repos {
			if r < len(segs) {
				if name := cleanRepo(segs[r].text); name != "" {
					span(segs[r].start, segs[r].start+len(name), "[REDACTED:repo]")
				}
			}
		}
	}
	for _, m := range pagesOwnerRe.FindAllStringSubmatchIndex(probe, -1) {
		if owner := probe[m[2]:m[3]]; pagesEnd(probe, m[1]) && !keptRepoOwners[strings.ToLower(owner)] {
			span(m[2], m[3], "[REDACTED:owner]")
		}
	}
	for _, re := range bareRepoRes {
		for _, m := range re.FindAllStringSubmatchIndex(s, -1) {
			owner := cleanOwner(s[m[2]:m[3]])
			if owner == "" || keptRepoOwners[strings.ToLower(owner)] || re == loginFieldRe && loginWords[strings.ToLower(owner)] {
				continue
			}
			edits = append(edits, forgeEdit{m[2], m[2] + len(owner), "[REDACTED:owner]"})
			if len(m) > 4 && m[4] >= 0 {
				// One repo, or a GitLab project's groups and project, each its own.
				for off, p := m[4], s[m[4]:m[5]]; ; {
					k := strings.IndexByte(p, '/')
					if k < 0 {
						k = len(p)
					}
					if repo := cleanRepo(p[:k]); repo != "" {
						edits = append(edits, forgeEdit{off, off + len(repo), "[REDACTED:repo]"})
					}
					if k == len(p) {
						break
					}
					off, p = off+k+1, p[k+1:]
				}
			}
		}
	}
	return edits
}

// replaceForges replaces the owner and repo spans in s, counting them.
func (f *forges) replaceForges(s string, quoted bool, counts map[string]int) string {
	edits := f.forgeEdits(s, quoted)
	if len(edits) == 0 {
		return s
	}
	sort.Slice(edits, func(i, j int) bool { return edits[i].start < edits[j].start })
	var b strings.Builder
	last := 0
	for _, e := range edits {
		if e.start < last || e.end <= e.start {
			continue // overlaps one already replaced
		}
		b.WriteString(s[last:e.start])
		b.WriteString(e.marker)
		last = e.end
		if e.marker == "[REDACTED:owner]" {
			counts["owner"]++
		} else {
			counts["repo"]++
		}
	}
	b.WriteString(s[last:])
	return b.String()
}
