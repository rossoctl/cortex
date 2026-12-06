package vmcontrol

import (
	"io"
	"net/http"
	"testing"

	"github.com/rossoctl/cortex/core/listener/egressallow"
	"github.com/rossoctl/cortex/core/listener/forwardproxy"
)

// A guest request to a host off the forward proxy's egress allow list gets moca's exact
// refusal through the VM's binding, and none of Cortex's own egress header.
func TestEgressAllowRefusalIsMocaShaped(t *testing.T) {
	allow, err := egressallow.New([]string{"on.test:443"})
	if err != nil {
		t.Fatal(err)
	}
	reg, _ := newCappedStack(t, Limits{}, func(fp *forwardproxy.Server) { fp.EgressAllow = allow })
	vm := registerTCPVM(t, reg, "vm-a", "sid-a")

	resp := guestGet(t, guest(t, vm), "http://off.test:443/x", nil)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden ||
		resp.Header.Get("X-Moca-Egress-Error") != "destination_denied" ||
		resp.Header.Get("Content-Type") != "text/plain" ||
		string(body) != "destination_denied: off.test\n" {
		t.Errorf("refusal = %d %v %q, want moca's 403 destination_denied naming off.test", resp.StatusCode, resp.Header, body)
	}
	if got := resp.Header.Values("X-Cortex-Egress-Error"); len(got) != 0 {
		t.Errorf("X-Cortex-Egress-Error = %q, want none on a VM connection", got)
	}
}
