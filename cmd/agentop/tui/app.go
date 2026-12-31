package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"gopkg.in/yaml.v3"

	"github.com/rossoctl/cortex/cmd/agentop/apiclient"
	"github.com/rossoctl/cortex/cmd/agentop/cluster"
	"github.com/rossoctl/cortex/cmd/agentop/edit"
	"github.com/rossoctl/cortex/cmd/agentop/tui/table"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
)

// Pane identifiers.
type paneID int

const (
	paneNamespaces paneID = iota
	panePods
	paneSessions
	paneEvents
	paneDetail
	panePipeline
	panePluginDetail
	paneUsage
	// paneAgents shows what each CODING AGENT has spent, and picks which one the views are
	// scoped to; see agentScope. Not to be confused with paneNamespaces,
	// which lists Kubernetes workloads and whose own purpose line used to call them "agents"
	// too — see paneKeys for how the two are told apart.
	paneAgents
	// paneTimeline draws one session's Claude Code agents, tool calls and hosts on a time
	// axis; see timeline_pane.go.
	paneTimeline
)

// lastPaneID is the highest valid paneID. Kept adjacent to the iota block so
// adding a pane means updating one line here, and TestPaneKeysCoverAllPanes then
// fails until that pane is documented in paneKeys — which is how paneUsage
// shipped reachable by `u` but named in no footer and no help overlay.
const lastPaneID = paneTimeline

// paneNone is the explicit "no previous pane recorded" sentinel for
// model.previousPane. Using paneNamespaces (the zero value) as a
// sentinel would conflict with a future feature that wanted to open
// the catalog from the picker. -1 is unambiguous.
const paneNone paneID = -1

// Connection state for the SSE stream.
type connPhase int

const (
	connConnecting connPhase = iota
	connOpen
	connReconnecting
	connFailed
)

type connStateInfo struct {
	phase     connPhase
	attempt   int
	nextRetry time.Time
	err       error
}

// flashDuration is how long a one-shot status message (e.g. yank
// confirmation) stays in the footer.
const flashDuration = 3 * time.Second

// defaultLocalEndpoint is where `[L]` connects when nothing better is known:
// the session API's in-cluster default port, reached through an existing
// `kubectl port-forward`. Useful when agentop runs inside the mesh, or when the
// cluster's pod list isn't visible to their kubeconfig but a tunnel is.
//
// A local install listens somewhere else entirely (47601 by default), so
// RunOptions.LocalEndpoint overrides this with the address read from the
// machine's own Cortex config. Hardcoding 9094 sent `[L]` to the wrong port on
// every laptop.
const defaultLocalEndpoint = "http://localhost:9094"

// localEndpointOr returns the resolved local endpoint, falling back to the
// in-cluster default. One accessor so `[L]`, the footer and the help overlay
// cannot disagree about where the key goes.
func (m *model) localEndpointOr() string {
	if m.localEndpoint != "" {
		return m.localEndpoint
	}
	return defaultLocalEndpoint
}

// pipelineStore resolves where `e` should read and write the pipeline, paired
// with the base URL whose /reload/status confirms the edit landed. Returns a
// nil store when neither target is available, which is the only case `e`
// refuses.
//
// The two are returned together because they must describe the SAME proxy:
// writing a local file and then polling a pod's reload status — or the
// reverse — would report success for an edit that never took effect.
//
// Local wins when the endpoint on screen IS the local Cortex. Deliberately a
// question about the connection rather than about how agentop was started, so
// `--endpoint http://127.0.0.1:47601` aimed at your own proxy edits it just
// like a bare `agentop` does, and `[L]` gains the same ability mid-session.
// Compared against localEndpoint rather than localEndpointOr(): the fallback
// is the in-cluster 9094, and matching that would claim a hand-run
// port-forward to a POD is this machine's config file.
func (m *model) pipelineStore() (edit.Store, string) {
	if path, statsURL, ok := m.localCortexTarget(); ok {
		return edit.FileStore{Path: path}, statsURL
	}
	if m.editRunner != nil && m.selectedNamespace != "" && m.selectedPod != "" && m.statusURL != "" {
		return edit.ConfigMapStore{
			Run:       m.editRunner,
			Namespace: m.selectedNamespace,
			Pod:       m.selectedPod,
		}, m.statusURL
	}
	return nil, ""
}

// sameEndpoint reports whether two session-API URLs name the same server.
//
// Not a string compare. localEndpoint is built by dialURL, which emits
// "http://127.0.0.1:47601" for the built-in config, while `--endpoint
// http://localhost:47601` is the same proxy spelled the way a human types it.
// An exact compare rejected that and flashed "…or point agentop at a Cortex
// running on this machine" at an operator who had just done exactly that —
// the same misleading refusal this whole change exists to remove.
//
// Loopback names are folded together; every other host must match outright, so
// a config bound to a specific LAN address is not confused with anything else.
// Ports are compared as written: two proxies on one host differ only by port.
func sameEndpoint(a, b string) bool {
	ua, err := url.Parse(a)
	if err != nil {
		return false
	}
	ub, err := url.Parse(b)
	if err != nil {
		return false
	}
	if ua.Scheme != ub.Scheme || ua.Port() != ub.Port() {
		return false
	}
	ha, hb := ua.Hostname(), ub.Hostname()
	if isLoopbackHost(ha) && isLoopbackHost(hb) {
		return true
	}
	return ha == hb
}

// isLoopbackHost covers the spellings of "this machine" that appear in a
// config, on a command line, and in Go's own URL output. net.IP.IsLoopback
// handles 127.0.0.0/8 and ::1; "localhost" is not an IP, so it is named.
func isLoopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// localProbeTimeout bounds the pre-connect reachability check for `[L]`.
// Without it, a dead localEndpoint would leave the operator in an empty
// session view wondering why nothing streams; with it they get a footer
// error and stay in the picker.
const localProbeTimeout = 2 * time.Second

// refreshInterval is how often agentop re-fetches /v1/sessions from the
// server to reconcile its local list. Cheap, and the only mechanism by
// which rekeys (default → contextId) propagate to the client UI — the
// server itself doesn't emit a rekey signal on the stream, so short-lived
// stub sessions would otherwise linger in the TUI.
const refreshInterval = 2 * time.Second

// archivedRefreshInterval is how often agentop re-fetches the archive-only rows. That set
// changes rarely — an eviction, a retention drop, an erase — and the events that cannot wait for
// a timer fetch at once: startup, an erase, a session leaving the resident list. This timer is
// the backstop for what none of them see, a session archived while agentop was not looking, so
// a missed trigger cannot hold a stale row for the life of the run.
const archivedRefreshInterval = time.Minute

// The NAMESPACES and PODS panes harvest ONCE PER VISIT, on arrival, with no interval — so there
// is no constant to declare here. The visit is the trigger; pickerHarvested and pickerShowing
// carry the state, and Init spends the first visit's budget.
//
// The scan is OPPORTUNISTIC, not something the pane needs: the picker is rarely visited, and the
// reason to walk a transcript tree from it is that the machine is idle waiting for someone to
// choose a pod. Idle-time work belongs at the moment you arrive, so a clock set by some earlier
// harvest is the wrong pacing for it — a 3-minute interval used to sit here, and once the
// per-visit cap existed it could only suppress the one scan each visit was allowed.
//
// The sessions LIST harvests on separate terms — see untitledSettleDelay and untitledBackoff —
// because it can tell an unnamed row from a named one. These panes hold no session rows, which
// is why one scan per visit is the most they can sensibly ask for.

// untitledSettleDelay is how long a session must be quiet before an unnamed row triggers a
// re-harvest, and it is the whole reason this poll is affordable.
//
// New traffic means the transcript is being APPENDED TO, so harvesting the instant an event
// lands would read a file the agent is still writing — and the title tiers read the LAST
// prompt, which is exactly the part still arriving. Waiting for a pause means the read sees a
// complete turn.
//
// Five seconds because it only has to outlast the gap between events within one turn, not the
// turn itself: the harvest is incremental and re-reads only transcripts whose mtime moved, so
// being early costs a re-scan of one file rather than of the tree. Longer would make a brand
// new session sit nameless for no benefit; shorter would harvest mid-write repeatedly.
const untitledSettleDelay = 5 * time.Second

// untitledBackoffCap bounds the exponential backoff on fruitless sessions-pane harvests.
//
// Three minutes because that is what the picker panes used to spend on this tree
// unconditionally, back when a fixed interval paced them — a cadence nobody objected to for
// walking a transcript tree. A session that can never be named now costs that at worst, rather
// than a tree walk every untitledSettleDelay forever.
const untitledBackoffCap = 3 * time.Minute

// untitledBackoff is how long to wait before the next sessions-pane harvest, given how many
// consecutive harvests have named nothing.
//
// Doubling from untitledSettleDelay: 5s, 10s, 20s … capped at untitledBackoffCap. The first
// miss still retries quickly, because the common reason a just-appeared session is unnamed is
// that its transcript was a moment behind — and that case resolves on the next attempt.
//
// SHIFTS RATHER THAN MULTIPLIES, and the shift is bounded before it is applied: misses is
// unbounded (a viewer left open overnight), and 5s << 62 overflows int64 into a negative
// duration, which would make the gate fire on EVERY tick — the exact failure the backoff
// exists to prevent, arrived at by way of the fix for it.
func untitledBackoff(misses int) time.Duration {
	if misses <= 0 {
		return untitledSettleDelay
	}
	// 2^24 * 5s is already far past the cap, so anything beyond that is the cap by definition
	// and never needs to be computed.
	if misses > 24 {
		return untitledBackoffCap
	}
	d := untitledSettleDelay << uint(misses)
	if d > untitledBackoffCap {
		return untitledBackoffCap
	}
	return d
}

// Tea messages.
type tickMsg time.Time
type refreshTickMsg time.Time
type sessionsLoadedMsg []session.SessionSummary

// archivedLoadedMsg is the reply to loadArchivedCmd: the rows ?archived=true holds besides the
// resident ones, Resident false, or the error the fetch hit. gen is the archivedGen the fetch
// ran under, so a reply from a session view already left (backToPodsPane cancels its ctx mid-
// fetch) is dropped rather than merged into the next pod's list.
type archivedLoadedMsg struct {
	gen  uint64
	rows []session.SessionSummary
	err  error
}

type pipelineLoadedMsg *apiclient.PipelineView
type snapshotLoadedMsg struct {
	// olderNotFetched is how many events precede the session's own in this response, from the
	// server's own count of the session. Non-zero means the timeline starts where the
	// window starts, not where the session does — a distinction the operator cannot
	// otherwise make, and the one that made a 5000-event session look like a 3-row one.
	olderNotFetched int
	id              string
	events          []pipeline.SessionEvent
	// serverOldest is the Seq of the oldest event the server still holds, so paging can
	// tell "there is more behind me" from "this is the beginning of the session".
	serverOldest uint64
	// projected is the server's echo: it applied view=summary, so these events carry
	// no message bodies and the detail pane has to fetch the row it opens. False
	// means a proxy that predates the projection returned full events — in which
	// case the detail pane already has everything and must not fetch.
	projected bool
	// gen is the model's eraseGen when the snapshot was asked for.
	gen uint64
}

// olderPageLoadedMsg carries a page from BEFORE the events already held — the result of
// [↵ on ▲]. Separate from snapshotLoadedMsg because that one REPLACES the timeline and this one
// extends it backwards; conflating them would drop everything the operator had loaded.
//
// gen is the request generation, so a response from a superseded request can be recognised
// and dropped rather than stitched in as current.
type olderPageLoadedMsg struct {
	id           string
	gen          uint64
	events       []pipeline.SessionEvent
	serverOldest uint64
}

// olderPageFailedMsg reports a failed [↵ on ▲] fetch.
//
// Its own type rather than errMsg, whose handler decides severity by string-prefixing
// `where` and treats anything unrecognised as a terminal connection failure — so a single
// failed page claimed the event stream was dead when it was healthy, and left the paging
// state marked in-flight, refusing every retry.
type olderPageFailedMsg struct {
	id  string
	gen uint64
	err error
}
type streamMsg apiclient.StreamEvent
type streamClosedMsg struct{}
type errMsg struct {
	where string
	err   error
}

// agentsLoadedMsg carries the result of Lister.ListAgents from the picker
// loader Cmd.
type agentsLoadedMsg struct {
	namespaces []cluster.AgentNamespace
	err        error
}

// portForwardReadyMsg carries the result of PortForwarder.Start. On success,
// pf and endpoint are set; on failure, err is set.
type portForwardReadyMsg struct {
	pf       cluster.PortForward
	endpoint string
	err      error
}

// editorExitedMsg is sent by openEditorCmd when the user's $EDITOR
// process exits. err is nil on a clean (0) exit. Carries gen so a
// stale editor result from Edit 1 can't overwrite Edit 2's tempfile
// processing.
type editorExitedMsg struct {
	gen int
	err error
}

// genFetchedMsg / genAppliedMsg / genPolledMsg / genRolledBackMsg wrap
// the upstream edit-package messages with the editState.generation
// captured at Cmd-issue time. Handlers drop messages whose gen doesn't
// match m.editState.generation, which prevents Edit 1's late results
// from leaking onto Edit 2's overlay (and would otherwise be able to
// trigger an unintended rollback).
type genFetchedMsg struct {
	gen int
	edit.FetchedMsg
}
type genAppliedMsg struct {
	gen int
	edit.AppliedMsg
}
type genPolledMsg struct {
	gen int
	edit.PolledMsg
}
type genRolledBackMsg struct {
	gen int
	edit.RolledBackMsg
}

// withGen wraps a tea.Cmd to tag its result with the supplied gen.
// Inspects the upstream msg type and rewrites it into the matching
// generational wrapper. Unknown types pass through untouched.
func withGen(gen int, c tea.Cmd) tea.Cmd {
	return func() tea.Msg {
		switch m := c().(type) {
		case edit.FetchedMsg:
			return genFetchedMsg{gen: gen, FetchedMsg: m}
		case edit.AppliedMsg:
			return genAppliedMsg{gen: gen, AppliedMsg: m}
		case edit.PolledMsg:
			return genPolledMsg{gen: gen, PolledMsg: m}
		case edit.RolledBackMsg:
			return genRolledBackMsg{gen: gen, RolledBackMsg: m}
		default:
			return m
		}
	}
}

