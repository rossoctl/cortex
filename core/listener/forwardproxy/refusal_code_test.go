package forwardproxy

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rossoctl/cortex/core/pipeline"
)

// refusalCode keeps the code of the violation refuse wrote for r, so the outcome
// builder in #2089 can fill Outcome.Code.
func TestRefuseStoresCodeOnRequest(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "http://upstream.example/path", nil)
	refuse(httptest.NewRecorder(), r, pipeline.DenyStatus(http.StatusForbidden, "destination_denied", "denied"), nil)
	if got := refusalCode(r); got != "destination_denied" {
		t.Fatalf("refusalCode after refuse = %q, want %q", got, "destination_denied")
	}
}

// refuse fills an empty code with "denied"; that value is what gets stored.
func TestRefuseStoresDefaultCode(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "http://upstream.example/path", nil)
	refuse(httptest.NewRecorder(), r, pipeline.DenyStatus(http.StatusForbidden, "", "denied"), nil)
	if got := refusalCode(r); got != "denied" {
		t.Fatalf("refusalCode for an empty code = %q, want %q", got, "denied")
	}
}

// A request that never went through refuse yields "".
func TestRefusalCodeWithoutRefusal(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "http://upstream.example/path", nil)
	if got := refusalCode(r); got != "" {
		t.Fatalf("refusalCode without refuse = %q, want %q", got, "")
	}
}
