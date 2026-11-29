package content

import "testing"

// A URL cut inside its credentials, before the "@": the password goes, the scheme and the user
// stay, as the URL rule leaves them. A port after a host is no password.
func TestRedactCutKey_URLPassword(t *testing.T) {
	for in, want := range map[string]string{
		"connect to https://admin:S3cretPassw0r": "connect to https://admin:[REDACTED:password]",
		"psql postgres://u:p4ssw":                "psql postgres://u:[REDACTED:password]",
		"use redis://:pw0rd":                     "use redis://:[REDACTED:password]",
		"mysql://root:1234":                      "mysql://root:[REDACTED:password]",
		"see http://example.com:8080":            "see http://example.com:8080",
		"db at postgres://localhost:5432":        "db at postgres://localhost:5432",
		"see http://example.com:8080/path":       "see http://example.com:8080/path",
		"https://admin:":                         "https://admin:",
	} {
		if got, _ := RedactCutKey(in); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
}

// RedactCutWord: a known key or a name=value is replaced as RedactCutKey does; any other last
// word is dropped, from the last space, line break or ">"; one word with none of those is kept.
func TestRedactCutWord(t *testing.T) {
	for in, want := range map[string]string{
		"fix ghp_GGGG":                          "fix [REDACTED:api_key]",
		"set DB_PASSWORD=Sun":                   "set DB_PASSWORD=[REDACTED:password]",
		"connect to https://admin:S3cretPass@":  "connect to ",
		"auth Bearer zQ9zzzz":                   "auth Bearer ",
		"line one\nhttps://admin:S3cretPass@":   "line one\n",
		"</system-reminder>https://admin:S3cr@": "</system-reminder>",
		"aaaaaaaaaaaaaaaa":                      "aaaaaaaaaaaaaaaa",
	} {
		if got := RedactCutWord(in); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
}
