package timeline

import (
	"encoding/json"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/session/toolpair"
)

// failedFinish are the finish reasons of a reply that did not complete: none at all, a refusal
// (Anthropic "refusal", OpenAI chat "content_filter"), and a Responses API status of "failed" or
// "cancelled".
var failedFinish = map[string]bool{"": true, "refusal": true, "content_filter": true, "failed": true, "cancelled": true}

// previewMax bounds a tool's preview: enough to tell two Bash calls apart in a one-line strip.
const previewMax = 80

// call is one inference request and, once seen, its response.
type call struct {
	req, resp *model.SessionEvent
	agent     string
}

// spawn is what an Agent or Task call contributes to the ROW of the subagent it started: a
// label, a type and the span whose start dates the spawn.
//
// WHO STARTED WHOM IS NOT HERE. core/session/toolpair decides that — it reads the client's
// parent header and the "agentId: …" marker, and matches the rest by asking order — and returns
// the answer as Result.Parents beside Result.SpawnTool. This struct is looked up BY that
// answer's tool-use id. Re-deriving the match here is what would let a row's parent and its
// spawnTool disagree.
type spawn struct {
	tool *Tool
	desc string
	typ  string
}

// toolArgs are the arguments a preview or an agent label can come from. Decoding into a struct
// skips everything else, so a Write call's file content costs a scan, not an allocation.
type toolArgs struct {
	Command      string `json:"command"`
	FilePath     string `json:"file_path"`
	Path         string `json:"path"`
	Pattern      string `json:"pattern"`
	URL          string `json:"url"`
	Query        string `json:"query"`
	Skill        string `json:"skill"`
	Description  string `json:"description"`
	SubagentType string `json:"subagent_type"`
	To           string `json:"to"`
}

// lostFor maps a toolpair reason to this package's Lost bool.
//
// THE ONE PLACE THE TWO VOCABULARIES MEET. toolpair names WHY a call got no result (spec T31);
// Tool.Lost only says that it did not, because that is what agentop decodes and its JSON is a
// wire contract.
//
// DERIVED FROM HasEnd RATHER THAN A LIST OF REASONS, so that it FAILS CLOSED. Naming the
// no-result reasons here means a reason added to toolpair later matches none of them and reads
// as false — and a lost call with Lost false renders as still running, forever, on a pane whose
// whole job is showing what finished. Asking "does this reason carry an end" instead inverts
// that: a new reason is lost until someone says otherwise, which is the safe default and needs
// no edit here.
//
// The empty reason is the one that must not be lost: it means still open, which is a different
// fact — no End at all rather than an end equal to its start.
//
// ReasonStranded IS THE ONE REASON THAT CARRIES AN END WITHOUT PROMISING A RESULT (spec T31),
// so HasEnd alone cannot answer for it and the caller passes whether a result arrived. A
// stranded call whose result never came got none, which is what Lost states, and agentop's
// status cell would otherwise fall through to "ok" and show a call the agent gave up on as
// successful. When a late result did arrive the call is not lost: the duration still ends at
// the dial, and resultSeq on the export record is what says the result exists.
//
// This keeps Tool.Lost meaning "no result" rather than "no end", which is what its own comment
// above already claims and what agentop decodes. Exposing the reason on Tool and letting
// agentop switch on it is the other way to answer this, and is tracked separately — it needs a
// timeline.Tool JSON change and an agentop story.
func lostFor(r toolpair.EndReason, hasResult bool) bool {
	if r == toolpair.ReasonStranded {
		return !hasResult
	}
	return r != "" && !r.HasEnd()
}

