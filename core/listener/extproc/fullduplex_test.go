package extproc

import (
	"bytes"
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extprocfilterv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/ext_proc/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"

	"github.com/rossoctl/cortex/core/cost/event"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/plugins/inferenceparser"
	"github.com/rossoctl/cortex/core/session"
)

// fdBodyProbe reads the request body and counts its runs.
type fdBodyProbe struct {
	runs   int
	body   []byte
	reject bool
}

func (p *fdBodyProbe) Name() string { return "fd-body-probe" }
func (p *fdBodyProbe) Capabilities() pipeline.PluginCapabilities {
	return pipeline.PluginCapabilities{ReadsBody: true}
}
func (p *fdBodyProbe) OnRequest(_ context.Context, pctx *pipeline.Context) pipeline.Action {
	p.runs++
	p.body = append([]byte(nil), pctx.Body...)
	if p.reject {
		return pipeline.Deny("fd.denied", "denied at body end")
	}
	return pipeline.Action{Type: pipeline.Continue}
}
func (p *fdBodyProbe) OnResponse(context.Context, *pipeline.Context) pipeline.Action {
	return pipeline.Action{Type: pipeline.Continue}
}

// fdRewrite rewrites the request body and keeps the pctx for the test to read.
type fdRewrite struct {
	bodyMutatorPlugin
	pctx *pipeline.Context
}

func (p *fdRewrite) OnRequest(ctx context.Context, pctx *pipeline.Context) pipeline.Action {
	p.pctx = pctx
	return p.bodyMutatorPlugin.OnRequest(ctx, pctx)
}

// fdServer is a full-duplex Server with plugins on the outbound pipeline and a session store.
func fdServer(t *testing.T, plugins ...pipeline.Plugin) (*Server, *session.Store) {
	t.Helper()
	p, err := pipeline.New(plugins)
	if err != nil {
		t.Fatal(err)
	}
	empty, err := pipeline.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	store := session.New(0, 100, 100)
	t.Cleanup(func() { store.Close() })
	return &Server{
		OutboundPipeline: pipeline.NewHolder(p),
		InboundPipeline:  pipeline.NewHolder(empty),
		Sessions:         store,
		FullDuplex:       true,
	}, store
}

func fdRequestHeaders(contentLength int) *extprocv3.ProcessingRequest {
	return &extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_RequestHeaders{
		RequestHeaders: &extprocv3.HttpHeaders{Headers: makeHeaders(
			"x-authbridge-direction", "outbound",
			":method", "POST",
			":path", "/v1/messages",
			":authority", "api.example.com",
			"content-type", "application/json",
			"content-length", strconv.Itoa(contentLength),
		)},
	}}
}

func fdRequestBody(b []byte, eos bool) *extprocv3.ProcessingRequest {
	return &extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_RequestBody{
		RequestBody: &extprocv3.HttpBody{Body: b, EndOfStream: eos},
	}}
}

func fdResponseHeaders(kvs ...string) *extprocv3.ProcessingRequest {
	return &extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_ResponseHeaders{
		ResponseHeaders: &extprocv3.HttpHeaders{Headers: makeHeaders(kvs...)},
	}}
}

func fdResponseBody(b []byte, eos bool) *extprocv3.ProcessingRequest {
	return &extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_ResponseBody{
		ResponseBody: &extprocv3.HttpBody{Body: b, EndOfStream: eos},
	}}
}

// fdChunks cuts body into chunks of n bytes as body messages; only the last has eos.
func fdChunks(body []byte, n int, eos bool, msg func([]byte, bool) *extprocv3.ProcessingRequest) []*extprocv3.ProcessingRequest {
	var out []*extprocv3.ProcessingRequest
	for len(body) > 0 {
		k := min(n, len(body))
		out = append(out, msg(body[:k], eos && k == len(body)))
		body = body[k:]
	}
	return out
}

// streamedOf is the StreamedBodyResponse of a request- or response-body reply, or nil.
func streamedOf(r *extprocv3.ProcessingResponse) *extprocv3.StreamedBodyResponse {
	var br *extprocv3.BodyResponse
	switch v := r.Response.(type) {
	case *extprocv3.ProcessingResponse_RequestBody:
		br = v.RequestBody
	case *extprocv3.ProcessingResponse_ResponseBody:
		br = v.ResponseBody
	default:
		return nil
	}
	if s, ok := br.GetResponse().GetBodyMutation().GetMutation().(*extprocv3.BodyMutation_StreamedResponse); ok {
		return s.StreamedResponse
	}
	return nil
}

