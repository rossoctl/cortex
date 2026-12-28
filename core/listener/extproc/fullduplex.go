package extproc

import (
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"

	"github.com/rossoctl/cortex/core/attribution"
	"github.com/rossoctl/cortex/core/listener/httpx"
	"github.com/rossoctl/cortex/core/listener/internal/sessionevent"
	"github.com/rossoctl/cortex/core/pipeline"
)

// The full_duplex body mode (listener.ext_proc_body_mode: full_duplex). Envoy sends the body
// in FULL_DUPLEX_STREAMED chunks and does not hold it in its own buffer. When the pipeline
// needs the body, this listener holds the header reply, collects the chunks up to
// BodyLimit(), runs the buffered handlers once on the whole body, and then sends the header
// reply, the body in chunks of streamChunkMax or less, and the trailers reply, in that order.
// Header mutations go into the header reply, because in this mode Envoy completes header
// processing before a body mutation comes back. When the pipeline does not need the body,
// each chunk goes back at once.

const (
	defaultFullDuplexMaxBody = 32 << 20 // the forward proxy's maxRequestBodySize
	streamChunkMax           = 64 << 10
)

type bodyPhase int

const (
	requestPhase bodyPhase = iota
	responsePhase
)

// fullDuplexState is the per-stream state of the full_duplex mode.
type fullDuplexState struct {
	pctx      *pipeline.Context
	direction string

	reqHeaders *corev3.HeaderMap
	reqCollect bool
	reqBody    []byte
	reqDone    bool // an ImmediateResponse went out: send nothing more for the request phase

	respHeld    *extprocv3.ProcessingResponse // the header reply, held while the body is collected
	respCollect bool
	respBody    []byte
	respDone    bool // the over-cap 502 went out: send nothing more for the response phase
}

// BodyLimit is the most body bytes the listener holds: maxBodySize in buffered mode, the
// full_duplex cap in full_duplex mode.
func (s *Server) BodyLimit() int {
	if !s.FullDuplex {
		return maxBodySize
	}
	if s.MaxBodyBytes > 0 {
		return s.MaxBodyBytes
	}
	return defaultFullDuplexMaxBody
}

func (s *Server) holderFor(direction string) *pipeline.Holder {
	if direction == "inbound" {
		return s.InboundPipeline
	}
	return s.OutboundPipeline
}

