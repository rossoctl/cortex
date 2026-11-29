package accounting

import (
	"testing"
	"time"

	"github.com/rossoctl/accountant"
)

// TestWithhold_DenseRemovalIsNotWithheld reproduces the mechanism behind rossoctl/cortex#2159
// directly against accountant.Withhold (it does not drive the body through Host; see
// TestHost_SavingsOneOperatorIsBooked for the harness that does, and
// TestSink_ObserveGivesTheLibrarysOwnSizeGate for the metrics-sink side). The old call
// accountant.Withhold(p.result, before), where before scaled the whole client body by one
// uniform bytes-per-token ratio taken from the forwarded body, could fail an honest request as
// implausible_size when a removed chunk is denser than that average (hex, code): the operator's
// real, measured Saved (Size.Tokens) then looks bigger than the byte-uniform before. Cortex now
// calls accountant.Withhold(p.result) with no size, so the gate compares ratio-consistent
// measures and does not trip on density alone (accountant design §6.7, accountant#126).
func TestWithhold_DenseRemovalIsNotWithheld(t *testing.T) {
	// client body: a 10,000-byte hex/code blob (message 0) plus a 237-byte English remainder
	// (message 1). The operator prunes the blob entirely and forwards only the remainder.
	hexBlob := make([]byte, 10000)
	for i := range hexBlob {
		hexBlob[i] = "0123456789abcdef"[i%16]
	}
	remainder := []byte("the task is done, no further action is needed from the model here. " +
		"this plain english sentence pads the remainder out so its own token density is a " +
		"realistic four bytes per token, unlike the hex blob above it.")

	client := accountant.NewBody(nil, nil, [][]byte{hexBlob, remainder})
	forwarded := accountant.NewBody(nil, nil, [][]byte{remainder})

	ts := accountant.NewTrackers()
	at := accountant.Position{Section: accountant.SectionMessages, Index: 0}
	facts := accountant.EntryFacts{TTL: 5 * time.Minute, Lifetime: accountant.LifetimeExact}

	r := ts.BeginRequest(accountant.RequestMeta{RequestID: "r1", Session: "s1", At: time.Now()}, client, nil)
	r.Add(accountant.Operation{
		ID: "op1", Kind: accountant.KindRewrite, Operator: "hex-prune", ChangeID: "hex-prune:1", At: at,
		// The operator ran a real tokenizer on the removed span: 10,000 hex bytes are about
		// 8,333 tokens (1.2 bytes/token), far denser than the remainder's ~4 bytes/token. Size.Tokens
		// makes the library use that measured count as-is, not an estimate.
		SizeBefore: accountant.Size{Bytes: 10000, Tokens: 8333},
		SizeAfter:  accountant.Size{Bytes: 0},
	})
	r.EndRequest(accountant.Thread{ID: "t1"}, forwarded, nil, facts)

	// The provider bills only the forwarded (remainder) body, at a realistic 4-bytes-per-token
	// ratio for English — the same ratio that would once have fed the legacy host-size bound.
	promptTotal := len(remainder) / 4
	res := r.Compute(accountant.Usage{Input: promptTotal})

	if len(res.Ops) != 1 || res.Ops[0].Saved.Input != 8333 {
		t.Fatalf("Ops = %+v, want one op with Saved.Input 8333 (the host-measured token count)", res.Ops)
	}

	if withheld := accountant.Withhold(res); withheld != "" {
		t.Errorf("Withhold(res) = %q, want \"\": a precisely measured removal of dense content "+
			"must not be withheld for implausible size (cortex#2159)", withheld)
	}
}