// joinStreamed checks the chunk rules on rs and returns the joined body. Each chunk is 64 KiB
// or less, and only the last carries wantEOS (when wantEOS is true).
func joinStreamed(t *testing.T, rs []*extprocv3.ProcessingResponse, wantEOS bool) []byte {
	t.Helper()
	var b []byte
	for i, r := range rs {
		s := streamedOf(r)
		if s == nil {
			t.Fatalf("response %d is not a streamed body chunk: %T", i, r.Response)
		}
		if len(s.Body) > 64<<10 {
			t.Errorf("chunk %d is %d bytes, over 64 KiB", i, len(s.Body))
		}
		if want := wantEOS && i == len(rs)-1; s.EndOfStream != want {
			t.Errorf("chunk %d EndOfStream = %v, want %v", i, s.EndOfStream, want)
		}
		b = append(b, s.Body...)
	}
	return b
}

func noModeOverride(t *testing.T, rs []*extprocv3.ProcessingResponse) {
	t.Helper()
	for i, r := range rs {
		if r.ModeOverride != nil {
			t.Errorf("response %d has a ModeOverride in full_duplex mode: %v", i, r.ModeOverride)
		}
	}
}

func headerMutationOf(r *extprocv3.ProcessingResponse) *extprocv3.HeaderMutation {
	switch v := r.Response.(type) {
	case *extprocv3.ProcessingResponse_RequestHeaders:
		return v.RequestHeaders.GetResponse().GetHeaderMutation()
	case *extprocv3.ProcessingResponse_ResponseHeaders:
		return v.ResponseHeaders.GetResponse().GetHeaderMutation()
	}
	return nil
}

func setHeader(m *extprocv3.HeaderMutation, key string) (string, bool) {
	for _, h := range m.GetSetHeaders() {
		if strings.EqualFold(h.GetHeader().GetKey(), key) {
			return string(h.GetHeader().GetRawValue()), true
		}
	}
	return "", false
}

func runFD(t *testing.T, srv *Server, reqs []*extprocv3.ProcessingRequest) *mockStream {
	t.Helper()
	stream := &mockStream{ctx: context.Background(), requests: reqs}
	_ = srv.Process(stream)
	if stream.recvIdx != len(reqs) {
		t.Fatalf("consumed %d of %d messages", stream.recvIdx, len(reqs))
	}
	return stream
}

func TestFullDuplex_LargeRequestReachesPipelineOnce(t *testing.T) {
	probe := &fdBodyProbe{}
	srv, _ := fdServer(t, probe)
	srv.OutboundOnly = true // removes x-authbridge-direction on the outbound path
	body := bytes.Repeat([]byte("abcdefgh"), (5<<20)/8)
	reqs := append([]*extprocv3.ProcessingRequest{fdRequestHeaders(len(body))},
		fdChunks(body, 64<<10, true, fdRequestBody)...)

	stream := runFD(t, srv, reqs)

	if probe.runs != 1 {
		t.Fatalf("plugin ran %d times, want 1", probe.runs)
	}
	if len(probe.body) != 5<<20 || !bytes.Equal(probe.body, body) {
		t.Fatalf("plugin saw %d bytes, want the whole %d-byte body", len(probe.body), len(body))
	}
	rs := stream.responses
	noModeOverride(t, rs)
	if _, ok := rs[0].Response.(*extprocv3.ProcessingResponse_RequestHeaders); !ok {
		t.Fatalf("first response is %T, want RequestHeaders", rs[0].Response)
	}
	if hm := headerMutationOf(rs[0]); !containsHeader(hm.GetRemoveHeaders(), "x-authbridge-direction") {
		t.Errorf("headers reply does not remove x-authbridge-direction: %v", hm)
	}
	if got := joinStreamed(t, rs[1:], true); !bytes.Equal(got, body) {
		t.Errorf("streamed chunks join to %d bytes, want the original %d", len(got), len(body))
	}
}

func containsHeader(list []string, k string) bool {
	for _, v := range list {
		if strings.EqualFold(v, k) {
			return true
		}
	}
	return false
}

