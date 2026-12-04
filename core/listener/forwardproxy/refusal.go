package forwardproxy

import (
	"net/http"

	"github.com/rossoctl/cortex/core/listener/httpx"
	"github.com/rossoctl/cortex/core/listener/internal/bodyread"
	"github.com/rossoctl/cortex/core/pipeline"
)

// codeUpstreamUnreachable is the code of a refusal for an origin that the proxy could not
// reach: a dial, resolve or round-trip failure.
const codeUpstreamUnreachable = "upstream_unreachable"

// egressCodes are the refusal codes that also get the X-Cortex-Egress-Error header on a
// request without a binding.
var egressCodes = map[string]bool{
	"destination_denied":                 true,
	"no_binding":                         true,
	pipeline.ErrorKindDestinationPrivate: true,
	pipeline.ErrorKindUpstreamUnverified: true,
	codeUpstreamUnreachable:              true,
}

// refuse writes the refusal a to w for r. pctx is non-nil only at a site that wrote a
// plugin result with WriteRejectionForRequest, so that the MCP rewrite can run.
//
// It is the only writer of the package's error answers. A request with a binding gets the
// binding's shape, with no MCP rewrite. A request without one gets Cortex's shape.
func refuse(w http.ResponseWriter, r *http.Request, a pipeline.Action, pctx *pipeline.Context) {
	// Copy: plugins can share one Violation between requests.
	v := *a.Violation
	if v.Code == "" {
		v.Code = "denied"
	}
	a.Violation = &v
	if b, ok := pipeline.BindingFrom(r.Context()); ok {
		httpx.WriteRejection(w, b.Refusal(a, requestHost(r)))
		return
	}
	if egressCodes[v.Code] {
		w.Header().Set(headerEgressError, v.Code)
	}
	if pctx != nil {
		httpx.WriteRejectionForRequest(w, a, pctx)
		return
	}
	httpx.WriteRejection(w, a)
}

// upstreamUnreachable is the 502 for an origin that the proxy could not reach.
func upstreamUnreachable() pipeline.Action {
	return pipeline.DenyStatus(http.StatusBadGateway, codeUpstreamUnreachable, "upstream request failed")
}

// requestBodyRefusal is the answer for a request body that could not be buffered: 413 for
// an overrun, else 400 (see bodyread.Rejection).
func requestBodyRefusal(err error) pipeline.Action {
	if status, _ := bodyread.Rejection(err); status == http.StatusRequestEntityTooLarge {
		return pipeline.DenyStatus(status, "request_too_large", "request body too large")
	}
	return pipeline.DenyStatus(http.StatusBadRequest, "bad_request", "request body unreadable")
}
