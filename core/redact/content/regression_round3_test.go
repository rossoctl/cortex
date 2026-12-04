package content

import (
	"encoding/base64"
	"strings"
	"testing"
)

// Basic credentials with no Authorization name before them: a header list's value, a HAR entry,
// in text and through the JSON scanner. Prose with "basic" and base64 that is not user:password
// are kept.
func TestRound3_StandaloneBasic(t *testing.T) {
	cred := base64.StdEncoding.EncodeToString([]byte("alice:" + hntPassword()))
	for _, in := range []string{
		`{"name":"Authorization","value":"Basic ` + cred + `"}`,
		`[["Authorization","Basic ` + cred + `"]]`,
		"header value: Basic " + cred,
	} {
		if out, _ := redact(in); strings.Contains(out, cred) {
			t.Errorf("text %s: leaked: %s", in, out)
		}
		if out, _ := New().JSON([]byte(in)); strings.Contains(string(out), cred) {
			t.Errorf("JSON %s: leaked: %s", in, out)
		}
	}
	notCred := base64.StdEncoding.EncodeToString([]byte("no colon in here at all"))
	checkCases(t, nil, []string{
		"see the basic usage section",
		"Basic authentication is supported",
		"basic " + notCred,
	})
}

// The A1d leftovers: a password as a known command's flag or argument, a clear-text password in
// PowerShell or piped into sudo, and network-device config.
func TestRound3_CommandPasswords(t *testing.T) {
	pw := hntPassword()
	checkCases(t, []struct{ in, secret string }{
		{"redis-cli -h cache -p 6379 -a " + pw + " ping", pw},
		{"redis-cli -a '" + pw + "' --scan", pw},
		{"ldapsearch -x -D cn=admin,dc=x -w " + pw + " -b dc=x", pw},
		{"ldapmodify -D cn=admin -w \"" + pw + "\" -f a.ldif", pw},
		{"zip -r -P " + pw + " out.zip dir/", pw},
		{"unzip -P " + pw + " out.zip", pw},
		{"htpasswd -b .htpasswd alice " + pw, pw},
		{"htpasswd -c -b .htpasswd alice " + pw, pw},
		{"htpasswd -bB .htpasswd alice '" + pw + "'", pw},
		{"$s = ConvertTo-SecureString \"" + pw + "\" -AsPlainText -Force", pw},
		{"convertto-securestring -String '" + pw + "' -AsPlainText", pw},
		{"echo '" + pw + "' | sudo -S apt update", pw},
		{"echo " + pw + " | sudo -kS true", pw},
		{"username admin privilege 15 password 0 " + pw, pw},
		{"enable secret 0 " + pw, pw},
		{"username ops password 7 0822455D0A16544541", "0822455D0A16544541"},
		// From the review of the first cut.
		{"htpasswd -nbB admin " + pw, pw},
		{"docker run --entrypoint htpasswd httpd:2 -Bbn testuser " + pw + " > auth/htpasswd", pw},
		{"htpasswd -bB -C 12 /etc/nginx/.htpasswd alice " + pw, pw},
		{"echo '" + pw + "' | sudo -u deploy -S systemctl restart app", pw},
		{"echo " + pw + " | sudo -Sk true", pw},
		{"echo -ne '" + pw + "' | sudo --stdin true", pw},
		{"ConvertTo-SecureString -String '" + pw + "' -Force -AsPlainText", pw},
		{"ConvertTo-SecureString -AsPlainText -Force -String '" + pw + "'", pw},
		{"ConvertTo-SecureString -AsPlainText '" + pw + "' -Force", pw},
		{"$c = '" + pw + "' | ConvertTo-SecureString -AsPlainText -Force", pw},
		{"username admin password 0 Correct Horse9 battery", "Horse9 battery"}, // the rest of the line, not its first word
		{"enable password\t0 " + pw, pw},
		{"ldappasswd -x -D cn=admin -w Adm1nPw9 -s " + pw + " uid=bob,dc=x", pw},
		// From the bot review: both of ldappasswd's passwords, in either order, and with -w too.
		{"ldappasswd -a Qz8Wk3Lp9Vb5 -s " + pw + " cn=bob", pw},
		{"ldappasswd -a Qz8Wk3Lp9Vb5 -s " + pw + " cn=bob", "Qz8Wk3Lp9Vb5"},
		{"ldappasswd -s " + pw + " -a Qz8Wk3Lp9Vb5 cn=bob", pw},
		{"ldappasswd -s " + pw + " -a Qz8Wk3Lp9Vb5 cn=bob", "Qz8Wk3Lp9Vb5"},
		{"ldappasswd -x -w Adm1nPw9 -a Qz8Wk3Lp9Vb5 -s " + pw + " cn=bob", "Qz8Wk3Lp9Vb5"},
		{"ldappasswd -x -w Adm1nPw9 -a Qz8Wk3Lp9Vb5 -s " + pw + " cn=bob", "Adm1nPw9"},
	}, []string{
		"redis-cli -a",
		"redis-cli -h cache -a $REDIS_PASSWORD ping",
		"ldapsearch -x -W -b dc=x",
		"ldapsearch -w option needs a value",
		"zip -P",
		"zip -r out.zip dir/",
		"htpasswd .htpasswd alice",
		"htpasswd -b",
		"$s = ConvertTo-SecureString $pw -AsPlainText -Force",
		"ConvertTo-SecureString -String $env:PW -AsPlainText",
		"echo hello | sudo tee /etc/x",
		"echo $PASS | sudo -S true",
		"the password 0 attempts left",
		"enable secret 5 $1$mERr$hx5rVt7rPNoS4wqbXKX7m0",
		"password 7 is weak",
		"htpasswd -n alice",
		"ldapsearch -x -s sub -b dc=x uid=bob",
		"$x | ConvertTo-SecureString -AsPlainText -Force",
		"echo hello | sudo -u deploy tee /etc/x",
	})
}
