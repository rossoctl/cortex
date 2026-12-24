// Package apiclient talks to AuthBridge's session events HTTP API at
// :9094 by default. It owns the wire protocol so the TUI only deals in
// domain types.
package apiclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/rossoctl/cortex/core/cost/usage"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
)

// Client is a handle to a session API endpoint. Safe for concurrent use.
//
// Two http.Clients share a single Transport: `http` for short REST calls,
// `httpStream` for SSE. NEITHER carries an http.Client.Timeout — the CALLER's
// context deadline is the bound, and getJSON supplies restDefaultTimeout only when
// the caller passed no deadline at all. Sharing the Transport keeps the
// idle-connection pool warm across reconnects so a long session doesn't leak
// Transports.
//
// NO CLIENT-WIDE TIMEOUT, because one applies to every call this Client will ever make and
// so cannot be reconciled with per-call budgets that legitimately differ by 3x. A per-call
// default that DEFERS to a deadline the caller set keeps the protection for callers with none
// (the TUI passes its root context to GetPipeline / GetPluginCatalog / ListSessions /
// GetSession) without overriding one that does. The transport's HeaderTimeout is the liveness
// backstop underneath both, sized so it cannot pre-empt either.
type Client struct {
	endpoint   string
	http       *http.Client
	httpStream *http.Client
	// reconnectAfter waits out a stream's reconnect backoff. It is time.After, as a field so a
	// test can reconnect at once.
	reconnectAfter func(time.Duration) <-chan time.Time
}

// restDefaultTimeout bounds a REST call whose caller supplied NO deadline, so a dead
// endpoint cannot hang a caller forever. 10s, the value the http.Client carried
// before, because that is the bound those callers have always had — this change is not
// the place to lengthen their failure time.
//
// A FLOOR, never a ceiling: a caller with its own deadline keeps it, shorter or
// longer.
//
// A var rather than a const so a test can shorten it and assert the behaviour in
// milliseconds. Nothing in production writes it.
var restDefaultTimeout = 10 * time.Second

// HeaderTimeout is the longest this client waits for a peer to BEGIN answering, on every
// call, buffered or streamed. See New for why the bound belongs to the transport.
//
// A LIVENESS BACKSTOP, NEVER A BUDGET, and the difference is the whole reason it is two
// minutes rather than the 10s the deleted http.Client.Timeout used. "Waiting for headers" is
// not the same as "reaching the server": net/http starts this clock at the request and stops
// it at the first response header, so everything the SERVER does in between is inside the
// window. /v1/usage does all of its work there — handleUsage computes the snapshot and only
// then writes headers, and for a symbolic window that means walking up to eight day files off
// a path an operator configured and possibly a slow mount.
//
// So a 10s value reinstated exactly the pre-emption removing http.Client.Timeout was meant to
// end: `agentop cost` budgets 15s BECAUSE the ledger scan is slow, and a scan over 10s died at
// 10s with "timeout awaiting response headers". Measured, not reasoned about: with the bound
// at 200ms and a caller budget of 2s, a server that spent 500ms scanning failed at 202ms.
//
// Two minutes is above every budget any caller in this module sets and still bounds a wedged
// peer, which is all this is for. EXPORTED so that relationship can be asserted rather than
// remembered — see TestCallerBudgets_FitUnderTheHeaderBackstop in package main. A caller
// adding a longer budget than this has to raise it.
const HeaderTimeout = 2 * time.Minute

// responseHeaderTimeout is HeaderTimeout, as a var so a test can shorten it to milliseconds.
// Nothing in production writes it.
var responseHeaderTimeout = HeaderTimeout

// streamDefaultTimeout bounds a STREAMED call whose caller supplied no deadline — the whole
// call, body read included, which is exactly what HeaderTimeout does not do.
//
// IT CLOSES A REGRESSION THIS CLIENT INTRODUCED. Removing http.Client.Timeout removed the only
// bound the streaming path had on the body, and the header bound that replaced it stops at the
// first response header by definition. So a proxy that sent headers and then stalled mid-body
// hung the caller FOREVER, where the deleted 10s Timeout had bounded it — and the TUI is
// exactly that caller: tui/paging.go fetches each older page with the app's root context,
// which carries no deadline. The pre-header stall regressed from 10s to two minutes; this one
// had regressed from 10s to unbounded, which is the worse of the two.
//
// A GENEROUS 60s, not the old 10s, because 10s is what emptied the timeline: a full-body
// snapshot was ~209KB an event and 17 seconds of transfer. The page is ~1KB an event and
// SnapshotEventLimit events, so ~2MB — 60s is a floor of 34KB/s, which no working link is
// under and no bounded page needs.
//
// HERE AND NOT AT THE CALL SITE. One call site is one fix; the property that failed is "a
// deadline-less streaming caller is unbounded", and a per-caller budget leaves the next caller
// to rediscover it. This is the same rule getJSON already applies with restDefaultTimeout —
// supply a default only where the caller set none, never override one that exists — so a
// caller with its own budget is unaffected in either direction.
//
// SSE IS NOT AFFECTED, which is what makes a default here safe at all: Stream goes through
// c.httpStream.Do directly and never reaches getBody, so no long-lived stream inherits this.
// A var so a test can shorten it.
var streamDefaultTimeout = 60 * time.Second

