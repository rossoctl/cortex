package contentexport

import (
	"bytes"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/rossoctl/cortex/core/redact/content"
)

// IDENTITY REDACTION, FIRST SLICE (#1921 A2): what names the person or the machine in the
// content, replaced in the export by default, after secret redaction:
//   - a user's name in a home path, any user: C:\Users\<name>\, /home/<name>/, /Users/<name>/, in
//     every spelling a body carries (one, two or four backslashes, "/", %5C and %2F);
//   - the local OS user's name and the machine's host name, read at export time, wherever they
//     appear: a name of 8 or more characters anywhere (it is that distinctive), a shorter one as a
//     whole word; Windows' short form of the user's folder ("DANALE~1") too;
//   - the words of the account's display name, where written capitalized as whole words: the
//     person named in prose ("Dana decides");
//   - email addresses, except an agent's own vendor and no-reply ones;
//   - host names under internal suffixes (IdentityConfig.HostSuffixes; IBM's by default).
//
// A name and a host become pseudonyms of the export run ("user-3f9a0c7e", "host-…"), so paths
// keep their shape and a reader can still tell two users or hosts apart within one export; an
// email becomes [REDACTED:email]. Each replacement is letters, digits and "-[]:" only, never a
// quote or a backslash, and a match that starts on a JSON escape's letter ("\nalice@…") keeps it:
// the body stays valid JSON, and an SSE stream keeps its framing.
//
// NOT YET: other people's names in prose unless they are listed (namelists.go); a host given as
// an IP address; the cwd's project names.

// IdentityConfig tunes identity redaction. The zero value reads the user and host from the
// environment and uses DefaultHostSuffixes.
type IdentityConfig struct {
	// Users and Hosts are the local names to replace; empty means read them from the environment.
	Users, Hosts []string
	// Names are the words of the person's display name, replaced where they appear capitalized as
	// whole words ("Dana asked"); empty means the account's display name.
	Names []string
	// HostSuffixes are the domains whose hosts are internal; nil means DefaultHostSuffixes. The
	// hosts list (namelists.go) adds to them.
	HostSuffixes []string
	// People are other people's names to replace, beside the names list's.
	People []string
	// Terms are extra terms to replace, beside the terms list's (terms.go).
	Terms []string
	// ListDir holds the names, hosts and terms lists (redact-names.txt, redact-hosts.txt,
	// redact-terms.txt); empty means ~/.cortex.
	ListDir string
}

// DefaultHostSuffixes are the internal domains replaced by default.
var DefaultHostSuffixes = []string{"ibm.com", "ibm.net", "ibmcloud.com"}

// keptEmailDomains and keptEmailLocals are the addresses an agent's own prompts carry:
// Claude's co-author line, a vendor's support address, git's no-reply addresses.
var (
	keptEmailDomains = []string{"anthropic.com", "openai.com", "users.noreply.github.com", "example.com", "example.org"}
	keptEmailLocals  = []string{"noreply", "no-reply", "do-not-reply", "donotreply"}
)

// remoteUser is a remote's user on a forge host (git@github.com:owner/repo), not a person: kept
// as "git" exactly, and only on a forge (forges.is), whose rule handles the owner after it.
const remoteUser = "git"

// wordNames are first names that are also common English words: as a lone word they are far
// more often the word ("Will this work?", "Mark the test as flaky", "Grace period"). KNOWN LIMIT:
// a name not listed here that is also a word is still replaced wherever it stands capitalized.
var wordNames = map[string]bool{"will": true, "mark": true, "bill": true, "grace": true, "rose": true,
	"frank": true, "jack": true, "hope": true, "faith": true, "joy": true, "dawn": true, "june": true,
	"april": true, "summer": true, "penny": true, "ruby": true, "amber": true, "iris": true, "lily": true,
	"sandy": true, "chase": true, "grant": true, "hunter": true, "miles": true, "reed": true, "lane": true,
	"page": true, "drew": true, "gene": true, "rich": true, "ray": true, "dash": true, "chip": true,
	"wade": true, "victor": true, "pierce": true, "rob": true, "sue": true, "max": true, "guy": true,
	"pat": true, "art": true, "bob": true, "dean": true, "heath": true, "glen": true, "carol": true,
	"august": true, "rusty": true, "cliff": true, "cash": true, "sky": true, "may": true, "olive": true,
	"crystal": true, "sterling": true, "forest": true, "stone": true, "brook": true, "eve": true}

// identityTokens is every text the identity rules write in place of an identity: a marker, or a
// user's or a host's pseudonym (userName, hostName).
var identityTokens = regexp.MustCompile(`\[REDACTED:[a-z_]+\]|(?:user|host)-[0-9a-f]{8}`)

// gitlabPathRe is one GitLab path segment or user name, which may hold "." and "_" (bob.smith,
// secret_proj): wider than a GitHub owner.
var gitlabPathRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

// distinctFold counts the words of ws that differ in more than case.
func distinctFold(ws []string) int {
	seen := map[string]bool{}
	for _, w := range ws {
		seen[strings.ToLower(w)] = true
	}
	return len(seen)
}

// nameWord is one word of a display name: letters and their marks, with a hyphen or an
// apostrophe inside kept, so "Jean-Luc", "Li-Wei" and "O'Neil" are one word each.
var nameWord = regexp.MustCompile(`[\pL\pM]+(?:['’-][\pL\pM]+)*`)

// apostropheTwins is w, then w with each straight apostrophe made typographic or each typographic
// one straight, when it holds either: "O'Neil", "O’Neil".
func apostropheTwins(w string) []string {
	switch {
	case strings.Contains(w, "'"):
		return []string{w, strings.ReplaceAll(w, "'", "’")}
	case strings.Contains(w, "’"):
		return []string{w, strings.ReplaceAll(w, "’", "'")}
	}
	return []string{w}
}

// loginWords are what a "login" or "username" field holds when it is a state or a placeholder,
// not an account: {"type":"login","login":"success"}.
var loginWords = map[string]bool{"success": true, "successful": true, "failed": true, "failure": true, "error": true,
	"ok": true, "true": true, "false": true, "none": true, "null": true, "pending": true, "required": true,
	"optional": true, "disabled": true, "enabled": true, "username": true, "login": true, "anonymous": true,
	"unknown": true, "redacted": true}

// commonUserNames are account names too generic to replace as words.
var commonUserNames = map[string]bool{"root": true, "admin": true, "administrator": true, "user": true,
	"users": true, "runner": true, "ubuntu": true, "guest": true, "default": true, "public": true, "shared": true}

// containerAccounts are a container's or a dev box's account names, which are also ordinary words
// ("node index.js", ".vscode/", "dev server", "app.py"): not replaced as words when they are the
// local ACCOUNT's name; their home paths still are, by the home-path rule. Only for accounts: a
// person named Dev or Jenkins is still matched by name.
var containerAccounts = map[string]bool{"node": true, "vscode": true, "codespace": true, "codespaces": true,
	"jovyan": true, "dev": true, "developer": true, "app": true, "ec2-user": true, "centos": true,
	"debian": true, "fedora": true, "vagrant": true, "docker": true, "git": true, "www-data": true,
	"nobody": true, "test": true, "build": true, "jenkins": true, "gitpod": true, "coder": true}

