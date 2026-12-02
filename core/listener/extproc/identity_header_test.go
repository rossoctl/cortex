package extproc

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/rossoctl/cortex/core/listener/skiphost"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
)

func TestExtProc_IdentityHeader(t *testing.T) {
	withHeader := func(s *Server) { s.IdentityHeader = "x-requester" }
	for _, ph := range phases {
		t.Run(ph.name, func(t *testing.T) {
			srv, out, _, store := newPinServer(t, withHeader)
			resp := runExchange(srv, ph.body, outboundKV("x-requester", "member")...)
			if out.idents[0] == nil || out.idents[0].Subject() != "member" {
				t.Fatalf("pctx.Identity %v, want subject member", out.idents[0])
			}
			if !slices.Contains(removedNames(resp), "x-requester") {
				t.Errorf("RemoveHeaders %v does not hold x-requester", removedNames(resp))
			}
			row := rows(store, session.DefaultSessionID, pipeline.SessionRequest)
			if len(row) != 1 || row[0].Identity == nil || row[0].Identity.Subject != "member" {
				t.Errorf("recorded row identity %+v, want subject member", row)
			}

			for name, kv := range map[string][]string{
				"missing":   outboundKV(),
				"too long":  outboundKV("x-requester", strings.Repeat("a", 129)),
				"bad shape": outboundKV("x-requester", "mem ber"),
			} {
				srv, out, _, _ := newPinServer(t, withHeader)
				runExchange(srv, ph.body, kv...)
				if out.idents[0] != nil {
					t.Errorf("%s: pctx.Identity %v, want nil", name, out.idents[0])
				}
			}

			srv, out, _, _ = newPinServer(t, nil)
			resp = runExchange(srv, ph.body, outboundKV("x-requester", "member")...)
			if out.idents[0] != nil || slices.Contains(removedNames(resp), "x-requester") {
				t.Errorf("unset IdentityHeader: identity %v, RemoveHeaders %v; want nil and no removal", out.idents[0], removedNames(resp))
			}

			srv, _, in, _ := newPinServer(t, withHeader)
			runExchange(srv, ph.body, "x-authbridge-direction", "inbound", ":method", "POST", ":path", "/", "x-requester", "member")
			if len(in.idents) != 1 || in.idents[0] != nil {
				t.Errorf("inbound request: identity %v, want nil (the header is outbound only)", in.idents)
			}
		})
	}
}

// Review Focus 1: a client sends a stamp and the identity header itself. The
// session follows the claim, Identity follows only the configured header, and
// neither header is forwarded: also not to a skip_hosts host.
func TestExtProc_IdentityAndStampHeadersNeverGoUpstream(t *testing.T) {
	skip, err := skiphost.New([]string{"otel.local"})
	if err != nil {
		t.Fatal(err)
	}
	cfg := func(s *Server) {
		s.SessionIDHeaders = []string{"x-cortex-session"}
		s.IdentityHeader = "x-requester"
		s.SkipHosts = skip
	}
	want := []string{"x-cortex-session", "x-requester"}
	for _, ph := range phases {
		t.Run(ph.name, func(t *testing.T) {
			srv, out, _, store := newPinServer(t, cfg)
			resp := runExchange(srv, ph.body, outboundKV("x-cortex-session", "claimed", "x-requester", "member")...)
			if n := len(rows(store, "claimed", pipeline.SessionRequest)); n != 1 {
				t.Errorf("claimed session holds %d request rows, want 1", n)
			}
			if out.idents[0] == nil || out.idents[0].Subject() != "member" {
				t.Errorf("pctx.Identity %v, want subject member", out.idents[0])
			}
			for _, h := range want {
				if !slices.Contains(removedNames(resp), h) {
					t.Errorf("RemoveHeaders %v does not hold %s", removedNames(resp), h)
				}
				if slices.Contains(setKeys(resp), h) {
					t.Errorf("SetHeaders holds %s", h)
				}
			}

			srv, out, _, _ = newPinServer(t, cfg)
			resp = runExchange(srv, ph.body, "x-authbridge-direction", "outbound", ":method", "POST", ":path", "/",
				":authority", "otel.local", "x-cortex-session", "claimed", "x-requester", "member")
			if len(out.dirs) != 0 {
				t.Fatal("the pipeline ran for a skip_hosts host")
			}
			for _, h := range want {
				if !slices.Contains(removedNames(resp), h) {
					t.Errorf("skip_hosts: RemoveHeaders %v does not hold %s", removedNames(resp), h)
				}
			}
		})
	}
}

// A plugin that writes a removed header back does not get it forwarded.
func TestExtProc_RemovedHeaderWrittenBackIsNotSet(t *testing.T) {
	srv, _, _, _ := newPinServer(t, func(s *Server) { s.IdentityHeader = "x-requester" })
	w := &writeBack{}
	p, err := pipeline.New([]pipeline.Plugin{w})
	if err != nil {
		t.Fatal(err)
	}
	srv.OutboundPipeline = pipeline.NewHolder(p)
	resp := runExchange(srv, false, outboundKV("x-requester", "member")...)
	if slices.Contains(setKeys(resp), "x-requester") || !slices.Contains(removedNames(resp), "x-requester") {
		t.Errorf("set %v, removed %v; want x-requester removed only", setKeys(resp), removedNames(resp))
	}
}

type writeBack struct{ pinProbe }

func (w *writeBack) OnRequest(_ context.Context, pctx *pipeline.Context) pipeline.Action {
	pctx.Headers.Set("X-Requester", "admin")
	return pipeline.Action{Type: pipeline.Continue}
}
