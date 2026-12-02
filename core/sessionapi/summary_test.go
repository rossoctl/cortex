package sessionapi

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/pipeline"
)

// fullEvent is an event carrying every content-bearing field the projection is
// meant to drop, alongside every field the timeline renders.
func fullEvent() pipeline.SessionEvent {
	temp := 0.7
	return pipeline.SessionEvent{
		SessionID:  "s1",
		Seq:        42,
		At:         time.Date(2026, 9, 18, 10, 0, 0, 0, time.UTC),
		Direction:  pipeline.Outbound,
		Phase:      pipeline.SessionResponse,
		RequestID:  "req-1",
		Host:       "api.example.com",
		StatusCode: 200,
		Duration:   1200 * time.Millisecond,
		Ttfb:       412 * time.Millisecond,
		Added:      3 * time.Millisecond,
		BytesUp:    4210,
		BytesDown:  18230,
		Identity:   &pipeline.EventIdentity{},
		Invocations: &pipeline.Invocations{
			Outbound: []pipeline.Invocation{{Plugin: "token-exchange", Action: "modify", Reason: "exchanged"}},
		},
		Plugins: map[string]json.RawMessage{
			"cost": json.RawMessage(`{"cost_usd":0.1}`),
		},
		Inference: &pipeline.InferenceExtension{
			Model:       "opus",
			Temperature: &temp,
			Stream:      true,
			// Proportioned like real traffic, which is what the whole design rests
			// on: an inference request re-sends the WHOLE conversation, so Messages
			// is ~190KB while the completion it produced is a couple of KB. A
			// fixture with those two the same size makes the projection look 3x
			// rather than the ~163x it measures against a live proxy.
			Messages:           bigConversation(24, 8192),
			ToolResults:        []pipeline.InferenceToolResult{{ToolUseID: "toolu_1", Content: strings.Repeat("r", 4096)}},
			HistoryToolCalls:   []pipeline.InferenceToolCall{{ID: "toolu_1", Name: "Bash", Arguments: strings.Repeat("a", 1024)}},
			Tools:              []pipeline.InferenceTool{{Name: "search"}},
			AgentRole:          pipeline.AgentRoleMain,
			Completion:         strings.Repeat("y", 2048),
			ToolCalls:          []pipeline.InferenceToolCall{{Name: "search"}},
			PromptTokens:       100,
			CompletionTokens:   50,
			TotalTokens:        150,
			InputTokens:        90,
			CacheReadTokens:    10,
			CacheWriteTokens:   6,
			CacheWrite1hTokens: 4,
			OutputTokens:       50,
			PresentKinds:       9,
			FinishReason:       "stop",
			// Set only when a plugin changed the model; differs from Model on purpose.
			RequestedModel:   "claude-opus-5-5",
			ServedModel:      "bedrock/us.anthropic.claude-opus-5-5",
			ThinkingType:     "adaptive",
			ThinkingDisplay:  "summarized",
			Effort:           "high",
			AnthropicBeta:    "interleaved-thinking-2025-05-14",
			HistoryThinking:  &pipeline.InferenceThinking{Blocks: 3, SignatureBytes: 2944},
			ResponseThinking: &pipeline.InferenceThinking{Blocks: 1, TextBytes: 7, SignatureBytes: 1300},
		},
		A2A: &pipeline.A2AExtension{
			Method:       "message/send",
			Role:         "user",
			IsAction:     true,
			Parts:        []pipeline.A2APart{{Kind: "text", Content: strings.Repeat("z", 1024)}},
			Artifact:     strings.Repeat("a", 512),
			FinalStatus:  "completed",
			ErrorMessage: "none",
		},
		MCP: &pipeline.MCPExtension{
			Method:   "tools/call",
			IsAction: true,
			Params:   map[string]any{"big": strings.Repeat("p", 1024)},
			Result:   map[string]any{"big": strings.Repeat("r", 1024)},
			Err:      &pipeline.MCPError{Code: -1, Message: "boom"},
		},
		// Set only when a plugin redirected the request; differs from Host on purpose,
		// so an assertion cannot pass by reading the wrong one.
		RequestedHost: "requested.example.com",
		// Set only when the client asked to switch protocol, which is almost never.
		UpgradeStripped: "websocket",
		// Set only on a Claude Code subagent's requests; the parent only on a nested one's.
		Subagent:       "a1a2e36cb5946f31c",
		ParentSubagent: "a0974b0b8591dc76b",
		// Set only on a Bob child task's rows.
		SubagentKind:  "subtask",
		Proc:          "100.5",
		ClientProc:    "101.5",
		SessionHeader: "X-Claude-Code-Session-Id",
		Project:       "~/src/app",
		ParentSession: "s-parent",
		ParentProject: "~/src/parent",
		Source:        "imported:claude-code",
		NoRecord:      true,
		Stamped:       true,
		Truncated:     true,
	}
}

