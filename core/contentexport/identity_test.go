package contentexport

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/rossoctl/cortex/core/session"
)

// testIdentity knows one user and one host, so the tests do not depend on the machine.
func testIdentity() *identity {
	idn, _ := newIdentity(newPseudonyms(), IdentityConfig{Users: []string{"ALICEJOHNSON"}, Hosts: []string{"DESKTOP-K4F2TKRP"}, ListDir: noListsDir})
	return idn
}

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

func TestIdentity_HomePathsInEverySpelling(t *testing.T) {
	idn := testIdentity()
	for _, in := range []string{
		`{"cwd":"C:\\Users\\ALICEJOHNSON\\work\\repo"}`,
		`{"cwd":"C:/Users/ALICEJOHNSON/work"}`,
		`{"x":"{\"p\":\"C:\\\\Users\\\\ALICEJOHNSON\\\\a\"}"}`,
		`{"u":"file:///C%3A%5CUsers%5CALICEJOHNSON%5Ca"}`,
		`{"p":"/home/bob/src","q":"/Users/carol.smith/Library"}`,
		`{"tmp":"C:\\Users\\ALICEJ~1\\AppData\\Local\\Temp"}`,
	} {
		counts := map[string]int{}
		out := idn.apply([]byte(in), counts)
		if !json.Valid(out) || counts["user"] == 0 {
			t.Errorf("%s -> %s (%v)", in, out, counts)
		}
		for _, name := range []string{"ALICEJOHNSON", "ALICEJ~1", "/bob/", "carol.smith"} {
			if bytes.Contains(bytes.ToLower(out), bytes.ToLower([]byte(name))) {
				t.Errorf("%s -> %s: %q survived", in, out, name)
			}
		}
		if !bytes.Contains(out, []byte("Users")) && !bytes.Contains(out, []byte("home")) {
			t.Errorf("%s -> %s: the path lost its shape", in, out)
		}
	}
	// The shared folders stay.
	in := `{"p":"C:\\Users\\Public\\Documents"}`
	if out := idn.apply([]byte(in), map[string]int{}); string(out) != in {
		t.Errorf("%s changed: %s", in, out)
	}
}

// From the review of the rebase: a Windows account whose name has a space. The home rule ends a
// folder at the space, so read first it left the surname ("C:\Users\user-… Doe\") and the users
// rule no longer saw the whole name, which then took a second pseudonym in prose.
func TestIdentity_ASpacedWindowsAccount(t *testing.T) {
	for _, c := range []struct{ user, in, leak string }{
		{"Jane Doe", `{"cwd":"C:\\Users\\Jane Doe\\notes","m":"Jane Doe wrote"}`, "Doe"},
		{"Jane Doe", `{"x":"{\"p\":\"C:\\\\Users\\\\Jane Doe\\\\src\"}"}`, "Doe"},
		{"Jane Doe", `{"cwd":"C:/Users/Jane Doe/work"}`, "Doe"},
		{"Bo Li", `{"cwd":"C:\\Users\\Bo Li\\notes"}`, "Li\\"},
	} {
		idn := identityFor(t, nil, IdentityConfig{Users: []string{c.user}, Names: strings.Fields(c.user)})
		out := string(idn.apply([]byte(c.in), map[string]int{}))
		if strings.Contains(out, c.leak) || !json.Valid([]byte(out)) {
			t.Errorf("%s -> %s: %q survived", c.in, out, c.leak)
		}
		if p := idn.userName(c.user); strings.Contains(c.in, "wrote") && strings.Count(out, p) != 2 {
			t.Errorf("%s -> %s: want %s in the path and in prose", c.in, out, p)
		}
	}
	// From the review of that fix: with every account name read before the home rule, an account
	// named "home" took the root of "/home/bobsmith/" and the home rule no longer saw bobsmith;
	// and a folder merely shaped like a pseudonym was kept as if it were one.
	for _, c := range []struct{ user, in, leak string }{
		{"home", `{"cwd":"/home/bobsmith/src"}`, "bobsmith"},
		{"users", `{"cwd":"C:\\Users\\bobsmith\\src"}`, "bobsmith"},
		{"nobodyhere", `{"cwd":"/home/user-deadbeef/src"}`, "deadbeef"},
	} {
		idn := identityFor(t, nil, IdentityConfig{Users: []string{c.user}})
		if out := string(idn.apply([]byte(c.in), map[string]int{})); strings.Contains(out, c.leak) {
			t.Errorf("%s (user %q) -> %s: %q survived", c.in, c.user, out, c.leak)
		}
	}
}