// fullDuplexStep answers one message in full_duplex mode with zero or more responses.
func (s *Server) fullDuplexStep(stream extprocv3.ExternalProcessor_ProcessServer, fd *fullDuplexState, req *extprocv3.ProcessingRequest) []*extprocv3.ProcessingResponse {
	ctx := stream.Context()
	switch r := req.Request.(type) {
	case *extprocv3.ProcessingRequest_RequestHeaders:
		return s.fdRequestHeaders(stream, fd, r.RequestHeaders.Headers)

	case *extprocv3.ProcessingRequest_RequestBody:
		body, eos := r.RequestBody.GetBody(), r.RequestBody.GetEndOfStream()
		switch {
		case fd.reqDone:
			return nil
		case !fd.reqCollect:
			return streamedChunks(requestPhase, body, eos)
		case len(fd.reqBody)+len(body) > s.BodyLimit():
			size := len(fd.reqBody) + len(body)
			slog.Warn("ext_proc: request body over the full_duplex limit", "direction", fd.direction,
				"limit", s.BodyLimit(), "have", size)
			s.recordOverCapRequest(fd, size)
			fd.reqHeaders, fd.reqBody, fd.reqCollect, fd.reqDone = nil, nil, false, true
			return []*extprocv3.ProcessingResponse{immediateResponse(http.StatusRequestEntityTooLarge, "request body too large")}
		}
		fd.reqBody = append(fd.reqBody, body...) // copied: the message's slice does not outlive this call
		if eos {
			return s.fdFinishRequest(stream, fd, true)
		}
		return nil

	case *extprocv3.ProcessingRequest_RequestTrailers:
		if fd.reqDone {
			return nil
		}
		var out []*extprocv3.ProcessingResponse
		if fd.reqCollect {
			if out = s.fdFinishRequest(stream, fd, false); fd.reqDone {
				return out
			}
		}
		return append(out, &extprocv3.ProcessingResponse{
			Response: &extprocv3.ProcessingResponse_RequestTrailers{RequestTrailers: &extprocv3.TrailersResponse{}},
		})

	case *extprocv3.ProcessingRequest_ResponseHeaders:
		headers, eos := r.ResponseHeaders.GetHeaders(), r.ResponseHeaders.GetEndOfStream()
		// The same test handleResponseHeaders makes for its deferral to the body phase.
		collect := fd.pctx != nil && !eos && s.holderFor(fd.direction).ForPctx(fd.pctx).NeedsBody()
		resp := s.handleResponseHeaders(ctx, headers, fd.pctx, fd.direction, eos)
		if collect {
			fd.respHeld, fd.respCollect = resp, true
			return nil
		}
		return []*extprocv3.ProcessingResponse{resp}

	case *extprocv3.ProcessingRequest_ResponseBody:
		body, eos := r.ResponseBody.GetBody(), r.ResponseBody.GetEndOfStream()
		switch {
		case fd.respDone:
			return nil
		case !fd.respCollect:
			return streamedChunks(responsePhase, body, eos)
		case len(fd.respBody)+len(body) > s.BodyLimit():
			// Fail closed, as buffered mode and the forward proxy do: no response plugin read it.
			slog.Warn("ext_proc: response body over the full_duplex limit", "direction", fd.direction,
				"limit", s.BodyLimit())
			s.recordOverCapResponse(fd)
			fd.respHeld, fd.respBody, fd.respCollect, fd.respDone = nil, nil, false, true
			return []*extprocv3.ProcessingResponse{immediateResponse(http.StatusBadGateway, "response body too large")}
		}
		fd.respBody = append(fd.respBody, body...)
		if eos {
			return s.fdFinishResponse(stream, fd, true)
		}
		return nil

	case *extprocv3.ProcessingRequest_ResponseTrailers:
		if fd.respDone {
			return nil
		}
		var out []*extprocv3.ProcessingResponse
		if fd.respCollect {
			out = s.fdFinishResponse(stream, fd, false)
			if len(out) == 1 && isImmediate(out[0]) {
				return out
			}
		}
		return append(out, &extprocv3.ProcessingResponse{
			Response: &extprocv3.ProcessingResponse_ResponseTrailers{ResponseTrailers: &extprocv3.TrailersResponse{}},
		})
	}
	return []*extprocv3.ProcessingResponse{{}}
}

// fdRequestHeaders is the RequestHeaders case of Process for full_duplex mode. It holds the
// headers when the pipeline needs the body, and runs the request phase now otherwise.
func (s *Server) fdRequestHeaders(stream extprocv3.ExternalProcessor_ProcessServer, fd *fullDuplexState, headers *corev3.HeaderMap) []*extprocv3.ProcessingResponse {
	direction := ""
	if !s.OutboundOnly {
		direction = getHeader(headers, "x-authbridge-direction")
	}
	fd.direction = direction
	// The forgery check of the buffered RequestHeaders case; see there.
	if !s.OutboundOnly && countHeader(headers, "x-authbridge-direction") > 1 {
		slog.Warn("ext_proc: rejecting request with duplicate x-authbridge-direction entries")
		fd.reqDone = true
		return []*extprocv3.ProcessingResponse{immediateResponse(http.StatusBadRequest, "duplicate x-authbridge-direction header")}
	}
	if s.holderFor(direction).NeedsBody() && requestHasBody(headers) {
		fd.reqHeaders, fd.reqCollect = headers, true
		return nil
	}
	var resp *extprocv3.ProcessingResponse
	if direction == "inbound" {
		resp, fd.pctx = s.handleInbound(stream, headers, nil)
	} else {
		resp, fd.pctx = s.handleOutbound(stream, headers, nil)
	}
	markUpstreamSent(fd.pctx)
	fd.reqDone = isImmediate(resp)
	return []*extprocv3.ProcessingResponse{resp}
}

