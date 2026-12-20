package contextguru

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/plugins"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
)

// boolAttr gives r's bool attribute at key, and whether it was present at all -- same pattern as
// stringAttr (events_facts_test.go), just for a bool-valued attribute such as cg.ka.held.
func boolAttr(r log.Record, key string) (bool, bool) {
	got, ok := false, false
	r.WalkAttributes(func(kv attribute.KeyValue) bool {
		if string(kv.Key) == key {
			got, ok = kv.Value.AsBool(), true
		}
		return true
	})
	return got, ok
}

// TestFinish_CGKAReachesTheEmittedEvent is the regression test for the must-fix review finding
// on PR rossoctl/cortex#2549 round 2: "cg.ka.* is still always absent from accountant.request".
//
// fillKeeperFacts (events_facts.go) fills cg.ka.* on the SAME *events.CGEngineFacts pointer
// inferenceparser's emitRequestEvent reads back, but it only runs from THIS plugin's own
// OnFinish, because the keeper's wait plan (held/strategy/wait_cause) is only decided there,
// strictly after the response pass (Record/Entry, both called from OnFinish). inferenceparser
// used to build and send the accountant.request event synchronously on the response pass
// (settleCost -> accountant -> emitRequestEvent), before context-guru's OnFinish had any chance
// to run -- so HostFacts.CG.KA was nil on every wire record, no matter what the keeper decided.
//
// The fix (core/plugins/inferenceparser/accounting.go, hooks.go) defers the emit itself to
// inferenceparser's own OnFinish, relying on pipeline.RunFinish's LIFO order: context-guru
// declares RequiresAny: inference-parser, so inference-parser's OnRequest dispatches at a lower
// index and context-guru's at a higher one, and OnFinish runs LIFO over that dispatched order --
// so context-guru's OnFinish (and so fillKeeperFacts) always completes before inference-parser's.
//
// This test drives a request through the REAL hooks a listener would call -- pipe.Run,
// pipe.RunResponse, pipe.RunResponseFrame, pipe.RunFinish, exactly as runFinishedAnthropicRequest
// (build_test.go) already does for TestBuild_KeepAliveThroughPipeline -- with a real
// accounting.Host and a real events.Emitter wired into the built pipeline via
// plugins.BuildWithDeps (not by calling Emitter.Request or fillKeeperFacts directly), and asserts
// cg.ka.held actually reaches the record the Emitter received.
func TestFinish_CGKAReachesTheEmittedEvent(t *testing.T) {
	h := accounting.New(accounting.Options{})
	t.Cleanup(func() { _ = h.Close() })

	emitter, logger := testEventsEmitter(t)

	entries := []config.PluginEntry{
		{Name: "inference-parser"},
		// keepalive_min_prefix_tokens: 1 so the Anthropic response's 48,000 cache-read tokens
		// (anthropicMessagesResponse, build_test.go) clear the keeper's hold threshold on the
		// very first request, same as TestBuild_KeepAliveThroughPipeline.
		{Name: "context-guru", Config: json.RawMessage(`{"engine": {"cache": {"keepalive": true, "keepalive_min_prefix_tokens": 1, "keepalive_wait_plan": false}}}`)},
	}
	pipe, err := plugins.BuildWithDeps(entries, plugins.Deps{Accounting: h, Events: emitter})
	if err != nil {
		t.Fatalf("BuildWithDeps: %v", err)
	}

	var cg *ContextGuru
	for _, pl := range pipe.Plugins() {
		if g, ok := unwrapConfigured(pl).(*ContextGuru); ok {
			cg = g
		}
	}
	if cg == nil || cg.keeper == nil {
		t.Fatal("context-guru with a keeper not found in the built pipeline")
	}

	ctx := context.Background()
	if err := pipe.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer pipe.Stop(ctx)

	// As in TestBuild_KeepAliveThroughPipeline: the first finished request establishes the
	// thread, and the second is the one the keeper actually holds (one live entry after it).
	// The record this test asserts on is the SECOND request's own accountant.request event --
	// the one whose OnFinish decided the hold fillKeeperFacts then reads back.
	runFinishedAnthropicRequest(t, pipe, "s-ka-order")
	runFinishedAnthropicRequest(t, pipe, "s-ka-order")

	if keys := cg.keeper.LiveSessionKeys(); len(keys) != 1 {
		t.Fatalf("expected 1 live keep-alive entry after two finished requests, got %d (%v)", len(keys), keys)
	}

	var req *log.Record
	for i := len(logger.records) - 1; i >= 0; i-- {
		if logger.records[i].EventName() == "accountant.request" {
			req = &logger.records[i]
			break
		}
	}
	if req == nil {
		t.Fatalf("Emitter got no accountant.request record (got %d records total)", len(logger.records))
	}

	// The regression: before the fix this attribute was always absent, because
	// HostFacts.CG.KA was nil at the moment emitRequestEvent ran (fillKeeperFacts had not run
	// yet). It must now be present, and the keeper must have decided to hold this thread's
	// credential (the cache-read usage clears keepalive_min_prefix_tokens: 1).
	held, ok := boolAttr(*req, "cg.ka.held")
	if !ok {
		t.Fatal("cg.ka.held is absent from the accountant.request record, want present: " +
			"context-guru's OnFinish (fillKeeperFacts) must run before inference-parser's OnFinish emits the event")
	}
	if !held {
		t.Error("cg.ka.held = false, want true: keepalive_min_prefix_tokens: 1 should let the keeper hold this thread")
	}

	// Sanity: some OTHER cg.* field, built eagerly in OnRequest (buildCGEngineFacts), was never
	// at risk and should also be present -- confirms this is specifically a cg.ka.* gap, not cg.*
	// wholesale going missing.
	if !hasAttr(*req, "cg.mode") {
		t.Error("cg.mode is absent, want present: buildCGEngineFacts runs in OnRequest and was never at risk")
	}
}
