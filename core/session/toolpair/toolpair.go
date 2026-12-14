// Package toolpair pairs a session's tool calls with their results.
//
// A tool call is emitted on one response and its result arrives inside a LATER request's
// conversation, so neither event alone says how long the call took. Pairing them needs the
// tool-use id, a forward walk and per-agent state. This package is that walk, and it is shared
// because two consumers need the same answer from the same events:
//
//   - core/session/timeline draws the spans in agentop's Timeline pane. It is the only caller
//     today.
//   - core/sessionexport WILL project them to content-free records for GET /v1/export
//     (rossoctl/cortex#1906 §2). Nothing imports this package from there yet, so every claim
//     below about what the export does or does not read is a statement about that design, not
//     about shipped code.
//
// WHY A SHARED PACKAGE RATHER THAN A SECOND IMPLEMENTATION. Closing a call correctly has five
// cases beyond "its result arrived", and each one was a bug before it was a case: a call that
// ends the run by design and never gets a result, an agent that moved on without one, a run
// stopped by a <task-notification>, a result that lands before the asking response finished
// (clamped, not negative), and a result that only acknowledges a background job. Five
// regression tests in core/session/timeline pin them. A consumer reimplementing this would
// drift from those tests, silently, in the direction of plausible-looking latency figures.
//
// THE MESSAGE SCAN COMES WITH IT, AND THAT IS THE PRICE OF THE ABOVE. Two of the closing cases
// are only knowable from message text: a <task-notification> says a run ended, and a tool
// result's "Command running in background" says the call merely started a job. So this package
// scans the new messages of every request, which is also where the timeline's Returns and Jobs
// come from — hence Result carries those too, for the one consumer that wants them. The scan
// cannot be reduced to the task-notification match alone: it must skip the history each request
// re-sends (commonPrefix), or it is quadratic in turns — 0.26-0.47GB of text against 35-42MB
// new, on real sessions. core/session/timeline's TestBuildScalesLinearly enforces the
// consequence: it asserts the bytes Build scans grow in step with the session rather than
// with its square.
//
// NO ARGUMENT TEXT AND NO RESULT TEXT LEAVE THIS PACKAGE unless a caller asks. A Call carries
// the SIZE of a result, never its content, and carries a call's arguments only under
// Options.Arguments. The timeline sets it, because its preview is built from them; the export
// is designed not to, so that its Call values will hold no argument bytes at all rather than
// holding them beside a field nobody reads. That property is a claim about the export PR, and
// it is that PR's test that will hold it.
package toolpair

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/rossoctl/cortex/core/model"
)

// MainAgent and UnseparatedAgent are the two synthetic agent keys. A request that names no
// subagent is the main agent's; one that declares the subagent role without an id joins the
// shared bucket, because pre-#1459 traffic cannot be told apart.
//
// Spelled here rather than imported from core/session/timeline, which is this package's
// consumer: the dependency runs the other way. THESE ARE THE DEFINITIONS — the timeline's
// exported MainAgent and UnseparatedAgent alias them rather than respelling the strings, so the
// keys it compares against cannot drift from the keys assigned here.
const (
	MainAgent        = "main"
	UnseparatedAgent = "subagents"
)

// The two ways a background subagent's result reaches the agent that started it, and the two
// markers a background shell job leaves. Each names its subject by the id Claude Code sends as
// X-Claude-Code-Agent-Id, which the proxy records as SessionEvent.Subagent, so a return links
// to its row without any text matching.
var (
	agentMessageRe = regexp.MustCompile(`<agent-message from="([A-Za-z0-9_-]+)"`)
	taskIDRe       = regexp.MustCompile(`<task-notification>\s*<task-id>([A-Za-z0-9_-]+)</task-id>`)
	// backgroundRe is Claude Code's result for a shell command it started in the background;
	// the command's <task-notification> later names the same id.
	backgroundRe = regexp.MustCompile(`^Command running in background with ID: ([A-Za-z0-9_-]+)`)
	// stoppedRe is TaskStop's result. A stopped job gets no <task-notification>, so without it
	// the job stays open and covers every later wait of its agent.
	stoppedRe = regexp.MustCompile(`^\{"message":"Successfully stopped (?:task: |background command )([A-Za-z0-9_-]+)`)
	// spawnedIDRe reads the subagent id out of an Agent or Task call's result ("agentId: …"),
	// which is how a spawned subagent is linked to the call that started it. Applied
	// UNCONDITIONALLY, unlike Result.AgentResults, which the result text it reads is gated
	// behind: an agent id is a key, not content — Result.Parents is already keyed by exactly
	// these ids — so extracting one and dropping the text keeps the rule that no result text
	// leaves this package unless a caller asks for it.
	spawnedIDRe = regexp.MustCompile(`agentId: ([A-Za-z0-9_-]+)`)
)

