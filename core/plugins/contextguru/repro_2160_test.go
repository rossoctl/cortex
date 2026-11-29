package contextguru

import (
	"testing"

	cgconfig "github.com/rossoctl/context-guru/config"
	"github.com/rossoctl/cortex/core/pipeline"
)

// Fixes cortex#2160: context-guru removed keepalive.Record.Agent (the raw User-Agent string) in
// favor of Record.Identity (agent.Client, from agent.Identify). recordFor must set Identity from
// the request's own headers, not leave it at its zero value.
func TestRecordForSetsIdentityFromHeaders(t *testing.T) {
	pol := cachePolicy(cgconfig.CacheConfig{KeepAlive: true})
	pctx := finishedPctx(200, pipeline.AgentRoleMain)
	pctx.Headers.Set("User-Agent", "claude-cli/1.0.0 (external, cli)")

	r, ok := recordFor(pctx, "s1", pol, nil, logEmitter{})
	if !ok {
		t.Fatal("recordFor did not record a finished main-thread request")
	}
	if r.Identity.Label == "" || r.Identity.Label == "unknown" {
		t.Fatalf("recordFor did not identify the client from its User-Agent: identity = %+v", r.Identity)
	}
}
