package content

import (
	"regexp"
	"strings"
)

// THE PHRASE RULES: a secret given with no "=" or ":" between its name and its value, in the
// few places a tool's syntax says so. A general "name, a space, a value" rule would read prose
// ("the password is in the vault"), so each phrase is a known keyword or file format, and the
// value must still be secret-shaped for its name's tier:
//   - .netrc: "machine h login bob password pw", on one line or several;
//   - a Dockerfile's old form: "ENV API_TOKEN tok", in capitals, at the start of a line;
//   - redis.conf: "requirepass pw", "masterauth pw";
//   - Windows: "setx API_TOKEN tok";
//   - a .properties file: "db.password pw", a dotted name alone on its line with its value;
//   - SQL: "IDENTIFIED BY 'pw'" (MySQL, Oracle) and "PASSWORD 'pw'" (PostgreSQL's CREATE ROLE).

// phrase is one phrase rule. Its pattern is tried, anchored, at each trigger (or where start
// moves it); the value is group val, and the name, which decides the tier, group name (0: the
// tier is fixed).
type phrase struct {
	triggers []string
	re       *regexp.Regexp
	name     int
	val      int
	tier     tier
	// lineStart requires the match to start a line (after blanks for an indented .netrc).
	lineStart bool
	// start moves a trigger's position back to the match's start; nil: the trigger's own.
	start  func(text string, p int) int
	quoted bool // the value is quoted: it may hold blanks
	// pre, if set, must accept what comes before the match's start.
	pre func(text string, s int) bool
}

// sqlUserStatement reports whether s is in a CREATE USER or ALTER USER statement: one stands
// before it on its line, within 256 bytes. "The user is identified by username" is not.
func sqlUserStatement(text string, s int) bool {
	lo := max(0, s-256)
	if i := strings.LastIndexAny(text[lo:s], "\r\n"); i >= 0 {
		lo += i + 1
	}
	return sqlUserLead.MatchString(text[lo:s])
}

var sqlUserLead = regexp.MustCompile(`(?i)\b(?:create|alter)[ \t]+user\b`)

// queryParam reports whether s starts a query string's parameter: right after "?" or "&".
func queryParam(text string, s int) bool { return s > 0 && (text[s-1] == '?' || text[s-1] == '&') }

// callArgName reports whether a quoted name at s is the first argument of a call that sets a
// value: an opening quote right before it, "(" before that, perhaps after blanks, and a setter's
// name before the "(": define('DB_PASSWORD', ...), os.Setenv(...), props.put(...). A validator,
// a route or an assertion ("rule('password', 'required')", "assertEquals(...)") is not one.
func callArgName(text string, s int) bool {
	i := s - 1
	if i < 0 || text[i] != '"' && text[i] != '\'' {
		return false
	}
	for i--; i >= 0 && (text[i] == ' ' || text[i] == '\t'); i-- {
	}
	if i < 0 || text[i] != '(' {
		return false
	}
	e := i
	for i > 0 && e-i < 32 && (isLetter(text[i-1]) || text[i-1] == '_') {
		i--
	}
	return setterNames[strings.ToLower(text[i:e])]
}

// setterNames are the calls whose first two arguments are a name and its value.
var setterNames = map[string]bool{"define": true, "setenv": true, "putenv": true, "setdefault": true,
	"put": true, "set": true, "setproperty": true, "setitem": true, "setsecret": true}

