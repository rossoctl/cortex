package content

import (
	"encoding/json"
	"strings"
	"testing"
)

// REGRESSIONS for the text rules' second round (A1d), one leak class at a time, from the plan of
// the hostile review on #2068.

// check runs each case through redact: a secret case must lose its secret, a kept case must
// come back unchanged.
func checkCases(t *testing.T, secrets []struct{ in, secret string }, kept []string) {
	t.Helper()
	for _, tc := range secrets {
		if out, _ := redact(tc.in); strings.Contains(out, tc.secret) {
			t.Errorf("%q: leaked %q: %q", tc.in, tc.secret, out)
		}
	}
	for _, in := range kept {
		if out, st := redact(in); out != in || len(st) != 0 {
			t.Errorf("%q changed: %q", in, out)
		}
	}
}

// Class 2: no "=" or ":" between the name and the value, in the formats that say so.
func TestRound2_NoAssignmentSign(t *testing.T) {
	pw := hntPassword()
	tok := mixed(32)
	checkCases(t, []struct{ in, secret string }{
		{"machine api.example.com login bob password " + pw, pw},
		{"machine api.example.com\n  login bob\n  password " + pw + "\n", pw},
		{"FROM alpine\nENV API_TOKEN " + tok + "\n", tok},
		{"bind 127.0.0.1\nrequirepass " + pw + "\n", pw},
		{"masterauth \"" + pw + "\"", pw},
		{"setx API_TOKEN " + tok, tok},
		{"db.host=x\ndb.password " + pw + "\n", pw},
		{"CREATE USER 'app'@'%' IDENTIFIED BY '" + pw + "';", pw},
		{"ALTER ROLE app WITH PASSWORD '" + pw + "';", pw},
		{"CREATE ROLE app LOGIN ENCRYPTED PASSWORD \"" + pw + "\"", pw},
		{"密码：" + "x", "never"}, // no secret name: nothing to find, just no crash
		{"password：" + pw, pw},
	}, []string{
		"the password is in the vault",
		"Enter your password and press enter",
		"machine learning models use a password manager",
		"ENV PATH /usr/local/bin",
		"ENV API_TOKEN_FILE /run/secrets/token",
		"requirepass yes",
		"setx PATH C:\\bin",
		"db.password is not set",
		"IDENTIFIED BY 'changeme'",
		"The token expired yesterday",
		"Use password '' to disable it",
	})
}

// Class 5: a secret's name as a subscript or as a call's first argument.
func TestRound2_SubscriptsAndCallArguments(t *testing.T) {
	pw, tok := hntPassword(), mixed(32)
	checkCases(t, []struct{ in, secret string }{
		{`os.environ["API_TOKEN"] = "` + tok + `"`, tok},
		{`$config['db_password'] = '` + pw + `';`, pw},
		{`process.env["DB_PASSWORD"]="` + pw + `"`, pw},
		{`define('DB_PASSWORD', '` + pw + `');`, pw},
		{`os.Setenv("API_TOKEN", "` + tok + `")`, tok},
		{`props.put("password", "` + pw + `");`, pw},
		{`client.set( 'secret_key' , '` + tok + `')`, tok},
	}, []string{
		`os.environ["API_TOKEN"] = os.environ["OTHER"]`,
		`define('DB_PASSWORD', getenv('DB_PASSWORD'));`,
		`os.Setenv("API_TOKEN", token)`,
		`props.put("password", "changeme");`,
		`log("password", "is required")`,
		`if cfg["password"] == "" {`,
		`fields = ["password", "username"]`,
		// validators, form libraries, routes and assertions are not setters (A1d review)
		`$v->rule('password', 'required|min:8')`,
		`errors.add('password', 'TooShortErrorMsg')`,
		`register('password', 'requiredField')`,
		`Route::post('auth', 'AuthController@login')`,
		`assertEquals("password", "Password123")`,
	})
}

