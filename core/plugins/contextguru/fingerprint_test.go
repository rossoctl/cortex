package contextguru

import (
	"context"
	"hash/fnv"
	"strconv"
	"strings"
	"testing"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/accounting/wire"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/tidwall/gjson"
)

// Option B (accountant#200): the operations Cortex reports carry the hash of the item before and after the
// change, and the accountant checks a carried change against the bytes that went out. These tests run the
// real accounting host, with the real wire parse, over real JSON bodies.

// withFingerprints sets the process switch for one test and puts it back.
func withFingerprints(t *testing.T, on bool) {
	t.Helper()
	was := accwire.FingerprintsOn()
	accwire.SetFingerprints(on)
	t.Cleanup(func() { accwire.SetFingerprints(was) })
}

const (
	markEph = `,"cache_control":{"type":"ephemeral"}`
	mark1h  = `,"cache_control":{"type":"ephemeral","ttl":"1h"}`
)

// textMsg is one user message with one text block, and the block's cache mark (markEph, mark1h or "").
func textMsg(text, mark string) string {
	return `{"role":"user","content":[{"type":"text","text":"` + text + `"` + mark + `}]}`
}

func convoOf(msgs ...string) string { return `[` + strings.Join(msgs, ",") + `]` }

func bodyOf(messages string) []byte {
	return []byte(`{"model":"claude-sonnet-4-5","max_tokens":10,"tools":[` + smallTool + `],"system":"be brief","messages":` + messages + `}`)
}

// rewriteOp is an in-place change of message i, from the item "before" to "after", as apply reports one:
// the sizes are wire sizes and the fingerprint (when the switch is on) is of the item's bytes.
func rewriteOp(operator, id string, i int, before, after string) accountant.Operation {
	op := accountant.Operation{
		Kind: accountant.KindRewrite, Operator: accwire.Operator(operator), ChangeID: id,
		At:         accountant.Position{Section: accountant.SectionMessages, Index: i},
		SizeBefore: accountant.Size{Bytes: len(before)}, SizeAfter: accountant.Size{Bytes: len(after)},
	}
	accwire.SetFingerprint(&op, []byte(before), []byte(after))
	return op
}

// relabelOp is the head relabel of message i to 1h, as apply's relabelOps reports it.
func relabelOp(i int, before, after string) accountant.Operation {
	op := rewriteOp("headttl", "headttl:"+gjson.Get(before, "content.0.text").String()[:8], i, before, after)
	accwire.SetRelabel(&op, "1h", []byte(before), []byte(after))
	return op
}

// step is one request: the client body, the body forwarded, and the ops the engine reports for it.
type step struct {
	client, forwarded []byte
	ops               []accountant.Operation
	tier              string // "1h" or "5m": the usage is sized from the body and writes at that tier. "" is the default usage
}

// runThread plays the steps as consecutive requests of one thread through the real accounting host. It
// returns the result of each.
func runThread(t *testing.T, steps ...step) []accountant.Result {
	t.Helper()
	h := accounting.New(accounting.Options{})
	t.Cleanup(func() { _ = h.Close() })
	var out []accountant.Result
	for i, st := range steps {
		res := apply.Result{Body: st.forwarded, Changed: true}
		res.Trace.Ops = st.ops
		pipe, err := pipeline.New([]pipeline.Plugin{&rewriter{res: res}}, pipeline.WithAccountant(h))
		if err != nil {
			t.Fatal(err)
		}
		pctx := &pipeline.Context{Host: "api.anthropic.com", Path: "/v1/messages", Method: "POST", Body: st.client, SessionID: "s1"}
		pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "claude-sonnet-4-5"}
		if act := pipe.Run(context.Background(), pctx); act.Type != pipeline.Continue {
			t.Fatalf("request %d: action = %v", i+1, act.Type)
		}
		pctx.StatusCode = 200
		in := pctx.Extensions.Inference
		in.InputTokens = 3
		if i == 0 {
			in.CacheWriteTokens = len(st.forwarded) / 4
		} else {
			in.CacheReadTokens = len(steps[i-1].forwarded) / 4
			in.CacheWriteTokens = 500
		}
		if st.tier != "" {
			// Usage that fits the body: on request 1 the whole body is written. After that, a quarter of it is
			// written and the rest is read.
			w := len(st.forwarded) / 4
			if i > 0 {
				prev := len(steps[i-1].forwarded) / 4
				if w > prev { // the conversation grew: the new tail is written, the rest is read
					in.CacheReadTokens = prev
					w -= prev
				} else {
					w /= 4
					in.CacheReadTokens = prev - w
				}
			}
			in.CacheWriteTokens = w
			if st.tier == "1h" {
				in.CacheWrite1hTokens = w
			}
		}
		r, ok := h.Compute(pctx)
		if !ok {
			t.Fatalf("request %d: Compute returned no Result", i+1)
		}
		out = append(out, r)
	}
	return out
}

