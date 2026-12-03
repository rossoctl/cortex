package contextguru

import (
	"testing"

	cgconfig "github.com/rossoctl/context-guru/config"
	"github.com/rossoctl/cortex/core/pipeline"
)

// Fixes cortex#2154: recordFor left keepalive.Record.OpenTasks nil, so a wait on a background
// task or a teammate (Claude Code's own markers in the transcript) read as WaitingFor's "unknown"
// cause. The keeper then treated it like a wait for a person: it started the 1-hour probe on a
// wait that returns in seconds, and priced it at the person floor instead of the tool-wait floor.
// context-guru v0.7.9 exports waitcause.ScanBody for exactly this; recordFor must call it.
const openBackgroundBody = `{"model":"claude-sonnet-5","messages":[
{"role":"user","content":"build"},
{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"Bash","input":{"command":"make","run_in_background":true}}]},
{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":"Command running in background with ID: bash1."}]}]}`

func TestRecordForSetsOpenTasksFromBody(t *testing.T) {
	pol := cachePolicy(cgconfig.CacheConfig{KeepAlive: true})
	pctx := finishedPctx(200, pipeline.AgentRoleMain)
	pctx.Body = []byte(openBackgroundBody)

	r, ok := recordFor(pctx, "s1", pol, nil, logEmitter{})
	if !ok {
		t.Fatal("recordFor did not record a finished main-thread request")
	}
	if r.OpenTasks == nil || r.OpenTasks.Background != 1 || r.OpenTasks.Teammate != 0 {
		t.Fatalf("recordFor did not read the body's open background task: OpenTasks = %+v", r.OpenTasks)
	}
}

// A body with no open-task marker must leave OpenTasks nil, not a zero-valued TaskCounts: nil
// tells the keeper to fall back to its tracker's counts (WaitingFor), a non-nil zero would
// silently override them.
func TestRecordForLeavesOpenTasksNilWithoutMarkers(t *testing.T) {
	pol := cachePolicy(cgconfig.CacheConfig{KeepAlive: true})
	r, ok := recordFor(finishedPctx(200, pipeline.AgentRoleMain), "s1", pol, nil, logEmitter{})
	if !ok {
		t.Fatal("recordFor did not record a finished main-thread request")
	}
	if r.OpenTasks != nil {
		t.Fatalf("recordFor set OpenTasks on a body with no open-task marker: %+v", r.OpenTasks)
	}
}

// Fixes the rest of cortex#2154: recordFor's own openTasks only ever saw the CURRENT request's
// body. A background task that a later, compacted body no longer mentions dropped out of
// WaitingFor's view a turn early, back to "unknown". The plugin now keeps a *waitcause.Tracker
// (p.waits) across requests of the same thread and wires it as keepalive.Options.OpenTasks, so
// OnFinish's Observe call after a request with an open-background marker still shows up in the
// tracker's own OpenCounts for the NEXT request, even once that request's own body is compacted.
func TestPluginOpenTasksTrackerSurvivesACompactedBody(t *testing.T) {
	p := keepAlivePlugin(t)

	pctx := finishedPctx(200, pipeline.AgentRoleMain)
	pctx.Body = []byte(openBackgroundBody)
	invokeReq(p, pctx)
	p.OnFinish(t.Context(), pctx)

	bg, _ := p.waits.OpenCounts("", "s1", "")
	if bg != 1 {
		t.Fatalf("tracker open background count after the open-background turn = %d, want 1", bg)
	}

	// A second, compacted turn on the same thread carries no marker of its own. recordFor's
	// per-request openTasks reads nil from this body alone (TestRecordForLeavesOpenTasksNilWithoutMarkers),
	// but the tracker built from the FIRST turn must still answer 1 for the thread, which is what
	// keepalive.Options.OpenTasks reads at Record time for this second turn.
	compacted := finishedPctx(200, pipeline.AgentRoleMain)
	invokeReq(p, compacted)
	bgBeforeRecord, _ := p.waits.OpenCounts("", "s1", "")
	if bgBeforeRecord != 1 {
		t.Fatalf("tracker open background count before the second turn's own Observe = %d, want 1 (state as of the request before)", bgBeforeRecord)
	}
}