// fdFinishRequest runs the buffered request-body handler on the collected body.
func (s *Server) fdFinishRequest(stream extprocv3.ExternalProcessor_ProcessServer, fd *fullDuplexState, endOfStream bool) []*extprocv3.ProcessingResponse {
	body := fd.reqBody
	var resp *extprocv3.ProcessingResponse
	if fd.direction == "inbound" {
		resp, fd.pctx = s.handleInboundBody(stream, fd.reqHeaders, body)
	} else {
		resp, fd.pctx = s.handleOutboundBody(stream, fd.reqHeaders, body)
	}
	markUpstreamSent(fd.pctx)
	fd.reqHeaders, fd.reqBody, fd.reqCollect = nil, nil, false
	fd.reqDone = isImmediate(resp)
	return splitForFullDuplex(resp, requestPhase, body, endOfStream)
}

// fdFinishResponse runs the buffered response-body handler once on the collected body.
func (s *Server) fdFinishResponse(stream extprocv3.ExternalProcessor_ProcessServer, fd *fullDuplexState, endOfStream bool) []*extprocv3.ProcessingResponse {
	body := fd.respBody
	fd.respBody, fd.respCollect, fd.respHeld = nil, false, nil
	resp := s.handleResponseBody(stream.Context(), body, fd.pctx, fd.direction, true)
	return splitForFullDuplex(resp, responsePhase, body, endOfStream)
}

// tornStream gives a response that was being collected when the stream ended its collected
// bytes, so the flush in Process finalizes over the body that arrived. It reports whether it
// did: no frame of that body has been dispatched yet. nil-safe.
func (fd *fullDuplexState) tornStream(pctx *pipeline.Context) bool {
	if fd == nil || !fd.respCollect {
		return false
	}
	pctx.ResponseBody = fd.respBody
	pctx.ResponseBytes += int64(len(fd.respBody))
	fd.respBody, fd.respCollect = nil, false
	return true
}

// recordOverCapRequest records the request row and the 413 response row of a request over
// the cap, as forwardproxy.recordUnbufferedRequest does. No pipeline ran, so the rows are not
// gated on a parser extension, and the pctx stays local: there is no chain to finish.
func (s *Server) recordOverCapRequest(fd *fullDuplexState, size int) {
	if s.Sessions == nil {
		return
	}
	headers := fd.reqHeaders
	dir := pipeline.Outbound
	if fd.direction == "inbound" {
		dir = pipeline.Inbound
	}
	pctx := &pipeline.Context{
		Direction: dir,
		Method:    getHeader(headers, ":method"),
		Scheme:    getHeader(headers, ":scheme"),
		Path:      httpx.PathOnly(getHeader(headers, ":path")),
		Headers:   headerMapToHTTP(headers),
		Shared:    s.Shared,
		StartedAt: time.Now(),
	}
	sid := ""
	if dir == pipeline.Outbound {
		pctx.Host = authorityOf(headers) // inbound leaves Host empty; see authorityOf
	}
	pctx.ResolveClient()
	if dir == pipeline.Inbound {
		sid = inboundSessionID(pctx)
	} else {
		if s.SkipHosts.Match(pctx.Host) {
			return
		}
		pctx.OutboundSessionID = s.prepareOutbound(pctx, s.headersToRemove(pctx.Headers))
		sid = attribution.FiledSession(pctx.OutboundSessionID, s.Sessions.ActiveSession)
	}
	req := sessionevent.Request(pctx, dir)
	req.BytesUp = int64(size)
	resp := sessionevent.Response(pctx, dir, http.StatusRequestEntityTooLarge, &pipeline.EventError{
		Kind:    "proxy_error",
		Message: fmt.Sprintf("request body over the %d-byte buffer limit", s.BodyLimit()),
	})
	if dir == pipeline.Outbound {
		req.Stamped, resp.Stamped = stamped(pctx), stamped(pctx)
	}
	s.Sessions.Append(sid, req)
	s.Sessions.Append(sid, resp)
}

