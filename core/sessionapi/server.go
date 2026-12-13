// Package sessionapi exposes AuthBridge's in-memory session store over HTTP:
// JSON snapshots plus an SSE stream of live events. Intended for local
// operators debugging the plugin pipeline via kubectl port-forward and for
// the agentop TUI.
//
// Trust model: no authentication. Bind only on in-cluster addresses, never
// behind an ingress. The payload may contain user messages, LLM completions,
// and tool results verbatim.
package sessionapi

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rossoctl/cortex/core/contentexport"
	"github.com/rossoctl/cortex/core/cost/ledger"
	"github.com/rossoctl/cortex/core/cost/usage"
	"github.com/rossoctl/cortex/core/listener/httpx"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/redact"
	"github.com/rossoctl/cortex/core/session"
	"github.com/rossoctl/cortex/core/session/archive"
)

// defaultHeartbeatInterval is how often the SSE stream sends a keep-alive
// comment so clients can detect a dead connection. Tuneable for tests via
// WithHeartbeatInterval.
const defaultHeartbeatInterval = 30 * time.Second

// SchemaVersion is the "schemaVersion" of each JSON response that carries events:
// GET /v1/sessions/{id} and GET /v1/sessions/{id}/events/{seq}. Increase it when a
// field of the response or of an event changes its meaning or is removed. Do not
// increase it when a field is added. The SSE stream has no envelope, so its frames
// do not carry it.
const SchemaVersion = 1

// Server wraps an http.Server bound to a session store.
//
// inbound / outbound are holders (not raw pipelines) so a pipeline
// hot-swap under the running server is reflected in the next
// GET /v1/pipeline response without restarting.
type Server struct {
	server    *http.Server
	store     *session.Store
	inbound   *pipeline.Holder
	outbound  *pipeline.Holder
	heartbeat time.Duration
	// usage aggregates events into time buckets for /v1/usage. nil disables
	// the endpoint (returns 404) — see handleUsage for why that is a 404 and
	// not an empty snapshot.
	usage *usage.Aggregator
	// catalog returns the registered-plugin metadata for /v1/plugins.
	// nil disables the endpoint (returns 404). The binary wires this to
	// plugins.Catalog; tests inject a stub provider.
	catalog CatalogProvider
	// ledger serves the symbolic windows (window=today, window=7d) that outlive the
	// aggregator's 6-hour ring. nil is the EXPECTED state in Kubernetes, where
	// writing files in a pod is the wrong sink and a central collector is the right
	// one — handleUsage degrades to the ring's maximum rather than erroring, so an
	// agentop cost view shows what is available there instead of failing.
	ledger *ledger.Writer
	// exportIdentity is the content export's identity config. The zero value, every
	// deployment's, reads the user, the host and the lists from the environment; tests set it
	// so the export does not read the machine's own.
	exportIdentity contentexport.IdentityConfig
	// archive serves history the store no longer holds. nil — every deployment but a laptop
	// with the archive on — leaves every endpoint exactly as it was. See archive.go.
	archive *archive.Archive
	// timelines caches /v1/sessions/{id}/timeline per session; see timeline.go.
	timelines timelineCache
	// allowClear lets DELETE /v1/sessions clear; false refuses it. clearRefusals and
	// lastRefusalLog rate-limit the log of refusals. See clear.go.
	allowClear     bool
	clearRefusals  atomic.Uint64
	lastRefusalLog atomic.Int64
	// loopbackOnly wraps every route in httpx.LoopbackOnly. See WithLoopbackOnly.
	loopbackOnly bool
	// now resolves /v1/usage's symbolic windows (window=today, window=month). nil means
	// time.Now. It must read the same clock as the ledger and the aggregator behind it, or
	// "today" is cut at one instant and filled from another — which is why a caller pinning
	// one of them has to pin all three.
	now func() time.Time
	// ingestCfg is WithIngest's; ingest is the endpoint's state, nil unless ingestCfg has a
	// token. See ingest.go.
	ingestCfg Ingest
	ingest    *ingester
	// importCfg is WithImport's; importMu lets one POST /v1/import run at a time. See import.go.
	importCfg Import
	importMu  sync.Mutex
}

