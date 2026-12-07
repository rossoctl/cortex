package content

import (
	"regexp"
	"strings"
)

// THE COMMAND-LINE FORMS: a secret passed as a separate argument, which the keyword rule (an
// assignment) does not see. They are kept narrow: known flag names and known commands only.
//   - "--password <v>", "--token <v>" and the like;
//   - "docker login ... -p <v>" (and podman);
//   - "mysql ... -p<v>", the password attached to the flag (with a space, mysql prompts);
//   - "curl ... -u user:<v>";
//   - "redis-cli ... -a <v>", "ldapsearch ... -w <v>" (and the other OpenLDAP tools), "zip ... -P
//     <v>", "htpasswd -b file user <v>";
//   - "ConvertTo-SecureString "<v>" -AsPlainText", and "echo '<v>' | sudo -S";
//   - network-device config: "password 0 <v>", "secret 0 <v>", "password 7 <hex>".
// A value that is a placeholder or a reference is kept, as for the keyword rule. A flag's
// password must not be lowercase letters only, so help text ("--password option") is kept.

// bareArgChar is one character of a bare (unquoted) argument: anything but whitespace and
// quotes, where a backslash comes with the byte it escapes. A shell escape ("-pMy\$x", raw JSON's
// "\\$") is then part of the value, but a backslash before a quote ("\"", the end of a JSON
// string), before whitespace or in a "\n" "\r" "\t" escape (the next line, in raw JSON) ends
// it, so the escape stays and the JSON stays valid.
const bareArgChar = `(?:[^\s'"` + "`" + `\\]|\\[^\s'"` + "`" + `nrt])`

// argValue is a flag's value: double-quoted or single-quoted (spaces allowed), or bare. The
// value is whichever of its three groups matched (anchored.anyGroup).
const argValue = `(?:"([^"\\\r\n]+)"|'([^'\\\r\n]+)'|(` + bareArgChar + `+))`

// curlUser is curl's "user:password" argument, quoted or bare; the password is whichever of
// its three groups matched. A quoted password may hold spaces ('alice:one two3').
const curlUser = `(?:'[^':\\\r\n]{1,64}:([^'\\\r\n]+)'|"[^":\\\r\n]{1,64}:([^"\\\r\n]+)"|[^:\s'"` + "`" + `\\]{1,64}:(` + bareArgChar + `+))`

// ldapFlag opens an OpenLDAP tool's one-letter flag as getopt reads it: "-", then any of the
// tools' flags that take no value (-x, -Z, -v, -n, -W, ...), so "-xa old" is -x and -a. The flag's
// value may follow with no space ("-wPW"). Only those letters: "-Hldaps://h" is -H's value, not
// an -s.
const ldapFlag = `-[AnSvWxZMIQNCLtu]*`

// cliPassword checks a password given as a flag's value: not another flag, not a lowercase word
// (help text: "--password option"), and password-shaped. A quoted one may hold spaces.
func cliPassword(v string) bool {
	mode := valueBare
	if strings.ContainsAny(v, " \t") {
		mode = valueQuoted
	}
	return v[0] != '-' && !isLowerWord(v) && secretShaped(tierPassword, v, mode)
}

