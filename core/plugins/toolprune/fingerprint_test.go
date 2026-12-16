package toolprune

import (
	"strings"
	"testing"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/cortex/core/accounting/wire"
	"github.com/tidwall/gjson"
)

// Option B (accountant#200). The moved cache marker is a change of the mark only: the two hashes of the
// survivor are equal, and the op names the TTL the mark sets. A removal carries no hash.

func markedBody(ttl string) string {
	mark := `{"type":"ephemeral"}`
	if ttl != "" {
		mark = `{"type":"ephemeral","ttl":"` + ttl + `"}`
	}
	notebook := `{"name":"NotebookEdit","description":"` + strings.Repeat("edit a notebook ", 200) +
		`","input_schema":{"type":"object"},"cache_control":` + mark + `}`
	return `{"model":"claude-sonnet-4-5","max_tokens":10,"tools":[` +
		`{"name":"Read","description":"read a file","input_schema":{"type":"object"}},` +
		`{"name":"Bash","description":"run a command","input_schema":{"type":"object"}},` + notebook +
		`],"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`
}

func prunedOps(t *testing.T, body string, on bool) (moved, removed accountant.Operation, forwarded []byte) {
	t.Helper()
	was := accwire.FingerprintsOn()
	t.Cleanup(func() { accwire.SetFingerprints(was) })
	p := configured(t, "NotebookEdit") // Configure turns the switch on, unless CG_FINGERPRINTS=off
	accwire.SetFingerprints(on)
	pctx := inferenceCtx("/v1/messages", body, "Read", "Bash", "NotebookEdit")
	run(t, p, pctx)
	for _, op := range pctx.ReportedOps() {
		if strings.HasPrefix(op.ChangeID, "tool-prune:marker:") {
			moved = op
		} else {
			removed = op
		}
	}
	if moved.ChangeID == "" || removed.ChangeID == "" {
		t.Fatalf("want a marker move and a removal, got %+v", pctx.ReportedOps())
	}
	return moved, removed, pctx.Body
}

func TestPrune_MarkerMoveCarriesTheFingerprint(t *testing.T) {
	for _, tc := range []struct{ name, ttl, want string }{
		{"a mark with no ttl is 5m", "", "5m"},
		{"a 5m mark", "5m", "5m"},
		{"a 1h mark", "1h", "1h"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			moved, removed, fwd := prunedOps(t, markedBody(tc.ttl), true)
			if moved.SetsTTL != tc.want {
				t.Errorf("SetsTTL = %q, want %q", moved.SetsTTL, tc.want)
			}
			// The hash is the one the accounting host keeps for that survivor (PosHash.Item), over the forwarded
			// body parsed as the host parses it. The two bodies' items are the same bytes without their marks.
			b, _, err := wire.ParseCounted(wire.FormatAnthropic, fwd, nil)
			if err != nil {
				t.Fatal(err)
			}
			item := b.Pos[b.Start[0]+int(moved.At.Index)].Item
			if moved.At.Index != 1 || item == 0 || moved.BeforeHash != item || moved.AfterHash != item {
				t.Errorf("hashes = %x, %x; the forwarded item = %x at tools.%d", moved.BeforeHash, moved.AfterHash, item, moved.At.Index)
			}
			// A removal has no item after it: no hash and no TTL. The old size rule decides.
			if removed.BeforeHash != 0 || removed.AfterHash != 0 || removed.SetsTTL != "" || removed.SizeAfter.Bytes != 0 {
				t.Errorf("removal = %+v, want no fingerprint", removed)
			}
			if gjson.GetBytes(fwd, "tools.1.cache_control").Raw == "" {
				t.Errorf("the marker did not move: %s", fwd)
			}
		})
	}
}

// With the switch off, the op is what it was before Option B.
func TestPrune_MarkerMoveCarriesNothingWithFingerprintsOff(t *testing.T) {
	moved, _, _ := prunedOps(t, markedBody("1h"), false)
	if moved.SetsTTL != "" || moved.BeforeHash != 0 || moved.AfterHash != 0 {
		t.Errorf("moved = %+v, want no fingerprint", moved)
	}
}

// CG_FINGERPRINTS=off is read when the plugin is configured, as in the context-guru proxy.
func TestPrune_ConfigureReadsTheEnvironment(t *testing.T) {
	was := accwire.FingerprintsOn()
	t.Cleanup(func() { accwire.SetFingerprints(was) })
	t.Setenv("CG_FINGERPRINTS", "off")
	configured(t, "NotebookEdit")
	if accwire.FingerprintsOn() {
		t.Error("CG_FINGERPRINTS=off: fingerprints are still on")
	}
	t.Setenv("CG_FINGERPRINTS", "")
	configured(t, "NotebookEdit")
	if !accwire.FingerprintsOn() {
		t.Error("no CG_FINGERPRINTS: fingerprints are off, want on")
	}
}