// EndReason says how a tool call ended. Its ZERO VALUE MEANS STILL OPEN, which is a fact of
// its own and not a kind of loss: a call the agent is still waiting on has no duration YET,
// where one that ended without a result never will. core/session/timeline draws the second as
// a tick and leaves the first with no end at all, and its fixture test asserts one open call
// and eight closed-without-result ones on a real session.
//
// ReasonResult, ReasonBackground and ReasonStranded have an end — ask HasEnd rather than listing
// the others, so that a reason added later is handled by default. For the rest a consumer has a
// start and no duration; see Call.End.
type EndReason string

const (
	// ReasonResult is the ordinary case: a later request carried the call's result.
	ReasonResult EndReason = "result"
	// ReasonBackground is a result that only ACKNOWLEDGED a job that keeps running. The call's
	// end is the acknowledgement, so its duration is real but it is not the command's: that
	// time is in a Job and is not counted here. A consumer totalling tool time undercounts by
	// however long such commands ran, which is why this is a reason of its own rather than
	// folded into ReasonResult.
	ReasonBackground EndReason = "background"
	// ReasonEndedRun is a call that ends its run by design and therefore never gets a result: a
	// workflow agent's StructuredOutput, a subagent's SubagentHandback, a Bob subtask's
	// end_subtask. Every other call of the same response ends this way too.
	ReasonEndedRun EndReason = "ended_run"
	// ReasonStopped is a call still open when its agent's run was stopped.
	ReasonStopped EndReason = "stopped"
	// ReasonAbandoned is a call whose agent asked again without ever carrying its result.
	ReasonAbandoned EndReason = "abandoned"
	// ReasonStranded is a call whose agent finished it and then could not reach the model to
	// report back: the network was gone, a lid closed or a VPN dropped. core/session/timeline's
	// endStrandedTools finds that moment — the first CONNECT to a model host that could not be
	// dialed after the call started, with no successful turn of its agent or of an agent below it
	// in between — and it measured within a fraction of a second of the tool's real end against
	// Claude Code's transcripts.
	//
	// IT WINS OVER ReasonResult AND ReasonBackground when both apply (spec §4.4a). The result can
	// reach the proxy hours later once the network is back, but the call ENDED at the dial. So
	// ResultSeq stays present while End is the dial — the one case where those two disagree, and
	// the reason a consumer must read EndReason rather than infer it from ResultSeq.
	//
	// NOTHING RETURNS THIS YET, which the note below says is worse than a constant's absence.
	// The exception is deliberate and narrow: HasEnd must include `stranded` BEFORE the export
	// writes such a call, because a consumer downstream maps it to an end reason that REQUIRES a
	// duration, and the zero-omission rule would otherwise drop the genuine 0 ms duration this
	// whole case exists to preserve. So this lands one PR ahead of the pass that decides it
	// (#2046). The difference from the `lost` reason below: that one had no producer coming and
	// no consumer asking, where this one has both.
	ReasonStranded EndReason = "stranded"
)

// NO "lost" REASON, DELIBERATELY. An earlier draft reserved one for "no result, cause unknown",
// and nothing ever returned it: every no-result case this package can see has a more specific
// reason, and a call with none of them is not lost — it is STILL OPEN, which the zero value
// says. A reserved constant a producer never produces is worse than its absence, because the
// consumer this package exists for would reasonably switch on it and ship a dead branch, or
// read it as the catch-all for "no result" and miss the three reasons above. Add one only
// alongside the code that returns it.

// HasEnd says whether r is a reason that carries a duration.
//
// THE PREDICATE TO BRANCH ON, not a list of the reasons that do not. A consumer naming the
// no-result reasons has to be edited when one is added, and the edit it forgets reads as
// "this call has an end" — so a call that ended without a result renders as still running.
// Asking this instead fails the safe way round. The no-result reasons leave Call.End nil, and
// a consumer that renders a missing end as a zero-length call reports it as an instant one,
// which drags a p50 toward zero.
func (r EndReason) HasEnd() bool {
	return r == ReasonResult || r == ReasonBackground || r == ReasonStranded
}