// streamDeadline applies streamDefaultTimeout; tests replace it to end the call at a chosen point.
var streamDeadline = context.WithTimeout

// New returns a Client pointed at endpoint (e.g. "http://localhost:9094").
// Trailing slash is tolerated.
func New(endpoint string) *Client {
	// Clone the default transport rather than reuse it so tests / multiple
	// Clients don't share connection pools.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// Bounds the wait for a peer to START answering, without bounding the transfer — the one
	// shape a Timeout on the http.Client could not express, and the reason it is safe to
	// remove that Timeout rather than merely convenient.
	//
	// GetSessionPage streams through getBody and returns an unread body, so it has no
	// buffered-call deadline to inherit; without this, a proxy that accepted the connection
	// and then stalled BEFORE ANY HEADER would hang the TUI until the operator quit it. And it
	// fixes what the deleted Timeout broke: that one covered the body read too, which is why a
	// large snapshot failed at 10s and came up empty. A header bound cannot do that however
	// big the response is.
	//
	// WHICH IS ALSO ITS LIMIT, and stating only the pre-header stall here is how the other half
	// went missing: this bound ends at the first response header, so a peer that sends headers
	// and then stalls MID-BODY is not covered by it at all. The deleted Timeout did cover that.
	// streamDefaultTimeout is what covers it now, and it is not on the transport because it
	// must not apply to a caller that set its own budget.
	//
	// IT IS NOT A "REACH THE SERVER" BOUND, which is how it was first described and is the
	// mistake worth stating here: the server's own work happens inside this window, because
	// nothing obliges a handler to write headers before it computes — and /v1/usage does not.
	// That is why HeaderTimeout is a generous backstop and not a budget; see its doc.
	//
	// Safe on the shared transport, SSE included: a server sends event-stream headers
	// immediately and this does not bound the gaps between events afterwards.
	transport.ResponseHeaderTimeout = responseHeaderTimeout
	return &Client{
		endpoint: trimSlash(endpoint),
		// No Timeout on either: see the type doc. An http.Client.Timeout applies to
		// every call this Client will ever make, so it cannot be reconciled with
		// per-call budgets that legitimately differ by 3x.
		http: &http.Client{
			Transport: transport,
		},
		httpStream: &http.Client{
			Transport: transport,
		},
		reconnectAfter: time.After,
	}
}

// Endpoint returns the server's base URL. Used by the TUI to display context.
func (c *Client) Endpoint() string { return c.endpoint }

// ListSessions fetches /v1/sessions.
func (c *Client) ListSessions(ctx context.Context) ([]session.SessionSummary, error) {
	var body struct {
		Sessions []session.SessionSummary `json:"sessions"`
	}
	if err := c.getJSON(ctx, "/v1/sessions", &body); err != nil {
		return nil, err
	}
	return body.Sessions, nil
}

// SessionList is /v1/sessions with history: the sessions, and the session archive's usage.
type SessionList struct {
	Sessions []session.SessionSummary `json:"sessions"`
	// Archive is nil from a proxy with no session archive — or one that predates it, and
	// answered the plain list because it ignores the query.
	Archive *pipeline.ArchiveUsage `json:"archive,omitempty"`
}

// ListSessionsArchived fetches /v1/sessions?archived=true: the live sessions plus every one the
// proxy's session archive holds and memory no longer does, marked Resident false.
func (c *Client) ListSessionsArchived(ctx context.Context) (SessionList, error) {
	var body SessionList
	if err := c.getJSON(ctx, "/v1/sessions?archived=true", &body); err != nil {
		return SessionList{}, err
	}
	return body, nil
}

