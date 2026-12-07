package content

import (
	"math"
	"regexp"
	"strings"
	"unicode"
)

// THE KEYWORD RULE: a secret-named key assigned a secret-shaped value, in text ("password=x",
// "AWS_SECRET_ACCESS_KEY: x", `"client_secret": "x"`, `\"token\":\"x\"` in JSON inside a JSON
// string), or a value whose JSON key the caller passes (Context.Key). Only the value is
// replaced; the key and the quotes stay.
//
// The name decides the tier, and the tier how secret-shaped the value must be:
//   - password names (password, passwd, pwd, pass, passphrase): 6 or more characters, no entropy
//     floor, since a human-chosen password has little;
//   - secret names (secret, token, credential, auth, cookie, api key, access key, ...): a value
//     shaped like a generated token (see tokenShaped), or a UUID;
//   - names whose only secret word is "key" (cache_key, Idempotency-Key): a token-shaped value
//     of 20 or more characters with no ":" or "."; hex and UUIDs are kept, as hashes and ids.
//
// Every tier keeps placeholders, references and known ids: "${DB_PASSWORD}", "changeme",
// "self.password", "/home/user", tool-use and message ids.

// keywordTriggers are the words a secret name holds, lowercase. A name is found from one of its
// words, then classified whole.
var keywordTriggers = []string{"pass", "pwd", "secret", "token", "credential", "auth", "cookie", "key",
	// The names namedSecret checks, which hold none of the words above.
	"sessionid", "sessid", "connect.sid", "mnemonic", "seed", "recovery"}

// valueChars is a bare value's character: no whitespace, quote, backtick, backslash, or the
// punctuation that ends a value in JSON, code, a shell or a query string.
const valueChars = "[^\\s'\"`,;&(){}\\[\\]<>\\\\]"

// keywordPattern is a name, an optional closing quote (straight or escaped), an assignment
// (":", "=", ":=" or "=>") on the same line, and the value: escaped-double-quoted,
// double-quoted, single-quoted or bare. RE2 has no backreference to match a closing quote to its
// opening one, so the four quotings are four alternatives; the value is group 2, 3, 4 or 5. A
// quoted value runs to its closing quote, spaces and punctuation included; it cannot hold a
// backslash or a line break, so it cannot run out of its JSON string. JSON's "\n", "\r" and "\t"
// escapes may stand at either end inside the quotes (a value copied with its newline, in a raw
// body): they are outside the value, and kept. Group 6 is a value in braces, kept whole: ODBC's
// "PWD={p@ss;word}". It holds no quote, so JSON's "password":{"value":...} is not one. A quoted
// name may close a subscript ("]") before the assignment: os.environ["API_TOKEN"] = "x",
// $config['db_password'] = 'x'. The name may end in one "@" word: DB_PASS_1@PRIMARY=x.
var keywordPattern = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_.-]*(?:@[A-Za-z0-9_-]+)?)(?:\\?["']\]?)?[ \t]*(?::=|=>|[:=]|\x{FF1A})[ \t]*` +
	`(?:\\"([^"\\\r\n]+)\\"|"` + jsonBreaks + `([^"\\\r\n]+)` + jsonBreaks + `"|'` + jsonBreaks + `([^'\\\r\n]+)` + jsonBreaks + `'|(` +
	valueChars + `+)|(\{[^{}"'\\\r\n]+\}))`)

// jsonBreaks is any run of JSON's line-break and tab escapes.
const jsonBreaks = `(?:\\[nrt])*`

type tier int

const (
	tierNone tier = iota
	tierKey
	tierSecret
	tierPassword
)

func (t tier) cat() string {
	if t == tierPassword {
		return catPassword
	}
	return catSecretValue
}

// valueMode is how a value was found, which decides whether it may hold spaces.
type valueMode int

const (
	valueBare   valueMode = iota // an unquoted value in text
	valueQuoted                  // a quoted value in text
	valueKeyed                   // a whole JSON value under a key the caller named
)

var (
	// The plurals that name secrets are listed too ("passwords", "api_keys"), but not "tokens":
	// in model traffic that is a count (max_tokens, prompt_tokens).
	passwordWords = set("password", "passwd", "pwd", "pass", "passphrase", "passcode",
		"passwords", "passwds", "passphrases", "passcodes")
	secretWords = set("secret", "secrets", "token", "credential", "credentials", "auth", "authorization", "cookie",
		"bearer", "apikey", "accesskey", "privatekey", "secretkey", "signingkey", "masterkey", "encryptionkey",
		"apikeys", "accesskeys", "privatekeys", "secretkeys", "signingkeys",
		// The names of a symmetric key: their hex is a key, not a hash.
		"hmackey", "aeskey", "deskey", "cipherkey", "cryptokey", "symmetrickey", "jwtkey")
	// secretSuffixes classify a one-word name such as "authtoken" or "dbpassword".
	secretSuffixes   = []string{"token", "secret", "apikey"}
	passwordSuffixes = []string{"password", "passwd"}
	// modifierWords, as a name's last word, make it a name about a secret, not of one:
	// password_policy, password_min_length, token_type, token_endpoint, secret_name.
	modifierWords = set("policy", "policies", "length", "len", "min", "max", "minimum", "maximum",
		"enabled", "enable", "disabled", "required", "require", "reset", "expiry", "expires", "expiration",
		"expired", "strength", "hint", "hints", "rule", "rules", "regex", "pattern", "complexity", "history",
		"age", "lifetime", "ttl", "field", "label", "prompt", "placeholder", "type", "types", "kind", "mode",
		"format", "file", "path", "dir", "env", "var", "variable", "name", "names", "ref", "url", "uri",
		"endpoint", "endpoints", "count", "attempts", "retries", "timeout", "scope", "scopes", "provider",
		"issuer", "audience", "version", "changed", "change", "updated", "created", "at", "date", "time",
		"status", "valid", "validation", "validator")
)

func set(words ...string) map[string]bool {
	m := make(map[string]bool, len(words))
	for _, w := range words {
		m[w] = true
	}
	return m
}

// nameTier classifies a name by its words: split at "_", "-" and "." and at case changes
// (apiKey, APIKey), case folded. Two adjacent words count as one too ("api", "key" is apikey).
// Only whole words count: "pass" is a password word, but "passport", "bypass" and "compass"
// are not. "signature" is not a secret word: a model's thinking signature is not the user's
// secret.
//
// A name whose last word is a modifier is about the secret, not the secret itself
// (password_policy, password_min_length): it loses the password tier's no-entropy rule and is
// checked as a secret name, so "strong" or "12" is kept but a generated token still is not.
func nameTier(name string) tier {
	parts := splitName(name)
	// In capitals, an environment variable's name: DB_PASS1 and PASS2 are passwords, though a
	// lowercase pass1 is a compiler pass.
	// "pass" right before "@" or "^" and a number or "k" is the eval metric's spelling (pass@k,
	// tau-bench's pass^k), never an environment variable's, so the capitals rule does not apply
	// to it: PASS@K is the metric. An "@" elsewhere does not count: DB_PASS_1@PRIMARY is a
	// password's name.
	metric := passMetricSpelling.MatchString(name)
	atWord := !metric && passAtWord.MatchString(name)
	t := wordTier(parts, strings.ToUpper(name) == name && !metric, metric, atWord)
	// The word after "pass@" names a host or a role (pass@count=<pw>), not what the name is about.
	if t == tierPassword && len(parts) > 1 && modifierWords[parts[len(parts)-1]] && !atWord {
		return tierSecret
	}
	// A digest's or a version's name (token_hash, TOKEN_SHA256, secret_version, auth_commit)
	// holds hex that is no key: it is checked as a key's name, which keeps hex and still takes a
	// long generated token.
	if t == tierSecret && len(parts) > 1 && digestWords[parts[len(parts)-1]] {
		return tierKey
	}
	return t
}

// wordSecretOwners are the words before "secret" in the names of an application's own signing or
// encryption secret (JWT_SECRET, SESSION_SECRET, NEXTAUTH_SECRET), under which a value of words
// is a chosen secret (wordMadeSecret).
var wordSecretOwners = set("jwt", "session", "client", "cookie", "signing", "webhook", "app", "application",
	"shared", "consumer", "oauth", "auth", "nextauth", "hmac", "encryption", "api", "token", "csrf", "flask",
	"django", "rails", "express", "master", "refresh", "access", "cron", "admin", "payload")

// ownedSecretName reports that name is an application's own secret's: "secret" after one of
// wordSecretOwners (JWT_SECRET, session_secret), the names wordMadeSecret reads words under.
func ownedSecretName(name string) bool {
	parts := splitName(name)
	return len(parts) >= 2 && parts[len(parts)-1] == "secret" && wordSecretOwners[parts[len(parts)-2]]
}

// digestWords, as a secret name's last word, name a digest, an id or a version of the secret,
// not the secret itself.
var digestWords = set("hash", "hashes", "hashed", "sha", "sha1", "sha256", "sha384", "sha512", "md5", "checksum",
	"digest", "fingerprint", "commit", "etag", "rev", "revision", "version")

// wordTier is the highest tier any word of the name, or two adjacent words, gives. A secret
// word's trailing digits do not count: password2, token1, api_key2 (a letter-to-digit change does
// not split a name). "pass" and "auth" keep theirs (pass1 is a compiler pass, auth0 a company),
// except "pass" in a name in capitals (envName: DB_PASS1).
func wordTier(parts []string, envName, at, atWord bool) tier {
	t := tierNone
	for i, p := range parts {
		// "pass" before a metric's word is a test's outcome or a rate, not a password: "Pass
		// Rate", "Pass/Fail", pass_count, pass_at_1. Before a number or "k" only in the eval
		// metric's own spelling, with "@" or "^" (at: pass@1, pass@k, pass^k, PASS@K):
		// db_pass_1, smtp_pass_2 and pass_k are passwords, as DB_PASS_1 is. Not where "pass" and
		// the word are joined by "@" (atWord: pass@rate=<pw>): that is a password for one of
		// several hosts, as PASS@PRIMARY is, and no metric's spelling.
		if p == "pass" && i+1 < len(parts) && (at && (isDigits(parts[i+1]) || parts[i+1] == "k" || parts[i+1] == "n") || passMetricWords[parts[i+1]] && !atWord) {
			continue
		}
		words := []string{p}
		if i+1 < len(parts) {
			words = append(words, p+parts[i+1])
		}
		for _, w := range words {
			if d := strings.TrimRight(w, "0123456789"); d != w && (d != "pass" || envName) && d != "auth" {
				w = d
			}
			switch {
			case passwordWords[w] || hasSuffixAny(w, passwordSuffixes):
				return tierPassword
			case secretWords[w] || hasSuffixAny(w, secretSuffixes):
				t = tierSecret
			case w == "key" && t < tierKey:
				t = tierKey
			}
		}
	}
	return t
}

// passMetricSpelling is the eval metric's own spelling in a name: pass@1, pass@k, pass@N (best of N), pass^8.
var passMetricSpelling = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])pass[@^](?:[0-9]+|k|n)(?:[^a-z0-9]|$)`)

// passAtWord is "pass", an "@" and a word in a name: pass@rate, PASS@PRIMARY.
var passAtWord = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])pass@[a-z]`)

