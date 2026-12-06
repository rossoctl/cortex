package vmcontrol

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rossoctl/cortex/core/listener/httpx"
	"github.com/rossoctl/cortex/core/pipeline"
)

// TestMocaRefusal pins the MOCA egress contract's refusal shape byte for
// byte: status, X-Moca-Egress-Error, text/plain, and the body
// "<code>: <name>\n" — what the moca egress conformance suite's wantRefusal
// asserts for every refusal family. A change to any of the four breaks the
// conformance run, so this test is the in-tree stand-in for it.
func TestMocaRefusal(t *testing.T) {
	a := mocaRefusal(403, "destination_denied", "off.test")
	status, h, body := a.Violation.Render()
	if status != 403 {
		t.Errorf("status = %d, want 403", status)
	}
	if got := h.Get("X-Moca-Egress-Error"); got != "destination_denied" {
		t.Errorf("X-Moca-Egress-Error = %q, want destination_denied", got)
	}
	if got := h.Get("Content-Type"); got != "text/plain" {
		t.Errorf("Content-Type = %q, want text/plain", got)
	}
	if want := "destination_denied: off.test\n"; string(body) != want {
		t.Errorf("body = %q, want %q", body, want)
	}
	if a.Type != pipeline.Reject {
		t.Errorf("Type = %v, want Reject", a.Type)
	}
	// Render must not mutate the receiver's headers — the same action is
	// rendered once for the client and possibly read again for a row.
	if a.Violation.Headers.Get("Content-Type") != "" {
		t.Error("Render leaked a Content-Type into the action's own headers")
	}

	// The body is client-visible reflection of a client-named destination, so
	// a hostile "host" carrying HTML metacharacters is escaped, not echoed: the
	// refusal names the destination without becoming a rendering surface. For
	// every legitimate host — the conformance suite's included — EscapeString
	// is the identity, which is why the case above pins exact bytes.
	hostile := mocaRefusal(403, "destination_denied", `<script>x</script>`)
	_, _, hbody := hostile.Violation.Render()
	if want := "destination_denied: &lt;script&gt;x&lt;/script&gt;\n"; string(hbody) != want {
		t.Errorf("body = %q, want %q — HTML metacharacters must not reach the body raw", hbody, want)
	}
	if hostile.Violation.Reason != `<script>x</script>` {
		t.Error("Reason must stay raw — it never reaches the wire body and is read as data")
	}
}

// TestVMBindingRefusal checks that vmBinding.Refusal turns each refusal in
// Cortex's shape into moca's exact bytes, and drops the plugin's headers.
func TestVMBindingRefusal(t *testing.T) {
	cases := []struct {
		code       string
		status     int
		wantCode   string
		wantStatus int
		retryAfter bool
	}{
		{"destination_denied", 403, "destination_denied", 403, false},
		{"destination_private", 403, "destination_private", 403, false},
		{"upstream_unverified", 502, "upstream_unverified", 502, false},
		{"upstream_unreachable", 502, "upstream_unreachable", 502, false},
		{"misdirected_request", 421, "misdirected_request", 421, false},
		{"plaintext_credential", 403, "plaintext_credential", 403, false},
		{"request_cap", 429, "request_cap", 429, true},
		{"conn_cap", 429, "conn_cap", 429, false},
		{"", 0, "denied", pipeline.StatusFromCode(""), false},
	}
	const host = "api.test"
	b := &vmBinding{}
	for _, tc := range cases {
		t.Run(tc.wantCode, func(t *testing.T) {
			in := pipeline.DenyStatus(tc.status, tc.code, "x")
			if tc.retryAfter {
				in.Violation.Headers = http.Header{"Retry-After": {"7"}}
			}
			rec := httptest.NewRecorder()
			httpx.WriteRejection(rec, b.Refusal(in, host))
			if rec.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			if got := rec.Header().Get("Content-Type"); got != "text/plain" {
				t.Errorf("Content-Type = %q, want text/plain", got)
			}
			if got := rec.Header().Get("X-Moca-Egress-Error"); got != tc.wantCode {
				t.Errorf("X-Moca-Egress-Error = %q, want %q", got, tc.wantCode)
			}
			if want := tc.wantCode + ": " + host + "\n"; rec.Body.String() != want {
				t.Errorf("body = %q, want %q", rec.Body.String(), want)
			}
			if got := rec.Header().Values("Retry-After"); len(got) != 0 {
				t.Errorf("Retry-After = %q, want none", got)
			}
		})
	}
}