// Export streams GET /v1/export: the session archive as content-free records, one NDJSON
// line per archived event. sessions names the sessions to carry (nil or empty: every one
// the archive holds); since is the raw query value the server parses ("168h" or "7d") and
// "" omits the floor.
//
// A STREAM, NOT A DOCUMENT: the body is the whole export — a month of traffic, ~12MB — and
// the caller reads and closes it. getBody's status mapping is the whole error contract
// here: an unknown session or a malformed since is a 400 the server answers BEFORE its
// first byte, carrying its own words (the archived session ids, or the accepted since
// forms). A current proxy renders that refusal under a byte budget sized to fit the 512
// bytes getBody reads of a 400 body, so the detail survives; an older one caps by id
// COUNT rather than by bytes, and long ids there can still overrun the read, in which
// case badRequestDetail finds nothing and the error carries ErrNoDetail beside
// ErrBadRequest — check that rather than the server's wording to tell "it would not say
// why" from "it refused something else". A proxy without an archive is a 404.
//
// A WALK THAT DIES PAST ITS FIRST RECORD IS AN ERROR ON THE BODY READ, not a short
// success: the server resets the connection rather than ending the body cleanly, so the
// caller's read fails instead of returning io.EOF (an older proxy predating that ends
// the body cleanly, and a truncated export there is indistinguishable from a whole one).
// Every complete line already read stays valid NDJSON either way.
// withToolCalls ADDS the paired tool-call records to the stream (`?include=toolCalls`).
//
// A PROXY PREDATING THE PARAMETER IGNORES IT AND ANSWERS 200 WITH THE PLAIN STREAM. net/url
// puts unknown keys in the query like any other, and that handler never looked at `include`,
// so there is no refusal to rely on: the caller asked for tool calls and silently received an
// export without them. An earlier version of this comment claimed a 400, which was true only
// of a server that already has the feature — exactly the case where it does not matter.
//
// So detection is the CALLER's job, and ExportSkewError is what it gets. Do not infer support
// from the presence of toolCall records: an archive with no tool calls legitimately produces
// none, so their absence cannot distinguish an old proxy from a quiet one. The signal is
// `kind` on the EVENT records, which a current server stamps on every line whenever the
// opt-in applies (spec T28) and an old one never writes at all.
func (c *Client) Export(ctx context.Context, sessions []string, since string, withToolCalls bool) (io.ReadCloser, error) {
	q := url.Values{}
	for _, id := range sessions {
		if id != "" {
			q.Add("session", id)
		}
	}
	if since != "" {
		q.Set("since", since)
	}
	if withToolCalls {
		q.Set("include", "toolCalls")
	}
	path := "/v1/export"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	return c.getBody(ctx, path)
}

// ContentExport streams GET /v1/content-export: the named sessions' model calls with their
// content, redacted unless raw (#1925). The proxy answers only a caller on its own machine.
//
// requestBody is which request body the lines carry, "" or "forwarded" for the default
// (#2586). A proxy from before the choice ignores it and would send the forwarded body, so for
// any other choice the answer must name it in its Cortex-Request-Body header, or the export is
// ErrRequestBodyUnsupported before a byte of it is read.
func (c *Client) ContentExport(ctx context.Context, sessions []string, since string, raw bool, requestBody string) (io.ReadCloser, error) {
	q := url.Values{}
	for _, id := range sessions {
		if id != "" {
			q.Add("session", id)
		}
	}
	if since != "" {
		q.Set("since", since)
	}
	q.Set("format", "wire")
	if raw {
		q.Set("redact", "none")
	}
	if nonDefaultRequestBody(requestBody) {
		q.Set("request_body", requestBody)
	}
	body, err := c.getBody(ctx, "/v1/content-export?"+q.Encode())
	if err != nil || !nonDefaultRequestBody(requestBody) {
		return body, err
	}
	if got := Header(body, ContentExportRequestBodyHeader); got != requestBody {
		_ = body.Close()
		return nil, ErrRequestBodyUnsupported
	}
	return body, nil
}

// ContentExportRequestBodyHeader is the header a content export names its request-body choice in.
const ContentExportRequestBodyHeader = "Cortex-Request-Body"

// ErrRequestBodyUnsupported is a proxy that did not confirm the request-body choice asked for:
// one from before the choice existed, which exports the forwarded body whatever is asked.
var ErrRequestBodyUnsupported = errors.New("this Cortex cannot choose the request body: it predates --request-body (`cortex update`)")

// nonDefaultRequestBody reports whether rb asks for something the default does not write.
func nonDefaultRequestBody(rb string) bool { return rb != "" && rb != "forwarded" }