// CatalogEntry is the wire shape for one plugin in /v1/plugins. Mirrors
// pipelinePluginView's metadata fields so agentop can use the same
// rendering paths for the active pipeline and the catalog browser.
//
// Uses readsBody (the modern field name) instead of pipelinePluginView's
// legacy bodyAccess: this is a new wire shape introduced in the same PR
// that documents bodyAccess as deprecated, so there's no compat cost to
// emit the right name from day one.
type CatalogEntry struct {
	Name        string   `json:"name"`
	Direction   string   `json:"direction,omitempty"`
	ReadsBody   bool     `json:"readsBody,omitempty"`
	Requires    []string `json:"requires,omitempty"`
	RequiresAny []string `json:"requiresAny,omitempty"`
	// RequiresLater is the mirror of Requires for the response pass, which
	// walks the chain in reverse: the named plugin must sit at a HIGHER
	// position. Carried on the wire so agentop's pre-apply check and DEPS
	// indicator can enforce the same rule the framework does.
	RequiresLater []string           `json:"requiresLater,omitempty"`
	Description   string             `json:"description,omitempty"`
	Fields        []FieldSchemaEntry `json:"fields,omitempty"`
}

// FieldSchemaEntry is the wire shape for one config field's schema
// metadata. Mirrors pipeline.FieldSchema; lives in the sessionapi
// package so consumers (agentop apiclient, future rossoctl-UI clients)
// don't have to import core/pipeline transitively.
type FieldSchemaEntry struct {
	Name        string             `json:"name"`
	Type        string             `json:"type"`
	Required    bool               `json:"required,omitempty"`
	Description string             `json:"description,omitempty"`
	Default     string             `json:"default,omitempty"`
	Enum        []string           `json:"enum,omitempty"`
	Fields      []FieldSchemaEntry `json:"fields,omitempty"`
}

// CatalogProvider is the function the binary supplies to expose
// registered-plugin metadata to /v1/plugins. Decoupled so the
// sessionapi package doesn't import core/plugins.
type CatalogProvider func() []CatalogEntry

// Option configures a Server at construction time.
type Option func(*Server)

// WithHeartbeatInterval overrides the SSE heartbeat cadence. Primarily for
// tests — production deployments should use the default.
func WithHeartbeatInterval(d time.Duration) Option {
	return func(s *Server) { s.heartbeat = d }
}

// WithPipelines attaches the inbound and outbound pipeline holders so
// the server can expose their current composition at GET /v1/pipeline.
// Either may be nil when a mode doesn't configure that direction.
func WithPipelines(inbound, outbound *pipeline.Holder) Option {
	return func(s *Server) {
		s.inbound = inbound
		s.outbound = outbound
	}
}

// WithUsage attaches a usage aggregator so the server exposes GET /v1/usage.
// Without it that endpoint 404s.
func WithUsage(a *usage.Aggregator) Option {
	return func(s *Server) { s.usage = a }
}

// WithCostLedger attaches the durable cost ledger so the server can serve
// window=today and window=7d, which reach further back than the aggregator's
// in-memory ring.
//
// Without it those windows still answer, from the ring's maximum window, and the
// response reports the window it actually served. That is deliberate: the ledger is
// on for a local install and off in Kubernetes, so a client must never depend on it
// being present, and a 400 there would break the cost view for the deployment shape
// that has no ledger by design.
func WithCostLedger(l *ledger.Writer) Option {
	return func(s *Server) { s.ledger = l }
}

// WithExportListDir reads the content export's lists (redact-names.txt, redact-hosts.txt,
// redact-terms.txt, the markers and clients lists) from dir instead of ~/.cortex. A portable
// proxy passes its own directory, so it reads nothing under an install's ~/.cortex (#2474).
// "" keeps the default.
func WithExportListDir(dir string) Option {
	return func(s *Server) { s.exportIdentity.ListDir = dir }
}

// WithArchive lets the session API serve history from the session archive: pages read on past
// the store's resident events, a single event can be found on disk, and ?archived=true lists
// sessions the store no longer holds. nil is today's behaviour exactly.
func WithArchive(a *archive.Archive) Option {
	return func(s *Server) { s.archive = a }
}