// Call is one tool call the model asked for, with when it started, how it ended, and the keys
// that place it among its siblings and against the events either side.
type Call struct {
	// Agent is which caller under one session id made the call: MainAgent, UnseparatedAgent, or
	// a subagent's own id. An opaque key, not a label — every map in this package is keyed by
	// it, and a result only closes a call of the SAME agent.
	Agent string

	// ToolUseID is the model's id for the call, and the key its result is matched by.
	//
	// INTERNAL TO A PAIRING. core/sessionexport must not export it: it joins a record back to a
	// conversation, which is the one thing a content-free export must not offer. The timeline
	// does carry it, because agentop addresses a span by it.
	ToolUseID string

	// Name is the tool's name, verbatim as the model emitted it.
	Name string

	// Start is when the call began: the end of the response that asked for it, so EVERY call has
	// one, including a call that never finished. Derived as the asking request's At plus the
	// response's measured Duration — never from the response event's own timestamp, which is
	// when the proxy recorded it.
	Start time.Time

	// End is when the result arrived, and is nil for every reason that has no end. Clamped up to
	// Start when a result lands first: Claude Code runs a tool while the response that asked for
	// it is still streaming, so that request can be recorded before the response finished, and
	// the honest answer is a zero-length call rather than a negative one.
	End *time.Time

	EndReason EndReason

	// IsError is whether the result said it was an error. False when there was no result.
	IsError bool

	// Backgrounded is whether the call's result only ACKNOWLEDGED a background job, WHATEVER
	// EndReason says.
	//
	// A SEPARATE FIELD FROM THE REASON, DELIBERATELY, because EndReason holds one value and
	// ReasonStranded wins over ReasonBackground when both apply — correctly, since the dial is
	// what explains the duration. But then the reason no longer carries the background fact, and
	// a consumer totalling how much tool time is missing would lose exactly the calls whose
	// timing is already least trustworthy. So this says "backgrounded", and
	// EndReason == ReasonBackground says "backgrounded AND nothing later overrode the reason".
	// Count missing job time on this field, never on the reason.
	Backgrounded bool

	// ResultBytes is the size of the result's content. A SIZE, NEVER THE CONTENT: the effort a
	// call returned is a number an export may carry, and the text is not.
	ResultBytes int

	// ArgumentBytes is the size of the call's arguments, on exactly the same terms: the effort a
	// call was ASKED with, as a number, where the text itself stays out.
	//
	// UNGATED, UNLIKE Arguments, and that pairing is the point. A consumer that must not hold
	// argument text leaves Options.Arguments off and still gets the size — which is what lets
	// core/sessionexport carry an effort proxy (spec T14) while holding no argument bytes at
	// all. Measured from the wire string before it is dropped, so nothing is retained to
	// measure it later.
	ArgumentBytes int

	// CallSeq is the seq of the response that asked for this call; ResultSeq the seq of the
	// request that carried its result, and 0 when none did. Together they let a consumer rejoin
	// a call to the events either side of it WITHOUT the tool-use id.
	CallSeq   uint64
	ResultSeq uint64

	// CallIndex is the call's position among the calls its response asked for, from 0, in the
	// order the model emitted them; SiblingN is how many that response asked for in total.
	// SiblingN is 1 for a lone call, so SiblingN > 1 is the batch predicate.
	//
	// Both exist because a batch is otherwise unorderable and uncountable: its calls share a
	// Start by construction (see Calls), so timestamps cannot put them back in order.
	CallIndex int
	SiblingN  int

	// FIVE FIELDS HAVE NO PRODUCTION READER YET: ResultSeq, CallIndex, SiblingN, ModelDur and
	// ResultBytes. They are for core/sessionexport (spec T23, T29, T30, T14); only AskedAt is
	// read here, by the timeline. This package's own tests cover all five.
	//
	// SHIPPED NOW RATHER THAN WITH THEIR READER, DELIBERATELY, and the trade is worth stating
	// because core/ is consumed outside this repo, so each one is external API from this commit.
	// Adding them later means a second PR reopening Calls and closeCalls to carry values this
	// walk already computes, and the pairing tests that pin them live here, not in the export.
	// So the exposure is accepted on one condition: THESE NAMES AND MEANINGS ARE NOT SETTLED
	// until the export lands. A spec change to T23/T29/T30 before then changes them here, and
	// that is not a breaking change to anything — nothing outside this module reads them.
	//
	// They are ungated, unlike Arguments and AgentResults, because each is a scalar the walk
	// already holds: gating would cost an Options branch per field to save a few bytes, where
	// those two gate real content and real allocations.

	// AskedAt is when the asking REQUEST started, and ModelDur is how long its response took.
	// Carried so a consumer gets the model time beside the tool time without a second lookup,
	// and because the stopped comparison needs the request's own start rather than the call's.
	AskedAt  time.Time
	ModelDur time.Duration

	// Arguments is the call's arguments as the model emitted them, and is EMPTY UNLESS THE
	// CALLER SET Options.Arguments. It is argument text — a Bash command line is effectively a
	// secret — so a consumer that must not hold it does not ask for it, and then cannot leak it
	// through a log line or a reflective marshal either.
	Arguments string
}

// Job is a background shell command: from the tool result that acknowledged it to the
// <task-notification> naming that id, or to the TaskStop result that stopped it. Its starting
// call ends at the acknowledgement, so without this the agent looks idle while the job runs.
type Job struct {
	Agent     string
	ID        string
	ToolUseID string // the call whose result started the job
	Start     time.Time
	End       *time.Time
	Seq       uint64
}