// Model is the top-level Bubble Tea model.
type model struct {
	// noYank is RunOptions.NoYank: why `y` is refused, or "" when it writes.
	noYank string
	// noRename is RunOptions.NoRename: why `r` is refused, or "" when it renames.
	noRename string
	// now is the clock event timestamps are measured against — today only the sessions
	// pane's UPDATED column. nil means time.Now; see clock. The TUI's own timers (polls,
	// flashes, retries) stay on the real clock whatever this is, because they measure the
	// TUI's own behaviour rather than the age of anything it was sent.
	now func() time.Time

	endpoint string
	client   *apiclient.Client
	// localEndpoint is what `[L]` connects to and what the footer and help
	// overlay name. Resolved from the local Cortex config when there is one.
	localEndpoint string

	ctx    context.Context
	cancel context.CancelFunc

	// parentCtx is the un-cancelled root ctx the picker was constructed
	// with. Used to derive a fresh m.ctx / m.cancel when the user backs
	// out of a session view to switch pods. Nil in bypass mode (no picker)
	// — Esc-from-Sessions is a no-op there.
	parentCtx context.Context

	// Data caches.
	sessions []session.SessionSummary
	// sessionsStale says a streamed event changed the session list since the table was last built.
	// The table is rebuilt on the next 1s tick (flushSessionsTable) rather than per event: with
	// history listed it holds thirty days of sessions, where a rebuild costs 6.4ms and 1.9MB, and
	// events arrive several a second. The poll replaces the list every 2s regardless.
	sessionsStale bool
	// resident is the last plain /v1/sessions reply, kept so an archivedLoadedMsg can re-merge
	// without fetching the resident list again. sessions is that reply merged with archived.
	resident []session.SessionSummary
	// archived is the archive-only rows of the last ?archived=true reply: the rows the resident
	// list does not hold, Resident false. Fetched rarely (loadArchivedCmd), never per tick.
	archived []session.SessionSummary
	// archivedAt is when the archived rows arrived; archivedFetching holds the slow timer and
	// the disappearance trigger off while a fetch is in flight, so a slow reply cannot stack a
	// second one behind it.
	archivedAt       time.Time
	archivedFetching bool
	// archivedGen is the session view the archived rows belong to. initSessionView and
	// backToPodsPane raise it, so a fetch answered after the view was left is dropped.
	archivedGen uint64

	// clearConfirm is X's and x's confirmation, modal while non-nil. eraseGen counts completed
	// erases; clearedAt is the generation of the last X, erasedAt each x-erased session's — so a
	// snapshot answered before an erase is not stored after it, and an x erase drops only the
	// erased session's. See clear.go.
	clearConfirm *clearConfirm
	eraseGen     uint64
	clearedAt    uint64
	erasedAt     map[string]uint64
	// serverPicker is S's picker on the AGENTS pane, modal while non-nil, and serverSwitch the
	// write it started, until serverSwitchedMsg lands. See server_picker.go.
	serverPicker *serverPicker
	serverSwitch *serverSwitch
	// serverNotice is why S opened nothing, or why a switch did not go through, drawn whole over
	// the AGENTS pane and modal while non-empty. See renderServerNotice.
	serverNotice string
	// events was labelled a ring buffer and has never been one. Nothing trims an entry in
	// place; every write is one of six, and the CTX(1M) gauge folds forward off this map,
	// so each one owes contextRun an action. The full inventory, because the gauge reads an
	// unchanged LENGTH as "nothing new to fold" and two of these change content without
	// changing length:
	//
	//	app.go   streamed append      grows           fold the delta (the design case)
	//	app.go   snapshot load        replaces        rebaseSessionContext — PROJECTED events
	//	paging   older-page merge     replaces        rebaseSessionContext — projected, and
	//	                                             the page cap can drop newer events too
	//	detail   replaceHeldEvent     same length!    rebaseSessionContext — swaps in the one
	//	                                             UNPROJECTED copy agentop ever gets
	//	app.go   backToPodsPane       whole map       m.contextRun = nil: a different pod is a
	//	                                             different workload behind the same id
	//	keys.go  picker release       deletes one     nothing: the figure outlives the events,
	//	                                             which were released to save memory
	//
	// A seventh path that trimmed the front of an entry would be invisible to the length check
	// if it also appended, so it would have to rebase.
	//
	// AND EVERY ROW ABOVE THAT REBASES ALSO OWES rebuildSessionsTable, which is a second
	// obligation and not a restatement of the first. Updating contextRun makes the figure right;
	// the sessions table holds the gauge as a BAKED string, so nothing on screen changes until
	// the rows are rebuilt. The streamed append had that rebuild all along — today by setting
	// sessionsStale, so it lands on the next 1s tick — and the other three did not, so a session
	// agentop streamed showed a gauge while a session it merely opened showed a dash — corrected
	// in contextRun, and only visible when the next /v1/sessions poll happened to repaint. See TestSessionsTable_ASnapshotRepaintsTheGaugeItFilled.
	events map[string][]pipeline.SessionEvent // sessionID → every event held for it
	// contextRun is the CTX(1M) gauge's answer per session, folded forward as events
	// arrive rather than recomputed from the whole slice — see sessionContextFor. The row
	// loop asks for every session on every rebuild, and a rebuild happens on the 1s tick after
	// streamed events and on every 2s poll rather than per event, so a full scan there is
	// O(events) per session per rebuild. It REMEMBERS THE WINNING TURN under the rule's
	// ordering rather than caching the slice, and that is what lets the
	// events stop carrying the evidence (view=summary strips it) while the answer stays true.
	// Which turn wins is not a question of size — see pipeline.PromptContextFold.
	contextRun map[string]pipeline.PromptContextFold
	// sessionsData is what the HARVEST knows about an agent's sessions — a title, mostly.
	// Read once at startup from ~/.cortex/session-metadata.json, which
	// `agentop experimental read-claude-sessions` writes; empty when that has never run,
	// which is not a failure.
	//
	// NO LONGER THE ONLY THING THAT NAMES A SESSION, and this doc claimed both halves of
	// that. It is not "what the proxy does not know": /v1/sessions serves a title derived
	// from the session's own events, and sessionTitleFor falls back to it. So an empty map
	// renders an empty TITLE column only for sessions the proxy has not named either — the
	// two sources overlap rather than partition. This map still WINS where both have one.
	//
	// Keyed by the same session id the proxy buckets on, so a lookup is direct. Nil-safe
	// by construction: a read on a nil map yields the zero SessionMetadata, so an
	// unharvested session, an unknown id and an absent file all render the same.
	sessionsData map[string]SessionMetadata
	// harvest refreshes sessionsData in the background once the UI is up. Nil disables it.
	harvest HarvestFunc
	// version is the build agentop was started as, shown after its name on every title bar.
	// Empty renders the bare name, which is what tests construct.
	version string
	// updateFile is ~/.cortex/update.json. Empty shows no update notice.
	updateFile string
	// serviceInstall is true when the laptop service unit exists.
	serviceInstall bool
	// updateNote is the update notice after the build on the title bar.
	updateNote string
	// updateInk is the color of updateNote.
	updateInk lipgloss.Style
	// lastHarvest is when the most recent harvest was STARTED. Read by TWO callers: the sessions
	// pane's backoff gate, which asks whether untitledBackoff has elapsed since then, and the
	// timeline pane's gate for unlabeled subagents (timelineLabelHarvestEvery). The picker
	// no longer has a cadence to measure — it harvests on arrival — so nothing there reads this.
	//
	// STAMPED BY EVERY PATH, THOUGH, INCLUDING THE ONES THAT NEVER READ IT, and that is a real
	// coupling rather than a tidy one: a picker scan on arrival, and Init's startup scan, both
	// move this stamp, so the sessions pane's first settle-triggered harvest can be held off for
	// up to one untitledSettleDelay after the operator picks a pod. Bounded at 5s, and defensible
	// — the tree was just walked, so there is little to gain from walking it again — but it means
	// the two paths are not as independent as their separate triggers suggest. A dedicated
	// lastSessionsHarvest would decouple them; deliberately not done here.
	lastHarvest time.Time
	// harvesting guards against stacking: a harvest walks a transcript tree, and a second pass while
	// the first is in flight would duplicate the work and race its own write of the metadata file.
	harvesting bool
	// pickerHarvested says the namespaces/pods panes have already harvested during this visit.
	//
	// Cleared by the arrival edge in the refreshTickMsg branch rather than at each site that
	// assigns m.pane: there are two dozen of those across app.go and keys.go, and one added later
	// would silently inherit "already harvested" from a previous visit. pickerShowing is what
	// that edge compares against.
	pickerHarvested bool
	// pickerShowing is whether the previous refresh tick found the picker on screen, for
	// detecting ARRIVAL at it without every pane switch having to announce itself. Only the
	// picker harvest reads it.
	//
	// A BOOL, NOT THE PREVIOUS paneID, for two reasons that point the same way. The budget it
	// clears covers a visit, and a visit spans paneNamespaces and panePods both — tracking the
	// exact pane made namespaces→pods→namespaces three visits and re-walked the transcript tree
	// at each hop. And a paneID field cannot express "no pane yet" without the paneNone sentinel
	// that previousPane and pipelineReturnPane each need a comment to explain: paneNamespaces is
	// the zero value, so a zero-valued previous-pane field claims the picker model is already
	// where it starts and eats that model's first arrival. False is the honest zero here — no
	// tick has seen the picker yet — so both constructors are correct without seeding anything.
	pickerShowing bool
	// untitledMisses counts consecutive sessions-pane harvests that named nothing, and backs the
	// next one off exponentially — see untitledBackoff.
	//
	// A SESSION THAT CAN NEVER BE NAMED IS THE COMMON CASE HERE, not the exception: a session
	// with no transcript under the agent's config dir (a different agent, a pruned tree, a
	// CLAUDE_CONFIG_DIR that moved) stays unnamed no matter how often the tree is walked. Without
	// a backoff its row keeps the settle gate satisfied forever, so the pane re-walks the whole
	// transcript tree every untitledSettleDelay for a title that is never coming.
	//
	// Reset on any harvest that named something, so a tree that starts producing titles returns to
	// the fast cadence immediately rather than staying penalised for earlier silence.
	//
	// AND RESET WHEN AN UNNAMED SESSION ARRIVES THAT WAS NOT HERE BEFORE — see untitledCounted,
	// which is what makes that detectable. Without it this counter is model-wide while the thing
	// it is meant to describe is per-session: one row that can never be named drives it to the
	// untitledBackoffCap, and a genuinely new session appearing afterwards inherits that 3m wait
	// for its first title. That is #1109's symptom with a longer fuse, and it is the ordinary
	// case — an operator watching a pod gets a new session while an unnameable one is on screen.
	untitledMisses int
	// untitledCounted is the set of session ids that were unnamed at the last harvest scoring,
	// so the next one can tell a NEW unnamed row from the same unnameable row asked again.
	//
	// WHY A SET AND NOT A PER-SESSION BACKOFF. Keying untitledMisses by session id is the more
	// literal reading of "the counter is not per-session", and it is the bigger change: the gate
	// would have to pick a deadline across rows, which is a policy question this PR does not need
	// to answer — the harvest is one tree walk for ALL sessions, so per-session deadlines would
	// still share a single scan and the first row due would set the cadence for everyone. What
	// the defect actually costs is a stale penalty carried onto a fresh row, and an arrival reset
	// ends that without inventing a per-row schedule. So the backoff stays global and describes
	// "how fruitless has this LIST been lately", which is what a single tree walk can honour.
	//
	// HOLDS UNNAMED IDS ONLY, not every id seen. A session that already has a title is not what
	// the settle gate or the backoff is about, and admitting it here would mean a row LOSING its
	// title later (a hand-edited metadata file, a merge that blanks one) read as "not new" and
	// skipped the reset. Membership answers exactly one question — was this row already counted
	// against the backoff as unnameable — so only rows that were counted belong in it.
	//
	// REBUILT AT EACH SCORING RATHER THAN ADDED TO, so ids drop out when their session leaves the
	// list or gains a title. An append-only set would grow for the life of the process and, worse,
	// would remember a session that went away and came back as "already counted" — agentop's own
	// docs note a session id can be re-created after eviction, and a returning id is a new row to
	// an operator watching the pane.
	untitledCounted map[string]bool
	eventCt         uint64 // monotonic counter
	// pluginRuns is the pipeline pane's EVENTS column and the plugin-detail
	// pane's Activity line: how many times each plugin ran, counted once at
	// stream arrival for EVERY session — watched or not — since #1542 stopped
	// un-watched events being retained. Counting at arrival rather than walking
	// m.events is what keeps the pane alive with nothing open, and it cannot
	// double-count the way a walk-plus-counter would (a snapshot of an
	// un-watched session re-delivers events the counter already saw). The cost:
	// a snapshot's history contributes nothing, so the figures describe live
	// traffic since attach, not "events in cached sessions". A ledger, not
	// content: kept across a clear (like the cost ledger), reset only by
	// backToPodsPane, beside eventCt — a different pod is a different pipeline.
	pluginRuns map[string]int
	lastTick   time.Time
	lastCt     uint64
	rate       float64

	// Connection status.
	connState connStateInfo

	// UI state.
	pane paneID
	// usage is the Usage pane's view state (metric, window, scope, snapshot).
	usage usageState
	// usageDoc is the usage pane's drawn lines, searched — see usageBody.
	usageDoc searchDoc
	// timeline is the Timeline pane's state, and timelineDoc its drawn lines, searched.
	timeline    timelineState
	timelineDoc searchDoc

	// spend backs the always-on spend strip. Separate from usage on purpose —
	// see spendState, which records why sharing one poll chain would blank the
	// strip every time the Usage pane's window changed.
	spend spendState

	// eventColumns is which events-table columns are shown. Keyed by a stable id
	// rather than an index, so a future column inserted in the middle does not
	// silently change what an existing selection means.
	//
	// Derived from Settings.Events at startup and written back to it when the
	// picker closes. Kept as a map on the model rather than read from Settings on
	// every cell, because rebuildEventsTable consults it per column per row — up to
	// 500 rows on every SSE event and every resize.
	eventColumns map[eventColumnID]bool
	// eventColsDropped is how many selected columns did not fit the terminal on the
	// last rebuild. Surfaced in the footer: the default columns alone can need 166,
	// and the excess was clipped with nothing saying so (#866).
	eventColsDropped int
	// eventColWidths is the width each selected fitsContent column needs for the
	// selected session's rows, measured by rebuildEventsTable. Kept so the column
	// picker fits the widths the table does — see layoutColumns.
	eventColWidths map[eventColumnID]int
	// colPicker is open while `c` owns the keyboard; colCursor is the highlighted
	// column within it.
	colPicker bool
	colCursor int
	// sortCol is the column the events table is ordered by, and sortDesc its
	// direction (#865). The empty id means CHRONOLOGICAL — arrival order — which is
	// both the default and what rebuildEventsTable uses internally regardless: the
	// request/response pairing walks the chronological slice, and only the finished
	// rows are reordered. See sortEventRows.
	//
	// Descending is what a freshly chosen column gets, because the question the
	// issue asks is "which events took longest / cost most" and that answer belongs
	// at the top.
	sortCol      eventColumnID
	sortDesc     bool
	selectedSess string
	// search is each target's committed `/` query, keyed by pane or targetHelp, and searching
	// is whether the prompt is open, on searchPane. Never saved, and cleared by
	// backToPodsPane. See search.go.
	search     map[paneID]string
	searching  bool
	searchPane paneID
	// searchOrigin is where the target was when `/` was pressed: the place typing searches
	// from, and the place Esc puts it back.
	searchOrigin searchSpot
	// searchDetails is the events pane's `details` box: with it on, Enter, n and N go to the
	// rows whose detail view shows the query. detailSearch is that search, in flight or
	// answered, and detailSearchGen numbers each one, so an answer for an older one is
	// dropped. See search_details.go.
	searchDetails   bool
	detailSearch    *detailSearch
	detailSearchGen uint64
	paused          bool
	// olderNotFetched is how many events a session holds that its snapshot did not
	// carry, reported by the server, keyed by session id.
	//
	// Keyed rather than a single number, because snapshots land asynchronously and for
	// whichever session was selected when the fetch started. A single field let a late
	// snapshot for an abandoned session describe the one on screen, and showed the
	// previous session's count in the window between selecting a session and its
	// snapshot arriving.
	olderNotFetched map[string]int

	// paging holds the backward-paging state of any session the operator has walked off
	// the tail of, keyed by session id. Absent — the normal case — means the timeline is
	// the live tail and streamed events append to it.
	paging map[string]*pagingState

	// pageGen numbers page requests monotonically across the whole model, so a response
	// from a superseded request is recognisable. Per-model rather than per-session state
	// because a session's state is torn down and rebuilt by [t] followed by [↵ on ▲], and a
	// per-state counter would reissue a generation an in-flight request already holds.
	pageGen uint64

	flash      string
	flashUntil time.Time
	// flashSticky keeps the current flash up until the next keypress instead of
	// expiring on flashUntil: yank, refusals and errors (see notify).
	flashSticky   bool
	flashTone     flashTone
	width, height int
	// bodyHeight is the inner height available to panes (terminal height
	// minus title + footer). Cached by layout() so rebuildEventsTable can
	// size the events table after accounting for the IDENTITY banner.
	bodyHeight int

	// Panel components.
	sessionsTbl table.Model
	// sessionRowIDs is the FULL session id for each row of sessionsTbl, in the same order.
	//
	// It exists because a rendered cell is not a data channel, and this pane used one as if it
	// were: selectedSessionID read rows[cursor][0], so the moment the SESSION cell began
	// truncating a 36-character UUID to its column width, the truncated string with an ellipsis
	// became m.selectedSess. Measured consequences, all from one keypress on a normal session:
	// no snapshot was fetched (the id missed the live map and took the cached-only branch), the
	// events pane rendered empty (it missed m.events), the id sent to the server was the
	// truncated one, and — worst — the release loop's `cached != id` was true for every
	// full-id key, so opening a session DELETED THE EVENT CACHE FOR EVERY SESSION INCLUDING
	// ITSELF. That is exactly the unrecoverable loss #870 and the comment above that loop exist
	// to prevent.
	//
	// Kept in lockstep with the rows, built in the same loop, and the only writer is
	// rebuildSessionsTable. A parallel slice rather than a map because the lookup key is the
	// cursor's row INDEX, and rather than indexing m.sessions because the rows are scoped and
	// interleaved with cached-only entries, so position does not map back.
	sessionRowIDs []string

	// titleScroll scrolls the selected row's TITLE cell; see sessions_title_scroll.go.
	titleScroll titleScroll
	// noTitleScroll keeps every TITLE cell static. See WithoutTitleScroll.
	noTitleScroll bool
	eventsTbl     table.Model
	pipelineTbl   table.Model
	detailVp      viewport.Model
	// detailDoc is detailVp's text, searched — see searchdoc.go. Shared by message detail
	// and plugin detail, as the viewport is.
	detailDoc   searchDoc
	detailEvent *pipeline.SessionEvent
	// detailRow is the full events-pane row (event + any folded CONNECT
	// tunnel) the detail view was opened on. Kept so layout() can re-render
	// the detail pane on resize without re-deriving the tunnel fold.
	detailRow eventRow
	// detailNum is the # the row showed when Enter opened it, and detailSummary the
	// exchange's figures. The detail's fixed line quotes both (#1681).
	detailNum     string
	detailSummary string
	detailPlugin  *apiclient.PipelinePlugin
	// The event detail pane as a tree — see detail_tree.go. detailTree holds the page's two
	// sections (see sectionsRoot), detailLines what the last render drew, detailFolds the
	// folds the reader opened or closed, and detailCursorPath the node the cursor is on and
	// detailCursorOff its line within that node, so a re-render can put it back.
	detailTree       *node
	detailLines      []treeLine
	detailFolds      map[string]foldChoice
	detailCursorPath string
	detailCursorOff  int
	// detailAim is where Enter on a tool row puts the cursor once the tree holds it (#1795).
	detailAim   *toolAim
	searchInput textinput.Model
	// renameID is the session `r` is naming while its prompt is open (rename.go); "" when closed.
	renameID    string
	renameInput textinput.Model
	// saves are the nickname saves, in flight or done (rename.go); nil before the first.
	saves *nicknameSaves

	// visibleRows holds the eventRow for each rendered row in eventsTbl —
	// one per network message. Populated by rebuildEventsTable so
	// selectedEvent / selectedEventRow can return the message the cursor is
	// on (and any folded tunnel) without re-walking the cache. Reset on
	// every rebuild. A subagent block's HEADER row contributes an empty
	// eventRow here (it has no event of its own); headerRows says which
	// rendered rows those are.
	visibleRows []eventRow

	// subagentBlocks is the events pane's per-agent grouping of the session
	// being viewed (#1047): one block per subagent id named by a row, nil
	// while a sort ranks the rows (grouping would contradict the ranking) or
	// when no row names one. Rebuilt on every rebuild; the collapse state
	// lives in subagentOpen, not here.
	subagentBlocks map[string]*subagentBlock
	// subagentOpen is the operator's open (true) or closed (false) choice per
	// subagent id. Absent = the default: collapsed, but open for a Bob subtask
	// (blockOpen). Kept across rebuilds so a live tail
	// does not re-collapse a block the operator opened; cleared when another
	// session is opened, since ids are per-session.
	subagentOpen map[string]bool
	// headerRows maps a rendered-row index to the block whose header row sits
	// there, so Enter can tell a header from a message without a second walk.
	// Rebuilt on every rebuild.
	headerRows map[int]*subagentBlock

	// selectedEventKey pins the events-pane cursor to an event across
	// rebuilds (see eventKey). Zero value = unpinned.
	selectedEventKey eventKey
	// revealSeq is an event the Timeline's enter asked to land on, in session revealSess,
	// waiting for the snapshot that holds it. Zero when none. Seqs are per session, so the
	// session is part of the target.
	revealSeq  uint64
	revealSess string

	// pipeline is the fetched plugin composition. nil until the initial
	// GetPipeline response arrives; the pipeline pane shows "(loading…)"
	// until then.
	pipeline *apiclient.PipelineView

	// pipelineFetching is set while a /v1/pipeline request is outstanding, so
	// the 2s refresh tick cannot stack fetches against a slow endpoint.
	pipelineFetching bool

	// helpVisible toggles the [?] key-help overlay. Deliberately a flag
	// rather than a paneID: the overlay must be openable over ANY pane
	// (picker included) without disturbing m.pane / m.previousPane, which
	// the catalog's Esc-return already owns.
	helpVisible bool
	// helpVp scrolls the help overlay's body. Its own viewport rather than
	// a shared one because the overlay can open over the detail panes,
	// which would otherwise have their scroll position clobbered.
	helpVp viewport.Model
	// helpDoc is the help overlay's drawn lines, searched — see syncHelpViewport.
	helpDoc searchDoc

	// catalog is the registered-plugin catalog from /v1/plugins,
	// fetched lazily when the user first opens the catalog pane via
	// `P`. Cached for the session; `r` from the catalog pane refreshes.
	// nil before the first fetch; the catalog pane shows "(loading…)".
	catalog *apiclient.PluginCatalog
	// previousPane lets `Esc` from the catalog pane return to whichever
	// pane the user came from instead of always defaulting to one.
	previousPane paneID

	// pipelineReturnPane is where `Esc` from the pipeline pane goes back to.
	// A FIELD OF ITS OWN, not previousPane, for the reason usageState grew
	// returnPane: previousPane belongs to the catalog, and the catalog can be
	// opened from the pipeline — that write sets it to panePipeline and the
	// catalog's own esc then clears it, so esc from the pipeline would land on
	// the default instead of the pane the operator opened it from. Three
	// surfaces sharing one field cannot work; each keeps its own.
	pipelineReturnPane paneID

	// streamCh is the single SSE channel from the apiclient. Opened once
	// in Init; re-pumped on every streamMsg until it closes.
	streamCh <-chan apiclient.StreamEvent

	// Picker dependencies and state. nil + empty when --endpoint bypasses
	// the picker.
	lister        cluster.Lister
	portForwarder cluster.PortForwarder
	namespaces    []cluster.AgentNamespace
	namespacesTbl table.Model
	podsTbl       table.Model

	selectedNamespace string // set on Enter from Namespaces pane
	selectedPod       string // set on Enter from Pods pane

	// agents is the per-agent cost breakdown behind paneAgents, newest fetch wins.
	//
	// NOT named clients despite being keyed on pipeline.EventClient.Label: the pane, the
	// /v1/usage grouping and `agentop cost --agent` all say "agent", and a fourth word for the
	// same thing would be the confusion this feature already had to untangle once. The
	// Kubernetes sense lives one field up as `namespaces []cluster.AgentNamespace`.
	agents []agentRow
	// agentScope is the agent the sessions list, the usage pane and the spend band are narrowed
	// to, or "" for all of them. `agentop cost --agent` is a separate process.
	//
	// A LABEL, not an index into m.agents: the rows are refetched on every `A` press and on the
	// startup gate, and their order is by cost, so an index would silently come to mean a
	// different agent the moment spending changed. The label is also what usage.ScopeToAgent
	// takes and what `agentop cost --agent` accepts, so the TUI's scope and the CLI's flag are the
	// same string — an operator can copy one into the other. The one exception is otherAgents,
	// which pools every unrecognised agent and is no label the server or the CLI knows.
	//
	// NOT PERSISTED across runs. Every other view choice here is (see Settings), and this one
	// deliberately is not: the set of agents on a proxy is a property of what is running right
	// now, and a scope restored from yesterday would narrow to an agent that may not be in the
	// window at all — which is the error case the fetch has to report rather than a state worth
	// restoring into.
	agentScope string
	// projectScope is the project label the views are narrowed to under agentScope ("" is every
	// project, otherProjects the sessions and spend that no named project holds). Enter on a
	// project sub-row sets it (#1818). Not persisted, for the reason agentScope gives.
	projectScope string
	agentsTbl    table.Model
	// agentRowDescs identifies each agentsTbl row, in row order (see rebuildAgentsTable).
	agentRowDescs []agentRowDesc
	// agentsErr is the last fetch failure, shown in the pane rather than swallowed: an empty
	// breakdown and an unreachable endpoint look identical otherwise.
	agentsErr error
	// agentsExpanded holds the agent rows that space opened ("" is All agents); a closed row has
	// no key. Not persisted across runs. agentProjects is each open row's last project fetch, and
	// agentProjectsErr the last project fetch failure. agentsCursorWant is a project sub-row the
	// cursor goes back to when its open row's fetch lands, while the cursor stays at
	// agentsCursorWantAt (see rebuildAgentsTable).
	agentsExpanded     map[string]bool
	agentProjects      map[string]agentProjectsData
	agentProjectsErr   error
	agentsCursorWant   *agentRowDesc
	agentsCursorWantAt int
	// agentsSplits is the cost per unit of each row in more than one unit, for one window at a
	// time (see agentsUnitSplitLoadedMsg). Kept off agentRow, which every poll replaces.
	agentsSplits map[agentsSplitKey]map[string]int64
	// agentsFetchedAt is when the last per-agent fetch was issued, so the open pane polls.
	agentsFetchedAt time.Time
	// agentsWindowStep is how far `w` has moved the agents pane's window past today; see
	// agentsSpan. agentsRowsWindow is the window the rows on screen answer for, which the title
	// names — "" until a reply lands.
	agentsWindowStep int
	agentsRowsWindow string
	// agentsGateOwesALook is the startup gate held open for one session list. Its reply can land
	// before the connection's first list, and the list now votes — agentChoices counts the agents
	// its sessions name — so a decline made without one is provisional. Set when the gate declines
	// on Sessions; spent by the next sessionsLoadedMsg, whatever it decides. ONE look, not a
	// watch: a later list naming a new agent must not pull the operator into the picker
	// mid-session. Where the list had already landed, the look sees what the gate saw unless the
	// list changed in the refresh between. Cleared by backToPodsPane, since it is owed by the
	// connection being left.
	agentsGateOwesALook bool
	// agentsAboveSessions is the AGENTS pane showing as the level above Sessions — entered by the
	// startup gate, or by esc from a list reached through it — rather than as an overlay `A`
	// opened. esc on it then backs out of the connection instead of returning to a caller.
	agentsAboveSessions bool
	// sessionsViaAgents is the sessions list having been reached by picking an agent, so esc on
	// it returns to the picker. Cleared by backToPodsPane.
	sessionsViaAgents bool

	pickerErr string // single-line picker error shown in footer

	// loading is true while a loadAgentsCmd is in flight. Prevents
	// concurrent `r` keypresses (or `r` during initial load) from
	// dispatching parallel ListAgents calls.
	loading bool

	// activePF is the live port-forward tunnel, if any. Closed on pod-switch
	// or quit.
	activePF cluster.PortForward

	// localDirect is true when the session view was entered via `[L]`
	// (direct connection to localEndpoint) rather than by picking a pod.
	// There is no pod to go back to, so Esc returns to the Namespaces
	// pane instead of Pods.
	localDirect bool

	// editState tracks an in-flight pipeline edit (the "e" flow).
	// editState.phase == editPhaseDone means no edit is active.
	editState editState

	// statusURL is the agent's :9093 stat-server URL via the picker's
	// port-forward; populated by portForwardReadyMsg. Used by edit.PollCmd
	// to watch /reload/status.
	statusURL string

	// editRunner is the kubectl Runner the edit flow uses for fetch/apply.
	// Set in newPickerModel to edit.DefaultRunner; tests inject a stub.
	editRunner edit.Runner

	// eventsBuiltFor is the session the events table was last built for. When it
	// differs from selectedSess the next rebuild is an OPENING, which is the only
	// moment the OpenAtOldest preference applies — every later rebuild (the
	// two-second poll, a search, a column toggle) must preserve where the operator
	// is, not re-anchor them to an end.
	eventsBuiltFor string

	// fullFetched is the set of event Seqs, per session, whose bodies have been
	// fetched for the detail pane. Reset with m.events, so it cannot outlive the rows
	// it describes.
	//
	// Tracked rather than inferred from the event: see needsFullEvent for why a
	// presence check cannot answer this for response events.
	//
	// The value is the event's exact capture, nil when the proxy had none: a capture never
	// changes, so a row opened again shows it without asking the archive again.
	fullFetched map[string]map[uint64]*pipeline.RawCapture

	// serverProjects records that this proxy honours view=summary, learned from its
	// echo on any snapshot. It decides whether the detail pane has to fetch the row
	// it opens: a proxy that predates the projection already sent whole events, and
	// asking it for one again would be a round trip for bytes agentop is holding.
	//
	// A server capability, so one flag rather than one per session.
	serverProjects bool

	// localConfigPath is the config file of the Cortex on this machine, and
	// localStatsURL is where that Cortex serves /reload/status. Both set from
	// RunOptions, and only when one answered — pipelineStore requires both, so
	// either being empty means `e` has no local target.
	//
	// Passed in rather than resolved here, like save: this package does no
	// home-directory or filesystem lookup, which is what keeps its tests off
	// $HOME.
	localConfigPath string
	localStatsURL   string

	// save persists Settings when a setting changes. A callback rather than a path
	// so this package needs no home-directory or filesystem logic, and so its tests
	// never touch $HOME. Nil disables saving, which is what every test wants.
	save func(UserSettings) error
}

