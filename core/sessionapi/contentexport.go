package sessionapi

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/rossoctl/cortex/core/contentexport"
	"github.com/rossoctl/cortex/core/listener/httpx"
)

// handleContentExport serves GET /v1/content-export: a session's model calls WITH THEIR
// CONTENT, as Inference-Perf wire JSONL, redacted by default (core/contentexport, #1925). It is
// its own route, not a flag on /v1/export, so nothing reading one can mistake it for the other
// (C2), and it answers only a caller on this machine (contentExportLocal, C3).
//
// QUERY, parsed before the first byte as /v1/export does: `session=<id>` repeatable and required,
// `since=<duration>` at most once, `format=wire` (the only format of version 1), and
// `redact=none` for the raw content (C18). Anything else in those is a 400.
func (s *Server) handleContentExport(w http.ResponseWriter, r *http.Request) {
	if s.archive == nil {
		jsonError(w, `{"error":"session archive not enabled"}`, http.StatusNotFound)
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		jsonError(w, `{"error":"malformed query"}`, http.StatusBadRequest)
		return
	}
	f := contentexport.Filter{Identity: s.exportIdentity}
	for _, id := range q["session"] {
		if id != "" {
			f.Sessions = append(f.Sessions, id)
		}
	}
	if len(f.Sessions) == 0 {
		jsonError(w, `{"error":"name at least one session"}`, http.StatusBadRequest)
		return
	}
	if raws := q["since"]; len(raws) > 0 {
		if len(raws) > 1 {
			jsonError(w, `{"error":"since must appear at most once"}`, http.StatusBadRequest)
			return
		}
		if raws[0] != "" {
			d, err := parseSince(raws[0])
			if err != nil {
				jsonError(w, `{"error":"since must be a duration or Nd, e.g. 168h or 7d"}`, http.StatusBadRequest)
				return
			}
			f.Since = s.clock().Add(-d)
		}
	}
	for _, v := range q["format"] {
		if v != "" && v != "wire" {
			jsonError(w, `{"error":"format must be wire"}`, http.StatusBadRequest)
			return
		}
	}
	if len(q["redact"]) > 1 {
		// One choice, not "any none wins": a repeated redact is a caller bug.
		jsonError(w, `{"error":"redact must appear at most once"}`, http.StatusBadRequest)
		return
	}
	for _, v := range q["redact"] {
		switch v {
		case "", "default":
		case "none":
			f.Raw = true
		default:
			jsonError(w, `{"error":"redact must be default or none"}`, http.StatusBadRequest)
			return
		}
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	// Content: never kept by a browser or a cache, never sniffed as something else.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	cw := &flushWriter{ResponseWriter: w}
	st, err := contentexport.Write(s.archive, cw, f)
	if err != nil {
		var unknown *contentexport.UnknownSessionsError
		if errors.As(err, &unknown) && !cw.wrote {
			msg, _ := json.Marshal(err.Error())
			jsonError(w, `{"error":`+string(msg)+`}`, http.StatusBadRequest)
			return
		}
		if errors.Is(err, contentexport.ErrListFile) && !cw.wrote {
			// A redact list that cannot be read stops the export: said, with the file and why,
			// so the person can fix it.
			msg, _ := json.Marshal(err.Error())
			jsonError(w, `{"error":`+string(msg)+`}`, http.StatusInternalServerError)
			return
		}
		if !cw.wrote {
			jsonError(w, `{"error":"archive read failed"}`, http.StatusInternalServerError)
			return
		}
		// Past the first line, as /v1/export: a broken connection is the only honest signal.
		slog.Warn("sessionapi: content export truncated", "error", err)
		panic(http.ErrAbortHandler)
	}
	if len(st.Withheld) > 0 {
		slog.Info("sessionapi: content export: sessions withheld by their opt-out", "sessions", st.Withheld)
	}
}

// contentExportLocal answers only a caller on this machine, whatever the server is bound to
// (C3). It checks, in order:
//   - the connection comes from a loopback address;
//   - a request a proxy forwarded is refused, by the headers proxies add (forwardedHeaders, and
//     any X-Envoy-* header): a proxy on this machine would make a remote caller's connection
//     look local;
//   - then httpx.LoopbackOnly: a loopback Host (against DNS rebinding), and no browser Origin.
//
// A local forwarder that adds no header at all (nginx's plain proxy_pass) cannot be told from a
// local client: the route assumes none runs in front of the session API on this machine.
func contentExportLocal(h http.Handler) http.Handler {
	inner := httpx.LoopbackOnly(h)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
			http.Error(w, "the content export is served only to a caller on this machine", http.StatusForbidden)
			return
		}
		for name := range r.Header {
			if forwardedHeaders[name] || strings.HasPrefix(name, "X-Envoy-") {
				http.Error(w, "the content export is not served through a proxy", http.StatusForbidden)
				return
			}
		}
		inner.ServeHTTP(w, r)
	})
}

// forwardedHeaders are the headers a proxy or load balancer adds, in Go's canonical form.
var forwardedHeaders = map[string]bool{
	"Forwarded": true, "X-Forwarded-For": true, "X-Forwarded-Host": true, "X-Forwarded-Proto": true,
	"X-Original-Forwarded-For": true, "X-Real-Ip": true, "X-Client-Ip": true, "True-Client-Ip": true,
	"Cf-Connecting-Ip": true, "Via": true,
}