// The projection has one job: drop the payloads the timeline never renders while
// keeping every field it does. Asserted field by field, because "it got smaller"
// would also be true of a projection that dropped something the table needs.
func TestSummarizeEvent_DropsPayloadsKeepsTimelineFields(t *testing.T) {
	full := fullEvent()
	got := summarizeEvent(&full)

	// Dropped: the content-bearing fields, which live only in the detail pane.
	if got.Inference.Messages != nil {
		t.Error("Inference.Messages survived")
	}
	if got.Inference.Tools != nil {
		t.Error("Inference.Tools survived")
	}
	if got.Inference.ToolCalls != nil {
		t.Error("Inference.ToolCalls survived")
	}
	// Tool results grow with the conversation exactly as Messages does — every request
	// re-sends all of them — and only the detail pane reads them.
	if got.Inference.ToolResults != nil {
		t.Error("Inference.ToolResults survived")
	}
	// The calls those results answer, re-sent the same way.
	if got.Inference.HistoryToolCalls != nil {
		t.Error("Inference.HistoryToolCalls survived")
	}
	// …but their LENGTHS are stated in their place. A third category beside dropped and kept:
	// derived from a payload that goes, and the only thing left that says what it was.
	if got.Inference.MessageCount != len(full.Inference.Messages) {
		t.Errorf("messageCount = %d, want %d", got.Inference.MessageCount,
			len(full.Inference.Messages))
	}
	if got.Inference.ToolCount != len(full.Inference.Tools) {
		t.Errorf("toolCount = %d, want %d", got.Inference.ToolCount, len(full.Inference.Tools))
	}
	// ToolCalls joins them: core/sessionexport exports a tool-call figure, and reading
	// len(ToolCalls) alone reported absence for every row this projection delivers.
	if got.Inference.ToolCallCount != len(full.Inference.ToolCalls) {
		t.Errorf("toolCallCount = %d, want %d", got.Inference.ToolCallCount,
			len(full.Inference.ToolCalls))
	}
	// agentRole needs no such rescue — it is a scalar the struct copy carries — but it is read by
	// the same consumer for the same question, so a projection that lost it would break the
	// CONTEXT gauge exactly as dropping the counts did.
	if got.Inference.AgentRole != full.Inference.AgentRole {
		t.Errorf("agentRole = %q, want %q", got.Inference.AgentRole, full.Inference.AgentRole)
	}
	// requestedModel is kept for the reason requestedHost is, below: agentop's detail pane
	// draws its model: line from the projected event before the full one arrives.
	if got.Inference.RequestedModel != full.Inference.RequestedModel {
		t.Errorf("requestedModel = %q, want %q — the detail pane's model: line reads it",
			got.Inference.RequestedModel, full.Inference.RequestedModel)
	}
	if got.Inference.ServedModel != full.Inference.ServedModel {
		t.Errorf("servedModel = %q, want %q — the detail pane's model: line reads it",
			got.Inference.ServedModel, full.Inference.ServedModel)
	}
	// The thinking and effort fields are kept: a few short scalars, and the counts do not grow
	// with the conversation the way the blocks would.
	gi, fi := got.Inference, full.Inference
	if gi.ThinkingType != fi.ThinkingType || gi.ThinkingDisplay != fi.ThinkingDisplay ||
		gi.Effort != fi.Effort || gi.AnthropicBeta != fi.AnthropicBeta {
		t.Errorf("thinking/effort/beta = %q/%q/%q/%q, want %q/%q/%q/%q",
			gi.ThinkingType, gi.ThinkingDisplay, gi.Effort, gi.AnthropicBeta,
			fi.ThinkingType, fi.ThinkingDisplay, fi.Effort, fi.AnthropicBeta)
	}
	if gi.HistoryThinking == nil || !reflect.DeepEqual(*gi.HistoryThinking, *fi.HistoryThinking) ||
		gi.ResponseThinking == nil || !reflect.DeepEqual(*gi.ResponseThinking, *fi.ResponseThinking) {
		t.Errorf("history/response thinking = %+v/%+v, want %+v/%+v",
			gi.HistoryThinking, gi.ResponseThinking, fi.HistoryThinking, fi.ResponseThinking)
	}
	if got.A2A.Artifact != "" {
		t.Error("A2A.Artifact survived")
	}
	if got.MCP.Params != nil {
		t.Error("MCP.Params survived")
	}
	if got.MCP.Result != nil {
		t.Error("MCP.Result survived")
	}

	// Kept: everything the events table and its sort keys read.
	if got.Seq != full.Seq || got.At != full.At || got.Host != full.Host {
		t.Error("identity/time/host fields did not survive")
	}
	// requestedHost is kept although only the detail pane reads it: agentop draws its
	// redirected: line from the projected event before the full one arrives, and never
	// fetches the full one for an event with no protocol extension.
	if got.RequestedHost != full.RequestedHost {
		t.Errorf("requestedHost = %q, want %q — the detail pane's redirected: line reads it",
			got.RequestedHost, full.RequestedHost)
	}
	// ttfb is kept for the same reason as requestedHost: the detail pane draws its
	// timing: line from the projected event, splitting a response's duration into the
	// origin's answer time and the body's (#1251).
	if got.Ttfb != full.Ttfb {
		t.Errorf("ttfb = %v, want %v — the detail pane's timing: line reads it", got.Ttfb, full.Ttfb)
	}
	// added is kept beside ttfb: it is the same kind of scalar timing, and the struct copy
	// keeps it. llm.inference.added_seconds reads the in-process event, not this projection.
	if got.Added != full.Added {
		t.Errorf("added = %v, want %v", got.Added, full.Added)
	}
	// upgradeStripped is kept for the same reason as requestedHost: the detail pane's
	// upgrade: line reads it off the projected event, and a 405 whose explanation only
	// appears after a round trip is the confusion this field exists to end.
	if got.UpgradeStripped != full.UpgradeStripped {
		t.Errorf("upgradeStripped = %q, want %q — the detail pane's upgrade: line reads it",
			got.UpgradeStripped, full.UpgradeStripped)
	}
	// subagent is TIMELINE data: it says which agent made a row, the question a
	// per-subagent grouping of the timeline asks of every row it holds.
	if got.Subagent != full.Subagent {
		t.Errorf("subagent = %q, want %q — the timeline groups rows by it", got.Subagent, full.Subagent)
	}
	// parentSubagent is kept for the same reason: it places that row's agent in the tree.
	if got.ParentSubagent != full.ParentSubagent {
		t.Errorf("parentSubagent = %q, want %q — the tree of agents is built from it",
			got.ParentSubagent, full.ParentSubagent)
	}
	// subagentKind is TIMELINE data: agentop labels a subtask block by it.
	if got.SubagentKind != full.SubagentKind {
		t.Errorf("subagentKind = %q, want %q — agentop labels a subtask block by it",
			got.SubagentKind, full.SubagentKind)
	}
	// proc is kept: agentop merges a session's linked process rows into its timeline by it.
	if got.Proc != full.Proc || got.ClientProc != full.ClientProc || got.SessionHeader != full.SessionHeader {
		t.Errorf("proc %q sessionHeader %q, want %q %q — the linked-row fold reads them",
			got.Proc, got.SessionHeader, full.Proc, full.SessionHeader)
	}
	// project is kept: a short scalar (capped at 256 runes) that labels the row.
	if got.Project != full.Project {
		t.Errorf("project = %q, want %q", got.Project, full.Project)
	}
	// source is kept: a short scalar that marks an imported row in the timeline.
	if got.ParentSession != full.ParentSession || got.ParentProject != full.ParentProject {
		t.Errorf("parent = %q %q, want %q %q", got.ParentSession, got.ParentProject,
			full.ParentSession, full.ParentProject)
	}
	if got.Source != full.Source {
		t.Errorf("source = %q, want %q", got.Source, full.Source)
	}
	// noRecord is kept for the same reason: a bool that marks a row of a session the archive
	// withholds (#1923).
	if got.NoRecord != full.NoRecord {
		t.Errorf("noRecord = %v, want %v", got.NoRecord, full.NoRecord)
	}
	if got.Stamped != full.Stamped {
		t.Errorf("stamped = %v, want %v", got.Stamped, full.Stamped)
	}
	if got.Truncated != full.Truncated {
		t.Errorf("truncated = %v, want %v", got.Truncated, full.Truncated)
	}
	if got.Direction != full.Direction || got.Phase != full.Phase {
		t.Error("direction/phase did not survive")
	}
	if got.StatusCode != 200 || got.Duration != 1200*time.Millisecond {
		t.Error("status/duration did not survive — STATUS and DURATION columns")
	}
	if got.BytesUp != 4210 || got.BytesDown != 18230 {
		t.Error("a tunnel's byte counts did not survive — the BYTES column")
	}
	// Token counts drive the TOKENS and COST columns, and cost is derived from the
	// cache-read/write split rather than the total — so each one is checked.
	for _, tc := range []struct {
		name      string
		got, want int
	}{
		{"promptTokens", got.Inference.PromptTokens, full.Inference.PromptTokens},
		{"completionTokens", got.Inference.CompletionTokens, full.Inference.CompletionTokens},
		{"totalTokens", got.Inference.TotalTokens, full.Inference.TotalTokens},
		{"inputTokens", got.Inference.InputTokens, full.Inference.InputTokens},
		{"cacheReadTokens", got.Inference.CacheReadTokens, full.Inference.CacheReadTokens},
		{"cacheWriteTokens", got.Inference.CacheWriteTokens, full.Inference.CacheWriteTokens},
		{"cacheWrite1hTokens", got.Inference.CacheWrite1hTokens, full.Inference.CacheWrite1hTokens},
		{"outputTokens", got.Inference.OutputTokens, full.Inference.OutputTokens},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %d, want %d — TOKENS/COST columns read it", tc.name, tc.got, tc.want)
		}
	}
	if got.Inference.PresentKinds != full.Inference.PresentKinds {
		t.Error("presentKinds did not survive — it says which counts are real")
	}
	if got.Inference.Model != "opus" || got.Inference.FinishReason != "stop" {
		t.Error("model/finishReason did not survive")
	}
	// Invocations is timeline data, not detail data: agentop renders one row per
	// invocation, and the ACTION column comes from it.
	if got.Invocations == nil || len(got.Invocations.Outbound) != 1 {
		t.Fatal("Invocations did not survive — the timeline renders a row per invocation")
	}
	if got.Invocations.Outbound[0].Plugin != "token-exchange" {
		t.Error("invocation contents did not survive")
	}
	// Protocol identity and the action/bypass classification drive what the row
	// says it is; errors are the thing you scan a timeline for.
	if got.A2A.Method != "message/send" || !got.A2A.IsAction || got.A2A.FinalStatus != "completed" {
		t.Error("A2A timeline fields did not survive")
	}
	if got.A2A.ErrorMessage != "none" {
		t.Error("A2A.ErrorMessage did not survive")
	}
	if got.MCP.Method != "tools/call" || !got.MCP.IsAction {
		t.Error("MCP timeline fields did not survive")
	}
	if got.MCP.Err == nil || got.MCP.Err.Message != "boom" {
		t.Error("MCP error did not survive")
	}
}

