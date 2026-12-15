package contextguru

import (
	"strconv"
	"strings"
	"testing"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/components/offload"
	"github.com/rossoctl/cortex/core/pipeline"
)

// #2162: the contextguru plugin's apply.Opts literal (OnRequest) did not set CanKeepAlive, so
// ExtractSweep.registerPing always saw "no host hook means no keep-alive: keep nothing"
// (components/offload/extract_sweep_ping.go) and extract_llm_sweep never registered a ping
// candidate — on the context-guru proxy it made about 4% of the saving at ultrahigh.

// canSweepAtPing (renamed from canKeepAlive by issue #2190 item 7) mirrors
// keepalive.CanKeepAlive's own rule (pol.On(), then pol.WaitPlan gated on ToolSeen), with the
// keeper supplying ToolSeen, and adds the provider gate: Anthropic only. This test is about OUR
// plumbing: that an empty session, a nil keeper (keep-alive off), an off policy, or an OpenAI
// provider all read "cannot", the same as apply.Opts.CanKeepAlive == nil did before #2162 — so
// turning this ON must not change behavior for a thread the policy would never have pinged
// anyway.
func TestCanSweepAtPing(t *testing.T) {
	off := configured(t, `{"engine": {"cache": {"strategy": "none"}}}`)
	if off.keeper != nil {
		t.Fatal("setup: keep-alive is on")
	}
	if off.canSweepAtPing("s1", "", bschemas.Anthropic) {
		t.Error("keep-alive off (nil keeper): canSweepAtPing = true, want false")
	}

	// keepalive_wait_plan: false, so this isolates #2162's wiring from the per-wait plan's own
	// "no tool call seen yet" gate (#858), which TestOnRequest_ExtractLLMSweepRegistersAPingCandidate_Issue2162
	// does not drive a tool call either.
	on := configured(t, `{"engine": {"cache": {"strategy": "auto", "keepalive_wait_plan": false}}}`)
	if on.keeper == nil || !on.kaPol.On() {
		t.Fatal("setup: keep-alive is off")
	}
	if on.canSweepAtPing("", "", bschemas.Anthropic) {
		t.Error(`canSweepAtPing("", "", Anthropic) = true, want false — no session means no entry to ping`)
	}
	if !on.canSweepAtPing("s1", "", bschemas.Anthropic) {
		t.Error(`canSweepAtPing("s1", "", Anthropic) = false, want true — keep-alive is on and the wait plan is off`)
	}
	// Issue #2190 item 7: the sweep's question is Anthropic only. Before the rename a component
	// read yes for an OpenAI thread too, and kept a conversation copy the sweep never used.
	if on.canSweepAtPing("s1", "", bschemas.OpenAI) {
		t.Error(`canSweepAtPing("s1", "", OpenAI) = true, want false — the sweep's question is Anthropic only`)
	}
}

// canSweepAtPing resolves the shared kill switch (keepAliveDisabled -> keepalive.Disabled, the
// CONTEXT_GURU_KEEPALIVE variable) and refuses the sweep when it is on, as the proxy does
// (accountant#150 Track B2). Cortex never pinged with the switch on (keepalive.Keeper.Start
// returns at once), so the gate only stops the sweep from holding copies for pings that never
// come. This toggles ONLY the kill switch between the two asserts, so the test fails if the gate
// is dropped: with it off the sweep is allowed, with it on the sweep is refused.
func TestCanSweepAtPingRefusesWhenKillSwitchOn(t *testing.T) {
	on := configured(t, `{"engine": {"cache": {"strategy": "auto", "keepalive_wait_plan": false}}}`)
	if on.keeper == nil || !on.kaPol.On() {
		t.Fatal("setup: keep-alive is off")
	}
	// Kill switch off (unset): the baseline, allowed as before this change.
	t.Setenv("CONTEXT_GURU_KEEPALIVE", "")
	if !on.canSweepAtPing("s1", "", bschemas.Anthropic) {
		t.Fatal("kill switch off: canSweepAtPing = false, want true")
	}
	// Kill switch on: refused. This is the new SweepAtPingInput.KillSwitchOn gate.
	t.Setenv("CONTEXT_GURU_KEEPALIVE", "off")
	if on.canSweepAtPing("s1", "", bschemas.Anthropic) {
		t.Fatal("kill switch on: canSweepAtPing = true, want false (the new kill-switch gate was not applied)")
	}
}

// The regression: before #2162's fix, apply.Opts.CanKeepAlive was never set, so no request —
// however large its droppable tool output — ever registered a sweep ping candidate. This drives
// a real request through OnRequest, the same call the proxy's equivalent makes, and checks the
// library's own public record of what the sweep did (offload.SweepPingSubstitute), the same
// check context-guru's own tests use (e.g. TestTheQuestionIsAskedAtThePingAndNotInTheRequest).
func TestOnRequest_ExtractLLMSweepRegistersAPingCandidate_Issue2162(t *testing.T) {
	cfg := `{"context_window":{"model_info":"off"},"engine":{"pipeline":["extract_llm_sweep"],` +
		`"cache":{"strategy":"auto","keepalive_wait_plan":false},` +
		`"components":{"extract_llm_sweep":{"min_tokens":50}}}}`
	p := configured(t, cfg)
	if p.keeper == nil {
		t.Fatal("setup: no keeper built; keep-alive must be on for this regression to mean anything")
	}

	pctx := anthropicPctx("gw", pipeline.AgentRoleMain)
	pctx.Headers.Set("Anthropic-Version", "2023-06-01")
	bigOutput := strings.Repeat("candidate output line, long enough to be worth dropping later.\n", 200)
	pctx.Body = []byte(`{"model":"claude-sonnet-5","messages":[` +
		`{"role":"user","content":"do the thing"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"tu1","name":"Read","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu1","content":` +
		strconv.Quote(bigOutput) + `}]}]}`)

	invokeReq(p, pctx)

	session := engineKey(pctx)
	if session == "" {
		t.Fatal("setup: OnRequest did not resolve an engine session")
	}
	t.Cleanup(func() { offload.ClearKeepAliveCandidate(session) })

	if _, _, reason, ok := offload.SweepPingSubstitute(session); !ok {
		t.Fatalf("extract_llm_sweep did not register a ping candidate (reason=%q) — #2162: "+
			"apply.Opts.CanKeepAlive must be wired for the sweep to ever fire on Cortex", reason)
	}
}