// From the bot review: a user or host name that is all hex ("ed", "abc", "1234", "cafe") gave a
// pseudonym of its own short length, and its 8-digit prefix panicked; a user name whose 6th byte
// falls inside a letter ("Nicolás") made the 8.3 short-name pattern invalid UTF-8, and its
// MustCompile panicked. Both before any line was written.
func TestIdentity_ShortHexAndAccentedNamesDoNotPanic(t *testing.T) {
	for _, in := range []string{`{"p":"/home/ed/src"}`, `{"p":"/home/abc/x"}`, `{"p":"C:\\Users\\dad\\x"}`, `{"p":"/home/1234/x"}`} {
		counts := map[string]int{}
		out := testIdentity().apply([]byte(in), counts)
		if !json.Valid(out) || counts["user"] == 0 || !bytes.Contains(out, []byte("user-")) {
			t.Errorf("%s -> %s (%v)", in, out, counts)
		}
	}
	idn := identityFor(t, nil, IdentityConfig{Users: []string{"Nicolás", "Kristóf"}, Hosts: []string{"cafe", "abc123"}})
	in := `{"p":"/home/Nicolás/x","q":"C:\\Users\\Kristóf\\y","h":"built on cafe and abc123"}`
	out := string(idn.apply([]byte(in), map[string]int{}))
	// A hex host ("cafe") can occur inside a pseudonym's 8 hex digits by chance, so the
	// pseudonyms are taken out before looking for what survived (from the CodeRabbit review).
	rest := pseudonymRe.ReplaceAllString(out, "")
	for _, name := range []string{"Nicolás", "Kristóf", "cafe", "abc123"} {
		if strings.Contains(rest, name) {
			t.Errorf("%s -> %s: %q survived", in, out, name)
		}
	}
	if strings.Count(out, "host-") != 2 {
		t.Errorf("%s -> %s: want two host- pseudonyms", in, out)
	}
}

// pseudonymRe is a user or host pseudonym, as userName and hostName write them.
var pseudonymRe = regexp.MustCompile(`(?:user|host)-[0-9a-f]{8}`)

