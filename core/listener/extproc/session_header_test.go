package extproc

import (
	"context"
	"io"
	"slices"
	"strconv"
	"testing"
	"time"

	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"

	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
)

// chanStream is an ExternalProcessor stream that the test drives one message at
// a time, so two streams can interleave (a request, another stream, then the
// first stream's response).
type chanStream struct {
	extprocv3.ExternalProcessor_ProcessServer
	in   chan *extprocv3.ProcessingRequest
	out  chan *extprocv3.ProcessingResponse
	done chan struct{}
}

func (c *chanStream) Context() context.Context { return context.Background() }
func (c *chanStream) Send(r *extprocv3.ProcessingResponse) error {
	c.out <- r
	return nil
}
func (c *chanStream) Recv() (*extprocv3.ProcessingRequest, error) {
	r, ok := <-c.in
	if !ok {
		return nil, io.EOF
	}
	return r, nil
}

func startStream(srv *Server) *chanStream {
	c := &chanStream{in: make(chan *extprocv3.ProcessingRequest), out: make(chan *extprocv3.ProcessingResponse), done: make(chan struct{})}
	go func() {
		defer close(c.done)
		_ = srv.Process(c)
	}()
	return c
}

func (c *chanStream) send(r *extprocv3.ProcessingRequest) *extprocv3.ProcessingResponse {
	c.in <- r
	return <-c.out
}

// request sends one request phase and returns the response that ends it. With
// bodyPhase the request carries a body, so the listener asks for it and runs
// handleOutboundBody; without it the request ends on its headers.
func (c *chanStream) request(bodyPhase bool, kv ...string) *extprocv3.ProcessingResponse {
	if !bodyPhase {
		return c.send(&extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_RequestHeaders{
			RequestHeaders: &extprocv3.HttpHeaders{Headers: makeHeaders(kv...), EndOfStream: true}}})
	}
	body := []byte("{}")
	kv = append(kv, "content-length", strconv.Itoa(len(body)))
	c.send(&extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_RequestHeaders{
		RequestHeaders: &extprocv3.HttpHeaders{Headers: makeHeaders(kv...)}}})
	return c.send(&extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_RequestBody{
		RequestBody: &extprocv3.HttpBody{Body: body, EndOfStream: true}}})
}

// finish sends a body-less response and ends the stream.
func (c *chanStream) finish() {
	c.send(&extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_ResponseHeaders{
		ResponseHeaders: &extprocv3.HttpHeaders{Headers: makeHeaders(":status", "200"), EndOfStream: true}}})
	close(c.in)
	<-c.done
}

// runExchange runs one whole request and response on srv and returns the
// request-phase response.
func runExchange(srv *Server, bodyPhase bool, kv ...string) *extprocv3.ProcessingResponse {
	c := startStream(srv)
	resp := c.request(bodyPhase, kv...)
	c.finish()
	return resp
}

// pinProbe records what the pipeline saw and keeps the last request's Context.
// It records an invocation in both phases, so each phase gives a row.
type pinProbe struct {
	dirs     []pipeline.Direction
	sources  []pipeline.SessionSource
	idents   []pipeline.Identity
	cortexSe []string
	last     *pipeline.Context
}

func (*pinProbe) Name() string { return "pin-probe" }
func (*pinProbe) Capabilities() pipeline.PluginCapabilities {
	return pipeline.PluginCapabilities{ReadsBody: true}
}
func (p *pinProbe) OnRequest(_ context.Context, pctx *pipeline.Context) pipeline.Action {
	p.dirs = append(p.dirs, pctx.Direction)
	p.sources = append(p.sources, pctx.SessionSource)
	p.idents = append(p.idents, pctx.Identity)
	p.cortexSe = append(p.cortexSe, pctx.Headers.Get("X-Cortex-Session"))
	p.last = pctx
	pctx.Record(pipeline.Invocation{Plugin: "pin-probe", Action: pipeline.ActionObserve, Phase: pipeline.InvocationPhaseRequest})
	return pipeline.Action{Type: pipeline.Continue}
}
func (p *pinProbe) OnResponse(_ context.Context, pctx *pipeline.Context) pipeline.Action {
	pctx.Record(pipeline.Invocation{Plugin: "pin-probe", Action: pipeline.ActionObserve, Phase: pipeline.InvocationPhaseResponse})
	return pipeline.Action{Type: pipeline.Continue}
}

