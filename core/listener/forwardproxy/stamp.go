package forwardproxy

import (
	"net/http"

	"github.com/rossoctl/cortex/core/attribution"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
)

// stampAttribution sets the attribution headers on h from what this proxy resolved for
// pctx. An empty value sets no header, and the default session is not a claim to stamp.
// The client's own copies were already removed (attribution.Strip in handleRequest).
func stampAttribution(h http.Header, pctx *pipeline.Context) {
	set := func(k, v string) {
		if v != "" {
			h.Set(k, v)
		}
	}
	if sid := pctx.OutboundSessionID; sid != session.DefaultSessionID {
		set(attribution.HeaderSession, sid)
	}
	set(attribution.HeaderProc, pctx.AttributedProc())
	if c := pctx.ClientInfo(); c != nil {
		set(attribution.HeaderAgent, c.Name)
	}
	set(attribution.HeaderChain, pctx.ParentSession())
}