// WithClock replaces the clock /v1/usage resolves its symbolic windows against. No
// production caller: it exists for the README demo, which pins the ledger, the aggregator
// and this server to one shifted clock so its spend figures do not depend on what day the
// generator runs. Without it, a fixture turn placed yesterday fell out of THIS MONTH on the
// 1st of every month and the committed asset read as stale.
func WithClock(fn func() time.Time) Option {
	return func(s *Server) { s.now = fn }
}

// clock is the instant symbolic windows are resolved at. See Server.now.
func (s *Server) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// WithCatalog attaches a CatalogProvider so the server exposes the
// registered-plugin catalog at GET /v1/plugins. Without this option the
// endpoint returns 404 — useful in tests, harmless in production
// because plugins.Catalog is always available to the binary.
func WithCatalog(c CatalogProvider) Option {
	return func(s *Server) { s.catalog = c }
}

// WithLoopbackOnly answers 403 on every route to a non-loopback Host or a request
// carrying Origin (httpx.LoopbackOnly), so a page doing DNS rebinding cannot read
// sessions, which hold raw prompts and completions. The binary passes
// listener.bind_loopback_only, as for WithClearAllowed.
func WithLoopbackOnly(enabled bool) Option {
	return func(s *Server) { s.loopbackOnly = enabled }
}

// New constructs an HTTP server serving the session API at addr. store must
// be non-nil; callers should only instantiate when session tracking is on.
func New(addr string, store *session.Store, opts ...Option) *Server {
	s := &Server{
		store:     store,
		heartbeat: defaultHeartbeatInterval,
	}
	for _, opt := range opts {
		opt(s)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/sessions", s.handleList)
	mux.HandleFunc("DELETE /v1/sessions", s.handleClear)
	mux.HandleFunc("GET /v1/sessions/{id}", s.handleGet)
	mux.HandleFunc("DELETE /v1/sessions/{id}", s.handleDelete)
	mux.HandleFunc("GET /v1/sessions/{id}/events/{seq}", s.handleGetEvent)
	mux.HandleFunc("GET /v1/sessions/{id}/timeline", s.handleTimeline)
	mux.HandleFunc("GET /v1/sessions/{id}/search", s.handleSearch)
	mux.HandleFunc("GET /v1/events", s.handleStream)
	mux.HandleFunc("GET /v1/export", s.handleExport)
	// Content leaves only to this machine, whatever the bind (#1925 C3).
	mux.Handle("GET /v1/content-export", contentExportLocal(http.HandlerFunc(s.handleContentExport)))
	// The export's labels, read from the content: this machine only, like the export.
	mux.Handle("GET /v1/content-labels", contentExportLocal(http.HandlerFunc(s.handleContentLabels)))
	mux.HandleFunc("GET /v1/pipeline", s.handlePipeline)
	mux.HandleFunc("GET /v1/plugins", s.handlePluginCatalog)
	mux.HandleFunc("GET /v1/usage", s.handleUsage)
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /{$}", s.handleIndex)
	if s.archive != nil && s.loopbackOnly && len(s.importCfg.Sources) > 0 {
		mux.HandleFunc("POST /v1/import", s.handleImport)
	}
	if s.ingestCfg.Token != "" {
		s.ingest = newIngester(s.ingestCfg)
		store.AddRecorder(s.ingest.marks)
		// Loopback-only even when WithLoopbackOnly is off: only the local gateway may write rows.
		mux.Handle("POST /v1/ingest", httpx.LoopbackOnly(http.HandlerFunc(s.handleIngest)))
		mux.Handle("GET /v1/ingest/stats", httpx.LoopbackOnly(http.HandlerFunc(s.handleIngestStats)))
	}

	var handler http.Handler = mux
	if s.loopbackOnly {
		handler = httpx.LoopbackOnly(mux)
	}
	s.server = &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	if s.ingest != nil {
		s.server.RegisterOnShutdown(s.ingest.endStreams)
	}
	return s
}

// Server returns the underlying *http.Server so callers can register it for
// graceful shutdown alongside the binary's other HTTP listeners.
func (s *Server) Server() *http.Server { return s.server }

// ListenAndServe blocks until the server returns. Returns http.ErrServerClosed
// on graceful shutdown.
func (s *Server) ListenAndServe() error { return s.server.ListenAndServe() }

// Shutdown gracefully stops the server.
func (s *Server) Shutdown(ctx context.Context) error { return s.server.Shutdown(ctx) }

// --- handlers -------------------------------------------------------------

// indexBody is the plain-text index served at /. Kept as a const rather than
// built per request: it is the same bytes every time, and a static string cannot
// drift from itself under concurrent reads.
//
// Plain text, not HTML: the reader is someone who just ran curl against a port
// they are not sure about, and one line per endpoint answers that. Anything
// richer would need styling nobody asked for, and this listener has no other
// HTML to be consistent with.
const indexBody = `Cortex / AuthBridge Session API

  GET /v1/sessions        list sessions (?archived=true adds those only on disk)
  DELETE /v1/sessions     clear every session, memory and disk (laptop only)
  GET /v1/sessions/{id}   recent events (?limit, ?before=<seq>, ?view=summary)
  GET /v1/sessions/{id}/events/{seq}  one event in full (?raw=1: exact bytes)
  GET /v1/sessions/{id}/timeline      agents, tools and hosts as spans
  GET /v1/sessions/{id}/search?q=     seqs of the events whose bodies hold q
  DELETE /v1/sessions/{id}            erase one session, memory and disk
  GET /v1/events          SSE stream of new events (?session=<id> to filter)
  GET /v1/export          archive as content-free NDJSON (?session=, ?since=)
  GET /v1/pipeline        active plugin pipeline
  GET /v1/plugins         catalog of registered plugins
  GET /v1/usage           time-bucketed usage aggregates
  POST /v1/import         import agent transcripts from disk (laptop only)
  GET /healthz            liveness probe

Unauthenticated: payloads may contain request and response bodies.
`

// handleIndex answers GET / with a one-line-per-endpoint index.
//
// It exists because a 404 on / gives no way to tell "wrong port" from "right port,
// no route" — and the port is often assigned dynamically, so an operator running
// curl against it has nothing to confirm they found the session API at all.
//
// Registered as "/{$}" so it matches ONLY the root. Go's "/" pattern is a
// catch-all, which would turn every genuine 404 into this page and hide typos
// like /v1/session.
func (s *Server) handleIndex(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte(indexBody))
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok\n"))
}

