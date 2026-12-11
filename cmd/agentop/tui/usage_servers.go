package tui

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/rossoctl/cortex/cmd/agentop/apiclient"
	"github.com/rossoctl/cortex/cmd/agentop/servers"
	"github.com/rossoctl/cortex/core/cost/usage"
	"github.com/rossoctl/cortex/core/plugins/inferencerouter/routerconfig"
)

// noServerLabel is the server breakdowns' share of traffic the router did not route, such as MCP
// servers and direct vendor calls. The parentheses keep it from reading as a server's name.
const noServerLabel = "(no server)"

// usageGroups is the [o] cycle for the metric: the server breakdowns join it while the router
// routes, and latency breaks down by those only.
func usageGroups(latency, routed bool) []usage.Group {
	switch {
	case latency && routed:
		return []usage.Group{usage.GroupNone, usage.GroupServer, usage.GroupServerModel}
	case latency:
		return nil
	case routed:
		return []usage.Group{usage.GroupNone, usage.GroupStatus, usage.GroupMethod, usage.GroupPlugin,
			usage.GroupHost, usage.GroupServer, usage.GroupServerModel}
	}
	return []usage.Group{usage.GroupNone, usage.GroupStatus, usage.GroupMethod, usage.GroupPlugin, usage.GroupHost}
}

// routerRoutes is the active router and whether it routes to a server.
func (m *model) routerRoutes() (routerconfig.Config, bool) {
	router, on := m.activeRouter()
	return router, on && len(router.Servers) > 0
}

// serverAxis reports whether g breaks traffic down by the router's servers.
func serverAxis(g usage.Group) bool { return g == usage.GroupServer || g == usage.GroupServerModel }

// remainderLabel names the share of a bucket that no series of g claims.
func remainderLabel(g usage.Group) string {
	if serverAxis(g) {
		return noServerLabel
	}
	return unlabelledLabel
}

// unknownGroup reports a proxy that refused the breakdown as one it does not know.
func unknownGroup(err error) bool {
	return errors.Is(err, apiclient.ErrBadRequest) && strings.Contains(err.Error(), "unknown group")
}

// serverSeries names each endpoint series of snap by its servers (servers.OnEndpoint) and folds
// the rest into noServerLabel, for a proxy without group=server. Servers one endpoint cannot tell
// apart share a series that names them all; the aggregator's overflow keeps its name.
func serverSeries(snap *usage.Snapshot, router routerconfig.Config) *usage.Snapshot {
	return regroupSeries(snap, func(label string) string {
		if label == tailLabel {
			return label
		}
		names := servers.OnEndpoint(router, label)
		if len(names) == 0 {
			return noServerLabel
		}
		for i, name := range names {
			names[i] = sanitizeLabel(name)
		}
		return strings.Join(names, "+")
	})
}

// erroringFirst moves the series with errors ahead of the rest, each group in its own order, so a
// failing server keeps a named band past the palette cap.
func erroringFirst(buckets []usage.Bucket, series []seriesKey) []seriesKey {
	errs := map[string]int64{}
	for _, b := range buckets {
		for label, c := range b.Series {
			errs[label] += c.Errors
		}
	}
	slices.SortStableFunc(series, func(a, b seriesKey) int {
		return cmp.Compare(min(errs[b.label], 1), min(errs[a.label], 1))
	})
	return series
}

// usageGroupName is the header's word for group. The wire's "method" is the model series under
// the name it shipped with (usage.GroupMethod), so it reads as the model.
func usageGroupName(group usage.Group) string {
	switch group {
	case usage.GroupMethod:
		return string(usage.GroupModel)
	case usage.GroupServerModel:
		return "server & model"
	}
	return string(group)
}

// compactNameLen caps a server name on the one-line latency list.
const compactNameLen = 24

// latencySeries counts the series with a latency sample in the window.
func latencySeries(buckets []usage.Bucket) int {
	seen := map[string]bool{}
	for _, b := range buckets {
		for label, l := range b.SeriesLatency {
			if l.Samples > 0 {
				seen[label] = true
			}
		}
	}
	return len(seen)
}

// serverLatencyLines lists each series' latency over the window, slowest first, in at most rows
// lines of width columns: a line per series when they fit, else one line of each series' mean.
func serverLatencyLines(buckets []usage.Bucket, width, rows int) []string {
	type sums struct{ n, sum, sumSq float64 }
	by := map[string]*sums{}
	for _, b := range buckets {
		for label, l := range b.SeriesLatency {
			if by[label] == nil {
				by[label] = &sums{}
			}
			n := float64(l.Samples)
			by[label].n += n
			by[label].sum += l.MeanMs * n
			by[label].sumSq += n * (l.StdDevMs*l.StdDevMs + l.MeanMs*l.MeanMs)
		}
	}
	mean := func(label string) float64 { return by[label].sum / by[label].n }
	var labels []string
	for label, s := range by {
		if s.n > 0 {
			labels = append(labels, label)
		}
	}
	slices.SortFunc(labels, func(x, y string) int {
		return cmp.Or(cmp.Compare(mean(y), mean(x)), strings.Compare(x, y))
	})
	switch {
	case rows <= 0 || len(labels) == 0:
		return nil
	case len(labels) > rows:
		means := make([]string, len(labels))
		for i, label := range labels {
			// A name is capped so the slowest server's mean stays on the line.
			means[i] = truncRight(sanitizeLabel(label), compactNameLen) + " " + humanizeDurationMs(mean(label))
		}
		return []string{truncRight("  "+strings.Join(means, " · "), width)}
	}
	lines := make([]string, 0, len(labels))
	for _, label := range labels {
		s, m := by[label], mean(label)
		figures := fmt.Sprintf("  %s ±%s  (%d)", humanizeDurationMs(m),
			humanizeDurationMs(math.Sqrt(max(s.sumSq/s.n-m*m, 0))), int64(s.n))
		name := truncRight(sanitizeLabel(label), max(width-2-len([]rune(figures)), 8))
		lines = append(lines, "  "+name+figures)
	}
	return lines
}