func buildAgents(t *Timeline, events []model.SessionEvent) {
	// The tool calls, the background jobs and the subagent returns all come from one walk over
	// the same events, in core/session/toolpair — shared with the export, which needs the same
	// pairing and the same five closing cases. Everything below is what only a timeline wants:
	// turns, the agent tree, and the spans' previews.
	// NO AgentResults: the agent id it was read for is now extracted inside the pairing, which
	// returns the id alone (Result.SpawnTool). Asking for it again would copy the text of every
	// Agent and Task result out of that package for nobody to read.
	paired := toolpair.Calls(events, toolpair.Options{Returns: true, Arguments: true})
	if len(paired.Turns) == 0 {
		return
	}
	// The same pairs toolpair already resolved: pairing decides each request's agent, drops the
	// agent's own housekeeping calls and resolves a reused request id, and doing it twice over
	// one session measured ~30% of a whole build.
	calls := make([]call, len(paired.Turns))
	for i, tn := range paired.Turns {
		calls[i] = call{req: tn.Req, resp: tn.Resp, agent: tn.Agent}
	}
	t.scanned = paired.ScannedBytes
	for _, j := range paired.Jobs {
		t.Jobs = append(t.Jobs, Job{Agent: j.Agent, ID: j.ID, ToolUseID: j.ToolUseID, Start: j.Start, End: j.End, Seq: j.Seq})
	}
	for _, r := range paired.Returns {
		t.Returns = append(t.Returns, Return{Agent: r.Agent, Into: r.Into, At: r.At, Seq: r.Seq})
	}
	spawns := map[string]*spawn{} // tool-use id → what that Agent/Task call gives its child's row
	// EXACT CAPACITY, AND A SPAWN HOLDS A POINTER INTO THIS SLICE. One Tool per paired call, so
	// the append below never reallocates and the &t.Tools[…] a spawn keeps stays valid until
	// linkAgents has consumed it. Growing this slice later, or appending to it anywhere else in
	// this function, would leave those pointers addressing a stale array.
	t.Tools = make([]Tool, 0, len(paired.Calls))
	for i := range paired.Calls {
		k := &paired.Calls[i]
		var a toolArgs
		_ = json.Unmarshal([]byte(k.Arguments), &a)
		lost := lostFor(k.EndReason, k.ResultSeq != 0)
		end := k.End
		if lost && end == nil {
			// A LOST SPAN ENDS AT ITS START HERE, where toolpair leaves it open. The two
			// consumers want opposite things from the same fact: this pane draws a lost call as
			// a tick on the axis, so it needs an end, while the export must NOT carry a
			// zero-length duration — a 0 ms call passes a `durationMs > 0` filter and drags a
			// p50 toward zero (spec T16). So the zero-length end is this projection's, not the
			// pairing's. TestLostSpansSurviveClip and the four TestToolOf…IsLost tests pin it.
			at := k.Start
			end = &at
		}
		t.Tools = append(t.Tools, Tool{
			Agent: k.Agent, ID: k.ToolUseID, Name: k.Name, Start: k.Start, End: end,
			Preview: preview(k.Name, a), Error: k.IsError, Lost: lost, Seq: k.CallSeq,
		})
		if k.Name == "Agent" || k.Name == "Task" {
			// KEYED BY TOOL-USE ID, NOT MATCHED HERE. toolpair decided which spawn started which
			// subagent (Result.Parents and Result.SpawnTool); this only remembers what a ROW
			// needs from the call, to be looked up once that answer is in.
			//
			// FIRST ONE WINS, matching toolpair's own choice for a repeated id. Replayed or
			// merged traffic can carry the same Agent tool-use id in two responses, and the
			// pairing keeps the earlier spawn — so keeping the later one here would label the
			// child from one call and date it from another.
			if _, dup := spawns[k.ToolUseID]; !dup {
				spawns[k.ToolUseID] = &spawn{desc: a.Description, typ: a.SubagentType, tool: &t.Tools[len(t.Tools)-1]}
			}
		}
	}

	type agentState struct {
		first time.Time
		prev  []model.InferenceMessage
	}
	agents := map[string]*agentState{}
	var order []string
	var calBytes, calTokens int64 // sums over the turns that set t.bytesPerToken
	var mains []promptCall        // the main agent's calls, for buildPrompts

	for _, c := range calls {
		inf := c.req.Inference
		st, known := agents[c.agent]
		if !known {
			st = &agentState{first: c.req.At}
			agents[c.agent] = st
			order = append(order, c.agent)
		}

		// A call that sends its predecessor's conversation unchanged added nothing: a retry.
		// commonPrefix is cheap here: the store interns message content, so equal strings
		// usually share a backing array.
		msgs := inf.Messages
		k := toolpair.CommonPrefix(st.prev, msgs)
		resent := known && len(msgs) > 0 && k == len(msgs) && k == len(st.prev) && c.agent != UnseparatedAgent
		st.prev = msgs

		turn := Turn{Agent: c.agent, Start: c.req.At, Resent: resent, Seq: c.req.Seq, Model: inf.Model, requestID: c.req.RequestID}
		if c.agent == MainAgent && claudeCodeCall(c.req) {
			mains = append(mains, promptCall{turn: len(t.Turns), starts: startsPrompt(msgs, k, inf.ToolResults), side: IsSuggestionCall(msgs), queued: queuedPrompt(msgs)})
		}
		if c.resp == nil {
			t.Turns = append(t.Turns, turn)
			continue
		}
		end := toolpair.ResponseEnd(c.req, c.resp)
		turn.End = &end
		if out := c.resp.Inference; out != nil {
			turn.Finish = out.FinishReason
			turn.OutputTokens = out.OutputTokens
			// Only a streamed response: the ratio estimates the tokens behind a streamed body,
			// and a gateway can answer a streaming request with a buffered one.
			if out.OutputTokens > 0 && out.StreamedResponse && c.resp.Duration-c.resp.Ttfb >= calibrateMinStream {
				calBytes += c.resp.BytesDown
				calTokens += int64(out.OutputTokens)
			}
		}
		// No finish reason is a reply that never finished: the proxy records a stream cut
		// mid-reply as the 200 it started as. Only a stream can stop like that. A buffered
		// reply with no choice is complete: Bob's router answers with a model name, not a
		// reply. A refusal is a call that failed too.
		failed := failedFinish[turn.Finish]
		if turn.Finish == "" && c.resp.Inference != nil && !inf.Stream && !c.resp.Inference.StreamedResponse {
			failed = false
		}
		turn.Error = c.resp.Phase == model.SessionDenied || c.resp.Error != nil || c.resp.StatusCode >= 400 || failed
		t.Turns = append(t.Turns, turn)
	}

	if calTokens > 0 {
		t.bytesPerToken = float64(calBytes) / float64(calTokens)
	}

	// An unanswered turn followed by another turn of the same agent is a stream that died.
	lastTurn := map[string]time.Time{}
	for i := len(t.Turns) - 1; i >= 0; i-- {
		tu := &t.Turns[i]
		if tu.End == nil && lastTurn[tu.Agent].After(tu.Start) {
			at := tu.Start // a copy: Clip moves spans, and &tu.Start would then point at a neighbour
			tu.End, tu.Lost = &at, true
		}
		if lastTurn[tu.Agent].Before(tu.Start) {
			lastTurn[tu.Agent] = tu.Start
		}
	}

	first := make(map[string]time.Time, len(agents))
	for id, st := range agents {
		first[id] = st.first
	}
	t.Agents = linkAgents(order, first, calls, spawns, paired.Parents, paired.SpawnTool, t.Returns)

	// A marker can name an agent the session never recorded: one from another session quoted
	// into this one, or a subagent whose every request was a side call.
	known := make(map[string]bool, len(t.Agents))
	for _, a := range t.Agents {
		known[a.ID] = true
	}
	t.Returns = slices.DeleteFunc(t.Returns, func(r Return) bool { return !known[r.Agent] || r.Agent == r.Into })
	buildPrompts(t, mains)
}

