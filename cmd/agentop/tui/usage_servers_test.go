package tui

import (
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/rossoctl/cortex/cmd/agentop/apiclient"
	"github.com/rossoctl/cortex/core/cost/usage"
	"github.com/rossoctl/cortex/core/plugins/inferencerouter/routerconfig"
)

// Each endpoint series takes its server's name and keeps its errors and units: a merge unions the
// units, a rename keeps them, and a member with none leaves the window's.
func TestServerSeries(t *testing.T) {
	router := routerconfig.Config{Servers: map[string]routerconfig.Server{
		"ete":    {URL: "https://ete.example.com"},
		"glm":    {URL: "https://glm.example.com:8443"},
		"ollama": {URL: "http://localhost:11434"},
		"vllm":   {URL: "http://localhost:8000"},
		"team-a": {URL: "https://gw.example.com"},
		"team-b": {URL: "https://gw.example.com"},
	}}
	snap := &usage.Snapshot{Group: usage.GroupEndpoint, Buckets: []usage.Bucket{{Series: map[string]usage.Counts{
		"ete.example.com":     {Requests: 800, Errors: 20},
		"ete.example.com:443": {Requests: 23, Errors: 3},
		"glm.example.com":     {Requests: 10, Errors: 5},
		"localhost:11434":     {Requests: 4},
		"localhost:8000":      {Requests: 6, Errors: 2},
		"gw.example.com":      {Requests: 7, Errors: 7},
		"mcp.example.com":     {Requests: 3},
		"api.anthropic.com":   {Requests: 2, Errors: 1},
		tailLabel:             {Requests: 1},
	}}}, Currencies: []string{"EUR", "USD"}, SeriesCurrencies: map[string][]string{
		"ete.example.com":     {"USD"},
		"ete.example.com:443": {"EUR"},
		"glm.example.com":     {"USD"},
		"api.anthropic.com":   {"USD"},
	}}
	out := serverSeries(snap, router)
	got := out.Buckets[0].Series
	want := map[string]usage.Counts{
		"ete":           {Requests: 823, Errors: 23},
		"glm":           {Requests: 10, Errors: 5},
		"ollama":        {Requests: 4},
		"vllm":          {Requests: 6, Errors: 2},
		"team-a+team-b": {Requests: 7, Errors: 7},
		noServerLabel:   {Requests: 5, Errors: 1},
		tailLabel:       {Requests: 1},
	}
	if !maps.Equal(got, want) {
		t.Errorf("series = %v, want %v", got, want)
	}
	for label, units := range map[string][]string{"ete": {"EUR", "USD"}, "glm": {"USD"}, noServerLabel: {"EUR", "USD"}} {
		if u := out.SeriesCurrencies[label]; !slices.Equal(u, units) {
			t.Errorf("%s units = %q, want %q", label, u, units)
		}
	}
}

// serverJSON is a group=server answer: vpc-int fails half its requests beside a healthy cb, and
// five requests, one failing, went to no server.
const serverJSON = `{"window":"10m","bucketSeconds":60,"group":"server",
  "buckets":[{"at":"2026-12-10T10:00:00Z","requests":25,"errors":6,"latMeanMs":800,"latSamples":20,
    "series":{"vpc-int":{"requests":10,"errors":5},"cb":{"requests":10}},
    "seriesLatency":{"vpc-int":{"meanMs":1200,"stdDevMs":300,"samples":10},"cb":{"meanMs":400,"samples":10}}}],
  "totals":{"requests":25,"errors":6}}`

// endpointJSON is the same traffic from a proxy without group=server, by endpoint.
const endpointJSON = `{"window":"10m","bucketSeconds":60,"group":"endpoint",
  "buckets":[{"at":"2026-12-10T10:00:00Z","requests":25,"errors":5,
    "series":{"glm.example.com":{"requests":10,"errors":5},"ete.example.com":{"requests":10},"mcp.example.com":{"requests":5}}}],
  "totals":{"requests":25,"errors":5}}`