// sumCheck is the detail of the sum check's failure on r, or "" when it passed.
func sumCheck(r accountant.Result) string {
	for _, c := range r.Checks {
		if c.Check == accountant.CheckSum {
			return c.Detail
		}
	}
	return ""
}

// sameSizeTakeOver is the shape the fingerprints fix, on one message: two operators rewrite it on two
// requests, to the same size and to other bytes.
//
//	request 1: searchfold shrinks c (op x).
//	request 2: toolfilter shrinks c to the same size, with other bytes (op z). Nothing reports x again.
//
// Without fingerprints the accountant sees the size of x's output at c and keeps x, beside z. The sum check
// then counts the shrink twice and the request books no saving. With them it sees that c no longer has x's
// output, and ends x.
func sameSizeTakeOver() []step {
	long := strings.Repeat("x", 4000)
	a := textMsg("a-"+long[:400], "")
	c0, cx, cz := "c0-"+long, "cx-"+long[:2500], "cz-"+long[:2500]
	client := bodyOf(convoOf(a, textMsg(c0, markEph)))
	x := rewriteOp("searchfold", "sf:x", 1, textMsg(c0, markEph), textMsg(cx, markEph))
	z := rewriteOp("toolfilter", "tf:z", 1, textMsg(c0, markEph), textMsg(cz, markEph))
	return []step{
		{client, bodyOf(convoOf(a, textMsg(cx, markEph))), []accountant.Operation{x}, ""},
		{client, bodyOf(convoOf(a, textMsg(cz, markEph))), []accountant.Operation{z}, ""},
	}
}

// With fingerprints on, the request passes the sum check. With them off (CG_FINGERPRINTS=off) it fails with
// check_sum and books no saving. That shows what the fingerprints change.
func TestFingerprints_SameSizeTakeOverPassesTheSumCheckOnlyWithThem(t *testing.T) {
	for _, tc := range []struct {
		name string
		on   bool
	}{{"fingerprints on", true}, {"fingerprints off", false}} {
		t.Run(tc.name, func(t *testing.T) {
			withFingerprints(t, tc.on)
			res := runThread(t, sameSizeTakeOver()...)
			if d := sumCheck(res[0]); d != "" {
				t.Fatalf("request 1: sum check failed: %s", d)
			}
			d := sumCheck(res[1])
			switch {
			case tc.on && d != "":
				t.Errorf("request 2: sum check failed with fingerprints on: %s", d)
			case !tc.on && !strings.Contains(d, "section=messages"):
				t.Errorf("request 2: the sum check passed with fingerprints off, want the old failure. checks = %+v", res[1].Checks)
			}
			if tc.on && res[1].ActiveOps != 1 {
				t.Errorf("request 2: ActiveOps = %d, want 1 (x ended, z stays)", res[1].ActiveOps)
			}
		})
	}
}

// toolBody is a request with one tool, whose mark asks for ttl.
func toolBody(ttl string) []byte {
	tool := `{"name":"T","description":"` + strings.Repeat("d", 300) + `","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral","ttl":"` + ttl + `"}}`
	return body(tool, `"s"`)
}