func TestFullDuplex_RequestRewriteIsSentBack(t *testing.T) {
	plug := &fdRewrite{bodyMutatorPlugin: bodyMutatorPlugin{newBody: []byte("rewritten")}}
	srv, _ := fdServer(t, plug)
	body := []byte(`{"a":"original body"}`)
	stream := runFD(t, srv, []*extprocv3.ProcessingRequest{
		fdRequestHeaders(len(body)), fdRequestBody(body[:5], false), fdRequestBody(body[5:], true),
	})

	if plug.pctx == nil || !plug.pctx.BodyMutated() {
		t.Fatal("BodyMutated() is false after the run")
	}
	rs := stream.responses
	noModeOverride(t, rs)
	hm := headerMutationOf(rs[0])
	if v, ok := setHeader(hm, "content-length"); !ok || v != "9" {
		t.Errorf("content-length = %q (set %v), want 9", v, ok)
	}
	if !containsHeader(hm.GetRemoveHeaders(), "content-encoding") {
		t.Errorf("content-encoding not removed: %v", hm)
	}
	if got := joinStreamed(t, rs[1:], true); string(got) != "rewritten" {
		t.Errorf("streamed body = %q, want rewritten", got)
	}
}

func TestFullDuplex_RequestOverCapIs413(t *testing.T) {
	probe := &fdBodyProbe{}
	srv, store := fdServer(t, probe)
	srv.MaxBodyBytes = 1 << 20
	body := bytes.Repeat([]byte("x"), 2<<20)
	reqs := append([]*extprocv3.ProcessingRequest{fdRequestHeaders(len(body))},
		fdChunks(body, 64<<10, true, fdRequestBody)...)

	stream := runFD(t, srv, reqs)

	if probe.runs != 0 {
		t.Errorf("plugin ran %d times, want 0", probe.runs)
	}
	if len(stream.responses) != 1 {
		t.Fatalf("got %d responses, want exactly one ImmediateResponse", len(stream.responses))
	}
	im, ok := stream.responses[0].Response.(*extprocv3.ProcessingResponse_ImmediateResponse)
	if !ok || im.ImmediateResponse.GetStatus().GetCode() != 413 {
		t.Fatalf("response = %v, want ImmediateResponse 413", stream.responses[0])
	}
	v := store.View(session.DefaultSessionID)
	if v == nil {
		t.Fatal("no session rows")
	}
	var reqRows, respRows int
	for _, ev := range v.Events {
		switch ev.Phase {
		case pipeline.SessionRequest:
			reqRows++
		case pipeline.SessionResponse:
			respRows++
			if ev.StatusCode != 413 || ev.Error == nil || ev.Error.Kind != "proxy_error" ||
				!strings.Contains(ev.Error.Message, "1048576") {
				t.Errorf("response row = status %d error %+v", ev.StatusCode, ev.Error)
			}
		}
	}
	if reqRows != 1 || respRows != 1 {
		t.Errorf("rows: %d request, %d response; want 1 and 1", reqRows, respRows)
	}
}

// A response over the cap fails closed, as in buffered mode and in the forward proxy: no
// response plugin read it, so none of it may reach the client. Envoy can send more chunks and
// trailers before it acts on the 502; they get no reply. A stream torn after the cap records
// the same single row.
func TestFullDuplex_ResponseOverCapIs502(t *testing.T) {
	for _, eos := range []bool{true, false} {
		t.Run("eos="+strconv.FormatBool(eos), func(t *testing.T) {
			counter := &responseCounter{}
			srv, store := fdServer(t, inferenceparser.NewInferenceParser(), counter)
			srv.MaxBodyBytes = 1 << 20
			body := bytes.Repeat([]byte("a"), 2<<20)
			reqs := append(splitStreamRequests()[:2],
				fdResponseHeaders(":status", "200", "content-type", "application/json"))
			reqs = append(reqs, fdChunks(body, 64<<10, eos, fdResponseBody)...)
			if eos {
				reqs = append(reqs, &extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_ResponseTrailers{
					ResponseTrailers: &extprocv3.HttpTrailers{},
				}})
			}
			stream := runFD(t, srv, reqs)

			var resp []*extprocv3.ProcessingResponse
			for _, r := range stream.responses {
				switch r.Response.(type) {
				case *extprocv3.ProcessingResponse_RequestHeaders, *extprocv3.ProcessingResponse_RequestBody:
				default:
					resp = append(resp, r)
				}
			}
			if len(resp) != 1 {
				t.Fatalf("got %d response-phase replies, want exactly one ImmediateResponse", len(resp))
			}
			im, ok := resp[0].Response.(*extprocv3.ProcessingResponse_ImmediateResponse)
			if !ok || im.ImmediateResponse.GetStatus().GetCode() != 502 {
				t.Fatalf("response = %v, want ImmediateResponse 502", resp[0])
			}
			ev := responseEvent(t, store)
			if ev == nil {
				t.Fatal("no response row")
			}
			if ev.StatusCode != 502 || ev.Error == nil || ev.Error.Kind != "proxy_error" ||
				!strings.Contains(ev.Error.Message, "1048576") || ev.Error.Code != "200" {
				t.Errorf("response row = status %d error %+v", ev.StatusCode, ev.Error)
			}
			if got := counter.count(); got != 0 {
				t.Errorf("response phases = %d, want 0 for a body no plugin read", got)
			}
		})
	}
}

