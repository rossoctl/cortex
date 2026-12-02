package extproc

import (
	"net/http"
	"slices"
	"testing"

	"github.com/rossoctl/cortex/core/pipeline"
)

func TestExtProc_OutboundOnly(t *testing.T) {
	inboundKV := []string{"x-authbridge-direction", "inbound", ":method", "POST", ":path", "/", ":authority", "api.example.com"}
	dupKV := append([]string{"x-authbridge-direction", "outbound"}, inboundKV...)
	for _, ph := range phases {
		t.Run(ph.name, func(t *testing.T) {
			srv, out, in, _ := newPinServer(t, func(s *Server) { s.OutboundOnly = true })
			resp := runExchange(srv, ph.body, inboundKV...)
			if len(out.dirs) != 1 || out.dirs[0] != pipeline.Outbound || len(in.dirs) != 0 {
				t.Errorf("outbound-only: outbound ran %v, inbound ran %v; want the outbound pipeline once", out.dirs, in.dirs)
			}
			if !slices.Contains(removedNames(resp), "x-authbridge-direction") {
				t.Errorf("RemoveHeaders %v does not hold x-authbridge-direction", removedNames(resp))
			}
			if resp := runExchange(srv, false, dupKV...); resp.GetImmediateResponse() != nil {
				t.Error("outbound-only: duplicate x-authbridge-direction entries gave an immediate response")
			}

			srv, out, in, _ = newPinServer(t, nil)
			runExchange(srv, ph.body, inboundKV...)
			if len(in.dirs) != 1 || len(out.dirs) != 0 {
				t.Errorf("default: inbound ran %v, outbound ran %v; want the inbound pipeline once", in.dirs, out.dirs)
			}
			resp = runExchange(srv, false, dupKV...)
			if got := resp.GetImmediateResponse().GetStatus().GetCode(); int(got) != http.StatusBadRequest {
				t.Errorf("default: duplicate entries gave status %d, want 400", got)
			}
		})
	}
}
