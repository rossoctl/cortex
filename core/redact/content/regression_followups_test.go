package content

import (
	"strings"
	"testing"
)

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
	// Kept: the eval metric and test outcomes.
	for _, in := range []string{
		`{"pass@1": 0.8523, "pass@10": 0.9312, "pass@k": 0.97}`,
		`{"pass@1": "85.23%", "pass@k": "97%"}`,
		`{"pass_rate": "98.5%", "Pass Rate": "98.5%", "pass_at_1": "85%"}`,
		`{"pass1": "Hnt7rQx2Lp", "pass_count": 197, "Pass/Fail": "Passed"}`,
		"pass@1=0.85 pass@k=0.97",
	} {
		if out, _ := redactJSON(in); out != in {
			t.Errorf("JSON %s changed: %s", in, out)
		}
		if b, _ := New().Bytes([]byte(in)); string(b) != in {
			t.Errorf("Bytes %s changed: %s", in, b)
		}
	}
}