// Return is a subagent's result reaching another agent's context.
type Return struct {
	Agent string
	Into  string
	At    time.Time
	Seq   uint64
}

// Options asks for the outputs a caller actually wants. The message scan runs either way —
// two closing cases depend on it — so these skip the bookkeeping and the allocations, not the
// work. The timeline sets all three; the export is expected to pass the zero value.
//
// Every false path is exercised only by this package's tests today, for the same reason the
// doc above gives: the export caller does not exist yet.
type Options struct {
	// Returns fills Result.Returns.
	Returns bool
	// Arguments fills Call.Arguments. See that field: off means an export's Call values hold no
	// argument bytes at all.
	Arguments bool
	// AgentResults fills Result.AgentResults.
	AgentResults bool
}

// Result is what one walk produced.
type Result struct {
	// Calls is every tool call, in the order its asking response appeared, then by CallIndex.
	Calls []Call
	// Turns is every accepted request beside its response, in request order. See Turn.
	Turns []Turn
	// Jobs is every background shell command the scan saw acknowledged.
	Jobs []Job
	// Returns is every subagent result delivered into another agent's context. Empty unless
	// Options.Returns.
	Returns []Return
	// AgentResults maps an Agent-or-Task call's tool-use id to its result text. Empty unless
	// Options.AgentResults. CONTENT.
	//
	// NO CALLER IN THIS REPO ASKS FOR IT. The timeline was the only one: it read the result to
	// find the "agentId: …" of the subagent a call started, and that extraction now happens here
	// (Result.SpawnTool), which returns the id without the text. The option is kept because
	// Options is exported API of a package consumed outside this repo; a new caller wanting the
	// text can still ask, and pays for it knowingly.
	AgentResults map[string]string

	// Parents maps a subagent's id to the id of the agent that started it, and SpawnTool maps
	// the same subagent to the tool-use id of the Agent/Task call that did the starting.
	//
	// TWO HALVES OF ONE DECISION, WHICH IS WHY THEY ARE RETURNED TOGETHER. Both are read off
	// the same matched spawn. A consumer that took the parent from here and then re-ran the
	// matching to find the call could pick a different spawn and end up reporting a parent and
	// a spawning call that disagree — a tree agentop renders. Read both or neither.
	//
	// Neither names the two synthetic keys, MainAgent and UnseparatedAgent: neither has a parent
	// or a spawning call. EVERY OTHER AGENT IS IN Parents, defaulting to MainAgent when no header
	// named one and no spawn matched — a subagent is the main agent's until something says
	// otherwise. SpawnTool holds only the ones a spawn was found for, so a missing entry there
	// means "no Agent/Task call could be attributed", not "no parent".
	Parents   map[string]string
	SpawnTool map[string]string
	// FirstSeen maps an agent to the time of its first accepted request. It is the tie-breaker
	// the spawn matching needs — a candidate call must not start after the agent it is matched
	// to — and is returned because the pairing already knows it while walking, where a caller
	// would have to walk again to learn it.
	FirstSeen map[string]time.Time

	// ScannedBytes is how much message text the scan read, for the budget test that guards the
	// incremental skip.
	ScannedBytes int
}

// Turn is one accepted inference request beside its response, as the pairing resolved them.
//
// RETURNED SO A CONSUMER DOES NOT WALK AGAIN. The timeline needs the same request/response
// pairs for its own turns and its agent tree, and pairing is not free: it decides each
// request's agent, drops the agent's own housekeeping calls, and resolves a reused request id.
// Doing that twice over one session measured ~30% of a whole timeline build.
type Turn struct {
	Req, Resp *model.SessionEvent
	Agent     string
}

// spawnCall is an Agent or Task tool call, waiting to be matched to the subagent it started.
//
// ONLY WHAT THE PARENTAGE DECISION NEEDS. The timeline's own spawn record also carries the
// description, the subagent type and a pointer to the span, which are presentation: they decide
// a row's label, not who started whom. Those stay there and are looked up by toolUseID after
// this package has decided the match.
type spawnCall struct {
	toolUseID string
	by        string    // the agent that made the call
	turnAt    time.Time // its asking REQUEST's time, for the ordering check
	childID   string    // from the call's result ("agentId: …"), when the result names it
	matched   bool
}

// call is one inference request and, once seen, its response.
type call struct {
	req, resp *model.SessionEvent
	agent     string
}