// Option configures a model at construction time.
type Option func(*model)

// WithClock replaces the clock event timestamps are measured against. No production
// caller: the README demo feeds a server running on a shifted clock, and without the same
// shift here every session would read as days old and render as an absolute date.
func WithClock(fn func() time.Time) Option {
	return func(m *model) { m.now = fn }
}

// WithoutTitleScroll keeps the selected row's TITLE cell static. No production caller: the
// README demo needs the same frame on each run, and its pump waits for the ticks to stop.
func WithoutTitleScroll() Option {
	return func(m *model) { m.noTitleScroll = true }
}

// WithLocalCortex says the endpoint is this machine's Cortex, started with the config file
// configPath and serving /reload/status at statsURL, as RunOptions' LocalEndpoint,
// LocalConfigPath and LocalStatsURL say it. No production caller: the README demo needs it
// for S to open its server picker, which changes only this machine's Cortex.
func WithLocalCortex(endpoint, configPath, statsURL string) Option {
	return func(m *model) {
		m.localEndpoint, m.localConfigPath, m.localStatsURL = endpoint, configPath, statsURL
	}
}

// clock is the instant event timestamps are measured against. See model.now.
func (m *model) clock() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

// New returns a fresh model pointed at the given client. ctx governs both
// the HTTP calls and the SSE goroutine; cancelling it shuts everything down.
func New(ctx context.Context, c *apiclient.Client, opts ...Option) tea.Model {
	ctx, cancel := context.WithCancel(ctx)

	// Resolved once: sortSelection walks eventColumns to validate the persisted name,
	// and the two fields are two halves of one answer.
	sortCol, sortDesc := Settings.sortSelection()

	// The usage pane's view, restored once at startup rather than in openUsage:
	// re-entering the pane must not reset a choice made during the session.
	usageMetric, usageWindowIdx, usageGroup := Settings.usageSelection()

	// Read once here, not per refresh: the file changes only when someone runs the
	// harvester, and the sessions list refreshes every two seconds.
	sessionMeta := loadSessionMetadataForModel()

	m := &model{
		endpoint:     c.Endpoint(),
		client:       c,
		ctx:          ctx,
		cancel:       cancel,
		events:       make(map[string][]pipeline.SessionEvent),
		pane:         paneSessions,
		eventColumns: Settings.columnSelection(),
		sortCol:      sortCol,
		sortDesc:     sortDesc,
		usage:        usageState{metric: usageMetric, windowIdx: usageWindowIdx, group: usageGroup},
		timeline:     timelineState{windowIdx: Settings.timelineWindow(), cursor: -1},
		sessionsData: sessionMeta,
		sessionsTbl:  newSessionsTable(),
		eventsTbl:    newEventsTable(),
		pipelineTbl:  newPipelineTable(),
		agentsTbl:    newAgentsTable(),
		previousPane: paneNone,
		// paneNone, not the zero value: paneNamespaces is 0, and a return pane
		// of "namespaces" would send esc from the pipeline into the picker.
		pipelineReturnPane: paneNone,
		detailVp:           viewport.New(0, 0),
		searchInput:        newSearchInput(),
		lastTick:           time.Now(),
		connState:          connStateInfo{phase: connConnecting},
	}
	for _, opt := range opts {
		opt(m)
	}
	return m
}

// initSessionView fires the session-view bootstrap: SSE pump, first
// fetch, ticks. Caller must have set m.client and m.ctx.
func (m *model) initSessionView() tea.Cmd {
	m.streamCh = m.client.Stream(m.ctx, "")
	m.archivedGen++
	return tea.Batch(
		m.loadSessionsCmd(),
		m.loadArchivedCmd(),
		m.loadPipelineCmd(),
		// Asks whether this proxy is running enough agents to be worth a picker. Batched, so
		// it costs the first frame nothing; see startupAgentsGateCmd for why it hangs off
		// initSessionView rather than Init.
		m.startupAgentsGateCmd(),
		streamPump(m.streamCh),
		tickCmd(),
		refreshTickCmd(),
		// The spend strip's chain starts HERE rather than in Init, so it also starts when
		// the user backs out to the pod picker and enters a DIFFERENT pod: Init runs once,
		// but m.client is replaced on every re-entry, and a chain armed against the old one
		// would report the previous pod's spend. startSpendPolling bumps the generation, so
		// re-entry replaces the chain rather than adding a second one.
		m.startSpendPolling(),
	)
}

// backToPodsPane returns the picker to the Pods pane, tearing down the
// current session view (SSE pump, ticks) and port-forward. The pod list
// is preserved so the user picks a different pod immediately. A fresh
// ctx / cancel is derived from m.parentCtx so the next session-view
// entry has a usable context.
//
// When the session was entered via `[L]` there is no pod to return to,
// so the destination is the Namespaces pane instead.
func (m *model) backToPodsPane() {
	// Cancel current ctx — stops the SSE goroutine and any in-flight
	// session/pipeline fetches.
	if m.cancel != nil {
		m.cancel()
	}
	// Close the active PF (also waits for stderr-drain to flush).
	if m.activePF != nil {
		_ = m.activePF.Close()
		m.activePF = nil
	}
	// The status URL described that forward, so it dies with it. Not merely
	// tidy: it is one of the four fields pipelineStore reads to decide an edit
	// targets a pod, and a URL for a closed forward is never the right answer.
	// portForwardReadyMsg sets a fresh one for the next pod.
	m.statusURL = ""

	// Reset session-view state so the next pod starts fresh.
	m.client = nil
	m.streamCh = nil
	m.sessions = nil
	// The list halves go with it: the next pod's lists start from what that pod's proxy holds,
	// not from the one just left.
	m.resident, m.archived = nil, nil
	m.archivedAt, m.archivedFetching = time.Time{}, false
	m.archivedGen++
	m.events = make(map[string][]pipeline.SessionEvent)
	// In lockstep with m.events: a Seq recorded as fetched must not survive the rows
	// it described, or the next session to reuse that Seq would be assumed complete.
	m.fullFetched = nil
	// In lockstep with m.events, and the one case where the gauge's remembered figure is
	// genuinely void rather than merely unsupported by what is held: a different pod is a
	// different workload, so the same session id now means someone else's conversation. Left
	// behind, an id present on both pods with a matching event count takes the length-check
	// hit and reports the previous pod's context. sessionContextFor reallocates lazily.
	m.contextRun = nil
	// In lockstep with m.events. A count describing a session whose events are gone is
	// the bug that made this map per-session in the first place, just with a narrower
	// window: re-entering the events pane on a matching id before its snapshot lands.
	m.olderNotFetched = nil
	// A different pod is a different aggregator: keep the view options the
	// operator chose, drop the data they described.
	m.usage.snap = nil
	m.usage.err = nil
	m.usage.lastFetch = time.Time{}
	// Invalidate anything in flight against the old pod: its reply must not land
	// as if it described the new one.
	m.usage.reqSeq++
	m.usage.tickGen++
	// And the timeline: a session id on the new pod is someone else's session.
	m.timeline = timelineState{windowIdx: m.timeline.windowIdx, cursor: -1, reqSeq: m.timeline.reqSeq + 1, tickGen: m.timeline.tickGen + 1}
	m.revealSeq, m.revealSess = 0, ""
	// Same for the spend strip, and for the same reason. Not optional just because the
	// strip is always on: a strip left showing the previous pod's dollars while the
	// operator picks a new one is a figure attributed to the wrong workload, which is
	// worse than a blank strip. invalidate bumps both generations, so a reply already in
	// flight against the old pod is dropped rather than applied.
	m.spend.invalidate()
	m.eventCt = 0
	// Same reason as eventCt: the new pod's pipeline must not inherit the old
	// pod's plugin-run counts.
	m.pluginRuns = nil
	m.lastCt = 0
	m.rate = 0
	m.pipeline = nil
	// Drop the cached /v1/plugins snapshot too — a different pod is a
	// different framework instance with potentially different plugin
	// versions registered. The next `P` press refetches.
	m.catalog = nil
	// pickerHarvested and pickerShowing are deliberately NOT reset here. They are edge-derived: the
	// next refresh tick recomputes "is the picker showing", finds it disagrees with the recorded
	// pickerShowing, and clears the budget on that inequality. Resetting them here would make this
	// a second writer of state that already has exactly one.
	//
	// The backoff describes THE POD BEING LEFT, so it must not price the next one's first
	// harvest. Those misses were recorded against a session list that is now gone (m.sessions is
	// cleared just above), and a different pod is a different set of sessions with a different
	// chance of being nameable. Left behind, six fruitless harvests here mean the next pod's list
	// waits the 3m cap before its first scan instead of untitledSettleDelay — measured, not
	// supposed.
	m.untitledMisses = 0
	// AND THE SET THAT PRICES IT. Leaving it behind carried the previous pod's unnamed ids into
	// the next connection, where a shared id — the `default` bucket every pod has, or a redeployed
	// agent reusing one — read as "already counted" and lost its fresh-row reset, counting a miss
	// it had not earned. The scoring rebuild above also clears this on the first harvest after the
	// list empties, so this assignment is not what closes the hole; it is here because this
	// function's job is to discard what described the pod being left, and the set describes it.
	m.untitledCounted = nil
	// The startup gate's owed look belongs to the connection being left. Kept, the next pod's
	// first list would spend it against the rows the last pod reported.
	m.agentsGateOwesALook = false
	m.agentsAboveSessions = false
	m.sessionsViaAgents = false
	m.previousPane = paneNone
	// Same reason: a return pane recorded against the pod being left would send
	// the next `P`-then-esc back into a pane belonging to the previous connection.
	m.pipelineReturnPane = paneNone
	// Close the column picker with the pane it belongs to. The paneEvents gates
	// on the key block and in View() make it inert and invisible once we leave,
	// but the flag itself outlives the pane: entering a session on the next pod
	// puts m.pane back to paneEvents and the popup nobody reopened is there
	// again, owning the keyboard until the user finds esc.
	m.colPicker = false
	// S's picker and its reason too, for the same reason: they name an agent and a value in force
	// read off the connection being left. A switch already in flight is not cancelled — it writes
	// this machine's config whichever pane is up, and its flash is still true when it lands.
	m.closeServerPanels()
	m.detailEvent = nil
	m.detailPlugin = nil
	m.selectedSess = ""
	m.selectedEventKey = eventKey{}
	// A search names rows of the connection being left, so it goes with it — except on the two
	// pickers, which list the cluster rather than the connection, and on the help overlay,
	// whose search lasts until agentop exits.
	for t := range m.search {
		if t != paneNamespaces && t != panePods && t != targetHelp {
			delete(m.search, t)
		}
	}
	m.resetDetailSearch()
	m.searching = false
	m.searchInput.SetValue("")
	// The prompt's line comes off the height budget while it is open, so dropping the flag
	// has to give it back — see layout().
	m.layout()
	// Every table keeps its own copy of its query, and only some panes rebuild here, so each
	// target is redrawn against what is left: a query deleted from the map under a table left
	// its highlights on screen and n moving between them.
	m.redrawSearches()
	m.visibleRows = nil
	m.connState = connStateInfo{phase: connConnecting}

	// Re-derive ctx for the next session view.
	m.ctx, m.cancel = context.WithCancel(m.parentCtx)

	if m.localDirect {
		// Entered via `[L]`: no pod was ever selected, so the Pods pane
		// would render an empty table for a namespace the user never
		// picked. Go back to where they actually were.
		m.localDirect = false
		m.pane = paneNamespaces
		return
	}
	m.pane = panePods
}