// SessionLabels is one session's model calls and labels, from GET /v1/content-labels.
type SessionLabels struct {
	Calls  int      `json:"calls"`
	Labels []string `json:"labels,omitempty"`
}

// ContentLabels is GET /v1/content-labels: which label checks are on, and each session's model
// calls and labels, read from the content without exporting it.
type ContentLabels struct {
	MarkerCheck bool                     `json:"markerCheck"`
	ClientCheck bool                     `json:"clientCheck"`
	Sessions    map[string]SessionLabels `json:"sessions"`
	// RequestBody is the request-body choice the labels were read under; a proxy from before the
	// choice leaves it out.
	RequestBody string `json:"requestBody,omitempty"`
}

// ContentLabels fetches the labels of sessions (every archived one when sessions is empty), over
// the calls within since ("" for all), as an export with the same since and requestBody would
// hold them. It reads the archive's content, so it can take a while on a large one; the proxy
// answers only a caller on its own machine. A proxy from before the route is ErrNotFound; one
// from before the request-body choice, asked for a non-default one, is ErrRequestBodyUnsupported.
func (c *Client) ContentLabels(ctx context.Context, sessions []string, since, requestBody string) (ContentLabels, error) {
	q := url.Values{}
	for _, id := range sessions {
		if id != "" {
			q.Add("session", id)
		}
	}
	if since != "" {
		q.Set("since", since)
	}
	if nonDefaultRequestBody(requestBody) {
		q.Set("request_body", requestBody)
	}
	path := "/v1/content-labels"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	body, err := c.getBody(ctx, path)
	if err != nil {
		return ContentLabels{}, err
	}
	defer body.Close()
	var out ContentLabels
	if err := json.NewDecoder(io.LimitReader(body, 64<<20)).Decode(&out); err != nil {
		return ContentLabels{}, fmt.Errorf("%s: %w", path, err)
	}
	if nonDefaultRequestBody(requestBody) && out.RequestBody != requestBody {
		return ContentLabels{}, ErrRequestBodyUnsupported
	}
	return out, nil
}

// ContentExportLabelsTrailer is the trailer a content export ends on: the labelled sessions and
// which label checks were on (ExportLabels).
const ContentExportLabelsTrailer = "Cortex-Export-Labels"

// ExportLabels is the content export's label summary: each labelled session's labels, and
// whether any marking and any client name was listed. Truncated says Sessions holds only some of
// them; TruncatedSessions counts the exported sessions whose oldest calls the export does not
// hold.
type ExportLabels struct {
	MarkerCheck       bool                `json:"markerCheck"`
	ClientCheck       bool                `json:"clientCheck"`
	Labelled          int                 `json:"labelled"`
	TruncatedSessions int                 `json:"truncatedSessions,omitempty"`
	Sessions          map[string][]string `json:"sessions,omitempty"`
	Truncated         bool                `json:"truncated,omitempty"`
}

// ContentExportLabels reads the label summary off a content export body read to its end. ok is
// false when the proxy sent none: one from before the labels, or an export cut short.
func ContentExportLabels(body io.Reader) (ExportLabels, bool) {
	var l ExportLabels
	v := Trailer(body, ContentExportLabelsTrailer)
	if v == "" || json.Unmarshal([]byte(v), &l) != nil {
		return ExportLabels{}, false
	}
	return l, true
}

// SummaryView is the projection every timeline fetch asks for. Must match
// sessionapi's recognised `view` value.
const SummaryView = "summary"

// SnapshotEventLimit is how many events a snapshot asks for.
//
// Sent explicitly rather than relying on the server's default, so what this client is
// willing to hold is visible here and tunable without a server change.
//
// RAISED FROM 500 TO THE SERVER'S OWN CEILING, because the reason for the smaller
// number is gone. 500 was picked when a snapshot carried message bodies: a day-old
// session was 5000 events and a gigabyte of JSON, 17s of transfer against a 10s
// client-wide timeout, and the whole request failed with an empty timeline to show for
// it. That timeout is GONE — the bound is on response HEADERS now and does not cap the
// body read, so the 17s transfer would succeed today; see New. The limit is about what
// agentop HOLDS IN MEMORY, which was always the better reason for it. With
// view=summary an event is ~1KB rather than ~209KB, so 2000 events is about 2MB —
// less than half of what 500 full events cost, fetched in a fraction of the time.
//
// The cost of the old number was not just latency. A 1000-event session showed its
// newest 500 and the operator had to know to press [o] for the rest, so "sort
// oldest first" silently meant "oldest of the newest 500". Reaching the server's
// maxEventLimit means a normal session arrives whole and that trap is gone.
//
// A ceiling still exists, and this is it: 2000 is what the server clamps to, so
// asking for more would be a request the server quietly shrinks. Sessions longer
// than that still page, which is what the ▲ row and the "N older" footer note are for.
const SnapshotEventLimit = 2000

