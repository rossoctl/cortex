package forwardproxy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"

	"github.com/rossoctl/cortex/core/attribution"
	"github.com/rossoctl/cortex/core/listener/egressguard"
	"github.com/rossoctl/cortex/core/listener/internal/bodyread"
	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/pipeline"
)

// NewEgressHandler is the praxis-mode egress listener (spec Section 4, throwaway at phase B).
//
// cortex-gateway forwards each recorded request here with X-Cortex-Dest and
// X-Cortex-Token. The handler checks the token, dials the origin that Dest
// names through upstream, and relays the response with no buffering.
func NewEgressHandler(token string, upstream http.RoundTripper) http.Handler {
	rp := &httputil.ReverseProxy{
		Transport:     upstream,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			dest, _ := parseEgressDest(pr.In.Header.Get(headerDest)) // ServeHTTP checked it
			pr.Out.URL.Scheme = dest.Scheme
			pr.Out.URL.Host = dest.Host
			pr.Out.Host = pr.In.Host
			// Every hop and attribution header, not only Dest and Token: an origin must not
			// get the session id or process names when the gateway's strip list is wrong.
			stripHopHeaders(pr.Out.Header)
			attribution.Strip(pr.Out.Header)
			pr.Out.Header.Del(headerEgressError)
		},
		// The kind header is the egress listener's own signal. An origin must not set it.
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del(headerEgressError)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			dest := pipeline.SanitizeLogValue(r.Header.Get(headerDest))
			var refusal *egressguard.Refusal
			if errors.As(err, &refusal) {
				slog.Warn("egress: destination refused", "dest", dest, "error", pipeline.SanitizeLogValue(err.Error()))
				// The same answer as direct mode (serveOutbound), so the client sees one refusal shape.
				refuse(w, r, pipeline.DenyStatus(http.StatusForbidden, pipeline.ErrorKindDestinationPrivate,
					fmt.Sprintf("refusing to reach private destination %s (%s)", refusal.Host, refusal.Addr)), nil)
				return
			}
			if r.Context().Err() != nil {
				return // the client went away; nobody reads a status
			}
			fail := model.TransportError(err)
			slog.Warn("egress: upstream failed", "dest", dest, "kind", fail.Kind, "error", pipeline.SanitizeLogValue(fail.Message))
			// Set here as well: fail.Kind is often not an egress code, and cortex-gateway reads it.
			w.Header().Set(headerEgressError, fail.Kind)
			refuse(w, r, pipeline.DenyStatus(http.StatusBadGateway, fail.Kind, "upstream request failed"), nil)
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !tokenMatches(r.Header.Get(headerToken), token) {
			refuse(w, r, pipeline.DenyStatus(http.StatusForbidden, "egress_token_invalid", "egress token does not match"), nil)
			return
		}
		raw := r.Header.Get(headerDest)
		if raw == probeDest {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if _, ok := parseEgressDest(raw); !ok {
			slog.Warn("egress: bad destination", "dest", pipeline.SanitizeLogValue(raw))
			refuse(w, r, pipeline.DenyStatus(http.StatusBadRequest, "bad_request", "bad "+headerDest), nil)
			return
		}
		// Buffer the body before the proxy: a body read error must not reach
		// net/http's writeLoop, which would close the upstream connection under a
		// live response and cut the stream (the praxis e2e cut-stream flake). The
		// gateway caps the same body at its own limit, so this never buffers more
		// than the gateway already accepted.
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodySize)
			body, err := io.ReadAll(r.Body)
			if err != nil {
				bodyread.LogError("egress", r, len(body), maxRequestBodySize, err)
				status, fail := bodyread.Failure(r, maxRequestBodySize, err)
				refuse(w, r, pipeline.DenyStatus(status, fail.Kind, fail.Message), nil)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			r.ContentLength = int64(len(body))
		}
		rp.ServeHTTP(w, r)
	})
}

// parseEgressDest accepts only "http://host:port" and "https://host:port" (Decision 1).
func parseEgressDest(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil ||
		u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return nil, false
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil || host == "" || port == "" {
		return nil, false
	}
	return u, true
}
