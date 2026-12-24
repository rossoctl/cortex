package sessionapi

import (
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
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
// `since=<duration>` at most once, `format=wire` (the only format of version 1),
// `redact=none` for the raw content (C18), and `request_body=forwarded|original|both` at most
// once (#2586), answered in the Cortex-Request-Body header. Anything else in those is a 400.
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
	if !requestBodyParam(w, q, &f) {
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	// Which request body the lines carry, so a client that asked for one can tell this Cortex
	// honoured it: one from before the choice ignores request_body and sends no such header.
	w.Header().Set(requestBodyHeader, string(f.RequestBody))
	// Content: never kept by a browser or a cache, never sniffed as something else.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// The label summary comes after the lines, as a trailer: it is known only once every line is.
	w.Header().Set("Trailer", labelsTrailer)
	cw := &flushWriter{ResponseWriter: w}
	st, err := contentexport.Write(s.archive, cw, f)
	if err != nil {
		var unknown *contentexport.UnknownSessionsError
		if errors.As(err, &unknown) && !cw.wrote {
			msg, _ := json.Marshal(err.Error())
			jsonError(w, `{"error":`+string(msg)+`}`, http.StatusBadRequest)
			return
		}
		if listError(err) && !cw.wrote {
			// A redact list that cannot be read, or an entry refused, stops the export: said, with
			// the file or the entry's place and why, so the person can fix it.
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
	w.Header().Set(labelsTrailer, labelsSummary(st))
}

// listError reports whether err is the person's redact lists': a file that cannot be read, or an
// entry refused. Its text names the file or the entry's place, never an entry (from the review of
// #2413: a refused entry was answered "archive read failed").
func listError(err error) bool {
	return errors.Is(err, contentexport.ErrListFile) || errors.Is(err, contentexport.ErrListEntry)
}

// handleContentLabels serves GET /v1/content-labels: each session's model calls and the labels
// the content export would give them (contentexport.Scan), with no content, for choosing what to
// export. `session=<id>` is repeatable; none means every session the archive holds. It reads
// the content, so it answers only a caller on this machine, as the export does.
func (s *Server) handleContentLabels(w http.ResponseWriter, r *http.Request) {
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
	// since as the export takes it, so the calls and labels describe what an export with the
	// same since would hold.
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
	// The labels of the bodies an export with the same choice would write.
	if !requestBodyParam(w, q, &f) {
		return
	}
	res, err := contentexport.Scan(r.Context(), s.archive, f)
	if err != nil {
		var unknown *contentexport.UnknownSessionsError
		switch {
		case errors.As(err, &unknown):
			msg, _ := json.Marshal(err.Error())
			jsonError(w, `{"error":`+string(msg)+`}`, http.StatusBadRequest)
		case errors.Is(err, contentexport.ErrListFile):
			msg, _ := json.Marshal(err.Error())
			jsonError(w, `{"error":`+string(msg)+`}`, http.StatusInternalServerError)
		case r.Context().Err() != nil:
			return // the client is gone: nobody to answer
		default:
			jsonError(w, `{"error":"archive read failed"}`, http.StatusInternalServerError)
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_ = json.NewEncoder(w).Encode(res)
}

// requestBodyHeader names the request-body choice a content export's lines carry
// (contentexport.RequestBody).
const requestBodyHeader = "Cortex-Request-Body"

// requestBodyParam reads `request_body=forwarded|original|both` into f, at most once; absent or
// empty is forwarded, the export as it was before the choice existed. A bad or repeated value is
// answered 400 and false is returned.
func requestBodyParam(w http.ResponseWriter, q url.Values, f *contentexport.Filter) bool {
	vs := q["request_body"]
	if len(vs) > 1 {
		jsonError(w, `{"error":"request_body must appear at most once"}`, http.StatusBadRequest)
		return false
	}
	v := ""
	if len(vs) == 1 {
		v = vs[0]
	}
	rb, err := contentexport.ParseRequestBody(v)
	if err != nil {
		// A fixed string: the endpoint never echoes the caller's own bytes back (writeUsageError).
		jsonError(w, `{"error":"request_body must be forwarded, original or both"}`, http.StatusBadRequest)
		return false
	}
	f.RequestBody = rb
	return true
}

// labelsTrailer is the trailer the content export ends on: its label summary (labelsSummary).
const labelsTrailer = "Cortex-Export-Labels"

// maxTrailerBytes bounds the label summary. Go's client reads a chunked body's trailer into a
// 4 KiB buffer and fails the whole body past it ("suspiciously long trailer"), so the summary
// stays well under that: the counts always, and as many sessions as fit.
const maxTrailerBytes = 3000

// labelsSummary is the label summary as JSON: which checks were on, how many sessions are
// labelled, and the labels of as many of them, by id, as fit in maxTrailerBytes; truncated is set
// when some are left out. Every line's labels are in the export itself. truncatedSessions counts
// the sessions longer than the export reads, whose oldest calls are not in it (their lines carry
// the truncated label); truncated is about this summary, not about them.
func labelsSummary(st contentexport.Stats) string {
	sum := struct {
		MarkerCheck       bool                `json:"markerCheck"`
		ClientCheck       bool                `json:"clientCheck"`
		Labelled          int                 `json:"labelled"`
		TruncatedSessions int                 `json:"truncatedSessions,omitempty"`
		Sessions          map[string][]string `json:"sessions,omitempty"`
		Truncated         bool                `json:"truncated,omitempty"`
	}{MarkerCheck: st.MarkerCheck, ClientCheck: st.ClientCheck, Labelled: len(st.LabelledSessions),
		TruncatedSessions: len(st.Truncated)}
	sum.Truncated = len(st.LabelledSessions) > 0 // set until every session fits
	b, _ := json.Marshal(sum)
	for _, id := range slices.Sorted(maps.Keys(st.LabelledSessions)) {
		if sum.Sessions == nil {
			sum.Sessions = map[string][]string{}
		}
		sum.Sessions[id] = st.LabelledSessions[id]
		sum.Truncated = len(sum.Sessions) < len(st.LabelledSessions)
		next, _ := json.Marshal(sum)
		if len(next) > maxTrailerBytes {
			delete(sum.Sessions, id)
			sum.Truncated = true
			break
		}
		b = next
	}
	if len(sum.Sessions) == 0 {
		sum.Sessions = nil
		b, _ = json.Marshal(sum)
	}
	return string(b)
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