// GetSession fetches the most recent SnapshotEventLimit events of a session. Returns an
// error whose Unwrap chain includes ErrNotFound if the server returned 404.
//
// The returned view's TotalEvents is non-zero when older events exist that this
// response does not carry.
func (c *Client) GetSession(ctx context.Context, id string) (*pipeline.SessionView, error) {
	return c.GetSessionTail(ctx, id, SnapshotEventLimit)
}

// GetSessionTail fetches the most recent limit events of a session. The tail is the newest
// page, so this is GetSessionPage with no cursor.
func (c *Client) GetSessionTail(ctx context.Context, id string, limit int) (*pipeline.SessionView, error) {
	return c.GetSessionPage(ctx, id, 0, limit)
}

// ErrNotFound is returned when the server responds 404.
var ErrNotFound = fmt.Errorf("apiclient: not found")

// ErrBadRequest is returned when the server responds 400 — it understood the request
// and refused it.
//
// Distinguished from every other non-200 because it is the one that is the CALLER's
// fault and the one a caller can act on: an unsupported window, a resolution the
// storage cannot divide, session= alongside a symbolic window. Without it "unexpected
// status 400" was indistinguishable from a dial failure, and a CLI would tell a user
// their proxy was down when the real answer was "that proxy does not know that
// window". The server's own message is carried through — see getBody for why that is
// safe.
var ErrBadRequest = fmt.Errorf("apiclient: bad request")

// ErrNoDetail accompanies ErrBadRequest when the server's own words did NOT survive: the
// 400 body was not the documented shape, or it was longer than the 512 bytes getBody
// reads and the JSON arrived cut.
//
// Wrapped ALONGSIDE ErrBadRequest, never instead of it, so an errors.Is(err,
// ErrBadRequest) caller is unaffected. It exists because "the refusal explained itself"
// and "it did not" are different situations for a caller that wants to add a hint: the
// only other way to tell them apart is to match the formatting getBody itself applies,
// or to guess from the server's wording — and a message about a different parameter
// then reads as a missing detail. See cmd_export.go's ErrBadRequest branch.
var ErrNoDetail = fmt.Errorf("apiclient: no detail")

// noDetail adds ErrNoDetail to an error's chain without adding anything to its text.
//
// The wrapped message is what a user sees, and it is already complete ("…: apiclient:
// bad request"); appending the sentinel's own words would only make it read worse. Is
// reports both the sentinel and whatever the wrapped error carries, so
// errors.Is(err, ErrBadRequest) and errors.Is(err, ErrNoDetail) both hold.
type noDetail struct{ error }

func (n noDetail) Is(target error) bool { return target == ErrNoDetail }

func (n noDetail) Unwrap() error { return n.error }

// PipelineView is the decoded shape of GET /v1/pipeline.
type PipelineView struct {
	Inbound  []PipelinePlugin `json:"inbound"`
	Outbound []PipelinePlugin `json:"outbound"`
}

// PipelinePlugin describes one plugin's position, direction, and
// capabilities. Mirrors the server's pipelinePluginView exactly.
type PipelinePlugin struct {
	Name          string          `json:"name"`
	Direction     string          `json:"direction"`
	Position      int             `json:"position"`
	ReadsBody     bool            `json:"readsBody"`
	Requires      []string        `json:"requires,omitempty"`
	RequiresAny   []string        `json:"requiresAny,omitempty"`
	RequiresLater []string        `json:"requiresLater,omitempty"`
	Description   string          `json:"description,omitempty"`
	Config        json.RawMessage `json:"config,omitempty"`
	// OnError is the plugin's on_error policy, "" for the default (enforce): the proxy sends
	// it only when it is not. A plugin under observe runs, but its rejections, body writes and
	// redirects are dropped — header writes still apply — so in those respects its Config says
	// what it would do rather than what it does.
	OnError pipeline.ErrorPolicy `json:"onError,omitempty"`
	Metrics []PluginMetric       `json:"metrics,omitempty"`
}