// From the bot review: the account's own display name was kept in two common shapes. A word that
// starts with a non-ASCII capital ("Øystein", "Łukasz") was skipped, so with one word left no full
// name was built either; and a Windows "Last, First" display name kept its comma in the surname.
func TestIdentity_DisplayNamesInEveryScriptAndOrder(t *testing.T) {
	for _, c := range []struct {
		display string
		in      string
		gone    []string
	}{
		{"Øystein Ödegaard", `{"t":"Øystein Ödegaard; Øystein said"}`, []string{"Øystein", "Ödegaard"}},
		{"Łukasz Kowalski", `{"t":"Łukasz Kowalski; Łukasz said"}`, []string{"Łukasz", "Kowalski"}},
		{"Levi, Dana", `{"t":"Dana Levi wrote; ask Levi."}`, []string{"Levi", "Dana"}},
		{"Ödegaard, Øystein", `{"t":"\"Øystein Ödegaard\" wrote"}`, []string{"Øystein", "Ödegaard"}},
		// From the next review: a hyphenated given name is one word, kept whole, and a name in a
		// script without case is taken without a capital, and from two letters.
		{"Li-Wei Chen", `{"t":"Li-Wei Chen wrote; ask Li-Wei"}`, []string{"Li-Wei", "Chen"}},
		{"Jean-Luc Picard", `{"t":"Jean-Luc Picard wrote; ask Jean-Luc"}`, []string{"Jean", "Luc", "Picard"}},
		{"מיכל יעקבי", `{"t":"מיכל יעקבי wrote this; ask מיכל"}`, []string{"מיכל", "יעקבי"}},
		{"محمد أحمد", `{"t":"محمد أحمد wrote this"}`, []string{"محمد", "أحمد"}},
		{"김민준", `{"t":"김민준 wrote this"}`, []string{"김민준"}},
		{"王小明", `{"t":"王小明 wrote this"}`, []string{"王小明"}},
		// From the third review: a capitalized word of 2 or 3 letters counts beside the rest of
		// the name, and a full name followed by a longer word is matched short of it.
		{"Amy Lee", `{"t":"Amy Lee wrote"}`, []string{"Amy", "Lee"}},
		{"Bo Li", `{"t":"Bo Li wrote"}`, []string{"Bo Li"}},
		{"Tom Smith", `{"t":"Tom Smith wrote"}`, []string{"Tom", "Smith"}},
		{"Min-Jun Kim", `{"t":"Min-Jun Kim wrote"}`, []string{"Min-Jun", "Kim"}},
		{"Mark Page", `{"t":"Mark Page Marketing report"}`, []string{"Mark Page"}},
	} {
		idn := identityFor(t, nil, IdentityConfig{Names: strings.Fields(c.display)})
		counts := map[string]int{}
		out := string(idn.apply([]byte(c.in), counts))
		rest := pseudonymRe.ReplaceAllString(out, "")
		for _, w := range c.gone {
			if strings.Contains(rest, w) {
				t.Errorf("display %q: %s -> %s: %q survived (%v)", c.display, c.in, out, w, counts)
			}
		}
		if !json.Valid([]byte(out)) {
			t.Errorf("display %q: %s -> invalid JSON %s", c.display, c.in, out)
		}
	}
}

// A short name word alone is kept: "Amy" without "Lee" is not taken for the person, and a longer
// word the full name ran into keeps its letters.
func TestIdentity_ShortNameWordsOnlyBesideTheRest(t *testing.T) {
	idn := identityFor(t, nil, IdentityConfig{Names: []string{"Amy", "Lee"}})
	in := `{"t":"ask Amy about it; Lee Street"}`
	if out := string(idn.apply([]byte(in), map[string]int{})); out != in {
		t.Errorf("%s -> %s: a short word alone was replaced", in, out)
	}
	idn = identityFor(t, nil, IdentityConfig{Names: []string{"Mark", "Page"}})
	out := string(idn.apply([]byte(`{"t":"Mark Page Marketing report"}`), map[string]int{}))
	if !strings.Contains(out, " Marketing report") {
		t.Errorf("the longer word lost letters: %s", out)
	}
}

func TestIdentity_UserAndHostAsWordsAndEmails(t *testing.T) {
	idn := testIdentity()
	in := `{"t":"owner AzureAD+ALICEJOHNSON on DESKTOP-K4F2TKRP\nalicejohnson's repo, mail alice.j@corp.example.net or me@us.ibm.com; Co-Authored-By: Claude <noreply@anthropic.com>; see git@github.ibm.com:org/repo and https://w3.ibm.com/x"}`
	counts := map[string]int{}
	out := idn.apply([]byte(in), counts)
	if !json.Valid(out) {
		t.Fatalf("invalid JSON: %s", out)
	}
	for _, gone := range []string{"alicejohnson", "K4F2TKRP", "alice.j@", "me@us.ibm.com", "github.ibm.com", "w3.ibm.com"} {
		if bytes.Contains(bytes.ToLower(out), bytes.ToLower([]byte(gone))) {
			t.Errorf("%q survived: %s", gone, out)
		}
	}
	if !bytes.Contains(out, []byte("noreply@anthropic.com")) || !bytes.Contains(out, []byte(`\n`)) {
		t.Errorf("the vendor address or the escape was changed: %s", out)
	}
	// Three addresses: the two mails, and git@github.ibm.com, an address too.
	if counts["user"] == 0 || counts["host"] == 0 || counts["email"] != 3 {
		t.Errorf("counts = %v", counts)
	}
}

