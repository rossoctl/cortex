package contentexport

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rossoctl/cortex/core/model"
)

// RequestBody is which request body a line carries (#2586): the one Cortex forwarded, the one
// the client sent, or both. A plugin that rewrites requests (context-guru, tool-prune) makes the
// two differ; with none, they are the same bytes and the archive keeps only the client's.
type RequestBody string

const (
	// RequestForwarded writes the body as Cortex forwarded it, and the client's when no plugin
	// rewrote it. The default, and the only choice before #2586: "" means it too.
	RequestForwarded RequestBody = "forwarded"
	// RequestOriginal writes the body as the client sent it, before any plugin ran.
	RequestOriginal RequestBody = "original"
	// RequestBoth writes the forwarded body in request, as RequestForwarded does, and the
	// client's beside it in cortex.originalRequest when a plugin rewrote it.
	RequestBoth RequestBody = "both"
)

// ParseRequestBody reads a request-body choice: "", "forwarded", "original" or "both". Anything
// else is an error, so a typo never falls back to the default without a word.
func ParseRequestBody(s string) (RequestBody, error) {
	switch RequestBody(s) {
	case "", RequestForwarded:
		return RequestForwarded, nil
	case RequestOriginal, RequestBoth:
		return RequestBody(s), nil
	}
	return "", fmt.Errorf("request body must be forwarded, original or both, not %q", s)
}

// choice is f's request body, the default when unset.
func (f Filter) choice() RequestBody {
	if f.RequestBody == "" {
		return RequestForwarded
	}
	return f.RequestBody
}

// requestBodies is what a line writes of rq's request under choice c:
//   - primary goes in request;
//   - original, when set, goes in cortex.originalRequest (RequestBoth only);
//   - rewritten says a plugin changed the body Cortex forwarded, so the two differ;
//   - missingOriginal says the client's body is not in the capture, though the forwarded one
//     is: a capture ingested from a producer that sent only the forwarded body.
//
// RequestForwarded is the export as it was before #2586, byte for byte: the forwarded body when
// there is one, else the client's, and nothing else.
//
// Forwarded is the body after every request plugin, in the client's protocol: a body Cortex
// converted to another server's protocol (Translated) is never exported, under any choice.
//
// The other choices tell a rewrite by Forwarded being set: the archive keeps a body rewritten to
// nothing as empty, not nil (archive/capture.go), so that is a rewrite too, and both writes it.
// A capture with no client's body is not called rewritten: nothing shows what the client sent.
func requestBodies(rq *model.RequestCapture, c RequestBody) (primary, original []byte, rewritten, missingOriginal bool) {
	forwarded := rq.Forwarded
	missingOriginal = len(rq.Original) == 0 && len(forwarded) > 0
	rewritten = forwarded != nil && !missingOriginal && !bytes.Equal(forwarded, rq.Original)
	switch c {
	case RequestOriginal:
		return rq.Original, nil, rewritten, missingOriginal
	case RequestBoth:
		primary = forwarded
		if forwarded == nil {
			primary = rq.Original
		}
		if rewritten {
			original = rq.Original
		}
		return primary, original, rewritten, missingOriginal
	default:
		primary = forwarded
		if len(primary) == 0 {
			primary = rq.Original
		}
		// The default marks nothing: its lines stay as they were.
		return primary, nil, false, false
	}
}

// requestRead is a request as a line writes it under one choice, decoded: what Write writes and
// Scan labels, read in one place so the two cannot disagree.
type requestRead struct {
	body, original             []byte // decoded; original only under RequestBoth, for a rewritten call
	rewritten, missingOriginal bool   // as requestBodies says
	// withheld is the capture mark of a line whose request is not written at all, its response
	// neither: "missing-original" (RequestOriginal, no client's body) or "undecodable".
	withheld string
	// originalMark is why a RequestBoth line has no original beside its forwarded body:
	// "missing" or "undecodable". The forwarded body and the response are still written.
	originalMark string
}

// readRequest decodes rq's request bodies for choice c. Both bodies are read with the client's
// headers, which describe the client's body; the forwarded one was read so before #2586 too, so
// the default does not change. A forwarded body that cannot be read withholds the line, as
// before. Under RequestBoth, a client's body that cannot be read leaves the readable forwarded
// body written and is marked, not the whole line lost.
func readRequest(rq *model.RequestCapture, c RequestBody) requestRead {
	body, orig, rewritten, missingOriginal := requestBodies(rq, c)
	r := requestRead{rewritten: rewritten, missingOriginal: missingOriginal}
	if c == RequestOriginal && missingOriginal {
		r.withheld = "missing-original"
		return r
	}
	var ok bool
	if c == RequestBoth && rewritten && len(body) == 0 {
		// The forwarded body of a call a plugin rewrote to nothing has nothing to decode: the
		// client's Content-Encoding no longer applies to it (httpx.SetRequestBody drops it),
		// and reading it as gzip would fail and withhold a line whose other content is readable.
		// Only that body: an empty client's body is still read with its own headers, so one
		// labelled gzip is withheld as undecodable, as before. The default reads as it always has.
		r.body = body
	} else if r.body, ok = decodedBody(&model.ResponseCapture{Header: rq.Header, Body: body}); !ok {
		r.body, r.withheld = nil, "undecodable"
		return r
	}
	if orig != nil {
		if r.original, ok = decodedBody(&model.ResponseCapture{Header: rq.Header, Body: orig}); !ok {
			r.original, r.originalMark = nil, "undecodable"
		}
	}
	if c == RequestBoth && missingOriginal {
		r.originalMark = "missing"
	}
	return r
}

// maxWriters and maxWriterName bound what a line says of the plugins that rewrote its request:
// names come from the configuration, so a long or many-entried record cannot grow every line. A
// name is cut to maxWriterName only after it is redacted, so a cut never splits a secret out of
// a rule's reach; one longer than maxWriterRead is no plugin's name, and is dropped unread.
const (
	maxWriters    = 16
	maxWriterName = 96
	maxWriterRead = 1024
)

// rewriters is the plugins that rewrote req's request, in chain order, from the framework's
// body-mutation record on the request event (pipeline.Context.publishBodyMutation). nil when the
// event has no such record for the request: an older archive, an ingested event, or a rewrite the
// record does not cover. A name keeps only printable characters, uncut (the caller cuts it at
// maxWriterName after redaction); at most maxWriters are given.
func rewriters(req *model.SessionEvent) []string {
	raw, ok := req.Plugins["body-mutation"]
	if !ok {
		return nil
	}
	var rec struct {
		Phase   string   `json:"phase"`
		Plugins []string `json:"plugins"`
	}
	if json.Unmarshal(raw, &rec) != nil || rec.Phase != "request" {
		return nil
	}
	var out []string
	for _, p := range rec.Plugins {
		if len(out) == maxWriters {
			break
		}
		if len(p) > maxWriterRead {
			continue
		}
		if p = printable(p, maxWriterRead); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// printable is s without control or invalid characters, cut to at most n bytes on a rune
// boundary.
func printable(s string, n int) string {
	var b strings.Builder
	for _, r := range s {
		if r == utf8.RuneError || !unicode.IsPrint(r) {
			continue
		}
		if b.Len()+utf8.RuneLen(r) > n {
			break
		}
		b.WriteRune(r)
	}
	return b.String()
}
