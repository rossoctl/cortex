package content

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
)

// Narrow leaks from the review of #2274: forms next to the round-2 to round-5 rules whose
// value came through.
func TestRound6_NarrowLeaks(t *testing.T) {
	pw := hntPassword()
	long := mixed(1100) // one unbroken token, longer than envLineMax
	quoted := strings.Repeat(pw+"9", 28)
	words := "abandon ability able about above absent absorb abstract absurd abuse access accident"
	checkCases(t, []struct{ in, secret string }{
		// A next-line value longer than the line scan's bound is covered to its end.
		{"password:\n  " + long + "\n", long[len(long)-40:]},
		// Longer than any rule takes: redacted whole, not kept (base64 of a 4096-bit key is 4.3 KiB).
		{"client_key:\n  " + mixed(5000) + "\n", mixed(5000)[4900:4940]},
		{"token:\r\n  " + mixed(9000) + "\r\n", mixed(9000)[100:140]},
		// TOML's closing """ right after the value, on its line.
		{"password = \"\"\"\n" + pw + "\"\"\"\n", pw},
		// A quoted value past the first window, after a fullwidth colon or a subscript.
		{"password：\"" + quoted + "\"", quoted[200:240]},
		{`cfg["password"] = "` + quoted + `"`, quoted[200:240]},
		// Hex in mixed case under a key's name.
		{"HMAC_KEY=" + strings.Repeat("9F3a1C7e", 4), "9F3a1C7e9F3a"},
		{"WEBHOOK_SECRET=" + strings.Repeat("aB3dE5f7", 5), "aB3dE5f7aB3d"},
		// Basic credentials with a UTF-8 password, and unpadded.
		{"Basic " + base64.StdEncoding.EncodeToString([]byte("alice:pässword1")), base64.StdEncoding.EncodeToString([]byte("alice:pässword1"))[:12]},
		{"Basic " + base64.RawStdEncoding.EncodeToString([]byte("alice:Hnt7rQx2Lp9")), base64.RawStdEncoding.EncodeToString([]byte("alice:Hnt7rQx2Lp9"))[:12]},
		// A seed phrase with a comment after it.
		{"mnemonic: " + words + " # backup\n", "absurd abuse"},
		{"recovery_phrase: " + words + "  # paper copy\n", "absurd abuse"},
	}, nil)
}

// A sibling label naming a seed phrase does not take the password rule away from a value
// labeled as a password.
func TestRound6_SiblingLabelKeepsThePasswordRule(t *testing.T) {
	pw := hntPassword() + "9"
	for _, in := range []string{
		`{"type":"seed_phrase","name":"password","value":"` + pw + `"}`,
		`{"name":"password","type":"seed_phrase","value":"` + pw + `"}`,
		// Two secret words: the widest rule, whatever the order (from the hostile review).
		`{"key":"token","type":"password","value":"` + pw + `"}`,
		`{"type":"password","key":"token","value":"` + pw + `"}`,
	} {
		if out, _ := New().JSON([]byte(in)); strings.Contains(string(out), pw) {
			t.Errorf("%s: leaked: %s", in, out)
		}
	}
}

// A one-word value longer than 4 KiB under a secret's JSON key is redacted whole; under another
// key, or with blanks in it, it is not.
func TestRound6_LongJSONValueUnderASecretKey(t *testing.T) {
	v := mixed(5000)
	for _, in := range []string{`{"password":"` + v + `"}`, `{"client_key":"` + v + `"}`, `{"auth":{"token":"` + v + `"}}`} {
		if out, _ := New().JSON([]byte(in)); strings.Contains(string(out), v[4900:4940]) {
			t.Errorf("%.40s: leaked", in)
		}
	}
	for _, in := range []string{`{"data":"` + v + `"}`, `{"password":"` + strings.Repeat("word ", 1000) + `"}`} {
		if out, _ := New().JSON([]byte(in)); string(out) != in {
			t.Errorf("%.40s: changed", in)
		}
	}
}

// A next-line value is read to its line's end, and each line once: linear in the input.
func TestRound6_LongNextLineValuesAreLinear(t *testing.T) {
	in := func(n int) string {
		return strings.Repeat("password:\n  "+mixed(5000)+"\ntoken:\npassword:\n", n)
	}
	small, large := in(16), in(128)
	ds, dl, ratio := growth(func() { New().String(small) }, func() { New().String(large) }, len(small), len(large), 8)
	t.Logf("%v at %d bytes, %v at %d (x%.1f; raw x%.1f)", ds, len(small), dl, len(large), ratio, raw(ratio, len(small), len(large), 8))
	if ratio > maxGrowth {
		t.Errorf("%v at %d bytes but %v at %d, x%.1f for 8 times the input: not linear", ds, len(small), dl, len(large), ratio)
	}
}

