package content

import (
	"strings"
	"testing"
)

// "pass" joined by "@" to a metric's word (pass@rate=<pw>) is a password's name, as PASS@PRIMARY
// is: the metric words (rate, count, fail) only make "pass" an outcome when they are a word of
// the name of their own (pass_rate, "Pass Rate"). The eval metric's spellings stay kept.
func TestKeyword_PassAtAMetricWordIsAPasswordsName(t *testing.T) {
	r := New()
	pw := "Hn7" + "rQx2Lp9VwKz4"
	for _, in := range []string{
		"pass@rate=" + pw, "pass@count=" + pw, "PASS@FAIL=" + pw, "export pass@fail=" + pw + "\n",
	} {
		if got, _ := r.String(in); strings.Contains(got, pw) {
			t.Errorf("String(%q) = %q, still holds the password", in, got)
		}
		// RedactCutKey reads a key cut short at the text's end only.
		if got, _ := RedactCutKey(in); !strings.HasSuffix(in, "\n") && strings.Contains(got, pw) {
			t.Errorf("RedactCutKey(%q) = %q, still holds the password", in, got)
		}
	}
	for _, in := range []string{
		"pass_rate=0.85", "PASS_RATE=0.85", "pass_count=12", "pass@1=0.85 pass@k=0.97", "PASS@N=0.91",
		`{"pass@1": 0.8523, "pass_rate": 0.91}`, "pass@rate: 0.85", "Pass Rate: 91%",
	} {
		if got, _ := r.String(in); got != in {
			t.Errorf("String(%q) = %q, want it unchanged", in, got)
		}
	}
}

// The OpenLDAP tools read their flags with getopt: a value may be glued to its flag ("-wPW") and a
// flag may follow others that take no value in one argument ("-xa PW").
func TestCLI_LDAPFlagsAsGetoptReadsThem(t *testing.T) {
	r := New()
	pw := "Hn7" + "rQx2Lp9VwKz4"
	for _, in := range []string{
		"ldappasswd -s" + pw + " uid=bob,dc=x",
		"ldappasswd -xa " + pw + " uid=bob,dc=x",
		"ldappasswd -a" + pw + " -s Qz8Wk3Lp9Vb5 uid=bob,dc=x",
		"ldappasswd -x -w" + pw + " uid=bob,dc=x",
		"ldapsearch -xw " + pw + " -b dc=x",
		"ldapsearch -ZZxw" + pw + " -b dc=x",
	} {
		if got, _ := r.String(in); strings.Contains(got, pw) {
			t.Errorf("String(%q) = %q, still holds the password", in, got)
		}
	}
	// Another flag's value is not -a, -s or -w: -H's URL, -D's DN, a search scope.
	for _, in := range []string{
		"ldappasswd -Hldaps://ldap.example.org -x uid=bob,dc=x",
		"ldapsearch -x -s base -b dc=x",
		"ldapsearch -x -sbase -b dc=x",
		"ldappasswd -Dcn=admin,dc=x -W uid=bob,dc=x",
	} {
		if got, _ := r.String(in); got != in {
			t.Errorf("String(%q) = %q, want it unchanged", in, got)
		}
	}
}