// containerHomes are a container's home folder names ("/tmp", "/workspace", "/opt/app-root/src"):
// localUsers does not read such a home folder as a name. An account of that name, listed or the
// machine's own, still is one, as on main.
var containerHomes = map[string]bool{"tmp": true, "workspace": true, "src": true}

type identity struct {
	ps    *pseudonyms
	users []string // the local user names, for word matches
	names []string // the display name's words, matched as written
	// fullName is the display name's words side by side ("Mark Levi", "Levi, Mark"), and
	// pathNames a name word that is also a common word, as a path segment (wordNames).
	fullName  *regexp.Regexp
	pathNames []*regexp.Regexp
	shorts    []*regexp.Regexp
	hosts     []string
	hostRe    *hostPattern // hosts under HostSuffixes: at least one label before the suffix
	listRe    *hostPattern // the hosts list's: the listed host itself, or any host under it
	people    *nameMatcher // the names list's, and People
	terms     *termMatcher // the terms list's, and Terms
	forges    *forges      // the hosts whose URLs carry an owner and a repo (forge.go)
	// issued are the host and user pseudonyms this export has written ("host-1a2b3c4d"), which
	// an account's name must not rewrite (inPseudonym). Bodies may be read concurrently.
	issued sync.Map // string -> struct{}
}

// newIdentity builds the identity rules for one export. It fails when a names or hosts list
// exists but cannot be read: the export refuses rather than go out unredacted.
func newIdentity(ps *pseudonyms, c IdentityConfig) (*identity, error) {
	id := &identity{ps: ps}
	dir := c.ListDir
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			// Said, not silent: an unreadable list stops the export, so a list that is never
			// looked for must not pass unnoticed either.
			slog.Warn("contentexport: no home folder, so the names and hosts lists are not read", "err", err)
		} else {
			dir = filepath.Join(home, ".cortex")
		}
	}
	var listedNames, listedHosts, listedTerms, listedForges []string
	if dir != "" {
		var err error
		if listedNames, listedHosts, err = loadLists(dir); err != nil {
			return nil, err
		}
		if listedTerms, err = loadTerms(dir); err != nil {
			return nil, err
		}
		if listedForges, err = loadForges(dir); err != nil {
			return nil, err
		}
	}
	terms, people := append(slices.Clone(c.Terms), listedTerms...), append(slices.Clone(c.People), listedNames...)
	if err := checkFormCounts(people, terms); err != nil {
		return nil, err
	}
	id.terms = newTermMatcher(terms, warnTerms)
	id.people = newNameMatcher(people, func(msg string) { slog.Warn("contentexport: " + msg) })
	users := c.Users
	if len(users) == 0 {
		users = localUsers()
	}
	for _, u := range users {
		// An account is read without the spaces around it: padded, it took the spaced path, where
		// " users" matched a home root's "Users" and "bob " hid the match at the same spot (from
		// the review of #2425). An account of spaces alone is then empty and left out. An account
		// named "home" is a home root's own word, so it is not matched either; only as an account,
		// since a person or a term may be called Home.
		u = strings.TrimSpace(u)
		if len(u) >= 3 && !commonUserNames[strings.ToLower(u)] && !containerAccounts[strings.ToLower(u)] && !strings.EqualFold(u, "home") {
			id.users = append(id.users, u)
			if re := shortNamePattern(u); re != nil {
				id.shorts = append(id.shorts, re)
			}
		}
	}
	names := c.Names
	if len(names) == 0 && len(c.Users) == 0 {
		if u, err := currentUser(); err == nil {
			names = []string{u.Name}
		}
	}
	// The name's words are its runs of letters, a hyphen or an apostrophe inside one kept
	// (nameWord): a Windows display name is often "Levi, Dana", and the comma is no part of the
	// surname, while "Jean-Luc" and "O'Neil" are one name each.
	var words []string
	for _, n := range names {
		words = append(words, nameWord.FindAllString(n, -1)...)
	}
	var kept []string  // the name words matched at all
	var short []string // capitalized words of 2 or 3 letters ("Amy", "Li"): only beside another
	for _, n := range words {
		// Four letters or more, and capitalized: "Dana", "Øystein", not "Al". A script without
		// case (Hebrew, Arabic, Chinese, Japanese, Korean) has no capital to test and no lowercase
		// word to mistake the name for, and its names are shorter ("王小明", "דנה"): two letters.
		first, size := utf8.DecodeRuneInString(n)
		cased := unicode.IsUpper(first) || unicode.IsLower(first) || unicode.IsTitle(first)
		minLen := 4
		if !cased {
			minLen = 2
		}
		if cased && unicode.IsUpper(first) && utf8.RuneCountInString(n) >= 2 && utf8.RuneCountInString(n) < minLen {
			// Too short to replace on its own ("Al", "May", "Bob"), but beside the rest of the
			// name the other word is the context: "Amy Lee", "Tom Smith" (fullName). As stored and
			// as written in prose, as a longer word is: "AMY LEE" is written "Amy Lee".
			short = append(short, apostropheTwins(n)...)
			if p := n[:size] + strings.ToLower(n[size:]); p != n {
				short = append(short, apostropheTwins(p)...)
			}
			continue
		}
		if utf8.RuneCountInString(n) < minLen || cased && !unicode.IsUpper(first) || commonUserNames[strings.ToLower(n)] {
			continue
		}
		// As stored ("DANA", a directory often keeps capitals) and as written in prose; never in
		// lowercase, which is the word ("page", "will").
		forms := []string{n}
		if p := n[:size] + strings.ToLower(n[size:]); p != n {
			forms = append(forms, p)
		}
		// And with the other apostrophe: a name stored "O'Neil" is typed "O’Neil" too.
		for _, f := range forms {
			forms = append(forms, apostropheTwins(f)[1:]...)
		}
		kept = append(kept, forms...)
		if wordNames[strings.ToLower(n)] {
			// A name that is also a common word ("Will this work?", "Mark the test") is replaced
			// only beside the rest of the name, or as a path segment between separators ("/Mark/",
			// "\Mark" at a path's end), not as a whole value ("action":"Mark").
			alt := regexp.QuoteMeta(forms[0])
			if len(forms) > 1 {
				alt = `(?:` + alt + `|` + regexp.QuoteMeta(forms[1]) + `)`
			}
			id.pathNames = append(id.pathNames, regexp.MustCompile(`([/\\])(`+alt+`)([/\\]|$)`))
			continue
		}
		for _, w := range forms {
			if !slices.Contains(id.names, w) {
				id.names = append(id.names, w)
			}
		}
	}
	kept = append(kept, short...)
	if distinctFold(kept) >= 2 {
		// The full name, in its order or "Last, First", whatever each word is, as written (not
		// lowercase: "this will page the on-call"), perhaps with a middle initial ("Mark J. Levi").
		alts := make([]string, len(kept))
		for i, w := range kept {
			alts[i] = regexp.QuoteMeta(w)
		}
		alt := `(?:` + strings.Join(alts, "|") + `)`
		// No \b: Go's \b knows ASCII words only, and finds no boundary between a quote and "Ø".
		// replaceWholeMatches checks the boundaries by rune instead.
		id.fullName = regexp.MustCompile(alt + `(?:,?[ \t]+(?:\p{Lu}\.?[ \t]+)?` + alt + `)+`)
	}
	hosts := c.Hosts
	if len(hosts) == 0 {
		hosts = localHosts()
	}
	for _, h := range hosts {
		if len(h) >= 3 && !strings.EqualFold(h, "localhost") {
			id.hosts = append(id.hosts, h)
		}
	}
	suffixes := c.HostSuffixes
	if suffixes == nil {
		suffixes = DefaultHostSuffixes
	}
	// A suffix ("ibm.com") is a domain whose HOSTS are internal, so it needs a label in front. A
	// hosts-list entry names a host the person wants hidden, so it matches on its own too
	// ("ssh lab.example.org"), and with any labels in front.
	id.hostRe = domainPattern(suffixes, `(?:\.`+hostLabel+`)*\.`)
	id.listRe = domainPattern(listedHosts, `(?:\.`+hostLabel+`)*\.|`)
	id.forges = &forges{listed: map[string]bool{}}
	for _, h := range listedForges {
		id.forges.listed[strings.ToLower(h)] = true
	}
	return id, nil
}