func TestFullDuplex_SSEMatchesBuffered(t *testing.T) {
	base := splitStreamRequests()
	sse := append(append([]byte(nil), base[3].GetResponseBody().Body...), base[4].GetResponseBody().Body...)

	bsrv, bstore := newStreamedServer(t)
	runFD(t, bsrv, append(append([]*extprocv3.ProcessingRequest(nil), base[:3]...), fdResponseBody(sse, true)))

	fsrv, fstore := newStreamedServer(t)
	fsrv.FullDuplex = true
	runFD(t, fsrv, append(append([]*extprocv3.ProcessingRequest(nil), base[:3]...),
		fdChunks(sse, 7, true, fdResponseBody)...))

	bev, fev := responseEvent(t, bstore), responseEvent(t, fstore)
	if bev == nil || fev == nil {
		t.Fatalf("response rows: buffered %v, full_duplex %v", bev != nil, fev != nil)
	}
	brec, bok := event.Record(bev)
	frec, fok := event.Record(fev)
	if !bok || !fok {
		t.Fatalf("cost records: buffered %v, full_duplex %v", bok, fok)
	}
	if brec.CostUSD != streamedWholeUSD || frec.CostUSD != streamedWholeUSD {
		t.Errorf("CostUSD: buffered %v, full_duplex %v, want %v", brec.CostUSD, frec.CostUSD, streamedWholeUSD)
	}
	if brec.Source != frec.Source {
		t.Errorf("Source: buffered %q, full_duplex %q", brec.Source, frec.Source)
	}
	if bev.Inference == nil || fev.Inference == nil {
		t.Fatal("no Inference on a response row")
	}
	b, f := bev.Inference, fev.Inference
	if b.PromptTokens != f.PromptTokens || b.CompletionTokens != f.CompletionTokens ||
		b.TotalTokens != f.TotalTokens || b.InputTokens != f.InputTokens {
		t.Errorf("tokens differ: buffered %d/%d/%d/%d, full_duplex %d/%d/%d/%d",
			b.PromptTokens, b.CompletionTokens, b.TotalTokens, b.InputTokens,
			f.PromptTokens, f.CompletionTokens, f.TotalTokens, f.InputTokens)
	}
}

func TestFullDuplex_ChunkBoundaries(t *testing.T) {
	for _, tc := range []struct {
		size, chunks int
	}{{0, 1}, {1, 1}, {64 << 10, 1}, {128 << 10, 2}, {128<<10 + 1, 3}} {
		for _, eos := range []bool{true, false} {
			body := bytes.Repeat([]byte("z"), tc.size)
			rs := streamedChunks(responsePhase, body, eos)
			if len(rs) != tc.chunks {
				t.Errorf("size %d: %d chunks, want %d", tc.size, len(rs), tc.chunks)
			}
			if got := joinStreamed(t, rs, eos); !bytes.Equal(got, body) {
				t.Errorf("size %d: chunks join to %d bytes", tc.size, len(got))
			}
			for i, r := range rs {
				if s := streamedOf(r); s.EndOfStream && !(eos && i == len(rs)-1) {
					t.Errorf("size %d eos %v: chunk %d has EndOfStream", tc.size, eos, i)
				}
			}
		}
	}
}

type recvCountStream struct {
	*mockStream
	sentAtRecv []int
}

