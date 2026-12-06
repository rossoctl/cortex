package content

import (
	"strings"
	"testing"
)

// A name with an "@" and a word after it (DB_PASS_1@PRIMARY, a password for one of several
// hosts) is read whole in text, as JSON reads its key: the rule used to stop at the "@", and the
// word after it named nothing.
func TestKeyword_NameWithAnAtWord(t *testing.T) {
	r := New()
	pw := "Xq7" + "vR2mK9pL"
	for _, in := range []string{
		"DB_PASS_1@PRIMARY=" + pw,
		"export DB_PASSWORD@REPLICA=" + pw + "\n",
		"db_password@replica: " + pw,
		"DB_PASS_1@PRIMARY=\"" + pw + "\"",
	} {
		if got, _ := r.String(in); strings.Contains(got, pw) {
			t.Errorf("String(%q) = %q, still holds the password", in, got)
		}
		if got, _ := r.Bytes([]byte(in)); strings.Contains(string(got), pw) {
			t.Errorf("Bytes(%q) = %q, still holds the password", in, got)
		}
	}
	if got, _ := r.String("DB_PASS_1@PRIMARY=" + pw); got != "DB_PASS_1@PRIMARY=[REDACTED:password]" {
		t.Errorf("got %q", got)
	}
	// "pass" alone before the "@" is a password's name on an environment line (from the re-check).
	for _, in := range []string{"PASS@PRIMARY=" + pw, "pass@primary=" + pw} {
		if got, _ := r.String(in); strings.Contains(got, pw) {
			t.Errorf("String(%q) = %q, still holds the password", in, got)
		}
	}
	// A clip that cuts the value short: the name with its "@" word is still a password's name,
	// and the metric is still the metric.
	if got, ok := RedactCutKey("set DB_PASS_1@PRIMARY=Sun"); !ok || got != "set DB_PASS_1@PRIMARY=[REDACTED:password]" {
		t.Errorf("RedactCutKey = %q, %v", got, ok)
	}
	for _, in := range []string{"score pass@n: baseli", "score PASS@1: 83.", "PASS@ONE: deeps", "pass@sample: x7Q"} {
		if got, ok := RedactCutKey(in); ok {
			t.Errorf("RedactCutKey(%q) = %q, want it kept", in, got)
		}
	}
	// An address is not a name: a host with a dot after the "@", or no assignment after the word.
	for _, in := range []string{
		"mail pass@example.com: see you at 5",
		"git clone deploy-token@github.com:org/repo.git",
		"ping pass@host now",
		"ssh pass@host:22",
		// The eval metric: "pass" alone before the "@" (from the hostile review).
		"pass@n: baseline",
		"pass@n: deepseekR1v2",
		"PASS@ONE: deepseekR1",
		"pass@sample: x7Qp2Lm9Rt",
		"PASS@1: 83.2%",
	} {
		if got, _ := r.String(in); got != in {
			t.Errorf("String(%q) = %q, want it unchanged", in, got)
		}
	}
}
