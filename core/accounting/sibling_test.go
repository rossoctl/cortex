package accounting

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/accountant/host/record"
	"github.com/rossoctl/cortex/core/accounting/wire"
	"github.com/rossoctl/cortex/core/pipeline"
)

// threadSetter is a request plugin that names the accounting thread, the way a subagent's
// request is keyed.
type threadSetter struct{ id string }

func (s *threadSetter) Name() string { return "thread" }
func (s *threadSetter) Capabilities() pipeline.PluginCapabilities {
	return pipeline.PluginCapabilities{}
}
func (s *threadSetter) OnRequest(_ context.Context, pctx *pipeline.Context) pipeline.Action {
	pctx.SetAccountingThread(s.id, "")
	return pipeline.Action{Type: pipeline.Continue}
}
func (s *threadSetter) OnResponse(context.Context, *pipeline.Context) pipeline.Action {
	return pipeline.Action{Type: pipeline.Continue}
}

// sharedSystem is the system prompt every subagent of the session sends, with a cache mark: about
// 1,800 tokens at 4 bytes per token.
var sharedSystem = `[{"type":"text","text":"` + strings.Repeat("you are a helpful agent. ", 288) +
	`","cache_control":{"type":"ephemeral"}}]`

// subagentBody is one subagent's body: the shared system prompt, then a turn of its own (about
// 400 tokens), with a cache mark on it.
func subagentBody(task string) []byte { return subagentBodyOn("claude-sonnet-4-5", task) }

// subagentBodyOn is subagentBody on another model.
func subagentBodyOn(model, task string) []byte {
	return []byte(`{"model":"` + model + `","max_tokens":10,"system":` + sharedSystem +
		`,"messages":[{"role":"user","content":[{"type":"text","text":"` + task + strings.Repeat(" lorem ipsum", 133) +
		`","cache_control":{"type":"ephemeral"}}]}]}`)
}

func threadRequest(t *testing.T, h *Host, thread string, body []byte, usage pipeline.InferenceExtension) *pipeline.Context {
	t.Helper()
	p, err := pipeline.New([]pipeline.Plugin{&threadSetter{id: thread}}, pipeline.WithAccountant(h))
	if err != nil {
		t.Fatal(err)
	}
	return runOn(t, p, "s1", "/v1/messages", body, 200, usage)
}

// rm is the RequestMeta of a request of session at at, on Sonnet.
func rm(session string, at time.Time) accountant.RequestMeta {
	return accountant.RequestMeta{Session: session, At: at, Model: "claude-sonnet-4-5"}
}

func parsed(t *testing.T, body []byte) (accountant.Body, []accountant.Breakpoint) {
	t.Helper()
	b, bps, err := wire.Parse(wire.FormatAnthropic, body)
	if err != nil {
		t.Fatal(err)
	}
	return b, bps
}

func rescuedTokens(res accountant.Result) int {
	n := 0
	for _, e := range res.CacheEffects {
		if e.Kind == accountant.EffectRescue {
			n += e.Caused.CacheRead
		}
	}
	return n
}

// siblingScenario runs subagents a and b of session s1, which share a 1,800-token system prefix.
// Both start at +0. A ping on a at +4m reads a's whole prompt. If bAgain, b reads the shared
// prefix again at bAt. At +8m a reads its whole prompt. It returns a's last Result and the
// EntryFacts it was ended with.
func siblingScenario(t *testing.T, bAgain bool, bAt time.Duration) (accountant.Result, accountant.EntryFacts) {
	t.Helper()
	return siblingScenarioOn(t, "claude-sonnet-4-5", bAgain, bAt)
}

