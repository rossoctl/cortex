package forwardproxy

import (
	"context"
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

// refusalCodeKey is the context key refuse stores a refusal's code under.
type refusalCodeKey struct{}

// refusalCode returns the code of the violation refuse wrote for r, or "" when
// r never went through refuse.
func refusalCode(r *http.Request) string {
	code, _ := r.Context().Value(refusalCodeKey{}).(string)
	return code
}

// refuse writes the refusal a to w for r and returns the status it wrote —
// which a binding's Refusal may have changed from a's own, so callers
// recording pctx.StatusCode take it from here and not from rendering a
// again. pctx is non-nil only at a site that wrote a plugin result with
// WriteRejectionForRequest, so that the MCP rewrite can run; on that path the
// written status can differ (a JSON-RPC frame goes out at 200) and the
// return stays the violation's own.
//
// It is the only writer of the package's error answers. A request with a binding gets the
// binding's shape, with no MCP rewrite. A request without one gets Cortex's shape.
func refuse(w http.ResponseWriter, r *http.Request, a pipeline.Action, pctx *pipeline.Context) int {
	// Copy: plugins can share one Violation between requests.
	v := *a.Violation
	if v.Code == "" {
		v.Code = "denied"
	}
	a.Violation = &v
	// Replace r in place so the code reaches the caller's r: the outcome builder in
	// #2089 reads it after the handler returns.
	*r = *r.WithContext(context.WithValue(r.Context(), refusalCodeKey{}, v.Code))
	if b, ok := pipeline.BindingFrom(r.Context()); ok {
		shaped := b.Refusal(a, requestHost(r))
		httpx.WriteRejection(w, shaped)
		status, _, _ := shaped.Violation.Render()
		return status
	}
	if egressCodes[v.Code] {
		w.Header().Set(headerEgressError, v.Code)
	}
	if pctx != nil {
		httpx.WriteRejectionForRequest(w, a, pctx)
	} else {
		httpx.WriteRejection(w, a)
	}
	status, _, _ := a.Violation.Render()
	return status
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
