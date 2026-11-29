package content

import "testing"

// A URL cut inside its credentials, before the "@": the password goes, the scheme and the user
// stay, as the URL rule leaves them. A port after a host is no password.
func TestRedactCutKey_URLPassword(t *testing.T) {
	for in, want := range map[string]string{
		"connect to https://admin:S3cretPassw0r": "connect to https://admin:[REDACTED:password]",
		"psql postgres://u:p4ssw":                "psql postgres://u:[REDACTED:password]",
		"use redis://:pw0rd":                     "use redis://:[REDACTED:password]",
		"psql postgres://u:1234567":              "psql postgres://u:[REDACTED:password]", // no port
		"psql postgres://u:99999":                "psql postgres://u:[REDACTED:password]", // past 65535
		"see http://example.com:8080":            "see http://example.com:8080",
		"db at postgres://localhost:5432":        "db at postgres://localhost:5432",
		"see http://example.com:8080/path":       "see http://example.com:8080/path",
		"https://admin:":                         "https://admin:",
		// Ports, whatever the host; a numeric password cut short reads the same and is kept.
		"mysql://db:3306":                   "mysql://db:3306",
		"mysql://db1:3306":                  "mysql://db1:3306",
		"http://host:80":                    "http://host:80",
		"open web:8000 and http://web:8000": "open web:8000 and http://web:8000",
		"redis://redis:6379":                "redis://redis:6379",
		"postgres://postgres:5432":          "postgres://postgres:5432",
		"mysql://root:1234":                 "mysql://root:1234",
		"http://[::1]:8080":                 "http://[::1]:8080",
		"http://[2001:db8::1]:443":          "http://[2001:db8::1]:443",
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
