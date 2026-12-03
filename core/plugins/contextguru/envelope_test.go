package contextguru

import (
	"context"
	"strings"
	"testing"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/pipeline"
)

// rewriter stands in for the plugin's OnRequest: it reports a hand-built apply.Result through
// reportResult, as the plugin does, and forwards its body. The engine is not run: its store would
// make a second run see different state, and these tests are about the envelope, which apply
// changes without an op.
type rewriter struct {
	res apply.Result
}

func (r *rewriter) Name() string { return "context-guru" }
func (r *rewriter) Capabilities() pipeline.PluginCapabilities {
	return pipeline.PluginCapabilities{WritesRequestBody: true}
}
func (r *rewriter) OnRequest(_ context.Context, pctx *pipeline.Context) pipeline.Action {
	if out, changed, ops := reportResult(pctx, r.res, nil); changed {
		applied := pctx.SetBody(out)
		stampDryRun(ops, !applied)
		pctx.ReportOps(ops...)
	}
	return pipeline.Action{Type: pipeline.Continue}
}
func (r *rewriter) OnResponse(context.Context, *pipeline.Context) pipeline.Action {
	return pipeline.Action{Type: pipeline.Continue}
}

var (
	bigTool   = `{"name":"Big","description":"` + strings.Repeat("x", 4000) + `","input_schema":{"type":"object"}}`
	smallTool = `{"name":"Read","description":"read a file","input_schema":{"type":"object"}}`
	convo     = `[{"role":"user","content":[{"type":"text","text":"hi` + strings.Repeat(" lorem ipsum dolor", 400) +
		`","cache_control":{"type":"ephemeral"}}]}]`
	// OpenAI chat tools, where the name is nested in function.name rather than top-level — see
	// TestEnvelope_ChatToolRemovalMatchesByNestedFunctionName.
	bigChatTool   = `{"type":"function","function":{"name":"Big","description":"` + strings.Repeat("x", 4000) + `","parameters":{"type":"object"}}}`
	smallChatTool = `{"type":"function","function":{"name":"Read","description":"read a file","parameters":{"type":"object"}}}`
)

func body(tools, system string) []byte {
	return []byte(`{"model":"claude-sonnet-4-5","max_tokens":10,"tools":[` + tools + `],"system":` + system +
		`,"messages":` + convo + `}`)
}

// priced runs client -> forwarded through a Host, a cold first request, and returns the Result
// and the ops reported.
func priced(t *testing.T, client, forwarded []byte) (accountant.Result, []accountant.Operation) {
	t.Helper()
	h := accounting.New(accounting.Options{})
	t.Cleanup(func() { _ = h.Close() })
	pipe, err := pipeline.New([]pipeline.Plugin{&rewriter{res: apply.Result{Body: forwarded, Changed: true}}},
		pipeline.WithAccountant(h))
	if err != nil {
		t.Fatal(err)
	}
	pctx := &pipeline.Context{Host: "api.anthropic.com", Path: "/v1/messages", Method: "POST", Body: client, SessionID: "s1"}
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "claude-sonnet-4-5"}
	if act := pipe.Run(context.Background(), pctx); act.Type != pipeline.Continue {
		t.Fatalf("action = %v", act.Type)
	}
	ops := pctx.ReportedOps()
	pctx.StatusCode = 200
	pctx.Extensions.Inference.InputTokens = 3
	pctx.Extensions.Inference.CacheWriteTokens = len(forwarded) / 4
	res, ok := h.Compute(pctx)
	if !ok {
		t.Fatal("Compute returned no Result")
	}
	return res, ops
}

func noSumFailure(t *testing.T, res accountant.Result) {
	t.Helper()
	for _, c := range res.Checks {
		if c.Check == accountant.CheckSum {
			t.Errorf("sum check failed: %s", c.Detail)
		}
	}
	// A request-level penalty_unknown (empty OpID) is the library's cold-start caution about the
	// boundary on a thread with no history, not an envelope matter; an op of its own must not be
	// unpriced.
	for _, u := range res.Unpriced {
		if u.OpID != "" {
			t.Errorf("op %s unpriced: %s", u.OpID, u.Reason)
		}
	}
}