// Cortex's own envelope builder (accwire, not a copy of it) reports the relabel of a tool's mark to 1h, with
// SetsTTL. A "5m" mark and a "1h" mark have the same size, so the size rules cannot see the relabel stop. When
// the host stops it, the accountant ends the change with fingerprints.
//
// The envelope reporter is the accountant's host/wire.EnvelopeOps (accrec.EnvelopeOpsFor), the same one the
// context-guru proxy calls. It always carries the fingerprints: CG_FINGERPRINTS=off does not reach it. So the
// relabel ends with the switch off too. The switch still turns off the fingerprints of the operations apply
// reports (see TestFingerprints_SameSizeTakeOverPassesTheSumCheckOnlyWithThem).
func TestFingerprints_StoppedToolRelabelEndsOnlyWithThem(t *testing.T) {
	for _, tc := range []struct {
		name       string
		on         bool
		wantActive int
	}{{"fingerprints on", true, 0}, {"fingerprints off", false, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			withFingerprints(t, tc.on)
			client := toolBody("5m")
			res := runThread(t,
				step{client, toolBody("1h"), nil, ""}, // request 1: the host relabels the tool's mark to 1h
				step{client, client, nil, ""},         // request 2: the host stops
				step{client, client, nil, ""},
			)
			if res[0].ActiveOps != 1 {
				t.Fatalf("request 1: ActiveOps = %d, want the relabel", res[0].ActiveOps)
			}
			if got := res[2].ActiveOps; got != tc.wantActive {
				t.Errorf("request 3: ActiveOps = %d, want %d. The host stopped the relabel on request 2.", got, tc.wantActive)
			}
		})
	}
}