// newPinServer builds a Server whose both pipelines hold their own pinProbe.
func newPinServer(t *testing.T, configure func(*Server)) (srv *Server, out, in *pinProbe, store *session.Store) {
	t.Helper()
	out, in = &pinProbe{}, &pinProbe{}
	op, err := pipeline.New([]pipeline.Plugin{out})
	if err != nil {
		t.Fatal(err)
	}
	ip, err := pipeline.New([]pipeline.Plugin{in})
	if err != nil {
		t.Fatal(err)
	}
	store = session.New(5*time.Minute, 100, 100)
	t.Cleanup(store.Close)
	srv = &Server{OutboundPipeline: pipeline.NewHolder(op), InboundPipeline: pipeline.NewHolder(ip), Sessions: store}
	if configure != nil {
		configure(srv)
	}
	return srv, out, in, store
}

// rows returns the events of session id with phase ph.
func rows(store *session.Store, id string, ph pipeline.SessionPhase) []pipeline.SessionEvent {
	v := store.View(id)
	if v == nil {
		return nil
	}
	var r []pipeline.SessionEvent
	for _, e := range v.Events {
		if e.Phase == ph {
			r = append(r, e)
		}
	}
	return r
}

// removedNames is the RemoveHeaders list of a request-phase response.
func removedNames(resp *extprocv3.ProcessingResponse) []string {
	if h := resp.GetRequestHeaders(); h != nil {
		return h.GetResponse().GetHeaderMutation().GetRemoveHeaders()
	}
	return resp.GetRequestBody().GetResponse().GetHeaderMutation().GetRemoveHeaders()
}

// set is the SetHeaders keys of a request-phase response.
func setKeys(resp *extprocv3.ProcessingResponse) []string {
	m := resp.GetRequestHeaders().GetResponse().GetHeaderMutation()
	if m == nil {
		m = resp.GetRequestBody().GetResponse().GetHeaderMutation()
	}
	var k []string
	for _, o := range m.GetSetHeaders() {
		k = append(k, o.GetHeader().GetKey())
	}
	return k
}

var phases = []struct {
	name string
	body bool
}{{"headers", false}, {"body", true}}

func outboundKV(kv ...string) []string {
	return append([]string{"x-authbridge-direction", "outbound", ":method", "POST", ":path", "/v1", ":authority", "api.example.com"}, kv...)
}

func explicitList(s *Server) { s.SessionIDHeaders = []string{"x-platform-session"} }

func TestExtProc_HeaderSessionsSeparate(t *testing.T) {
	for _, ph := range phases {
		t.Run(ph.name, func(t *testing.T) {
			srv, out, _, store := newPinServer(t, explicitList)
			runExchange(srv, ph.body, outboundKV("x-platform-session", "a")...)
			runExchange(srv, ph.body, outboundKV("x-platform-session", "b")...)
			for _, id := range []string{"a", "b"} {
				req, resp := rows(store, id, pipeline.SessionRequest), rows(store, id, pipeline.SessionResponse)
				if len(req) != 1 || len(resp) != 1 {
					t.Fatalf("session %s: %d request and %d response rows, want 1 and 1", id, len(req), len(resp))
				}
				if req[0].SessionHeader != "x-platform-session" {
					t.Errorf("session %s: sessionHeader %q, want x-platform-session", id, req[0].SessionHeader)
				}
			}
			for i, src := range out.sources {
				if src != pipeline.SessionSourceHeader {
					t.Errorf("request %d: SessionSource %q, want %q", i, src, pipeline.SessionSourceHeader)
				}
			}
		})
	}
}

func TestExtProc_HeaderSessionFirstEvent(t *testing.T) {
	for _, ph := range phases {
		t.Run(ph.name, func(t *testing.T) {
			srv, _, _, store := newPinServer(t, explicitList)
			runExchange(srv, ph.body, outboundKV("x-platform-session", "a")...)
			if n := len(rows(store, "a", pipeline.SessionRequest)); n != 1 {
				t.Errorf("session a holds %d request rows, want 1", n)
			}
			if v := store.View(session.DefaultSessionID); v != nil {
				t.Errorf("the default session holds %d events, want none", len(v.Events))
			}
		})
	}
}

func TestExtProc_NoHeaderFallsBackToActive(t *testing.T) {
	for _, ph := range phases {
		t.Run(ph.name, func(t *testing.T) {
			srv, out, _, store := newPinServer(t, explicitList)
			store.Append("act", pipeline.SessionEvent{Direction: pipeline.Outbound, Phase: pipeline.SessionRequest})
			runExchange(srv, ph.body, outboundKV()...)
			req := rows(store, "act", pipeline.SessionRequest)
			if len(req) != 2 || len(rows(store, "act", pipeline.SessionResponse)) != 1 {
				t.Fatalf("active session holds %d request rows, want 2 (seed + this request) and one response", len(req))
			}
			if req[1].SessionHeader != "" || out.sources[0] == pipeline.SessionSourceHeader {
				t.Errorf("a request with no header is filed as named: header %q source %q", req[1].SessionHeader, out.sources[0])
			}
		})
	}
}

