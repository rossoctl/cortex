package tui

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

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

// labelsJSON is a /v1/usage answer in which glm fails half its requests beside a healthy ete.
const labelsJSON = `{"window":"6h","bucketSeconds":1800,"group":"endpoint",
  "buckets":[{"at":"2026-12-09T10:00:00Z","requests":838,"errors":28,
    "series":{"ete.example.com":{"requests":823,"errors":23},"glm.example.com":{"requests":10,"errors":5},
      "mcp.example.com":{"requests":5}}}],
  "totals":{"requests":838,"errors":28}}`

// The host breakdown names a router's servers from the endpoint axis, so a failing one shows by
// name. Without a router, or on another axis, the labels stay as they are.
func TestUsagePane_NamesEachServersErrors(t *testing.T) {
	var asked string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.Query().Get("group")
		_, _ = w.Write([]byte(labelsJSON))
	}))
	defer ts.Close()
	for _, tc := range []struct {
		pipeline   *apiclient.PipelineView
		group      usage.Group
		asked      usage.Group
		want, none []string
	}{
		{routerPipeline(routerRaw), usage.GroupHost, usage.GroupEndpoint,
			[]string{"by server", "glm (5)", "ete (23)", noServerLabel}, nil},
		{nil, usage.GroupHost, usage.GroupHost,
			[]string{"by host", "glm.example.com (5)", "mcp.example.com"}, []string{noServerLabel}},
		{routerPipeline(routerRaw), usage.GroupStatus, usage.GroupStatus,
			[]string{"by status", "glm.example.com"}, []string{noServerLabel}},
	} {
		m := fitModel(t, paneUsage, 120, 40, nil)
		m.client, m.pipeline = apiclient.New(ts.URL), tc.pipeline
		m.usage.group, m.usage.metric = tc.group, metricErrors
		m.Update(m.beginFetch()().(usageLoadedMsg))
		view := m.renderUsage(m.width, m.bodyHeight)
		if asked != string(tc.asked) {
			t.Errorf("router %v, %s: asked for group=%s, want %s", tc.pipeline != nil, tc.group, asked, tc.asked)
		}
		missing := slices.DeleteFunc(slices.Clone(tc.want), func(s string) bool { return strings.Contains(view, s) })
		extra := slices.DeleteFunc(slices.Clone(tc.none), func(s string) bool { return !strings.Contains(view, s) })
		if len(missing) > 0 || len(extra) > 0 {
			t.Errorf("router %v, %s: the pane lacks %q and shows %q:\n%s", tc.pipeline != nil, tc.group, missing, extra, view)
		}
	}
}

// The wire's "method" axis is the model series, so the header says so; other axes keep their names.
func TestUsageGroupName(t *testing.T) {
	if got := usageGroupName(usage.GroupMethod, false); got != "model" {
		t.Errorf("usageGroupName(method) = %q, want model", got)
	}
	if got := usageGroupName(usage.GroupStatus, true); got != "status" {
		t.Errorf("usageGroupName(status, by server) = %q, want status", got)
	}
}