func (s *recvCountStream) Recv() (*extprocv3.ProcessingRequest, error) {
	s.sentAtRecv = append(s.sentAtRecv, len(s.responses))
	return s.mockStream.Recv()
}

func TestFullDuplex_EchoWhenNoBodyNeeded(t *testing.T) {
	srv, _ := fdServer(t, &directionCountPlugin{})
	stream := &recvCountStream{mockStream: &mockStream{ctx: context.Background(), requests: []*extprocv3.ProcessingRequest{
		fdRequestHeaders(10), fdRequestBody([]byte("hello"), false), fdRequestBody([]byte("world"), true),
	}}}
	_ = srv.Process(stream)

	if len(stream.sentAtRecv) < 2 || stream.sentAtRecv[1] != 1 {
		t.Fatalf("sentAtRecv = %v, want one reply sent before the first body message is read", stream.sentAtRecv)
	}
	rs := stream.responses
	if len(rs) != 3 {
		t.Fatalf("got %d responses, want headers reply + 2 echoes", len(rs))
	}
	noModeOverride(t, rs)
	for i, want := range []struct {
		body string
		eos  bool
	}{{"hello", false}, {"world", true}} {
		s := streamedOf(rs[i+1])
		if s == nil || string(s.Body) != want.body || s.EndOfStream != want.eos {
			t.Errorf("echo %d = %v, want %q eos %v", i, s, want.body, want.eos)
		}
	}
}

func TestFullDuplex_TrailersEndTheBody(t *testing.T) {
	srv, _ := fdServer(t, &fdBodyProbe{})
	stream := runFD(t, srv, []*extprocv3.ProcessingRequest{
		fdRequestHeaders(6), fdRequestBody([]byte("abc"), false), fdRequestBody([]byte("def"), false),
		{Request: &extprocv3.ProcessingRequest_RequestTrailers{RequestTrailers: &extprocv3.HttpTrailers{}}},
		fdResponseHeaders(":status", "200", "content-type", "application/json"),
		fdResponseBody([]byte(`{"a":`), false), fdResponseBody([]byte(`1}`), false),
		{Request: &extprocv3.ProcessingRequest_ResponseTrailers{ResponseTrailers: &extprocv3.HttpTrailers{}}},
	})
	rs := stream.responses
	noModeOverride(t, rs)
	if len(rs) != 6 {
		t.Fatalf("got %d responses, want 6: %v", len(rs), rs)
	}
	if _, ok := rs[0].Response.(*extprocv3.ProcessingResponse_RequestHeaders); !ok {
		t.Errorf("rs[0] = %T, want RequestHeaders", rs[0].Response)
	}
	if got := joinStreamed(t, rs[1:2], false); string(got) != "abcdef" {
		t.Errorf("request chunks = %q", got)
	}
	if _, ok := rs[2].Response.(*extprocv3.ProcessingResponse_RequestTrailers); !ok {
		t.Errorf("rs[2] = %T, want RequestTrailers", rs[2].Response)
	}
	if _, ok := rs[3].Response.(*extprocv3.ProcessingResponse_ResponseHeaders); !ok {
		t.Errorf("rs[3] = %T, want ResponseHeaders", rs[3].Response)
	}
	if got := joinStreamed(t, rs[4:5], false); string(got) != `{"a":1}` {
		t.Errorf("response chunks = %q", got)
	}
	if _, ok := rs[5].Response.(*extprocv3.ProcessingResponse_ResponseTrailers); !ok {
		t.Errorf("rs[5] = %T, want ResponseTrailers", rs[5].Response)
	}
}

func TestFullDuplex_RejectSendsOnlyImmediate(t *testing.T) {
	srv, _ := fdServer(t, &fdBodyProbe{reject: true})
	stream := runFD(t, srv, []*extprocv3.ProcessingRequest{
		fdRequestHeaders(6), fdRequestBody([]byte("abc"), false), fdRequestBody([]byte("def"), true),
	})
	if len(stream.responses) != 1 {
		t.Fatalf("got %d responses, want only the ImmediateResponse: %v", len(stream.responses), stream.responses)
	}
	if _, ok := stream.responses[0].Response.(*extprocv3.ProcessingResponse_ImmediateResponse); !ok {
		t.Fatalf("response = %T, want ImmediateResponse", stream.responses[0].Response)
	}
}

