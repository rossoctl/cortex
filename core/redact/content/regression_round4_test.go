package content

import (
	"strings"
	"testing"
)

// From the hostile review of the round-2 and round-3 rules: false positives on documentation,
// code, Kubernetes names and digests, and two leaks next to the rules' claims.
func TestRound4_ReviewFalsePositives(t *testing.T) {
	hex64 := strings.Repeat("9f3a1c7e", 8)
	checkCases(t, nil, []string{
		// Cisco's password 0 / secret 0 only in config: at a line's start, after "enable", or
		// after "username <name> [privilege <n>]".
		"See: password 0 means clear text, password 7 means Vigenere",
		"Wrong password 0 of 3 attempts",
		"| password 0 | clear text |",
		"Login failed: password 0 chars, min 8",
		"Type 0 (secret 0 FooBar) is unencrypted",
		// A formatter's wrapped object value is code, not a YAML value on the next line.
		"{\n  password:\n    process.env.DB_PASSWORD,\n}",
		"const cfg = {\n  apiKey:\n    process.env.OPENAI_API_KEY_FOR_PROD_USE,\n}",
		"{\n  token:\n    getTokenFromCache,\n}",
		// A Kubernetes or Helm secret's name, not a secret.
		"existingSecret: my-release-postgresql",
		`{"existingSecret": "my-release-postgresql"}`,
		"tlsSecret: ingress-nginx-tls-prod",
		"imagePullSecret: registry-pull-creds-prod",
		"secret: external-dns-route53-creds",
		// A digest or a version under a secret word's name.
		"token_hash=" + hex64,
		"TOKEN_SHA256=" + hex64,
		"secret_checksum=" + hex64,
		"secret_version=" + hex64[:32],
		"auth_commit=" + hex64[:40],
		// Prose with "identified by", and MySQL 8's generated password.
		"The user is identified by username and email",
		"CREATE USER app IDENTIFIED BY RANDOM PASSWORD;",
	})
}

func TestRound4_ReviewLeaks(t *testing.T) {
	pw := hntPassword()
	words := "abandon ability able about above absent absorb abstract absurd abuse access accident"
	checkCases(t, []struct{ in, secret string }{
		// The Cisco forms still redacted.
		{"username admin privilege 15 password 0 " + pw, pw},
		{" enable secret 0 " + pw, pw},
		// From the re-check: a pasted router session, an Ansible list, algorithm-type, raw JSON.
		{"R1(config)#enable secret 0 " + pw, pw},
		{"Switch(config)# username bob password 0 " + pw, pw},
		{"lines:\n  - enable secret 0 " + pw, pw},
		{"username admin privilege 15 algorithm-type scrypt secret 0 " + pw, pw},
		{`{"content":"hostname R1\nenable secret 0 ` + pw + `"}`, pw},
		{"ALTER USER sys IDENTIFIED BY " + pw + " CONTAINER=ALL;", pw},
		{"JWT_REFRESH_SECRET=orbit-lantern-" + "velvet-quiet-x", "velvet-quiet"},
		{"CRON_SECRET=orbit-lantern-" + "velvet-quiet-x", "velvet-quiet"},
		// MySQL 8 names the auth plugin first; Oracle's password may be unquoted.
		{"CREATE USER 'app'@'%' IDENTIFIED WITH mysql_native_password BY '" + pw + "';", pw},
		{"ALTER USER app IDENTIFIED WITH caching_sha2_password BY \"" + pw + "\"", pw},
		{"CREATE USER scott IDENTIFIED BY " + pw + ";", pw},
		{"ALTER USER scott IDENTIFIED BY " + pw + " ACCOUNT UNLOCK;", pw},
		// An unquoted seed phrase is the rest of its line.
		{"mnemonic: " + words + "\n", "absurd abuse"},
		{"MNEMONIC=" + words, "absurd abuse"},
		// The word-made rule still takes an application's own secret.
		{"SESSION_SECRET=correct-horse-" + "battery-staple", "battery-staple"},
		// A real key under a secret name is still a key.
		{"HMAC_SECRET=" + strings.Repeat("9f3a1c7e", 8), "9f3a1c7e9f3a"},
	}, nil)
}