// siblingScenarioOn is siblingScenario with b on bModel. b on another model shares no cache entry
// with a, so its first request writes its whole prompt.
func siblingScenarioOn(t *testing.T, bModel string, bAgain bool, bAt time.Duration) (accountant.Result, accountant.EntryFacts) {
	t.Helper()
	now := pingT0
	h := clockHost(t, &now)
	seen := factsSeen(h)
	bodyA, bodyB := subagentBody("task A"), subagentBodyOn(bModel, "task B")
	bFirst := pipeline.InferenceExtension{Model: bModel, InputTokens: 3, CacheReadTokens: 1800, CacheWriteTokens: 400}
	if bModel != "claude-sonnet-4-5" {
		bFirst = pipeline.InferenceExtension{Model: bModel, InputTokens: 3, CacheWriteTokens: 2200}
	}

	if _, ok := h.Compute(threadRequest(t, h, "a", bodyA, pipeline.InferenceExtension{InputTokens: 3, CacheWriteTokens: 2200})); !ok {
		t.Fatal("a, first request: no Result")
	}
	if _, ok := h.Compute(threadRequest(t, h, "b", bodyB, bFirst)); !ok {
		t.Fatal("b, first request: no Result")
	}
	ping := accountant.Ping{
		Session: "s1", ThreadID: "a", Model: "claude-sonnet-4-5", Host: "api.anthropic.com",
		Usage: accountant.CallUsage{Usage: accountant.Usage{Input: 1, CacheRead: 2200}, Output: 1},
		At:    pingT0.Add(4 * time.Minute), Window: pingT0,
	}
	if _, ok := h.Ping("s1", nil, "api.anthropic.com", ping, okInfo()); !ok {
		t.Fatal("ping refused")
	}
	if bAgain {
		now = pingT0.Add(bAt)
		if _, ok := h.Compute(threadRequest(t, h, "b", bodyB, pipeline.InferenceExtension{Model: bModel, InputTokens: 3, CacheReadTokens: 2200})); !ok {
			t.Fatal("b, second request: no Result")
		}
	}
	now = pingT0.Add(8 * time.Minute)
	res, ok := h.Compute(threadRequest(t, h, "a", bodyA, pipeline.InferenceExtension{InputTokens: 3, CacheReadTokens: 2200}))
	if !ok {
		t.Fatal("a, second request: no Result")
	}
	got := seen()
	last := got[len(got)-1]
	if last.LastPing.IsZero() {
		t.Fatal("setup: a's second request did not get the ping's facts")
	}
	return res, last
}

// TestSharedWarm_SiblingPrefixLeftOutOfRescue: b read the shared prefix at +6m, so b kept it
// warm, and the ping on a rescued only a's own turn (about 400 tokens), not the whole 2,200-token
// read (rossoctl/cortex#2138).
func TestSharedWarm_SiblingPrefixLeftOutOfRescue(t *testing.T) {
	res, f := siblingScenario(t, true, 6*time.Minute)
	fwdA, _ := parsed(t, subagentBody("task A"))
	fwdB, bpsB := parsed(t, subagentBody("task B"))
	want := accountant.SharedWarmFrom(fwdA, []accountant.Sibling{{Body: fwdB, Breakpoints: bpsB}})
	if want == nil || want.Section != accountant.SectionSystem {
		t.Fatalf("setup: SharedWarmFrom = %+v, want a system position", want)
	}
	if f.SharedWarm == nil || *f.SharedWarm != *want {
		t.Errorf("EntryFacts.SharedWarm = %v, want %+v (b kept that prefix warm)", f.SharedWarm, *want)
	}
	if n := rescuedTokens(res); n < 300 || n > 500 {
		t.Errorf("rescue = %d tokens, want about 400 (a's own turn only); checks %+v", n, res.Checks)
	}
	for _, c := range res.Checks {
		if c.Check == accountant.CheckSharedWarm {
			t.Errorf("shared_warm check failed: %+v", c)
		}
	}
}

// TestSharedWarm_SiblingPastTTLIsNotASibling: b's last request is at +0, 8 minutes before a's,
// past the 5m TTL. Only the ping kept the prefix alive, so the whole read is rescued.
func TestSharedWarm_SiblingPastTTLIsNotASibling(t *testing.T) {
	res, f := siblingScenario(t, false, 0)
	if f.SharedWarm != nil {
		t.Errorf("EntryFacts.SharedWarm = %+v, want nil (b is past the TTL)", *f.SharedWarm)
	}
	if n := rescuedTokens(res); n != 2200 {
		t.Errorf("rescue = %d tokens, want 2200", n)
	}
}