// Class 3 (text): an assignment that ends its line, with the value on the next.
func TestRound2_ValueOnTheNextLine(t *testing.T) {
	pw, tok := hntPassword(), mixed(32)
	checkCases(t, []struct{ in, secret string }{
		{"db:\n  password:\n    " + pw + "\n  host: x", pw},
		{"password: |\n  " + pw + "\n", pw},
		{"api_token: >-\n  " + tok + "\n", tok},
		{"export API_TOKEN=\\\n  " + tok + "\n", tok},
		{"secret = \"\"\"\n" + tok + "\n\"\"\"", tok},
		{"Password:\r\n  " + pw + "\r\n", pw},
	}, []string{
		"password:\n  - one\n  - two",
		"credentials:\n  username: bob\n  password: ${DB_PASS}",
		"password:\nnext_key: x",
		"Token:\n  Use the one from the vault",
		"{\n  \"password\":\n    \"" + pw + "\"\n}",
		"secret:\n  name: db-secret\n  key: password",
		"password:\n    hashlib.sha256(raw).hexdigest()\n",
	})
	// In JSON the value's line does not matter: JSON decodes it under its key.
	in := "{\n  \"password\":\n    \"" + pw + "\"\n}"
	if out, _ := New().JSON([]byte(in)); strings.Contains(string(out), pw) {
		t.Errorf("JSON with the value on the next line leaked: %s", out)
	}
}

// Class 4: hex keys, "0x", a JSON key with spaces, Laravel's "base64:" and a secret of words.
func TestRound2_HexSpacedBase64AndWords(t *testing.T) {
	hex := strings.Repeat("3f9a0c7e", 8)
	b64 := "dGhpcyBpcyBhIHRlc3Qga2V5IGZvciBsYXJhdmVs" + "MTIzNA=="
	checkCases(t, []struct{ in, secret string }{
		{"HMAC_KEY=" + hex, hex},
		{"AES_KEY=" + hex[:32], hex[:32]},
		{"PRIVATE_KEY=0x" + hex, hex},
		{"WEBHOOK_SECRET=" + hex, hex},
		{"APP_KEY=base64:" + b64, b64},
		{"JWT_SECRET=correct-horse-" + "battery-staple", "battery-staple"},
		{"SESSION_SECRET=purple.monkey." + "dishwasher.42", "dishwasher"},
	}, []string{
		"CACHE_KEY=" + hex,
		"commit_sha=" + hex,
		"secret_name=db-credentials-prod-eu",
		"JWT_SECRET=${JWT_SECRET}",
		"APP_KEY=base64:short",
		"api_secret_ref=secrets-manager.prod.db",
		"client_secret: my-oauth-app-client-secret",
	})
	for key, v := range map[string]string{"Secret Key": mixed(32), "Client Secret": mixed(32), "API Token": mixed(32)} {
		in := `{"` + key + `":"` + v + `"}`
		if out, _ := New().JSON([]byte(in)); strings.Contains(string(out), v) {
			t.Errorf("JSON key %q leaked: %s", key, out)
		}
	}
}

// Class 7: names that hold no secret word, each with its own value check.
func TestRound2_NamesWithoutASecretWord(t *testing.T) {
	sig := "k3Jd9QwXv2%2BbL8mN4pR7tY1uZ6aC0eF5gH" + "iJ%2FoS3%3D"
	phrase := "abandon ability able about above absent absorb abstract absurd abuse access " + "accident"
	checkCases(t, []struct{ in, secret string }{
		{"https://acct.blob.core.windows.net/c/f?sv=2022-11-02&se=2026-12-01&sig=" + sig, "oS3%3D"},
		{"Cookie set: sessionid=" + mixed(32), mixed(32)},
		{"PHPSESSID=" + mixed(26), mixed(26)},
		{`mnemonic: "` + phrase + `"`, "absurd abuse"},
		{"TOTP_SEED=JBSWY3DPEHPK3PXP" + "Q4ZT", "JBSWY3DPEHPK3PXPQ4ZT"},
	}, []string{
		// pin and otp are not checked: a hardware pin's number looks the same (A1d review)
		"pin = 1234",
		"PIN = 2024",
		`{"type":"gpio","pin":1023,"mode":"out"}`,
		`{"pin":"0000"}`,
		`"session_id":"0a7c2f4e-1b3d-4e5f-8a9b-0c1d2e3f4a5b"`,
		"sessionId=0a7c2f4e-1b3d-4e5f-8a9b-0c1d2e3f4a5b",
		"seed=42",
		"random_seed=1234567",
		"pin=13",
		"pinned=12345",
		"mapping=12345678",
		`mnemonic: "use a phrase"`,
		"https://x.example.com/a?sig=short",
		"otp_enabled=true",
	})
	if out, _ := New().JSON([]byte(`{"seed_phrase":"` + phrase + `"}`)); strings.Contains(string(out), "absurd") {
		t.Errorf("a seed phrase under its JSON key leaked: %s", out)
	}
}