// Calls walks events and returns every tool call paired with its result.
//
// events must be one session's, in seq order. The walk buffers nothing beyond its own maps: it
// is one forward pass, then one closing pass over the calls it collected.
func Calls(events []model.SessionEvent, opts Options) Result {
	var res Result
	calls := pairCalls(events)
	if len(calls) == 0 {
		return res
	}
	// PREALLOCATED, because a Call is ~192 bytes and a real session has thousands: letting the
	// slice double copies megabytes for nothing, and the timeline pane pays this walk on every
	// refresh it asks for (core/session/timeline's BenchmarkBuild, over a 6,000-event session).
	// That benchmark REPORTS the cost; no test asserts a threshold on it.
	n := 0
	for _, c := range calls {
		if c.resp != nil && c.resp.Inference != nil {
			n += len(c.resp.Inference.ToolCalls)
		}
	}
	if n > 0 {
		res.Calls = make([]Call, 0, n)
	}

	// prev is the conversation the agent sent last time, for the incremental scan.
	prev := map[string][]model.InferenceMessage{}
	jobs := map[string]int{} // background job id → index in res.Jobs
	// ends is agent → tool-use id → the first result that closed it. One map rather than the
	// timeline's two parallel ones, because an export needs the carrying request's SEQ as well
	// as its time and parallel maps are how those drift apart.
	ends := map[string]map[string]toolEnd{}
	// bgAck marks a tool-use id whose result only acknowledged a background job.
	bgAck := map[string]bool{}
	agentTools := map[string]bool{}
	seenReturn := map[string]bool{}
	stopped := map[string]time.Time{} // agent → its latest <task-notification>: its run ended
	// A run that ends with SubagentHandback returns twice: its <agent-message> at once, and a
	// <task-notification> that Claude Code sends later, often with the parent's next request.
	handedBack, delivered := map[string]bool{}, map[string]bool{}
	lastAsk := map[string]time.Time{} // agent → its latest request's At
	// spawns are the Agent/Task calls, in the order they were asked, waiting to be matched to
	// the subagent each started. parentHint is the agent id the CLIENT named
	// (X-Claude-Code-Parent-Agent-Id), which wins over the matching when it is there.
	var spawns []*spawnCall
	spawnByID := map[string]*spawnCall{} // tool-use id → its spawn, to attach the result's agentId
	parentHint := map[string]string{}
	var seenOrder []string // agents in first-request order; see the append below
	res.FirstSeen = map[string]time.Time{}
	if opts.AgentResults {
		res.AgentResults = map[string]string{}
	}

	for _, c := range calls {
		inf := c.req.Inference
		delete(handedBack, c.agent)
		delete(delivered, c.agent)

		// calls is in request order, so the first sighting of an agent is its first request.
		// seenOrder KEEPS THAT ORDER, which is seq order: pairCalls walks events as the store
		// numbered them. Do not re-derive it by sorting FirstSeen — At is stamped by the
		// listener when it builds the row and Seq later at append, so the two can cross, and
		// two subagents of one response racing their first request is exactly when they do.
		if _, seen := res.FirstSeen[c.agent]; !seen {
			res.FirstSeen[c.agent] = c.req.At
			seenOrder = append(seenOrder, c.agent)
		}
		// The client's own statement of who started this agent. FIRST ONE WINS, matching the
		// timeline's behaviour: a later request of the same agent cannot rename its parent.
		if c.req.ParentSubagent != "" && parentHint[c.agent] == "" {
			parentHint[c.agent] = c.req.ParentSubagent
		}

		// Tool ends: the first request in this agent that carries a tool's result.
		for i := range inf.ToolResults {
			r := &inf.ToolResults[i]
			if ends[c.agent] == nil {
				ends[c.agent] = map[string]toolEnd{}
			}
			if _, seen := ends[c.agent][r.ToolUseID]; seen {
				continue
			}
			ends[c.agent][r.ToolUseID] = toolEnd{at: c.req.At, seq: c.req.Seq, isError: r.IsError, bytes: len(r.Content)}
			if agentTools[r.ToolUseID] {
				if opts.AgentResults {
					res.AgentResults[r.ToolUseID] = r.Content
				}
				// The id only, never the text: see spawnedIDRe. A spawn whose result names no
				// agent falls through to the ordering match below.
				if sp := spawnByID[r.ToolUseID]; sp != nil && sp.childID == "" {
					if m := spawnedIDRe.FindStringSubmatch(r.Content); m != nil {
						sp.childID = m[1]
					}
				}
			}
			if m := backgroundRe.FindStringSubmatch(r.Content); m != nil {
				bgAck[r.ToolUseID] = true
				if _, dup := jobs[m[1]]; !dup {
					jobs[m[1]] = len(res.Jobs)
					res.Jobs = append(res.Jobs, Job{Agent: c.agent, ID: m[1], ToolUseID: r.ToolUseID, Start: c.req.At, Seq: c.req.Seq})
				}
			}
			if m := stoppedRe.FindStringSubmatch(r.Content); m != nil {
				if j, ok := jobs[m[1]]; ok && res.Jobs[j].End == nil {
					at := c.req.At
					res.Jobs[j].End = &at
				}
			}
		}

		// Returns and run-ended markers: scan only the messages this agent has not sent before.
		// A conversation re-sends its whole history every turn, so scanning all of it is
		// quadratic in turns.
		//
		// Not for pre-#1459 subagent traffic: every subagent shares that one bucket, so each
		// request's history differs from the last one's and every scan would be a full one.
		msgs := inf.Messages
		k := CommonPrefix(prev[c.agent], msgs)
		if c.agent == UnseparatedAgent {
			k = len(msgs)
		}
		for mi, m := range msgs[k:] {
			if m.Role == "assistant" {
				continue // an agent quoting the markers is not a delivery
			}
			res.ScannedBytes += len(m.Content)
			for _, re := range []*regexp.Regexp{agentMessageRe, taskIDRe} {
				for _, idx := range re.FindAllStringSubmatchIndex(m.Content, -1) {
					from := m.Content[idx[2]:idx[3]]
					tail := m.Content[idx[0]:min(len(m.Content), idx[1]+200)]
					// Keyed by the message's position in the history as well as its text: a
					// fork re-sends its parent's deliveries at the same positions, while a
					// second, identically worded hand-back lands at a new one.
					key := fmt.Sprintf("%s\x00%d\x00%s", from, k+mi, tail)
					if seenReturn[key] {
						continue // a fork inherits its parent's history, deliveries included
					}
					seenReturn[key] = true
					// The notification after a delivered hand-back is not a return: it came a
					// median 22s and up to hours later, and riding on the user's next prompt it
					// labelled the user's time as waiting on the subagent.
					if re == agentMessageRe && handedBack[from] {
						delivered[from] = true
					}
					if opts.Returns && (re == agentMessageRe || !delivered[from]) {
						res.Returns = append(res.Returns, Return{Agent: from, Into: c.agent, At: c.req.At, Seq: c.req.Seq})
					}
					// Only a notification says the run ended: an <agent-message> can arrive mid-run.
					if re == taskIDRe && c.req.At.After(stopped[from]) {
						stopped[from] = c.req.At
					}
					// A background job ends at the first notification naming it.
					if j, ok := jobs[from]; ok && res.Jobs[j].End == nil {
						at := c.req.At
						res.Jobs[j].End = &at
					}
				}
			}
		}
		prev[c.agent] = msgs
		// Only a call that offers tools can carry a tool's result. Bob's security classifier and
		// router calls offer none, and they follow every tool call. An imported call has no
		// manifest, but a transcript holds only real turns.
		canAnswer := len(inf.Tools) > 0 || inf.ToolCount > 0 || c.req.Imported()
		if canAnswer && lastAsk[c.agent].Before(c.req.At) {
			lastAsk[c.agent] = c.req.At
		}

		if c.resp == nil || c.resp.Inference == nil {
			continue
		}
		end := ResponseEnd(c.req, c.resp)
		tcs := c.resp.Inference.ToolCalls
		for i, tc := range tcs {
			k := Call{
				Agent:         c.agent,
				ToolUseID:     tc.ID,
				Name:          tc.Name,
				Start:         end,
				CallSeq:       c.resp.Seq,
				CallIndex:     i,
				SiblingN:      len(tcs),
				AskedAt:       c.req.At,
				ModelDur:      c.resp.Duration,
				ArgumentBytes: len(tc.Arguments),
			}
			if opts.Arguments {
				k.Arguments = tc.Arguments
			}
			res.Calls = append(res.Calls, k)
			if tc.Name == "SubagentHandback" {
				handedBack[c.agent] = true
			}
			if tc.Name == "Agent" || tc.Name == "Task" {
				agentTools[tc.ID] = true
				sp := &spawnCall{toolUseID: tc.ID, by: c.agent, turnAt: c.req.At}
				spawns = append(spawns, sp)
				spawnByID[tc.ID] = sp
			}
		}
	}

	res.Turns = make([]Turn, len(calls))
	for i, c := range calls {
		res.Turns[i] = Turn{Req: c.req, Resp: c.resp, Agent: c.agent}
	}
	closeCalls(res.Calls, ends, bgAck, stopped, lastAsk)
	res.Parents, res.SpawnTool = linkParents(spawns, parentHint, seenOrder, res.FirstSeen)
	return res
}