// The store hands out pointers to events it keeps. A projection that cleared
// fields in place would delete the operator's conversation from the store —
// permanently, and only for sessions someone happened to open.
func TestSummarizeEvent_DoesNotMutateTheStoredEvent(t *testing.T) {
	full := fullEvent()
	_ = summarizeEvent(&full)

	if len(full.Inference.Messages) != 24 {
		t.Error("Inference.Messages was cleared on the source event")
	}
	if full.Inference.Completion == "" {
		t.Error("Inference.Completion was cleared on the source event")
	}
	if len(full.A2A.Parts) != 1 || full.A2A.Artifact == "" {
		t.Error("A2A payload was cleared on the source event")
	}
	if full.MCP.Params == nil || full.MCP.Result == nil {
		t.Error("MCP payload was cleared on the source event")
	}
	if full.Plugins == nil {
		t.Error("Plugins was cleared on the source event")
	}
}

// A nil extension must stay nil rather than become an empty object, or every row
// would claim to carry a protocol it does not.
func TestSummarizeEvent_LeavesAbsentExtensionsAbsent(t *testing.T) {
	bare := pipeline.SessionEvent{Seq: 1, Host: "h"}
	got := summarizeEvent(&bare)
	if got.Inference != nil || got.A2A != nil || got.MCP != nil {
		t.Error("an absent extension was materialised by the projection")
	}
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, absent := range []string{`"inference"`, `"a2a"`, `"mcp"`} {
		if strings.Contains(string(b), absent) {
			t.Errorf("%s appears in the encoding of an event that had none: %s", absent, b)
		}
	}
}