// recordOverCapResponse records the 502 row of a response over the cap, as
// forwardproxy.bufferResponseBody does, and marks the response recorded so the flush in
// Process runs no response phase over a body no plugin read. RunFinish still runs there.
func (s *Server) recordOverCapResponse(fd *fullDuplexState) {
	pctx := fd.pctx
	pipeline.SetState(pctx, responseRecordedKey, &responseRecorded{})
	upstream := pctx.StatusCode
	pctx.StatusCode = 0 // not delivered: OutcomeFromContext reports an error, not an allow
	fail := &pipeline.EventError{
		Kind:    "proxy_error",
		Message: fmt.Sprintf("response body over the %d-byte buffer limit", s.BodyLimit()),
		Code:    strconv.Itoa(upstream),
	}
	pctx.SetFailure(fail) // for the accountant.request event, with or without a session store
	if s.Sessions == nil {
		return
	}
	if fd.direction == "inbound" {
		s.Sessions.Append(inboundSessionID(pctx), sessionevent.Response(pctx, pipeline.Inbound, http.StatusBadGateway, fail))
		return
	}
	ev := sessionevent.Response(pctx, pipeline.Outbound, http.StatusBadGateway, fail)
	ev.Stamped = stamped(pctx)
	s.Sessions.Append(attribution.FiledSession(pctx.OutboundSessionID, s.Sessions.ActiveSession), ev)
}

func isImmediate(r *extprocv3.ProcessingResponse) bool {
	_, ok := r.Response.(*extprocv3.ProcessingResponse_ImmediateResponse)
	return ok
}

// streamedChunks splits body into StreamedBodyResponse messages of at most streamChunkMax
// bytes for the request or response side. Only the last carries endOfStream. An empty body
// gives one message.
func streamedChunks(phase bodyPhase, body []byte, endOfStream bool) []*extprocv3.ProcessingResponse {
	out := make([]*extprocv3.ProcessingResponse, 0, len(body)/streamChunkMax+1)
	for {
		n := min(len(body), streamChunkMax)
		last := n == len(body)
		br := &extprocv3.BodyResponse{Response: &extprocv3.CommonResponse{BodyMutation: &extprocv3.BodyMutation{
			Mutation: &extprocv3.BodyMutation_StreamedResponse{StreamedResponse: &extprocv3.StreamedBodyResponse{
				Body: body[:n], EndOfStream: last && endOfStream,
			}},
		}}}
		if phase == requestPhase {
			out = append(out, &extprocv3.ProcessingResponse{Response: &extprocv3.ProcessingResponse_RequestBody{RequestBody: br}})
		} else {
			out = append(out, &extprocv3.ProcessingResponse{Response: &extprocv3.ProcessingResponse_ResponseBody{ResponseBody: br}})
		}
		if last {
			return out
		}
		body = body[n:]
	}
}

// splitForFullDuplex turns a buffered handler's body reply into a header reply plus streamed
// chunks. The body reply's header mutation moves into the header reply. The body is the
// plugin-written one when the reply has a BodyMutation_Body, else original. An
// ImmediateResponse goes alone.
func splitForFullDuplex(resp *extprocv3.ProcessingResponse, phase bodyPhase, original []byte, endOfStream bool) []*extprocv3.ProcessingResponse {
	if isImmediate(resp) {
		return []*extprocv3.ProcessingResponse{resp}
	}
	var cr *extprocv3.CommonResponse
	switch r := resp.Response.(type) {
	case *extprocv3.ProcessingResponse_RequestBody:
		cr = r.RequestBody.GetResponse()
	case *extprocv3.ProcessingResponse_ResponseBody:
		cr = r.ResponseBody.GetResponse()
	}
	hr := &extprocv3.HeadersResponse{}
	body := original
	if cr != nil {
		if cr.HeaderMutation != nil {
			hr.Response = &extprocv3.CommonResponse{HeaderMutation: cr.HeaderMutation}
		}
		if m, ok := cr.GetBodyMutation().GetMutation().(*extprocv3.BodyMutation_Body); ok {
			body = m.Body
		}
	}
	head := &extprocv3.ProcessingResponse{Response: &extprocv3.ProcessingResponse_RequestHeaders{RequestHeaders: hr}}
	if phase == responsePhase {
		head = &extprocv3.ProcessingResponse{Response: &extprocv3.ProcessingResponse_ResponseHeaders{ResponseHeaders: hr}}
	}
	return append([]*extprocv3.ProcessingResponse{head}, streamedChunks(phase, body, endOfStream)...)
}