// The rules that look past their command's name for a flag (docker, mysql, curl) scan to the end
// of the command at most: a line break, a pipe, ";" or "&". When one finds no flag, the next
// trigger in the same command would scan what it already did, so the rule skips to where its
// scan ended (anchored.segment). That keeps "curl -u curl -u ..." linear.
var cliRules = []*anchored{
	{
		cat: catPassword, triggers: []string{"--pass", "--pwd"}, anyGroup: true, span: 512, before: true,
		re:    regexp.MustCompile(`^--(?:password|passwd|pass|pwd)(?:[ \t]+|=)` + argValue),
		check: cliPassword,
	},
	{
		cat:      catSecretValue,
		triggers: []string{"--token", "--secret", "--api-key", "--apikey", "--client-secret", "--access-token", "--auth-token"},
		anyGroup: true, span: 512, before: true,
		re:    regexp.MustCompile(`^--(?:token|secret|api-key|apikey|client-secret|access-token|auth-token)[ \t]+` + argValue),
		check: func(v string) bool { return v[0] != '-' && secretShaped(tierSecret, v, valueBare) },
	},
	{
		cat: catPassword, triggers: []string{"docker", "podman"}, anyGroup: true, span: 1024, before: true, segment: true,
		re:    regexp.MustCompile(`^(?:docker|podman)[ \t]+login[ \t](?:[^\n|;&]*?[ \t])?(?:-p|--password)(?:[ \t]+|=)` + argValue),
		check: cliPassword,
	},
	{
		// The first -p, and the password attached: escaped-double-quoted (raw JSON),
		// double-quoted, single-quoted, or bare. A bare one may not start with "-", so
		// "-p -h db" is kept.
		//
		// A quoted one must end its argument: a space, ";", "|", "&", ")", a redirect ("<",
		// ">") after a password with no space in it, the end, the other kind of quote closing
		// an outer one (sh -c 'mysql -p"..."'), or in raw JSON the string's end or an escaped
		// break. So a quote that closes a JSON string ("mysql -p", 3306) or a quoted phrase
		// ('mysql -p' and 'mysql -h') is not taken for one.
		//
		// A double-quoted one may not hold JSON's punctuation at either end. Before a redirect,
		// it may not start with what follows a closed string (", : ] }", or code's ")"), nor end
		// with what opens the next (", : [ {", or "("): in compact raw JSON, `"]],[["` before
		// "<x>" is the gap between two strings, while "(Secret9)" is a password. An escaped one
		// (\"…\") is a gap only in JSON inside a JSON string, where it starts with ", ] }" and
		// ends with ", [ {"; it may hold the rest, so "Secret9(" and ":Secret9" are passwords. Nor, when an outer single quote closes it, a single quote: in text or in raw
		// JSON, 'mysql -p"' + x + '"' is two pieces of code. A single-quoted one may not hold a
		// double quote: what lies between two JSON strings, or two quoted pieces of code, is not
		// a password.
		cat: catPassword, triggers: []string{"mysql"}, anyGroup: true, span: 1024, before: true, segment: true,
		re: regexp.MustCompile(`^mysql(?:dump|admin|sh)?[ \t]+(?:[^\n|;&]*?[ \t])??-p(?:` +
			`\\"([^"\\\r\n]+)\\"(?:[\s;|&)"]|\\[nrt]|$)|` +
			`\\"([^"'\\\r\n](?:[^"\\\r\n]*[^"'\\\r\n])?)\\"'|` +
			`"([^"\\\r\n,:\[\]{}\s](?:[^"\\\r\n]*[^"\\\r\n,:\[\]{}\s])?)"(?:[\s;|&)]|$)|` +
			`"([^"'\\\r\n,:\[\]{}\s](?:[^"\\\r\n]*[^"'\\\r\n,:\[\]{}\s])?)"'|` +
			`'([^'"\\\r\n]+)'(?:[\s;|&)"]|\\[nrt"]|$)|` +
			`\\"([^"\\\s,\]}](?:[^"\\\s]*[^"\\\s,\[{])?)\\"[<>]|"([^"\\\s,:\]})](?:[^"\\\s]*[^"\\\s,:\[{(])?)"[<>]|'([^'"\\\s]+)'[<>]|` +
			`((?:[^\s'"` + "`" + `\\-]|\\[^\s'"` + "`" + `nrt])` + bareArgChar + `*))`),
		check: func(v string) bool { return len(v) >= 4 && !notASecret(v) },
	},
	{
		// -u, a combined -sSu, or --user, then user:password.
		cat: catPassword, triggers: []string{"curl"}, anyGroup: true, span: 2048, before: true, segment: true,
		re:    regexp.MustCompile("^curl[ \\t](?:[^\\n|;&]*?[ \\t])?(?:-[A-Za-z]*u|--user)(?:[ \\t]+|=)" + curlUser),
		check: func(v string) bool { return !notASecret(v) },
	},
	// A password as a known command's one-letter flag: redis-cli -a, the OpenLDAP tools' -w (-W
	// prompts), zip and unzip -P.
	{
		cat: catPassword, triggers: []string{"redis-cli"}, anyGroup: true, span: 1024, before: true, segment: true,
		re:    regexp.MustCompile(`^redis-cli[ \t](?:[^\n|;&]*?[ \t])?-a[ \t]+` + argValue),
		check: cliPassword,
	},
	{
		cat: catPassword, triggers: []string{"ldap"}, anyGroup: true, span: 1024, before: true, segment: true,
		re:    regexp.MustCompile(`^ldap(?:search|modify|add|delete|whoami|passwd|compare|modrdn|exop)[ \t](?:[^\n|;&]*?[ \t])?` + ldapFlag + `w[ \t]*` + argValue),
		check: cliPassword,
	},
	{
		// ldappasswd's own: -a the old password, and -s the new one (below). Not the other
		// tools' -s, a search scope. Two rules, not one: a rule matches once per command, and
		// "-a old -s new" (changing your own password) holds both.
		cat: catPassword, triggers: []string{"ldappasswd"}, anyGroup: true, span: 1024, before: true, segment: true,
		re:    regexp.MustCompile(`^ldappasswd[ \t](?:[^\n|;&]*?[ \t])?` + ldapFlag + `a[ \t]*` + argValue),
		check: cliPassword,
	},
	{
		cat: catPassword, triggers: []string{"ldappasswd"}, anyGroup: true, span: 1024, before: true, segment: true,
		re:    regexp.MustCompile(`^ldappasswd[ \t](?:[^\n|;&]*?[ \t])?` + ldapFlag + `s[ \t]*` + argValue),
		check: cliPassword,
	},
	{
		cat: catPassword, triggers: []string{"zip", "unzip"}, anyGroup: true, span: 1024, before: true, segment: true,
		re:    regexp.MustCompile(`^(?:un)?zip[ \t](?:[^\n|;&]*?[ \t])?-P[ \t]+` + argValue),
		check: cliPassword,
	},
	{
		// htpasswd -b [flags] file user password: the password is the third argument after the
		// flags, and only with -b (batch) is it on the command line at all. -C and -r take a
		// number, which is not the file.
		cat: catPassword, triggers: []string{"htpasswd"}, anyGroup: true, span: 1024, before: true, segment: true,
		re: regexp.MustCompile(`^htpasswd` + htpasswdFlags + `*?[ \t]+-[A-Za-z]*b[A-Za-z]*` + htpasswdFlags + `*` +
			`[ \t]+` + bareArgChar + `+[ \t]+` + bareArgChar + `+[ \t]+` + argValue),
		check: cliPassword,
	},
	{
		// htpasswd -n: no file, so user then password (with -b; without it there is no second
		// argument to take). Also after an image, as in the registry's
		// "docker run --entrypoint htpasswd httpd:2 -Bbn user pw".
		cat: catPassword, triggers: []string{"htpasswd"}, anyGroup: true, span: 1024, before: true, segment: true,
		re: regexp.MustCompile(`^htpasswd(?:[ \t]+[a-z0-9][\w./-]*:[\w.-]+)?` + htpasswdFlags + `*?[ \t]+-[A-Za-z]*n[A-Za-z]*` +
			htpasswdFlags + `*[ \t]+` + bareArgChar + `+[ \t]+` + argValue),
		check: cliPassword,
	},
	{
		// PowerShell: ConvertTo-SecureString "<v>", the password in clear on the line, after any of
		// its switches. (Without -AsPlainText the string is an encrypted one, which is no less a
		// secret.) A variable ("$pw") is a reference and is kept.
		cat: catPassword, triggers: []string{"convertto-securestring"}, anyGroup: true, span: 1024, before: true,
		re:    regexp.MustCompile(`(?i)^ConvertTo-SecureString(?:[ \t]+-(?:AsPlainText|Force)\b)*[ \t]+(?:-String[ \t]+)?` + argValue),
		check: cliPassword,
	},
	{
		// The piped form: "<v>" | ConvertTo-SecureString. The match starts at the quote before the
		// pipe (pipedQuoteStart).
		cat: catPassword, triggers: []string{"convertto-securestring"}, anyGroup: true, span: 1024, before: true,
		start: pipedQuoteStart,
		re:    regexp.MustCompile(`(?i)^(?:"([^"\\\r\n]+)"|'([^'\\\r\n]+)')[ \t]*\|[ \t]*ConvertTo-SecureString`),
		check: cliPassword,
	},
	{
		// A password piped into sudo: echo '<v>' | sudo -S (or --stdin), after sudo's other flags,
		// those that take a value too (-u user).
		cat: catPassword, triggers: []string{"echo"}, anyGroup: true, span: 512, before: true,
		re: regexp.MustCompile(`^echo(?:[ \t]+-[neE]+)*[ \t]+` + argValue + `[ \t]*\|[ \t]*sudo` +
			`(?:[ \t]+(?:-[ugpChDRT][ \t]+[^\s|;&]+|-[A-Za-z]+|--[a-z-]+(?:=[^\s|;&]+)?))*?` +
			`[ \t]+(?:-[A-Za-z]*S[A-Za-z]*|--stdin)(?:[ \t]|$)`),
		check: cliPassword,
	},
	{
		// Network-device config, Cisco IOS style: "password 0 <v>" and "secret 0 <v>" (type 0 is
		// clear text), after "username <name> [privilege N]", "enable", or a line's start. The
		// password is the rest of the line: it may hold spaces and must be the last option.
		cat: catPassword, triggers: []string{"password 0", "secret 0", "password\t0", "secret\t0"}, span: 256, before: true, group: 1,
		pre:   ciscoLead,
		re:    regexp.MustCompile(`^(?:password|secret)[ \t]+0[ \t]+([^\s"\\](?:[^\r\n"\\]*[^\s"\\])?)`),
		check: cliPassword,
	},
	{
		// Type 7 is a reversible scramble, so its hex is the password too.
		cat: catPassword, triggers: []string{"password 7", "password\t7"}, span: 256, before: true, group: 1,
		pre:   ciscoLead,
		re:    regexp.MustCompile(`^password[ \t]+7[ \t]+([0-9A-Fa-f]{4,})\b`),
		check: func(v string) bool { return len(v)%2 == 0 },
	},
}