// hostLabel is one DNS label.
const hostLabel = `[a-z0-9](?:[a-z0-9-]*[a-z0-9])?`

// hostPattern is a domainPattern: its leftmost-longest regexp, the same anchored at both ends, and
// the domains, lowercase, for replaceHosts to try a shorter host when the longest fails.
type hostPattern struct {
	re, whole *regexp.Regexp
	domains   []string
}

// domainPattern matches a host ending in one of domains, after one label and then join (the
// rest of the labels and the dot; join may allow none), or nil when there are no domains.
func domainPattern(domains []string, join string) *hostPattern {
	var alts, kept []string
	for _, d := range domains {
		if d = strings.Trim(d, "."); d != "" {
			alts = append(alts, regexp.QuoteMeta(d))
			kept = append(kept, strings.ToLower(d))
		}
	}
	if len(alts) == 0 {
		return nil
	}
	// The optional-label form puts the label inside the group so the bare domain matches too:
	// (?:label(?:\.label)*\.|)domain. Leftmost-longest: a shorter listed domain must not end the
	// match before a longer one, whether it starts the longer one ("lab.example.org" and
	// "lab.example.org.uk") or sits after a label in it ("example.org" there). A longest match
	// can fail replaceHosts' end check where a shorter one inside it passes: a listed label may
	// hold "_", which no label character follows ("lab.example.org._internal" listed, and
	// "lab.example.org._internalx" holds "lab.example.org"), so replaceHosts tries those too.
	p := `(?:` + hostLabel + join + `)(?:` + strings.Join(alts, "|") + `)`
	re := regexp.MustCompile(`(?i)` + p)
	re.Longest()
	whole := regexp.MustCompile(`(?i)^(?:` + p + `)$`)
	return &hostPattern{re: re, whole: whole, domains: kept}
}

// currentUser and userHomeDir are the OS lookups localUsers makes, replaced in tests.
var (
	currentUser = user.Current
	userHomeDir = os.UserHomeDir
)

// localUsers is the OS user's name: the account's (without its domain), its home folder's name,
// the profile folder's name (USERPROFILE on Windows, HOME elsewhere), and USERNAME and USER. On
// Windows the profile folder's name may differ from the account's: account jsmith, folder
// "C:\Users\John Smith", or "jsmith.CORP" after a domain join or a renamed account. A folder
// name with a space is then replaced whole in every spelling, as a listed account is.
func localUsers() []string {
	var out []string
	add := func(s string) {
		if i := strings.LastIndexAny(s, `\/`); i >= 0 {
			s = s[i+1:]
		}
		if s != "" && !containsFold(out, s) {
			out = append(out, s)
		}
	}
	// The account's home folder counts wherever it is, as on main, but not a container's: a profile
	// may sit outside a Users folder ("D:\Profiles\jsmith.CORP", "/export/home/jsmith"), and a
	// container's ("/tmp", "/workspace", "/opt/app-root/src") is one of containerHomes, which main
	// read as a name. The profile folder (HOME), new here, counts only where it is a user's home
	// folder (underHomeRoot): in a container it may be any folder.
	if u, err := currentUser(); err == nil {
		add(u.Username)
		// As main reads it, untrimmed: "/data/" names no folder (from the eighth review).
		hd := u.HomeDir
		if i := strings.LastIndexAny(hd, `\/`); !containerHomes[strings.ToLower(hd[i+1:])] {
			add(hd) // its last segment: the home folder's name
		}
	}
	if h, err := userHomeDir(); err == nil && underHomeRoot(h) {
		h = strings.TrimRight(h, `\/`)
		if i := strings.LastIndexAny(h, `\/`); !containerHomes[strings.ToLower(h[i+1:])] {
			add(h)
		}
	}
	add(os.Getenv("USERNAME"))
	add(os.Getenv("USER"))
	return out
}

// underHomeRoot reports whether path is a user's home folder: right under a "Users" folder
// ("C:\Users\jsmith.CORP", "/Users/zqx", "/mnt/c/Users/zqx"), or under "/home" or "/var/home" at
// the root ("/home/zqx"), either separator, any case. Not "/srv/home/data".
func underHomeRoot(path string) bool {
	parts := strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' })
	if len(parts) < 2 {
		return false
	}
	parent := strings.ToLower(parts[len(parts)-2])
	if parent == "users" {
		return true
	}
	return parent == "home" && (len(parts) == 2 || len(parts) == 3 && strings.EqualFold(parts[0], "var"))
}

// localHosts is the machine's host name: os.Hostname and COMPUTERNAME, without a domain.
func localHosts() []string {
	var out []string
	add := func(s string) {
		if i := strings.IndexByte(s, '.'); i > 0 {
			s = s[:i]
		}
		if s != "" && !containsFold(out, s) {
			out = append(out, s)
		}
	}
	if h, err := os.Hostname(); err == nil {
		add(h)
	}
	add(os.Getenv("COMPUTERNAME"))
	return out
}

func containsFold(list []string, s string) bool {
	for _, x := range list {
		if strings.EqualFold(x, s) {
			return true
		}
	}
	return false
}

// homeWord is one word of a home folder's name: no separator, quote, space or escape. A run of ";"
// is in the word only before another of its letters: a shell ends a command with one ("cd
// /home/bob; ls"), and a folder may hold some ("/home/bob;smith/src", "/home/bob;;smith/src",
// from the reviews of #2425).
const homeWord = `(?:[^\\/%"'\s:;*?<>|\x60]|;+[^\\/%"'\s:;*?<>|\x60])+`

// homeSpace is a space in a home folder's name: as written, URL-encoded, or escaped by a shell's
// backslash, which JSON writes as two and JSON in JSON as four (as a separator may be).
const homeSpace = `(?: |%20|\\{1,4} )`

// pathSpace is a homeSpace only a path writes: a shell's escaped space. Not "%20": a URL writes
// it between any words ("?q=ls%20%2Fhome%2Fzed%20src"), as prose writes a plain space.
const pathSpace = `\\{1,4} `