// syncHelpViewport (re)builds the help overlay's content and sizes its
// viewport to the current terminal. Called when the overlay opens and on
// every resize while it's open, so the body re-wraps and the scroll range
// stays correct. resetScroll is true only on open — a resize should keep
// the reader where they were.
//
// THE BODY ACTUALLY RE-WRAPS NOW. This comment claimed it did while
// helpBodyLines took no width at all — it built one width-blind string and the
// viewport clipped whatever overran, so the overlay's longest line lost its
// second half on an 80-column terminal and said nothing about it. The wrap
// budget is the terminal minus the frame the panel draws around the viewport.
func (m *model) syncHelpViewport(resetScroll bool) {
	frameW := styleBorder.GetHorizontalBorderSize() + helpPadX*2
	body := helpBodyLines(m.pane, m.width-frameW)
	w, h := helpViewportSize(m.width, m.height, helpBodyWidth(body))
	m.helpVp.Width = w
	m.helpVp.Height = h
	// The overlay lays itself out — each group wraps its descriptions under a hanging indent —
	// so its drawn lines are what search reads; there is no unwrapped form to match.
	m.helpDoc.setLines(strings.Split(body, "\n"), 0)
	m.helpVp.SetContent(m.helpDoc.render(m.searchQuery(targetHelp)))
	if resetScroll {
		m.helpVp.GotoTop()
		return
	}
	// Keeping the reader where they were still means clamping to what the new size
	// can show. Height is a plain field, so assigning it above moved maxYOffset
	// without touching YOffset, and SetContent only clamps against the LINE COUNT —
	// so growing the terminal under a scrolled-down overlay left the offset past the
	// bottom, rendering the body with dead space below it. SetYOffset is the
	// clamping setter, and a no-op when the offset is already in range.
	m.helpVp.SetYOffset(m.helpVp.YOffset)
}

// Init fires the initial fetch + starts the SSE pump and the tick.
// In picker mode (paneNamespaces), it loads the agent list instead.
func (m *model) Init() tea.Cmd {
	// The harvest runs alongside whatever the pane loads, never before it. It is the one
	// startup task with no bearing on what the first frame shows: the metadata file already on
	// disk names every session the last run saw, so a harvest only ever ADDS titles — and
	// reading a large ~/.claude takes about as long as everything else at startup put
	// together. Batched rather than sequenced so neither waits on the other.
	// Stamped here, not on arrival: the sessions pane's backoff is measured from when a harvest
	// STARTS, so leaving it zero would make its first tick look overdue by the whole age of the
	// clock regardless of when this harvest actually ran.
	if m.harvest != nil {
		m.harvesting = true
		m.lastHarvest = time.Now()
	}
	if m.pane == paneNamespaces {
		// Picker mode — load agents, then idle until user picks a pod.
		m.loading = true
		// INIT'S HARVEST *IS* THE FIRST VISIT'S ARRIVAL HARVEST, so record the arrival here: the
		// operator is already on paneNamespaces when this runs, and the picker's rule is one walk
		// per visit. Without this the first tick walked the whole transcript tree a SECOND time
		// about two seconds into startup. The retired interval was what used to hide that.
		//
		// BOTH FIELDS, because either alone leaves the double scan in place. pickerHarvested is
		// the spent budget; pickerShowing is what stops the first tick from reading this as a
		// fresh arrival into the picker and clearing that budget again. They are one fact — "the
		// picker is showing and its scan is done" — and Init is where it first becomes true.
		m.pickerHarvested = true
		m.pickerShowing = true
		return tea.Batch(loadAgentsCmd(m.ctx, m.lister), harvestCmd(m.harvest))
	}
	return tea.Batch(m.initSessionView(), harvestCmd(m.harvest))
}

// loadPipelineCmd fetches /v1/pipeline. The plugin composition is static for
// the life of a process, but the view also carries each plugin's live
// Metrics counters — so a single fetch at startup would freeze them at zero,
// which on a fresh proxy is every number a user ever sees. It is refetched
// when a metrics-bearing pane is open; see refreshTickMsg.
func (m *model) loadPipelineCmd() tea.Cmd {
	return func() tea.Msg {
		pv, err := m.client.GetPipeline(m.ctx)
		if err != nil {
			// Report as a load with no view so the in-flight flag clears; a
			// failure that left it set would wedge refresh for the session.
			return pipelineLoadedMsg(nil)
		}
		return pipelineLoadedMsg(pv)
	}
}

// catalogLoadedMsg carries the result of /v1/plugins. Distinct from
// pipelineLoadedMsg because the catalog is the registered set, not
// the active chain.
type catalogLoadedMsg struct {
	catalog *apiclient.PluginCatalog
	err     error
}

// loadCatalogCmd fetches /v1/plugins: on each `P`, for the pipeline pane's
// available rows, and kept on the model for the pipeline editor.
func (m *model) loadCatalogCmd() tea.Cmd {
	return func() tea.Msg {
		cat, err := m.client.GetPluginCatalog(m.ctx)
		return catalogLoadedMsg{catalog: cat, err: err}
	}
}

// tick schedules every tick this package arms. It is tea.Tick, as a var so the package's
// tests can fire a tick at once and read the interval it was given. Nothing in production
// writes it.
var tick = tea.Tick

func tickCmd() tea.Cmd {
	return tick(time.Second, func(t time.Time) tea.Msg { return tickMsg(t) })
}

func refreshTickCmd() tea.Cmd {
	return tick(refreshInterval, func(t time.Time) tea.Msg { return refreshTickMsg(t) })
}

// loadSessionsCmd fetches the resident session list, /v1/sessions without the archive's rows: a
// handful of sessions, cheap enough for every refresh tick. The archive's rows are merged in from
// the last archived fetch (mergeSessions), so the list on screen still holds every session
// neither a restart nor an eviction takes away.
func (m *model) loadSessionsCmd() tea.Cmd {
	return func() tea.Msg {
		list, err := m.client.ListSessions(m.ctx)
		if err != nil {
			return errMsg{where: "list sessions", err: err}
		}
		return sessionsLoadedMsg(list)
	}
}

// loadArchivedCmd fetches the archive-only rows, ?archived=true minus the resident ones. That
// response is the whole retained history — rebuilt and re-encoded by the server per request, a
// megabyte at a thousand sessions (#2469) — so it runs only at startup, after an erase, on the
// slow timer (archivedRefreshInterval), and when a session leaves the resident list
// (sessionsLoadedMsg): an eviction is the moment a row moves from one list to the other, and
// waiting for the timer would take it off the screen.
func (m *model) loadArchivedCmd() tea.Cmd {
	m.archivedFetching = true
	gen := m.archivedGen
	return func() tea.Msg {
		list, err := m.client.ListSessionsArchived(m.ctx)
		if err != nil {
			return archivedLoadedMsg{gen: gen, err: err}
		}
		rows := make([]session.SessionSummary, 0, len(list.Sessions))
		for _, s := range list.Sessions {
			if s.Resident != nil && !*s.Resident {
				rows = append(rows, s)
			}
		}
		return archivedLoadedMsg{gen: gen, rows: rows}
	}
}