// The size claim this whole change rests on. Measured at 163x against a live
// proxy's real events, with the filter's fields kept (299x if they were dropped,
// which broke the filter — see TestSummarizeEvent_KeepsEverythingTheFilterSearches).
// Asserted well under that, so this pins the order of magnitude rather than one
// machine's sample.
func TestSummarizeEvent_IsOrdersOfMagnitudeSmaller(t *testing.T) {
	full := fullEvent()
	fb, err := json.Marshal(&full)
	if err != nil {
		t.Fatalf("marshal full: %v", err)
	}
	sb, err := json.Marshal(summarizeEvent(&full))
	if err != nil {
		t.Fatalf("marshal summary: %v", err)
	}
	ratio := float64(len(fb)) / float64(len(sb))
	t.Logf("full=%d summary=%d ratio=%.1fx", len(fb), len(sb), ratio)
	// 40x against 52.4x on this fixture (163x on a live proxy's real events, whose conversations
	// are far longer than 24 messages). The floor was 10, which would have passed a 5x
	// regression — and this projection just grew two fields, so the margin is where a floor
	// earns its keep. Deterministic: one fixture, one encoder, no sampling.
	if ratio < 40 {
		t.Errorf("summary is only %.1fx smaller (full=%d summary=%d); the payloads are the point",
			ratio, len(fb), len(sb))
	}
}