// The server breakdown reads the proxy's group=server, so a failing server shows by name and the
// unrouted rest as (no server); on latency it lists each server's. A proxy without group=server
// gets its endpoints named by server, and without a router the host step keeps its hosts.
func TestUsagePane_NamesEachServersErrors(t *testing.T) {
	for _, tc := range []struct {
		name     string
		pipeline *apiclient.PipelineView
		group    usage.Group
		metric   usageMetric
		old      bool
		asked    []string
		want     []string
	}{
		{"server", routerPipeline(routerRaw), usage.GroupServer, metricErrors, false, []string{"server"},
			[]string{"by server", "vpc-int (5)", "cb (0)", noServerLabel + " (1)"}},
		{"latency", routerPipeline(routerRaw), usage.GroupServer, metricLatency, false, []string{"server"},
			[]string{"latency — by server", "vpc-int  1.2s ±300ms  (10)", "cb  400ms ±0  (10)"}},
		{"older proxy", routerPipeline(routerRaw), usage.GroupServer, metricErrors, true, []string{"server", "endpoint"},
			[]string{"by server", "glm (5)", "ete (0)", noServerLabel}},
		{"older proxy, server & model", routerPipeline(routerRaw), usage.GroupServerModel, metricErrors, true,
			[]string{"server-model", "endpoint"}, []string{"errors — by server", "glm (5)"}},
		{"older proxy, latency", routerPipeline(routerRaw), usage.GroupServer, metricLatency, true,
			[]string{"server", "endpoint"}, []string{"no breakdown for latency"}},
		{"no router", nil, usage.GroupHost, metricErrors, false, []string{"host"},
			[]string{"by host", "glm.example.com (5)", "mcp.example.com"}},
	} {
		var asked []string
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			g := r.URL.Query().Get("group")
			asked = append(asked, g)
			switch {
			case serverAxis(usage.Group(g)) && tc.old:
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"unknown group (want none, model or host)"}`))
			case serverAxis(usage.Group(g)):
				_, _ = w.Write([]byte(serverJSON))
			default:
				_, _ = w.Write([]byte(endpointJSON))
			}
		}))
		m := fitModel(t, paneUsage, 120, 40, nil)
		m.client, m.pipeline = apiclient.New(ts.URL), tc.pipeline
		m.usage.group, m.usage.metric = tc.group, tc.metric
		m.Update(m.beginFetch()().(usageLoadedMsg))
		view := m.renderUsage(m.width, m.bodyHeight)
		ts.Close()
		if !slices.Equal(asked, tc.asked) {
			t.Errorf("%s: asked for groups %q, want %q", tc.name, asked, tc.asked)
		}
		if missing := slices.DeleteFunc(slices.Clone(tc.want), func(s string) bool { return strings.Contains(view, s) }); len(missing) > 0 {
			t.Errorf("%s: the pane lacks %q:\n%s", tc.name, missing, view)
		}
	}
}

// The wire's "method" axis is the model series, and the server-model axis names both halves.
func TestUsageGroupName(t *testing.T) {
	for g, want := range map[usage.Group]string{usage.GroupMethod: "model", usage.GroupServerModel: "server & model", usage.GroupServer: "server"} {
		if got := usageGroupName(g); got != want {
			t.Errorf("usageGroupName(%q) = %q, want %q", g, got, want)
		}
	}
}

// The latency list gives each series a line when they fit the rows, else one line of each series'
// mean, slowest first, within the width.
func TestServerLatencyLines_FitsThePane(t *testing.T) {
	lat := map[string]usage.Latency{}
	for i, name := range []string{"a", "b", "c", "d", strings.Repeat("long-server-name-", 6)} {
		lat[name] = usage.Latency{MeanMs: float64(100 * (i + 1)), Samples: 1}
	}
	b := []usage.Bucket{{SeriesLatency: lat}}
	if lines := serverLatencyLines(b, 60, 5); len(lines) != 5 {
		t.Errorf("five rows gave %d lines, want one per series", len(lines))
	}
	lines := serverLatencyLines(b, 40, 3)
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "  long-server") || !strings.Contains(lines[0], "500ms") ||
		len([]rune(lines[0])) > 40 {
		t.Errorf("three rows gave %q, want one line of means, the slowest's shown first, within 40 columns", lines)
	}
	if lines := serverLatencyLines(b, 40, 0); lines != nil {
		t.Errorf("no rows left gave %q, want no lines", lines)
	}
}

// Wherever the latency chart fits the pane, latency by server fits too and shows a server's figure,
// keeping the blank row above the glyph key whenever each server has room for its own line.
func TestUsagePane_LatencyByServerFitsEveryTerminal(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(serverJSON))
	}))
	defer ts.Close()
	lines := func(view string) int { return strings.Count(strings.TrimSuffix(view, "\n"), "\n") + 1 }
	checked := map[[2]int]bool{}
	for _, size := range fitSizes {
		m := fitModel(t, paneUsage, size[0], size[1], nil)
		m.client, m.pipeline, m.usage.metric = apiclient.New(ts.URL), routerPipeline(routerRaw), metricLatency
		m.Update(m.beginFetch()().(usageLoadedMsg))
		if lines(m.renderUsage(m.width, m.bodyHeight)) > m.bodyHeight {
			continue // the chart alone outgrows this pane
		}
		checked[size] = true
		m.usage.group = usage.GroupServer
		m.Update(m.beginFetch()().(usageLoadedMsg))
		view := m.renderUsage(m.width, m.bodyHeight)
		if n := lines(view); n > m.bodyHeight || !strings.Contains(view, "vpc-int") || !strings.Contains(view, "1.2s") {
			t.Errorf("%dx%d: %d lines in a %d-row body, or no vpc-int figure:\n%s", size[0], size[1], n, m.bodyHeight, view)
		}
		if strings.Contains(view, "±") && !strings.Contains(view, "\n\n  ┼ mean") {
			t.Errorf("%dx%d: each server has its own line, yet the blank row above the key is gone:\n%s", size[0], size[1], view)
		}
	}
	if !checked[[2]int{80, 24}] {
		t.Error("80x24 was skipped; it is the size this pins")
	}
}

// Below the palette cap a server breakdown draws what any breakdown draws: errors only decide which
// series keep a band, so a small failing series gets no extra row.
func TestStackedBars_ErrorsLeaveRowsToTheMetric(t *testing.T) {
	buckets := []usage.Bucket{
		{Counts: usage.Counts{Requests: 100}, Series: map[string]usage.Counts{
			"alpha": {Requests: 70}, "echo": {Requests: 30, Errors: 1}}},
		{Counts: usage.Counts{Requests: 300}, Series: map[string]usage.Counts{"alpha": {Requests: 300}}},
	}
	server := renderStackedBarsIn(buckets, metricRequests, usage.GroupServer, 80, 12, "")
	model := renderStackedBarsIn(buckets, metricRequests, usage.GroupMethod, 80, 12, "")
	if !slices.Equal(server, model) {
		t.Errorf("by server:\n%s\nby model:\n%s", strings.Join(server, "\n"), strings.Join(model, "\n"))
	}
}

// On a server breakdown a failing server keeps its named band past the palette cap whatever the
// metric ranks by; another breakdown ranks by the metric alone.
func TestStackedBars_KeepAFailingServerNamed(t *testing.T) {
	series := map[string]usage.Counts{"down": {Requests: 1, Errors: 1}}
	for i := range maxNamedSeries {
		series[fmt.Sprintf("busy-%d", i)] = usage.Counts{Requests: 100}
	}
	buckets := []usage.Bucket{{Counts: usage.Counts{Requests: int64(100*maxNamedSeries + 1)}, Series: series}}
	for g, want := range map[usage.Group]bool{usage.GroupServer: true, usage.GroupMethod: false} {
		view := strings.Join(renderStackedBarsIn(buckets, metricRequests, g, 120, 20, ""), "\n")
		if got := strings.Contains(view, "down (1)"); got != want {
			t.Errorf("%s: the failing server named = %v, want %v:\n%s", g, got, want, view)
		}
	}
}

// With a router, [o] on latency moves to the server breakdown; without one it does nothing.
func TestUsageKey_LatencyBreaksDownByServer(t *testing.T) {
	for _, tc := range []struct {
		pipeline *apiclient.PipelineView
		want     usage.Group
	}{{routerPipeline(routerRaw), usage.GroupServer}, {nil, usage.GroupNone}} {
		m := fitModel(t, paneUsage, 120, 40, nil)
		m.pipeline, m.usage.metric, m.usage.group = tc.pipeline, metricLatency, usage.GroupNone
		m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("o")})
		if m.usage.group != tc.want {
			t.Errorf("router %v: [o] on latency left group %q, want %q", tc.pipeline != nil, m.usage.group, tc.want)
		}
	}
}