// A system block count change is a change this reporter cannot explain (context-guru no longer
// splits a system block; see cg:cachesplit: removal, cortex#2198): envelopeOps returns nil for the
// system section's change, and the sum check sends the request to the no-saving fallback, as for
// any unexplained change.
func TestSystemOps_CountChangeReturnsNil(t *testing.T) {
	client := body(smallTool, `["a"]`)
	forwarded := body(smallTool, `["a1","a2"]`)
	if got := envelopeOps(client, forwarded); got != nil {
		t.Fatalf("ops = %+v, want nil", got)
	}
}

// toolfilter drops declarations and reports no op: one removal op covers them.
func TestEnvelope_ToolfilterIsReportedAndPriced(t *testing.T) {
	system := `"be brief"`
	client := body(bigTool+`,`+smallTool, system)
	forwarded := body(smallTool, system)
	res, ops := priced(t, client, forwarded)
	if len(ops) != 1 || ops[0].Operator != "context-guru.toolfilter" || !strings.HasPrefix(ops[0].ChangeID, "cg:toolfilter:decl-removed:") ||
		ops[0].SizeBefore.Bytes != len(bigTool) || ops[0].SizeAfter.Bytes != 0 {
		t.Fatalf("ops = %+v, want one context-guru.toolfilter removal of Big", ops)
	}
	noSumFailure(t, res)
	var saved bool
	for _, op := range res.Ops {
		if op.Operator == "context-guru.toolfilter" && !op.Saved.IsZero() {
			saved = true
		}
	}
	if !saved {
		t.Errorf("the removal saved nothing: %+v", res.Ops)
	}
}

// toolsOps matches a removed OpenAI chat tool by its function.name, not just a top-level "name":
// on the chat wire a tool is {"type":"function","function":{"name":...}}, so reading only "name"
// treats every chat tool as unnamed, a removal among them can't be placed, and the request falls
// back to the no-saving path (review finding).
func TestEnvelope_ChatToolRemovalMatchesByNestedFunctionName(t *testing.T) {
	system := `"be brief"`
	client := body(bigChatTool+`,`+smallChatTool, system)
	forwarded := body(smallChatTool, system)
	res, ops := priced(t, client, forwarded)
	if len(ops) != 1 || ops[0].Operator != "context-guru.toolfilter" || !strings.HasPrefix(ops[0].ChangeID, "cg:toolfilter:decl-removed:") ||
		ops[0].SizeBefore.Bytes != len(bigChatTool) || ops[0].SizeAfter.Bytes != 0 {
		t.Fatalf("ops = %+v, want one context-guru.toolfilter removal of the chat-shaped Big tool", ops)
	}
	noSumFailure(t, res)
}

// A request on which only messages changed has no envelope op: the engine's own ops cover it.
func TestEnvelope_MessagesOnlyChangeReportsNoEnvelopeOp(t *testing.T) {
	client := body(smallTool, `"be brief"`)
	forwarded := []byte(strings.Replace(string(client), " lorem ipsum dolor", "", 50))
	if got := envelopeOps(client, forwarded); len(got) != 0 {
		t.Errorf("envelopeOps = %+v, want none", got)
	}
	// Nor for a body with no conversation, which the accountant does not record.
	if got := envelopeOps([]byte(`{"tools":[`+bigTool+`]}`), []byte(`{"tools":[]}`)); got != nil {
		t.Errorf("no messages: envelopeOps = %+v, want nil", got)
	}
}

// A top-level cache_control relabel to 1h (automatic caching) moves no section bytes, so neither
// toolsOps nor systemOps ever saw it: the plugin's old hand-written reporter (this file, before
// this port) had no code path that read the body's root cache_control at all, so this change went
// unreported and the sum check never booked the 1h premium for it (rossoctl/cortex#2278).
// wire.EnvelopeOps' rootTTLOps closes that gap; this pins the fixed behavior.
func TestEnvelope_RootCacheControlRelabelBooksHeadTTL(t *testing.T) {
	sys := `[{"type":"text","text":"sys"}]`
	client := []byte(`{"cache_control":{"type":"ephemeral"},"system":` + sys + `,"messages":` + string(convo) + `}`)
	forwarded := []byte(`{"cache_control":{"type":"ephemeral","ttl":"1h"},"system":` + sys + `,"messages":` + string(convo) + `}`)
	ops := envelopeOps(client, forwarded)
	if len(ops) != 1 {
		t.Fatalf("ops = %+v, want one headttl op for the root relabel", ops)
	}
	if ops[0].Operator != "context-guru.headttl" || ops[0].At.Section != accountant.SectionSystem || ops[0].At.Index != 0 {
		t.Errorf("root relabel op = %+v", ops[0])
	}
	if !strings.HasPrefix(ops[0].ChangeID, "headttl:root:") {
		t.Errorf("root relabel ChangeID = %q, want the headttl:root: prefix (not namespaced by cg:, same on every host)", ops[0].ChangeID)
	}
}