// TestSharedWarm_SiblingOnAnotherModelIsNotASibling: b sends the same system prefix on Haiku. The
// provider caches each model apart, so b kept nothing warm for a (Sonnet), and the ping rescued the
// whole read.
func TestSharedWarm_SiblingOnAnotherModelIsNotASibling(t *testing.T) {
	res, f := siblingScenarioOn(t, "claude-haiku-4-5", true, 6*time.Minute)
	if f.SharedWarm != nil {
		t.Errorf("EntryFacts.SharedWarm = %+v, want nil (b is on another model)", *f.SharedWarm)
	}
	if n := rescuedTokens(res); n != 2200 {
		t.Errorf("rescue = %d tokens, want 2200", n)
	}
}

func TestSiblingStore_ChoosesSiblings(t *testing.T) {
	fwdA, bpsA := parsed(t, subagentBody("task A"))
	fwdB, bpsB := parsed(t, subagentBody("task B"))
	const ttl = 5 * time.Minute

	for name, c := range map[string]struct {
		thread string        // the thread that sent b's body
		at     time.Duration // when it sent it, after pingT0
		model  string        // b's model; "-" is a's (Sonnet)
		want   bool          // a's request (Sonnet) at pingT0+5m sees a shared prefix
	}{
		"another thread, inside the TTL": {"b", 2 * time.Minute, "-", true},
		"another thread, at the TTL":     {"b", 0, "-", true},
		"another thread, past the TTL":   {"b", -time.Second, "-", false},
		"another thread, later":          {"b", 6 * time.Minute, "-", false},
		"another session's thread":       {"", 2 * time.Minute, "-", false},
		"the same thread":                {"a", 2 * time.Minute, "-", false},
		"another model":                  {"b", 2 * time.Minute, "claude-haiku-4-5", false},
		"an unknown model":               {"b", 2 * time.Minute, "", true},
	} {
		t.Run(name, func(t *testing.T) {
			var s record.SiblingStore
			session := "s1"
			if c.thread == "" {
				session, c.thread = "s2", "b"
			}
			sib := rm(session, pingT0.Add(c.at))
			if c.model != "-" {
				sib.Model = c.model
			}
			s.SharedWarm(sib, c.thread, ttl, fwdB, bpsB, true)
			got := s.SharedWarm(rm("s1", pingT0.Add(ttl)), "a", ttl, fwdA, bpsA, true)
			if (got != nil) != c.want {
				t.Errorf("SharedWarm = %+v, want a position: %v", got, c.want)
			}
		})
	}
}

// Records end on their own goroutines, in any order: an earlier request that ends later does not
// replace the thread's later one.
func TestSiblingStore_KeepsTheLaterRequest(t *testing.T) {
	fwdA, bpsA := parsed(t, subagentBody("task A"))
	fwdB, bpsB := parsed(t, subagentBody("task B"))
	var s record.SiblingStore
	s.SharedWarm(rm("s1", pingT0.Add(4*time.Minute)), "b", 5*time.Minute, fwdB, bpsB, true)
	s.SharedWarm(rm("s1", pingT0), "b", 5*time.Minute, fwdB, bpsB, true)
	if got := s.SharedWarm(rm("s1", pingT0.Add(8*time.Minute)), "a", 5*time.Minute, fwdA, bpsA, true); got == nil {
		t.Error("the earlier request replaced b's later one")
	}
}