// mergeSessions is the client-side half of the server's ?archived=true rule (core/sessionapi
// withArchivedRows): the resident rows as they are, then the archive-only rows the resident list
// does not hold, ordered by UPDATED as the server orders them. With no archived rows it returns
// the resident list unchanged, so a proxy without an archive keeps its own ordering.
func mergeSessions(resident, archived []session.SessionSummary) []session.SessionSummary {
	if len(archived) == 0 {
		return resident
	}
	held := make(map[string]bool, len(resident))
	for _, s := range resident {
		held[s.ID] = true
	}
	out := make([]session.SessionSummary, 0, len(resident)+len(archived))
	out = append(out, resident...)
	for _, s := range archived {
		if !held[s.ID] {
			out = append(out, s)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	return out
}

// streamPump returns a tea.Cmd that blocks on the stream channel for one
// message, emits a streamMsg (or streamClosedMsg if the channel closed),
// and schedules itself again. This keeps all state mutation on the Tea
// event loop — no concurrent access to m.
func streamPump(ch <-chan apiclient.StreamEvent) tea.Cmd {
	return func() tea.Msg {
		ev, ok := <-ch
		if !ok {
			return streamClosedMsg{}
		}
		return streamMsg(ev)
	}
}

// snapshotCmd fetches a single session's full event list. Used when the
// user drills into a session the stream hasn't fully populated yet (e.g.
// events that predate Subscribe).
func (m *model) snapshotCmd(id string) tea.Cmd {
	// Read here, on the Update goroutine, not in the closure: the closure runs on its own.
	gen := m.eraseGen
	windows := m.linkedInto(id)
	return func() tea.Msg {
		view, err := m.client.GetSession(m.ctx, id)
		if err != nil {
			return errMsg{where: "snapshot " + id, err: err}
		}
		older := 0
		if view.TotalEvents > len(view.Events) {
			older = view.TotalEvents - len(view.Events)
		}
		view.Events = mergeLinked(view.Events, inWindow(fetchLinked(m.ctx, m.client, id, windows), view))
		return snapshotLoadedMsg{
			id: id, events: view.Events, olderNotFetched: older, serverOldest: view.OldestSeq,
			projected: view.View == apiclient.SummaryView, gen: gen,
		}
	}
}

// Update handles every message + dispatches the next Cmd, and repaints the whole
// screen when the message changed panes.
//
// THE REPAINT IS A BACKSTOP, not the fix for #1461: Run turns autowrap off, which is
// what keeps a row the terminal draws wider than bubbletea measured from scrolling the
// screen. But bubbletea's renderer skips a row equal to the one it drew there last, and
// the box edges are the same on every pane, so any drift that still
// reaches the screen — a terminal that ignores DECAWM, a write from outside the
// renderer — would otherwise stay on those rows until a resize. A pane change is the
// moment the operator is looking at a new screen, so it is when a stale row costs most
// and a repaint costs least: one frame, at 60fps.
//
// Decided HERE, around the dispatch, rather than at the thirty-odd places that assign
// m.pane, so a pane change added later cannot forget it.
func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	before, reserved := m.pane, m.spendDrawerReservesRows()
	next, cmd := m.update(msg)
	cmd = tea.Batch(cmd, m.armTitleScroll())
	if m.spendDrawerReservesRows() != reserved {
		// The drawer's rows depend on the pane now, and no other layout() call sees every pane change.
		m.layout()
	}
	if m.pane != before {
		if before == paneEvents && m.detailSearching() {
			m.cancelDetailSearch() // an answer that already landed stays, for n on the way back
		}
		cmd = tea.Batch(tea.ClearScreen, cmd)
	}
	return next, cmd
}

func (m *model) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {

	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.layout()
		// Re-size the help body too if it's currently up, preserving the
		// reader's scroll position.
		if m.helpVisible {
			m.syncHelpViewport(false)
		}
		return m, nil

	case tickMsg:
		m.flushSessionsTable()
		// In picker mode, skip the rate calculation — m.client may be nil
		// after a back-out. Keep the ticker alive so it's ready when the
		// user re-enters a session.
		if m.pane == paneNamespaces || m.pane == panePods {
			return m, tickCmd()
		}
		now := time.Time(msg)
		// Rate over the last tick.
		delta := now.Sub(m.lastTick).Seconds()
		if delta > 0 {
			m.rate = float64(m.eventCt-m.lastCt) / delta
		}
		m.lastTick, m.lastCt = now, m.eventCt
		return m, tickCmd()

	case sessionsLoadedMsg:
		// The server list says what the proxy holds: what is LIVE, and, where it
		// runs a session archive, what is only on disk. It does not say what is
		// worth keeping on screen.
		//
		// This used to drop cached events for every session the list omitted, and
		// bounce the user back to the sessions pane. The session store is
		// in-memory and per-pod, so agentop's copy can be the only copy: a proxy
		// without a session archive lists nothing after a restart (one with an
		// archive lists everything it holds, and the sessions it omits are then
		// few), and any blip that empties /v1/sessions arrives as a normal
		// message, not an error. Either destroyed the events someone was
		// mid-investigation on, about two seconds after they looked away. That is
		// #870.
		//
		// Cached events are now released in exactly one place: when the user
		// returns to the picker and selects a different session (see keys.go).
		// Nothing here deletes, and nothing here changes the focused pane.
		//
		// A session this list held that the new one does not, and no archived row holds, has
		// been evicted or the proxy restarted: fetch the archived rows at once, because the
		// eviction is the moment the row moves from this list to that one, and the merge below
		// would otherwise take it off the screen until the slow timer ran. A blip that empties
		// the list (#870, above) triggers the same fetch once and settles; the next list has
		// nothing left to lose.
		refetchArchived := false
		for _, prev := range m.resident {
			if !slices.ContainsFunc(msg, func(s session.SessionSummary) bool { return s.ID == prev.ID }) &&
				!slices.ContainsFunc(m.archived, func(s session.SessionSummary) bool { return s.ID == prev.ID }) {
				refetchArchived = true
				break
			}
		}
		m.resident = msg
		m.sessions = mergeSessions(msg, m.archived)
		m.connState.phase = connOpen
		m.rebuildSessionsTable()
		// agentChoices, not m.agents: the pane can be open on agents only sessions name, and
		// their SESSIONS cells move with this list.
		if len(m.agentChoices()) > 0 {
			m.rebuildAgentsTable()
		}
		// The startup gate's one look at a session list, owed when it declined before this list
		// could vote. Only from Sessions, for the reason the gate itself gives.
		if m.agentsGateOwesALook {
			m.agentsGateOwesALook = false
			if m.pane == paneSessions {
				m.enterAgentsAtStartup()
			}
		}
		if m.pane == paneEvents {
			m.rebuildEventsTable()
		}
		if refetchArchived && !m.archivedFetching {
			return m, m.loadArchivedCmd()
		}
		return m, nil

	case archivedLoadedMsg:
		// A reply from a session view already left (backToPodsPane cancels its ctx mid-fetch)
		// describes another pod's archive: drop it, and leave the flag alone — the view it
		// belongs to started its own fetch.
		if msg.gen != m.archivedGen {
			return m, nil
		}
		// The archived half of the list, on its own cadence (loadArchivedCmd). Re-merged with the
		// last resident reply, so an eviction the disappearance trigger fetched for lands here
		// within one tick of leaving the resident list, and an erase lands with its row gone.
		m.archivedFetching = false
		if msg.err != nil {
			// Not a connection failure: the resident list and the stream can be healthy, and
			// this fetch is the expensive one (see loadArchivedCmd). archivedAt was not
			// advanced, so the next tick retries on its own rather than the flag holding the
			// timer off for the rest of the run.
			m.fail("list archived failed: " + msg.err.Error())
			return m, nil
		}
		m.archivedAt = m.clock()
		m.archived = msg.rows
		m.sessions = mergeSessions(m.resident, msg.rows)
		m.rebuildSessionsTable()
		if len(m.agentChoices()) > 0 {
			m.rebuildAgentsTable()
		}
		return m, nil

	case nicknameSavedMsg:
		m.nicknameSaved(msg)
		return m, nil

	case harvestedMsg:
		// THE ONLY PLACE harvesting IS CLEARED, and harvestCmd always returns a harvestedMsg —
		// on success, on a harvester error (which it swallows) and on a nil map alike — so the
		// flag is held for exactly one in-flight scan. That total coverage is the invariant:
		// any future path that can drop this message instead of delivering it latches
		// harvesting = true and silently disables every later harvest, in both the picker and
		// the sessions pane, for the life of the process. There is no watchdog. A harvest that
		// cannot report must still send this message.
		m.harvesting = false
		// COUNT THE MISS BEFORE THE MERGE, since the merge is what would hide it. A harvest that
		// named nothing NEW leaves every unnamed row unnamed, so the settle gate stays satisfied
		// and the next tick would walk the tree again at the same cadence; untitledBackoff is what
		// turns that into a widening retry. Reset on any harvest that named something, so a tree
		// which starts producing titles returns to the fast cadence at once.
		//
		// "NAMED SOMETHING" MEANS A TITLE THIS MODEL DID NOT ALREADY HAVE, not a non-empty result.
		// An incremental harvest returns the whole merged map — every session it has ever seen —
		// so len(msg.meta) > 0 is true on every call once the file exists, and counting that as
		// progress would leave the backoff permanently reset and the loop intact.
		// SCORED ONLY WHEN THERE ARE ROWS TO SCORE IT AGAINST. harvestNamedSomething asks whether
		// this result names a session m.sessions holds and could not name, so with that list empty
		// the answer is false no matter how much the harvest learned. Counting it would move the
		// backoff on no evidence, and it is the common case rather than a corner: Init harvests
		// before the session fetch it is batched alongside has returned, and backing out to the
		// picker sets m.sessions to nil, so every picker-mode harvest lands with zero rows. The
		// picker now harvests on arrival, which is the normal way in — so without this guard the
		// ordinary path to a session list would inflate untitledMisses several steps before the
		// first row was ever drawn, and the backoff would start already widened.
		//
		// UNSCOREABLE IS NEITHER, so the counter holds rather than resetting: a harvest nobody
		// could judge is no reason to believe the tree started producing titles either.
		//
		// AN UNNAMED ROW THIS SCORING HAS NOT SEEN BEFORE RESETS THE COUNTER, whatever the harvest
		// found, because the accumulated penalty was earned by OTHER rows. A row that can never be
		// named pins untitledMisses at the cap, and the next session to appear is a fresh question
		// the tree has never been asked — making it wait out a 3m backoff earned by a different
		// session is the bug. Ordered before the miss count so a tick that both gains a new row and
		// fails to name anything resets rather than incrementing: the new row has not been tried
		// yet, so there is no evidence against it to count.
		//
		// THE SET IS REBUILT ON EVERY HARVEST, INCLUDING UNSCOREABLE ONES, and that is outside the
		// len() > 0 guard for a reason the guard itself cannot serve. The guard decides whether
		// there is EVIDENCE to score; the set records WHAT WAS ON SCREEN when it was last asked.
		// Those are different questions, and keeping the set inside the guard answered the second
		// one with a stale snapshot: an empty list left the previous list's ids in place, so a
		// session that left and came back with no non-empty scoring in between was read as
		// "already counted" and inherited the full 3m cap for its first title — measured at
		// misses=9, which is the very defect the fresh-row reset exists to remove. An empty list
		// has no unnamed rows, so rebuilding here correctly empties the set, and the returning row
		// is new again.
		// THROUGH countUntitled's shared walk, so the gate's untitledFresh and this scoring judge
		// "unnamed and not yet counted" by one definition. The gate forgives the backoff on that
		// answer; this records it. If the two ever disagreed, an arrival would be forgiven and
		// never recorded (harvesting every tick forever) or recorded without being forgiven (the
		// defect this PR is about).
		counted, fresh := m.countUntitled()
		// ASSIGNED BEFORE THE BRANCH, so every harvest records what it judged. Doing it only on one
		// arm would leave the set describing some earlier tick, and the next new row would be
		// compared against a stale snapshot.
		m.untitledCounted = counted
		if len(m.sessions) > 0 {
			switch {
			case fresh:
				m.untitledMisses = 0
			case m.harvestNamedSomething(msg.meta):
				m.untitledMisses = 0
			default:
				m.untitledMisses++
			}
		}
		// Merge, never replace. The harvest sees one agent's config dir, while the map it is
		// merging into was loaded from a file that may carry entries from another dir or from a
		// transcript since pruned — the same reason the harvester itself upserts. Replacing
		// would blank titles the viewer is already showing.
		//
		// A failed or empty harvest is silent and identical: the viewer is open, so there is
		// nowhere to report without corrupting the frame, and the cost is a column that stays as
		// it was. main warns about what it can before the alt screen goes up.
		if m.mergeHarvest(msg.meta) {
			// Repaint what names sessions. The sessions table is the only place a title is
			// rendered into a cell; every other user of sessionLabel builds its text on each
			// View, so those pick the new names up on the next frame with nothing to do here.
			//
			// Two inputs name a session now, not one: this map and the served title on
			// m.sessions (see sessionTitleFor). Only the harvest needs a rebuild triggered
			// here, because m.sessions is replaced by the two-second list refresh, which
			// rebuilds the table on its own path. So the dependency set is wider than this
			// call site suggests — a future input that names sessions and does NOT already
			// rebuild needs its own repaint.
			m.rebuildSessionsTable()
		}
		return m, nil

	case agentRowsLoadedMsg:
		// NO REQUEST-ID GUARD, unlike usageLoadedMsg below: the one view option this fetch has
		// is the window, so a reply for any other window than the pane's is dropped, and two
		// replies for the same one carry the same question — the later is simply fresher. Only
		// a background refresh can be outrun that way, since `w` moves the window on the pane.
		if msg.open == agentsOpenNever && msg.window != m.agentsSpanDef().window {
			return m, nil
		}
		m.agentsErr = msg.err
		if msg.err == nil {
			m.agents = msg.rows
			m.agentsRowsWindow = msg.window
		}
		switch {
		case msg.open == agentsOpenNever:
			// A background refresh. Repaint only if the reader is standing on the pane;
			// otherwise the rows are just kept warm.
			if m.pane == paneAgents {
				m.rebuildAgentsTable()
			}
		case msg.open == agentsOpenAtStartup:
			// THE GATE, and the one path here that is allowed to decline in silence. Nobody
			// asked for this fetch: the operator asked for the sessions view and got it, so an
			// error line about a pane they never requested competes with the connection message
			// the pane they ARE looking at will print for itself. m.agentsErr is set above either
			// way, so a later `A` press reports what happened rather than showing an empty grid.
			//
			// ONLY FROM SESSIONS: the reply lands a round trip after the view opened, and an
			// operator who has already moved is left where they are.
			if msg.err == nil && m.pane == paneSessions {
				// A decline here may have been made before the first session list landed, so
				// that list gets one look. See agentsGateOwesALook.
				m.agentsGateOwesALook = !m.enterAgentsAtStartup()
			}
		case msg.err != nil:
			// The `A` press cannot open a pane whose contents failed to load, and it must not
			// fail silently either.
			m.fail("agents: " + msg.err.Error())
		default:
			// msg.from, not m.pane: the caller was resolved when `A` was pressed, and this
			// runs a round trip later. See agentRowsLoadedMsg.from.
			m.enterAgents(msg.from)
		}
		// AND THE PIPELINE WITH THE ROWS, because the pane's SERVER column and S read the router's
		// config off it, and nothing else refetches it off the pipeline panes: an `agentop server
		// use` run in a shell since then would otherwise show here only after a restart, and S
		// would open with its cursor on a value the proxy no longer runs.
		// The band and drawer follow the pane this reply may just have entered, or the rows a
		// background refresh reordered under the cursor — the one transition no keypress
		// sees, since `A` enters a round trip after the press. See syncSpendScope.
		sync := m.syncSpendScope()
		// The open rows refetch their projects with the rows: the poll, `w`, `A` and esc all come
		// here.
		projects := m.fetchOpenProjectsCmd()
		var splits tea.Cmd
		if msg.err == nil {
			splits = m.fetchAgentRowSplitsCmd()
		}
		if m.client != nil && !m.pipelineFetching {
			m.pipelineFetching = true
			return m, tea.Batch(m.loadPipelineCmd(), sync, projects, splits)
		}
		return m, tea.Batch(sync, projects, splits)

	case agentProjectsLoadedMsg:
		if msg.window != m.agentsSpanDef().window {
			return m, nil
		}
		// A failed fetch keeps the sub-rows it has, with the error under the table.
		m.agentProjectsErr = msg.err
		if msg.err == nil {
			if m.agentProjects == nil {
				m.agentProjects = map[string]agentProjectsData{}
			}
			m.agentProjects[msg.agent] = msg.data
		}
		var splits tea.Cmd
		if msg.err == nil {
			splits = m.fetchProjectSplitsCmd(msg.agent, msg.data)
		}
		if m.pane == paneAgents {
			m.rebuildAgentsTable()
			// The rebuild can move the cursor onto the scoped sub-row.
			return m, tea.Batch(m.syncSpendScope(), splits)
		}
		return m, splits

	case agentsUnitSplitLoadedMsg:
		// A split for another window than the pane's is stale; a failed one changes nothing.
		if msg.err != nil || msg.key.window != m.agentsSpanDef().window {
			return m, nil
		}
		if m.agentsSplits == nil {
			m.agentsSplits = map[agentsSplitKey]map[string]int64{}
		}
		maps.DeleteFunc(m.agentsSplits, func(k agentsSplitKey, _ map[string]int64) bool { return k.window != msg.key.window })
		m.agentsSplits[msg.key] = msg.byUnit
		if m.pane == paneAgents {
			m.rebuildAgentsTable()
		}
		return m, nil

	case usageLoadedMsg:
		// Discard anything but the newest request's reply. Two rapid `w` presses
		// leave two requests in flight; without this an out-of-order response
		// repaints a stale window under the current heading. Comparing an id
		// rather than the view fields means a future option cannot silently
		// escape the check.
		if msg.req != m.usage.reqSeq {
			return m, nil
		}
		m.usage.loading = false
		if msg.err != nil {
			if errors.Is(msg.err, apiclient.ErrNotFound) {
				m.usage.err = errUsageUnsupported
			} else {
				m.usage.err = msg.err
			}
			return m, nil
		}
		m.usage.err = nil
		m.usage.snap, m.usage.windowUnits = msg.snap, msg.windowUnits
		m.usage.agentLatency, m.usage.latencyErr = msg.agentLatency, msg.latencyErr
		m.usage.olderProxy = msg.olderProxy
		m.usage.lastFetch = time.Now()
		return m, nil

	case timelineLoadedMsg:
		m.handleTimelineLoaded(msg)
		return m, m.harvestForTimeline()

	case timelineTickMsg:
		return m, m.handleTimelineTick(msg)

	case titleScrollMsg:
		return m, m.handleTitleScroll(msg)

	case usageTickMsg:
		// Stop when the pane loses focus, and drop ticks from a previous visit:
		// a quick exit and re-entry would otherwise leave two chains alive, each
		// rescheduling its own successor.
		if m.pane != paneUsage || msg.gen != m.usage.tickGen {
			return m, nil
		}
		return m, tea.Batch(m.fetchUsage(), usageTick(m.usage.tickGen))

	case refreshTickMsg:
		// On each tick, not on reconnect: the updater writes the file after the
		// restarted proxy serves, so a reconnect usually reads the old result.
		m.readUpdateNotice()
		// ARRIVING AT THE PICKER ENDS ITS ONE-HARVEST-PER-VISIT BUDGET. Detected here, on the
		// edge, so the two dozen places that assign m.pane do not each have to remember to clear
		// it — and so one added later cannot quietly skip the harvest by inheriting a set flag.
		//
		// THE EDGE IS INTO THE PICKER AS A WHOLE, not into either of its panes. A visit spans
		// both: enter on a namespace goes to panePods and esc comes back, and keying the budget
		// on raw pane equality made each of those hops a fresh visit — so drilling into a
		// namespace and backing out re-walked the entire transcript tree per hop, which is the
		// opposite of what one-per-visit is for. What matters is whether the operator is newly
		// in the picker at all, so that is what the edge compares.
		if showing := m.pane == paneNamespaces || m.pane == panePods; showing != m.pickerShowing {
			m.pickerShowing = showing
			m.pickerHarvested = false
		}
		// In picker mode, skip the fetch — m.client may be nil after a
		// back-out. Keep the ticker alive so it's ready when the user
		// re-enters a session.
		if m.pane == paneNamespaces || m.pane == panePods {
			// HARVEST ON ARRIVAL, EXACTLY ONCE PER VISIT, so a session started in another terminal
			// is named by the time the user scrolls to it. This is the one pane where someone may
			// sit for minutes with nothing else refreshing the titles on screen.
			//
			// pickerHarvested is the spent budget and pickerShowing is the arrival edge; Init sets
			// both for the first visit. There is no interval on purpose — the scan is opportunistic
			// idle-time work, so it belongs at the moment of arrival rather than on a clock some
			// earlier harvest set. See the comment above refreshInterval.
			//
			// Riding the existing refresh ticker rather than a second tea.Tick: one timer is easier
			// to reason about than two, and this branch already returns on every tick. That is how
			// the scan is DELIVERED, not what paces it.
			//
			// These panes hold no session rows, so nothing here can tell a fruitless walk from a
			// useful one, and the sessions pane's backoff cannot help because this path does not
			// consult it. One walk per visit is the most they can sensibly ask for.
			if m.harvest != nil && !m.harvesting && !m.pickerHarvested {
				m.harvesting = true
				m.pickerHarvested = true
				m.lastHarvest = time.Now()
				return m, tea.Batch(harvestCmd(m.harvest), refreshTickCmd())
			}
			return m, refreshTickCmd()
		}
		// RE-HARVEST FOR THE SESSIONS LIST, which is a picker as much as the two panes below
		// are: it gains a row whenever a session appears and cannot name it without re-reading
		// the transcripts. Gated on a row that is actually unnamed AND settled, so a list whose
		// titles are all known triggers nothing — see untitledSettled.
		//
		// ONLY WHILE THIS PANE IS THE VISIBLE ONE. m.pane is exactly that — the panes above
		// return before reaching here — so the check is the pane equality itself, and a harvest
		// never runs on behalf of a list nobody is looking at.
		//
		// BACKED OFF BY untitledBackoff rather than the flat settle delay, because a session that
		// can never be named keeps this gate satisfied forever: without the backoff an unnameable
		// row re-walks the transcript tree every untitledSettleDelay for a title that is not
		// coming. See untitledMisses.
		//
		// EXCEPT FOR A ROW THE BACKOFF WAS NEVER EARNED AGAINST, which is what untitledFresh asks
		// and what the scoring reset alone could not deliver. The reset in the harvestedMsg
		// handler only runs after a harvest COMPLETES, so on the tick where a new session first
		// appears the counter still holds the previous rows' penalty — and the gate is what
		// decides whether that harvest ever starts. An unnameable row at the cap therefore made a
		// brand-new settled session wait 3m for its first title, measured on the real Update loop,
		// which is the very bug the reset was added to fix: the reset fires only on the harvest
		// after the one the new row needed. Asking here closes it, because this is the only place
		// the decision is actually made.
		//
		// STARTED HERE, NOT RETURNED FROM HERE. This pane's tick must still reach the session
		// fetch at the bottom of this branch, so the harvest is batched into that return rather
		// than short-circuiting it — returning early instead would trade the titles for the
		// 2s refresh of every other cell in the row.
		var harvestNow tea.Cmd
		// ONE now FOR THE WHOLE DECISION, so the backoff and the settle test are provably
		// answered about the same instant rather than two readings of the clock a few
		// microseconds apart.
		now := time.Now()
		// PRICED AT THE FLOOR FOR A FRESH ROW. untitledSettleDelay rather than zero, so a new
		// session still waits for its transcript to settle — the arrival is a reason to forgive
		// the accumulated penalty, not a reason to skip the settle test that makes this poll
		// affordable. untitledBackoff(0) IS that floor, so this is the same number the first
		// attempt at any row gets.
		wait := untitledBackoff(m.untitledMisses)
		if m.untitledFresh() {
			wait = untitledBackoff(0)
		}
		if m.pane == paneSessions && m.harvest != nil && !m.harvesting &&
			now.Sub(m.lastHarvest) >= wait &&
			m.untitledSettled(now) {
			m.harvesting = true
			m.lastHarvest = now
			harvestNow = harvestCmd(m.harvest)
		}
		// Refresh the pipeline view too while a pane that displays plugin
		// Metrics is open, so counters tick rather than sitting at whatever
		// they were when the session was first opened. Skipped elsewhere:
		// the composition itself does not change, so polling it while nobody
		// is looking at metrics would be pure overhead.
		// Guard against stacking fetches: the tick is 2s and the HTTP timeout is
		// 10s, so a stalled endpoint would otherwise accumulate ~5 concurrent
		// requests and keep adding one every tick.
		if (m.pane == panePluginDetail || m.pane == panePipeline) && !m.pipelineFetching {
			m.pipelineFetching = true
			// harvestNow is deliberately absent: it is only ever set under m.pane == paneSessions,
			// and reaching here requires panePluginDetail or panePipeline, so passing it would
			// imply a combination that cannot occur. tea.Batch would drop the nil harmlessly —
			// the point is not to suggest otherwise to the next reader.
			return m, tea.Batch(m.loadSessionsCmd(), m.loadPipelineCmd(), refreshTickCmd())
		}
		var agentsNow tea.Cmd
		if m.pane == paneAgents && time.Since(m.agentsFetchedAt) >= agentsPollInterval {
			agentsNow = m.fetchAgentRowsCmd(agentsOpenNever, paneNone)
		}
		// The archive-only rows on their own cadence, not the tick's; see archivedRefreshInterval.
		var archivedNow tea.Cmd
		if !m.archivedFetching && time.Since(m.archivedAt) >= archivedRefreshInterval {
			archivedNow = m.loadArchivedCmd()
		}
		return m, tea.Batch(m.loadSessionsCmd(), refreshTickCmd(), harvestNow, agentsNow, archivedNow)

	case pipelineLoadedMsg:
		m.pipelineFetching = false
		if msg == nil {
			return m, nil // fetch failed; keep the view we have
		}
		before, hadRouter := m.activeRouter()
		m.pipeline = (*apiclient.PipelineView)(msg)
		m.rebuildPipelineTable()
		// The SERVER columns are read off the router's config, so they follow the pipeline — but
		// only when the router changed, since this lands every 2s on the pipeline pane.
		if after, hasRouter := m.activeRouter(); hasRouter != hadRouter || !sameRouter(before, after) {
			m.rebuildSessionsTable()
			m.rebuildAgentsTable()
		}
		// Re-render an open plugin detail pane against the new view. Without
		// this the pane keeps showing the snapshot it was opened with, so
		// Metrics would still read (none) however long traffic ran.
		if m.pane == panePluginDetail && m.detailPlugin != nil {
			if p := m.livePipelinePlugin(m.detailPlugin); p != nil {
				// A refresh, not an opening: hold the reader's scroll position.
				m.showPluginDetail(p, false)
			}
		}
		return m, nil

	case catalogLoadedMsg:
		if msg.err != nil {
			m.fail("catalog fetch failed: " + msg.err.Error())
			return m, nil
		}
		m.catalog = msg.catalog
		m.rebuildPipelineTable()
		return m, nil

	case snapshotLoadedMsg:
		// Asked for before an erase, answered after it: the session it describes is gone, and
		// storing it would bring the session back as a cached row.
		if msg.gen < m.clearedAt || msg.gen < m.erasedAt[msg.id] {
			return m, nil
		}
		// Every event the snapshot carried, untrimmed. This used to cut to the most
		// recent 1000 on the claim that it "matches the server's default cap" — the
		// server's was 500, so the two never matched, and neither trims now.
		//
		// Which leaves the WATCHED session's depth unbounded, and worth stating
		// because it is a laptop's memory: nothing caps depth now that the
		// per-session 1000 is gone, and entries are only ever released wholesale —
		// on a pod or endpoint switch (backToPodsPane resets the whole map), an
		// explicit operator prune, or opening a different session — while
		// cachedOnlySessionIDs deliberately keeps opened sessions the server has
		// stopped listing. The WIDTH is bounded since #1542: streamed events are
		// retained only for the session being watched (watchingSession), so an
		// idle agentop stops growing and resident size tracks the session on
		// screen rather than all traffic. agentop holds the same full prompt and
		// completion strings the proxy does, for that one session.
		//
		// Learned from the echo, not assumed: see model.serverProjects.
		m.serverProjects = msg.projected
		// Only update if we're still focused on this session.
		//
		// MERGE, not wholesale replace: events streamed while the snapshot
		// request was in flight have a higher seq than the snapshot's tail
		// (the server answers everything it held at request time), and a
		// plain assignment dropped them until the next manual refresh (#1568).
		// The comparison runs in the session's OWN numbering only —
		// mergeLinked interleaves linked-bucket events, numbered in their own
		// bucket's space, and a linked call can postdate the own tail, so the
		// last element by time is not the highest own seq. A snapshot whose
		// own events carry no seq at all (a proxy that predates paging) lands
		// whole.
		events := msg.events
		if last := lastOwnSeq(events, msg.id); last > 0 {
			for _, e := range m.events[msg.id] {
				if eventSession(msg.id, &e) == msg.id && e.Seq > last {
					events = append(events, e)
				}
			}
		}
		m.events[msg.id] = events
		// A wholesale replacement the length check cannot see, so the gauge is re-folded
		// over what just landed. NOT dropped: msg.events is projected (view=summary
		// strips the manifest and the message count), so dropping the figure here blanked
		// the column the moment an operator opened a session — see rebaseSessionContext.
		m.rebaseSessionContext(msg.id, msg.events)
		if m.olderNotFetched == nil {
			m.olderNotFetched = map[string]int{}
		}
		m.olderNotFetched[msg.id] = msg.olderNotFetched
		// A snapshot IS the tail, so it ends any paging window over this session and
		// resumes live appends. This is where [t] completes, and the only place the state
		// is cleared — see returnToTail for why it has to outlive the request.
		delete(m.paging, msg.id)
		var cmd tea.Cmd
		if m.pane == paneEvents && m.selectedSess == msg.id {
			m.rebuildEventsTable()
			cmd = m.revealOrPageBack(msg.id)
		}
		// AND THE SESSIONS ROW, because the rebase above changed this session's CTX(1M)
		// figure and the table holds BAKED cells — rebuildSessionsTable renders each gauge to a
		// string once and View() reprints whatever was baked, so a figure nothing repaints is
		// still the dash it just disproved.
		//
		// UNCONDITIONAL, unlike the line above it, and that is the whole fix rather than an
		// oversight. This snapshot was issued by Enter on the sessions pane and normally lands
		// while the operator is still in the timeline they opened — milliseconds against a local
		// proxy — and esc back out is a bare pane switch that rebuilds nothing (keys.go). So a
		// `m.pane == paneSessions` guard would repaint only in the race and skip the ordinary
		// case, which is how this reached a user: open an idle row, come straight back out, and
		// the gauge appears about a second later when the /v1/sessions poll happens to rebuild
		// the table. The sessions table is a RETAINED component; what matters is what its rows
		// say when it is next painted, not which pane is focused when they are built.
		m.rebuildSessionsTable()
		return m, cmd

	case clearCountsMsg:
		m.applyClearCounts(msg)
		return m, nil

	case clearDoneMsg:
		return m, m.applyClearDone(msg)

	case erasedMsg:
		return m, m.applyErased(msg)

	case serverSwitchedMsg:
		return m, m.applyServerSwitched(msg)

	case olderPageLoadedMsg:
		st := m.paging[msg.id]
		current := st != nil && st.wantGen == msg.gen
		stitched := m.applyOlderPage(msg)
		if current && !stitched && m.revealSess == msg.id {
			// The same cursor gets the same refused page again; its message stays.
			m.revealSeq, m.revealSess = 0, ""
		}
		var cmd tea.Cmd
		if m.pane == paneEvents && m.selectedSess == msg.id {
			m.rebuildEventsTable()
			if stitched {
				cmd = m.revealOrPageBack(msg.id)
			}
		}
		// applyOlderPage rebases as well, so the gauge owes the same repaint — see the snapshot
		// arm above for why it is not guarded on the focused pane.
		m.rebuildSessionsTable()
		return m, cmd

	case olderPageFailedMsg:
		if st := m.paging[msg.id]; st != nil && st.wantGen == msg.gen && m.revealSess == msg.id {
			m.revealSeq, m.revealSess = 0, ""
		}
		m.failOlderPage(msg)
		if m.pane == paneEvents && m.selectedSess == msg.id {
			m.rebuildEventsTable()
		}
		return m, nil

	case streamMsg:
		// In picker mode, m.streamCh is nil (cleared by backToPodsPane) and
		// m.handleStreamEvent would mutate stale state. Drop late-arriving
		// events from the previous session.
		if m.pane == paneNamespaces || m.pane == panePods {
			return m, nil
		}
		ev := apiclient.StreamEvent(msg)
		m.handleStreamEvent(ev)
		// Re-pump the same channel for the next message. A single apiclient
		// goroutine fills the channel for the duration of ctx. A response for the
		// exchange open in the detail pane fills it (#1681).
		return m, tea.Batch(streamPump(m.streamCh), m.fillDetailResponse(ev.Event))

	case spendLoadedMsg:
		m.applySpendLoaded(msg)
		return m, nil

	case spendTickMsg:
		// ONE CASE FOR EVERY SPAN, because the tick carries the span it belongs to. The
		// four chains poll on four cadences — a ring read every 20s, up to thirty-one day
		// files every 5 minutes — and each reschedules only itself.
		//
		// TWO guards in one, and unlike the usage chain this tick carries no pane or
		// session scope: the span has to be a real one and the generation has to be live.
		// See spendTickIsCurrent.
		if !m.spendTickIsCurrent(msg.span, msg.gen) {
			return m, nil
		}
		return m, tea.Batch(m.fetchSpendSpan(msg.span), spendTick(msg.span, msg.gen))

	case spendDrawerLoadedMsg:
		m.applySpendDrawerLoaded(msg)
		return m, nil

	case spendDrawerTickMsg:
		// The drawer's own chain, and it stops when the drawer is CLOSED rather than running
		// for the session: its span can be a ledger window, so refreshing forever would walk
		// day files to redraw rows nobody is looking at.
		//
		// GATED ON expanded, NOT ON spendDrawerVisible(). Those are different questions and
		// conflating them killed the chain for good. m.spend.expanded deliberately survives a
		// move to a pane that cannot host the drawer and a resize below spendDrawerMinHeight —
		// see the esc handler, which leaves the flag alone precisely so returning finds the
		// drawer as the operator left it — while spendDrawerVisible() reports whether it is on
		// screen RIGHT NOW. Stopping on "not visible" meant: open it on Sessions, press `u`, and
		// the next tick returned without rescheduling. Nothing re-arms the chain but `$` itself,
		// so coming back to Sessions rendered the pre-switch snapshot forever — a stale money
		// figure with no age indicator and no disclosure anywhere, which is the failure
		// applySpendLoaded's own doc forbids for the band.
		//
		// The tick still FETCHES nothing it does not need: an off-screen drawer keeps its chain
		// alive on a five-minute cadence, which is one request per five minutes to have the rows
		// current the moment the operator comes back.
		if !m.spendDrawerTickIsCurrent(msg.gen) || !m.spend.expanded {
			return m, nil
		}
		return m, tea.Batch(m.fetchSpendDrawer(), spendDrawerTick(msg.gen, m.spendDrawerPollInterval()))

	case streamClosedMsg:
		// In picker mode, ignore the close from the previous session —
		// there is no stream to reconnect and flipping connState would
		// leave stale "reconnecting" state visible when the user picks a
		// new pod.
		if m.pane == paneNamespaces || m.pane == panePods {
			return m, nil
		}
		m.connState.phase = connReconnecting
		return m, nil

	case detailEventLoadedMsg:
		m.applyDetailEvent(msg)
		return m, nil

	case detailSearchMsg:
		m.applyDetailSearch(msg)
		return m, nil

	case errMsg:
		// Per-request failures (snapshot/pipeline) shouldn't flip the whole
		// connection into a terminal failed state — the stream can still be
		// healthy. Flash the error and leave connState alone. Only failures
		// from the initial sessions list (which runs before the stream opens)
		// mark the connection as failed so the user sees why nothing is
		// appearing.
		if strings.HasPrefix(msg.where, "snapshot") || msg.where == "get pipeline" {
			if m.revealSess == strings.TrimPrefix(msg.where, "snapshot ") {
				m.revealSeq, m.revealSess = 0, ""
			}
			m.fail(msg.where + " failed: " + msg.err.Error())
			// A failed tail snapshot has to re-arm [t] and leave the paged window
			// described as it stands, rather than stranding the operator on a middle
			// page whose footer claims a refresh is under way.
			m.tailReturnFailed(strings.TrimPrefix(msg.where, "snapshot "))
			return m, nil
		}
		m.connState.phase = connFailed
		m.connState.err = msg.err
		return m, nil

	case agentsLoadedMsg:
		m.loading = false
		if msg.err != nil {
			m.pickerErr = msg.err.Error()
			return m, nil
		}
		m.namespaces = msg.namespaces
		m.rebuildNamespacesTable()
		// If the user is on the Pods pane (e.g., reloaded via `r`), refresh
		// the pods table from the new data. If the previously-selected
		// namespace no longer exists, gracefully back out to the
		// Namespaces pane so the user isn't stranded looking at an
		// empty Pods table for a vanished namespace.
		if m.pane == panePods {
			found := false
			for _, ns := range m.namespaces {
				if ns.Name == m.selectedNamespace {
					found = true
					break
				}
			}
			if !found {
				m.selectedNamespace = ""
				m.pane = paneNamespaces
			} else {
				m.rebuildPodsTable()
			}
		}
		return m, nil

	case localConnectedMsg:
		m.loading = false
		if msg.err != nil {
			m.pickerErr = "localhost:9094: " + msg.err.Error()
			return m, nil
		}
		m.pickerErr = ""
		// No port-forward subprocess and no pod identity: this is a direct
		// connection to whatever is already listening locally. activePF stays
		// nil because there is nothing to tear down.
		//
		// The pod fields are CLEARED rather than assumed empty. They are only
		// empty when no pod was ever visited: backToPodsPane clears ~20 fields
		// but not these, so "pick a pod → esc → [L]" arrives here with
		// selectedNamespace / selectedPod naming the pod and statusURL naming
		// its closed port-forward. Since pipelineStore falls back to the
		// ConfigMap branch on exactly those three, leaving them set let `e`
		// kubectl-apply against a pod the screen was not showing — and poll a
		// forward this path never established. Harmless while `[L]` sessions
		// were assumed storeless; a wrong-target write once they were not.
		m.selectedNamespace = ""
		m.selectedPod = ""
		m.statusURL = ""
		m.endpoint = msg.endpoint
		m.client = msg.client
		m.localDirect = true
		m.pane = paneSessions
		return m, m.initSessionView()

	case portForwardReadyMsg:
		if msg.err != nil {
			m.pickerErr = "port-forward: " + msg.err.Error()
			return m, nil
		}
		m.activePF = msg.pf
		m.endpoint = msg.endpoint
		m.statusURL = msg.pf.StatusEndpoint()
		m.client = apiclient.New(m.endpoint)
		m.pane = paneSessions
		return m, m.initSessionView()

	case toggledMsg:
		m.showToggle(msg)
		return m, nil

	case genFetchedMsg:
		if msg.gen != m.editState.generation || m.editState.phase != editPhaseFetching {
			return m, nil
		}
		if msg.Err != nil {
			m.editState.phase = editPhaseError
			m.editState.err = msg.Err.Error()
			return m, nil
		}
		m.editState.fetched = msg.Fetched
		m.editState.tempPath = msg.TempPath
		m.editState.phase = editPhaseEditing
		// FetchCmd may have fetched the catalog inline so it could
		// render the templates section. Cache it so the catalog pane
		// (P) and the post-save validator both reuse it without a
		// second round-trip.
		if msg.Catalog != nil {
			m.catalog = msg.Catalog
		}
		return m, openEditorCmd(m.editState.generation, msg.TempPath)

	case editorExitedMsg:
		if msg.gen != m.editState.generation || m.editState.phase != editPhaseEditing || m.editState.fetched == nil {
			return m, nil
		}
		if msg.err != nil {
			m.editState.phase = editPhaseError
			m.editState.err = "editor exited: " + msg.err.Error()
			return m, nil
		}
		edited, err := os.ReadFile(m.editState.tempPath)
		if err != nil {
			m.editState.phase = editPhaseError
			m.editState.err = "read edited file: " + err.Error()
			return m, nil
		}
		// Strip the templates reference section before any downstream
		// processing — the empty-check, YAML parse, splice preview, and
		// validation all expect to see only the active pipeline subtree.
		// No-op when the catalog wasn't included at fetch time (no fence
		// marker present in the buffer).
		edited = edit.StripTemplates(edited)
		// Fix 2: reject empty input before it can silently wipe the pipeline.
		if len(bytes.TrimSpace(edited)) == 0 {
			m.editState.phase = editPhaseError
			m.editState.err = "edited file is empty; press [Esc] to abort"
			return m, nil
		}
		// Fix 1: normalize trailing newline so Splice doesn't concatenate the
		// last edit line with the next top-level YAML key.
		if len(edited) > 0 && edited[len(edited)-1] != '\n' {
			edited = append(edited, '\n')
		}
		m.reviewEdit(edited)
		return m, nil

	case genAppliedMsg:
		// Drop stale or aborted-edit AppliedMsg deliveries.
		if msg.gen != m.editState.generation || m.editState.phase != editPhaseApplying {
			return m, nil
		}
		if msg.Err != nil {
			m.editState.phase = editPhaseError
			m.editState.err = "apply failed: " + msg.Err.Error()
			return m, nil
		}
		m.editState.applyTime = msg.ApplyTime
		m.editState.phase = editPhaseWaiting
		return m, withGen(m.editState.generation, edit.PollCmd(
			m.ctx, m.editState.statusURL, msg.ApplyTime, msg.BaselineFailed,
			describeTarget(m.editState.store)))

	case genPolledMsg:
		// Drop stale (different gen), fully-aborted (phase=Done), or
		// out-of-state-machine deliveries. fetched can be nil in those
		// cases; both Waiting (overlay) and Background (footer flash)
		// are valid targets for an in-flight watch.
		if msg.gen != m.editState.generation ||
			(m.editState.phase != editPhaseWaiting && m.editState.phase != editPhaseBackground) ||
			m.editState.fetched == nil {
			return m, nil
		}
		bg := m.editState.phase == editPhaseBackground
		switch msg.Result.Status {
		case edit.PollSuccess:
			if bg {
				m.setFlash("hot-reload succeeded")
			}
			m.editState = editState{phase: editPhaseDone, generation: m.editState.generation}
			return m, m.loadPipelineCmd()
		case edit.PollFailure, edit.PollTimeout:
			// Reload didn't take. The running pipeline is still the previous
			// one; reconcile the stored config back to match.
			//
			// Caveat: the rollback bytes come from m.editState.fetched —
			// captured at this edit's Fetch time — so a third party who
			// changed the config between our forward apply and this rollback
			// has their change silently reverted too. This is not a true undo.
			// In a cluster that third party is an operator reconcile, a
			// kubectl edit or a kustomize apply, and Apply's
			// --force-conflicts=true and field-manager=agentop let us win; on a
			// local file it is another editor holding the same path. Either
			// way the framework's running pipeline is unaffected (build
			// failure → keeps the previous in-memory pipeline), but the stored
			// config can lose third-party state. Surfacing a "third-party
			// change detected" path is a future option.
			reason := msg.Result.LastError
			if msg.Result.Status == edit.PollTimeout {
				// The deadline this store actually waited, not a literal: a
				// hardcoded "120s" was already wrong for a local edit, which
				// gives up after LocalPollDeadline. Same Target PollCmd was
				// given, so the number reported is the number waited.
				reason = "reload not observed in " +
					describeTarget(m.editState.store).Deadline().String()
			}
			origManifest, mErr := m.editState.store.Build(
				m.editState.fetched,
				m.editState.fetched.InnerYAML,
			)
			if mErr != nil {
				if bg {
					m.fail("hot-reload failed: " + reason + "; rollback build failed too")
					m.editState = editState{phase: editPhaseDone, generation: m.editState.generation}
					return m, nil
				}
				m.editState.phase = editPhaseError
				m.editState.err = "reload failed: " + reason +
					"\n(rollback build failed: " + mErr.Error() + ")"
				return m, nil
			}
			// Stay backgrounded if user already Esc'd.
			if bg {
				m.editState.phase = editPhaseBackground
			} else {
				m.editState.phase = editPhaseRollback
			}
			return m, withGen(m.editState.generation, edit.RollbackCmd(m.ctx, m.editState.store, origManifest, reason))
		}
		return m, nil

	case genRolledBackMsg:
		if msg.gen != m.editState.generation ||
			(m.editState.phase != editPhaseRollback && m.editState.phase != editPhaseBackground) {
			return m, nil
		}
		bg := m.editState.phase == editPhaseBackground
		// The rollback messages name the target too. Sending a local operator to
		// kubectl about a ConfigMap that does not exist is the same lie Target
		// was introduced to kill; the overlay renderer was only half of it.
		rbTarget := describeTarget(m.editState.store)
		if bg {
			if msg.Err != nil {
				m.fail("hot-reload failed: " + msg.ReloadErr +
					"; rollback failed: " + msg.Err.Error())
			} else {
				m.fail("hot-reload failed: " + msg.ReloadErr +
					"; rolled back to previous " + rbTarget.Noun)
			}
			m.editState = editState{phase: editPhaseDone, generation: m.editState.generation}
			return m, nil
		}
		m.editState.phase = editPhaseError
		if msg.Err != nil {
			m.editState.err = "reload failed: " + msg.ReloadErr +
				"\nrollback also failed: " + msg.Err.Error() +
				"\n" + rbTarget.Noun + " and running pipeline are out of sync; " + rbTarget.OutOfSyncHint
			return m, nil
		}
		m.editState.err = "reload failed: " + msg.ReloadErr +
			"\nrolled back to previous " + rbTarget.Noun
		return m, nil

	case tea.KeyMsg:
		// The spend scope sync rides every keypress, AFTER handleKey has moved the cursor
		// or changed the pane — the one place all of those pass through, which is why the
		// sync is hooked here and not at each transition. See syncSpendScope.
		return m, tea.Batch(m.handleKey(msg), m.syncSpendScope())
	}

	// Delegate to the active pane's component.
	switch m.pane {
	case paneSessions:
		var cmd tea.Cmd
		m.sessionsTbl, cmd = m.sessionsTbl.Update(msg)
		return m, cmd
	case paneEvents:
		var cmd tea.Cmd
		m.eventsTbl, cmd = m.eventsTbl.Update(msg)
		return m, cmd
	case paneDetail:
		var cmd tea.Cmd
		m.detailVp, cmd = m.detailVp.Update(msg)
		return m, cmd
	}
	return m, nil
}