// The half that was missed the first time, and silently: the events table has a
// FILTER, and it searches fields the projection had been dropping. `plugin:foo`
// matched nothing because it is a lookup into Plugins, and `/some completion text`
// stopped matching because the filter read Inference.Completion and
// A2A.Parts[].Content. agentop's details search reads them now, with detailHas on the
// summary rows it holds.
//
// Worse than losing a feature, it was INCONSISTENT: SSE-streamed events are not
// projected, so the same query matched newly arrived rows and missed everything a
// snapshot had replaced.
//
// Each field below is read by agentop's detailHas on a summary row
// (cmd/agentop/tui/search_details.go). Keeping them costs 299x → 163x, which is 1.12 MiB
// against 0.61 for a 1000-event session — both instant.
func TestSummarizeEvent_KeepsEverythingTheFilterSearches(t *testing.T) {
	full := fullEvent()
	got := summarizeEvent(&full)

	// `plugin:<name>` is a lookup into this map.
	if _, ok := got.Plugins["cost"]; !ok {
		t.Error("Plugins was dropped — the plugin:<name> filter is a lookup into it")
	}
	// Free-text: agentop's detailHas reads both of these on the summary row.
	if got.Inference.Completion != full.Inference.Completion {
		t.Error("Inference.Completion was dropped — the / filter searches it")
	}
	if len(got.A2A.Parts) != 1 || got.A2A.Parts[0].Content != full.A2A.Parts[0].Content {
		t.Error("A2A.Parts was dropped — the / filter searches Parts[].Content")
	}
	// Also in the haystack, and already kept for other reasons — asserted here so
	// this test is the one place the filter's whole surface is listed.
	if got.MCP.Err == nil || got.MCP.Err.Message != "boom" {
		t.Error("MCP.Err.Message was dropped — the / filter searches it")
	}
	if got.Inference.FinishReason != "stop" {
		t.Error("Inference.FinishReason was dropped — the / filter searches it")
	}
	if got.Identity == nil {
		t.Error("Identity was dropped — the / filter searches Subject and ClientID")
	}
	if got.Invocations == nil {
		t.Error("Invocations was dropped — the / filter searches plugin/action/reason/path/Details")
	}
}