func TestExtProc_NilListKeepsOldBehaviour(t *testing.T) {
	for _, ph := range phases {
		t.Run(ph.name, func(t *testing.T) {
			srv, out, _, store := newPinServer(t, nil)
			store.Append("act", pipeline.SessionEvent{Direction: pipeline.Outbound, Phase: pipeline.SessionRequest})
			resp := runExchange(srv, ph.body, outboundKV("x-platform-session", "a", "x-cortex-session", "s1")...)
			if store.View("a") != nil {
				t.Error("with no explicit list a header named the session")
			}
			if n := len(rows(store, "act", pipeline.SessionRequest)); n != 2 {
				t.Errorf("active session holds %d request rows, want 2", n)
			}
			if out.last.OutboundSessionID != "" {
				t.Errorf("OutboundSessionID %q, want empty", out.last.OutboundSessionID)
			}
			if len(removedNames(resp)) != 0 {
				t.Errorf("RemoveHeaders %v, want none", removedNames(resp))
			}
		})
	}
}

func TestExtProc_ResponseFilesUnderPinnedSession(t *testing.T) {
	for _, ph := range phases {
		t.Run(ph.name, func(t *testing.T) {
			srv, _, _, store := newPinServer(t, explicitList)
			first := startStream(srv)
			first.request(ph.body, outboundKV("x-platform-session", "a")...)
			runExchange(srv, ph.body, outboundKV("x-platform-session", "b")...)
			if got := store.ActiveSession(); got != "b" {
				t.Fatalf("active session %q, want b", got)
			}
			first.finish()
			if n := len(rows(store, "a", pipeline.SessionResponse)); n != 1 {
				t.Errorf("session a holds %d response rows, want 1", n)
			}
			if n := len(rows(store, "b", pipeline.SessionResponse)); n != 1 {
				t.Errorf("session b holds %d response rows, want 1 (its own)", n)
			}
		})
	}
}

func TestExtProc_AttributionHeadersStripped(t *testing.T) {
	for _, ph := range phases {
		t.Run(ph.name, func(t *testing.T) {
			srv, out, _, _ := newPinServer(t, explicitList)
			resp := runExchange(srv, ph.body, outboundKV("x-cortex-session", "s1", "x-cortex-proc", "p@1")...)
			for _, h := range []string{"x-cortex-session", "x-cortex-proc"} {
				if !slices.Contains(removedNames(resp), h) {
					t.Errorf("RemoveHeaders %v does not hold %s", removedNames(resp), h)
				}
			}
			if out.cortexSe[0] != "" {
				t.Errorf("a plugin saw X-Cortex-Session %q", out.cortexSe[0])
			}
		})
	}
}

// denyProbe rejects every request and records an invocation, so the listener
// files a deny row.
type denyProbe struct{}

func (denyProbe) Name() string { return "deny-probe" }
func (denyProbe) Capabilities() pipeline.PluginCapabilities {
	return pipeline.PluginCapabilities{ReadsBody: true}
}
func (denyProbe) OnRequest(_ context.Context, pctx *pipeline.Context) pipeline.Action {
	pctx.Record(pipeline.Invocation{Plugin: "deny-probe", Action: pipeline.ActionDeny, Phase: pipeline.InvocationPhaseRequest})
	return pipeline.Action{Type: pipeline.Reject, Violation: &pipeline.Violation{Code: "denied", Reason: "test"}}
}
func (denyProbe) OnResponse(context.Context, *pipeline.Context) pipeline.Action {
	return pipeline.Action{Type: pipeline.Continue}
}

func TestExtProc_DenyFilesUnderPinnedSession(t *testing.T) {
	for _, ph := range phases {
		t.Run(ph.name, func(t *testing.T) {
			srv, _, _, store := newPinServer(t, explicitList)
			p, err := pipeline.New([]pipeline.Plugin{denyProbe{}})
			if err != nil {
				t.Fatal(err)
			}
			srv.OutboundPipeline = pipeline.NewHolder(p)
			store.Append("act", pipeline.SessionEvent{Direction: pipeline.Outbound, Phase: pipeline.SessionRequest})
			c := startStream(srv)
			if c.request(ph.body, outboundKV("x-platform-session", "a")...).GetImmediateResponse() == nil {
				t.Fatal("the request was not rejected")
			}
			close(c.in)
			<-c.done
			if n := len(rows(store, "a", pipeline.SessionDenied)); n != 1 {
				t.Errorf("session a holds %d deny rows, want 1", n)
			}
			if n := len(rows(store, "act", pipeline.SessionDenied)); n != 0 {
				t.Errorf("the active session holds %d deny rows, want 0", n)
			}
		})
	}
}