// handleStreamEvent routes a single StreamEvent from the apiclient.
func (m *model) handleStreamEvent(ev apiclient.StreamEvent) {
	if ev.Status.Phase != "" {
		switch ev.Status.Phase {
		case "open":
			m.connState.phase = connOpen
		case "reconnecting":
			m.connState.phase = connReconnecting
			m.connState.attempt = ev.Status.Attempt
			m.connState.nextRetry = time.Now().Add(ev.Status.Wait)
		}
		return
	}
	if ev.Event == nil {
		return
	}
	if m.paused {
		return
	}
	e := *ev.Event
	m.eventCt++
	// The pipeline pane's per-plugin counts, folded here for every arrival —
	// watched or not, appended or dropped — so the pane stays alive with nothing
	// open. See model.pluginRuns for why this is not a walk of m.events.
	if e.Invocations != nil {
		if m.pluginRuns == nil {
			m.pluginRuns = map[string]int{}
		}
		for _, inv := range e.Invocations.Inbound {
			m.pluginRuns[inv.Plugin]++
		}
		for _, inv := range e.Invocations.Outbound {
			m.pluginRuns[inv.Plugin]++
		}
	}
	// Counted above but NOT appended for either of two reasons:
	//
	// PAGED BACK — this session's timeline has been paged off its tail: a streamed
	// event belongs at the end, and the end is not what is on screen, so appending
	// would put a live event directly after one from the middle of the session and
	// present the two as consecutive. The rate counter still moves because the
	// traffic is real; [t] returns to the tail and picks these up in the refetch.
	//
	// NOT WATCHED (#1542) — the session is neither the one the user opened
	// (selectedSess — pane-agnostic, so walking events → sessions → events does
	// not punch a gap in the live tail) nor the timeline's. Retaining every
	// session's stream was the 18 MB/min idle growth: streamed events are never
	// interned (a live request event carries the whole conversation, 275–537 KB)
	// and nothing released them. Everything the off-screen readers need still
	// happens below — UpdatedAt, the summary stub, sessionsStale, the plugin
	// counts above — and opening a session fetches a fresh interned snapshot,
	// so nothing visible is lost but one round-trip on open.
	if !m.pagedBack(e.SessionID) && m.watchingSession(e.SessionID) {
		buf := append(m.events[e.SessionID], e)
		m.events[e.SessionID] = buf
	}

	// Bump updatedAt on the session summary if we already have it.
	//
	// UpdatedAt only. This used to also write EventCount = len(buf), which made the
	// EVENTS column mean two different things depending on which code path last
	// touched the row: the local cache length here, the server's own count on the
	// two-second poll. The two disagreed by construction — agentop's buffer holds what
	// it snapshotted plus what it has streamed since attaching, the server's count is
	// every event the session produced — so the cell visibly flipped between them, 500
	// against 1000 back when both sides capped. The server's count is the one that is
	// complete, so it is the only one that writes here now; the poll refreshes it
	// within two seconds of anything changing.
	//
	// Not for a tunnel's close, which lands when the tunnel ends rather than when its
	// session speaks.
	trailing := isTunnelClose(&e)
	for i := range m.sessions {
		if m.sessions[i].ID == e.SessionID {
			if !trailing {
				m.sessions[i].UpdatedAt = e.At
			}
			goto stale
		}
	}
	// New session → create a stub summary; next list refresh will replace it.
	if !trailing {
		m.sessions = append(m.sessions, session.SessionSummary{
			ID: e.SessionID, CreatedAt: e.At, UpdatedAt: e.At, EventCount: 1, Active: true,
		})
	}
stale:
	m.sessionsStale = true
	if m.timelineChainLive() && m.timeline.session == e.SessionID {
		m.timeline.stale = true // refetched on the pane's next tick, at most once a second
	}
	if m.pane == paneEvents && m.selectedSess == e.SessionID {
		// TODO: coalesce these rebuilds. Every streamed event rebuilds the whole table
		// for the session being watched: ~1.5ms flat plus ~0.23ms per 1000 events held
		// (measured: 3.5ms at 10k, 12ms at 50k, 25ms at 100k). The flat part is this
		// rebuild-per-event design and predates unbounded retention, which it dominates
		// below ~5k events; past that the growth term takes over, so a session long
		// enough will outrun the arrival rate. Rebuilding at most once per tick would
		// bound it. Left alone because no session anyone has today is near it.
		m.rebuildEventsTable()
	}
}