// linkParents decides, for each subagent, which agent started it and which call did the
// starting. RUNS AFTER THE WALK: the ordering match needs every spawn and every agent's first
// request, so it cannot be decided as each call is read.
//
// Both maps come from the SAME matched spawn, which is the reason this returns a pair rather
// than letting a caller re-derive the second from the first. See Result.Parents.
func linkParents(spawns []*spawnCall, parentHint map[string]string, seenOrder []string, firstSeen map[string]time.Time) (parents, spawnTool map[string]string) {
	parents, spawnTool = map[string]string{}, map[string]string{}
	// A result that named its child is the strong match: take those first, so an ordering match
	// cannot consume a spawn that already knows which agent it started. FIRST ONE WINS for a
	// repeated id, matching the timeline.
	byChild := map[string]*spawnCall{}
	for _, sp := range spawns {
		if sp.childID != "" && byChild[sp.childID] == nil {
			byChild[sp.childID], sp.matched = sp, true
		}
	}
	// IN THE ORDER THE WALK SAW THEM, which is seq order. The fallback below consumes
	// candidates, so which subagent is decided first changes which spawn it takes. Sorting by
	// firstSeen TIME instead would not be the same order: At is the listener's clock and Seq is
	// stamped later at append, so two subagents of one response can arrive in either relation.
	for _, id := range seenOrder {
		if id == MainAgent || id == UnseparatedAgent {
			continue
		}
		// The hinted parent, or the main agent: a subagent with no header is the main agent's
		// until a spawn says otherwise. This is the candidate filter as well as the answer.
		parent := parentHint[id]
		if parent == "" {
			parent = MainAgent
		}
		sp := byChild[id]
		if sp == nil {
			// No result named this agent, so fall back to the asking order: that parent's first
			// unmatched Agent/Task call that did not start AFTER the agent's own first request.
			for _, cand := range spawns {
				if !cand.matched && cand.by == parent && !cand.turnAt.After(firstSeen[id]) {
					sp, cand.matched = cand, true
					break
				}
			}
		}
		if sp != nil {
			// A result-matched spawn can name a DIFFERENT parent than the hint, and it wins:
			// it names the agent that actually made the call, and SpawnTool has to agree.
			parent = sp.by
			spawnTool[id] = sp.toolUseID
		}
		parents[id] = parent
	}
	return parents, spawnTool
}