// itemsOf is the PosHash.Item of every position of body, as the accounting host builds it (the wire parse).
func itemsOf(t *testing.T, body []byte) accountant.Body {
	t.Helper()
	b, _, err := wire.ParseCounted(wire.FormatAnthropic, body, nil)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// at is the Item at a position of b.
func at(b accountant.Body, p accountant.Position) uint64 {
	start := map[accountant.Section]int{accountant.SectionTools: 0, accountant.SectionSystem: 1, accountant.SectionMessages: 2}[p.Section]
	return b.Pos[b.Start[start]+p.Index].Item
}

// Each builder sets its fingerprint, and the hash is the Item that Cortex's own wire parse keeps for the same
// item. A mark on the item, and a removal, are both covered.
func TestEnvelopeOps_CarryTheFingerprint(t *testing.T) {
	withFingerprints(t, true)
	mark := `,"cache_control":{"type":"ephemeral"}`
	mark1 := `,"cache_control":{"type":"ephemeral","ttl":"1h"}`
	tool := func(name, desc, m string) string {
		return `{"name":"` + name + `","description":"` + desc + `","input_schema":{"type":"object"}` + m + `}`
	}
	sys := func(text, m string) string { return `{"type":"text","text":"` + text + `"` + m + `}` }
	client := body(tool("keep", "k", mark)+","+tool("gone", "g", "")+","+tool("edit", "before", ""),
		`[`+sys("head", mark)+`,`+sys("tail", "")+`]`)
	forwarded := body(tool("keep", "k", mark1)+","+tool("edit", "after", ""),
		`[`+sys("head", mark1)+`,`+sys("tail edited", "")+`]`)
	cb, fb := itemsOf(t, client), itemsOf(t, forwarded)

	ops := envelopeOps(client, forwarded)
	var relabels, rewrites, removals int
	for _, o := range ops {
		switch {
		case o.SizeAfter.Bytes == 0 && o.SizeBefore.Bytes > 0: // the removal of "gone"
			removals++
			if o.BeforeHash != 0 || o.AfterHash != 0 || o.SetsTTL != "" {
				t.Errorf("removal carries a fingerprint: %+v", o)
			}
		case o.Operator == accwire.Operator(accwire.OpHeadTTL):
			relabels++
			// The relabel changes the mark only: equal hashes, and the item of the forwarded body.
			if o.SetsTTL != "1h" || o.BeforeHash == 0 || o.BeforeHash != o.AfterHash || o.AfterHash != at(fb, o.At) {
				t.Errorf("relabel at %+v = %+v, want SetsTTL 1h and hash %x", o.At, o, at(fb, o.At))
			}
		default:
			rewrites++
			if o.SetsTTL != "" || o.BeforeHash != at(cb, o.At) || o.AfterHash == 0 || o.BeforeHash == o.AfterHash {
				t.Errorf("rewrite at %+v = %+v, want before %x", o.At, o, at(cb, o.At))
			}
		}
	}
	if relabels != 2 || rewrites < 2 || removals != 1 {
		t.Errorf("relabels %d (want 2: tool and system), rewrites %d (want 2: tool and system), removals %d (want 1): %+v", relabels, rewrites, removals, ops)
	}
}

// The hash of an item here (accwire.ItemHashOf, MessageHashOf: what an operation carries) is the Item of Cortex's
// own wire parse, for each kind of cache mark. The two come from one stripper (the accountant's
// host/wire.WithoutCacheMarks). If Cortex kept its own copy, a Bedrock cachePoint block would give two hashes for
// one item, and the fingerprint rule would never match.
func TestWireParseAndFingerprintHashAreOneStripper(t *testing.T) {
	body := []byte(`{"tools":[{"name":"a","cache_control":{"type":"ephemeral"}},{"name":"b","input_schema":{"properties":{"cache_control":{"type":"string"}}}}],` +
		`"system":[{"type":"text","text":"s","cache_control":{"type":"ephemeral","ttl":"1h"}},{"type":"text","text":"t","cachePoint":{"type":"default"}}],` +
		`"messages":[{"role":"user","content":"plain"},` +
		`{"role":"user","content":[{"type":"text","text":"x","cache_control":{"type":"ephemeral"}}],"cache_control":{"type":"ephemeral"}},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":[{"type":"text","text":"y","cache_control":{"type":"ephemeral"}}]}]},` +
		`{"role":"assistant","content":[{"type":"text","text":"z"},{"cachePoint":{"type":"default"}}]}]}`)
	b := itemsOf(t, body)
	i := 0
	for si, sec := range []string{"tools", "system", "messages"} {
		for _, el := range gjson.GetBytes(body, sec).Array() {
			got := accwire.ItemHashOf(body, el)
			if si == 2 {
				got = accwire.MessageHashOf(body, el)
			}
			// A standalone cachePoint entry of tools or system is no position, so the wire parse has none for it.
			if i < len(b.Pos) && got != b.Pos[i].Item {
				t.Errorf("%s %d: fingerprint hash %x, wire parse Item %x\n%s", sec, i, got, b.Pos[i].Item, el.Raw)
			}
			i++
		}
	}
}

// An automatic-caching request (a top-level cache_control) relabelled to 1h by the host: the root mark sits in no
// section, so Cortex's old envelope copy reported nothing and the accountant booked no 1h premium. accwire's
// reporter anchors an op on the last element of the request, with the same size before and after.
func TestEnvelopeOps_RootCacheControlRelabelIsReported(t *testing.T) {
	withFingerprints(t, true)
	root := func(ttl string) []byte {
		m := `{"type":"ephemeral"}`
		if ttl != "" {
			m = `{"type":"ephemeral","ttl":"` + ttl + `"}`
		}
		return []byte(`{"model":"claude-sonnet-4-5","max_tokens":10,"cache_control":` + m + `,"tools":[` + smallTool + `],"system":"be brief","messages":` + convo + `}`)
	}
	ops := envelopeOps(root(""), root("1h"))
	if len(ops) != 1 || ops[0].Operator != accwire.Operator(accwire.OpHeadTTL) || !strings.HasPrefix(ops[0].ChangeID, "headttl:root:") ||
		ops[0].SizeBefore != ops[0].SizeAfter || ops[0].SizeBefore.Bytes == 0 {
		t.Fatalf("ops = %+v, want one root headttl relabel", ops)
	}
}

// rootRequest is a request with automatic caching: a top-level cache_control with ttl ("" is no ttl, "-" is no
// mark), and the sections the shape names. msgs is the number of messages.
func rootRequest(ttl, shape string, msgs int) []byte {
	root := ""
	switch ttl {
	case "":
		root = `"cache_control":{"type":"ephemeral"},`
	case "-":
	default:
		root = `"cache_control":{"type":"ephemeral","ttl":"` + ttl + `"},`
	}
	var ms []string
	for i := 0; i < msgs; i++ {
		ms = append(ms, textMsg("m"+strconv.Itoa(i)+"-"+strings.Repeat("y", 1500), ""))
	}
	secs := `"messages":` + convoOf(ms...)
	switch shape {
	case "messages":
		secs = `"tools":[` + smallTool + `],"system":[{"type":"text","text":"head"},{"type":"text","text":"tail"}],` + secs
	case "system":
		secs = `"tools":[` + smallTool + `],"system":[{"type":"text","text":"head"},{"type":"text","text":"tail-` + strings.Repeat("s", 4000) + `"}],"messages":[]`
	case "system string":
		secs = `"tools":[` + smallTool + `],"system":"be brief-` + strings.Repeat("s", 4000) + `","messages":[]`
	case "tools":
		secs = `"tools":[` + smallTool + `,` + bigTool + `],"messages":[]`
	}
	return []byte(`{"model":"claude-sonnet-4-5","max_tokens":10,` + root + secs + `}`)
}

// The root relabel op is anchored where Cortex's own wire parse puts the breakpoint of automatic caching. The
// accountant's TTL rule looks for a forwarded 1h mark at the op's position, so another position would end the
// op at once. Checked for each shape of body, against the breakpoint list of the forwarded body.
func TestRootRelabel_IsAnchoredWhereTheWireParseKeepsTheBreakpoint(t *testing.T) {
	withFingerprints(t, true)
	for _, shape := range []string{"messages", "system", "system string", "tools"} {
		t.Run(shape, func(t *testing.T) {
			client, fwd := rootRequest("", shape, 3), rootRequest("1h", shape, 3)
			var root []accountant.Operation
			for _, o := range envelopeOps(client, fwd) {
				if strings.HasPrefix(o.ChangeID, "headttl:root:") {
					root = append(root, o)
				}
			}
			if len(root) != 1 {
				t.Fatalf("want one root op: %+v", envelopeOps(client, fwd))
			}
			_, bps, err := wire.ParseCounted(wire.FormatAnthropic, fwd, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(bps) != 1 || bps[0].TTL != "1h" {
				t.Fatalf("breakpoints = %+v, want one 1h breakpoint", bps)
			}
			if root[0].At != bps[0].Pos {
				t.Errorf("op at %+v, the wire parse puts the 1h breakpoint at %+v", root[0].At, bps[0].Pos)
			}
			if root[0].SetsTTL != "1h" || root[0].BeforeHash == 0 || root[0].BeforeHash != root[0].AfterHash {
				t.Errorf("op %+v, want SetsTTL 1h and equal hashes", root[0])
			}
		})
	}
}

// (a) The host keeps relabelling the root mark to 1h on two requests: the op stays active on request 2, books the
// 1h premium under its own change, and no check fails.
func TestRootRelabel_StaysActiveWhileTheHostKeepsRelabelling(t *testing.T) {
	withFingerprints(t, true)
	for _, shape := range []string{"messages", "system", "tools"} {
		t.Run(shape, func(t *testing.T) {
			n := map[bool]int{true: 3}[shape == "messages"]
			res := runThread(t,
				step{rootRequest("", shape, n), rootRequest("1h", shape, n), nil, "1h"},
				step{rootRequest("", shape, n), rootRequest("1h", shape, n), nil, "1h"},
			)
			for i, r := range res {
				if len(r.Checks) != 0 {
					t.Errorf("request %d: checks %+v", i+1, r.Checks)
				}
			}
			if res[1].ActiveOps != 1 {
				t.Errorf("request 2: ActiveOps = %d, want 1 (the relabel stays)", res[1].ActiveOps)
			}
			var premium bool
			for _, e := range res[1].CacheEffects {
				premium = premium || (e.Kind == "ttlPremium" && strings.HasPrefix(e.ChangeID, "headttl:root:"))
			}
			if !premium {
				t.Errorf("request 2: no ttlPremium under the root change: %+v", res[1].CacheEffects)
			}
		})
	}
}

// (b) The host stops the relabel on request 2 (the forwarded body has no 1h root mark): the op ends, and no check
// fails. The envelope reporter always carries fingerprints (host/wire), so CG_FINGERPRINTS=off does not change
// this: the op ends with the switch on or off.
func TestRootRelabel_EndsWhenTheHostStops(t *testing.T) {
	for _, tc := range []struct {
		on         bool
		wantActive int
	}{{true, 0}, {false, 0}} {
		t.Run(map[bool]string{true: "fingerprints on", false: "fingerprints off"}[tc.on], func(t *testing.T) {
			withFingerprints(t, tc.on)
			for _, shape := range []string{"messages", "system", "tools"} {
				n := map[bool]int{true: 3}[shape == "messages"]
				res := runThread(t,
					step{rootRequest("", shape, n), rootRequest("1h", shape, n), nil, "1h"},
					step{rootRequest("", shape, n), rootRequest("", shape, n), nil, "5m"},
				)
				for i, r := range res {
					if len(r.Checks) != 0 {
						t.Errorf("%s request %d: checks %+v", shape, i+1, r.Checks)
					}
				}
				if got := res[1].ActiveOps; got != tc.wantActive {
					t.Errorf("%s request 2: ActiveOps = %d, want %d", shape, got, tc.wantActive)
				}
			}
		})
	}
}

// The 1h write premium of an automatic-caching request is booked under the root relabel's change. Without the
// op (what Cortex's old envelope copy reported) the library still finds the premium, but it has no change to
// name: the effect has an empty ChangeID, so no operator owns it.
func TestRootCacheControlRelabel_BooksThe1hPremiumUnderItsChange(t *testing.T) {
	withFingerprints(t, true)
	mk := func(ttl string) []byte {
		m := `{"type":"ephemeral"}`
		if ttl != "" {
			m = `{"type":"ephemeral","ttl":"` + ttl + `"}`
		}
		return []byte(`{"model":"claude-sonnet-4-5","max_tokens":10,"cache_control":` + m + `,"tools":[` + smallTool + `],"system":"be brief","messages":` + convo + `}`)
	}
	run := func(withOp bool) accountant.Result {
		h := accounting.New(accounting.Options{})
		t.Cleanup(func() { _ = h.Close() })
		rw := &rewriter{res: apply.Result{Body: mk("1h"), Changed: true}}
		if !withOp { // what Cortex's old envelope copy reported: no op for the root mark
			rw.filter = func(ops []accountant.Operation) []accountant.Operation {
				var out []accountant.Operation
				for _, o := range ops {
					if !strings.HasPrefix(o.ChangeID, "headttl:root:") {
						out = append(out, o)
					}
				}
				return out
			}
		}
		pipe, err := pipeline.New([]pipeline.Plugin{rw}, pipeline.WithAccountant(h))
		if err != nil {
			t.Fatal(err)
		}
		pctx := &pipeline.Context{Host: "api.anthropic.com", Path: "/v1/messages", Method: "POST", Body: mk(""), SessionID: "s1"}
		pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "claude-sonnet-4-5"}
		pipe.Run(context.Background(), pctx)
		pctx.StatusCode = 200
		in := pctx.Extensions.Inference
		in.InputTokens, in.CacheWriteTokens, in.CacheWrite1hTokens = 3, 3000, 3000
		r, ok := h.Compute(pctx)
		if !ok {
			t.Fatal("no Result")
		}
		return r
	}
	premium := func(r accountant.Result) (changeID string, found bool) {
		for _, e := range r.CacheEffects {
			if e.Kind == "ttlPremium" {
				return e.ChangeID, true
			}
		}
		return "", false
	}
	if id, ok := premium(run(true)); !ok || !strings.HasPrefix(id, "headttl:root:") {
		t.Errorf("with the root op: ttlPremium found %v, ChangeID %q, want headttl:root:...", ok, id)
	}
	if id, ok := premium(run(false)); !ok || id != "" {
		t.Errorf("without the op: ttlPremium found %v, ChangeID %q, want an effect with no ChangeID", ok, id)
	}
}

// The ChangeIDs are the ones the old copy gave, except where the copy named a declaration differently: a
// server tool has a "type" and no "name", and accwire names it by its type (schema.ToolDeclName), as the proxy
// does. Its ChangeID changes once. A declaration with a name keeps its ChangeID.
func TestEnvelopeOps_ChangeIDsChangeOnlyForAnUnnamedDeclaration(t *testing.T) {
	// The old copy's ChangeID of a removal: fnv-1a of each key and a zero byte; an unnamed declaration is the key "\x00".
	oldRemoved := func(keys ...string) string {
		h := fnv.New64a()
		for _, k := range keys {
			h.Write([]byte(k))
			h.Write([]byte{0})
		}
		return "cg:toolfilter:decl-removed:" + strconv.FormatUint(h.Sum64(), 16)
	}
	server := `{"type":"computer_20250124"}`
	for _, tc := range []struct {
		name     string
		tool     string
		oldKey   string
		wantSame bool
	}{
		{"a named tool", bigTool, "Big", true},
		{"a server tool with a type only", server, "\x00", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ops := envelopeOps(body(tc.tool+","+smallTool, `"s"`), body(smallTool, `"s"`))
			if len(ops) != 1 {
				t.Fatalf("ops = %+v", ops)
			}
			if same := ops[0].ChangeID == oldRemoved(tc.oldKey); same != tc.wantSame {
				t.Errorf("ChangeID %s; the old copy's %s; same = %v, want %v", ops[0].ChangeID, oldRemoved(tc.oldKey), same, tc.wantSame)
			}
		})
	}
}

