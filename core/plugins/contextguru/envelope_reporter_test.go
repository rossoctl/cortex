package contextguru

import (
	"strings"
	"testing"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/cortex/core/pipeline"
)

// headTTLIDs returns the ChangeID of each head-TTL relabel in ops, by section.
func headTTLIDs(ops []accountant.Operation) map[accountant.Section][]string {
	out := map[accountant.Section][]string{}
	for _, o := range ops {
		if strings.HasPrefix(o.ChangeID, "headttl:") {
			out[o.At.Section] = append(out[o.At.Section], o.ChangeID)
		}
	}
	return out
}

// A thread where one request has tool deferral and the next has none must report the same relabel
// with the same ChangeID. The accountant replaces an active operation only on an exact ChangeID
// match: two forms would stay active together, count the bytes twice and fail the sum check
// (rossoctl/context-guru#1862).
func TestEnvelopeOps_OneReporterWithAndWithoutDeferral(t *testing.T) {
	system := `[{"type":"text","text":"be brief","cache_control":{"type":"ephemeral"}}]`
	system1h := `[{"type":"text","text":"be brief","cache_control":{"type":"ephemeral","ttl":"1h"}}]`
	client := body(smallTool, system)
	forwarded := body(smallTool, system1h)

	// Without deferral: the plugin's own report (reportResult, pre nil).
	plain := &pipeline.Context{Body: client}
	_, changed, plainOps := reportResult(plain, apply.Result{Body: forwarded, Changed: true}, nil)
	if !changed {
		t.Fatal("reportResult: not changed")
	}
	// With deferral: the report deferOps builds, on a body deferral read.
	deferred := &pipeline.Context{Body: client}
	deferredOps := deferOps(deferred, client, forwarded, forwarded)

	want := headTTLIDs(plainOps)
	got := headTTLIDs(deferredOps)
	if len(want[accountant.SectionSystem]) == 0 {
		t.Fatalf("no system relabel without deferral: %+v", plainOps)
	}
	if strings.Join(got[accountant.SectionSystem], ",") != strings.Join(want[accountant.SectionSystem], ",") {
		t.Errorf("system relabel ChangeID differs: with deferral %v, without %v", got, want)
	}
}