// htpasswdFlags is one of htpasswd's flags: one that takes a number (-C cost, -r rounds), or a
// group of letters.
const htpasswdFlags = `(?:[ \t]+(?:-[A-Za-z]*[Cr][ \t]+[0-9]+|-[A-Za-z]+))`

// ciscoLeadPattern is what may stand before a Cisco "password 0"/"secret 0" on its line: blanks,
// perhaps a router's prompt ("R1(config)#") or a YAML list's "- ", then nothing, "enable", or
// "username <name>" and perhaps "privilege <n>" and "algorithm-type <t>".
var ciscoLeadPattern = regexp.MustCompile(`(?i)^[ \t]*(?:\S*[#>][ \t]*)?(?:-[ \t]+)?` +
	`(?:(?:username[ \t]+[^\s]+(?:[ \t]+privilege[ \t]+[0-9]+)?(?:[ \t]+algorithm-type[ \t]+[^\s]+)?|enable)[ \t]+)?$`)

// ciscoLead reports whether the line before s is a Cisco config line's lead (ciscoLeadPattern),
// looking back at most 256 bytes: "Wrong password 0 of 3" and a table's "| password 0 |" are not
// config.
func ciscoLead(text string, s int) bool {
	lo := max(0, s-256)
	start := -1 // where the line starts, after a line break or raw JSON's "\n"
	if i := strings.LastIndexAny(text[lo:s], "\r\n"); i >= 0 {
		start = lo + i + 1
	}
	if i := strings.LastIndex(text[lo:s], `\n`); i >= 0 && lo+i+2 > start {
		start = lo + i + 2
	}
	if start < 0 {
		if lo > 0 {
			return false
		}
		start = 0
	}
	return ciscoLeadPattern.MatchString(text[start:s])
}

// pipedQuoteStart moves a ConvertTo-SecureString trigger back to the quoted string piped into it
// ("<v>" | ConvertTo-SecureString), on the same line; where there is none, the trigger itself.
// It looks back at most the rule's span, so a line of many triggers stays linear.
func pipedQuoteStart(text string, p int) int {
	j := p
	for j > 0 && (text[j-1] == ' ' || text[j-1] == '\t') {
		j--
	}
	if j == 0 || text[j-1] != '|' {
		return p
	}
	j--
	for j > 0 && (text[j-1] == ' ' || text[j-1] == '\t') {
		j--
	}
	if j == 0 || text[j-1] != '"' && text[j-1] != '\'' {
		return p
	}
	q := text[j-1]
	lo := max(0, j-1-1024)
	line := lo + strings.LastIndexAny(text[lo:j-1], "\r\n") + 1
	if k := strings.LastIndexByte(text[line:j-1], q); k >= 0 {
		return line + k
	}
	return p
}

// isLowerWord reports whether v is lowercase letters only: a word, not a password a tool is
// given on its command line, as far as this rule is concerned.
func isLowerWord(v string) bool {
	return strings.Trim(v, "abcdefghijklmnopqrstuvwxyz") == ""
}
