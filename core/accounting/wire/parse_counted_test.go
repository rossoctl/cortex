package wire

import (
	"testing"

	"github.com/rossoctl/accountant"
)

// thinkingRequest is a request body whose first message carries a thinking block the client is
// sending back, with signature sig.
func thinkingRequest(sig string) []byte {
	return []byte(`{"model":"claude-opus-4-8","max_tokens":10,"messages":[` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"earlier reasoning","signature":"` + sig + `"}]},` +
		`{"role":"user","content":[{"type":"text","text":"and now this"}]}` +
		`]}`)
}

// countedPos returns the opaque token count and opaque byte size of the one position of b that
// carries a counted opaque block, with ok true only when exactly one position does.
func countedPos(b accountant.Body) (tokens, opaqueBytes int32, ok bool) {
	n := 0
	for _, p := range b.Pos {
		if p.OpaqueCounted > 0 {
			tokens, opaqueBytes = p.OpaqueTokens, p.Opaque
			n++
		}
	}
	return tokens, opaqueBytes, n == 1
}

// TestParseCounted_KnownSignaturePriced pins #2280 item 4: a thinking block whose signature the
// host has a count for is marked OpaqueCounted with that count, so the library prices it at the
// count instead of the fixed price.
func TestParseCounted_KnownSignaturePriced(t *testing.T) {
	const sig = "ErUBCkYIBhABGAIqReasonSignatureBytes"
	key := accountant.OpaqueKey(sig)
	count := func(k uint64) (int, bool) {
		if k == key {
			return 1234, true
		}
		return 0, false
	}
	body, _, err := ParseCounted(FormatAnthropic, thinkingRequest(sig), count)
	if err != nil {
		t.Fatalf("ParseCounted: %v", err)
	}
	tokens, opaqueBytes, ok := countedPos(body)
	if !ok {
		t.Fatal("want exactly one counted position for the thinking block")
	}
	if tokens != 1234 {
		t.Errorf("OpaqueTokens = %d, want 1234", tokens)
	}
	if opaqueBytes <= 0 {
		t.Errorf("Opaque = %d, want the signature bytes (> 0)", opaqueBytes)
	}
}

// TestParseCounted_UnknownSignatureFixedPrice is the mutation guard: a signature the host never
// saw keeps the fixed price (OpaqueCounted 0). Without the lookup path, the known-signature test
// above would still pass by accident if every block were counted; this proves the count is the
// discriminator.
func TestParseCounted_UnknownSignatureFixedPrice(t *testing.T) {
	count := func(uint64) (int, bool) { return 0, false } // nothing is known
	body, _, err := ParseCounted(FormatAnthropic, thinkingRequest("NEVER-SEEN-SIGNATURE"), count)
	if err != nil {
		t.Fatalf("ParseCounted: %v", err)
	}
	if _, _, ok := countedPos(body); ok {
		t.Error("a never-seen signature was counted; it must keep the fixed price")
	}
}

// TestParse_NilCountIsFixedPrice: the plain Parse (nil count) counts nothing, so an existing
// caller's behavior is unchanged.
func TestParse_NilCountIsFixedPrice(t *testing.T) {
	body, _, err := Parse(FormatAnthropic, thinkingRequest("SOME-SIGNATURE"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if _, _, ok := countedPos(body); ok {
		t.Error("Parse counted an opaque block; it must leave every block at the fixed price")
	}
}