// pathWord is a homeWord after an escaped space: it starts with a letter or a digit, so a shell
// word after a folder that ends in an escaped space ("cd /home/zed\ && make", "\ -av", "\ $HOME")
// is not taken into the name (from the fourth review of #2425's follow-up).
//
// NARROWER THAN homeWord ON PURPOSE (from the seventh and eighth reviews): only letters, digits,
// ".", "-" and "_", at least one letter, ending in a letter or a digit ("Smith", "3rd",
// "O.Brien-Lee"). A word that is not is left out, as main leaves it: a file descriptor ("2>&1",
// "10>&1"), punctuation after the name ("Lab\ 2), then", "Mary&& make", "Mary;ls"), a bare number.
const pathWord = `\p{N}*\p{L}(?:[\p{L}\p{N}._-]*[\p{L}\p{N}])?`

var (
	emailRe = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)+`)
	// homeRe is a home folder's prefix in any spelling, then the user's folder name. Its words
	// joined by escaped spaces (group 2, any number) are one name: such a space is only ever
	// inside a path ("cd /c/Users/John\ Smith"), escaped once in a shell, twice in JSON. Group 3
	// is a name of one word. A plain or URL-encoded space ends the name, as on main:
	// "/home/zed src/x" and "/home/John Smith/x" look alike, and reading across the space took
	// commands, prose and queries into the name (from the reviews of #2425). A listed account
	// with a space is replaced whole before this rule (replaceSpacedWord: its words joined by a
	// space, "%20" or an escaped space), and Users defaults to the machine's accounts and their
	// home folders' names (localUsers), so the local user's "C:\Users\John Smith" is.
	homeRe = regexp.MustCompile(`(?i)((?:[a-z]:|%3a)?(?:\\{1,4}|/|%5c|%2f)(?:users|home)(?:\\{1,4}|/|%5c|%2f))` +
		`(?:(` + homeWord + `(?:` + pathSpace + pathWord + `)+)|(` + homeWord + `))`)
	// homeSpaces reads a spaced name's spaces as spaces, so every spelling gets one pseudonym.
	homeSpaces = regexp.MustCompile(homeSpace)
	// keptHomeFolders are the shared folders under a home root, not a user's.
	keptHomeFolders = map[string]bool{"public": true, "default": true, "all users": true, "shared": true, "default user": true}
)

// applyBody replaces the identities in a body and counts them by kind. The rules read TEXT, so
// they are run where the text is, not on bytes that hold it escaped once or more:
//   - a JSON body: on each string value, decoded, through the JSON walker the secret rules use
//     (content.MapJSONStrings), which also walks JSON in a JSON string (a tool's input, a tool
//     result) and encodes a changed value again. Object keys too (a path or a module path is a
//     key as often as a value), kept unique. A value under "full_name" or "nameWithOwner"
//     that is owner/repo, under GitLab's "path_with_namespace", or under "login"
//     or "username" (but a state such as "success"), is an owner's too: the key as written
//     decides;
//   - an SSE stream: each "data:" line that is JSON, the same way (a streamed tool call's
//     partial_json is decoded once, and read as text); every other line as raw text;
//   - anything else: as raw text (apply).
//
// KNOWN LIMIT: raw text that is not JSON, with an odd number of double quotes before a Windows
// path ("He said "hi then C:\...\github.com\bob\x"), reads the path as inside a string, and its
// owner and repo stay. Bodies arrive as JSON or SSE, whose values are decoded first, so this is
// raw text only: an HTML error page or a truncated body.
func (id *identity) applyBody(b []byte, counts map[string]int) []byte {
	if out, ok := id.applyJSON(b, counts); ok {
		return out
	}
	if !bytes.Contains(b, []byte("data:")) {
		return id.apply(b, counts)
	}
	// First each content block whole, its deltas joined (content.MapSSEBlocks): a value the
	// stream cut across deltas is seen whole. Then every line on its own, for the rest of it.
	//
	// Two block passes. The first runs the JSON fields' rules on a tool call's arguments, whole,
	// so a "username" or a "path_with_namespace" cut across deltas goes. A field rule replaces a
	// whole value with markers, so the rest of the arguments is kept as written (an escape such
	// as \u4eac included) and the result maps back to the deltas. The second runs the text rules,
	// as on every block.
	b = content.MapSSEBlocks(b, func(text string, isJSON bool) (string, func()) {
		if !isJSON {
			return text, func() {}
		}
		got := map[string]int{}
		out, ok := content.MapJSONStrings([]byte(text), func(v, key string) string {
			if r, hit := fieldRule(v, key, got); hit {
				return r
			}
			return v
		})
		if !ok {
			return text, func() {} // arguments the stream cut short are no JSON
		}
		return string(out), func() { addCounts(counts, got) }
	}, identityTokens)
	b = content.MapSSEBlocks(b, func(text string, isJSON bool) (string, func()) {
		got := map[string]int{} // counted only for a block that is kept: the line pass counts the rest
		return id.applyText(text, isJSON, got), func() { addCounts(counts, got) }
	}, identityTokens)
	lines := bytes.SplitAfter(b, []byte("\n"))
	changed := false
	for i, l := range lines {
		body := bytes.TrimRight(l, "\r\n")
		end := l[len(body):]
		var out []byte
		if rest, isData := bytes.CutPrefix(body, []byte("data:")); isData {
			lead := len(rest) - len(bytes.TrimLeft(rest, " "))
			if o, ok := id.applyJSON(rest[lead:], counts); ok {
				out = append(append([]byte("data:"), rest[:lead]...), o...)
			}
		}
		if out == nil {
			out = id.apply(body, counts)
		}
		if !bytes.Equal(out, body) {
			lines[i], changed = append(out, end...), true
		}
	}
	if !changed {
		return b
	}
	return bytes.Join(lines, nil)
}

// applyJSON is applyBody for a JSON document; ok is false when b is not one.
func (id *identity) applyJSON(b []byte, counts map[string]int) ([]byte, bool) {
	return content.MapJSONStrings(b, func(text, key string) string {
		if r, hit := fieldRule(text, key, counts); hit {
			return r
		}
		return id.applyText(text, false, counts)
	})
}

// fieldRule is the JSON fields' rules: the markers for a string value under key, and true, when
// the key as written makes the whole value an owner's (and repo's); otherwise "", false.
func fieldRule(text, key string, counts map[string]int) (string, bool) {
	switch key {
	case "full_name", "nameWithOwner":
		if m := ownerRepoRe.FindStringSubmatch(text); m != nil && !keptRepoOwners[strings.ToLower(m[1])] {
			counts["owner"]++
			counts["repo"]++
			return "[REDACTED:owner]/[REDACTED:repo]", true
		}
	case "path_with_namespace":
		// GitLab's: <group>[/<subgroup>...]/<project>, each a GitLab path (dots and "_" too),
		// with up to 20 groups (GitLab's limit). Not "full_path", which a file listing uses too.
		if segs := strings.Split(text, "/"); len(segs) >= 2 && len(segs) <= 21 && !keptRepoOwners[strings.ToLower(segs[0])] &&
			!slices.ContainsFunc(segs, func(s string) bool { return !gitlabPathRe.MatchString(s) }) {
			counts["owner"]++
			counts["repo"]++
			return strings.Repeat("[REDACTED:owner]/", len(segs)-1) + "[REDACTED:repo]", true
		}
	case "login", "username":
		if gitlabPathRe.MatchString(text) && !keptRepoOwners[strings.ToLower(text)] && !loginWords[strings.ToLower(text)] {
			counts["owner"]++
			return "[REDACTED:owner]", true
		}
	}
	return "", false
}

// addCounts adds got's counts to counts.
func addCounts(counts, got map[string]int) {
	for k, v := range got {
		counts[k] += v
	}
}

var ownerRepoRe = regexp.MustCompile(`^` + ownerPat + `/` + repoPat + `$`)

// apply replaces the identities in b, read as raw text whose double quotes open and close JSON
// strings, and counts them by kind.
// applyMeta replaces the identities in a line's request path or model id, which are not part of
// a body: the cloud account and project ids written into them (cloudIDs), then the identity rules
// as for any text. A Vertex path carries the GCP project (/v1/projects/<project>/locations/...),
// a Bedrock model id or path an inference profile's ARN, with the AWS account in it.
func (id *identity) applyMeta(s string, counts map[string]int) string {
	for _, c := range cloudIDs {
		s = c.re.ReplaceAllStringFunc(s, func(m string) string {
			sm := c.re.FindStringSubmatch(m)
			counts[c.kind]++
			return sm[1] + "[REDACTED:" + c.kind + "]" + sm[3]
		})
	}
	return id.applyText(s, false, counts)
}

// cloudIDs are the account and project ids a cloud API's path or model id holds: group 2 is
// replaced. An ARN's ":" may be URL-encoded, as it is in a Bedrock path.
var cloudIDs = []struct {
	kind string
	re   *regexp.Regexp
}{
	// A GCP project's id, or its number.
	{"project", regexp.MustCompile(`(/projects/)([a-z][a-z0-9-]{4,28}[a-z0-9]|[0-9]{6,20})(/|$)`)},
	{"account", regexp.MustCompile(`(?i)(arn(?::|%3A)aws[a-z-]*(?::|%3A)[a-z0-9-]+(?::|%3A)[a-z0-9-]*(?::|%3A))([0-9]{12})(:|%3A|$)`)},
}

func (id *identity) apply(b []byte, counts map[string]int) []byte {
	s := id.applyText(string(b), true, counts)
	if s == string(b) {
		return b
	}
	return []byte(s)
}

// applyText replaces the identities in s; quoted as for decodeForURLs.
func (id *identity) applyText(s string, quoted bool, counts map[string]int) string {
	// Forges first: a remote's "git@github.com" is no email, and the host rules would otherwise
	// turn a GitHub Enterprise host into a pseudonym before its owner and repo were seen.
	if id.forges != nil {
		s = id.forges.replaceForges(s, quoted, counts)
	}
	s = replaceMatches(s, emailRe, func(m string) string {
		at := strings.LastIndexByte(m, '@')
		local, domain := strings.ToLower(m[:at]), strings.ToLower(m[at+1:])
		// A domain whose last label is all digits is no mail domain: "r.git@v1.2" is a version
		// pin, as in git+https://host/r.git@v1.2.
		if tld := domain[strings.LastIndexByte(domain, '.')+1:]; strings.Trim(tld, "0123456789") == "" {
			return m
		}
		for _, d := range keptEmailDomains {
			if domain == d || strings.HasSuffix(domain, "."+d) {
				return m
			}
		}
		for _, l := range keptEmailLocals {
			if local == l || strings.HasPrefix(local, l+"+") {
				return m
			}
		}
		if local == remoteUser && id.forges != nil && id.forges.is(domain) {
			return m
		}
		counts["email"]++
		return "[REDACTED:email]"
	})
	// Internal hosts before the names: an account named as an internal domain's label ("corp"
	// under corp.example) would otherwise take it out of "lab.corp.example", and the host rule
	// would no longer see the host, so "lab" stayed.
	for _, p := range []*hostPattern{id.listRe, id.hostRe} {
		if p != nil {
			s = replaceHosts(s, p, func(m string) string { counts["host"]++; return id.hostName(m) })
		}
	}
	// An account name with a space first: a home folder ends at the space, so "C:\Users\Jane Doe\"
	// read by homeRe first left "Doe", and the users rule no longer saw the whole name (from the
	// review). The others after homeRe, as before: read first, an account named "home" took the
	// root of "/home/bob/" and homeRe no longer saw bob. homeRe keeps the pseudonyms of the first
	// pass only, not every folder shaped like one.
	var early map[string]bool
	for _, u := range id.users {
		if strings.IndexFunc(u, unicode.IsSpace) >= 0 {
			s = replaceSpacedWord(s, u, len(u) >= 8, id.wrote, func() string { counts["user"]++; return id.userName(u) })
			if early == nil {
				early = map[string]bool{}
			}
			early[id.userName(u)] = true
		}
	}
	s = id.replaceHomes(s, early, counts)
	if id.people != nil {
		s = id.people.replace(s, counts)
	}
	if id.terms != nil {
		s = id.terms.replace(s, counts)
	}
	for _, u := range id.users {
		if strings.IndexFunc(u, unicode.IsSpace) < 0 {
			s = replaceWord(s, u, len(u) >= 8, id.wrote, func() string { counts["user"]++; return id.userName(u) })
		}
	}
	if id.fullName != nil {
		s = replaceWholeMatches(s, id.fullName, func(m string) string {
			return nameWord.ReplaceAllStringFunc(m, func(w string) string { counts["user"]++; return id.userName(w) })
		})
	}
	for _, n := range id.names {
		s = replaceExactWord(s, n, func() string { counts["user"]++; return id.userName(n) })
	}
	for _, re := range id.pathNames {
		s = re.ReplaceAllStringFunc(s, func(m string) string {
			g := re.FindStringSubmatch(m)
			counts["user"]++
			return g[1] + id.userName(g[2]) + g[3]
		})
	}
	for _, re := range id.shorts {
		s = re.ReplaceAllStringFunc(s, func(m string) string { counts["user"]++; return id.userName(m) })
	}
	// A host name of 8 or more characters is distinctive enough to replace inside a longer word
	// ("prefixDESKTOP-K4F2TKRPsuffix"), as a user name of that length is.
	for _, h := range id.hosts {
		s = replaceWord(s, h, len(h) >= 8, id.wrote, func() string { counts["host"]++; return id.hostName(h) })
	}
	return s
}

// isASCII reports that s holds only ASCII bytes.
func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// windowsBefore reports whether a Windows path may reach s[i]: a drive letter then a slash
// ("D:/backup/Users/zed", "C:\work/Users/zed", "D:/My Files/Users/zed") or a share's "//"
// ("//srv/share/Users/zed"; not a scheme's: "file:///Users", "https://h/Users") anywhere in the
// windowsLookBack bytes before it. It errs toward Windows on purpose: under a Windows root an
// unlisted name is cut at its first backslash, which is main's reading, so a wrong yes is never
// worse than main, and a listed account is matched whole either way (from the sixth review of
// #2425's follow-up, after a walk back folder by folder missed spaces, "~", non-ASCII folders,
// mixed separators, escapes and depth).
func windowsBefore(s string, i int) bool {
	lo := max(0, i-windowsLookBack)
	for k := i - 1; k >= lo; k-- { // the windowsLookBack bytes s[lo:i], byte 0 of the text too
		if s[k] == '\\' {
			// A run of backslashes is a Windows separator ("\work/", "..\backup/", "\\srv\share/"),
			// unless a space follows it, a shell's escaped space, or a JSON escape's letter does
			// (`\"`, `\n`, `\t`, `\r`, `\u`), as in JSON in JSON (from the seventh review of #2425's
			// follow-up).
			// A drive letter before the run makes it a separator whatever follows ("C:\temp/",
			// "C:\\temp/"; from the review of #2476).
			r := k
			for k > lo && s[k-1] == '\\' {
				k--
			}
			if driveBefore(s, k) || r+1 < i && !strings.ContainsRune(` "ntru`, rune(s[r+1])) {
				return true
			}
			continue
		}
		switch {
		case s[k] == '%' && k+2 < i && s[k+1] == '5' && (s[k+2] == 'c' || s[k+2] == 'C'):
			return true // an encoded backslash, "C:%5Cdata/"
		case k < 1:
			// The pairs below need the byte before.
		case s[k] == '/' && driveBefore(s, k):
			return true // a drive letter: "D:/", "\nD:/"; not a scheme's "file:/"
		case s[k-1] == '/' && s[k] == '/' && k+1 < i && s[k+1] != '/' && (k < 2 || s[k-2] != ':' && s[k-2] != '/'):
			return true // a share's "//", not a scheme's "://" or "///"
		}
	}
	return false
}

