package content

import (
	"strings"
	"testing"
)

// A stream cut on an event's boundary ends in "\n\n", like a whole one: only the caller knows it
// was cut. Told so, the block's end is read as a clipped text's, and a key cut short there goes.
func TestSSECut_AStreamCutOnAnEventsBoundary(t *testing.T) {
	key := fakes()["github"]
	in := `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"my token ` + key[:12] + `"}}` + "\n\n"
	if out, _ := New().SSECut([]byte(in), true); strings.Contains(string(out), key[4:12]) {
		t.Errorf("SSECut(cut) = %q, the cut key stays", out)
	}
	// Not told, a body ending in a line end is whole, and a key prefix at its end is text.
	whole := `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"prefix ghp_Ab12"}}` + "\n\n"
	if out, _ := New().SSECut([]byte(whole), false); string(out) != whole {
		t.Errorf("SSECut(whole) = %q, want it unchanged", out)
	}
	if out, _ := New().SSE([]byte(whole)); string(out) != whole {
		t.Errorf("SSE(whole) = %q, want it unchanged", out)
	}
}