// A Cookie label beside another secret word still splits its value into pairs.
func TestRound6_CookieLabelBesideAToken(t *testing.T) {
	sid := mixed(32)
	for _, in := range []string{
		`{"key":"token","name":"Cookie","value":"sid=` + sid + `; theme=dark"}`,
		`{"name":"Cookie","key":"token","value":"sid=` + sid + `; theme=dark"}`,
	} {
		if out, _ := New().JSON([]byte(in)); strings.Contains(string(out), sid) || !strings.Contains(string(out), "theme=dark") {
			t.Errorf("%s: became %s", in, out)
		}
	}
}

// From the #2369 reviews: a value is read under each secret-naming label in turn, so the order of
// the labels, or a cookie or token label beside another, never loses a rule that redacts it.
//   - A single cookie: its value is one bare value, not pairs, and its sibling names it.
//   - A password label beside a Cookie label.
//   - A seed phrase beside a "token" label, which ranks above it: the seed-phrase check still runs.
func TestRound6_EverySiblingLabelIsTried(t *testing.T) {
	for _, c := range siblingLabelRows() {
		for _, in := range []string{
			`{` + c.a + `,` + c.b + `,"value":"` + c.value + `"}`,
			`{` + c.b + `,` + c.a + `,"value":"` + c.value + `"}`,
		} {
			if out, _ := New().JSON([]byte(in)); strings.Contains(string(out), c.secret) {
				t.Errorf("%s: leaked: %s", in, out)
			}
		}
	}
}

// From the review of the nesting bound: the same rows with the value a JSON array in a JSON
// string. Read under the top-ranked label only, its elements lost the other labels' kinds.
func TestRound6_EverySiblingLabelReachesAnArrayInAString(t *testing.T) {
	for _, c := range siblingLabelRows() {
		for _, arr := range []string{`[\"` + c.value + `\"]`, `[\"` + c.value + `\",\"other\"]`} {
			for _, in := range []string{
				`{` + c.a + `,` + c.b + `,"value":"` + arr + `"}`,
				`{` + c.b + `,` + c.a + `,"value":"` + arr + `"}`,
			} {
				if out, _ := New().JSON([]byte(in)); strings.Contains(string(out), c.secret) {
					t.Errorf("%s: leaked: %s", in, out)
				}
			}
		}
	}
}

// siblingLabelRows are two sibling labels, a value they name, and the part of it that must not
// survive.
func siblingLabelRows() []struct{ a, b, value, secret string } {
	tok := mixed(40)
	pw := hntPassword() + "9"
	phrase := "abandon ability able about above absent absorb abstract absurd abuse access accident"
	return []struct{ a, b, value, secret string }{
		{`"name":"auth_token"`, `"type":"cookie"`, tok, tok},
		{`"name":"session_token"`, `"type":"Set-Cookie"`, tok, tok},
		{`"name":"password"`, `"type":"Cookie"`, pw, pw},
		{`"type":"seed_phrase"`, `"name":"token"`, phrase, "absurd abuse"},
		// From the review of the per-kind bound: a secret word's label beside one that only
		// namedSecret's fallback reads (a seed phrase's, an application's own secret's).
		{`"name":"token"`, `"type":"secret_recovery_phrase"`, phrase, "absurd abuse"},
		{`"name":"token"`, `"type":"Secret Recovery Phrase"`, phrase, "absurd abuse"},
		{`"name":"api_token"`, `"type":"mnemonic_secret"`, phrase, "absurd abuse"},
		{`"name":"token"`, `"key":"jwt_secret"`, "correct-horse-battery-staple-xq7", "battery-staple"},
		{`"name":"auth_token"`, `"key":"SESSION_SECRET"`, "correct-horse-battery-staple-xq7", "battery-staple"},
	}
}

