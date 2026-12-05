package pipeline

import (
	"context"
	"net/http"
)

// Caller is who a connection binding says sent a request. A listener stores
// it on pctx.Caller after the binding admits the request.
type Caller struct {
	SessionID string
	Subject   string
}

// Binding is the identity source for the requests on one connection. A
// listener calls Admit once per request, at its entry point, before it reads
// the request. When ok is false, Admit has written the refusal to w. It calls
// Response once on each upstream response that reaches the client.
//
// Only a trusted identity source (a driver that owns the connection) attaches
// a binding. Record (#2089) joins this interface later.
type Binding interface {
	Admit(w http.ResponseWriter, r *http.Request, host string) (c Caller, ok bool)

	// Refusal returns the answer for a refusal that the core or a plugin makes
	// for a request on this connection. a is the refusal in Cortex's shape (its
	// Violation keeps the code, the reason and any headers); host is the
	// destination host. A source that keeps Cortex's shape returns a.
	Refusal(a Action, host string) Action

	// Response runs on each upstream response to an admitted request, before any
	// plugin and the client see it. It may edit resp.Header in place. A non-nil
	// result is a refusal: the core closes resp.Body and writes the refusal
	// through the refusal writer (so Refusal shapes it).
	Response(r *http.Request, resp *http.Response) *Action
}

type bindingCtxKey struct{}

// WithBinding returns a copy of ctx that carries b.
func WithBinding(ctx context.Context, b Binding) context.Context {
	return context.WithValue(ctx, bindingCtxKey{}, b)
}

// BindingFrom returns the binding that WithBinding put in ctx.
func BindingFrom(ctx context.Context) (Binding, bool) {
	b, ok := ctx.Value(bindingCtxKey{}).(Binding)
	return b, ok
}
