package content

import (
	"strings"
	"testing"
)

// From the review of #2125: an argv array splits a flag from its password, each element a value
// of its own. The JSON layer reads an array of short strings as one command line too.
func TestJSON_ArgvArray(t *testing.T) {
	pw := "S3cretPass9x"
	for _, in := range []string{
		`{"argv":["mysql","-uroot","-p` + pw + `"]}`,
		`{"argv":["mysql","-u","root","-p` + pw + `","shop"]}`,
		`{"argv":["psql","--password","` + pw + `"]}`,
		`{"cmd":["curl","-u","admin:` + pw + `","https://x"]}`,
		`{"input":"{\"command\":[\"psql\",\"--password\",\"` + pw + `\"]}"}`, // JSON in JSON
		// An element with a space is one argument: quoted on the line, taken whole.
		`{"argv":["psql","--password","Tr0ub4dor 3xyz!"]}`,
		`{"argv":["mysql","-p` + pw + ` 3xyz"]}`,
		`{"argv":["psql","--password=Tr0ub4dor 3xyz!"]}`,
		// The flag and its spaced value in one element, alone or first.
		`{"args":["--password=Tr0ub4dor 3xyz!"]}`,
		`{"args":["--password=Tr0ub4dor 3xyz!","--host","db"]}`,
		// From the review of #2173: whitespace and both quote kinds in one argument.
		`{"argv":["psql","--password","part 'x' \"` + pw + `\""]}`,
		`{"argv":["psql","--password=it's \"` + pw + `\" now"]}`,
		// A backslash or a line break in a spaced argument: the quoted-value rules refuse them.
		`{"argv":["psql","--password","Tr0ub4dor 3x\\yz!"]}`,
		`{"argv":["--password","Tr0ub4dor 3x\\yz!"]}`,
		`{"argv":["--password=Tr0ub4dor 3x\\yz!"]}`,
		`{"argv":["psql","--password","` + pw + `\\ x"]}`,
		`{"argv":["psql","--password","line1 ` + pw + `\nline2 3xyz"]}`,
		`{"argv":["psql","--password","part 'x' \"` + pw + `\\q\""]}`,
		`{"argv":["psql","--password","say \"` + pw + ` 3xyz\""]}`, // `"` inside "'"
		`{"argv":["curl","-u","admin:` + pw + ` it's"]}`,
	} {
		out, st := redactJSON(in)
		if strings.Contains(out, pw) || strings.Contains(out, "3xyz") || strings.Contains(out, "Tr0ub") || len(st.Redacted) == 0 {
			t.Errorf("%s\n-> %s (%+v)", in, out, st)
		}
		mustBeJSON(t, in, out)
	}
	// Kept: command lines and word lists with no secret in them, byte for byte.
	for _, in := range []string{
		`{"argv":["git","commit","-m","fix the password check"]}`,
		`{"argv":["ls","-la","/tmp"]}`,
		`{"enum":["api_key","password","token","secret"]}`,
		`{"required":["password","username"],"stop":["\n\nHuman:","END"]}`,
		`{"argv":["mysql","-p"]}`,
		// One element is read as a line only as a flag; a bare -p is mysql's only after mysql.
		`{"tags":["needs a password reset"]}`,
		`{"args":["-pTr0ub4dor 3xyz!","-h","db"]}`,
		// mysql takes its password attached: after "-p " it prompts, and the next word is the
		// database, as the text rule reads "mysql -u root -p shop".
		`{"argv":["mysql","-u","root","-p","shop"]}`,
		// A quote that two elements open and close is not one quoted password.
		`["mysql -p'abcd", "efgh'"]`,
	} {
		if out, st := redactJSON(in); out != in || len(st.Redacted) != 0 {
			t.Errorf("%s changed: %s (%+v)", in, out, st)
		}
	}
	// An array that holds anything but strings is not a command line.
	in := `{"argv":["psql","--password",{"x":1},"` + pw + `"]}`
	if out, _ := redactJSON(in); out != in {
		t.Errorf("mixed array joined: %s", out)
	}
}
