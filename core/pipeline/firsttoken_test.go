package pipeline

import "testing"

func TestMarkFirstTokenFirstWins(t *testing.T) {
	c := &Context{}
	if !c.FirstTokenAt.IsZero() {
		t.Fatalf("FirstTokenAt not zero on a fresh context")
	}

	c.MarkFirstToken()
	first := c.FirstTokenAt
	if first.IsZero() {
		t.Fatalf("MarkFirstToken did not set FirstTokenAt")
	}

	// A later frame of the same stream must not move the mark forward.
	c.MarkFirstToken()
	if c.FirstTokenAt != first {
		t.Fatalf("second MarkFirstToken moved FirstTokenAt: %v -> %v", first, c.FirstTokenAt)
	}
}