// PluginMetric mirrors core/pipeline.Metric on the wire. Kept as a local
// type rather than importing the server struct, matching PluginFieldEntry:
// the client owns its decode shape, and a decode test guards the tags
// against drift.
type PluginMetric struct {
	Name  string  `json:"name"`
	Value float64 `json:"value"`
	Unit  string  `json:"unit,omitempty"`
	Note  string  `json:"note,omitempty"`
}

// GetPipeline fetches /v1/pipeline.
func (c *Client) GetPipeline(ctx context.Context) (*PipelineView, error) {
	var view PipelineView
	if err := c.getJSON(ctx, "/v1/pipeline", &view); err != nil {
		return nil, err
	}
	return &view, nil
}

// PluginCatalog is the decoded shape of GET /v1/plugins.
type PluginCatalog struct {
	Plugins []PluginCatalogEntry `json:"plugins"`
}

// PluginCatalogEntry mirrors the server's sessionapi.CatalogEntry.
// Describes a registered plugin's static type-level metadata; the
// catalog includes plugins not currently in the active pipeline.
type PluginCatalogEntry struct {
	Name          string             `json:"name"`
	Direction     string             `json:"direction,omitempty"`
	ReadsBody     bool               `json:"readsBody,omitempty"`
	Requires      []string           `json:"requires,omitempty"`
	RequiresAny   []string           `json:"requiresAny,omitempty"`
	RequiresLater []string           `json:"requiresLater,omitempty"`
	Description   string             `json:"description,omitempty"`
	Fields        []PluginFieldEntry `json:"fields,omitempty"`
}

// PluginFieldEntry mirrors sessionapi.FieldSchemaEntry — per-field
// schema metadata for a plugin's config. Used by agentop edit's
// templates renderer; nil for plugins without configs.
type PluginFieldEntry struct {
	Name        string             `json:"name"`
	Type        string             `json:"type"`
	Required    bool               `json:"required,omitempty"`
	Description string             `json:"description,omitempty"`
	Default     string             `json:"default,omitempty"`
	Enum        []string           `json:"enum,omitempty"`
	Fields      []PluginFieldEntry `json:"fields,omitempty"`
}

// GetPluginCatalog fetches /v1/plugins. Returns ErrNotFound when the
// server is too old to serve the endpoint (no WithCatalog option) so
// callers can degrade gracefully.
func (c *Client) GetPluginCatalog(ctx context.Context) (*PluginCatalog, error) {
	var cat PluginCatalog
	if err := c.getJSON(ctx, "/v1/plugins", &cat); err != nil {
		return nil, err
	}
	return &cat, nil
}