// The display name's words are replaced where written as a name, and nowhere else.
func TestIdentity_DisplayNameWords(t *testing.T) {
	// "ALICE" as a directory stores it: matched as "Alice" in prose too.
	idn, _ := newIdentity(newPseudonyms(), IdentityConfig{Users: []string{"ALICEJOHNSON"}, Hosts: []string{"x"}, Names: []string{"ALICE", "Grace", "Al"}, ListDir: noListsDir})
	in := `{"t":"Alice decides.\nAlice's PR; grace period; Graceful; Al Gore; Grace said so"}`
	out := string(idn.apply([]byte(in), map[string]int{}))
	for _, gone := range []string{"Alice"} {
		if strings.Contains(out, gone) {
			t.Errorf("%q survived: %s", gone, out)
		}
	}
	// "Grace" is also a word: alone it is kept, beside the rest of the name it is not
	// (TestIdentity_NamesThatAreWords).
	for _, kept := range []string{"grace period", "Graceful", "Al Gore", `\n`, "Grace said"} {
		if !strings.Contains(out, kept) {
			t.Errorf("%q was changed: %s", kept, out)
		}
	}
}

// A short or common user name is replaced only as a whole word, so it does not eat other words.
func TestIdentity_ShortNamesAsWholeWords(t *testing.T) {
	idn, _ := newIdentity(newPseudonyms(), IdentityConfig{Users: []string{"dan", "root"}, Hosts: []string{"x"}, ListDir: noListsDir})
	in := `{"t":"dan ran danger.go as root"}`
	out := string(idn.apply([]byte(in), map[string]int{}))
	if strings.Contains(out, "dan ") || !strings.Contains(out, "danger.go") || !strings.Contains(out, "as root") {
		t.Errorf("%s -> %s", in, out)
	}
}

// A thinking block the identity rules changed is marked too, as one a secret changed is: its
// signature no longer matches (from the hostile review: the marks were counted before them). In a
// request, a JSON response and a stream.
func TestWrite_ThinkingTheIdentityRulesChangedIsMarked(t *testing.T) {
	thinking := `{"type":"thinking","thinking":"I will read /home/bobsmith/notes.txt","signature":"EqQB"}`
	stream := "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"read /home/bobsmith/notes.txt\"}}\n\n"
	a := withArchive(t, func(s *session.Store) {
		call(s, sessA, "r1", `{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[`+thinking+`]}]}`,
			`{"content":[`+thinking+`]}`)
		call(s, sessA, "r2", `{"messages":[]}`, stream)
	})
	var out bytes.Buffer
	st, err := Write(a, &out, Filter{Sessions: []string{sessA}, Identity: IdentityConfig{Users: []string{"bobsmith"}, ListDir: noListsDir}})
	if err != nil {
		t.Fatal(err)
	}
	var lines []Line
	for _, l := range bytes.Split(bytes.TrimSpace(out.Bytes()), []byte("\n")) {
		var line Line
		if err := json.Unmarshal(l, &line); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, line)
	}
	if bytes.Contains(out.Bytes(), []byte("bobsmith")) || len(lines) != 2 {
		t.Fatalf("leaked, or lines lost: %s", out.Bytes())
	}
	if rt := lines[0].Cortex.RedactedThinking; rt == nil || strings.Join(rt.Request, ",") != "messages.1.content.0" || rt.Response != 1 {
		t.Errorf("request and JSON response: %+v", rt)
	}
	if rt := lines[1].Cortex.RedactedThinking; rt == nil || rt.Response != 1 {
		t.Errorf("stream: %+v", rt)
	}
	if st.ThinkingRedacted != 3 {
		t.Errorf("stats: %d, want 3", st.ThinkingRedacted)
	}
}

