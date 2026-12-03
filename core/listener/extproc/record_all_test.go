package extproc

import (
	"context"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/listener/skiphost"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
)

// quietProbe reads the body and records nothing, as a parser does for a request it does not
// match: a tool's curl or git at an egress gateway.
type quietProbe struct{}

func (quietProbe) Name() string { return "quiet-probe" }
func (quietProbe) Capabilities() pipeline.PluginCapabilities {
	return pipeline.PluginCapabilities{ReadsBody: true}
}
func (quietProbe) OnRequest(context.Context, *pipeline.Context) pipeline.Action {
	return pipeline.Action{Type: pipeline.Continue}
}
func (quietProbe) OnResponse(context.Context, *pipeline.Context) pipeline.Action {
	return pipeline.Action{Type: pipeline.Continue}
}

func newQuietServer(t *testing.T, recordAll bool) (*Server, *session.Store) {
	t.Helper()
	p, err := pipeline.New([]pipeline.Plugin{quietProbe{}})
	if err != nil {
		t.Fatal(err)
	}
	store := session.New(5*time.Minute, 100, 100)
	t.Cleanup(store.Close)
	return &Server{OutboundPipeline: pipeline.NewHolder(p), InboundPipeline: pipeline.NewHolder(p), Sessions: store,
		SessionIDHeaders: []string{"x-gateway-session"}, OutboundOnly: true, RecordAll: recordAll}, store
}

func TestExtProc_RecordAll(t *testing.T) {
	for _, ph := range phases {
		t.Run(ph.name, func(t *testing.T) {
			// The listener reads no body of a GET, so the body phase is a POST, as git-upload-pack is.
			method := map[bool]string{false: "GET", true: "POST"}[ph.body]
			kv := []string{":method", method, ":path", "/zen", ":authority", "api.github.com", "x-gateway-session", "s1"}
			srv, store := newQuietServer(t, true)
			runExchange(srv, ph.body, kv...)
			req, resp := rows(store, "s1", pipeline.SessionRequest), rows(store, "s1", pipeline.SessionResponse)
			if len(req) != 1 || len(resp) != 1 {
				t.Fatalf("record_all: %d request and %d response rows, want 1 and 1", len(req), len(resp))
			}
			if req[0].Host != "api.github.com" || req[0].HTTPMethod != method || req[0].HTTPPath != "/zen" {
				t.Errorf("request row = host %q method %q path %q", req[0].Host, req[0].HTTPMethod, req[0].HTTPPath)
			}

			// The default keeps the old rule: a request that nothing marked leaves no row.
			srv, store = newQuietServer(t, false)
			runExchange(srv, ph.body, kv...)
			if v := store.View("s1"); v != nil && len(v.Events) != 0 {
				t.Errorf("default: %d rows, want none", len(v.Events))
			}
		})
	}
}

func TestExtProc_RecordAllKeepsSkipHosts(t *testing.T) {
	srv, store := newQuietServer(t, true)
	skip, err := skiphost.New([]string{"otel-collector.*"})
	if err != nil {
		t.Fatal(err)
	}
	srv.SkipHosts = skip
	runExchange(srv, false, ":method", "POST", ":path", "/v1/traces", ":authority", "otel-collector.obs", "x-gateway-session", "s1")
	if v := store.View("s1"); v != nil && len(v.Events) != 0 {
		t.Errorf("skip_hosts with record_all: %d rows, want none", len(v.Events))
	}
}
