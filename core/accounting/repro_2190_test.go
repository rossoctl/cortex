package accounting

import (
	"testing"

	"github.com/rossoctl/cortex/core/accounting/facts"
)

// Fixes cortex#2190 item 2: the accountant credits a 1-hour rescue only when
// EntryFacts.Provider.ReadSetsTTL is true, and nothing in Cortex ever set it — Host.end built
// EntryFacts and ended the record with Provider left at its zero value, whatever a keep-alive
// plugin's own keeper knew about this route. SetReadSetsTTL lets a plugin register the keeper's
// proof; RequestEnd must read it back before ending the record.
func TestRequestEndSetsProviderReadSetsTTLFromTheRegisteredFunc(t *testing.T) {
	h := newHost(t)
	seen := factsSeen(h)

	var gotProvider facts.Provider
	var gotEndpoint, gotRoute, gotModel string
	var gotPinged bool
	h.SetReadSetsTTL(func(provider facts.Provider, endpoint, route, model string, pinged bool) bool {
		gotProvider, gotEndpoint, gotRoute, gotModel, gotPinged = provider, endpoint, route, model, pinged
		return true
	})

	pctx := request(t, h, "s1", "/v1/messages", clientBody("hi"), &operator{}, 200, coldUsage())
	h.Compute(pctx)

	got := seen()
	if len(got) != 1 {
		t.Fatalf("got %d records, want 1", len(got))
	}
	if !got[0].Provider.ReadSetsTTL {
		t.Fatal("Provider.ReadSetsTTL = false, want true from the registered func")
	}
	if gotProvider != facts.ProviderAnthropic {
		t.Errorf("provider = %v, want ProviderAnthropic for /v1/messages", gotProvider)
	}
	if gotEndpoint != "api.anthropic.com" {
		t.Errorf("endpoint = %q, want the request's host", gotEndpoint)
	}
	if gotRoute != "/v1/messages" {
		t.Errorf("route = %q, want the request's path", gotRoute)
	}
	if gotModel != "claude-sonnet-4-5" {
		t.Errorf("model = %q", gotModel)
	}
	if gotPinged {
		t.Error("pinged = true, want false: this request's thread had no stored ping facts")
	}
}

// With no registration (no keep-alive plugin, or accounting built before one calls
// SetReadSetsTTL), Provider.ReadSetsTTL must stay false — the library's own default for a
// provider it has not measured — not panic on a nil func.
func TestRequestEndLeavesReadSetsTTLFalseWithNoRegistration(t *testing.T) {
	h := newHost(t)
	seen := factsSeen(h)

	pctx := request(t, h, "s1", "/v1/messages", clientBody("hi"), &operator{}, 200, coldUsage())
	h.Compute(pctx)

	got := seen()
	if len(got) != 1 {
		t.Fatalf("got %d records, want 1", len(got))
	}
	if got[0].Provider.ReadSetsTTL {
		t.Fatal("Provider.ReadSetsTTL = true with no registered func")
	}
}

// ClearReadSetsTTL must not remove a registration a newer SetReadSetsTTL call already replaced
// it with (a config reload's new plugin instance registers before the old one's Shutdown runs).
func TestClearReadSetsTTLIgnoresAStaleToken(t *testing.T) {
	h := newHost(t)
	first := h.SetReadSetsTTL(func(facts.Provider, string, string, string, bool) bool { return false })
	h.SetReadSetsTTL(func(facts.Provider, string, string, string, bool) bool { return true })

	h.ClearReadSetsTTL(first)

	seen := factsSeen(h)
	pctx := request(t, h, "s1", "/v1/messages", clientBody("hi"), &operator{}, 200, coldUsage())
	h.Compute(pctx)
	got := seen()
	if len(got) != 1 {
		t.Fatalf("got %d records, want 1", len(got))
	}
	if !got[0].Provider.ReadSetsTTL {
		t.Fatal("a stale token's Clear removed the newer registration")
	}
}

// ClearReadSetsTTL with the CURRENT token removes it, so a later request sees no registration.
func TestClearReadSetsTTLRemovesTheCurrentToken(t *testing.T) {
	h := newHost(t)
	token := h.SetReadSetsTTL(func(facts.Provider, string, string, string, bool) bool { return true })
	h.ClearReadSetsTTL(token)

	seen := factsSeen(h)
	pctx := request(t, h, "s1", "/v1/messages", clientBody("hi"), &operator{}, 200, coldUsage())
	h.Compute(pctx)
	got := seen()
	if len(got) != 1 {
		t.Fatalf("got %d records, want 1", len(got))
	}
	if got[0].Provider.ReadSetsTTL {
		t.Fatal("Provider.ReadSetsTTL = true after Clear removed the only registration")
	}
}
