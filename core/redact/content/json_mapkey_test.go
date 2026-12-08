package content

import (
	"fmt"
	"strings"
	"testing"
)

// Thousands of keys that map to one marker (every email key becomes "[REDACTED:email]") stay
// unique, and cost linear time: the counter used to count up from 2 for each of them.
func TestMapJSONStrings_ManyKeysToOneMarkerIsLinear(t *testing.T) {
	doc := func(n int) []byte {
		var b strings.Builder
		b.WriteByte('{')
		for i := range n {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `"u%d@corp-mail.org":1`, i)
		}
		b.WriteByte('}')
		return []byte(b.String())
	}
	mark := func(text, key string) string {
		if key == "" && strings.Contains(text, "@") {
			return "[REDACTED:email]"
		}
		return text
	}
	small, large := doc(2000), doc(16000)
	out, _ := MapJSONStrings(small, mark)
	if strings.Count(string(out), `"[REDACTED:email]#`) != 1999 || !strings.Contains(string(out), `"[REDACTED:email]#2000"`) {
		t.Fatalf("keys not unique: %.200s", out)
	}
	ds, dl, ratio := growth(func() { MapJSONStrings(small, mark) }, func() { MapJSONStrings(large, mark) }, len(small), len(large), 8)
	t.Logf("%v at %d bytes, %v at %d (x%.1f; raw x%.1f)", ds, len(small), dl, len(large), ratio, raw(ratio, len(small), len(large), 8))
	if ratio > maxGrowth {
		t.Errorf("8x the keys took %.1fx the time (%v -> %v): not linear", ratio, ds, dl)
	}
}