// getBody issues the GET and hands back the body for the caller to read and close.
//
// Split out of getJSON so a caller that must NOT buffer the whole response — the session
// snapshot, which reaches hundreds of megabytes — can stream the body while still sharing
// this one place that knows how the API reports 404 and other statuses. See snapshot.go.
//
// A DEADLINE-LESS CALLER GETS streamDefaultTimeout, and it has to outlive this function: the
// body is returned unread, so a deferred cancel would abort the caller's first Read. It
// travels with the body instead and fires on Close — see bodyWithCancel. Every FAILURE path
// releases it here, through one deferred check on the named error rather than a call before
// each return, because that is the version that cannot be forgotten when a status branch is
// added.
func (c *Client) getBody(ctx context.Context, path string) (body io.ReadCloser, err error) {
	cancel := context.CancelFunc(func() {})
	if _, ok := ctx.Deadline(); !ok {
		ctx, cancel = streamDeadline(ctx, streamDefaultTimeout)
	}
	defer func() {
		if err != nil {
			cancel()
		}
	}()
	req, rerr := http.NewRequestWithContext(ctx, "GET", c.endpoint+path, nil)
	if rerr != nil {
		return nil, rerr
	}
	resp, derr := c.http.Do(req)
	if derr != nil {
		return nil, derr
	}
	if resp.StatusCode == http.StatusNotFound {
		// Drained before closing so the connection returns to the pool rather than
		// being torn down — agentop polls this API.
		io.Copy(io.Discard, resp.Body) //nolint:errcheck // draining a discarded body
		_ = resp.Body.Close()
		return nil, fmt.Errorf("%s: %w", path, ErrNotFound)
	}
	if resp.StatusCode == http.StatusBadRequest {
		// The server's own words, bounded. Every message /v1/* returns for a 400 is a
		// fixed string authored server-side and interpolates no query input — that is a
		// stated requirement of writeUsageError, because the endpoint is unauthenticated —
		// so forwarding it cannot reflect the caller's own bytes back at them. Bounded
		// anyway, because this client cannot verify what it is talking to.
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		_ = resp.Body.Close()
		if detail := badRequestDetail(msg); detail != "" {
			return nil, fmt.Errorf("%s: %w: %s", path, ErrBadRequest, detail)
		}
		// Both sentinels: the request was refused, AND the refusal did not say why.
		// noDetail carries the second one WITHOUT adding words, because this message is
		// printed to a user and "bad request: apiclient: no detail" reads worse than the
		// bare refusal it replaces.
		return nil, noDetail{fmt.Errorf("%s: %w", path, ErrBadRequest)}
	}
	if resp.StatusCode >= 500 {
		// The server's own words for a failure it names, such as a redact list it cannot read,
		// read the same bounded and sanitised way as a 400's; a body that is not that shape
		// gives the bare status.
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		_ = resp.Body.Close()
		if detail := badRequestDetail(msg); detail != "" {
			return nil, fmt.Errorf("%s: status %d: %s", path, resp.StatusCode, detail)
		}
		return nil, fmt.Errorf("%s: unexpected status %d", path, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("%s: unexpected status %d", path, resp.StatusCode)
	}
	return bodyWithCancel{ReadCloser: resp.Body, cancel: cancel, resp: resp}, nil
}

// Trailer is the trailer name of the response body came from, once body has been read to its
// end, and "" before then, when there is none, or for a body that did not come from this client.
func Trailer(body io.Reader, name string) string {
	b, ok := body.(bodyWithCancel)
	if !ok || b.resp == nil {
		return ""
	}
	return b.resp.Trailer.Get(name)
}

// Header is the named header of the response body came with, "" when body is not one getBody
// returned.
func Header(body io.Reader, name string) string {
	b, ok := body.(bodyWithCancel)
	if !ok || b.resp == nil {
		return ""
	}
	return b.resp.Header.Get(name)
}

// bodyWithCancel releases a request's deadline when the body is closed.
//
// The deadline getBody may add covers the body read, so it cannot be released when getBody
// returns — that is the whole point of it — and Go has nowhere else to hang the lifetime. The
// caller already closes the body (snapshot.go defers it), so Close is the honest hook.
//
// CLOSE FIRST, THEN CANCEL. Cancelling a live request tears the connection down; closing a
// fully-read body returns it to the pool, and agentop polls this API. Reversing the two costs a
// connection per page.
//
// A caller that never closes leaks nothing but the timer, until the deadline fires. That is
// bounded by construction, which is more than the unbounded read this replaced.
type bodyWithCancel struct {
	io.ReadCloser
	cancel context.CancelFunc
	resp   *http.Response // for its trailer (Trailer)
}

func (b bodyWithCancel) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

// badRequestDetail pulls the "error" field out of a 400 body.
//
// Returns "" for anything it cannot read as the documented shape, so a proxy that
// answered 400 with HTML or with nothing produces a bare ErrBadRequest rather than a
// line of markup in a terminal.
func badRequestDetail(body []byte) string {
	var payload struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return ""
	}
	// CONTROL RUNES STRIPPED before anything else. This string is printed to a terminal and, in
	// the TUI, into a flash line — so an escape sequence in it can reposition the cursor, recolour
	// the rest of the session or hide what follows. The endpoint is UNAUTHENTICATED and this client
	// cannot verify what answered, which is the same reason the read is already bounded at 512
	// bytes: that bound stops a flood, this one stops a payload that fits inside it.
	//
	// pipeline.IsControlRune is the predicate the ledger and the aggregate already sanitise their
	// labels with, so a byte refused on one surface is not accepted on another.
	return serverText(payload.Error)
}

// serverText is s with control runes removed and surrounding space trimmed: a string a server
// wrote, made safe to print. See badRequestDetail for why.
func serverText(s string) string {
	var clean strings.Builder
	for _, r := range s {
		if pipeline.IsControlRune(r) {
			continue
		}
		clean.WriteRune(r)
	}
	return strings.TrimSpace(clean.String())
}