// Run with -race: the store is used from every record's goroutine. The store's own bound/eviction
// behavior (siblingsCap/siblingsTrimTo/siblingThreadsCap) now lives in
// accountant/host/record.SiblingStore and is covered by that package's own test suite
// (TestSharedWarmBoundsThreadsPerSession, TestSharedWarmBoundsTotalEntriesAndTrims and siblings),
// not re-pinned here (accountant#184).
func TestSiblingStore_Concurrent(t *testing.T) {
	fwd, bps := parsed(t, subagentBody("task A"))
	var s record.SiblingStore
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Go(func() {
			for j := range 50 {
				s.SharedWarm(rm(fmt.Sprintf("s%d", i%4), pingT0.Add(time.Duration(j)*time.Second)), fmt.Sprintf("t%d", i),
					time.Minute, fwd, bps, true)
			}
		})
	}
	wg.Wait()
	if n := s.Len(); n != 32 {
		t.Errorf("entries = %d, want 32", n)
	}
}

// TestSiblingStore_OwnLifetimeNotTheReaders: b writes with its OWN 1-minute lifetime and no
// breakpoints (automatic prefix caching, which lives exactly the entry's own ttl). a asks with its
// own 5-minute one at +2m: b is past ITS lifetime, even though +2m is inside a's (context-guru#1603).
func TestSiblingStore_OwnLifetimeNotTheReaders(t *testing.T) {
	fwdA, bpsA := parsed(t, subagentBody("task A"))
	fwdB, _ := parsed(t, subagentBody("task B"))
	var s record.SiblingStore
	s.SharedWarm(rm("s1", pingT0), "b", time.Minute, fwdB, nil, true)
	if got := s.SharedWarm(rm("s1", pingT0.Add(2*time.Minute)), "a", 5*time.Minute, fwdA, bpsA, true); got != nil {
		t.Errorf("SharedWarm = %+v, want nil (b's own 1-minute lifetime had passed)", *got)
	}
}

// TestSiblingStore_FiveMinuteBreakpointDoesNotRideAShorterEntryTTL: b's breakpoint asks for the
// 5-minute tier explicitly, so it lives 5 minutes even though b's own entry ttl is shorter (1
// minute) -- the same rule the engine's own segTTL applies (internal/engine/compute.go),
// independent of the entry's ttl in either direction. This host's own former bpLife only
// special-cased "1h" and let a "5m" breakpoint fall back to the (here, shorter) entry ttl, so b
// would have wrongly expired at 1 minute instead of living its asked 5; accountant/host/record's
// SiblingStore fixes this as a side effect of the adoption (the same pattern as cortex#2272 and
// cortex#2278, closed by earlier items of this switchover).
func TestSiblingStore_FiveMinuteBreakpointDoesNotRideAShorterEntryTTL(t *testing.T) {
	fwdA, bpsA := parsed(t, subagentBody("task A"))
	fwdB, bpsB := parsed(t, subagentBody("task B")) // TTL "5m" by default (no explicit 1h mark)
	var s record.SiblingStore
	s.SharedWarm(rm("s1", pingT0), "b", time.Minute, fwdB, bpsB, true)
	if got := s.SharedWarm(rm("s1", pingT0.Add(2*time.Minute)), "a", 5*time.Minute, fwdA, bpsA, true); got == nil {
		t.Error("SharedWarm = nil, want a position (b's 5-minute breakpoint was still live at +2m, regardless of its 1-minute entry ttl)")
	}
}

// TestSiblingStore_OneHourBreakpointOutlivesTheEntryTTL: b's breakpoints ask for the 1-hour tier,
// so they live an hour even though b's own entry ttl is 5 minutes (context-guru#1603).
func TestSiblingStore_OneHourBreakpointOutlivesTheEntryTTL(t *testing.T) {
	fwdA, bpsA := parsed(t, subagentBody("task A"))
	fwdB, bpsB := parsed(t, subagentBody("task B"))
	oneHour := make([]accountant.Breakpoint, len(bpsB))
	for i, bp := range bpsB {
		oneHour[i] = bp
		oneHour[i].TTL = "1h"
	}
	var s record.SiblingStore
	s.SharedWarm(rm("s1", pingT0), "b", 5*time.Minute, fwdB, oneHour, true)
	if got := s.SharedWarm(rm("s1", pingT0.Add(10*time.Minute)), "a", 5*time.Minute, fwdA, bpsA, true); got == nil {
		t.Error("SharedWarm = nil, want a position (b's 1-hour breakpoint was still live at +10m)")
	}
}