// A first name that is also a common word is replaced only beside the rest of the name, as a path
// segment, or in an email; alone at a sentence's start it is the word (from the hostile review).
func TestIdentity_NamesThatAreWords(t *testing.T) {
	id := identityFor(t, nil, IdentityConfig{Names: []string{"Mark", "Levi"}, Users: []string{"mlevi"}})
	in := "Will this work? Mark the test as flaky. Mark Levi wrote it; so did Levi, Mark. See /docs/Mark/notes and mark.levi@corp-mail.org"
	out := string(id.apply([]byte(in), map[string]int{}))
	if !strings.HasPrefix(out, "Will this work? Mark the test as flaky. user-") {
		t.Errorf("the word was replaced: %q", out)
	}
	if strings.Contains(out, "Levi") || strings.Count(out, "Mark") != 1 || strings.Contains(out, "mark.levi") {
		t.Errorf("the name was kept: %q", out)
	}
	// From the re-check: a middle initial, and the word in lowercase or as a whole value.
	if out := string(id.apply([]byte("by Mark J. Levi"), map[string]int{})); strings.Contains(out, "Mark") || strings.Contains(out, "Levi") {
		t.Errorf("middle initial: %q", out)
	}
	id2 := identityFor(t, nil, IdentityConfig{Names: []string{"Will", "Page"}, Users: []string{"wpage"}})
	in2 := `{"type":"page","action":"Will","argv":["git","notes","page"],"p":"app/page/index.tsx","m":"this will page the on-call"}`
	if out := string(id2.applyBody([]byte(in2), map[string]int{})); out != in2 {
		t.Errorf("the words were replaced:\n%s\n-> %s", in2, out)
	}
}

// A person named for a container account's word (Dev, Jenkins) is still matched by name (from the
// re-check).
func TestIdentity_PeopleNamedLikeAccounts(t *testing.T) {
	id := identityFor(t, nil, IdentityConfig{Names: []string{"Devon", "Jenkins"}, Users: []string{"dj"}})
	if out := string(id.apply([]byte("Jenkins approved; ask Devon Jenkins."), map[string]int{})); strings.Contains(out, "Jenkins") {
		t.Errorf("the name was kept: %q", out)
	}
}

// A container's account named for an ordinary word is not replaced as a word; its home path
// still is (from the hostile review).
func TestIdentity_ContainerAccountsAreWords(t *testing.T) {
	for _, u := range []string{"node", "vscode", "dev", "app"} {
		id := identityFor(t, nil, IdentityConfig{Users: []string{u}})
		in := "run node index.js; see node_modules, .vscode/settings.json, the dev server and app.py in /home/" + u + "/src"
		out := string(id.apply([]byte(in), map[string]int{}))
		if !strings.HasPrefix(out, "run node index.js; see node_modules, .vscode/settings.json, the dev server and app.py in ") ||
			strings.Contains(out, "/home/"+u+"/") {
			t.Errorf("user %q: %q", u, out)
		}
	}
}