// passMetricWords after "pass" make it a test's outcome or a rate, not a password. Not "through":
// pass_through can name a password passed on (PASS_THROUGH too), so it is read as one.
var passMetricWords = set("rate", "rates", "fail", "failed", "count", "counts", "at")

func isDigits(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

func hasSuffixAny(w string, suffixes []string) bool {
	for _, s := range suffixes {
		if strings.HasSuffix(w, s) {
			return true
		}
	}
	return false
}

// splitName splits a name into lowercase words: at any ASCII byte that is not a letter or a
// digit ("_", "-", ".", a space: "API Key", "Root Pass" are names too, as JSON keys and in
// headers), and at case changes.
func splitName(name string) []string {
	// Unicode spaces (a no-break space, U+3000) split a name as a space does.
	if strings.IndexFunc(name, func(r rune) bool { return r >= 0x80 && unicode.IsSpace(r) }) >= 0 {
		name = strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) {
				return ' '
			}
			return r
		}, name)
	}
	var parts []string
	start := 0
	flush := func(end int) {
		if end > start {
			parts = append(parts, strings.ToLower(name[start:end]))
		}
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c < 0x80 && !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			flush(i)
			start = i + 1
			continue
		}
		if i > start && c >= 'A' && c <= 'Z' {
			prev := name[i-1]
			nextLower := i+1 < len(name) && name[i+1] >= 'a' && name[i+1] <= 'z'
			if prev >= 'a' && prev <= 'z' || prev >= '0' && prev <= '9' || (prev >= 'A' && prev <= 'Z' && nextLower) {
				flush(i)
				start = i
			}
		}
	}
	flush(len(name))
	return parts
}

// keywordStart moves back from a name's word at p to the start of the name.
func keywordStart(text string, p int) int {
	s := p
	for s > 0 && p-s < 64 && isNameByte(text[s-1]) {
		s--
	}
	for s < p && !(isLetter(text[s]) || text[s] == '_') {
		s++
	}
	return s
}

func isNameByte(c byte) bool { return isTokenByte(c) || c == '.' }

// atWordEnd is the end of an "@" and a word after a name that ends at end, where an assignment
// follows them, or end: DB_PASS_1@PRIMARY=..., a password for one of several hosts, is one name,
// as JSON reads it as a key. The word has no dot, so an address (pass@example.com: ...) is not a
// name. Nor is the eval metric (passMetricAt). keywordPattern and RedactCutKey's
// assignmentAtEnd take the same "@" word.
func atWordEnd(text string, end int) int {
	if end >= len(text) || text[end] != '@' {
		return end
	}
	e := end + 1
	for e < len(text) && e-end <= 64 && isTokenByte(text[e]) {
		e++
	}
	if e == end+1 || !assignmentAt(text, e) {
		return end
	}
	s := end
	for s > 0 && end-s < 64 && isNameByte(text[s-1]) {
		s--
	}
	if passMetricAt(text[s:e], assignmentByte(text, e)) {
		return end
	}
	return e
}

// passMetricAt reports whether name, "pass", an "@" and a word, assigned with op, is the eval
// metric and not a password's name: pass@1, pass@k, pass@n whatever follows, and any "pass@word"
// given with ":" (PASS@ONE: <model>, pass@sample: <run>). "PASS@PRIMARY=<pw>", an environment
// line, is a password's.
func passMetricAt(name string, op byte) bool {
	w, ok := strings.CutPrefix(strings.ToLower(name), "pass@")
	if !ok {
		return false
	}
	return isDigits(w) || w == "k" || w == "n" || op != '='
}

// assignmentByte is the assignment's first byte after a name ending at i (as assignmentAt reads
// it), or 0.
func assignmentByte(text string, i int) byte {
	if i < len(text) && text[i] == '\\' {
		i++
	}
	if i < len(text) && (text[i] == '"' || text[i] == '\'') {
		i++
	}
	for i < len(text) && (text[i] == ' ' || text[i] == '\t') {
		i++
	}
	if i < len(text) {
		return text[i]
	}
	return 0
}

// rescanBudgetPer is how many times its own length a run of rescanned text may be scanned
// again (findKeywords): enough for URLs nested 4 deep.
const rescanBudgetPer = 4

// rescanBudgetFloor is added to each new run's budget, so a short run (a URL glued to a few
// "key=?" or many sibling redirect parameters) is not cut short. Runs are at least longRejected
// bytes, so the floors add at most 16 times the text.
const rescanBudgetFloor = 4 << 10