// pipelinePluginView is the wire shape for one plugin in /v1/pipeline.
//
// Capability fields (Requires/RequiresAny/Description) are static
// type-level metadata: same for every instance produced by a given
// factory. agentop uses them to render the plugin-detail pane and to
// compute the "deps satisfied" indicator on the Pipeline pane without
// needing a separate /v1/plugins call.
type pipelinePluginView struct {
	Name          string          `json:"name"`
	Direction     string          `json:"direction"`
	Position      int             `json:"position"` // 1-based order within its direction
	ReadsBody     bool            `json:"readsBody"`
	Requires      []string        `json:"requires,omitempty"`
	RequiresAny   []string        `json:"requiresAny,omitempty"`
	RequiresLater []string        `json:"requiresLater,omitempty"`
	Description   string          `json:"description,omitempty"`
	Config        json.RawMessage `json:"config,omitempty"`
	// OnError is the plugin's on_error policy, present only when it is not the default
	// (enforce), so in practice only "observe": an off plugin is not built into the
	// pipeline, and is not listed here at all. A reader needs it because a plugin under
	// observe runs and records, but its rejections, body writes and redirects are
	// dropped — header writes still apply — so in those respects its config, read alone,
	// describes what it would do, not what it does.
	OnError pipeline.ErrorPolicy `json:"onError,omitempty"`
	// Metrics is populated for plugins implementing pipeline.MetricsProvider.
	// Omitted entirely when a plugin reports none, so agentop can distinguish
	// "no such channel" from "channel with nothing in it".
	Metrics []pipeline.Metric `json:"metrics,omitempty"`
}