var phrases = []phrase{
	{triggers: []string{"machine"}, val: 1, tier: tierPassword, lineStart: true,
		re: regexp.MustCompile(`(?i)^machine\s+\S+(?:\s+(?:login|account|port)\s+\S+)*\s+password\s+([^\s"']\S*)`)},
	{triggers: []string{"env "}, name: 1, val: 2, lineStart: true,
		re: regexp.MustCompile(`^ENV[ \t]+([A-Za-z_][A-Za-z0-9_]*)[ \t]+([^\s"'=]\S*)[ \t]*(?:\r?\n|$)`)},
	// A double-quoted value is taken whole, blanks and all (group val), else a bare one (val+1):
	// requirepass's bare value may still have a lone quote, clipped text's "pw with no pair.
	{triggers: []string{"requirepass", "masterauth"}, val: 1, tier: tierPassword, lineStart: true,
		re: regexp.MustCompile(`(?i)^(?:requirepass|masterauth)[ \t]+(?:"([^"\r\n]+)"|"?([^\s"]+)"?)[ \t]*(?:\r?\n|$)`)},
	{triggers: []string{"setx "}, name: 1, val: 2,
		re: regexp.MustCompile(`(?i)^setx[ \t]+([A-Za-z_][A-Za-z0-9_]*)[ \t]+(?:"([^"\r\n]+)"|([^\s"]+))`)},
	{triggers: []string{"password", "passwd", "secret", "token"}, name: 1, val: 2, lineStart: true, start: keywordStart,
		re: regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_-]*(?:\.[A-Za-z0-9_-]+)+)[ \t]+([^\s=:"']\S*)[ \t]*(?:\r?\n|$)`)},
	// MySQL 8 names the plugin first: IDENTIFIED WITH caching_sha2_password BY 'pw'.
	{triggers: []string{"identified"}, val: 1, tier: tierPassword, quoted: true,
		re: regexp.MustCompile(`(?i)^identified[ \t]+(?:with[ \t]+[A-Za-z0-9_]+[ \t]+)?by[ \t]+(?:password[ \t]+)?(?:'([^'\r\n]+)'|"([^"\r\n]+)")`)},
	// Oracle's unquoted form, in a CREATE or ALTER USER statement: IDENTIFIED BY pw, then the
	// statement's end or its next clause.
	{triggers: []string{"identified"}, val: 1, tier: tierPassword, pre: sqlUserStatement,
		re: regexp.MustCompile(`(?i)^identified[ \t]+by[ \t]+([A-Za-z][A-Za-z0-9_$#]*)(?:[ \t]*;|[ \t]+(?:default|temporary|profile|account|quota|container)\b|[ \t]*\r?\n|[ \t]*$)`)},
	{triggers: []string{"password '", `password "`}, val: 1, tier: tierPassword, quoted: true,
		re: regexp.MustCompile(`(?i)^password[ \t]+(?:'([^'\r\n]+)'|"([^"\r\n]+)")`)},
	// An Azure SAS token's signature, in a query string: URL-encoded base64 of 43 or more.
	{triggers: []string{"sig="}, val: 1, tier: tierSecret, pre: queryParam,
		re: regexp.MustCompile(`(?i)^sig=([A-Za-z0-9%+/=_-]{43,})`)},
	// A call whose first argument is a secret's name and whose second is its value:
	// define('DB_PASSWORD', 'pw'), os.Setenv("API_TOKEN", "x"), map.put("password", "pw").
	{triggers: keywordTriggers, name: 1, val: 2, quoted: true, start: keywordStart, pre: callArgName,
		re: regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_.-]*)["'][ \t]*,[ \t]*(?:"([^"\\\r\n]+)"|'([^'\\\r\n]+)')`)},
}

// phraseTriggers lists every phrase's triggers, for the prefilter; findPhrases tells them apart.
var phraseTriggers = func() []string {
	var ts []string
	for _, p := range phrases {
		ts = append(ts, p.triggers...)
	}
	return ts
}()

// findPhrases runs each phrase rule at the triggers it owns.
func findPhrases(text string, at []int, out []Edit) []Edit {
	for i := range phrases {
		out = phrases[i].find(text, at, out)
	}
	return out
}

func (p *phrase) find(text string, at []int, out []Edit) []Edit {
	covered := 0
	for _, pos := range at {
		if pos < covered || !p.owns(text, pos) {
			continue
		}
		s := pos
		if p.start != nil {
			s = p.start(text, pos)
		}
		if !boundaryBefore(text, s) || p.lineStart && !atLineStart(text, s) || p.pre != nil && !p.pre(text, s) {
			continue
		}
		m := matchAt(p.re, text, s, 512)
		if m == nil {
			continue
		}
		g := p.val
		for 2*g < len(m) && m[2*g] < 0 {
			g++ // the value's other quoting
		}
		if 2*g >= len(m) {
			continue
		}
		vs, ve := s+m[2*g], s+m[2*g+1]
		t := p.tier
		if p.name > 0 {
			t = nameTier(text[s+m[2*p.name] : s+m[2*p.name+1]])
		}
		mode := valueBare
		if p.quoted {
			mode = valueQuoted
		}
		if t != tierNone && secretShaped(t, text[vs:ve], mode) {
			out = append(out, Edit{Start: vs, End: ve, Cat: t.cat()})
			covered = s + m[1]
		}
	}
	return out
}

// owns reports whether one of p's triggers starts at pos.
func (p *phrase) owns(text string, pos int) bool {
	for _, t := range p.triggers {
		if hasPrefixFold(text[pos:], t) {
			return true
		}
	}
	return false
}

// atLineStart reports whether s starts a line, perhaps after blanks.
func atLineStart(text string, s int) bool {
	for s > 0 && (text[s-1] == ' ' || text[s-1] == '\t') {
		s--
	}
	return s == 0 || text[s-1] == '\n' || text[s-1] == '\r'
}