// windowsLookBack is how far windowsBefore reads back from a home root, so a text of many roots
// costs no more than one.
const windowsLookBack = 255

// driveBefore reports whether a drive letter and its colon end just before s[k] ("D:" of "D:/"):
// the letter not after another letter, a scheme's "file:" being one, unless after an escape ("\nD:").
func driveBefore(s string, k int) bool {
	return k >= 2 && s[k-1] == ':' && isLetter(s[k-2]) && (k < 3 || !isLetter(s[k-3]) || k >= 4 && s[k-4] == '\\')
}

func isLetter(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

// wordEndsAt reports whether a word ends just before s[i]: the text ends there, or no letter,
// digit or other byte of a name follows. A "-" or "." is a name's byte before a letter or digit,
// one beyond ASCII too ("users-old", "users.bak", "users-élan"; from the re-reviews of #2476 and
// #2486), and ends the word otherwise ("users.").
func wordEndsAt(s string, i int) bool {
	if i < len(s) && (s[i] == '-' || s[i] == '.') {
		return i+1 >= len(s) || !isAlnum(s[i+1]) && s[i+1] < 0x80
	}
	return i >= len(s) || !isLetter(s[i]) && (s[i] < '0' || s[i] > '9') && s[i] != '_' && s[i] < 0x80
}

// replaceHomes replaces each home folder's name homeRe finds in s with its pseudonym, but the
// shared folders and those early names a pseudonym already replaced. Each spelling of a name is
// decoded, so "Jane%20Doe" and "Jane\ Doe" get the pseudonym a listed "Jane Doe" gets.
func (id *identity) replaceHomes(s string, early map[string]bool, counts map[string]int) string {
	var b strings.Builder
	last := 0
	for pos := 0; pos < len(s); {
		m := homeRe.FindStringSubmatchIndex(s[pos:])
		if m == nil {
			break
		}
		for i := range m {
			if m[i] >= 0 {
				m[i] += pos
			}
		}
		var name string
		end := m[1]
		// Under a Windows root a backslash is a separator, so "C:\Users\bob\ then more" is bob's
		// folder, then prose. A drive letter makes a root Windows's too ("C:/Users/zed\ foo").
		prefix := strings.ToLower(s[m[2]:m[3]])
		windows := strings.Contains(prefix, `\`) || strings.Contains(prefix, "%5c") || strings.Contains(prefix, ":") || strings.Contains(prefix, "%3a") ||
			windowsBefore(s, m[2])
		if m[4] >= 0 { // joined by escaped or encoded spaces
			w := s[m[4]:m[5]]
			end = m[5]
			if windows {
				if i := strings.IndexByte(w, '\\'); i >= 0 {
					w, end = w[:i], m[4]+i
				}
			} else if end < len(s) && s[end] == ':' {
				// A last word of one letter before ":" is a drive letter ("/home/zed\ C:\Users\bob"):
				// it starts the next path, so the name ends at the escaped space before it. A longer
				// word is the name's own ("PATH=/home/Ann\ Mary:/usr/bin").
				if sp := homeSpaces.FindAllStringIndex(w, -1); len(sp) > 0 && len(w)-sp[len(sp)-1][1] == 1 {
					cut := sp[len(sp)-1][0]
					w, end = w[:cut], m[4]+cut
				}
			}
			name = homeSpaces.ReplaceAllString(w, " ")
		} else {
			name, end = s[m[6]:m[7]], m[7]
		}
		pos = end
		// "All Users" is a shared folder; its first word alone is no user's. "all userspace" is
		// an account's (from the review of #2476).
		if keptHomeFolders[strings.ToLower(name)] || early[name] ||
			strings.EqualFold(name, "all") && len(s) >= end+6 && strings.EqualFold(s[end:end+6], " users") && wordEndsAt(s, end+6) {
			continue
		}
		counts["user"]++
		b.WriteString(s[last:m[3]])
		b.WriteString(id.userName(name))
		last = end
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// userName and hostName take a fixed prefix of a fixed-width digest: of keeps a hex id's length, so
// a short hex-looking name ("ed", "cafe") would give fewer than 8 digits.
func (id *identity) userName(u string) string {
	return id.issue("user-" + id.ps.digest(strings.ToLower(u))[:8])
}

func (id *identity) hostName(h string) string {
	return id.issue("host-" + id.ps.digest(strings.ToLower(h))[:8])
}

// issue records p as a pseudonym this export wrote, and returns it.
func (id *identity) issue(p string) string {
	id.issued.Store(p, struct{}{})
	return p
}

// wrote reports whether p is a pseudonym this export wrote.
func (id *identity) wrote(p string) bool {
	_, ok := id.issued.Load(p)
	return ok
}

// replaceMatches replaces each match of re through f. A match that starts on a JSON or shell
// escape's letter ("\n" before "alice@…") keeps that letter: it is the escape's, not the match's.
func replaceMatches(s string, re *regexp.Regexp, f func(string) string) string {
	locs := re.FindAllStringIndex(s, -1)
	if locs == nil {
		return s
	}
	var b strings.Builder
	last := 0
	for _, l := range locs {
		start := l[0]
		if escapeLetter(s, start) {
			start++
		}
		if start >= l[1] {
			continue
		}
		r := f(s[start:l[1]])
		b.WriteString(s[last:start])
		b.WriteString(r)
		last = l[1]
	}
	b.WriteString(s[last:])
	return b.String()
}

// replaceHosts is replaceMatches for host names, where a match must be a whole host: not
// followed by more of one ("lab.example.organic", "lab.example.org.evil.com" is another host),
// and not preceded by a letter, digit, "-" or "." ("xlab.example.org"; an escape's letter before
// it does not count). A lone leading dot does not count either (".lab.example.org" in NO_PROXY, a
// cookie domain, "*.lab.example.org"), nor a URL escape of a byte that is no host character
// ("%2F%2Flab.example.org"), whose hex digits a match that starts on them leaves in place.
//
// A longest match that fails only the end check gives way to the longest shorter host at its
// start that passes it, and the search goes on from that host's end.
func replaceHosts(s string, p *hostPattern, f func(string) string) string {
	var b strings.Builder
	last, pos := 0, 0
	for pos < len(s) {
		l := p.re.FindStringIndex(s[pos:])
		if l == nil {
			break
		}
		m0, end := pos+l[0], pos+l[1]
		pos = end
		start := m0
		if escapeLetter(s, start) {
			start++
		}
		if start > 0 && s[start-1] == '%' && start+2 < end && isAlnum(s[start+2]) && escapedNonHost(s, start+2) {
			start += 2 // "%2Fwiki.…": the 2F is the escape's
		}
		if start >= end || start > 0 && hostChar(s[start-1]) && !escapeLetter(s, start-1) && !leadingDot(s, start) && !escapedNonHost(s, start) {
			continue
		}
		if !hostEnds(s, end) {
			if end = p.shorter(s, m0, start, end); end < 0 {
				continue
			}
			pos = end
		}
		b.WriteString(s[last:start])
		b.WriteString(f(s[start:end]))
		last = end
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// hostEnds reports whether a host may end at s[i]: not followed by a letter, digit or "-", nor by
// "." and one of them ("lab.example.org.evil.com" is another host).
func hostEnds(s string, i int) bool {
	return i >= len(s) || !(isAlnum(s[i]) || s[i] == '-' || s[i] == '.' && i+1 < len(s) && isAlnum(s[i+1]))
}

// hostRetry, when set (by a test), is called for each shorter host shorter tries.
var hostRetry func()

// shorter is the end of the longest host the pattern matches at m0 that ends inside the match
// m0..end and passes the end check, or -1. It tries only the ends where a listed domain ends and
// a host may end, so a failed match costs at most one try per such domain end, not one per
// earlier end: only a listed label's "_" makes such an end, and only within that domain.
func (p *hostPattern) shorter(s string, m0, start, end int) int {
	for e := end - 1; e > start; e-- {
		if !hostEnds(s, e) {
			continue
		}
		for _, d := range p.domains {
			if e-len(d) < m0 || !strings.EqualFold(s[e-len(d):e], d) {
				continue
			}
			if hostRetry != nil {
				hostRetry()
			}
			if p.whole.MatchString(s[m0:e]) {
				return e
			}
			break // the pattern is the same for every domain ending at e
		}
	}
	return -1
}

func hostChar(c byte) bool { return isAlnum(c) || c == '-' || c == '.' }

// leadingDot reports whether the byte before s[i] is a "." that follows no host character: a
// label before it would have been part of the match.
func leadingDot(s string, i int) bool {
	return i > 0 && s[i-1] == '.' && (i == 1 || !hostChar(s[i-2]))
}

// escapedNonHost reports whether a URL escape ("%2F") of a byte that is no host character ends
// right before s[i].
func escapedNonHost(s string, i int) bool {
	if i < 3 || s[i-3] != '%' || !isHexByte(s[i-2]) || !isHexByte(s[i-1]) {
		return false
	}
	c := unhex(s[i-2])<<4 | unhex(s[i-1])
	return c < 0x80 && !hostChar(c)
}

// escapedNonAlnum reports whether a URL escape of a byte that is no letter or digit ("%2F",
// "%5C", "%20") ends right before s[i]: a word starts there, as after the byte itself.
func escapedNonAlnum(s string, i int) bool {
	if i < 3 || s[i-3] != '%' || !isHexByte(s[i-2]) || !isHexByte(s[i-1]) {
		return false
	}
	c := unhex(s[i-2])<<4 | unhex(s[i-1])
	return c < 0x80 && !isAlnum(c)
}

// escapeLetter reports whether s[i] is the letter of an escape: "n", "r", "t", "b", "f" or "u"
// after an odd run of backslashes.
func escapeLetter(s string, i int) bool {
	if i == 0 || strings.IndexByte("nrtbfu", s[i]) < 0 {
		return false
	}
	n := 0
	for j := i - 1; j >= 0 && s[j] == '\\'; j-- {
		n++
	}
	return n%2 == 1
}

// shortNamePattern matches Windows' 8.3 short name of the account folder u, or is nil when
// Windows writes none or the pattern would not be distinctive. Windows drops the spaces, keeps
// the last dot as the extension's start and drops the others, cuts the base to 6 and the
// extension to 3, and adds ~N: "Jane Doe" is JANEDO~1, "john.smith" is JOHN~1.SMI (from the
// review of #2423: the extension was dropped, so it was matched as JOHNSM~1, which Windows never
// writes). A dotted name that is already 8.3 ("jane.doe") gets no short name. The short name
// keeps ASCII only, so the pattern is built only when its pieces are ASCII: a cut inside a
// multi-byte letter ("Nicolás") is invalid UTF-8, which MustCompile would panic on. The user's
// other rules stay.
func shortNamePattern(u string) *regexp.Regexp {
	strip := strings.NewReplacer(" ", "", ".", "")
	base, ext := strip.Replace(u), ""
	needed := len(u) > 6 || len(base) < len(u)
	if k := strings.LastIndexByte(u, '.'); k > 0 {
		base, ext = strip.Replace(u[:k]), strip.Replace(u[k+1:])
		needed = len(base) > 8 || len(ext) > 3 || len(ext) == 0 || len(base)+len(ext)+1 < len(u)
	}
	b, e := base[:min(6, len(base))], ext[:min(3, len(ext))]
	if !needed || len(b)+len(e) < 3 || len(b) == 0 || !isASCII(b) || !isASCII(e) {
		return nil
	}
	p := regexp.QuoteMeta(b) + `~[0-9]`
	if e != "" {
		p += `\.` + regexp.QuoteMeta(e)
	}
	return regexp.MustCompile(`(?i)` + p)
}

// inPseudonym reports whether s[i:j] lies inside a host or user pseudonym ("host-1a2b3c4d") the
// export wrote (wrote): an account named "host" or "user" must not rewrite one (from the review
// of #2423: with the host rules first, an account named "host" turned every host into
// "user-…-1a2b3c4d"). Only one it wrote: an account whose name is 8 hex digits ("deadbeef"),
// written "user-deadbeef" in the trace, is still replaced (from the review of #2425).
func inPseudonym(s string, i, j int, wrote func(string) bool) bool {
	const n = len("host-") + 8
	for k := max(0, j-n); k <= i; k++ {
		if k+n > len(s) || !(strings.HasPrefix(s[k:], "host-") || strings.HasPrefix(s[k:], "user-")) {
			continue
		}
		if isLowerHex(s[k+5:k+n]) && (k == 0 || !isAlnum(s[k-1])) && (k+n == len(s) || !isAlnum(s[k+n])) && wrote(s[k:k+n]) {
			return true
		}
	}
	return false
}

func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		if !('0' <= s[i] && s[i] <= '9' || 'a' <= s[i] && s[i] <= 'f') {
			return false
		}
	}
	return true
}

// replaceWord replaces each case-insensitive occurrence of w in s through f: anywhere when
// anywhere is set, else only where no letter or digit adjoins it (an escape's letter before it
// does not count: "\nbob", nor a URL escape's last digit: "%2Fbob").
//
// A word with a letter beyond ASCII is matched with Unicode's case folding ("Élodie", "éLODIE").
// The SSE stream's end, "[DONE]", is never replaced: an account named "done" must not break a
// replay of the stream. Nor is a host or user pseudonym the export wrote (inPseudonym, wrote).
func replaceWord(s, w string, anywhere bool, wrote func(string) bool, f func() string) string {
	var next func(from int) (int, int)
	if isASCII(w) {
		lw, ls := asciiLower(w), asciiLower(s) // ASCII only, so ls keeps s's byte offsets
		next = func(from int) (int, int) {
			k := strings.Index(ls[from:], lw)
			if k < 0 {
				return -1, -1
			}
			return from + k, from + k + len(lw)
		}
	} else {
		re := foldedWord(w)
		next = func(from int) (int, int) {
			m := re.FindStringIndex(s[from:])
			if m == nil {
				return -1, -1
			}
			return from + m[0], from + m[1]
		}
	}
	return replaceFound(s, next, anywhere, wrote, f)
}

// replaceSpacedWord is replaceWord for a name of several words, each space in it written in any
// spelling a home folder's name has ("Ann\ Mary Lee", "Ann%20Mary%20Lee"), so a configured
// account is replaced whole however a path spells it (from the re-review of #2425).
func replaceSpacedWord(s, w string, anywhere bool, wrote func(string) bool, f func() string) string {
	re := spacedWord(w)
	return replaceFound(s, func(from int) (int, int) {
		m := re.FindStringIndex(s[from:])
		if m == nil {
			return -1, -1
		}
		return from + m[0], from + m[1]
	}, anywhere, wrote, f)
}

// spacedWords caches spacedWord's patterns.
var spacedWords sync.Map // string -> *regexp.Regexp

// spacedWord is a case-insensitive pattern for w exactly as written, or for its words joined by
// one homeSpace each (a space, "%20" or an escaped space). So a name configured with a run of
// spaces, a tab or a no-break space matches text that writes it the same way (from the re-review
// of #2425: "Ann  Mary" was matched only with one space), but a tab or a no-break space in the
// text does not match a name configured with a plain space.
func spacedWord(w string) *regexp.Regexp {
	if re, ok := spacedWords.Load(w); ok {
		return re.(*regexp.Regexp)
	}
	pattern := regexp.QuoteMeta(w)
	if words := strings.Fields(w); len(words) > 0 {
		for i := range words {
			words[i] = regexp.QuoteMeta(words[i])
		}
		pattern += `|` + strings.Join(words, homeSpace)
	}
	re, _ := spacedWords.LoadOrStore(w, regexp.MustCompile(`(?i)(?:`+pattern+`)`))
	return re.(*regexp.Regexp)
}

// replaceFound replaces each match next finds from an offset, by replaceWord's rules.
func replaceFound(s string, next func(from int) (int, int), anywhere bool, wrote func(string) bool, f func() string) string {
	var b strings.Builder
	last := 0
	for from := 0; from <= len(s); {
		i, j := next(from)
		if i < 0 {
			break
		}
		from = j
		// A URL escape's last digit before it is no letter of a word either ("%2FAnn%20Lee",
		// "%2Fbob"; from the review of #2476).
		if !anywhere && (i > 0 && isAlnum(s[i-1]) && !escapeLetter(s, i-1) && !escapedNonAlnum(s, i) || j < len(s) && isAlnum(s[j])) {
			continue
		}
		if i > 0 && s[i-1] == '[' && j < len(s) && s[j] == ']' && s[i:j] == "DONE" {
			continue
		}
		if inPseudonym(s, i, j, wrote) {
			continue
		}
		b.WriteString(s[last:i])
		b.WriteString(f())
		last = j
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// foldedWords caches foldedWord's patterns: replaceWord runs on every string of a body.
var foldedWords sync.Map // string -> *regexp.Regexp

// foldedWord is a case-insensitive pattern for w, with Unicode's case folding.
func foldedWord(w string) *regexp.Regexp {
	if re, ok := foldedWords.Load(w); ok {
		return re.(*regexp.Regexp)
	}
	re, _ := foldedWords.LoadOrStore(w, regexp.MustCompile(`(?i)`+regexp.QuoteMeta(w)))
	return re.(*regexp.Regexp)
}

// replaceExactWord replaces w where it is written exactly so, as a whole word (an escape's
// letter before it does not count).
func replaceExactWord(s, w string, f func() string) string {
	var b strings.Builder
	last := 0
	for from := 0; ; {
		k := strings.Index(s[from:], w)
		if k < 0 {
			break
		}
		i, j := from+k, from+k+len(w)
		from = j
		if i > 0 && isAlnum(s[i-1]) && !escapeLetter(s, i-1) || j < len(s) && isAlnum(s[j]) {
			continue
		}
		b.WriteString(s[last:i])
		b.WriteString(f())
		last = j
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// replaceWholeMatches replaces re's matches in s with f's result where the match stands as a whole
// word: no letter or digit, in any script, right before or after it.
func replaceWholeMatches(s string, re *regexp.Regexp, f func(string) string) string {
	var b strings.Builder
	last := 0
	for _, m := range re.FindAllStringIndex(s, -1) {
		i, j := m[0], m[1]
		if r, _ := utf8.DecodeLastRuneInString(s[:i]); i > 0 && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
			continue
		}
		if !wordEndAt(s, j) {
			// The greedy match ran into a word ("Mark Page Mark" of "Mark Page Marketing"): take
			// the longest shorter match from i that ends where a word does, as \b let it.
			j = shorterWholeMatch(s, re, i, j)
			if j < 0 {
				continue
			}
		}
		b.WriteString(s[last:i])
		b.WriteString(f(s[i:j]))
		last = j
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// wordEndAt reports that no letter or digit, in any script, follows s[:j].
func wordEndAt(s string, j int) bool {
	r, _ := utf8.DecodeRuneInString(s[j:])
	return j >= len(s) || !unicode.IsLetter(r) && !unicode.IsDigit(r)
}

// shorterWholeMatch is the end of the longest match of re that starts at i, ends before j and
// ends where a word does, or -1. A match is a display name, so the search is short.
func shorterWholeMatch(s string, re *regexp.Regexp, i, j int) int {
	for k := j - 1; k > i; k-- {
		if !wordEndAt(s, k) {
			continue
		}
		if m := re.FindStringIndex(s[i:k]); m != nil && m[0] == 0 && m[1] == k-i {
			return k
		}
	}
	return -1
}

func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

func isAlnum(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}