// Through the export, by default: the user's name is in no line, in the request or the
// streamed response, and every line is valid JSON. The raw export keeps it.
func TestWrite_IdentityRedactedByDefault(t *testing.T) {
	a := withArchive(t, func(s *session.Store) {
		call(s, sessA, "r1", `{"system":"cwd: C:\\Users\\ALICEJOHNSON\\repo","messages":[{"role":"user","content":"hi from DESKTOP-K4F2TKRP"}]}`,
			"event: content_block_delta\ndata: {\"delta\":{\"text\":\"wrote /home/ALICEJOHNSON/a.txt\"}}\n\n")
	})
	cfg := IdentityConfig{Users: []string{"ALICEJOHNSON"}, Hosts: []string{"DESKTOP-K4F2TKRP"}, ListDir: noListsDir}
	for _, raw := range []bool{false, true} {
		var out bytes.Buffer
		if _, err := Write(a, &out, Filter{Sessions: []string{sessA}, Raw: raw, Identity: cfg}); err != nil {
			t.Fatal(err)
		}
		has := bytes.Contains(bytes.ToLower(out.Bytes()), []byte("alicejohnson")) || bytes.Contains(out.Bytes(), []byte("K4F2TKRP"))
		if has != raw {
			t.Errorf("raw=%v: the identity is there: %v\n%s", raw, has, out.Bytes())
		}
		for _, l := range bytes.Split(bytes.TrimSpace(out.Bytes()), []byte("\n")) {
			if !json.Valid(l) {
				t.Errorf("raw=%v: invalid line %s", raw, l)
			}
		}
	}
}

// Keys name paths too (~/.claude.json keys its projects by path), so they go through the rules
// and stay unique (from the light check).
func TestIdentity_JSONKeys(t *testing.T) {
	id := identityFor(t, nil, IdentityConfig{Users: []string{"bobsmith"}, Names: []string{"Dana", "Levi"}, Hosts: []string{"x"}})
	in := `{"projects":{"C:\\Users\\bobsmith\\src\\x":{}},"Dana Levi":1,"build.lab.ibm.com":2}`
	out := string(id.applyBody([]byte(in), map[string]int{}))
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil || len(got) != 3 {
		t.Fatalf("not valid, or keys lost: %v %s", err, out)
	}
	for _, gone := range []string{"bobsmith", "Dana", "Levi", "build.lab"} {
		if strings.Contains(out, gone) {
			t.Errorf("%q kept: %s", gone, out)
		}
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
// on its own: an argv and a Kubernetes env entry with a home path.
func TestIdentity_ArgvAndNameValuePairs(t *testing.T) {
	id := identityFor(t, nil, IdentityConfig{Users: []string{"bobsmith"}, HostSuffixes: []string{}})
	for _, in := range []string{
		`{"command":["cp","/home/bobsmith/src/x","/tmp/y"]}`,
		`{"args":["--config","C:\\Users\\bobsmith\\.kube\\config"]}`,
		`{"env":[{"name":"HOME","value":"/home/bobsmith"}]}`,
		`{"env":[{"name":"DB_PASSWORD","value":"/home/bobsmith/.pw"}]}`,
		// With a blank or an empty element beside it (from the re-check).
		`{"command":["cat","/home/bobsmith/notes and more.txt",""]}`,
	} {
		out := string(id.applyBody([]byte(in), map[string]int{}))
		if !json.Valid([]byte(out)) {
			t.Errorf("not valid: %s", out)
		}
		if strings.Contains(out, "bobsmith") {
			t.Errorf("kept:\n%s\n-> %s", in, out)
		}
	}
}

// A value the stream cut across deltas is seen whole: an email cut mid-word, a home path, a
// streamed tool call's path (from the hostile review). The stream's lines and framing stay.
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
		tool(`{"path":"/home/bo`) + tool(`bsmith/src/x"}`),
		text("Mail ali") + text("ce@corp-mail.org today"),
		text(`see C:\Users\bo`) + text(`bsmith\x and /home/bob`) + text("smith/y"),
		// Two values far apart in one block (from the re-check).
		text("Mail ali") + text("ce@corp-mail.org. "+strings.Repeat("more prose ", 140)) + text("see /home/bo") + text("bsmith/y"),
	} {
		out := string(id.applyBody([]byte(in), map[string]int{}))
		for _, gone := range []string{"bobsmith", "smith", "ali", "ce@corp"} {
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