// watchingSession reports whether agentop is holding this session's events
// open: the one the user opened (selectedSess, which survives pane switches —
// only opening another session or erasing clears it) or the timeline's
// (openTimeline does not set selectedSess; leaving the timeline pane clears
// it, so a session glanced at once does not keep its stream for the rest of
// the run. The events pane sets it only to selectedSess, and erasing clears
// it with selectedSess). This is the retention predicate for streamed events (#1542):
// everything else arrives, updates its summary, and is dropped.
func (m *model) watchingSession(id string) bool {
	return m.selectedSess == id || m.timeline.session == id
}

// watchingSessionID is the id form of watchingSession: the session whose
// events are being held open, "" when none is. The opened session wins over
// the timeline's, matching which one a snapshot refresh is for.
func (m *model) watchingSessionID() string {
	if m.selectedSess != "" {
		return m.selectedSess
	}
	return m.timeline.session
}

// flushSessionsTable re-sorts the session list by recency and rebuilds its table when a streamed
// event has changed it since the last rebuild. Called from the 1s tick; see sessionsStale.
func (m *model) flushSessionsTable() {
	if !m.sessionsStale {
		return
	}
	m.sessionsStale = false
	sort.Slice(m.sessions, func(i, j int) bool {
		return m.sessions[i].UpdatedAt.After(m.sessions[j].UpdatedAt)
	})
	m.rebuildSessionsTable()
}

// helpPrompt is the search prompt when it is open on the help overlay, else "".
func (m *model) helpPrompt() string {
	if m.searching && m.searchPane == targetHelp {
		return m.searchInput.View()
	}
	return ""
}

// View composes the full screen. The [?] key-help overlay is layered on
// top of whatever the pane rendered, so it works over the picker and the
// session views alike.
func (m *model) View() string {
	base := m.paneView()
	if m.helpVisible {
		return overlayCenter(base, renderHelpOverlay(m.helpVp, m.width, m.height, m.helpPrompt(), m.searchStatus(targetHelp)), m.width, m.height)
	}
	if m.clearConfirm != nil {
		return overlayCenter(base, renderClearConfirm(m.clearConfirm, m.width), m.width, m.height)
	}
	// Scoped to the pane it was opened on, as the column picker below is: a message can change
	// panes under a modal even though no key can.
	if m.serverPicker != nil && (m.pane == paneAgents || m.pane == paneSessions) {
		return overlayCenter(base, renderServerPicker(m.serverPicker, m.width), m.width, m.height)
	}
	if m.serverNotice != "" && (m.pane == paneAgents || m.pane == paneSessions) {
		return overlayCenter(base, renderServerNotice(m.serverNotice, m.width), m.width, m.height)
	}
	// Same paneEvents scoping as the key block: an async pane change must not leave
	// the popup drawn over a pane it does not belong to.
	if m.colPicker && m.pane == paneEvents {
		return overlayCenter(base,
			renderColumnPicker(m.eventColumns, m.eventColWidths, m.colCursor, m.width, m.height,
				m.sortCol, m.sortDesc),
			m.width, m.height)
	}
	return base
}

// paneView renders the active pane without the help overlay.
func (m *model) paneView() string {
	// Edit overlay takes over the screen while an edit is in flight.
	// editPhaseBackground intentionally falls through — the user backed
	// out and wants the normal UI back; flash messages handle reporting.
	if m.editState.phase != editPhaseDone && m.editState.phase != editPhaseBackground {
		return renderEditOverlay(m.editState, m.width, m.height)
	}

	if m.pane == paneNamespaces {
		title := m.appName() + " · pick namespace"
		// m.namespaces == nil → still loading (don't flash the empty-state
		// hint mid-load); non-nil empty slice → loaded, no agents found.
		var body string
		if m.namespaces != nil && len(m.namespaces) == 0 && m.pickerErr == "" {
			body = m.paneEmptyState(
				"No Cortex agents found in this cluster.\nTo use another proxy, run cortex observe --endpoint http://....",
				"Press ", "L", " to connect to "+m.localEndpointOr()+" (an existing port-forward).")
		} else {
			body = m.namespacesTbl.View()
		}
		if m.searching && m.searchPane != targetHelp {
			body = m.searchInput.View() + "\n" + body
		}
		return m.pickerView(title, body, bottomBar(m.helpView(), m.pickerStatus(), m.width))
	}
	if m.pane == panePods {
		title := m.appName() + " · " + m.selectedNamespace + " · pick pod"
		body := m.podsTbl.View()
		if m.searching && m.searchPane != targetHelp {
			body = m.searchInput.View() + "\n" + body
		}
		return m.pickerView(title, body, bottomBar(m.helpView(), m.pickerStatus(), m.width))
	}
	if m.width == 0 {
		return "initializing…"
	}
	title, body := m.paneContent()
	return m.framePane(title, body)
}

// pickerView is a picker pane: the title, the body in the box, and the picker's key bar.
//
// The box fills every row the footer does not use. A picker draws no band, so its top edge is
// plain.
//
// A picker is the first screen, so it can render before the first WindowSizeMsg. With no width
// yet there is no box to draw, and the body shows as it is.
func (m *model) pickerView(title, body, footer string) string {
	if m.width == 0 {
		return lipgloss.JoinVertical(lipgloss.Left, m.titleView(title), body, footer)
	}
	frameH := m.bodyHeight
	if m.searching && m.searchPane != targetHelp {
		frameH++ // layout() reserved the prompt's row; it is the body's first line, or blank
	}
	if m.bodyHeight == 0 {
		frameH = lipgloss.Height(body) // layout() has not run, so there is no reservation to fill
	}
	rows := []string{m.titleView(title), boxTop("", m.width)}
	rows = append(rows, boxFrame(body, m.width, frameH)...)
	rows = append(rows, boxBottom(m.width), footer)
	return lipgloss.JoinVertical(lipgloss.Left, rows...)
}

// paneContent is a data pane's title and body, before the box frames the body. The body is
// sized from m.innerWidth(); TestBox_BodyFitsInsideWithoutCutting holds every pane to it.
func (m *model) paneContent() (title, body string) {
	switch m.pane {
	case paneSessions:
		// NO SCOPE NOTE. The title used to carry " · lifetime totals", to say that the table's
		// figures are per-session sums rather than slices of a clock window. It is gone, because
		// it misread in the one direction that matters:
		//
		//   - "lifetime" NAMES A SPAN, and this table has no single span. Each row covers its own
		//     session, first event to last, and no two rows need cover the same duration. There
		//     was no one duration for the word to be true about.
		//   - WHERE IT DID IMPLY A SPAN, it implied the wrong one. Where no session archive runs,
		//     the store is in memory and resets when the proxy restarts, so a session's lifetime
		//     cannot exceed proxy uptime — measured on a freshly restarted local proxy before it
		//     kept one, the COST column summed to $4.04, matching the band's rolling hour, while
		//     the band's day read $18.80. The word that sounds like "everything ever" was
		//     labelling the SHORTEST span on screen.
		//   - It sat at the end of the title, one line above a band whose nearest cells are
		//     explicitly clock-windowed, so it read as covering those too.
		//
		// The contrast carries it instead: every band cell names its own span, and the table is
		// the only thing on screen with a SESSION column. The [?] overlay still states it in full
		// for a reader who wants it spelled out.
		title = fmt.Sprintf("%s · %s", m.appName(), m.endpoint)
		body = m.sessionsTbl.View()
		if sentence := m.sessionsEmptySentence(len(m.sessionRowIDs)); sentence != "" {
			// The key line names the key the footer offers to leave this list: helpView's order.
			before, key, after := "Press ", "A", " to pick another agent."
			switch {
			case m.sessionsViaAgents:
				key, after = "esc", " to go back to the agents."
			case m.parentCtx != nil:
				key, after = "esc", " to go back to the pods."
			}
			body = m.paneEmptyState(sentence, before, key, after)
		}
	case paneEvents:
		// Fitted to the terminal rather than to a fixed 36: a bare UUID is 36 characters, so
		// the old constant truncated a titled session ALWAYS and an untitled one never —
		// and it clipped "0e61b82d-8578-4d16-a18e…" on a 200-column terminal with room to
		// spare. sessionHeader measures the room actually available.
		title = m.sessionHeader(m.selectedSess, "")
		body = m.eventsTbl.View()
		if banner := identityBanner(m.events[m.selectedSess], m.innerWidth()); banner != "" {
			body = banner + "\n" + body
		}
	case paneDetail:
		title = m.sessionHeader(m.selectedSess, "event")
		body = m.detailFixedLine() + "\n" + m.detailVp.View()
	case panePipeline:
		// Names itself, because nothing else does any more. While the tab strip
		// was in the title it said which of the two top-level views was showing;
		// with the strip gone, a pane whose title read only "agentop · <endpoint>"
		// would be indistinguishable from Sessions in a screenshot.
		title = fmt.Sprintf("%s · %s · pipeline", m.appName(), m.endpoint)
		if m.pipeline == nil {
			body = m.paneEmptyState("Loading the pipeline…", "Press ", "esc", " to go back.")
		} else {
			body = m.pipelineTbl.View()
		}
	case panePluginDetail:
		name := "plugin"
		if m.detailPlugin != nil {
			name = m.detailPlugin.Name
		}
		title = fmt.Sprintf("%s · pipeline · %s", m.appName(), name)
		body = m.detailVp.View()
	case paneUsage:
		scope := "all"
		if m.usage.session != "" {
			scope = m.usage.session
		}
		title = fmt.Sprintf("%s · %s · usage · %s", m.appName(), m.endpoint, scope)
		// The agent and project scopes go in the TITLE because they change what every figure on
		// the pane means.
		title += m.scopeSuffix(m.agentScope, m.projectScope)
		body = m.usageBody()
	case paneAgents:
		// No window here: the COST column header and the footer's `w` hint already name it.
		title = fmt.Sprintf("%s · %s · agents", m.appName(), m.endpoint)
		// THE HIGHLIGHTED ROW, not the committed scope: the band and the drawer follow the
		// cursor here (spendScopeAgent), so the row is what every figure on screen describes.
		// It used to name the committed scope, which put "scoped to claude-code" over a band
		// and drawer showing bob-shell. Enter still commits the row.
		title += m.scopeSuffix(m.spendScopeAgent(), m.spendScopeProject())
		hasRows := len(m.pickerRows()) > 0
		switch {
		case m.agentsErr != nil && !hasRows:
			// Named, not blank: an unreachable endpoint and a quiet day look identical
			// otherwise, and only one of them is worth waiting out.
			// w refetches the rows (cycleAgentsWindow), so it is the retry key too.
			body = m.paneEmptyState("Agent breakdown unavailable: "+m.agentsErr.Error()+".", "Press ", "w", " to try again with the next window.")
		case !hasRows:
			body = m.paneEmptyState("No agent traffic in this window.", "Press ", "w", " to pick another window.")
		case m.agentsErr != nil || m.agentProjectsErr != nil:
			// A failed refresh keeps the rows on screen, one line shorter to fit the hint.
			err := m.agentsErr
			if err == nil {
				err = m.agentProjectsErr
			}
			tbl := m.agentsTbl
			if m.bodyHeight > 1 {
				tbl.SetHeight(m.bodyHeight - 1)
			}
			body = tbl.View() + "\n" + styleHint.Render(clipRow("(refresh failed: "+err.Error()+")", m.innerWidth()))
		default:
			body = m.agentsTbl.View()
		}
	case paneTimeline:
		title = m.sessionHeader(m.timeline.session, "timeline")
		body = m.timelineBody()
	}

	// The band above every pane is scoped too, so every pane says so; usage and agents word it
	// themselves above, and sessionHeader carries it for the events, detail and timeline panes.
	if m.pane != paneUsage && m.pane != paneAgents && m.pane != paneEvents && m.pane != paneDetail && m.pane != paneTimeline {
		title += m.scopeSuffix(m.agentScope, m.projectScope)
	}
	if m.searching && m.searchPane != targetHelp {
		body = m.searchPromptView() + "\n" + body
	}
	if m.renameID != "" && m.pane == paneSessions {
		body = m.renameInput.View() + "\n" + body
	}
	return title, body
}