// handlePipeline returns the composition of the inbound and outbound
// pipelines. Empty arrays when a pipeline is unconfigured (mode-dependent).
func (s *Server) handlePipeline(w http.ResponseWriter, _ *http.Request) {
	body := struct {
		Inbound  []pipelinePluginView `json:"inbound"`
		Outbound []pipelinePluginView `json:"outbound"`
	}{
		Inbound:  describePipeline(s.inbound, "inbound"),
		Outbound: describePipeline(s.outbound, "outbound"),
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(body); err != nil {
		slog.Debug("sessionapi: pipeline encode failed", "error", err)
	}
}

// handlePluginCatalog returns every registered plugin's metadata —
// not just the ones in the active pipeline. agentop renders this in
// the catalog browser pane so operators can see what's available
// before adding one to the pipeline.
//
// Auth: none, consistent with the rest of /v1/* (the package-level
// trust model gates this server to in-cluster networking only). The
// catalog reveals plugin metadata — names, dependency declarations,
// descriptions — never user content or secrets, so this is fine for
// the current posture. Revisit if sessionapi ever gates auth.
func (s *Server) handlePluginCatalog(w http.ResponseWriter, _ *http.Request) {
	if s.catalog == nil {
		http.NotFound(w, nil)
		return
	}
	body := struct {
		Plugins []CatalogEntry `json:"plugins"`
	}{Plugins: s.catalog()}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(body); err != nil {
		slog.Debug("sessionapi: catalog encode failed", "error", err)
	}
}

// describePipeline turns a *pipeline.Holder into its wire form, or an
// empty slice when nil. Loads through the Holder so a hot-swap that
// landed between requests is reflected immediately.
func describePipeline(h *pipeline.Holder, direction string) []pipelinePluginView {
	if h == nil {
		return []pipelinePluginView{}
	}
	// One Load for both the plugins and their policies: two calls through the Holder could
	// straddle a reload and pair a plugin with the other pipeline's policy.
	p := h.Load()
	plugins := p.Plugins()
	out := make([]pipelinePluginView, len(plugins))
	for i, pl := range plugins {
		caps := pl.Capabilities().Normalize()
		view := pipelinePluginView{
			Name:          pl.Name(),
			Direction:     direction,
			Position:      i + 1,
			ReadsBody:     caps.ReadsResponseBody,
			Requires:      caps.Requires,
			RequiresAny:   caps.RequiresAny,
			RequiresLater: caps.RequiresLater,
			Description:   caps.Description,
		}
		if policy := p.PolicyAt(i); policy != pipeline.ErrorPolicyEnforce {
			view.OnError = policy
		}
		if rc, ok := pl.(pipeline.RawConfigProvider); ok {
			view.Config = redact.JSON(rc.RawConfig())
		}
		if mp, ok := pl.(pipeline.MetricsProvider); ok {
			// Bounded, not redacted: Metric.Name and Metric.Note are free-text
			// and plugin-controlled, and this endpoint has no authentication. A
			// key-based redactor cannot help with a value, so the framework caps
			// the length and MetricsProvider carries the contract.
			view.Metrics = boundMetrics(mp.Metrics())
		}
		out[i] = view
	}
	return out
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	sessions, usage := s.store.ListSessions(), (*pipeline.ArchiveUsage)(nil)
	if s.archive != nil && r.URL.Query().Get("archived") == "true" {
		sessions, usage = s.withArchivedRows(sessions)
		// After the archive's rows are in: a bucket only the archive holds links to a resident
		// session, and the other way round.
		sessions = session.Link(sessions)
	} else if s.archive != nil {
		sessions = s.linkResident(sessions)
	} else {
		sessions = session.Link(sessions)
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(struct {
		Sessions []session.SessionSummary `json:"sessions"`
		Archive  *pipeline.ArchiveUsage   `json:"archive,omitempty"`
	}{Sessions: sessions, Archive: usage}); err != nil {
		slog.Debug("sessionapi: list encode failed", "error", err)
	}
}

// Snapshot response bounds.
//
// The store keeps every event a session produces (session.max_events is unset by
// default), so "the whole session" is not a bounded quantity: one real session reached
// 5078 events, 1.1GB of JSON, 17s to write on loopback — against a client with a 10s
// timeout, which is 17s of encoding for a response nobody received and an empty
// timeline for the operator.
//
// So the response is a tail, and ?limit says how long a one. The default matches the
// max_events cap this store used to carry, so any session that was servable before is
// servable unchanged. Over-large limits clamp rather than 400, because a curl user asking
// for more than we will give should get the most we will give.
//
// What the maximum bounds is one RESPONSE, and that is all it has ever bounded. It used to
// be described as stopping an unauthenticated endpoint from being asked for a gigabyte,
// which now overstates it: ?before= lets a caller walk the whole retained history in
// max-sized pages. Per-request cost stays bounded — which is the part that protects the
// proxy's heap and the client's timeout — but total reachable data is the retained store,
// not this number. That is a change in what one unauthenticated caller can pull, though not
// in the trust model: this endpoint has never been authenticated, the SSE stream already
// hands over every event as it happens, and the payloads are raw prompts either way. Bind
// it on loopback or an in-cluster address, as the session API docs say.
const (
	defaultEventLimit = 500
	maxEventLimit     = 2000
)

// eventLimit reads ?limit, clamped to [1, maxEventLimit]. Anything unparseable falls
// back to the default rather than erroring: this endpoint is a debugging surface, and
// refusing to answer "limit=abc" helps nobody who typed it.
func eventLimit(r *http.Request) int {
	raw := strings.TrimSpace(r.URL.Query().Get("limit"))
	if raw == "" {
		return defaultEventLimit
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return defaultEventLimit
	}
	if n > maxEventLimit {
		return maxEventLimit
	}
	return n
}

// eventBefore reads ?before, the Seq to page backward from. Zero (absent, unparseable,
// or negative) means "from the newest", which makes a client's first request and its
// later pages the same call. Unparseable falls back rather than erroring for the same
// reason eventLimit does.
func eventBefore(r *http.Request) uint64 {
	raw := strings.TrimSpace(r.URL.Query().Get("before"))
	if raw == "" {
		return 0
	}
	n, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

func (s *Server) handleGet(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// ViewPage with before == 0 is ViewTail, so one call covers both the plain tail
	// request and a paging one — see Store.ViewPage.
	before, limit := eventBefore(r), eventLimit(r)
	view := s.store.ViewPage(id, before, limit)
	if s.archive != nil {
		view = s.withArchivedEvents(id, before, limit, view)
	}
	if view == nil {
		http.NotFound(w, r)
		return
	}
	project := eventProjection(r)
	if project != nil {
		// Echo what was applied, so a client that asked cannot be left guessing —
		// see SessionView.View. Safe to set: ViewPage returns a freshly built view.
		view.View = summaryView
	}
	view.SchemaVersion = SchemaVersion
	w.Header().Set("Content-Type", "application/json")
	// Streamed per event rather than Encoded whole: see writeSessionView for the heap
	// this one response used to cost.
	if err := writeSessionViewProjected(w, view, project); err != nil {
		slog.Debug("sessionapi: get encode failed", "error", err, "sessionID", id)
	}
}

// summaryView is the only recognised value of the `view` query parameter.
const summaryView = "summary"

// eventProjection returns the per-event transform the request asked for, or nil
// for the full events.
//
// Exact match, and anything else — absent, empty, misspelled, differently cased —
// means full. This is the version-skew direction that matters: agentop and the proxy
// install separately, so a NEW agentop asking an OLD proxy for `view=summary` gets
// full events from a server that never heard of the parameter. Making an
// unrecognised value fall back the same way means the two skew directions behave
// identically, and neither returns a silently emptied timeline.
func eventProjection(r *http.Request) func(*pipeline.SessionEvent) *pipeline.SessionEvent {
	if r.URL.Query().Get("view") == summaryView {
		return summarizeEvent
	}
	return nil
}

// handleGetEvent serves one event in full, by sequence number.
//
// The other half of `view=summary`: once the timeline stops carrying message
// bodies, the detail pane needs a way to get them for the row under the cursor.
//
// Served from ViewPage rather than a new store method — `before = seq+1, limit 1`
// is the newest event below seq+1, which is seq itself when it is still held. The
// returned Seq is then CHECKED, because that query answers with a neighbour when
// seq has been evicted, and a detail pane confidently showing the wrong event is
// worse than one reporting the event is gone.
func (s *Server) handleGetEvent(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	seq, err := strconv.ParseUint(r.PathValue("seq"), 10, 64)
	if err != nil || seq == 0 {
		// Seq numbering starts at 1, so 0 is never a real event and an
		// unparseable value is not either. Both are "no such event".
		http.NotFound(w, r)
		return
	}
	var event *pipeline.SessionEvent
	if view := s.store.ViewPage(id, seq+1, 1); view != nil && len(view.Events) == 1 && view.Events[0].Seq == seq {
		event = &view.Events[0]
	} else if s.archive != nil {
		// Not resident: the archive may still hold it. Event answers only for that exact seq,
		// so the rule above — never a neighbour in its place — holds on disk too.
		if e, ok, err := s.archive.Event(id, seq); err == nil && ok {
			event = e
		} else if err != nil {
			slog.Debug("sessionapi: archive event read failed", "error", err, "sessionID", id, "seq", seq)
		}
	}
	if event == nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	out := eventResponse{SessionEvent: event}
	if r.URL.Query().Get("raw") == "1" && s.archive != nil {
		// The exact capture is on disk only: the store never holds raw bodies, so even a resident
		// event's comes from the archive. An event with none — not captured, written before
		// capture, or not flushed yet — is served without it.
		if c, ok, err := s.archive.Capture(id, seq); ok {
			out.Raw = rawOf(c)
		} else if err != nil {
			slog.Debug("sessionapi: archive capture read failed", "error", err, "sessionID", id, "seq", seq)
		}
	}
	if err := json.NewEncoder(w).Encode(out); err != nil {
		slog.Debug("sessionapi: event encode failed", "error", err, "sessionID", id, "seq", seq)
	}
}

// handleStream delivers new session events as an SSE stream. Supports
// ?session=<id> to filter to one session. A heartbeat comment is emitted
// at the configured interval so clients can detect dead connections.
//
// Lifecycle: subscribes to the store, flushes each event to the client, and
// exits when the client disconnects (via r.Context().Done()). The subscriber
// is always cancelled on exit to free the buffered channel.
func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	filter := strings.TrimSpace(r.URL.Query().Get("session"))

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no") // disable proxy buffering if any

	// Subscribe BEFORE the ": ok" comment so any Append that happens between
	// the client reading ": ok" and returning to scan the stream is captured.
	// Flushing first and subscribing after opened a race where tests (and
	// real clients that react quickly on ": ok") could Append events before
	// the subscriber was registered, losing them.
	sub, cancel := s.store.Subscribe()
	defer cancel()

	// Initial comment lets the client know the stream is live before any events.
	fmt.Fprint(w, ": ok\n\n")
	flusher.Flush()

	heartbeat := time.NewTicker(s.heartbeat)
	defer heartbeat.Stop()

	var id uint64
	var lastDrops uint64

	for {
		select {
		case <-r.Context().Done():
			return

		case event, ok := <-sub.Events():
			if !ok {
				// Store closed or subscription cancelled externally.
				return
			}
			if filter != "" && event.SessionID != filter {
				continue
			}

			payload, err := json.Marshal(event)
			if err != nil {
				slog.Debug("sessionapi: marshal event failed", "error", err)
				continue
			}
			id++
			fmt.Fprintf(w, "event: session-event\nid: %d\ndata: %s\n\n", id, payload)
			flusher.Flush()

		case <-heartbeat.C:
			// Surface accumulated drops so the operator can notice a slow client.
			if drops := sub.Drops(); drops > lastDrops {
				slog.Warn("sessionapi: sse consumer lagged",
					"drops", drops, "newDrops", drops-lastDrops)
				lastDrops = drops
			}
			fmt.Fprint(w, ": heartbeat\n\n")
			flusher.Flush()
		}
	}
}

// boundMetrics caps each metric's free-text fields.
//
// redact.JSON is not the right tool here: it filters by KEY name (api_key,
// token, …), and the exposure on this channel is a VALUE — a plugin putting
// request-derived text into Metric.Name or Metric.Note. Running metrics through
// a key-based filter would be a no-op that looked like a control.
//
// What the framework can enforce is a bound, so a plugin cannot stream content
// through a field meant for short labels. The rest is a producer contract, stated
// on pipeline.MetricsProvider: these fields carry labels and caveats, never
// request or response content. The session API has no authentication.
func boundMetrics(in []pipeline.Metric) []pipeline.Metric {
	const maxLabel = 120
	if len(in) == 0 {
		return nil
	}
	out := make([]pipeline.Metric, len(in))
	for i, m := range in {
		if len(m.Name) > maxLabel {
			m.Name = m.Name[:maxLabel]
		}
		if len(m.Note) > maxLabel {
			m.Note = m.Note[:maxLabel]
		}
		out[i] = m
	}
	return out
}
