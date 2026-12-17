package accounting

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/accountant/host/providerfacts"
	"github.com/rossoctl/accountant/host/record"
	"github.com/rossoctl/cortex/core/cost/pricing"
	"github.com/rossoctl/cortex/core/pipeline"
)

// Tests for #2136: a 1h cache ask that the bill shows as 5m is priced at 5m (Request.LowerTTL).

// ask1h makes every cache mark of a body ask for the 1h tier.
func ask1h(b []byte) []byte {
	return []byte(strings.ReplaceAll(string(b), `"cache_control":{"type":"ephemeral"}`,
		`"cache_control":{"type":"ephemeral","ttl":"1h"}`))
}

// pruned1h is one request whose client and forwarded bodies ask 1h, with pruneOp.
func pruned1h(t *testing.T, h *Host, usage pipeline.InferenceExtension) *pipeline.Context {
	t.Helper()
	key := http.Header{"X-Api-Key": {"sk-ant-api03-x"}}
	op := &operator{fwd: ask1h(forwardedBody("hi")), ops: []accountant.Operation{pruneOp()}}
	return requestWithHeaders(t, h, "s1", key, ask1h(clientBody("hi")), op, 200, usage)
}

// ttlHost is a Host on a settable clock, with a sink read by rd.
func ttlHost(t *testing.T, at *time.Time) (*Host, func(name string, want map[string]string) float64) {
	t.Helper()
	mp, rd := manual(t)
	h := New(Options{Resolver: pingRates(t), Sink: NewSink(mp, testRates(pricing.ProvConfigured)),
		Now: func() time.Time { return *at }})
	t.Cleanup(func() { _ = h.Close() })
	return h, func(name string, want map[string]string) float64 {
		h.observing.Wait()
		return sum(t, rd, name, want)
	}
}

func mustCompute(t *testing.T, h *Host, pctx *pipeline.Context) accountant.Result {
	t.Helper()
	res, ok := h.Compute(pctx)
	if !ok {
		t.Fatal("Compute: no Result")
	}
	return res
}

// opsSaved adds the Saved tokens of every op of res.
func opsSaved(res accountant.Result) accountant.TierTokens {
	var s accountant.TierTokens
	for _, o := range res.Ops {
		s = s.Add(o.Saved)
	}
	return s
}

// usage1h is a cold write that the provider billed at the 1h tier: every written token is 1h.
func usage1h() pipeline.InferenceExtension {
	u := coldUsage()
	u.CacheWrite1hTokens = u.CacheWriteTokens
	return u
}

// A 1h ask billed with no 1h write is priced at the 5m tier, and counted. A 1h ask billed at 1h
// is not changed.
func TestHost_OneHourAskBilledAs5mIsPricedAt5m(t *testing.T) {
	for _, tc := range []struct {
		name      string
		usage     pipeline.InferenceExtension
		want1h    bool
		downgrade float64
	}{
		{"billed 5m", coldUsage(), false, 1},
		{"billed 1h", usage1h(), true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := pingT0
			h, count := ttlHost(t, &now)
			s := opsSaved(mustCompute(t, h, pruned1h(t, h, tc.usage)))
			if got := s.CacheWrite1h > 0; got != tc.want1h {
				t.Errorf("saved = %+v; want the 1h tier = %v", s, tc.want1h)
			}
			if s.CacheWrite1h == 0 && s.CacheWrite5m == 0 {
				t.Errorf("saved = %+v; want a cache-write saving", s)
			}
			if got := count("llm.cache.ttl_downgrades", map[string]string{"model": "claude-sonnet-4-5"}); got != tc.downgrade {
				t.Errorf("llm.cache.ttl_downgrades = %v, want %v", got, tc.downgrade)
			}
		})
	}
}

// After an idle gap past 5 minutes, a 1h ask billed as 5m has expired: the next request is cold,
// not a cache break that costs a saving.
func TestHost_OneHourAskBilledAs5mExpiresAfter5m(t *testing.T) {
	now := pingT0
	h, count := ttlHost(t, &now)
	mustCompute(t, h, pruned1h(t, h, coldUsage()))
	now = pingT0.Add(20 * time.Minute)
	res := mustCompute(t, h, pruned1h(t, h, coldUsage()))
	if res.Phase != accountant.PhaseCold {
		t.Errorf("phase = %v, want cold: the 5m entry expired", res.Phase)
	}
	for _, e := range res.CacheEffects {
		if e.Caused != (accountant.TierTokens{}) {
			t.Errorf("cache effect %s books a cost %+v on an expired entry", e.Kind, e.Caused)
		}
	}
	if got := count("llm.cache.misses", map[string]string{"cause": MissTTLExpiry}); got != 1 {
		t.Errorf("llm.cache.misses{cause=ttl_expiry} = %v, want 1", got)
	}
}