// toolEnd is the first result that closed a call: when it arrived, which request carried it,
// and the two facts a consumer may keep about it. NOT ITS CONTENT — the size is the effort
// proxy an export may carry, and the text never leaves this package.
type toolEnd struct {
	at      time.Time
	seq     uint64
	isError bool
	bytes   int
}

// endsRun are the tool calls that end their run by design, so neither they nor any sibling of
// the same response ever gets a result.
var endsRun = map[string]bool{"SubagentHandback": true, "StructuredOutput": true, "end_subtask": true}

// closeCalls decides each call's end and reason, in place.
//
// PRECEDENCE, AND ONE DECISION THE TIMELINE LEFT UNSPECIFIED. A result wins over every
// no-result reason. Among the no-result reasons, ended_run wins (it is a property of the call
// itself), then stopped, then abandoned. The timeline tests all three in one disjunction
// (`endedRun || lastTurn || stopped`), so a call that satisfies both stopped and abandoned had
// no defined answer before this package named one: stopped is the more specific fact — a run
// was ended by something — where abandoned only says the agent asked again. The choice changes
// no timeline behaviour, because both map to the same Lost bool.
func closeCalls(
	calls []Call,
	ends map[string]map[string]toolEnd,
	bgAck map[string]bool,
	stopped map[string]time.Time,
	lastAsk map[string]time.Time,
) {
	// A response whose calls end the run gives its OTHER calls no result either, and no
	// notification arrives to close them. Keyed by the response's seq, which a response's calls
	// share.
	endedRun := map[uint64]bool{}
	for i := range calls {
		k := &calls[i]
		if _, ok := ends[k.Agent][k.ToolUseID]; !ok && endsRun[k.Name] {
			endedRun[k.CallSeq] = true
		}
	}
	for i := range calls {
		k := &calls[i]
		if e, ok := ends[k.Agent][k.ToolUseID]; ok {
			at := e.at
			if at.Before(k.Start) {
				at = k.Start
			}
			k.End = &at
			k.IsError, k.ResultBytes, k.ResultSeq = e.isError, e.bytes, e.seq
			// Set BEFORE the reason and independently of it: see Call.Backgrounded. Once
			// ReasonStranded can override this branch (#2046), the reason stops carrying the
			// fact and this field is the only thing that does.
			k.Backgrounded = bgAck[k.ToolUseID]
			if k.Backgrounded {
				k.EndReason = ReasonBackground
			} else {
				k.EndReason = ReasonResult
			}
			continue
		}
		switch {
		case endedRun[k.CallSeq]:
			k.EndReason = ReasonEndedRun
		case stopped[k.Agent].After(k.AskedAt):
			// The run ended while the call was open. Compared against the asking REQUEST's
			// start, not the call's: a run can end while the asking response still streams, and
			// a resumed run's request starts after the earlier notification.
			k.EndReason = ReasonStopped
		case lastAsk[k.Agent].After(k.Start):
			k.EndReason = ReasonAbandoned
		}
		// Anything else is still open: the zero EndReason, with no End.
	}
}