// Two system blocks with the same text (but different in-place changes) must keep two ChangeIDs:
// the plugin's old hand-written reporter hashed only the text ("headttl:"+hash(text) for a
// relabel, "system-rewritten:"+hash(text) for any other in-place edit), with no block index, so
// two blocks with identical starting text collided on the same ChangeID. wire.EnvelopeOps keys
// both forms by the block's own index (found during context-guru#1622's review); this pins the
// fixed, collision-free behavior for Cortex too.
func TestEnvelope_RepeatedSystemBlockTextKeepsDistinctChangeIDs(t *testing.T) {
	same := `{"type":"text","text":"dup","cache_control":{"type":"ephemeral"}}`
	relabelled := `{"type":"text","text":"dup","cache_control":{"type":"ephemeral","ttl":"1h"}}`
	rewritten := `{"type":"text","text":"dup2"}`
	client := []byte(`{"system":[` + same + `,` + same + `],"messages":` + string(convo) + `}`)
	forwarded := []byte(`{"system":[` + relabelled + `,` + rewritten + `],"messages":` + string(convo) + `}`)
	ops := envelopeOps(client, forwarded)
	if len(ops) != 2 {
		t.Fatalf("ops = %+v, want a headttl relabel at index 0 and a toolfilter rewrite at index 1", ops)
	}
	byIdx := map[int]accountant.Operation{}
	for _, op := range ops {
		byIdx[op.At.Index] = op
	}
	relabel, rewrite := byIdx[0], byIdx[1]
	if relabel.Operator != "context-guru.headttl" {
		t.Errorf("index 0 op = %+v, want headttl", relabel)
	}
	if rewrite.Operator != "context-guru.toolfilter" {
		t.Errorf("index 1 op = %+v, want toolfilter", rewrite)
	}
	if relabel.ChangeID == rewrite.ChangeID {
		t.Errorf("both blocks started with the same text and got the same ChangeID (%q): a collision the old reporter had, now must not", relabel.ChangeID)
	}
	if !strings.Contains(relabel.ChangeID, "headttl:0:") {
		t.Errorf("relabel ChangeID = %q, want the block index (0) in it", relabel.ChangeID)
	}
	if !strings.Contains(rewrite.ChangeID, "system-rewritten:1:") {
		t.Errorf("rewrite ChangeID = %q, want the block index (1) in it", rewrite.ChangeID)
	}
}

// A declaration rewritten in place is a toolschema op at its input index; an added one is a rewrite
// from nothing at its output index, owned by expand when it is expand's tool.
func TestEnvelope_RewrittenAndAddedDeclarations(t *testing.T) {
	short := `{"name":"Big","description":"x","input_schema":{"type":"object"}}`
	exp := `{"name":"context_guru_expand","description":"expand","input_schema":{"type":"object"}}`
	ops := envelopeOps(body(bigTool, `"s"`), body(short+`,`+exp, `"s"`))
	if len(ops) != 2 {
		t.Fatalf("ops = %+v, want a rewrite and an addition", ops)
	}
	if ops[0].Operator != "context-guru.toolschema" || ops[0].SizeBefore.Bytes != len(bigTool) || ops[0].SizeAfter.Bytes != len(short) {
		t.Errorf("rewrite = %+v", ops[0])
	}
	if ops[1].Operator != "context-guru.expand" || ops[1].SizeBefore.Bytes != 0 || ops[1].SizeAfter.Bytes != len(exp) || ops[1].At.Index != 1 {
		t.Errorf("addition = %+v", ops[1])
	}
}