func (c *Client) getJSON(ctx context.Context, path string, out any) error {
	// The caller's deadline governs; this only supplies one where there is none.
	// Checked rather than applied unconditionally, because context.WithTimeout
	// SHORTENS but never lengthens: applying it to a 15s budget would reinstate the
	// pre-emption removing http.Client.Timeout was meant to end. See restDefaultTimeout.
	//
	// HERE AND NOT IN getBody, which is the shared status-handling path and would look
	// like the tidier home. getBody RETURNS an unread body — snapshot.go streams a
	// session that reaches hundreds of megabytes, 17 seconds of transfer — so a
	// deadline applied there would cancel mid-read and resurrect the empty-timeline
	// failure that SnapshotEventLimit exists to bound. This function buffers and decodes
	// before returning, so its deadline covers exactly the work it waits on.
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, restDefaultTimeout)
		defer cancel()
	}
	body, err := c.getBody(ctx, path)
	if err != nil {
		return err
	}
	defer body.Close() //nolint:errcheck // read-only body
	if err := json.NewDecoder(body).Decode(out); err != nil {
		return fmt.Errorf("%s: decode: %w", path, err)
	}
	return nil
}

func trimSlash(s string) string {
	for len(s) > 0 && s[len(s)-1] == '/' {
		s = s[:len(s)-1]
	}
	return s
}

// GetUsage fetches time-bucketed usage aggregates from GET /v1/usage.
//
// sessionID empty means all sessions combined. resolution is the width of the
// buckets returned — the server folds, so a 1h window at 5m arrives as 12
// buckets rather than 60. Read the returned Snapshot.BucketSeconds rather than
// assuming the requested resolution was honored.
//
// Returns ErrNotFound when the proxy has no usage aggregator wired (older
// binary, or session tracking disabled), which callers should render as
// "unavailable" rather than as an empty chart.
func (c *Client) GetUsage(ctx context.Context, window, resolution time.Duration, sessionID string, group usage.Group) (*usage.Snapshot, error) {
	// Expressed in terms of GetUsageWindow so there is ONE request-building path.
	// Two would drift on query encoding or on the ErrNotFound behaviour the godoc
	// above promises, and the drift would show up as a chart that works on one code
	// path and 404s on the other.
	return c.GetUsageWindow(ctx, window.String(), resolution, sessionID, group)
}

// GetUsageWindow fetches a snapshot for a symbolic window the server names —
// "today", "7d", "month" — which a time.Duration cannot express.
//
// A sibling of GetUsage rather than a widened signature: GetUsage has several
// callers and its duration parameters are the right shape for the chart windows,
// which really are fixed lengths. "Today" is not a length, it is a boundary.
//
// Read Snapshot.Window rather than assuming this one was served. A symbolic window
// requested where the proxy has no durable cost ledger — Kubernetes, by design —
// is answered from the in-memory ring's maximum span instead, and the response
// names the window it actually served. Labelling that figure "today" would report
// six hours as a day.
//
// resolution of 0 omits the parameter, leaving the server's default. The ledger
// serves a symbolic window as a single bucket and does not read the resolution at
// all, so there is no meaningful value for a caller to invent — and "0s" would be
// rejected as finer than the storage bucket.
func (c *Client) GetUsageWindow(ctx context.Context, window string, resolution time.Duration, sessionID string, group usage.Group) (*usage.Snapshot, error) {
	return c.GetUsageWindowForAgent(ctx, window, resolution, sessionID, "", group)
}

// GetUsageWindowForAgent is GetUsageWindow narrowed to one agent's traffic by the server. A server
// that predates agent= ignores it; Snapshot.Agent is empty then, and the caller must narrow itself.
func (c *Client) GetUsageWindowForAgent(ctx context.Context, window string, resolution time.Duration, sessionID, agent string, group usage.Group) (*usage.Snapshot, error) {
	return c.GetUsageWindowScoped(ctx, window, resolution, sessionID, agent, "", group)
}

// GetUsageWindowScoped is GetUsageWindowForAgent narrowed also to one project by the server. A
// server that predates project= ignores it; Snapshot.Project is empty then, and the caller must
// narrow itself.
func (c *Client) GetUsageWindowScoped(ctx context.Context, window string, resolution time.Duration, sessionID, agent, project string, group usage.Group) (*usage.Snapshot, error) {
	q := url.Values{}
	if agent != "" {
		q.Set("agent", agent)
	}
	if project != "" {
		q.Set("project", project)
	}
	q.Set("window", window)
	if resolution > 0 {
		q.Set("resolution", resolution.String())
	}
	if sessionID != "" {
		q.Set("session", sessionID)
	}
	if group != "" && group != usage.GroupNone {
		q.Set("group", string(group))
	}
	var snap usage.Snapshot
	if err := c.getJSON(ctx, "/v1/usage?"+q.Encode(), &snap); err != nil {
		return nil, err
	}
	return &snap, nil
}
