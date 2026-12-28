package forwardproxy

import (
	"net/http"
	"testing"

	"github.com/rossoctl/cortex/core/pipeline"
)

// The listener's failure reaches pctx even with no session store, so a Finisher (the
// accountant.request event) reads it on every deployment, not only where the session API is on.
func TestRecordOutboundResponseEvent_SetsFailureWithoutSessions(t *testing.T) {
	s := &Server{}
	pctx := &pipeline.Context{}
	fail := &pipeline.EventError{Kind: "upstream_timeout"}
	s.recordOutboundResponseEvent(pctx, http.StatusBadGateway, fail)
	if got := pctx.Failure(); got != fail {
		t.Fatalf("pctx.Failure() = %v, want the fail the listener recorded", got)
	}
	// A later row with no failure (a resent request that was answered) clears it.
	s.recordOutboundResponseEvent(pctx, http.StatusOK, nil)
	if got := pctx.Failure(); got != nil {
		t.Errorf("pctx.Failure() = %v, want nil after a row with no failure", got)
	}
}