// findKeywords runs the keyword rule at each trigger position (sorted).
func findKeywords(text string, at []int, out []Edit) []Edit {
	covered, nameRunEnd := 0, -1
	// The query-string override below sends a long rejected value back to be scanned again from
	// its "?". Without a bound, "key=?" repeated makes every trigger's value run to the end of
	// the text and be rescanned: quadratic. So each run of rescanned text (from a value's start
	// to the furthest value end reached from it, runEnd) has a budget of rescanBudgetPer times
	// its length: the rescans cost at most that many times the text, and a run cannot use up
	// another's, so junk early in the text does not turn the rescan off for a later URL.
	runEnd, rescanBudget := -1, 0
	for _, p := range at {
		if p < covered || p < nameRunEnd {
			continue // inside an accepted or long value, or another word of the same name
		}
		// The name's end, and a cheap test for an assignment after it, before the pattern
		// runs: most triggers ("key" in prose, "token" in a type) have none, and a pattern
		// call per trigger would make a text dense with them slow.
		end := p
		for end < len(text) && end-p < 128 && isNameByte(text[end]) {
			end++
		}
		end = atWordEnd(text, end)
		nameRunEnd = end
		if !assignmentAt(text, end) {
			continue
		}
		s := keywordStart(text, p)
		m := matchAt(keywordPattern, text, s, 256)
		if m == nil && quotedValueAt(text, end) {
			// A quoted value whose closing quote is past the first window: look once more,
			// further. Only a quoted value, so a failed trigger costs this once.
			m = matchAt(keywordPattern, text, s, 4096+256)
		}
		if m != nil && m[10] >= 0 && blockIndicator(text[s+m[10]:s+m[11]]) {
			m = nil // "password: |": the value is on the next line
		}
		if m == nil {
			// An assignment with nothing after it on its line: the value is on the next.
			if vs, ve, ok := nextLineValue(text, s, end); ok {
				// A one-word value longer than any rule takes (base64 of a key, 4 KiB and more) is
				// redacted whole under a secret's name, not kept.
				if t := nameTier(text[s:end]); t != tierNone && (ve-vs > maxSecretLen || secretShaped(t, text[vs:ve], valueBare)) {
					out = append(out, Edit{Start: vs, End: ve, Cat: t.cat()})
					covered = ve
				}
				continue
			}
			// An environment assignment whose value starts with what a bare value may not
			// ("DB_PASSWORD=[aB3x", "TOKEN=(x9k"): its value is the rest of the line.
			if s < end && envAssignment(text, s, end, end+1) {
				if vs := end + 1; vs < len(text) {
					if ve := envValueEnd(text, vs, vs); ve > vs {
						if t := nameTier(text[s:end]); t != tierNone && secretShaped(t, text[vs:ve], valueBare) {
							out = append(out, Edit{Start: vs, End: ve, Cat: t.cat()})
							covered = ve
						}
					}
				}
			}
			continue
		}
		g := 2
		for m[2*g] < 0 {
			g++
		}
		vs, ve := s+m[2*g], s+m[2*g+1]
		mode := valueQuoted
		if g == 5 {
			mode = valueBare
		}
		name := text[s+m[2] : s+m[3]]
		matchEnd := s + m[1]
		if mode == valueBare && ve-vs > 1 && strings.IndexByte("-=?+", text[vs]) >= 0 && text[vs-1] == ':' && strings.HasSuffix(text[:s], "${") {
			// A shell default, "${DB_PASSWORD:-x}": the value is x, after its operator. A real
			// password there is redacted; "changeme" is a placeholder.
			vs++
		}
		if mode == valueBare && text[vs] == '$' {
			ve = dollarValueEnd(text, ve)
			matchEnd = max(matchEnd, ve)
		}
		cutVe := ve // where the value pattern stopped, before an env line's stretch
		if mode == valueBare && envAssignment(text, s, s+m[3], vs) {
			ve = envValueEnd(text, vs, ve)
			matchEnd = max(matchEnd, ve)
		}
		if mode == valueBare && mnemonicName(name) {
			// A bare seed phrase ("mnemonic: abandon ability ...") is the rest of its line.
			if le := lineValueEnd(text, vs); mnemonicWords(text[vs:le]) {
				ve = le
				matchEnd = max(matchEnd, ve)
			}
		}
		if isCookieName(name) {
			// A Cookie header holds several name=value pairs; each value is checked, and the
			// triggers inside the list are not tried again.
			ce := cookieEnd(text, vs)
			out = append(out, cookieEdits(text, vs, ce)...)
			covered = ce
			continue
		}
		check := func(ve int) (tier, bool) {
			t := nameTier(name)
			shaped := t != tierNone && secretShaped(t, text[vs:ve], mode)
			if !shaped {
				if nt, ok := namedSecret(name, text[vs:ve]); ok {
					t, shaped = nt, true
				}
			}
			return t, shaped &&
				!(mode == valueBare && (callAfter(text, ve, vs) || t == tierPassword && proseAfter(text, vs, ve)))
		}
		t, ok := check(ve)
		if !ok && ve > cutVe && cutVe > vs {
			// The line's stretch was rejected: the value as the pattern cut it is checked on its
			// own, so a stretch never keeps what the cut redacts. A shell's next command
			// ("export DB_PASSWORD=Hnt7rQx2Lp9;echo>example.log") is not part of the value.
			if ct, cok := check(cutVe); cok {
				t, ok, ve = ct, true, cutVe
				matchEnd = max(s+m[1], cutVe) // the triggers after it on the line are still tried
			}
		}
		if !ok {
			// A rejected value covers only what the pattern matched, not its stretch to the end
			// of an env line: the triggers further along the line are still tried.
			matchEnd = s + m[1]
		}
		covered = rejectedCover(ok, matchEnd, vs, ve)
		if !ok && ve-vs >= longRejected {
			// A long rejected URL can still hold an assignment in its query string
			// ("auth_url=https://host/...?password=..."): the triggers from its "?" on are tried,
			// within the run's rescan budget.
			if q := strings.IndexByte(text[vs:ve], '?'); q >= 0 {
				if vs >= runEnd {
					runEnd, rescanBudget = ve, rescanBudgetPer*(ve-vs)+rescanBudgetFloor // a new run
				} else if ve > runEnd {
					rescanBudget += rescanBudgetPer * (ve - runEnd) // the run grows
					runEnd = ve
				}
				if rescanBudget > 0 {
					rescanBudget -= ve - vs
					covered = vs + q
				}
			}
		}
		if ok {
			e := Edit{Start: vs, End: ve, Cat: t.cat()}
			if mode == valueBare && jsonNumber.MatchString(text[vs:ve]) {
				// A number that is a JSON member's value ("password":12345678, also 12345678.5,
				// -12345678 or 1e9): the marker is written as a JSON string, so a JSON text stays
				// JSON (Edit.Quote).
				e.Quote = jsonMemberQuote(text, vs)
			}
			out = append(out, e)
		}
	}
	return out
}

// envAssignment reports whether the name at text[s:nameEnd] is an environment assignment: at the
// start of a line, unindented, perhaps after "export " or "set ", with "=" right after the name
// and the value right after it (vs). A .env, a shell or a Dockerfile line: there a bare value runs
// to the end of the line (envValueEnd), punctuation and all.
func envAssignment(text string, s, nameEnd, vs int) bool {
	if nameEnd >= len(text) || text[nameEnd] != '=' || vs != nameEnd+1 {
		return false
	}
	ls := s
	for _, kw := range []string{"export ", "set "} {
		if strings.HasSuffix(text[:ls], kw) {
			ls -= len(kw)
			break
		}
	}
	return ls == 0 || text[ls-1] == '\n' || text[ls-1] == '\r'
}

// dollarValueEnd is where a bare value that starts with "$" ends when the value pattern stopped
// it at "{" or "(": past each balanced group with no blank in it, and the value characters after
// it ("$Admin-{Secret9}", "$abc-def(Gh1)", "${A}x"). isReference then reads the whole: a
// reference's "${X}" or "$(cmd)" stays, a password that only looks like one goes. Bounded, so a
// value with endless groups is cut.
func dollarValueEnd(text string, ve int) int {
	for n := 0; n < 8 && ve < len(text) && (text[ve] == '{' || text[ve] == '('); n++ {
		closer := byte('}')
		if text[ve] == '(' {
			closer = ')'
		}
		j := ve + 1
		for j < len(text) && j-ve < 256 && text[j] != closer && text[j] != text[ve] && !isBlankOrBreak(text[j]) &&
			text[j] != '"' && text[j] != '\'' && text[j] != '\\' {
			j++
		}
		if j >= len(text) || text[j] != closer {
			return ve
		}
		ve = j + 1
		for ve < len(text) && valueByte(text[ve]) {
			ve++
		}
	}
	return ve
}