// reportOps keeps the splice lists all or nothing, on the one list of the request. A well-formed splice keeps its
// lists. A splice that has none takes the lists off every splice.
func TestReportOps_SpliceListsAreAllOrNothing(t *testing.T) {
	withFingerprints(t, true)
	good := func() accountant.Operation {
		o := accountant.Operation{Kind: accountant.KindRewrite, SizeBefore: accountant.Size{Bytes: 5}, MessageSplice: &accountant.MessageSplice{At: 1, Removed: 1, Inserted: 1}}
		o.InsertedHashes, o.RemovedHashes, o.RemovedSizes = []uint64{7}, []uint64{8}, []int32{5}
		return o
	}
	bare := accountant.Operation{Kind: accountant.KindRewrite, MessageSplice: &accountant.MessageSplice{At: 3, Inserted: 1}}
	report := func(ops ...accountant.Operation) []accountant.Operation {
		pctx := &pipeline.Context{}
		reportOps(pctx, ops, false)
		return pctx.ReportedOps()
	}
	if got := report(good(), good()); got[0].InsertedHashes == nil || got[1].RemovedSizes == nil {
		t.Errorf("whole lists were taken off: %+v", got)
	}
	got := report(good(), bare)
	if got[0].InsertedHashes != nil || got[0].RemovedHashes != nil || got[0].RemovedSizes != nil {
		t.Errorf("a partial set stays on the good splice: %+v", got[0])
	}
	// A splice that is a shadow write (not applied) does not count.
	got = report(good(), bare)
	pctx := &pipeline.Context{}
	reportOps(pctx, []accountant.Operation{good(), bare}, true)
	if r := pctx.ReportedOps(); r[0].InsertedHashes == nil || !r[0].DryRun {
		t.Errorf("a dry-run splice without lists turned the lists off: %+v", r)
	}
}