// linkAgents builds the agent tree from the parentage core/session/toolpair already decided.
//
// WHAT THIS NO LONGER DOES. Which agent started which subagent, and which Agent/Task call did
// it, come in as parents and spawnTool — the pairing reads the client's parent header and the
// "agentId: …" the call's result names, and matches the rest by asking order (a fork's result
// names no id, so it takes the earliest unmatched call of its parent that began before the
// fork's first request). Everything left here is presentation: a row's label, its type, when it
// was spawned and when it handed back.
func linkAgents(order []string, first map[string]time.Time, calls []call, spawns map[string]*spawn, parents, spawnTool map[string]string, returns []Return) []Agent {
	subtask := map[string]bool{}
	for _, c := range calls {
		if c.req.SubagentKind == model.SubagentKindSubtask {
			subtask[c.agent] = true
		}
	}

	out := make([]Agent, 0, len(order))
	for _, id := range order {
		a := Agent{ID: id, Label: id}
		switch id {
		case MainAgent:
			a.Label = "main agent"
			out = append(out, a)
			continue
		case UnseparatedAgent:
			a.Label, a.Parent = "subagents (not separated)", MainAgent
			out = append(out, a)
			continue
		}
		// Always set: order comes from the same calls the pairing walked, and Parents holds every
		// agent it saw, defaulting to MainAgent. No local default, so the two cannot disagree
		// about what "no parent found" means.
		parent := parents[id]
		sp := spawns[spawnTool[id]]
		a.Label = "subagent " + shortID(id)
		if subtask[id] {
			a.Label, a.Type = "subtask "+shortID(id), model.SubagentKindSubtask
		}
		if sp != nil {
			// No parent override here: parents[id] already came from this same spawn, which is
			// the point of the two maps being decided together.
			a.SpawnTool, a.Type = sp.tool.ID, sp.typ
			if sp.desc != "" {
				a.Label = sp.desc
			}
			at := sp.tool.Start
			if f := first[id]; f.Before(at) {
				at = f
			}
			a.SpawnedAt = &at
		}
		a.Parent = parent
		// The LAST return: a parent can resume a subagent with SendMessage after its first
		// hand-back, and the row should run until the final one.
		for _, r := range returns {
			if r.Agent == id && r.Into == parent {
				at := r.At
				a.ReturnedAt = &at
			}
		}
		out = append(out, a)
	}
	return out
}

func preview(name string, a toolArgs) string {
	var s string
	switch {
	case a.Command != "":
		s = a.Command
	case a.FilePath != "":
		s = a.FilePath
	case a.Pattern != "":
		s = a.Pattern
	case a.URL != "":
		s = a.URL
	case a.Query != "":
		s = a.Query
	case a.Skill != "":
		s = a.Skill
	case a.Description != "":
		s = a.Description
	case a.Path != "":
		s = a.Path
	case a.To != "":
		s = "to " + a.To
	}
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) > previewMax {
		r := []rune(s)
		s = string(r[:previewMax-1]) + "…"
	}
	return s
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}