func isBlankOrBreak(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

// valueByte reports whether c may continue a bare value (valueChars).
func valueByte(c byte) bool {
	return !isBlankOrBreak(c) && strings.IndexByte("'\"`,;&(){}[]<>\\\f\v", c) < 0
}

// blockIndicator reports whether a bare value is a YAML block scalar's indicator ("|", "|-",
// "|+2"): the value itself is on the lines below. (">" cannot start a bare value.)
func blockIndicator(v string) bool {
	return len(v) >= 1 && len(v) <= 3 && v[0] == '|' && strings.Trim(v[1:], "+-0123456789") == ""
}

// nextLineValue finds the value of an assignment that ends its line, after the name ending at
// nameEnd: "password:" then an indented value (YAML), "password: |" or ">-" (a block scalar's
// first line), "export TOKEN=\" (a shell continuation), or `token = """` (TOML). The value is the
// next line, which must be indented deeper than the name's line for YAML, and must be one word:
// a list item, a nested key ("name: x") or prose is no secret's value.
func nextLineValue(text string, s, nameEnd int) (int, int, bool) {
	i := nameEnd
	if i < len(text) && text[i] == '\\' {
		i++
	}
	if i < len(text) && (text[i] == '"' || text[i] == '\'') {
		i++
	}
	i = skipBlanks(text, i)
	switch {
	case strings.HasPrefix(text[i:], ":="), strings.HasPrefix(text[i:], "=>"):
		i += 2
	case strings.HasPrefix(text[i:], fullwidthColon):
		i += len(fullwidthColon)
	case i < len(text) && (text[i] == ':' || text[i] == '='):
		i++
	default:
		return 0, 0, false
	}
	i = skipBlanks(text, i)
	indented := true // the value must be indented deeper than the name's line
	closer := ""     // a TOML multi-line string's delimiter, which may close on the value's line
	switch {
	case strings.HasPrefix(text[i:], `"""`), strings.HasPrefix(text[i:], "'''"):
		closer = text[i : i+3]
		i, indented = i+3, false
	case i < len(text) && text[i] == '\\':
		i, indented = i+1, false
	case i < len(text) && (text[i] == '|' || text[i] == '>'):
		i++
		for i < len(text) && strings.IndexByte("+-0123456789", text[i]) >= 0 {
			i++
		}
	}
	i = skipBlanks(text, i)
	if i < len(text) && text[i] == '\r' {
		i++
	}
	if i >= len(text) || text[i] != '\n' {
		return 0, 0, false
	}
	vs := skipBlanks(text, i+1)
	if indented && vs-(i+1) <= lineIndent(text, s) {
		return 0, 0, false
	}
	// The line is read to its end, so a long value is covered to its end: only the assignment
	// that ends the line above reads it, so each line is read once.
	ve := vs
	for ve < len(text) && text[ve] != '\n' && text[ve] != '\r' {
		ve++
	}
	v := strings.TrimRight(text[vs:ve], " \t")
	if closer != "" {
		v = strings.TrimSuffix(v, closer) // `password = """` then `pw"""`
	}
	// A line of code ("hashlib.sha256(raw).hexdigest()") is not a value either, nor an object's
	// value a formatter wrapped onto its own line ("password:\n    process.env.DB_PASSWORD,").
	if v == "" || strings.ContainsAny(v, " \t\"'`()") || strings.HasSuffix(v, ":") || v[0] == '#' ||
		strings.HasSuffix(v, ",") || strings.HasSuffix(v, ";") {
		return 0, 0, false
	}
	return vs, vs + len(v), true
}

func skipBlanks(text string, i int) int {
	for i < len(text) && (text[i] == ' ' || text[i] == '\t') {
		i++
	}
	return i
}

// lineIndent is the number of blanks that start the line holding s.
func lineIndent(text string, s int) int {
	ls := s
	for ls > 0 && text[ls-1] != '\n' {
		ls--
	}
	return skipBlanks(text, ls) - ls
}

// envLineMax bounds how far envValueEnd looks for the end of a line.
const envLineMax = 1024

// maxSecretLen is the longest value secretShaped takes as a secret.
const maxSecretLen = 4096

// envValueEnd is where an environment assignment's bare value ends: at the end of its line,
// before an inline comment (" #") and trailing blanks, where the value pattern stopped at
// punctuation ("aB3$xY&9kLmQz", "aB(3x", "aB3;x"). The cut stays where it was when what follows is
// a call that closes at the end of the line ("hash_password(raw)": callAfter, and a ")" last), or
// the rest of the line holds a blank or a quote: then the value is not one word, and the rule
// does not guess.
func envValueEnd(text string, vs, ve int) int {
	if ve >= len(text) || text[ve] == '\n' || text[ve] == '\r' {
		return ve
	}
	eol := strings.IndexAny(text[ve:min(len(text), ve+envLineMax)], "\r\n")
	if eol < 0 {
		if len(text)-ve > envLineMax {
			return ve
		}
		eol = len(text) - ve
	}
	rest := text[vs : ve+eol]
	if c := strings.Index(rest, " #"); c >= 0 {
		rest = rest[:c]
	}
	rest = strings.TrimRight(rest, " \t")
	if strings.ContainsAny(rest, " \t\"'`") || callAfter(text, ve, vs) && strings.HasSuffix(strings.TrimRight(rest, ",;"), ")") {
		return ve
	}
	return vs + len(rest)
}

// quotedValueAt reports whether the assignment after a name ending at i opens a quoted value.
func quotedValueAt(text string, i int) bool {
	if i < len(text) && text[i] == '\\' {
		i++
	}
	if i < len(text) && (text[i] == '"' || text[i] == '\'') {
		i++
		if i < len(text) && text[i] == ']' {
			i++ // a subscript, as assignmentAt takes it: cfg["password"] = "..."
		}
	}
	for i < len(text) {
		if strings.HasPrefix(text[i:], fullwidthColon) {
			i += len(fullwidthColon)
		} else if c := text[i]; c == ' ' || c == '\t' || c == ':' || c == '=' || c == '>' {
			i++
		} else {
			break
		}
	}
	return i < len(text) && (text[i] == '"' || text[i] == '\'' || text[i] == '\\')
}

// isCookieName reports whether a name is a Cookie or Set-Cookie header's.
func isCookieName(name string) bool {
	n := strings.ToLower(name)
	return n == "cookie" || n == "set-cookie" || n == "cookies"
}

// cookieEnd is where a cookie list starting at i ends: a line break, a quote (raw or escaped)
// or a backslash, at most 4096 bytes on.
func cookieEnd(text string, i int) int {
	end := min(len(text), i+4096)
	if j := strings.IndexAny(text[i:end], "\r\n\"'`\\"); j >= 0 {
		return i + j
	}
	return end
}

// cookieEdits checks each "name=value" pair of a cookie list in text[start:end] ("sid=x;
// session=y") and returns an edit for each value shaped like a secret. A cookie's name and the
// attributes of a Set-Cookie (Path=/, HttpOnly) stay.
func cookieEdits(text string, start, end int) []Edit {
	var out []Edit
	for i := start; i < end; {
		j := end
		if k := strings.IndexByte(text[i:end], ';'); k >= 0 {
			j = i + k
		}
		if eq := strings.IndexByte(text[i:j], '='); eq >= 0 {
			vs := i + eq + 1
			v := strings.TrimSpace(text[vs:j])
			vs += strings.Index(text[vs:j], v)
			if v != "" && !strings.ContainsAny(v, " \t,") && secretShaped(tierSecret, v, valueBare) {
				out = append(out, Edit{Start: vs, End: vs + len(v), Cat: catSecretValue})
			}
		}
		i = j + 1
	}
	return out
}

// proseAfter reports whether a bare value that is one word (letters, perhaps ending in "." or
// ":") is followed by another word, perhaps after a comma: "Error: password: authentication
// failed", API docs' "password: Required. The ..." and "token: Deprecated, use ...". These are
// sentences, not assignments. A password that is one word followed by text is then kept: a known
// limit.
func proseAfter(text string, vs, ve int) bool {
	v := strings.TrimRight(text[vs:ve], ".:")
	if v == "" || strings.Trim(v, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ") != "" {
		return false
	}
	if tokenShaped(v) {
		return false // random letters ("PGPASSWORD=OUYDtpXV... psql") are no word of a sentence
	}
	i := ve
	if i < len(text) && text[i] == ',' {
		i++
	}
	return i+1 < len(text) && text[i] == ' ' && isLetter(text[i+1])
}

// callAfter reports whether a bare value is a code identifier followed by "(", "<" or "[": a
// call, a generic or an index ("hash_password(raw)", "useRef<HTMLInputElement>",
// "Mapped[str]", "Hash::make(x)", "decodeB64(enc)"), which is code, not a secret. A value that is
// no identifier ("Hnt7rQx2Lp(9)", which a .env loader takes as it is) is checked as a password.
// A "<" opens a generic only before a type's name: "password=…</p>" ends at a closing tag.
func callAfter(text string, ve, vs int) bool {
	if ve >= len(text) {
		return false
	}
	switch text[ve] {
	case '(', '[':
	case '<':
		if ve+1 >= len(text) || !isLetter(text[ve+1]) {
			return false
		}
	default:
		return false
	}
	return codeIdentifier(text[vs:ve])
}

// codeIdentifier reports whether v is a code identifier, perhaps qualified (a.b, A::b, $x->y):
// each part a variable's name or made of words, so "SHA256Hasher" and "decodeB64" are, and a
// random "Hnt7rQx2Lp" is not.
func codeIdentifier(v string) bool {
	v = strings.TrimLeft(v, "$@!:") // $x, Ruby's @x and @@x, !x, ::Rails
	for _, sep := range []string{"::", "->"} {
		v = strings.ReplaceAll(v, sep, ".")
	}
	for _, p := range strings.Split(v, ".") {
		if p == "" || !(isLetter(p[0]) || p[0] == '_') ||
			strings.Trim(p, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_") != "" ||
			!variableName(p) && !wordLike(p) && !acronymWord(p) {
			return false
		}
	}
	return true
}

// acronymWord reports whether p is words, acronyms and numbers, as identifiers are written
// ("decodeB64", "md5ToHex", "utf8ToB64", "IPv4ToIPv6", "SHA256Hasher"). Split at each digit run
// and each change from a lowercase to a capital letter, every piece of letters is two or more
// letters, or one letter a number follows (B64, V1), and there are at most three digit runs. A
// random token often leaves a lone letter between capitals or digits ("Hnt7rQx2Lp": the "r"),
// but not always: about a third of random 8- to 16-character passwords pass, and are then kept
// before a bracket. "k8sSecretV1" fails (the lone "s"): over-redaction, the safe side.
func acronymWord(p string) bool {
	runs := 0
	for i := 0; i < len(p); {
		j := i
		if p[i] >= '0' && p[i] <= '9' {
			for j < len(p) && p[j] >= '0' && p[j] <= '9' {
				j++
			}
			runs++
			i = j
			continue
		}
		j++ // a piece of letters: up to a digit, or a capital after a lowercase letter
		for j < len(p) && isLetter(p[j]) && !(p[j] >= 'A' && p[j] <= 'Z' && p[j-1] >= 'a' && p[j-1] <= 'z') {
			j++
		}
		if j-i == 1 && !(j < len(p) && p[j] >= '0' && p[j] <= '9') {
			return false
		}
		i = j
	}
	return runs <= 3
}

// assignmentAt reports whether an assignment follows a name ending at i: an optional closing
// quote (straight or escaped) and perhaps a subscript's "]", spaces or tabs, then ":" or "=".
func assignmentAt(text string, i int) bool {
	if i < len(text) && text[i] == '\\' {
		i++
	}
	if i < len(text) && (text[i] == '"' || text[i] == '\'') {
		i++
		if i < len(text) && text[i] == ']' {
			i++
		}
	}
	for i < len(text) && (text[i] == ' ' || text[i] == '\t') {
		i++
	}
	return i < len(text) && (text[i] == ':' || text[i] == '=') || strings.HasPrefix(text[i:], fullwidthColon)
}

// fullwidthColon is U+FF1A, the colon of Chinese and Japanese text ("密码：x", "password：x").
const fullwidthColon = "："

// keyedValue checks a whole text value under a JSON key. An Authorization-style value
// ("Bearer x", "Basic x") is checked without its scheme, which stays. A password is checked
// whole, whatever it starts with: "token My passphrase!" is a password, not a scheme.
func keyedValue(text, key string) (Edit, bool) {
	t := nameTier(key)
	// Line breaks around the value are trimmed like spaces, and kept in the output: a value
	// copied with its newline ("hunter2\n") is the same secret.
	start := len(text) - len(strings.TrimLeft(text, " \t\r\n"))
	v := strings.TrimRight(text[start:], " \t\r\n")
	if t == tierNone || !secretShaped(t, v, valueKeyed) {
		if nt, ok := namedSecret(key, v); ok {
			return Edit{Start: start, End: start + len(v), Cat: nt.cat()}, true
		}
	}
	if t == tierNone {
		return Edit{}, false
	}
	if len(v) > maxSecretLen && !strings.ContainsAny(v, " \t\r\n") {
		// One word longer than any rule takes (base64 of a key, 4 KiB and more) under a secret's
		// key: redacted whole, not kept.
		return Edit{Start: start, End: start + len(v), Cat: t.cat()}, true
	}
	for _, scheme := range []string{"bearer ", "basic ", "token ", "digest ", "negotiate ", "ntlm "} {
		if t != tierPassword && len(v) > len(scheme) && strings.EqualFold(v[:len(scheme)], scheme) {
			// An explicit credential scheme: the token after it is the secret, whatever its
			// entropy, if it is one token.
			tok := strings.TrimLeft(v[len(scheme):], " ")
			ts := start + len(v) - len(tok)
			if len(tok) >= 8 && !strings.ContainsAny(tok, " \t\r\n") {
				return Edit{Start: ts, End: ts + len(tok), Cat: catCredential}, true
			}
			return Edit{}, false
		}
	}
	if !secretShaped(t, v, valueKeyed) {
		return Edit{}, false
	}
	return Edit{Start: start, End: start + len(v), Cat: t.cat()}, true
}

// secretShaped reports whether v, assigned to a name of tier t, is a secret.
func secretShaped(t tier, v string, mode valueMode) bool {
	if len(v) > maxSecretLen || strings.ContainsAny(v, "\r\n") || notASecret(v) {
		return false
	}
	if uuidPattern.MatchString(v) {
		return t != tierKey // a UUID api key is a secret; an idempotency key is an id
	}
	if t == tierPassword {
		// A bare type name (HTMLInputElement) is kept, but only if the secret tier would not
		// redact it either, or it splits into words (camelTypeName): random mixed-case letters
		// often read as a type name too.
		if len(v) < 6 || mode == valueBare && typeNamePattern.MatchString(v) && (!tokenShaped(v) || camelTypeName(v)) {
			return false
		}
		switch {
		case !strings.ContainsAny(v, " \t"):
			return true
		case mode == valueKeyed:
			return true
		default: // a quoted value with spaces: a passphrase if it has more than words in it
			return strings.Trim(v, " \tabcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ") != ""
		}
	}
	if r, ok := strings.CutPrefix(v, "base64:"); ok {
		// Laravel's APP_KEY=base64:...: the key is the base64 after the prefix.
		return len(r) >= 32 && strings.Trim(r, base64Alphabet) == ""
	}
	if t == tierSecret && hexKey(v) {
		return true // HMAC_SECRET=<64 hex>, PRIVATE_KEY=0x...: a key in hex, not a hash's name
	}
	if t == tierKey && (len(v) < 20 || strings.ContainsAny(v, ":.") || isHex(v)) {
		return false
	}
	return tokenShaped(v)
}

const base64Alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/=-_"

// hexKey reports whether v is hex of 32 or more digits, perhaps after "0x": a key, under a
// secret's name, whatever its entropy measures.
func hexKey(v string) bool {
	if h, ok := strings.CutPrefix(v, "0x"); ok {
		v = h
	}
	// In any mix of cases: a key in hex is not a hash's lowercase output (isHex).
	return len(v) >= 32 && strings.Trim(v, "0123456789abcdefABCDEF") == ""
}

// namedSecret checks the names that hold a secret without a secret word in them, each with its
// own value check, so the name alone never redacts:
//   - a session cookie's name, spelled exactly (sessionid, PHPSESSID, JSESSIONID): a
//     token-shaped value. Not "session_id" or "sessionId", a trace's own session ids;
//   - a mnemonic or seed phrase (mnemonic, seed_phrase, recovery_phrase): 12, 15, 18, 21 or 24
//     lowercase words;
//   - a one-time-password seed (totp_seed, otp_seed, mfa_seed): base32 of 16 or more;
//   - a name whose last word is "secret": a value made of words (wordMadeSecret).
//
// Not pin or otp: a hardware pin's number ("pin": 1023) and a one-time code look the same, and
// a used one-time code is no secret.
//
// It returns the tier to report the value under.
func namedSecret(name, v string) (tier, bool) {
	if len(v) > 4096 || notASecret(v) {
		return tierNone, false
	}
	switch namedSecretKind(name) {
	case namedSession:
		return tierSecret, tokenShaped(v) && !uuidPattern.MatchString(v)
	case namedMnemonic:
		return tierSecret, mnemonicWords(v)
	case namedOTPSeed:
		return tierSecret, len(v) >= 16 && strings.Trim(strings.TrimRight(v, "="), "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567") == ""
	}
	return tierSecret, wordMadeSecret(name, v)
}

// The checks namedSecret applies, by the name's kind.
const (
	namedWords    = iota // a name whose last word is "secret": wordMadeSecret
	namedSession         // a session cookie's name
	namedMnemonic        // a seed or recovery phrase
	namedOTPSeed         // a one-time-password seed
)

// namedSecretKind is which of namedSecret's checks name gets.
func namedSecretKind(name string) int {
	joined := strings.Join(splitName(name), "")
	switch {
	case sessionCookieNames[name]:
		return namedSession
	case strings.Contains(joined, "mnemonic") || strings.Contains(joined, "seedphrase") || strings.Contains(joined, "recoveryphrase"):
		return namedMnemonic
	case strings.HasSuffix(joined, "seed") && (strings.Contains(joined, "otp") || strings.Contains(joined, "mfa")):
		return namedOTPSeed
	}
	return namedWords
}

var sessionCookieNames = set("sessionid", "PHPSESSID", "JSESSIONID", "sessid", "connect.sid")

// namedKey reports whether name is one namedSecret checks a value under, whatever the value.
func namedKey(name string) bool {
	joined := strings.Join(splitName(name), "")
	return sessionCookieNames[name] || strings.Contains(joined, "mnemonic") || strings.Contains(joined, "seedphrase") ||
		strings.Contains(joined, "recoveryphrase") ||
		strings.HasSuffix(joined, "seed") && (strings.Contains(joined, "otp") || strings.Contains(joined, "mfa"))
}

// mnemonicName reports whether name is a seed phrase's (mnemonic, seed_phrase, recovery_phrase).
func mnemonicName(name string) bool {
	joined := strings.Join(splitName(name), "")
	return strings.Contains(joined, "mnemonic") || strings.Contains(joined, "seedphrase") || strings.Contains(joined, "recoveryphrase")
}

// lineValueEnd is the end of a bare value's line from vs, before an inline comment (" #") and
// trailing blanks, within 256 bytes (a 24-word phrase is at most 215).
func lineValueEnd(text string, vs int) int {
	e := vs
	for e < len(text) && e-vs < 256 && text[e] != '\n' && text[e] != '\r' {
		if text[e] == '#' && e > vs && (text[e-1] == ' ' || text[e-1] == '\t') {
			break
		}
		e++
	}
	for e > vs && (text[e-1] == ' ' || text[e-1] == '\t') {
		e--
	}
	return e
}

// mnemonicWords reports whether v is a BIP-39 shaped phrase: 12, 15, 18, 21 or 24 words of
// lowercase letters, separated by single blanks.
func mnemonicWords(v string) bool {
	words := strings.Fields(v)
	switch len(words) {
	case 12, 15, 18, 21, 24:
	default:
		return false
	}
	for _, w := range words {
		if len(w) < 3 || len(w) > 8 || strings.Trim(w, "abcdefghijklmnopqrstuvwxyz") != "" {
			return false
		}
	}
	return true
}

// wordMadeSecret reports whether v, under a name whose last word is "secret" (JWT_SECRET,
// SESSION_SECRET), is a secret made of words: 20 or more characters, three or more words joined
// by "-" or ".", letters and digits only otherwise ("correct-horse-battery-staple"). Not "_",
// which joins a function's name ("get_secret_value_from_vault"). A generated token is found
// without this; a chosen phrase has too little entropy for it.
//
// Only after a word that names what signs or encrypts with it (wordSecretOwners): a bare
// "secret", "existingSecret", "tlsSecret" or "vault_secret" names a Kubernetes or a vault
// object ("my-release-postgresql", "ingress-nginx-tls-prod"), which reads the same.
func wordMadeSecret(name, v string) bool {
	if !ownedSecretName(name) || len(v) < 20 {
		return false
	}
	words := strings.FieldsFunc(v, func(r rune) bool { return r == '-' || r == '.' })
	if len(words) < 3 {
		return false
	}
	for _, w := range words {
		if strings.Trim(w, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789") != "" {
			return false
		}
		// A value that names a secret ("my-oauth-app-client-secret") is a name, not the secret.
		switch strings.ToLower(w) {
		case "secret", "secrets", "key", "token", "password", "credential", "credentials":
			return false
		}
	}
	return !notASecret(v) && !isReference(v)
}

var (
	uuidPattern      = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	knownIDPattern   = regexp.MustCompile(`^(?:toolu_bdrk_|toolu_|srvtoolu_|msg_bdrk_|msg_|req_)[A-Za-z0-9]{20,}$`)
	dottedRefPattern = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*(?:\.[A-Za-z_$][A-Za-z0-9_$]*)+(?:\(\))?$`)
	// typeNamePattern is a type name of two or more capitalized words, such as
	// "HTMLInputElement" or "PasswordField": what a password-named field is declared as.
	typeNamePattern = regexp.MustCompile(`^[A-Z]+[a-z]+(?:[A-Z]+[a-z]*)+$`)
	placeholders    = set("changeme", "password", "passwd", "secret", "none", "null", "nil", "true", "false",
		"undefined", "string", "str", "bytes", "number", "boolean", "bool", "int", "text", "char", "required",
		"optional", "hidden", "masked", "dummy", "placeholder", "redacted", "unset", "empty", "default", "prompt")
)

// notASecret reports whether v is a placeholder, a reference, a path, a URL or a known id: a
// value a secret name is often given that is not itself a secret.
func notASecret(v string) bool {
	if v == "" || strings.Count(v, v[:1]) == len(v) { // "xxxxxxxx", "********"
		return true
	}
	lower := strings.ToLower(v)
	switch {
	case placeholders[lower],
		isReference(v),             // ${VAR}, $VAR, %VAR%, <key>, {{x}}, ~/x; not "$Hnt7rQx2Lp"
		v[0] == '/' && wordLike(v), // /home/user/project; a base64 token may start with "/" too
		strings.HasPrefix(v, "./"), strings.HasPrefix(v, "../"),
		len(v) > 2 && v[1] == ':' && (v[2] == '\\' || v[2] == '/'), // C:\x, C:/x
		strings.Contains(v, "://"),
		strings.Contains(lower, "redacted"), strings.Contains(lower, "xxxx"), strings.Contains(v, "***"),
		// "your-api-key-here", "your_password": words only. "yourH0rse!2026" is a password.
		strings.HasPrefix(lower, "your") && strings.Trim(lower, "abcdefghijklmnopqrstuvwxyz-_ ") == "",
		strings.Contains(lower, "example"), strings.Contains(lower, "placeholder"):
		return true
	}
	return knownIDPattern.MatchString(v) || dottedRefPattern.MatchString(v) || envNamePattern.MatchString(v)
}

// isReference reports whether v has the shape of a reference to a secret kept elsewhere, not
// only its first character: "$", "%", "{" and "~" are common first characters of a chosen
// password ("$Hnt7rQx2Lp"). A reference opens with its family's own syntax, then a name that
// reads as a variable's (variableName), where it has a name:
//   - shell, Terraform, GitHub Actions, Kubernetes: ${...}, ${{ ... }}, $(...), and $NAME at the
//     end of the value or before "/ : . - } { [" ($HOME/.pw, $env:DB_PASSWORD, $this->password,
//     $DB_USER:$DB_PASS, $pass-suffix), but not ":" before a digit, and "-" only after a
//     lowercase or capitals name, before a digit only in capitals; a name ending in digits only
//     in capitals;
//   - Windows and Python: %NAME%, %NAME%\file, %(name)s;
//   - templates and format strings: {{ ... }} (Jinja, Helm, Go), {name}, {name!r}, {env:NAME},
//     {db.password};
//   - placeholders: <...> closed, [word] ([REDACTED], [MASKED], [hidden]);
//   - home directories: ~/path, ~user, ~user/path.
func isReference(v string) bool {
	if len(v) > 1 && strings.Contains(refOpeners[v[0]], v[1:2]) {
		return true // ${...}, $(...), $[...], $$NAME, %(...), %{...}, %~dp0, {{...}}, {$x}, [$X]
	}
	switch v[0] {
	case '$':
		// $NAME: at the end of the value, or before what follows a variable in a path, a
		// drive, a member or a lookup ($HOME/.pw, $env:X, $this->x, $user.pw, $__env{X}).
		// A name ending in digits is a variable's only in capitals ($DB_PASS2): "$Summer2024"
		// and "$Summer2024!" are passwords.
		name := leadingName(v[1:])
		if rest := v[1+len(name):]; rest != "" && (strings.IndexByte("/:.-}{[", rest[0]) < 0 ||
			// ":" not before a digit: "$Winter:2024" is a password. "-" after a shell variable's
			// name: in capitals, any ("$DB_PASS-2024"); in lowercase, before a plain lowercase
			// word (plainWordAfterDash: "$pass-suffix" is $pass, then "-suffix", but
			// "$money-Bags7!" and "$pass-2fa" are passwords); after a mixed-case word, only as PHP's "->"
			// ("$Summer-Fun!" is a password).
			len(rest) > 1 && (rest[0] == ':' && rest[1] >= '0' && rest[1] <= '9' || rest[0] == '-' && strings.ToUpper(name) != name &&
				(rest[1] >= '0' && rest[1] <= '9' || rest[1] != '>' && rest[1] != '$' &&
					(strings.ToLower(name) != name || !plainWordAfterDash(rest[1:]))))) {
			return false
		}
		if strings.TrimRight(name, "0123456789") != name && strings.ToUpper(name) != name {
			return false
		}
		return variableName(name)
	case '%':
		// %NAME%, %env(NAME)%: a name, then "%" or "("
		name := leadingName(v[1:])
		return len(v) > len(name)+1 && strings.IndexByte("%(", v[1+len(name)]) >= 0 && variableName(name)
	case '{':
		if strings.HasPrefix(v, "{{") {
			return strings.Contains(v, "}}")
		}
		name := leadingName(v[1:])
		return len(v) > len(name)+1 && strings.IndexByte("}!:", v[1+len(name)]) >= 0 && variableName(name)
	case '<':
		return len(v) > 2 && v[len(v)-1] == '>'
	case '[':
		return strings.HasPrefix(v, "[REDACTED") ||
			len(v) > 2 && v[len(v)-1] == ']' && strings.Trim(v[1:len(v)-1], "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ_ ") == ""
	case '~':
		if strings.HasPrefix(v, "~/") {
			return true
		}
		name := leadingName(v[1:])
		return name != "" && strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789_") == "" && (len(name) == len(v)-1 || v[1+len(name)] == '/')
	}
	return false
}

// refOpeners are, by first byte, the second bytes that open a reference whatever follows:
// shell and Terraform ${...}, command substitution $(...), Azure Pipelines $[...], a Compose or
// Make escape $$NAME, Python %(name)s, Puppet %{...}, a batch file's %~dp0, a template's {{...}},
// PHP's {$x}, and [$X].
var refOpeners = map[byte]string{'$': "{([$", '%': "({~", '{': "{$", '[': "$"}

// leadingName is the name at the start of s: letters, digits, "_" and ".".
func leadingName(s string) string {
	i := 0
	for i < len(s) && (isLetter(s[i]) || s[i] >= '0' && s[i] <= '9' || s[i] == '_' || s[i] == '.') {
		i++
	}
	return strings.TrimRight(s[:i], ".")
}

// variableName reports whether s reads as a variable's or a field's name, not a random string:
// capitals, digits and "_" (DB_PASSWORD, HOME), lowercase, digits and "_" (db_pass), letters only
// (Password), or words (dbPassword, user.password), perhaps with a number at the end
// (Password1). A dotted name is checked part by part.
func variableName(s string) bool {
	if s == "" || !(isLetter(s[0]) || s[0] == '_') {
		return false
	}
	if t := strings.TrimRight(s, "0123456789"); t != s && !strings.Contains(s, ".") {
		s = t
	}
	if strings.Contains(s, ".") {
		for _, p := range strings.Split(s, ".") {
			if !variableName(p) {
				return false
			}
		}
		return true
	}
	if strings.Trim(s, "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_") == "" ||
		strings.Trim(s, "abcdefghijklmnopqrstuvwxyz0123456789_") == "" ||
		strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ") == "" {
		return true
	}
	return strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_") == "" && wordLike(s)
}

// plainWordAfterDash reports whether s, what follows "$name-", starts with a plain lowercase word
// up to a path's or a variable's separator ("dir/$name", "path:8080", "x${env}", "suffix"), as a
// shell variable's literal suffix does. Capitals, digits or symbols in it ("Bags7!", "banana7",
// "you~123", "def(Gh1)") read as a password's.
func plainWordAfterDash(s string) bool {
	if k := strings.IndexAny(s, "/:.${}"); k >= 0 {
		s = s[:k]
	}
	return strings.Trim(s, "abcdefghijklmnopqrstuvwxyz-_") == ""
}

// camelTypeName reports whether a type-name-shaped v splits into words, as a type's name does
// ("NSSecureTextField", "PasswordStrengthValidator"): each piece, cut before a capital that
// starts a lowercase run, is an acronym of up to eight capitals (acronyms run together:
// "XMLHTTPRequest", "AWSKMSEncryptionContext"), a lone capital first ("OAuth"), or a capital and
// lowercase letters, three or more, with a vowel. Random mixed-case letters leave pieces with
// no vowel ("Dtp", "Glb", "Fh") or a lone capital inside the name.
func camelTypeName(v string) bool {
	for i := 0; i < len(v); {
		j := i
		for j < len(v) && v[j] >= 'A' && v[j] <= 'Z' {
			j++
		}
		caps := j - i
		if j < len(v) && caps > 1 {
			j-- // the last capital starts the next word: "HTMLInput" is "HTML", "Input"
			caps--
		}
		if caps > 0 && (j == len(v) || caps > 1 || i == 0 && v[j] >= 'A' && v[j] <= 'Z') {
			if caps > 8 {
				return false
			}
			i = j
			continue
		}
		k := j
		for k < len(v) && v[k] >= 'a' && v[k] <= 'z' {
			k++
		}
		if w := v[i:k]; len(w) < 3 || !strings.ContainsAny(w[1:], "aeiouy") {
			return false
		}
		i = k
	}
	return true
}

// envNamePattern is an environment variable's name, in capitals with an underscore
// ("password_env: DB_PASSWORD"): the name of where the secret is, not the secret.
var envNamePattern = regexp.MustCompile(`^[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+$`)

// isHex reports whether v is hex digits only, in one case.
func isHex(v string) bool {
	return strings.Trim(v, "0123456789abcdef") == "" || strings.Trim(v, "0123456789ABCDEF") == ""
}

func allDigits(v string) bool { return v != "" && strings.Trim(v, "0123456789") == "" }

// jsonNumber is a JSON number, as RFC 8259 writes one.
var jsonNumber = regexp.MustCompile(`^-?(?:0|[1-9][0-9]*)(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?$`)

// jsonMemberQuote returns the quote a JSON member's value starting at vs needs, when vs follows
// a quoted key and ":" (`"password": 12345678`): `"`, or the key's own escaped quote in JSON
// inside a JSON string (`\"password\":12345678` gives `\"`). "" when vs is no member's value.
func jsonMemberQuote(text string, vs int) string {
	i := vs - 1
	for i >= 0 && (text[i] == ' ' || text[i] == '\t') {
		i--
	}
	if i < 0 || text[i] != ':' {
		return ""
	}
	for i--; i >= 0 && (text[i] == ' ' || text[i] == '\t'); i-- {
	}
	if i < 0 || text[i] != '"' {
		return ""
	}
	j := i
	for j > 0 && text[j-1] == '\\' {
		j--
	}
	return text[j : i+1]
}

// tokenShaped reports whether v looks like a generated token rather than words or an
// identifier: 16 or more characters, no whitespace, not word-like, two kinds of character (or
// 32 or more of one), and entropy near what a random string of its alphabet and length has.
func tokenShaped(v string) bool {
	if len(v) < 16 || strings.ContainsAny(v, " \t") || wordLike(v) {
		return false
	}
	if !looksLikeToken(v) && (len(v) < 32 || strings.Trim(v, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789") != "") {
		return false
	}
	return entropy(v) >= entropyFloor(alphabetSize(v), len(v))
}

// entropyFloor is the least entropy a random string of n characters from an alphabet of k has,
// but for about one in a thousand: the expected plug-in entropy of such a string, less a margin
// for its spread. The expectation is exact (see expectedEntropy); the margin was fitted so that
// fewer than 1% of random tokens fall below it, for every alphabet and length the tests try.
func entropyFloor(k, n int) float64 {
	return expectedEntropy(k, n) - entropyMargin(k, n)
}

// entropyMargin is the spread allowed below the expected entropy: about three standard
// deviations of a random string's plug-in entropy, which shrinks as the string grows.
func entropyMargin(k, n int) float64 {
	return 0.15 + 2.6*math.Sqrt(float64(min(k, n)))/float64(n)
}

// expectedEntropy is the expected Shannon entropy, in bits, of the character frequencies of n
// characters drawn uniformly from k. By linearity it is k times the expected contribution of
// one character, whose count X is Binomial(n, 1/k): E[-(X/n) log2(X/n)].
func expectedEntropy(k, n int) float64 {
	p := 1 / float64(k)
	px := math.Pow(1-p, float64(n)) // P(X = 0)
	e := 0.0
	for x := 1; x <= n; x++ {
		px *= float64(n-x+1) / float64(x) * p / (1 - p) // P(X = x) from P(X = x-1)
		if px < 1e-12 && float64(x) > float64(n)*p {
			break // the rest of the tail adds nothing
		}
		f := float64(x) / float64(n)
		e -= px * f * math.Log2(f)
	}
	return float64(k) * e
}

// alphabetSize is the size of the alphabet v looks drawn from: 16 for hex, else 26 per letter
// case, 10 for digits, and for the other characters the base64 two ("+/", "-_") or, if there
// are more kinds, as many as appear, at least 2. A trailing "=" (base64 padding) is not counted.
func alphabetSize(v string) int {
	v = strings.TrimRight(v, "=")
	if isHex(v) {
		return 16
	}
	var lower, upper, digit bool
	var others [256]bool
	nOther := 0
	for i := 0; i < len(v); i++ {
		switch c := v[i]; {
		case c >= '0' && c <= '9':
			digit = true
		case c >= 'a' && c <= 'z':
			lower = true
		case c >= 'A' && c <= 'Z':
			upper = true
		default:
			if !others[c] {
				others[c] = true
				nOther++
			}
		}
	}
	n := 0
	if lower {
		n += 26
	}
	if upper {
		n += 26
	}
	if digit {
		n += 10
	}
	if nOther > 0 {
		n += max(2, nOther)
	}
	return max(n, 2)
}

// wordLike reports whether v is made of words, as an identifier is ("my-k8s-secret-name",
// "getUserProfile", "user_profile_settings_id"): two or more chunks, split at "- _ . / :" and
// at case changes, each a word (two or more letters, lowercase, uppercase or capitalized), a
// number of up to 4 digits, or a short lowercase-and-digit piece ("k8s", "v2"); and words of
// three or more letters hold most of its letters. A random token splits into short mixed chunks
// and is not word-like.
//
// Only words that read as words count toward "most": four or more letters, or two or three
// with a vowel ("get", "key", "my", "IO"; a two-letter one in one case). Random letters make
// many short chunks without vowels, so their short chunks do not add up to a word-like token.
func wordLike(v string) bool {
	// In camelCase a capital starts each word: a fifth of the letters or so, more with an
	// acronym. Random mixed case is half capitals.
	// English words use the rare letters (b f g j k p q v w x y z) for about a seventh of their
	// letters; random letters for nearly half.
	upper, lower, rare := 0, 0, 0
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case c >= 'A' && c <= 'Z':
			upper++
		case c >= 'a' && c <= 'z':
			lower++
		}
		if isLetter(c) && strings.IndexByte("bfgjkpqvwxyz", lowerByte[c]) >= 0 {
			rare++
		}
	}
	if upper > 0 && lower > 0 && upper*10 > (upper+lower)*4 || rare*10 > (upper+lower)*4 {
		return false
	}
	chunks, chars, inWords := 0, 0, 0
	parts := splitChunks(v)
	for i, c := range parts {
		chunks++
		chars += len(c)
		// A word may end in a short number ("Total1", "Database2024").
		w := strings.TrimRight(c, "0123456789")
		if len(c)-len(w) > 4 {
			w = c
		}
		nl := 0
		for j := 0; j < len(c); j++ {
			if isLetter(c[j]) {
				nl++
			}
		}
		vowel := strings.ContainsAny(w, "aeiouyAEIOUY")
		switch {
		case len(c) == 1 && (c[0] >= 'A' && c[0] <= 'Z' && i+1 < len(parts) || i == 0 && isLetter(c[0])):
			// the "O" of OAuth, the "X" of getXCoordinate, the "i" of iOS; not a capital at
			// the end, which random mixed case often has
		case nl == len(w) && len(w) >= 2 && isWordCase(w) && pronounceable(w):
			if len(w) >= 4 || vowel && (len(w) == 3 || strings.ToLower(w) == w || strings.ToUpper(w) == w) {
				inWords += nl
			}
		case nl == 0 && len(c) <= 4:
		case len(c) >= 2 && len(c) <= 3 && strings.ContainsAny(c, "0123456789"): // k8s, v2, X86, K8s
		default:
			return false // a lone lowercase letter, a long mixed piece, or letters with no vowel
		}
	}
	// Words are long: an identifier's chunks average 4 characters or more, random case changes
	// cut a token into chunks of 2 or 3.
	return chunks >= 2 && inWords*10 >= chars*7 && chars >= chunks*3
}

// vowellessWords are words identifiers hold that have no vowel.
var vowellessWords = set("http", "https", "html", "xhtml", "grpc", "sftp", "smtp", "pkcs", "nvme",
	"db", "js", "ts", "md", "pr", "fs", "vm", "cv", "dr", "mr", "ms", "pm", "rx", "tx", "px", "sh", "pg")

// pronounceable reports whether a word reads as a word: a two-letter one, or one of four or more,
// has a vowel ("y" counts), and one of five or more has at least 15% vowels and no run of five
// consonants; or it is a known vowelless word (HTTP, db). Random letters often fail: a run of
// four has no vowel about a third of the time, and long runs have long consonant runs.
func pronounceable(w string) bool {
	lower := strings.ToLower(w)
	if len(w) == 3 || vowellessWords[lower] {
		return true
	}
	vowels, run := 0, 0
	for i := 0; i < len(lower); i++ {
		if strings.IndexByte("aeiouy", lower[i]) >= 0 {
			vowels++
			run = 0
		} else if run++; run >= 5 {
			return false
		}
	}
	return vowels > 0 && (len(w) < 5 || vowels*100 >= len(w)*15)
}

// isWordCase reports whether a chunk of letters is lowercase, uppercase or capitalized.
func isWordCase(c string) bool {
	lower := strings.ToLower(c)
	return c == lower || c == strings.ToUpper(c) || c[1:] == lower[1:]
}

// splitChunks splits v at separators and at case changes (a lowercase letter before an
// uppercase one; the last capital of a run before a lowercase letter).
func splitChunks(v string) []string {
	var out []string
	start := 0
	for i := 0; i <= len(v); i++ {
		if i == len(v) || strings.IndexByte("-_./:", v[i]) >= 0 {
			if i > start {
				out = append(out, v[start:i])
			}
			start = i + 1
			continue
		}
		if i > start && v[i] >= 'A' && v[i] <= 'Z' {
			prev := v[i-1]
			nextLower := i+1 < len(v) && v[i+1] >= 'a' && v[i+1] <= 'z'
			// After a lowercase letter or a digit ("OAuth2Client"), or the last capital of a
			// run before a lowercase letter.
			if prev >= 'a' && prev <= 'z' || prev >= '0' && prev <= '9' || (prev >= 'A' && prev <= 'Z' && nextLower) {
				out = append(out, v[start:i])
				start = i
			}
		}
	}
	return out
}

// entropy is v's Shannon entropy in bits per byte.
func entropy(v string) float64 {
	if v == "" {
		return 0
	}
	var freq [256]int
	for i := 0; i < len(v); i++ {
		freq[v[i]]++
	}
	h, n := 0.0, float64(len(v))
	for _, c := range freq {
		if c > 0 {
			p := float64(c) / n
			h -= p * math.Log2(p)
		}
	}
	return h
}
