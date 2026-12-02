package content

import "testing"

// From the review of #2274: leaks next to the round-2 to round-4 rules.
func TestRound5_ReviewLeaks(t *testing.T) {
	pw := hntPassword()
	words := "abandon ability able about above absent absorb abstract absurd abuse access accident"
	checkCases(t, []struct{ in, secret string }{
		// recovery_phrase is a seed phrase's name, as namedSecret says: text reaches it too.
		{"recovery_phrase: " + words + "\n", "absurd abuse"},
		{`RECOVERY_PHRASE="` + words + `"`, "absurd abuse"},
		{"recoveryPhrase=" + words, "absurd abuse"},
		// A shell's next command is not part of the value: the value before the ";" is redacted
		// when the whole line is rejected.
		{"export DB_PASSWORD=" + pw + ";echo>example.log", pw},
		{"DB_PASSWORD=" + pw + ";echo done > example.txt", pw},
		// A quoted value with blanks is taken whole, not cut at its first blank.
		{`setx DB_PASSWORD "c0rrect horse battery!"`, "horse battery"},
		{`requirepass "c0rrect horse battery!"`, "horse battery"},
		{"setx DB_PASSWORD " + pw, pw},
		{"requirepass " + pw, pw},
		// A lone opening quote, as in clipped text, as before (from the hostile review).
		{`requirepass "` + pw, pw},
		{`masterauth "` + pw + "\n", pw},
		{`setx DB_PASSWORD "` + pw + `" /M`, pw},
	}, nil)
}

// What the round-5 fixes must not take: a reference or a placeholder in the new forms, and a
// recovery name that is not a seed phrase's.
func TestRound5_ReviewKept(t *testing.T) {
	checkCases(t, nil, []string{
		"recovery_codes_left: 3",
		"recovery_mode=enabled",
		"recovery_phrase: not set",
		"recovery: enabled",
		`setx DB_PASSWORD "%DB_PASSWORD%"`,
		`requirepass "changeme"`,
		// Words only, as the keyword rule keeps them ("password: \"the one in the vault\""): whole,
		// not half-redacted.
		`setx DB_PASSWORD "correct horse battery"`,
		`requirepass "correct horse battery"`,
		"export DB_PASSWORD=${DB_PASSWORD};echo ok",
	})
}