// From the bot review of the fallback above: reading a value under every secret-naming label made
// one object cost labels × values. Duplicate keys are valid JSON, so the labels are not bounded.
// Only the first label of each kind of rule is tried, so the cost stays linear.
func TestRound6_ManySiblingLabelsAreLinear(t *testing.T) {
	object := func(n int, distinct bool) []byte {
		var b strings.Builder
		b.WriteString("{")
		for i := 0; i < n; i++ {
			if distinct {
				fmt.Fprintf(&b, `"name":"token%d",`, i)
			} else {
				b.WriteString(`"name":"token",`)
			}
		}
		for i := 0; i < n; i++ {
			if i > 0 {
				b.WriteString(",")
			}
			b.WriteString(`"value":"hello world"`)
		}
		b.WriteString("}")
		return []byte(b.String())
	}
	for _, distinct := range []bool{true, false} {
		small, large := object(125, distinct), object(1000, distinct)
		ds, dl, ratio := growth(func() { New().JSON(small) }, func() { New().JSON(large) }, len(small), len(large), 8)
		t.Logf("distinct=%v: %v at %d bytes, %v at %d (x%.1f; raw x%.1f)", distinct, ds, len(small), dl, len(large), ratio, raw(ratio, len(small), len(large), 8))
		// timing: a generous bound on a cost that grew with the square of the labels before
		if ratio > 24 {
			t.Errorf("distinct=%v: %v at 125 labels but %v at 1000, x%.1f for 8 times the input: not linear", distinct, ds, dl, ratio)
		}
	}
}

// From the review of the per-kind bound: a labelled value that is JSON in a JSON string was read
// again under every kind of label, and each level of nesting multiplied that: 17 labels of
// distinct kinds, 4 levels deep, took 37 s. Read once per level, a document three levels deep
// costs a few times one level deep, not 17 × 17 times.
func TestRound6_NestedLabelledValuesDoNotMultiply(t *testing.T) {
	labels := []string{"Cookie", "password", "password_jwt_secret", "password_mnemonic", "password_totp_seed",
		"password_mnemonic_jwt_secret", "_jwt_secret", "_key", "mnemonic_jwt_secret", "mnemonic_key", "secret",
		"secret_mnemonic", "secret_totp_seed", "key_totp_seed", "_mnemonic", "_totp_seed", "sessionid"}
	inner := `[` + strings.TrimSuffix(strings.Repeat(`"ok",`, 200), ",") + `]`
	wrap := func(depth int) []byte {
		doc := inner
		for range depth {
			var b strings.Builder
			b.WriteString("{")
			for _, l := range labels {
				fmt.Fprintf(&b, `"name":%q,`, l)
			}
			fmt.Fprintf(&b, `"value":%q}`, doc)
			doc = b.String()
		}
		return []byte(doc)
	}
	one, three := wrap(1), wrap(3)
	// Depths, not sizes of one input: the work's own ratio (1, 1, 1).
	ds, dl, ratio := growth(func() { New().JSON(one) }, func() { New().JSON(three) }, 1, 1, 1)
	t.Logf("%v one level deep, %v three levels deep (x%.1f)", ds, dl, ratio)
	// timing: a generous bound on a cost that grew by the label count per level before the fix
	if ratio > 40 {
		t.Errorf("%v one level deep but %v three levels deep, x%.1f: nesting multiplies the reads", ds, dl, ratio)
	}
}

// From the review of the outer keys: a token pasted after a password, beside a cookie label. The
// token's rule needs no key, so its hit under the cookie label ended the search before the
// password label, whose rule takes the whole value. Kept in either label order; main kept it only
// with the cookie label first.
func TestRound6_AKeylessHitDoesNotEndTheLabels(t *testing.T) {
	pw := hntPassword() + "9!"
	val := pw + " gh" + "p_" + mixed(36)
	for _, ty := range []string{"Cookie", "cookie", "Set-Cookie"} {
		for _, v := range []string{val, `[\"` + val + `\"]`, `[\"` + val + `\",\"other\"]`} {
			for _, in := range []string{
				`{"name":"password","type":"` + ty + `","value":"` + v + `"}`,
				`{"type":"` + ty + `","name":"password","value":"` + v + `"}`,
			} {
				if out, _ := New().JSON([]byte(in)); strings.Contains(string(out), pw) {
					t.Errorf("%s: leaked: %s", in, out)
				}
			}
		}
	}
	// The cookie's own rule still wins where it finds the pair it reads.
	in := `{"name":"password","type":"Cookie","value":"sid=` + mixed(32) + `"}`
	if out, _ := New().JSON([]byte(in)); strings.Contains(string(out), mixed(32)) {
		t.Errorf("%s: leaked: %s", in, out)
	}
}

// What the round-6 fixes must keep.
func TestRound6_Kept(t *testing.T) {
	checkCases(t, nil, []string{
		"Basic usage: see the basic section",
		"Basic " + base64.StdEncoding.EncodeToString([]byte("no colon here at all")),
		"commit_sha=" + strings.Repeat("9F3a1C7e", 5),
		"cache_key=" + strings.Repeat("9F3a1C7e", 4),
		"mnemonic: see the vault # not here",
		"password = \"\"\"\nchangeme\"\"\"\n",
	})
}
