package main

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/accounting/eventsexport"
	"github.com/rossoctl/cortex/core/accounting/push"
	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/cost/pricing"
	"github.com/rossoctl/cortex/core/plugins/all"
	"github.com/rossoctl/cortex/core/sessionexport"
	"go.opentelemetry.io/otel/metric"
)

// accountantStateFile is the accountant's Tracker snapshot, under ~/.cortex.
const accountantStateFile = "accountant-state.json"

// machineIDFile is the metrics push's service.instance.id, under ~/.cortex.
const machineIDFile = "machine-id"

// newAccountingHost builds the process's accountant host. The Tracker snapshot is a laptop
// feature, decided by the same local-install test the session archive and the ledger use: a
// pod restart starts fresh, and no provider cache outlives an hour anyway (design §5.4).
//
// The options come from accounting.OptionsFrom, the same constructor cmd/cortex-envoy uses, so
// accounting.subscription_weights is read once here (the reloader refuses a reload that changes
// them) the same way in both binaries.
//
// sink receives each computed Result for the llm.savings.* counters; nil when nothing is pushed.
func newAccountingHost(c *config.Config, rates *pricing.Registry, sink *accounting.Sink) *accounting.Host {
	opts := accounting.OptionsFrom(c, rates, sink)
	if localInstall {
		if dir, err := defaultCortexDir(); err == nil {
			opts.SnapshotPath = filepath.Join(dir, accountantStateFile)
		}
	}
	h := accounting.New(opts)
	slog.Info("accounting enabled — context savings are computed by the accountant",
		"snapshot", opts.SnapshotPath)
	return h
}

// startMetricsPush starts the metrics push from c's metrics_push block, with the METRICS_PUSH_*
// environment applied, and returns the sink the accountant host observes into, the raw
// MeterProvider (for any other recorder that pushes through the same provider — see
// core/accounting/reqstats), and the function that flushes and stops the push. All three are
// no-ops/nil when nothing is pushed: no URL, disabled, or a block push.Start refuses — accounting
// fails open, so a bad URL costs the metrics, not the process.
//
// The machine id is kept in ~/.cortex/machine-id on a local install (the same local-install test
// the Tracker snapshot uses). In a cluster it is per process: a pod has no home to keep it in,
// and a restarted pod is a new instance to the collector.
func startMetricsPush(c *config.Config, rates pricing.Resolver) (*accounting.Sink, metric.MeterProvider, func(context.Context) error) {
	idPath := ""
	if localInstall {
		if dir, err := defaultCortexDir(); err == nil {
			idPath = filepath.Join(dir, machineIDFile)
		}
	}
	mp, shutdown, err := push.Start(c.MetricsPush.Resolve(metricsPushEnv), version, idPath)
	// The YAML block was already validated by config.Load, so a refusal here comes from the
	// METRICS_PUSH_* environment: runtime input, so a WARN and no push, never a failed start.
	if err != nil {
		slog.Warn("metrics push off — the metrics_push block was refused", "error", err)
		return nil, nil, func(context.Context) error { return nil }
	}
	return accounting.NewSink(mp, rates), mp, shutdown
}

// metricsPushEnv is the environment the metrics push block resolves against: os.Getenv,
// except that portable mode ignores the METRICS_PUSH* variables.
//
// The generated portable config says `metrics_push: enabled: false`, and Resolve applies
// the environment AFTER the file, so an exported METRICS_PUSH=true -- left in a shell rc
// for an install -- turned the push on for a run that was told it writes one directory
// you can delete. In portable mode the push follows the file alone: editing the file to
// enabled: true is the explicit way to send it.
func metricsPushEnv(name string) string {
	if portableMode && strings.HasPrefix(name, "METRICS_PUSH") {
		return ""
	}
	return os.Getenv(name)
}

// eventsEnv is the environment the events block resolves against: os.Getenv, except that
// portable mode ignores the EVENTS* variables. The same guard as metricsPushEnv, and for the
// same reason: the generated portable config says `events: enabled: false`, and Resolve applies
// the environment AFTER the file, so an EVENTS_URL left in a shell rc for an install would turn
// the export on for a run that was told it writes one directory you can delete.
func eventsEnv(name string) string {
	if portableMode && strings.HasPrefix(name, "EVENTS") {
		return ""
	}
	return os.Getenv(name)
}

// startEventsExport starts the structural-events export from c's events block, with the EVENTS_*
// environment applied, and returns the events.Emitter and the function that flushes and stops the
// export. Both are nil / a no-op when nothing is exported: no URL, disabled, or a block
// eventsexport.Start refuses — the export fails open, so a bad block costs the events, not the
// process.
//
// The export reuses the SAME machine id the metrics push keeps (~/.cortex/machine-id on a local
// install, per process in a cluster), so one process is one service.instance.id across both the
// metrics and the events signal.
//
// Sub-plan A: the Emitter is constructed and its shutdown is wired, but no code emits a real event
// through it yet. Later sub-plans hand the Emitter to the request and keep-alive paths.
func startEventsExport(c *config.Config) (*events.Emitter, func(context.Context) error) {
	idPath := ""
	if localInstall {
		if dir, err := defaultCortexDir(); err == nil {
			idPath = filepath.Join(dir, machineIDFile)
		}
	}
	emitter, shutdown, err := eventsexport.Start(c.Events.Resolve(eventsEnv), version, idPath, buildEventNames(), all.ContextGuruEventOptions()...)
	// The YAML block was already validated by config.Load, so a refusal here comes from the
	// EVENTS_* environment or the hash key file: runtime input, so a WARN and no export, never a
	// failed start.
	if err != nil {
		slog.Warn("events export off — the events block was refused", "error", err)
		return nil, func(context.Context) error { return nil }
	}
	return emitter, shutdown
}

// buildEventNames is the full events.WithNames allowlist (docs/events/events.md §8), assembled
// from the three packages that can each see their own part: core/accounting (Cortex's own
// operators and plugins, and the cache.host_miss_reason enum), core/plugins/all (context-guru's
// operators, components and presets, behind its own include_plugin_contextguru build tag — empty
// without it) and core/sessionexport (the client builtin tool names cortex already treats as a
// closed, cleartext-safe vocabulary for a different privacy gate, T10).
//
// Without this, eventsexport.Start called events.New with Names{} — the zero value — and every
// name on every event left as "other" (E1): a real downloaded event showed acct.ops[].operator
// "other" for every op, despite context-guru's own mask/dedup/etc. components having clearly run.
func buildEventNames() events.Names {
	cortex := accounting.EventNames()
	cg := all.ContextGuruEventNames()
	enums := make(map[string][]string, len(cortex.Enums)+len(cg.Enums))
	for k, v := range cortex.Enums {
		enums[k] = v
	}
	// cg.Enums (empty without include_plugin_contextguru, ContextGuruEventNames' own doc comment)
	// is the cg.sweep.*/cg.defer.*/cg.ka.* value lists -- disjoint keys from cortex.Enums, so a
	// plain merge never drops one host's entry for the other's.
	for k, v := range cg.Enums {
		enums[k] = v
	}
	return events.Names{
		Operators:    append(append([]string(nil), cortex.Operators...), cg.Operators...),
		Components:   cg.Components,
		Plugins:      cortex.Plugins,
		BuiltinTools: sessionexport.AllBuiltinToolNames(),
		Presets:      cg.Presets,
		Enums:        enums,
	}
}