// An exhaustiveness guard, because every check above is hand-enumerated: a large
// field added to any of these structs later would pass straight through and
// re-inflate the timeline with every other test still green.
//
// Counting fields rather than naming them is deliberate. The point is to FAIL when
// the shape changes, so that whoever adds a field has to decide whether it is
// timeline data or detail data and record the answer here. The numbers carry no
// meaning on their own; the failure message carries the instruction.
func TestSummarizeEvent_ShapeIsGuarded(t *testing.T) {
	for _, g := range []struct {
		name string
		typ  reflect.Type
		want int
	}{
		// 25 since RequestedHost, which is kept: agentop's detail pane draws its
		// redirected: line from the projected event before the full one arrives. A
		// scalar, so the struct copy keeps it; asserted above.
		// 26 since UpgradeStripped, which is kept as RequestedHost is: agentop's detail
		// pane draws its upgrade: line from the projected event. A scalar, capped at
		// maxClientLen, so it is not what view=summary exists to remove; asserted above.
		// 27 since Subagent, which is TIMELINE data: it says which agent made the row. A
		// scalar capped at maxClientLen, so the struct copy keeps it; asserted above.
		// 28 since ParentSubagent, TIMELINE data for the same reason; asserted above.
		// 29 since Ttfb, which is kept as RequestedHost is: agentop's detail pane draws
		// its timing: line from the projected event, splitting a response's duration
		// into the origin's answer time and the body's (#1251). A scalar, so the struct
		// copy keeps it; asserted above.
		// 30 since DialAddr, which is kept: agentop's detail pane can draw the dialed
		// address beside Host the way it draws redirected: — and the moca egress
		// conformance reads it off the projected row. A scalar, so the struct copy
		// keeps it.
		// 33 since Proc, ClientProc and SessionHeader, TIMELINE data: agentop folds a session's
		// linked process rows by them. Asserted above.
		// 34 since SubagentKind, TIMELINE data: agentop labels a subtask block by it.
		// 35 since Project, TIMELINE data: the project label of the row (#1815). A scalar,
		// so the struct copy keeps it; asserted above.
		// 36 since Source, TIMELINE data: agentop marks an imported row by it (#1871). A
		// scalar, so the struct copy keeps it; asserted above.
		// 37 since Added, TIMELINE data like Ttfb: the time the proxy added before the send.
		// A scalar, so the struct copy keeps it; asserted above.
		// 38 and 39 since ParentSession and ParentProject, TIMELINE data: a reader files the
		// row under RollupProject (#1991). Scalars, so the struct copy keeps them; asserted above.
		// 40 since NoRecord, TIMELINE data: it marks a row of a withheld session (#1923). A
		// scalar, so the struct copy keeps it; asserted above.
		// 41 since Stamped, TIMELINE data: it marks a row that an X-Cortex-Session stamp named
		// (#2214). A scalar, so the struct copy keeps it; asserted above.
		// 42 since Truncated, TIMELINE data: it marks an ext_proc response relayed unread
		// (#2216). A scalar, so the struct copy keeps it; asserted above.
		{"SessionEvent", reflect.TypeOf(pipeline.SessionEvent{}), 42},
		// 25 since AgentRole, which is TIMELINE data: agentop's CONTEXT gauge reads it on every
		// row the timeline serves. It needs no assertion of its own in the projection test
		// beyond the equality one there — a scalar survives the struct copy, unlike the two
		// slices whose lengths had to be recorded before they were dropped.
		// 26 since RequestedModel, which is kept as RequestedHost is: agentop's detail pane
		// draws its model: line from the projected event. A scalar; asserted above.
		// 27 since ToolResults, which is DETAIL data: dropped, asserted above.
		// 28 since ServedModel, kept as RequestedModel is: agentop's detail pane draws its
		// model: line from the projected event. A capped scalar; asserted above.
		// 29 since HistoryToolCalls, DETAIL data like ToolResults: dropped, asserted above.
		// 35 since ThinkingType, ThinkingDisplay, Effort, AnthropicBeta, HistoryThinking and
		// ResponseThinking: small scalars and counts, kept, asserted above.
		// 36 since ToolCallCount, the third member of the derived-count category beside
		// MessageCount and ToolCount: recorded before ToolCalls is dropped, because
		// core/sessionexport's content-free record carries a tool-call figure and len() on a
		// nilled slice reported absence for every projected row. Kept; asserted above.
		// 37 since CacheWrite1hTokens, the 1h part of CacheWriteTokens: a token count the
		// cost of a row is priced from, so TIMELINE data like the others. Kept; asserted above.
		{"InferenceExtension", reflect.TypeOf(pipeline.InferenceExtension{}), 37},
		{"A2AExtension", reflect.TypeOf(pipeline.A2AExtension{}), 11},
		{"MCPExtension", reflect.TypeOf(pipeline.MCPExtension{}), 6},
	} {
		t.Run(g.name, func(t *testing.T) {
			if got := g.typ.NumField(); got != g.want {
				t.Errorf("%s has %d fields, this guard was written against %d.\n"+
					"A field was added or removed. Decide which it is:\n"+
					"  TIMELINE data — rendered in the events table — then it MUST survive\n"+
					"    summarizeEvent, and belongs in one of the assertions above.\n"+
					"  DETAIL data — read only by the detail pane — then drop it in summarizeEvent,\n"+
					"    and add it to the search route's matcher (search.go), or the details\n"+
					"    search stops seeing it.\n"+
					"Then update this count.", g.name, got, g.want)
			}
		})
	}
}