func TestFullDuplex_ResponseRewrite(t *testing.T) {
	srv, _ := fdServer(t, &responseMutator{newBody: []byte("short")})
	orig := []byte(`{"long":"original!!"}`)
	stream := runFD(t, srv, []*extprocv3.ProcessingRequest{
		{Request: &extprocv3.ProcessingRequest_RequestHeaders{RequestHeaders: &extprocv3.HttpHeaders{
			Headers: makeHeaders(":method", "GET", ":path", "/x", ":authority", "api.example.com"),
		}}},
		fdResponseHeaders(":status", "200", "content-type", "application/json",
			"content-length", strconv.Itoa(len(orig)), "content-encoding", "identity"),
		fdResponseBody(orig[:4], false), fdResponseBody(orig[4:], true),
	})
	rs := stream.responses
	noModeOverride(t, rs)
	if len(rs) < 3 {
		t.Fatalf("got %d responses", len(rs))
	}
	hm := headerMutationOf(rs[1])
	if _, ok := rs[1].Response.(*extprocv3.ProcessingResponse_ResponseHeaders); !ok {
		t.Fatalf("rs[1] = %T, want ResponseHeaders", rs[1].Response)
	}
	if v, ok := setHeader(hm, "content-length"); !ok || v != "5" {
		t.Errorf("content-length = %q (set %v), want 5", v, ok)
	}
	if !containsHeader(hm.GetRemoveHeaders(), "content-encoding") {
		t.Errorf("content-encoding not removed: %v", hm)
	}
	if got := joinStreamed(t, rs[2:], true); string(got) != "short" {
		t.Errorf("streamed body = %q, want short", got)
	}
}

func TestBufferedModeStillOverridesMode(t *testing.T) {
	srv, _ := fdServer(t, &fdBodyProbe{})
	srv.FullDuplex = false
	stream := runFD(t, srv, []*extprocv3.ProcessingRequest{
		fdRequestHeaders(3), fdRequestBody([]byte("abc"), true),
		fdResponseHeaders(":status", "200", "content-type", "application/json"),
	})
	rs := stream.responses
	if len(rs) != 3 {
		t.Fatalf("got %d responses, want 3", len(rs))
	}
	if rs[0].GetModeOverride().GetRequestBodyMode() != extprocfilterv3.ProcessingMode_BUFFERED {
		t.Errorf("request headers ModeOverride = %v, want BUFFERED", rs[0].ModeOverride)
	}
	if rs[2].GetModeOverride().GetResponseBodyMode() != extprocfilterv3.ProcessingMode_BUFFERED {
		t.Errorf("response headers ModeOverride = %v, want BUFFERED", rs[2].ModeOverride)
	}
}

// A stream that ends in the middle of a collected response (no end_of_stream, no trailers)
// gives the teardown flush the bytes that arrived: the row has their usage and BytesDown.
func TestFullDuplex_TornCollectedResponseRecordsCollectedBody(t *testing.T) {
	srv, store := newStreamedServer(t)
	srv.FullDuplex = true
	reqs := tornStreamRequests()
	body := reqs[len(reqs)-1].GetResponseBody().Body
	reqs = append(reqs[:len(reqs)-1], fdChunks(body, 7, false, fdResponseBody)...)

	runFD(t, srv, reqs)

	ev := responseEvent(t, store)
	if ev == nil {
		t.Fatal("no response row for a torn collected response")
	}
	if ev.BytesDown != int64(len(body)) {
		t.Errorf("BytesDown = %d, want %d", ev.BytesDown, len(body))
	}
	if ev.Inference == nil || ev.Inference.InputTokens != 1000 {
		t.Errorf("Inference = %+v, want the collected body's 1000 input tokens", ev.Inference)
	}
}

// frameMutator rewrites the answer on the last response frame, the way IBAC's
// refuse_tool_calls check does, and records whether the answer was already delivered then.
type frameMutator struct {
	lastSeen        bool
	deliveredAtLast bool
}