// framePane is a data pane's screen: the title, the spend band and its drawer, the body in the
// box at exactly the rows layout() reserved, and the footer on the last row.
func (m *model) framePane(title, body string) string {
	header := m.titleView(title)
	// The band sits directly under the title because that is the whole requirement: spend
	// read BEFORE the data rather than navigated to.
	//
	// Styled AFTER fitting. renderSpendBand measures DISPLAY COLUMNS (lipgloss.Width, see
	// bandCell.width), and styleMuted only adds a colour escape so the column count is
	// unchanged — but fitting an already-styled string would measure the escape bytes and
	// silently over-truncate.
	//
	// Nothing here touches eventsTbl: the strip holds no cursor, filter or scroll state,
	// so it cannot perturb the pane it sits above.
	rows := []string{header}
	// THE BAND IS THE TOP EDGE'S LABEL (#2020), so it costs no row: layout() reserves the edge
	// on every pane, and the edge is plain when the band does not draw.
	//
	// m.width-6 is what boxTop leaves for a label ("╭─ " + label + " ─╮"). spendBandCells drops
	// whole periods to fit it, so the edge never wraps.
	//
	// `drew` tracks "the strip is visible AND at least one cell fit". It is the gate that keeps
	// the breakdown off a screen with no figure above it.
	label, drew := "", false
	if m.spendStripVisible() { // false below spendStripMinHeight, so the edge is plain there
		// ONE CALL, because this is bubbletea's per-event render path and spendSummary walks
		// all four poll chains. `drew` comes back from the renderer rather than being tested
		// on the string it returns — see renderSpendBandStyled for why the styled form cannot
		// answer that question.
		var band []string
		band, drew = renderSpendBandStyled(m.spendSummary(), m.width-6, m.spendBandNeedsScopeMarker())
		if drew {
			label = band[0]
		}
	}
	rows = append(rows, boxTop(label, m.width))

	// THE DRAWER IS ITS OWN PANEL, under the band it breaks down: its rows framed, its bottom
	// edge, then a plain top edge for the table box. EXACTLY WHAT layout() RESERVED, blank where
	// there is nothing to say: the reservation is height- and pane-gated, never content-gated,
	// because layout() does not run on a poll's schedule and a content-gated reservation would
	// go stale in the direction that overflows. That covers a drawer left open on a pane that
	// cannot host it, too.
	//
	// At the inner width, the width layout() reserved for (spendDrawerLinesFor).
	if m.spendDrawerReservesRows() {
		var lines []string
		// ONLY when the strip itself drew — a headless breakdown would be a pane, which is
		// the one thing this is not.
		if drew && m.spendDrawerVisible() {
			// The axis and span come off the SNAPSHOT, not off what was last requested: see
			// drawerLabels.
			axis, window := m.drawerLabels()
			lines = renderSpendDrawerAxes(m.spend.drawer.snap, m.spend.drawer.err, axis, m.spend.drawerAxis, m.spendAxes(), window, m.spend.drawerProject, m.innerWidth())
		}
		n := spendDrawerLinesFor(m.innerWidth())
		rows = append(rows, boxFrame(strings.Join(styleDrawerLines(lines), "\n"), m.width, n)...)
		rows = append(rows, boxBottom(m.width), boxTop("", m.width))
	}
	// The body box: its top edge is above (the band's, or the plain one after the drawer), and
	// both edges are drawn unconditionally, which is what lets layout() reserve them without
	// asking anything — see boxTop.
	//
	// EXACTLY bodyHeight rows (and the search prompt's row, which layout() reserves while the
	// prompt is open): boxFrame pads a short body and cuts a tall one, so the footer is always
	// on the last row. Fixed here once, not in each pane.
	frameH := m.bodyHeight
	if m.searching && m.searchPane != targetHelp {
		frameH++
	}
	if m.bodyHeight == 0 {
		frameH = lipgloss.Height(body) // layout() has not run, so there is no reservation to fill
	}
	rows = append(rows, boxFrame(body, m.width, frameH)...)
	rows = append(rows, boxBottom(m.width), m.footerView())
	return lipgloss.JoinVertical(lipgloss.Left, rows...)
}

// appBinary is the binary the viewer runs as, and the word every title bar opens on.
//
// Spelled here and nowhere else in this package: appName puts it on the title bar and
// renderTitleInk styles that same prefix, so two copies would drift and the accent would
// silently stop matching. cli/proxy_names.go holds the name for the commands; the viewer
// cannot import it (cli imports tui), which is why this is a second site and is listed in
// core/audits' proxyNameLiterals.
const appBinary = "cortex"

// appName is what every title bar starts with: appBinary, and the build when one was given.
//
// On the title rather than only behind --version because a screenshot or a pasted title line
// is how a report about this TUI usually arrives, and the build is the first thing worth
// knowing about it.
func (m *model) appName() string {
	name := appBinary
	if m.version != "" {
		name += " " + m.version
	}
	if m.updateNote != "" {
		name += " " + m.updateNote
	}
	return name
}

// sessionHeader renders a session-scoped title bar: "cortex · <label>" plus an optional
// suffix ("event"), clipped only if the terminal genuinely cannot hold it.
//
// Clipping against m.width rather than a per-pane constant. The constants it replaced were 36
// and 24 — 36 being exactly the length of a UUID, so the events header truncated every titled
// session and no untitled one, while the detail header clipped the id itself at 24 on a
// terminal of any size. Neither number was a fact about the screen.
//
// The label is clipped from the LEFT, so what survives a narrow terminal is the id and the end
// of the title, not the "cortex · " that is on every screen anyway. Same reasoning as
// sessionTitleCell: the distinguishing end of both a path and a UUID-suffixed label is the
// right one.
func (m *model) sessionHeader(id, suffix string) string {
	head, label, tail := m.sessionHeaderParts(id, suffix)
	// A floor of 12, so a very narrow terminal shows a stub of the label rather than dropping
	// it: the header is the only thing on screen naming which session these events belong to.
	//
	// The floor can exceed what is left, and deliberately does: a 12-column stub on a
	// 20-column terminal is worth one wrapped line, where a label cut to 3 columns is worth
	// nothing. What is NOT deliberate is skipping the truncation entirely — the guard was
	// `room > 0`, and "agentop · " is 8 columns, so a width of 8 or less emitted the label at
	// full length rather than as a stub. Not reachable on a real terminal; the point is that
	// the narrow case now goes through one rule instead of two.
	room := m.width - lipgloss.Width(head) - lipgloss.Width(tail)
	if room < 12 {
		room = 12
	}
	label = truncLeft(label, room)
	return head + label + tail
}

// sessionHeaderParts is sessionHeader unclipped, in its three parts: "agentop · ", the label,
// and the tail after it. `agentop report events` prints them whole.
func (m *model) sessionHeaderParts(id, suffix string) (head, label, tail string) {
	label = m.sessionLabel(id)
	head = m.appName() + " · "
	if suffix != "" {
		tail = " · " + suffix
	}
	// The parent is the topmost session above this one, not always the one that started it:
	// for A → B → C, C shows A. The id comes from a client header, so it is sanitised first.
	if p := m.parentSessionOf(id); p != "" {
		tail += " · under " + sessionIDCell(sanitizeLabel(p), noLimit)
	}
	if m.sessionNoRecord(id) {
		tail += " · not recorded"
	}
	tail += m.scopeSuffix(m.agentScope, m.projectScope)
	return head, label, tail
}

// sessionsEmptySentence is what the sessions pane says in place of a table when a scope lists
// none of the sessions, or "" when it lists some (rows) or no scope narrows the list.
func (m *model) sessionsEmptySentence(rows int) string {
	if (m.sessionsScope() == "" && m.sessionsProjectScope() == "") || rows > 0 {
		return ""
	}
	rest := strings.TrimPrefix(m.scopeSuffix(m.sessionsScope(), m.sessionsProjectScope()), " · ")
	rest = strings.TrimPrefix(rest, "agent=")
	return "No session belongs to " + rest + "."
}

// mergeHarvest merges a title harvest into the session metadata, and reports whether it carried
// anything.
func (m *model) mergeHarvest(meta map[string]SessionMetadata) bool {
	if len(meta) == 0 {
		return false
	}
	if m.sessionsData == nil {
		m.sessionsData = map[string]SessionMetadata{}
	}
	for id, md := range meta {
		// The nickname is the person's, set here (rename.go) and never by a harvest: one that
		// started before a rename or a clear carries the old one, so a known session keeps
		// the viewer's own.
		if known, ok := m.sessionsData[id]; ok {
			md.Nickname = known.Nickname
		}
		m.sessionsData[id] = md
	}
	return true
}

// The "[Sessions] Pipeline" tab strip used to be rendered here, by viewTabs.
//
// It is gone because it implied a peerage that was never true. Sessions is the
// surface agentop exists for; the pipeline is config, read occasionally. And the
// strip was a map with two of four destinations on it — Usage (`u`) and the
// plugin catalog (`C`) are top-level panes too, and neither was ever a tab. One
// rule now covers all three: Sessions is the app, and every other top-level
// surface is opened by a key and returns to the pane that opened it.
//
// The keys are advertised in each pane's footer and in the [?] overlay, which is
// the surface that cannot run out of room. `P` sits near the TAIL of the sessions
// footer for that reason — fitHintLine drops hints from the front, so a key at the
// tail outlives the ones ahead of it. See helpView for the measured widths.

// trunc clips a string to n DISPLAY COLUMNS with a trailing ellipsis.
//
// Columns, not runes, since every caller budgets in columns: a table cell's fitted width, a
// detail pane's inner width. A rune count is a different number the moment the input is not
// ASCII — measured, an 11-column budget returned 21 columns of CJK and 14 of emoji.
//
// Its callers include the events pane's identity block and its METHOD, PLUGIN and HOST cells.
// The JWT claims, the model name and the host are remote-controlled, so "ASCII in practice" is
// an observation about today's traffic rather than a guarantee.
//
// Latent rather than observed, which is why the fix is a redirect and not a rewrite: on ASCII
// this is byte-for-byte what the old rune-counting version returned, so no current caller
// changes behaviour (there is a probe for that equivalence in the sessions title tests). The
// column-aware implementation lives in sessions_title.go beside its left-truncating mirror.
func trunc(s string, n int) string {
	return truncRight(s, n)
}

// RunOptions selects the entry mode for agentop's TUI.
//
// If Endpoint is non-empty, agentop skips the picker and connects directly
// to that URL — preserving the pre-picker behavior (and the documented
// `--endpoint` flag).
//
// Otherwise, agentop uses Lister + PortForwarder to render the picker.
// Both must be non-nil in picker mode.
type RunOptions struct {
	Endpoint      string
	Lister        cluster.Lister
	PortForwarder cluster.PortForwarder
	// LocalEndpoint overrides where `[L]` connects. Empty means
	// defaultLocalEndpoint.
	LocalEndpoint string
	// LocalConfigPath and LocalStatsURL describe the Cortex running on this
	// machine: the config file it was started with, and where it serves
	// /reload/status. Together they let `e` edit its pipeline directly —
	// no kubectl, no ConfigMap, since the proxy already watches that file.
	//
	// Set only alongside LocalEndpoint, i.e. only when a local Cortex
	// answered. Either left empty disables local editing rather than
	// half-enabling it, because an apply we cannot confirm reloaded is
	// worse than an edit we declined to start.
	LocalConfigPath string
	LocalStatsURL   string
	// Save persists the user's settings whenever one changes. Deliberately not a
	// list of the keypresses that trigger it: the list was already stale once, and
	// the triggers live with the settings they write. A callback rather than a path
	// keeps $HOME and the YAML out of this package, so its tests need neither.
	//
	// Nil disables persistence: what tests pass, and what main passes when there is
	// no resolvable home directory to write to.
	Save func(UserSettings) error
	// Harvest reads session titles from a coding agent's own transcripts, in the
	// background, once the UI is up.
	//
	// Nil means no harvest: what tests pass, and what main passes under
	// --skip-claude-metadata. The viewer then shows whatever the metadata file already
	// held — the titles from the last run — so this only ever ADDS names.
	Harvest HarvestFunc
	// Version names this build on the title bar. Empty shows the name alone.
	Version string
	// UpdateFile is ~/.cortex/update.json. Empty shows no update notice.
	UpdateFile string
	// ServiceInstall is true when the laptop service unit exists.
	ServiceInstall bool
	// NoYank, when set, is why `y` does not write: it is refused with this text. `y`
	// writes ~/.cortex/agentop-events/, which portable mode may not touch -- and it is
	// the one writer the viewer has that does not come in through these options.
	NoYank string
	// NoRename, when set, is why `r` does not open: it is refused with this text. A
	// nickname is saved to ~/.cortex/session-metadata.json by the TUI itself
	// (saveNickname), like the yank, not through Save or Harvest.
	NoRename string

	// input replaces the terminal input, for tests only (nil: stdin, or the console when stdin
	// is not a terminal, consoleInput). A test that wants no input at all passes an empty one.
	input io.Reader
}

// Run starts the bubbletea program. See RunOptions for mode selection.
func Run(ctx context.Context, opts RunOptions) error {
	var m *model
	if opts.Endpoint != "" {
		c := apiclient.New(opts.Endpoint)
		m = New(ctx, c).(*model)
	} else {
		if opts.Lister == nil || opts.PortForwarder == nil {
			return fmt.Errorf("picker mode requires both Lister and PortForwarder; pass --endpoint to bypass")
		}
		m = newPickerModel(ctx, opts.Lister, opts.PortForwarder)
	}
	m.localEndpoint = opts.LocalEndpoint
	m.localConfigPath = opts.LocalConfigPath
	m.localStatsURL = opts.LocalStatsURL
	// After the constructor branch, so the two paths cannot disagree about it:
	// newPickerModel and New would otherwise each need their own copy.
	m.save = opts.Save
	m.harvest = opts.Harvest
	m.version = opts.Version
	m.updateFile = opts.UpdateFile
	m.serviceInstall = opts.ServiceInstall
	m.noYank = opts.NoYank
	m.noRename = opts.NoRename
	m.readUpdateNotice()
	defer func() {
		if m.activePF != nil {
			_ = m.activePF.Close()
		}
	}()
	// Application cursor-key mode (DECCKM) is what makes Terminal.app turn a trackpad
	// or wheel scroll over the alt screen into Up/Down keypresses, as it does for vi and
	// less. Without it the gesture scrolls the terminal's own scrollback, carrying the
	// user away from agentop. Mouse reporting would deliver the wheel too, but it takes
	// click-and-drag selection away from the terminal, and copying text out of a pane is
	// worth more than scrolling the pane under the pointer. bubbletea has no option for
	// the mode and already parses both arrow encodings, so it is set here, before the
	// renderer starts and after it stops, where the write cannot land inside a frame.
	// Only on Terminal.app — see wantCursorKeys for what the mode costs elsewhere.
	if wantCursorKeys() {
		fmt.Fprint(os.Stdout, ansi.SetModeCursorKeys)
		defer fmt.Fprint(os.Stdout, ansi.ResetModeCursorKeys)
	}
	// Autowrap (DECAWM) off for the life of the program, so a row the terminal draws
	// wider than bubbletea measured cannot scroll the screen. bubbletea pads and truncates
	// every row to the width x/ansi reports, and the terminal has its own width tables:
	// "वि" is one column to x/ansi and two to go-runewidth. A row bubbletea thinks fills
	// the terminal exactly then wraps, and in the last row that scrolls the alt screen up
	// by one. bubbletea's renderer skips any row equal to the one it drew there before,
	// so after a scroll the rows that never change — the box edges
	// above all — keep whatever moved onto them, across pane changes, until a full
	// repaint (#1461). With autowrap off the overflow overwrites the last column instead,
	// and nothing moves.
	//
	// Every terminal, not only Terminal.app: the disagreement is between two width
	// tables, and any terminal can hold the other one. bubbletea never sets the mode
	// itself. Set before the renderer starts and reset after it stops, like the
	// cursor-key mode above, and reset around $EDITOR by autowrapCmd, which expects a
	// terminal in its default state.
	fmt.Fprint(os.Stdout, ansi.ResetModeAutoWrap)
	defer fmt.Fprint(os.Stdout, ansi.SetModeAutoWrap)
	popts := []tea.ProgramOption{tea.WithAltScreen(), tea.WithContext(ctx)}
	input := opts.input
	if input == nil {
		input = consoleInput() // Windows, stdin redirected: see console_windows.go (#2158)
	}
	if input != nil {
		popts = append(popts, tea.WithInput(input))
	}
	p := tea.NewProgram(m, popts...)
	_, err := p.Run()
	// A rename still waiting on the metadata lock would die with the process: wait a little,
	// then say so. The alt screen is down by now, so the warning reaches the terminal.
	if !m.saves.wait(renameQuitWait) {
		where := "~/.cortex/session-metadata.json"
		if stateDir != "" {
			where, _ = SessionMetadataPath()
		}
		fmt.Fprintln(os.Stderr, "cortex: a session rename was still waiting for "+
			where+" (another harvest holds it) and may not have been saved")
	}
	// A save that failed after the viewer quit never reached its flash: say it here.
	for _, e := range m.saves.unreported() {
		fmt.Fprintln(os.Stderr, "cortex: "+e)
	}
	return err
}

// renameQuitWait is how long quitting waits for a rename's save.
const renameQuitWait = 3 * time.Second

// shortHost renders an endpoint for a cramped footer: "http://localhost:9094"
// becomes "localhost:9094". Display only — never used to dial.
func shortHost(endpoint string) string {
	s := strings.TrimPrefix(endpoint, "http://")
	return strings.TrimPrefix(s, "https://")
}

// reviewEdit checks edited, the pipeline subtree an edit proposes, and shows its diff
// for y to apply, or says why it cannot.
func (m *model) reviewEdit(edited []byte) {
	m.editState.editedRaw = edited
	originalSubtree := m.editState.fetched.InnerYAML[m.editState.fetched.PipelineStart:m.editState.fetched.PipelineEnd]
	// Fix 3: surface "no changes" rather than silently transitioning to done.
	if string(edited) == string(originalSubtree) {
		m.setFlash("no changes; nothing to apply")
		m.editState = editState{phase: editPhaseDone, generation: m.editState.generation}
		return
	}
	// Fix 4: preserve YAML parse error line/col for the overlay.
	var yamlVal any
	if err := yaml.Unmarshal(edited, &yamlVal); err != nil {
		m.editState.phase = editPhaseError
		m.editState.err = "invalid YAML: " + err.Error()
		return
	}
	// The user's edited subtree parses standalone, but the framework
	// loads the WHOLE inner YAML. An indentation mismatch between
	// the user's edit and the splice site can produce a subtree that
	// parses on its own yet breaks the combined doc. Splice + reparse
	// to catch that here, instead of after a 60s kubelet round-trip.
	previewInner := edit.Splice(
		m.editState.fetched.InnerYAML,
		m.editState.fetched.PipelineStart,
		m.editState.fetched.PipelineEnd,
		edited,
	)
	var combinedVal any
	if err := yaml.Unmarshal(previewInner, &combinedVal); err != nil {
		m.editState.phase = editPhaseError
		m.editState.err = "invalid YAML after splice: " + err.Error() +
			"\n(probably an indentation mismatch — the pipeline: subtree must start at column 0)"
		return
	}
	// Pre-apply validation against the catalog. Skipped silently
	// when the catalog hasn't been fetched yet (operator hasn't
	// pressed P); the framework's validateRelationships is the
	// source of truth and runs again on reload regardless.
	var catalog []apiclient.PluginCatalogEntry
	if m.catalog != nil {
		catalog = m.catalog.Plugins
	}
	m.editState.validationErrs = edit.ValidatePipeline(edited, catalog)
	m.editState.diff = edit.Diff(originalSubtree, edited)
	m.editState.phase = editPhaseDiff
}