// Tool deferral's names list is reported with its hash, and the hash is the Item of the message in the body that
// goes upstream.
func TestToolDefer_NamesListCarriesItsHash(t *testing.T) {
	p := deferPlugin(t, "hfp")
	pctx := deferPctx(t, "hfp", true)
	invokeReq(p, pctx)
	b := itemsOf(t, pctx.Body)
	var checked int
	for _, op := range pctx.ReportedOps() {
		if op.Operator != accwire.Operator(accwire.OpToolDefer) || op.At.Section != accountant.SectionMessages {
			continue
		}
		checked++
		switch {
		case op.MessageSplice != nil:
			if len(op.InsertedHashes) != 1 || op.InsertedHashes[0] != at(b, op.At) {
				t.Errorf("insertion %+v: want the item %x", op, at(b, op.At))
			}
		default:
			if op.AfterHash != at(b, op.At) || op.BeforeHash == 0 {
				t.Errorf("rewrite %+v: want the item %x", op, at(b, op.At))
			}
		}
	}
	if checked == 0 {
		t.Fatalf("no names-list op reported: %+v", pctx.ReportedOps())
	}
}

// The fingerprint counters are in the plugin's metrics.
func TestMetrics_HoldTheFingerprintCounters(t *testing.T) {
	p := freshPlugin(t)
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
	want := map[string]bool{"fingerprint_splice_listed": true, "fingerprint_splice_bare": true, "fingerprint_chain_hashed": true, "fingerprint_chain_bare": true}
	for _, m := range p.Metrics() {
		delete(want, m.Name)
	}
	if len(want) != 0 {
		t.Errorf("Metrics lacks %v", want)
	}
}