// TestSiblingStore_Forget: a rejected request wrote nothing, so Forget takes its entry back out.
func TestSiblingStore_Forget(t *testing.T) {
	fwdA, bpsA := parsed(t, subagentBody("task A"))
	fwdB, bpsB := parsed(t, subagentBody("task B"))
	var s record.SiblingStore
	_, ref := s.Enter(rm("s1", pingT0), "b", 5*time.Minute, fwdB, bpsB, true)
	s.Forget(ref)
	if got := s.SharedWarm(rm("s1", pingT0.Add(time.Minute)), "a", 5*time.Minute, fwdA, bpsA, true); got != nil {
		t.Errorf("SharedWarm after Forget = %+v, want nil (b's own write was forgotten)", *got)
	}
}

// TestSiblingStore_ForgetRestoresThePreviousEntry: forgetting a thread's later write gives it its
// earlier one back, rather than dropping the thread as a sibling altogether.
func TestSiblingStore_ForgetRestoresThePreviousEntry(t *testing.T) {
	fwdA, bpsA := parsed(t, subagentBody("task A"))
	fwdB, bpsB := parsed(t, subagentBody("task B"))
	var s record.SiblingStore
	s.SharedWarm(rm("s1", pingT0), "b", 5*time.Minute, fwdB, bpsB, true)
	_, ref := s.Enter(rm("s1", pingT0.Add(time.Minute)), "b", 5*time.Minute, fwdB, bpsB, true)
	s.Forget(ref)
	if got := s.SharedWarm(rm("s1", pingT0.Add(2*time.Minute)), "a", 5*time.Minute, fwdA, bpsA, true); got == nil {
		t.Error("Forget did not restore b's earlier entry")
	}
}

// TestSiblingStore_LowerOneHour: the reader's own usage showed the gateway billed no 1-hour
// write, so LowerOneHour downgrades the entry's own 1-hour breakpoints to 5 minutes.
func TestSiblingStore_LowerOneHour(t *testing.T) {
	fwdA, bpsA := parsed(t, subagentBody("task A"))
	fwdB, bpsB := parsed(t, subagentBody("task B"))
	oneHour := make([]accountant.Breakpoint, len(bpsB))
	for i, bp := range bpsB {
		oneHour[i] = bp
		oneHour[i].TTL = "1h"
	}
	var s record.SiblingStore
	_, ref := s.Enter(rm("s1", pingT0), "b", 5*time.Minute, fwdB, oneHour, true)
	at := pingT0.Add(10 * time.Minute) // past 5m, inside 1h
	// The same thread id "a" both times: Enter excludes a sibling's own earlier write from its
	// own later read (id == thread), so a's first call here does not become a's own sibling on
	// the second.
	if got := s.SharedWarm(rm("s1", at), "a", 5*time.Minute, fwdA, bpsA, true); got == nil {
		t.Fatal("setup: b's 1-hour breakpoint should still be live at +10m")
	}
	s.LowerOneHour(ref)
	if got := s.SharedWarm(rm("s1", at), "a", 5*time.Minute, fwdA, bpsA, true); got != nil {
		t.Errorf("SharedWarm after LowerOneHour = %+v, want nil (the breakpoint was downgraded to 5m)", *got)
	}
}

