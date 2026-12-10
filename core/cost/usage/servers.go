package usage

import (
	"math"

	"github.com/rossoctl/cortex/core/model"
)

// Latency is one series' latency in a bucket: the mean and population standard deviation of its
// measured durations, over Samples of them.
type Latency struct {
	MeanMs   float64 `json:"meanMs"`
	StdDevMs float64 `json:"stdDevMs,omitempty"`
	Samples  int64   `json:"samples"`
}

// latencySums is a series' running latency, kept as sums so buckets merge exactly.
type latencySums struct {
	n          int64
	sum, sumSq float64
}

func (l *latencySums) add(o latencySums) {
	l.n += o.n
	l.sum += o.sum
	l.sumSq += o.sumSq
}

func (l latencySums) wire() Latency {
	if l.n == 0 {
		return Latency{}
	}
	mean := l.sum / float64(l.n)
	out := Latency{MeanMs: mean, Samples: l.n}
	if variance := l.sumSq/float64(l.n) - mean*mean; variance > 0 {
		out.StdDevMs = math.Sqrt(variance)
	}
	return out
}

// sumsOf turns a wire Latency back into sums, so wire buckets merge exactly.
func sumsOf(l Latency) latencySums {
	n := float64(l.Samples)
	return latencySums{n: l.Samples, sum: l.MeanMs * n, sumSq: n * (l.StdDevMs*l.StdDevMs + l.MeanMs*l.MeanMs)}
}

// serverTally is a bucket's routed traffic: by server, alone and with its model, and the
// latency of each.
type serverTally struct {
	byServer, byServerModel   map[string]Counts
	serverLat, serverModelLat map[string]latencySums
}

// tally is b's serverTally, made on first use.
func (b *bucket) tally() *serverTally {
	if b.servers == nil {
		b.servers = &serverTally{}
	}
	return b.servers
}

// counts is s's tally on axis g, nil-safe.
func (s *serverTally) counts(g Group) map[string]Counts {
	switch {
	case s == nil:
		return nil
	case g == GroupServer:
		return s.byServer
	}
	return s.byServerModel
}

// serverAxis reports whether g breaks traffic down by the server the inference-router sent it
// to. Those axes carry per-series latency and rank series with errors first.
func serverAxis(g Group) bool { return g == GroupServer || g == GroupServerModel }

// routedServer is the server the inference-router sent the request of e to: from its request
// event, held in pending until the response, or from a denied event, which carries the request's
// invocations.
func routedServer(e *model.SessionEvent, pending string) string {
	if pending == "" && e.Phase == model.SessionDenied {
		return model.RoutedServer(e.Invocations)
	}
	return pending
}

// noModelLabel is the model half of a GroupServerModel label for a request with no model, such
// as one denied before its response.
const noModelLabel = "(no model)"

// serverModelLabel is the GroupServerModel label of one request: the server, a slash, the model.
// A server name holds no slash, so the first one splits the label.
func serverModelLabel(server, modelName string) string {
	if modelName == "" {
		modelName = noModelLabel
	}
	return ringLabel(server + "/" + modelName)
}

// labelServer files one event's Counts on the server axes.
func (b *bucket) labelServer(server, modelName string, one Counts) {
	if server == "" {
		return
	}
	s := b.tally()
	addLabel(&s.byServer, ringLabel(server), one)
	addLabel(&s.byServerModel, serverModelLabel(server, modelName), one)
}

// timeServer adds one measured duration to the server axes, under the labels labelServer filed
// the event at.
func (b *bucket) timeServer(server, modelName string, ms float64) {
	if server == "" {
		return
	}
	s := b.tally()
	one := latencySums{n: 1, sum: ms, sumSq: ms * ms}
	addLatency(&s.serverLat, filedAt(s.byServer, ringLabel(server)), one)
	addLatency(&s.serverModelLat, filedAt(s.byServerModel, serverModelLabel(server, modelName)), one)
}

// filedAt is the key addLabel filed key under in m: itself, or the overflow once m was full.
func filedAt(m map[string]Counts, key string) string {
	if _, ok := m[key]; ok {
		return key
	}
	return overflowLabel
}

func addLatency(m *map[string]latencySums, key string, l latencySums) {
	if *m == nil {
		*m = map[string]latencySums{}
	}
	cur := (*m)[key]
	cur.add(l)
	(*m)[key] = cur
}

// seriesLatency copies g's per-series latency for the wire, or nil for an axis without it.
func (b *bucket) seriesLatency(g Group) map[string]Latency {
	switch {
	case b.servers == nil:
		return nil
	case g == GroupServer:
		return wireLatency(b.servers.serverLat)
	case g == GroupServerModel:
		return wireLatency(b.servers.serverModelLat)
	}
	return nil
}

// latencyInto merges o's latency on one server axis into *dst, under the key each label was filed
// at; it is addLabels' filed callback.
func latencyInto(dst *map[string]latencySums, src map[string]latencySums) func(from, to string) {
	return func(from, to string) {
		if l, ok := src[from]; ok {
			addLatency(dst, to, l)
		}
	}
}

// mergeLatency adds src's per-series latency into dst under the key keyOf gives each label.
func mergeLatency(dst map[string]latencySums, src map[string]Latency, keyOf func(string) string) {
	for k, l := range src {
		cur := dst[keyOf(k)]
		cur.add(sumsOf(l))
		dst[keyOf(k)] = cur
	}
}

// wireLatency is sums for the wire, or nil when there are none.
func wireLatency(sums map[string]latencySums) map[string]Latency {
	if len(sums) == 0 {
		return nil
	}
	out := make(map[string]Latency, len(sums))
	for k, l := range sums {
		out[k] = l.wire()
	}
	return out
}

// errorsFirst ranks a series with more errors ahead, then by cost and requests as CapSeries does,
// so a server that only fails keeps a named series.
func errorsFirst(a, b Counts) int {
	if a.Errors != b.Errors {
		if a.Errors > b.Errors {
			return -1
		}
		return 1
	}
	return byCost(a, b)
}