// The unquoted form of the "$Name-{" and "$name-…(" passwords (#2124 reviews): a "$" value runs
// on through a balanced group, and isReference reads the whole.
func TestRound2_DollarValueThroughGroups(t *testing.T) {
	checkCases(t, []struct{ in, secret string }{
		{"x password=$Admin-" + "{Secret9}", "Secret9"},
		{"password: $Admin-" + "{Secret9}", "Secret9"},
		{"password: $abc-" + "def(Gh1)", "Gh1"},
		{"db password=$Monkey-" + "(Ban4na)x!", "Ban4na"},
		// a shell default can be a real password
		{"password: ${DB_PASSWORD:-Hnt7rQ" + "x2Lp9}", "Hnt7rQx2Lp9"},
	}, []string{
		"x password=${DB_PASS}",
		"password: $(cat /run/secrets/db)",
		"password: ${DB_PASSWORD:-changeme}",
		"x password=$pass-{suffix}",
		"password = $user->getPassword()",
		"password: $env{DB_PASS}",
	})
}

// Class 6: a bare value cut at punctuation. An environment line's value runs to the end of the
// line; ODBC's braced value is taken whole.
func TestRound2_EnvValueToEndOfLine(t *testing.T) {
	checkCases(t, []struct{ in, secret string }{
		{"DB_PASSWORD=aB3$xY" + "&9kLmQz", "&9kLmQz"},
		{"export API_TOKEN=aB(3xQ9" + "kLmZ2pR7vT4w", "kLmZ2pR7vT4w"},
		{"set DB_PASSWORD=aB3;xQ9" + "kLmZ", "xQ9kLmZ"},
		{"DB_PASSWORD=[aB3xQ9" + "kLmZ2p", "aB3xQ9kLmZ2p"},
		{"A=1\nDB_PASSWORD=Hnt7)rQx2" + "Lp9 # the db\nB=2", "rQx2Lp9"},
		{"DB_PASSWORD=Hnt7rQx2\\" + "Lp9w", "Lp9w"},
		{"Driver={SQL Server};Server=db;Uid=sa;Pwd={p@ss;w0" + "rd!xQ9};", "w0rd!xQ9"},
		{"Server=db;Password={Hnt7rQ" + "x2Lp9};", "Hnt7rQx2Lp9"},
	}, []string{
		"    password=make_password(raw),",
		"password=hash_password(raw)",
		"DB_PASSWORD=${DB_PASS}",
		"DB_PASSWORD=changeme # set me",
		"DB_PASSWORD=$DB_PASS",
		`<input password={pw} />`,
		`{"password":{"value":"x"}}`,
		"x DB_PASSWORD=pw",
	})
	// A long rejected env value does not hide a secret further along its line (A1d review).
	long := "AUTH_CONFIG=https://h.example.com/x;" + strings.Repeat("opt=v;", 45) + "password=Hq7#vR2" + "mXp9zL4"
	if out, _ := redact(long); strings.Contains(out, "mXp9zL4") {
		t.Errorf("a secret after a long rejected env value leaked: %q", out)
	}
	// A number in raw JSON is left to the JSON layer: String keeps the JSON valid.
	for _, in := range []string{`{"password":12345678}`, `{"a":1,"password": 87654321,"b":2}`} {
		if out, _ := redact(in); !json.Valid([]byte(out)) {
			t.Errorf("%s -> %s: invalid JSON", in, out)
		}
		if out, _ := New().JSON([]byte(in)); strings.Contains(string(out), "12345678") || strings.Contains(string(out), "87654321") {
			t.Errorf("%s: the JSON layer kept the number: %s", in, out)
		}
	}
	// A value with blanks on the rest of its line is not guessed at: the cut stays.
	if out, _ := redact("DB_PASSWORD=Hnt7rQx2Lp9&x and more words"); !strings.Contains(out, "&x and more words") {
		t.Errorf("a line with blanks changed past the cut: %q", out)
	}
}