// TestSiblingStore_ExportImportRoundTrip: Export's hashes, sizes, times and lifetimes are enough
// for a fresh store to still find the sibling (context-guru#1603, surviving a restart).
func TestSiblingStore_ExportImportRoundTrip(t *testing.T) {
	fwdA, bpsA := parsed(t, subagentBody("task A"))
	fwdB, bpsB := parsed(t, subagentBody("task B"))
	var s record.SiblingStore
	s.SharedWarm(rm("s1", pingT0), "b", 5*time.Minute, fwdB, bpsB, true)
	wire := s.Export(pingT0.Add(time.Minute))
	if len(wire) != 1 || len(wire["s1"]) != 1 {
		t.Fatalf("Export = %+v, want one session with one thread", wire)
	}
	var s2 record.SiblingStore
	s2.Import(wire, pingT0.Add(time.Minute))
	if got := s2.SharedWarm(rm("s1", pingT0.Add(time.Minute)), "a", 5*time.Minute, fwdA, bpsA, true); got == nil {
		t.Error("imported store does not see b as a's sibling")
	}
}

// TestSiblingStore_ExportDropsDeadEntries: an entry older than the longest breakpoint lifetime (1h)
// could not be a live sibling again, so Export leaves it out rather than spend snapshot file bytes
// on it (context-guru#1603).
func TestSiblingStore_ExportDropsDeadEntries(t *testing.T) {
	fwdB, bpsB := parsed(t, subagentBody("task B"))
	var s record.SiblingStore
	s.SharedWarm(rm("s1", pingT0), "b", 5*time.Minute, fwdB, bpsB, true)
	if wire := s.Export(pingT0.Add(2 * time.Hour)); wire != nil {
		t.Errorf("Export at +2h = %+v, want nil (b's entry is long past its longest possible lifetime)", wire)
	}
	if wire := s.Export(pingT0.Add(30 * time.Minute)); len(wire) != 1 {
		t.Errorf("Export at +30m = %+v, want b's entry still kept", wire)
	}
}

// TestSiblingStore_ImportDropsDeadEntries: an entry that died between the save and the restore
// (the process was down past the longest breakpoint lifetime) is dropped on import too, not just
// on export.
func TestSiblingStore_ImportDropsDeadEntries(t *testing.T) {
	fwdA, bpsA := parsed(t, subagentBody("task A"))
	fwdB, bpsB := parsed(t, subagentBody("task B"))
	var s record.SiblingStore
	s.SharedWarm(rm("s1", pingT0), "b", 5*time.Minute, fwdB, bpsB, true)
	wire := s.Export(pingT0.Add(time.Minute))

	var s2 record.SiblingStore
	s2.Import(wire, pingT0.Add(2*time.Hour))
	if n := s2.Len(); n != 0 {
		t.Errorf("imported store holds %d entries, want 0 (the only entry was dead on import)", n)
	}
	// SharedWarm's own write (of a's entry) must not be confused with b's: b is still gone.
	if got := s2.SharedWarm(rm("s1", pingT0.Add(2*time.Hour+time.Minute)), "a", 5*time.Minute, fwdA, bpsA, true); got != nil {
		t.Errorf("SharedWarm after a dead import = %+v, want nil", *got)
	}
}

// TestHost_EnterSharedWarmOnlyWhenPinged: Host.end calls siblings.Enter for every request
// (accountant/host/record.SiblingStore.Enter, unlike this host's own former enter, has no want
// gate and always looks for a sibling), but f.SharedWarm must stay nil unless the request itself
// carries ping facts -- the library only reads SharedWarm then, and setting it on an unpinged
// request would wrongly feed a shared-warm credit into a request that never had a keep-alive
// rescue to reduce.
func TestHost_EnterSharedWarmOnlyWhenPinged(t *testing.T) {
	now := pingT0
	h := clockHost(t, &now)
	seen := factsSeen(h)
	bodyA, bodyB := subagentBody("task A"), subagentBody("task B")

	if _, ok := h.Compute(threadRequest(t, h, "b", bodyB, pipeline.InferenceExtension{InputTokens: 3, CacheWriteTokens: 2200})); !ok {
		t.Fatal("b, first request: no Result")
	}
	// a's request, inside b's TTL and on the same model: a sibling exists in the store, but a
	// never received a keep-alive ping, so f.SharedWarm must stay nil.
	now = pingT0.Add(2 * time.Minute)
	if _, ok := h.Compute(threadRequest(t, h, "a", bodyA, pipeline.InferenceExtension{InputTokens: 3, CacheWriteTokens: 2200})); !ok {
		t.Fatal("a, request: no Result")
	}
	got := seen()
	last := got[len(got)-1]
	if !last.LastPing.IsZero() {
		t.Fatal("setup: a's request unexpectedly carries ping facts")
	}
	if last.SharedWarm != nil {
		t.Errorf("EntryFacts.SharedWarm = %+v, want nil (a's request carries no ping facts)", *last.SharedWarm)
	}
}

