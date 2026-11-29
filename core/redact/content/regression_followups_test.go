package content

import (
	"strings"
	"testing"
)

// From the review of #2125 (json.go:217): a "value" named by its sibling "name", "key" or "type"
// takes that name as its key: a Kubernetes env entry, a HAR or Postman header, Keycloak's
// credentials, and the same inside a tool result's JSON string.
func TestFollowups_SiblingNameAndValue(t *testing.T) {
	pw, hex := "Hnt7rQx2Lp", "9f86d081884c7d659a2feaa0c55ad015"
	for _, in := range []string{
		`{"env":[{"name":"DB_PASSWORD","value":"` + pw + `"}]}`,
		`{"env":[{"value":"` + pw + `","name":"DB_PASSWORD"}]}`, // the name after the value
		`{"env":[{"name":"API_KEY","value":"` + hex + `"}]}`,
		`{"headers":[{"name":"x-api-key","value":"` + hex + `"}]}`,
		`{"credentials":[{"type":"password","value":"` + pw + `","temporary":false}]}`,
		`{"content":"{\"spec\":{\"env\":[{\"name\":\"DB_PASSWORD\",\"value\":\"` + pw + `\"}]}}"}`,
		`{"Tags":[{"Key":"DB_PASSWORD","Value":"` + pw + `"}]}`, // AWS
		`{"Parameters":[{"Name":"db password","Value":"` + pw + `"}]}`,
	} {
		out, st := redactJSON(in)
		if strings.Contains(out, pw) || strings.Contains(out, hex) || len(st.Redacted) == 0 {
			t.Errorf("%s\n-> %s", in, out)
		}
		mustBeJSON(t, in, out)
	}
	// Kept: values whose sibling names no secret, and a value with no sibling name.
	for _, in := range []string{
		`{"env":[{"name":"PORT","value":"8080"},{"name":"LOG_LEVEL","value":"debug"}]}`,
		`{"headers":[{"name":"Accept","value":"application/json"}]}`,
		`{"type":"text","value":"the password policy needs 12 characters"}`,
		`{"value":"` + pw + `"}`,
		`{"name":"DB_PASSWORD","value":""}`,
		// Prose under "name" names no secret.
		`{"name":"How to reset your password","value":"Click the link we sent and choose a new one"}`,
		`{"Key":"Environment","Value":"production"}`,
	} {
		if out, st := redactJSON(in); out != in {
			t.Errorf("%s changed: %s (%+v)", in, out, st)
		}
	}
}

// From the review of #2125 (keyword.go:134): the pass@k change kept "pass" before any number or
// "k", so db_pass_1, smtp_pass_2, pass_k and pass_through, which main redacted, were kept. A
// number or "k" makes "pass" a metric only in the metric's own spelling, with "@".
func TestFollowups_PassNamesAgainstMetrics(t *testing.T) {
	pw := "Hnt7rQx2Lp"
	for _, in := range []string{
		"db_pass_1=" + pw,
		"smtp_pass_2: " + pw,
		`{"user_pass_2": "` + pw + `"}`,
		"pass_k=" + pw,
		"pass_through=" + pw,
		"PASS_THROUGH=" + pw,
		`{"db-pass.1": "` + pw + `"}`,
	} {
		if b, _ := New().Bytes([]byte(in)); strings.Contains(string(b), pw) {
			t.Errorf("Bytes %s: kept: %s", in, b)
		}
		if strings.HasPrefix(in, "{") {
			if out, _ := redactJSON(in); strings.Contains(out, pw) {
				t.Errorf("JSON %s: kept: %s", in, out)
			}
		}
	}
	// From the review of #2173: an "@" after the password's name and number is no metric. (The
	// text rule reads the name after the "@" in "DB_PASS_1@PRIMARY=", as it did before.)
	for _, in := range []string{`{"DB_PASS_1@PRIMARY": "` + pw + `"}`, `{"db_pass_2@replica": "` + pw + `"}`} {
		if out, _ := redactJSON(in); strings.Contains(out, pw) {
			t.Errorf("JSON %s: kept: %s", in, out)
		}
	}
	// Kept: the eval metric and test outcomes.
	for _, in := range []string{
		`{"pass@1": 0.8523, "pass@10": 0.9312, "pass@k": 0.97}`,
		`{"pass@1": "85.23%", "pass@k": "97%"}`,
		`{"pass_rate": "98.5%", "Pass Rate": "98.5%", "pass_at_1": "85%"}`,
		`{"pass1": "Hnt7rQx2Lp", "pass_count": 197, "Pass/Fail": "Passed"}`,
		"pass@1=0.85 pass@k=0.97",
		// tau-bench's pass^k, and the metric in capitals: no environment variable has "@" or "^".
		`{"pass^1": 0.61, "pass^k": 0.42, "pass^8": "0.25"}`,
		`{"PASS@1": 0.85, "PASS@K": 0.97, "Pass@k": "97%", "PASS^K": 0.4}`,
		"PASS@1=0.85 PASS@K=0.97 pass^k=0.42",
		`{"pass@n": 0.8523, "pass@N": 0.91, "Pass@N": "91%"}`, // best of N
	} {
		if out, _ := redactJSON(in); out != in {
			t.Errorf("JSON %s changed: %s", in, out)
		}
		if b, _ := New().Bytes([]byte(in)); string(b) != in {
			t.Errorf("Bytes %s changed: %s", in, b)
		}
	}
}