func (*frameMutator) Name() string { return "frame-mutator" }
func (*frameMutator) Capabilities() pipeline.PluginCapabilities {
	return pipeline.PluginCapabilities{WritesResponseBody: true}
}
func (*frameMutator) OnRequest(context.Context, *pipeline.Context) pipeline.Action {
	return pipeline.Action{Type: pipeline.Continue}
}
func (*frameMutator) OnResponse(context.Context, *pipeline.Context) pipeline.Action {
	return pipeline.Action{Type: pipeline.Continue}
}
func (m *frameMutator) OnResponseFrame(_ context.Context, pctx *pipeline.Context, _ []byte, last bool) pipeline.Action {
	if last {
		m.lastSeen, m.deliveredAtLast = true, pctx.ResponseDelivered()
		pctx.SetResponseBody([]byte("short"))
	}
	return pipeline.Action{Type: pipeline.Continue}
}

// inferenceTagger marks each request as parsed inference, as inference-parser does.
type inferenceTagger struct{}

func (inferenceTagger) Name() string { return "inference-tagger" }
func (inferenceTagger) Capabilities() pipeline.PluginCapabilities {
	return pipeline.PluginCapabilities{}
}
func (inferenceTagger) OnRequest(_ context.Context, pctx *pipeline.Context) pipeline.Action {
	pctx.Extensions.Inference = &pipeline.InferenceExtension{}
	return pipeline.Action{Type: pipeline.Continue}
}
func (inferenceTagger) OnResponse(context.Context, *pipeline.Context) pipeline.Action {
	return pipeline.Action{Type: pipeline.Continue}
}

// A response body writer cannot read a compressed answer, and Envoy does not decode it for
// ext_proc: the listener removes the client's Accept-Encoding so the upstream sends identity.
func TestAnswerCheck_ExtprocRemovesAcceptEncoding(t *testing.T) {
	for _, tc := range []struct {
		name    string
		plugins []pipeline.Plugin
		want    bool
	}{
		{"parsed with a body writer", []pipeline.Plugin{inferenceTagger{}, &frameMutator{}}, true},
		{"parsed, no body writer", []pipeline.Plugin{inferenceTagger{}}, false},
		{"body writer, not parsed", []pipeline.Plugin{&frameMutator{}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := fdServer(t, tc.plugins...)
			hdrs := func() *corev3.HeaderMap {
				return makeHeaders(":method", "POST", ":path", "/v1/messages", ":authority", "api.example.com",
					"accept-encoding", "gzip, br")
			}
			resp, _ := srv.handleOutbound(&mockStream{ctx: context.Background()}, hdrs(), nil)
			bodyResp, _ := srv.handleOutboundBody(&mockStream{ctx: context.Background()}, hdrs(), []byte(`{}`))
			for phase, r := range map[string]*extprocv3.ProcessingResponse{"headers": resp, "body": bodyResp} {
				if got := slices.Contains(removed(t, r), "accept-encoding"); got != tc.want {
					t.Errorf("%s phase: accept-encoding removed = %v, want %v (RemoveHeaders %v)", phase, got, tc.want, removed(t, r))
				}
			}
		})
	}
}

// In FULL_DUPLEX_STREAMED, a body writer's last-frame rewrite reaches the client: the
// listener holds the answer until the last frame and sends the rewritten body.
func TestAnswerCheck_ExtprocFullDuplex(t *testing.T) {
	m := &frameMutator{}
	srv, _ := fdServer(t, m)
	orig := []byte(`{"long":"original!!"}`)
	stream := runFD(t, srv, []*extprocv3.ProcessingRequest{
		{Request: &extprocv3.ProcessingRequest_RequestHeaders{RequestHeaders: &extprocv3.HttpHeaders{
			Headers: makeHeaders(":method", "GET", ":path", "/x", ":authority", "api.example.com"),
		}}},
		fdResponseHeaders(":status", "200", "content-type", "application/json",
			"content-length", strconv.Itoa(len(orig))),
		fdResponseBody(orig[:4], false), fdResponseBody(orig[4:], true),
	})
	rs := stream.responses
	if len(rs) < 3 {
		t.Fatalf("got %d responses", len(rs))
	}
	if v, ok := setHeader(headerMutationOf(rs[1]), "content-length"); !ok || v != "5" {
		t.Errorf("content-length = %q (set %v), want 5", v, ok)
	}
	if got := joinStreamed(t, rs[2:], true); string(got) != "short" {
		t.Errorf("streamed body = %q, want short", got)
	}
	if !m.lastSeen || m.deliveredAtLast {
		t.Errorf("last frame seen = %v, delivered at last frame = %v; want true, false", m.lastSeen, m.deliveredAtLast)
	}
}