// TestHost_ReleaseRejectedStatusForgetsTheSiblingEntry: Compute's release path forgets a
// request's own sibling entry only when the response was rejected (context-guru#1603); other
// skip reasons leave it, since the request still went upstream and most likely wrote the cache.
func TestHost_ReleaseRejectedStatusForgetsTheSiblingEntry(t *testing.T) {
	fwdB, bpsB := parsed(t, subagentBody("task B"))
	fwdA, bpsA := parsed(t, subagentBody("task A"))

	var h Host
	_, ref := h.siblings.Enter(rm("s1", pingT0), "b", 5*time.Minute, fwdB, bpsB, true)
	p := &pending{done: make(chan struct{}), siblingRef: ref}
	close(p.done)
	h.release(p, "rejected_status")
	if got := h.siblings.SharedWarm(rm("s1", pingT0.Add(time.Minute)), "a", 5*time.Minute, fwdA, bpsA, true); got != nil {
		t.Errorf("SharedWarm after a rejected release = %+v, want nil", *got)
	}
	if !h.dirty.Load() {
		t.Error("release did not mark the state dirty; the next periodic save would skip the forget")
	}
}

func TestHost_ReleaseOtherReasonsKeepTheSiblingEntry(t *testing.T) {
	fwdB, bpsB := parsed(t, subagentBody("task B"))
	fwdA, bpsA := parsed(t, subagentBody("task A"))

	var h Host
	_, ref := h.siblings.Enter(rm("s1", pingT0), "b", 5*time.Minute, fwdB, bpsB, true)
	p := &pending{done: make(chan struct{}), siblingRef: ref}
	close(p.done)
	h.release(p, "deferral_unplaced")
	if got := h.siblings.SharedWarm(rm("s1", pingT0.Add(time.Minute)), "a", 5*time.Minute, fwdA, bpsA, true); got == nil {
		t.Error("release with a reason other than rejected_status forgot the sibling entry")
	}
}

// TestHost_OverruleSibling_UsageDisprovesTheCredit: a's own usage shows it wrote the credited
// prefix itself (no read at all), which proves the sibling's write was not readable to it yet, so
// the credit is revoked (context-guru#1603).
func TestHost_OverruleSibling_UsageDisprovesTheCredit(t *testing.T) {
	fwdA, bpsA := parsed(t, subagentBody("task A"))
	fwdB, bpsB := parsed(t, subagentBody("task B"))
	warm := accountant.SharedWarmFrom(fwdA, []accountant.Sibling{{Body: fwdB, Breakpoints: bpsB}})
	if warm == nil {
		t.Fatal("setup: SharedWarmFrom found no shared prefix")
	}

	h := New(Options{})
	defer h.Close()
	req := h.trackers.BeginRequest(rm("s1", pingT0), fwdA, bpsA)
	p := &pending{
		req:       req,
		accThread: accountant.Thread{ID: "a"},
		fwdBody:   fwdA,
		fwdBPs:    bpsA,
		facts:     accountant.EntryFacts{SharedWarm: warm},
	}
	h.overruleSibling(p, accountant.Usage{Input: 3, CacheWrite: 2200})
	if p.facts.SharedWarm != nil {
		t.Errorf("SharedWarm after overrule = %+v, want nil (a's own write disproves the credit)", *p.facts.SharedWarm)
	}
}

