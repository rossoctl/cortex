package content

import "testing"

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