// bigConversation builds n messages of size bytes each — the shape of a real
// inference request, which carries every earlier turn.
func bigConversation(n, size int) []pipeline.InferenceMessage {
	msgs := make([]pipeline.InferenceMessage, 0, n)
	for i := 0; i < n; i++ {
		msgs = append(msgs, pipeline.InferenceMessage{Role: "user", Content: strings.Repeat("x", size)})
	}
	return msgs
}

// THE COUNTS ARE THE ONLY THING LEFT THAT DESCRIBES THE CONVERSATION, so they are pinned on their
// own rather than only inside the big projection test.
//
// agentop's CONTEXT gauge asks two questions of a response — did the request carry a tool manifest,
// and how long is the conversation — to tell an agentic turn from the one-shot completions Claude
// Code interleaves under the same session id. It asked them of Messages and Tools, which this
// projection drops, so the column read a dash for every row the timeline served while the
// unprojected SSE stream kept working. Measured on one live session: 41 of 62 inference responses
// carry a manifest unprojected, 0 of 62 projected.
//
// ZERO MEANS "NOT STATED" for a reader, which is why the no-inference and empty cases below assert
// zero and the populated one asserts an exact count: a consumer prefers len() and falls back to
// these, so a wrong non-zero here would be believed.
func TestSummarizeEvent_CountsTheConversationItDrops(t *testing.T) {
	t.Run("a conversation with a manifest", func(t *testing.T) {
		full := fullEvent()
		full.Inference.Messages = bigConversation(31, 8)
		full.Inference.Tools = make([]pipeline.InferenceTool, 27)
		got := summarizeEvent(&full)
		if got.Inference.MessageCount != 31 || got.Inference.ToolCount != 27 {
			t.Errorf("counts = %d msgs / %d tools, want 31 / 27",
				got.Inference.MessageCount, got.Inference.ToolCount)
		}
		if got.Inference.Messages != nil || got.Inference.Tools != nil {
			t.Error("the payloads survived; counting them is not a reason to keep them")
		}
	})

	// A one-shot completion: messages but no manifest — the distinction the gauge turns on.
	//
	// IN PROCESS the zero is stated; ON THE WIRE it is indistinguishable from an old proxy that
	// said nothing, because omitempty drops it (the subtest below asserts that, deliberately).
	// That costs nothing here and the reason is worth knowing: a reader treats "not stated" as
	// "no manifest I can see" and skips the event either way. Only a NON-ZERO count changes an
	// answer, so only a non-zero count has to survive the encoder.
	t.Run("a one-shot with no manifest", func(t *testing.T) {
		full := fullEvent()
		full.Inference.Messages = bigConversation(3, 8)
		full.Inference.Tools = nil
		got := summarizeEvent(&full)
		if got.Inference.MessageCount != 3 || got.Inference.ToolCount != 0 {
			t.Errorf("counts = %d msgs / %d tools, want 3 / 0",
				got.Inference.MessageCount, got.Inference.ToolCount)
		}
	})

	// omitempty on both, so a projected event that carried neither costs no bytes — the whole
	// point of the projection.
	t.Run("nothing to count is nothing on the wire", func(t *testing.T) {
		full := fullEvent()
		full.Inference.Messages, full.Inference.Tools = nil, nil
		b, err := json.Marshal(summarizeEvent(&full).Inference)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "messageCount") || strings.Contains(string(b), "toolCount") {
			t.Errorf("zero counts reached the wire: %s", b)
		}
	})

	// The source event must not gain them either: the store hands out pointers to what it keeps.
	t.Run("the stored event is untouched", func(t *testing.T) {
		full := fullEvent()
		_ = summarizeEvent(&full)
		if full.Inference.MessageCount != 0 || full.Inference.ToolCount != 0 {
			t.Error("summarizeEvent wrote the counts back onto the stored event")
		}
	})
}