// TestHost_OverruleSibling_KeepsTheCreditWhenThereIsNoWrite: a request that wrote nothing proves
// nothing against the credit (overruleSibling's own gate on usage.CacheWrite).
func TestHost_OverruleSibling_KeepsTheCreditWhenThereIsNoWrite(t *testing.T) {
	fwdA, bpsA := parsed(t, subagentBody("task A"))
	fwdB, bpsB := parsed(t, subagentBody("task B"))
	warm := accountant.SharedWarmFrom(fwdA, []accountant.Sibling{{Body: fwdB, Breakpoints: bpsB}})
	if warm == nil {
		t.Fatal("setup: SharedWarmFrom found no shared prefix")
	}

	h := New(Options{})
	defer h.Close()
	req := h.trackers.BeginRequest(rm("s1", pingT0), fwdA, bpsA)
	p := &pending{
		req:       req,
		accThread: accountant.Thread{ID: "a"},
		fwdBody:   fwdA,
		fwdBPs:    bpsA,
		facts:     accountant.EntryFacts{SharedWarm: warm},
	}
	h.overruleSibling(p, accountant.Usage{Input: 3, CacheRead: 2200})
	if p.facts.SharedWarm == nil {
		t.Error("overrule cleared a credit that a write-free usage could not disprove")
	}
}

// TestHost_OverruleSibling_RescueCoversTheWrittenPrefix: through the full Compute path, not just
// the EntryFacts field. b's own read at +6m would otherwise credit it as a's sibling for the
// shared system prefix (as in TestSharedWarm_SiblingPrefixLeftOutOfRescue). a's own usage then
// shows it WROTE that prefix itself, with only a 100-token cache read: the credited sibling's
// write was not actually readable to it. If overruleSibling's own req.EndRequest call were
// dropped, SharedWarm would stay set on the library's own record, the rescue would subtract the
// (much larger) shared-equivalent from a's 100-token read and go negative, and rescuedTokens
// would be 0 instead of reflecting that 100-token read.
func TestHost_OverruleSibling_RescueCoversTheWrittenPrefix(t *testing.T) {
	now := pingT0
	h := clockHost(t, &now)
	bodyA, bodyB := subagentBody("task A"), subagentBody("task B")

	if _, ok := h.Compute(threadRequest(t, h, "a", bodyA, pipeline.InferenceExtension{InputTokens: 3, CacheWriteTokens: 2200})); !ok {
		t.Fatal("a, first request: no Result")
	}
	if _, ok := h.Compute(threadRequest(t, h, "b", bodyB, pipeline.InferenceExtension{InputTokens: 3, CacheReadTokens: 1800, CacheWriteTokens: 400})); !ok {
		t.Fatal("b, first request: no Result")
	}
	ping := accountant.Ping{
		Session: "s1", ThreadID: "a", Model: "claude-sonnet-4-5", Host: "api.anthropic.com",
		Usage: accountant.CallUsage{Usage: accountant.Usage{Input: 1, CacheRead: 2200}, Output: 1},
		At:    pingT0.Add(4 * time.Minute), Window: pingT0,
	}
	if _, ok := h.Ping("s1", nil, "api.anthropic.com", ping, okInfo()); !ok {
		t.Fatal("ping refused")
	}
	now = pingT0.Add(6 * time.Minute)
	if _, ok := h.Compute(threadRequest(t, h, "b", bodyB, pipeline.InferenceExtension{InputTokens: 3, CacheReadTokens: 2200})); !ok {
		t.Fatal("b, second request: no Result")
	}

	now = pingT0.Add(8 * time.Minute)
	res, ok := h.Compute(threadRequest(t, h, "a", bodyA, pipeline.InferenceExtension{InputTokens: 3, CacheReadTokens: 100, CacheWriteTokens: 1800}))
	if !ok {
		t.Fatal("a, second request: no Result")
	}
	if n := rescuedTokens(res); n <= 0 {
		t.Errorf("rescue = %d tokens, want some credit for a's 100-token read (the overrule should have cleared the shared-warm credit before Compute ran)", n)
	}
}