// A request that only reads has no write tier of its own: it keeps the thread's last billed
// tier. So the rescue of a ping is priced at the 5m tier the thread was billed at.
func TestHost_ReadOnlyTurnKeepsTheThreadsBilledTier(t *testing.T) {
	now := pingT0
	h, count := ttlHost(t, &now)
	mustCompute(t, h, pruned1h(t, h, coldUsage()))
	h.Ping("s1", nil, "api.anthropic.com", testPing(), okInfo())
	now = pingT0.Add(8 * time.Minute)
	res := mustCompute(t, h, pruned1h(t, h, pipeline.InferenceExtension{InputTokens: 3, CacheReadTokens: 1800}))
	var rescue *accountant.CacheEffect
	for i := range res.CacheEffects {
		if res.CacheEffects[i].Kind == accountant.EffectRescue {
			rescue = &res.CacheEffects[i]
		}
	}
	if rescue == nil {
		t.Fatalf("no rescue; effects = %+v, phase %v", res.CacheEffects, res.Phase)
	}
	if rescue.Saved.CacheWrite1h != 0 || rescue.Saved.CacheWrite5m == 0 {
		t.Errorf("rescue saved = %+v, want the 5m write tier", rescue.Saved)
	}
	if got := count("llm.cache.ttl_downgrades", nil); got != 2 {
		t.Errorf("llm.cache.ttl_downgrades = %v, want 2 (the write and the read-only turn)", got)
	}
}

// billedOneHour's rule, case by case. A mixed write (cortex#2259) keeps the 1-hour tier: the
// head, which a later request reads first, was written at 1h regardless of what the tail got.
func TestHost_BilledOneHour(t *testing.T) {
	key := threadBillingKey{session: "s1", thread: "main"}
	h := newHost(t)
	// No entry: a write bills its own tier and remembers it (billingModeEntry's doc comment: the
	// tier bit has its own store now, independent of whether setThreadBilling has run for this
	// key), a read with still no write keeps the ask.
	if h.billedOneHour(key, false, 0, 0) {
		t.Error("read, no entry, asked 5m: want 5m")
	}
	if h.billedOneHour(key, true, 100, 0) {
		t.Error("write billed 5m: want 5m")
	}
	// A write remembers its tier even with no setThreadBilling for this key yet — see
	// TestHost_BilledOneHour_RemembersTierWithNoBillingModeEntry for this as its own, named case.
	if h.billedOneHour(key, true, 0, 0) {
		t.Error("read after the unrecorded write above: want the remembered 5m, not the ask")
	}

	key2 := threadBillingKey{session: "s1", thread: "second"}
	h.setThreadBilling("s1", "second", accountant.BillingAPI)
	for _, step := range []struct {
		name     string
		asked1h  bool
		cw, cw1h int
		want     bool
	}{
		{"read before any write keeps the ask", true, 0, 0, true},
		{"write billed 5m", true, 100, 0, false},
		{"read keeps 5m", true, 0, 0, false},
		{"part of the write at 1h keeps the 1h head", true, 100, 40, true},
		{"write billed 1h", true, 100, 100, true},
		{"read keeps 1h", false, 0, 0, true},
	} {
		if got := h.billedOneHour(key2, step.asked1h, step.cw, step.cw1h); got != step.want {
			t.Errorf("%s: billedOneHour = %v, want %v", step.name, got, step.want)
		}
	}
	if _, ok := h.tiers.Get(record.PingKey(key2.session, key2.thread)); !ok {
		t.Error("after the steps above: want a remembered tier")
	}

	// RequestEnd's next call keeps the tier and sets the new mode; the two are independent stores
	// now, so setThreadBilling never touches the tier bit.
	h.setThreadBilling("s1", "second", accountant.BillingSubscription)
	oneHour, ok := h.tiers.Get(record.PingKey(key2.session, key2.thread))
	if !ok || !oneHour {
		t.Errorf("after setThreadBilling: tiers.Get = (%v, %v), want (true, true) — the 1h tier is kept", oneHour, ok)
	}
	if got := h.ThreadBilling(key2.session, key2.thread); got.Mode != accountant.BillingSubscription {
		t.Errorf("after setThreadBilling: mode = %q, want %q", got.Mode, accountant.BillingSubscription)
	}
}