// pairCalls walks events once and returns each accepted inference request beside its response.
//
// FIRST RESPONSE WINS. A client that reuses a request id loses the earlier request's response
// rather than overwriting the later one.
func pairCalls(events []model.SessionEvent) []call {
	var calls []call
	byReq := map[string]int{}
	for i := range events {
		e := &events[i]
		if e.Direction != model.Outbound {
			continue
		}
		switch e.Phase {
		case model.SessionRequest:
			if e.Inference == nil {
				continue
			}
			id, ok := agentOf(e)
			// A side call carries the agent's whole context to ask for a status line or an
			// away recap, so it is not the agent working. An imported transcript has no such
			// calls to tell apart.
			if !ok || (!e.Imported() && IsSideCall(e.Inference)) {
				continue
			}
			byReq[e.RequestID] = len(calls)
			calls = append(calls, call{req: e, agent: id})
		case model.SessionResponse, model.SessionDenied:
			if j, ok := byReq[e.RequestID]; ok && calls[j].resp == nil {
				calls[j].resp = e
			}
		}
	}
	return calls
}

// CommonPrefix is how many leading messages cur shares with prev. The store interns repeated
// message content, so equal strings usually share a backing array and compare in O(1).
func CommonPrefix(prev, cur []model.InferenceMessage) int {
	k := 0
	for k < len(prev) && k < len(cur) && prev[k].Role == cur[k].Role && prev[k].Content == cur[k].Content {
		k++
	}
	return k
}

// ResponseEnd is when a response finished: its request's start plus the measured duration,
// falling back to the response event's own timestamp when nothing measured it.
func ResponseEnd(req, resp *model.SessionEvent) time.Time {
	if resp.Duration > 0 {
		return req.At.Add(resp.Duration)
	}
	return resp.At
}

// agentOf is which agent a request belongs to, and whether it counts as agent traffic at all.
//
// e.Inference MUST BE NON-NIL, which pairCalls guarantees before it calls this. Not a nil check
// but a precondition, deliberately: tolerating a nil Inference here would let the Client
// fallback below answer MainAgent for an event that is not a model call at all, which is a
// turn invented out of a tunnel row rather than a crash someone would notice.
func agentOf(e *model.SessionEvent) (string, bool) {
	if e.Subagent != "" {
		return e.Subagent, true
	}
	switch e.Inference.AgentRole {
	case model.AgentRoleSubagent:
		return UnseparatedAgent, true
	case model.AgentRoleMain:
		return MainAgent, true
	}
	if e.Client != nil && model.IsKnownAgent(e.Client.Name) {
		return MainAgent, true
	}
	return "", false
}

// progressPrompt is the instruction Claude Code appends when it asks a model for a subagent's
// 3-5 word status line. Those calls carry the subagent's whole context and tool list, so only
// their last message tells them apart from the subagent's real turns; Claude Code can send
// system messages after it (a <total_tokens> count). They are a third of all subagent calls on
// real sessions.
const progressPrompt = "Describe your most recent action in 3-5 words"

// recapPrompt asks for the summary Claude Code shows when the user comes back to an idle
// session. The same shape as a progress label: whole context and tool list, told apart only by
// its last message. Counted as a turn it was the agent working while the user was away, and two
// recaps of an unchanged conversation read as a retry: 74 hours of it on one session.
const recapPrompt = "The user stepped away and is coming back"

// IsSideCall drops a call that is not an agent's work. The no-tools rule is Claude Code only
// (AgentRole set): it holds because Claude always sends a manifest on real turns, while another
// client's tool-less calls (Bob's security classifier) are real turns with real cost. The prompt
// literals run for every client: they match Claude's own progress and recap prompt text, which
// no other client sends, and a recap storm reads as turns on any session that carries one —
// including pre-marker Claude Code traffic, attributed by client name alone.
//
// SKIPS TRAILING SYSTEM MESSAGES, NOT NON-USER ONES: Claude Code appends a system message after
// the prompt, and the message the literals must be tested against is the last non-system one.
func IsSideCall(inf *model.InferenceExtension) bool {
	if inf.AgentRole != "" && len(inf.Tools) == 0 && inf.ToolCount == 0 {
		return true
	}
	for i := len(inf.Messages) - 1; i >= 0; i-- {
		if m := inf.Messages[i]; m.Role != "system" {
			return strings.Contains(m.Content, progressPrompt) || strings.Contains(m.Content, recapPrompt)
		}
	}
	return false
}