// The plugin turns the fingerprints on when it starts, unless CG_FINGERPRINTS=off, as the context-guru proxy does.
func TestInit_TurnsTheFingerprintsOnUnlessTheEnvironmentSaysOff(t *testing.T) {
	was := accwire.FingerprintsOn()
	t.Cleanup(func() { accwire.SetFingerprints(was) })
	for _, tc := range []struct {
		env  string
		want bool
	}{{"", true}, {"off", false}} {
		t.Run("CG_FINGERPRINTS="+tc.env, func(t *testing.T) {
			t.Setenv("CG_FINGERPRINTS", tc.env)
			accwire.SetFingerprints(!tc.want) // start from the other value, so Init has to set it
			p := freshPlugin(t)
			t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
			if got := accwire.FingerprintsOn(); got != tc.want {
				t.Errorf("after Init: fingerprints on = %v, want %v", got, tc.want)
			}
		})
	}
}

// growingRoot is a conversation that grows on each request, with automatic caching: ttl is the root mark's ttl
// ("" is `{"type":"ephemeral"}`, "1h" the relabelled one). n messages, alternating user and assistant.
func growingRoot(ttl string, n int) []byte {
	var ms []string
	for i := 0; i < n; i++ {
		role, id := "user", "u"
		if i%2 == 1 {
			role, id = "assistant", "a"
		}
		ms = append(ms, `{"role":"`+role+`","content":[{"type":"text","text":"`+id+strconv.Itoa(i)+`-`+strings.Repeat("g", 1200)+`"}]}`)
	}
	mark := `{"type":"ephemeral"}`
	if ttl != "" {
		mark = `{"type":"ephemeral","ttl":"` + ttl + `"}`
	}
	return []byte(`{"model":"claude-sonnet-4-5","max_tokens":10,"cache_control":` + mark + `,"tools":[` + smallTool + `],"system":"be brief","messages":` + convoOf(ms...) + `}`)
}

