package pipeline

import (
	"context"
	"net/http"
	"time"
)

// Caller is who a connection binding says sent a request. A listener stores
// it on pctx.Caller after the binding admits the request.
type Caller struct {
	SessionID   string
	Subject     string
	Claims      map[string]string
	Credentials []string
	Expires     time.Time
	Grant       []byte
}

// Binding is the identity source for the requests on one connection. A
// listener calls Admit once per request, at its entry point, before it reads
// the request. When ok is false, Admit has written the refusal to w.
//
// Only a trusted identity source (a driver that owns the connection) attaches
// a binding. Refusal (#2086) and Record (#2089) join this interface later.
type Binding interface {
	Admit(w http.ResponseWriter, r *http.Request, host string) (c Caller, ok bool)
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