// billedOneHour remembers a thread's tier on its first write even when setThreadBilling has never
// run for that (session, thread) — the gate billedOneHour used to have ("only an entry
// setThreadBilling made is updated") was an artifact of the tier bit and the billing mode sharing
// one map entry (billingModeEntry's doc comment), not a rule either fact's own callers need. On
// the real request path this case cannot arise (setThreadBilling always runs first, synchronously,
// for the exact key RequestEnd later hands billedOneHour), so this only exercises the two stores'
// new independence directly, the way a unit test for TierStore itself would.
func TestHost_BilledOneHour_RemembersTierWithNoBillingModeEntry(t *testing.T) {
	key := threadBillingKey{session: "s9", thread: "never-set"}
	h := newHost(t)
	if _, ok := h.tiers.Get(record.PingKey(key.session, key.thread)); ok {
		t.Fatal("tiers should start empty for an unseen key")
	}
	if got := h.billedOneHour(key, true, 100, 0); got {
		t.Error("write billed 5m with no prior setThreadBilling: want 5m")
	}
	if got := h.billedOneHour(key, true, 0, 0); got {
		t.Error("read after that write: want the remembered 5m, not the ask (true)")
	}
	if got := h.ThreadBilling(key.session, key.thread); got.Mode != accountant.BillingUnknown {
		t.Errorf("ThreadBilling for a key billedOneHour touched but setThreadBilling never did = %q, want %q (unaffected)",
			got.Mode, accountant.BillingUnknown)
	}
}

// An OpenAI request has a minimum lifetime, not an exact one: no tier is lowered or kept.
func TestHost_MinimumLifetimeHasNoTier(t *testing.T) {
	if f := providerfacts.For(providerfacts.OpenAI, "gpt-5", true); f.Lifetime == accountant.LifetimeExact {
		t.Fatalf("OpenAI facts have an exact lifetime: %+v; the test no longer covers the case", f)
	}
	now := pingT0
	h, count := ttlHost(t, &now)
	body := []byte(`{"model":"gpt-5","messages":[{"role":"user","content":"hi` + strings.Repeat(" lorem", 400) + `"}]}`)
	p, err := pipeline.New([]pipeline.Plugin{&operator{}}, pipeline.WithAccountant(h))
	if err != nil {
		t.Fatal(err)
	}
	pctx := &pipeline.Context{Host: "api.openai.com", Path: "/v1/chat/completions", Method: "POST", Body: body,
		SessionID: "s1", Headers: http.Header{"Authorization": {"Bearer sk-x"}}}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "gpt-5", InputTokens: 600, CacheWriteTokens: 0}
	if act := p.Run(context.Background(), pctx); act.Type != pipeline.Continue {
		t.Fatalf("action = %v", act.Type)
	}
	pctx.StatusCode = 200
	mustCompute(t, h, pctx)
	if got := count("llm.cache.ttl_downgrades", nil); got != 0 {
		t.Errorf("llm.cache.ttl_downgrades = %v, want 0", got)
	}
	h.mu.Lock()
	keys := make([]threadBillingKey, 0, len(h.billingMode))
	for k := range h.billingMode {
		keys = append(keys, k)
	}
	h.mu.Unlock()
	for _, k := range keys {
		if _, ok := h.tiers.Get(record.PingKey(k.session, k.thread)); ok {
			t.Errorf("thread %v remembers a tier for a minimum lifetime", k)
		}
	}
}

// Requests of one thread priced at the same time share the tier entry: run under -race.
func TestHost_BilledTierConcurrent(t *testing.T) {
	now := pingT0
	h, _ := ttlHost(t, &now)
	var wg sync.WaitGroup
	for i := range 8 {
		u := coldUsage()
		if i%2 == 0 {
			u = usage1h()
		}
		pctx := pruned1h(t, h, u)
		wg.Add(1)
		go func() {
			defer wg.Done()
			h.Compute(pctx)
		}()
	}
	wg.Wait()
}