// A growing conversation with the root relabel. The op is anchored on the last message, which changes on every
// request, but its ChangeID must not: a ChangeID that follows the anchor makes each request end one op and open
// another (with fingerprints on), or leaves every old op active (off), and the active ops grow without bound.
//
//	request 1: messages [m0 m1 m2], relabelled to 1h.
//	request 2: [m0 .. m4], relabelled to 1h.
//	request 3: [m0 .. m6], the host stopped: no 1h root mark.
func TestRootRelabel_GrowingConversation(t *testing.T) {
	for _, on := range []bool{true, false} {
		t.Run(map[bool]string{true: "fingerprints on", false: "fingerprints off"}[on], func(t *testing.T) {
			withFingerprints(t, on)
			res := runThread(t,
				step{growingRoot("", 3), growingRoot("1h", 3), nil, "1h"},
				step{growingRoot("", 5), growingRoot("1h", 5), nil, "1h"},
				step{growingRoot("", 7), growingRoot("", 7), nil, "5m"},
			)
			for i, r := range res {
				if len(r.Checks) != 0 {
					t.Errorf("request %d: checks %+v", i+1, r.Checks)
				}
			}
			// The root op's ChangeID on requests 1 and 2.
			rootID := func(r accountant.Result) (ids []string) {
				for _, o := range r.Ops {
					if strings.HasPrefix(o.ChangeID, "headttl:root:") {
						ids = append(ids, o.ChangeID)
					}
				}
				return ids
			}
			id1, id2 := rootID(res[0]), rootID(res[1])
			if len(id1) != 1 || len(id2) != 1 || id1[0] != id2[0] {
				t.Errorf("root op ChangeID on request 1 %v, on request 2 %v: want the same one", id1, id2)
			}
			// The 1h premium sits under one root ChangeID across requests 1 and 2.
			premium := map[string]bool{}
			for _, r := range res[:2] {
				for _, e := range r.CacheEffects {
					if e.Kind == "ttlPremium" {
						premium[e.ChangeID] = true
					}
				}
			}
			if len(premium) != 1 {
				t.Errorf("ttlPremium ChangeIDs over requests 1 and 2: %v, want exactly one headttl:root", premium)
			}
			for id := range premium {
				if !strings.HasPrefix(id, "headttl:root:") {
					t.Errorf("ttlPremium ChangeID %q, want headttl:root:...", id)
				}
			}
			active := []int{res[0].ActiveOps, res[1].ActiveOps, res[2].ActiveOps}
			if on {
				if want := []int{1, 1, 0}; active[0] != want[0] || active[1] != want[1] || active[2] != want[2] {
					t.Errorf("ActiveOps over the 3 requests = %v, want %v (no churn; the stopped relabel ends)", active, want)
				}
			} else {
				for i, a := range active {
					if a > 1 {
						t.Errorf("fingerprints off: ActiveOps on request %d = %d, want at most 1 (it must not grow)", i+1, a)
					}
				}
			}
		})
	}
}
