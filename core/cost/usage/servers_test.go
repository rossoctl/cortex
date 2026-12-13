package usage

import (
	"fmt"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/pipeline"
)

// routedTurn records a request the inference-router sent to server, then its response.
func routedTurn(a *Aggregator, id, server, model string, status, ms int, at time.Time) {
	a.Record("s1", &pipeline.SessionEvent{Phase: pipeline.SessionRequest, RequestID: id, At: at,
		Invocations: &pipeline.Invocations{Outbound: []pipeline.Invocation{{
			Plugin: "inference-router", Action: pipeline.ActionModify, Reason: "routed",
			Phase: pipeline.InvocationPhaseRequest, Details: map[string]string{"server": server},
		}}}})
	a.Record("s1", &pipeline.SessionEvent{Phase: pipeline.SessionResponse, RequestID: id, At: at,
		StatusCode: status, Duration: time.Duration(ms) * time.Millisecond,
		Inference: &pipeline.InferenceExtension{Model: model}})
}

// Routed traffic files under its server, alone and with its model, with each series' latency
// folding exactly across minutes; a denied request, which has no model, files under its server and
// "(no model)", and unrouted traffic under none.
func TestServerAxes_FileRoutedTrafficWithItsLatency(t *testing.T) {
	now := time.Now().Truncate(BucketWidth)
	a := New(WithClock(func() time.Time { return now }))
	routedTurn(a, "r1", "vpc-int", "gpt", 200, 100, now.Add(-BucketWidth))
	routedTurn(a, "r2", "vpc-int", "gpt", 500, 300, now)
	routedTurn(a, "r3", "cb", "claude", 200, 200, now)
	a.Record("s1", &pipeline.SessionEvent{Phase: pipeline.SessionDenied, RequestID: "r4", At: now, StatusCode: 403,
		Invocations: &pipeline.Invocations{Outbound: []pipeline.Invocation{{
			Plugin: "inference-router", Action: pipeline.ActionModify, Reason: "routed",
			Phase: pipeline.InvocationPhaseRequest, Details: map[string]string{"server": "cb"},
		}}}})
	a.Record("s1", &pipeline.SessionEvent{Phase: pipeline.SessionResponse, RequestID: "r5", At: now,
		StatusCode: 200, Duration: time.Second, Inference: &pipeline.InferenceExtension{Model: "direct"}})

	for g, want := range map[Group]map[string][2]int64{
		GroupServer:      {"vpc-int": {2, 1}, "cb": {2, 1}},
		GroupServerModel: {"vpc-int/gpt": {2, 1}, "cb/claude": {1, 0}, "cb/" + noModelLabel: {1, 1}},
	} {
		snap := a.Snapshot(10*time.Minute, 10*time.Minute, "", g)
		got := FoldSeriesAcrossWindow(snap.Buckets)
		if len(got) != len(want) {
			t.Errorf("%s: series %v, want only %v", g, got, want)
		}
		for label, rw := range want {
			if c := got[label]; c.Requests != rw[0] || c.Errors != rw[1] {
				t.Errorf("%s %s: %d requests, %d errors; want %d, %d", g, label, c.Requests, c.Errors, rw[0], rw[1])
			}
		}
		lat := snap.Buckets[len(snap.Buckets)-1].SeriesLatency
		server := map[Group]string{GroupServer: "vpc-int", GroupServerModel: "vpc-int/gpt"}[g]
		if l := lat[server]; l.MeanMs != 200 || l.StdDevMs != 100 || l.Samples != 2 {
			t.Errorf("%s %s latency = %+v, want mean 200, sd 100 over 2", g, server, l)
		}
	}
	if snap := a.Snapshot(10*time.Minute, 10*time.Minute, "", GroupModel); snap.Buckets[len(snap.Buckets)-1].SeriesLatency != nil {
		t.Error("the model axis carries series latency; only the server axes do")
	}
}

// A server that only fails costs nothing and has the fewest requests, yet keeps its own series
// past the cap; the series the cap drops takes its latency into (other).
func TestServerAxes_CapKeepsAFailingServer(t *testing.T) {
	now := time.Now().Truncate(BucketWidth)
	a := New(WithClock(func() time.Time { return now }))
	for i := range MaxSeriesInResponse {
		for j := range 3 {
			routedTurn(a, fmt.Sprintf("ok-%d-%d", i, j), fmt.Sprintf("s%02d", i), "m", 200, 100, now)
		}
	}
	routedTurn(a, "down", "down", "m", 502, 100, now)

	b := a.Snapshot(10*time.Minute, BucketWidth, "", GroupServer).Buckets
	last := b[len(b)-1]
	if c := last.Series["down"]; c.Errors != 1 {
		t.Errorf("the failing server's series = %+v, want its one error named", c)
	}
	if c, l := last.Series[overflowLabel], last.SeriesLatency[overflowLabel]; c.Requests != 3 || l.Samples != 3 {
		t.Errorf("(other) = %d requests, %d latency samples; want the dropped server's 3 and 3", c.Requests, l.Samples)
	}
}

// Past maxLabelsPerBucket labels in a minute, latency files under (other) with the counts, so the
// latency map keeps the label bound and (other)'s samples match its requests.
func TestServerAxes_LatencyKeepsTheLabelBound(t *testing.T) {
	now := time.Now().Truncate(BucketWidth)
	a := New(WithClock(func() time.Time { return now }))
	for i := range maxLabelsPerBucket + 6 {
		routedTurn(a, fmt.Sprintf("r%d", i), "gw", fmt.Sprintf("model-%02d", i), 200, 100, now)
	}
	s := a.all[slot(now)].servers
	if len(s.serverModelLat) > maxLabelsPerBucket {
		t.Errorf("%d latency labels, want at most %d", len(s.serverModelLat), maxLabelsPerBucket)
	}
	if other := s.byServerModel[overflowLabel]; other.Requests == 0 || s.serverModelLat[overflowLabel].n != other.Requests {
		t.Errorf("(other) = %d requests, %d latency samples; want them equal and non-zero", other.Requests, s.serverModelLat[overflowLabel].n)
	}
}
