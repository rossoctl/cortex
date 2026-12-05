package pipeline

import (
	"context"
	"crypto/tls"
	"crypto/x509"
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
// a binding.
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

	// Intercept decides an admitted CONNECT, after the allowlist and the address
	// check and before the dial. dialAddr is the checked address.
	//   (nil, true):  an opaque tunnel. The core's own interception rules
	//                 (tls_bridge) are not consulted for this CONNECT.
	//   (t, true):    intercept, with t.
	//   (_, false):   Intercept has answered w. Nothing is dialed.
	Intercept(w http.ResponseWriter, r *http.Request, host string, port int, dialAddr string) (Tunnel, bool)

	// Record receives the one terminal outcome of each admitted request.
	Record(r *http.Request, o RequestOutcome)
}

// RequestOutcome is how one admitted request ended, in terms that any
// binding can use. The core has no credential type: a driver that injects
// a credential puts what it needs in the Note that Tunnel.Outbound
// returned, and reads it back in Record.
//
// Not named Outcome: pipeline already exports an Outcome for plugin
// accounting (#2089's seam block calls this type Outcome; the clash with
// the exported plugin Outcome forced the longer name).
type RequestOutcome struct {
	Status      int
	Code        string // the refusal code, "" when the request was not refused
	Tunnel      bool   // an opaque CONNECT
	Intercepted bool   // a CONNECT that a Tunnel opened
	DialAddr    string // the checked address that was dialed, "" when none
	BytesUp     int64
	BytesDown   int64
	Note        any // what Tunnel.Outbound returned for this request (#2088), else nil
}

// Tunnel is one intercepted connection. The driver keeps its own
// per-connection state in it (for example, which credential each path prefix
// used).
type Tunnel interface {
	// TLS is the configuration for both legs of the connection.
	TLS() TunnelTLS
	// Outbound runs on each decrypted request after the outbound pipeline, as
	// the last step before the upstream send. When ok is false, it has answered
	// w and the core sends nothing.
	Outbound(w http.ResponseWriter, r *http.Request) (note any, ok bool)
}

// TunnelTLS is the TLS configuration of one Tunnel: both legs, the guest's and
// the upstream's.
type TunnelTLS struct {
	// Certificate mints the leaf that the guest sees for host.
	Certificate func(host string) (*tls.Certificate, error)
	// NextProtos are offered on both legs.
	NextProtos []string
	// RootCAs verify the upstream. nil means the system roots.
	RootCAs *x509.CertPool
	// MinVersion applies to both legs.
	MinVersion uint16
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
