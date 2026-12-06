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

// refusalCodeKey is the context key refuse stores a refusal's answer under.
type refusalCodeKey struct{}

// refusalAnswer is what refuse stored on the request: the violation's code and
// the status the client actually got. The status differs from the violation's
// own when a binding's Refusal reshaped the answer.
type refusalAnswer struct {
	code   string
	status int
}

// refusalCode returns the code of the violation refuse wrote for r, or "" when
// r never went through refuse.
func refusalCode(r *http.Request) string {
	a, _ := refusalAnswerOf(r)
	return a.code
}

// refusalStatus returns the status refuse wrote for r, or 0 when r never went
// through refuse. The outcome builder reads it where pctx.StatusCode is still
// zero, which is every refusal path: those leave it zero on purpose, so the
// Finisher's OutcomeFromContext keeps reading the refusal as a denial.
func refusalStatus(r *http.Request) int {
	a, _ := refusalAnswerOf(r)
	return a.status
}

// refusalAnswerOf is the answer refuse stored for r, if any.
func refusalAnswerOf(r *http.Request) (refusalAnswer, bool) {
	a, ok := r.Context().Value(refusalCodeKey{}).(refusalAnswer)
	return a, ok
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
	status := refuseWritten(w, r, a, pctx)
	// Replace r in place so the answer reaches the caller's r: the outcome builder
	// in #2089 reads it after the handler returns.
	*r = *r.WithContext(context.WithValue(r.Context(), refusalCodeKey{}, refusalAnswer{code: v.Code, status: status}))
	return status
}

// refuseWritten is refuse's writing half: it puts the answer on w and returns
// the status it wrote.
func refuseWritten(w http.ResponseWriter, r *http.Request, a pipeline.Action, pctx *pipeline.Context) int {
	if b, ok := pipeline.BindingFrom(r.Context()); ok {
		shaped := b.Refusal(a, requestHost(r))
		httpx.WriteRejection(w, shaped)
		status, _, _ := shaped.Violation.Render()
		return status
	}
	if egressCodes[a.Violation.Code] {
		w.Header().Set(headerEgressError, a.Violation.Code)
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
