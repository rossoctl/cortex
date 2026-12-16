package contextguru

import (
	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/cortex/core/pipeline"
)

// stripOwnHeaders removes every x-context-guru-* header from the request before it goes upstream.
// context-guru's host contract (the agent package) asks a host to do this: the headers talk to
// context-guru, and a provider must not see them. The generic match-and-strip lives in the library
// (agent.IsOwnHeader / agent.StripOwnHeaders, accountant#150 Track B). This stays as thin host glue
// so the deferred call site keeps reading pctx.Headers at run time, not at defer time.
//
// It runs on pctx.Headers, the headers the listener forwards: the forward proxy sends them as they
// are, and the ext_proc listener turns a removed header into a header mutation. The keep-alive keeper
// keeps the same header map for its pings, so a ping does not send them either. The plugin's own
// calls (selfCall) keep the sentinel: OnRequest returns before this runs on them.
func stripOwnHeaders(pctx *pipeline.Context) {
	agent.StripOwnHeaders(pctx.Headers)
}
