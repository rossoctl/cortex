package content

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"
)

// From the review of #2124 (scan.go:171): a full-width line that decodes to binary, just above a
// wrapped .env block of the same width, joined the block, which then did not decode as text, and
// the token, cut by a line break, was kept. The block is tried again from its first line of text.
func TestEncoded_BinaryLineAboveABlock(t *testing.T) {
	gh := fakes()["github"]
	env := base64.StdEncoding.EncodeToString([]byte("A=xxxx\nGITHUB_TOKEN=" + gh))        // 64 + a last line
	head := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0xd2, 0x07, 0x5b}, 16)) // 64, binary
	for _, br := range []string{"\n", "\r\n"} {
		for _, heads := range []int{1, 2} {
			in := strings.Repeat(head+br, heads) + env[:64] + br + env[64:]
			out, _ := redact(in)
			if strings.Contains(out, env[:64]) || strings.Contains(out, env[64:]) || !strings.HasPrefix(out, head) {
				t.Errorf("%d head(s), %q:\n%q", heads, br, out)
			}
		}
	}
	// In raw JSON, the lines broken by escaped "\n".
	in := `{"t":"` + head + `\n` + env[:64] + `\n` + env[64:] + `"}`
	if out, _ := redact(in); strings.Contains(out, env[:64]) {
		t.Errorf("raw JSON: %q", out)
	}
	// Binary lines with no text below them stay as they were.
	if in := head + "\n" + head + "\n" + head; func() bool { out, _ := redact(in); return out != in }() {
		t.Errorf("binary block changed")
	}
}
