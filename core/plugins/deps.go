package plugins

import (
	"fmt"
	"log/slog"
	"sort"

	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/cost/pricing"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
	"github.com/rossoctl/cortex/core/spiffe"
	"github.com/rossoctl/cortex/core/storage"
)

// Deps are the process-wide dependencies a pipeline build can inject into plugins.
//
// Plugin factories take no construction arguments (see PluginFactory), so anything
// shared across the process has to arrive this way. A struct rather than a growing
// parameter list: BuildWithSPIFFE existed because SPIFFE needed injecting, and
// adding pricing the same way would have meant a third near-identical builder.
//
// Every field is optional. A zero Deps builds exactly what Build always did for every
// plugin that declares no listener-dependent capability (see pipeline.ListenerSupport).
type Deps struct {
	// SPIFFE is injected into plugins implementing spiffe.ProviderConsumer.
	SPIFFE *spiffe.Provider

	// Pricing is injected into plugins implementing pricing.ResolverConsumer.
	// Long-lived: the reloader rebuilds pipelines but the resolver is swapped in
	// place, so a plugin from any build sees current rates. See pricing.Registry.
	Pricing *pricing.Registry

	// Store is injected into plugins implementing storage.StoreConsumer: the process's
	// state that outlives it. Long-lived like Pricing: every build gets the same one,
	// so state a plugin saves survives a reload as well as a restart.
	Store storage.Store

	// History is injected into plugins implementing session.HistoryConsumer: the
	// session archive's events, for a process that keeps one.
	History session.History

	// Listener says which listener-dependent capabilities the listener this pipeline
	// serves can honor; a plugin declaring one it cannot is refused. The zero value
	// honors none of them, so a build that names no listener admits no such plugin.
	Listener pipeline.ListenerSupport

	// LocalInstall is true for a laptop proxy started from ~/.cortex, and is
	// injected into plugins implementing LocalInstallConsumer. Only cmd/cortex sets
	// it. The zero value is false, so a binary that has not decided is treated as a
	// shared deployment, where a plugin that runs the user's own programs must not.
	LocalInstall bool

	// Portable is true for a proxy serving in portable mode (`cortex --portable`), and is
	// injected into plugins implementing PortableConsumer. Only cmd/cortex sets it. It is
	// separate from LocalInstall on purpose: a portable proxy is not started from ~/.cortex,
	// and the plugins that key their paths on a local install must not move there (#2474).
	// It is false for a portable proxy whose user did not agree, at start, to run the scripts
	// in its directory: nothing in that directory can grant it (#2478).
	Portable bool

	// Accounting is the process's accountant host, nil when accounting is off. Set it on the
	// OUTBOUND build only: inference requests leave through that chain. With it set, the
	// pipeline is built with pipeline.WithAccountant, and it is injected into plugins
	// implementing AccountingConsumer. Long-lived like Pricing: every build a reload makes gets
	// the same Host, so its Tracker state survives the reload.
	Accounting *accounting.Host

	// Events is the process's structural-events Emitter (accountant#85), nil when nothing is
	// exported. Set it on the OUTBOUND build only, same as Accounting: it is injected into plugins
	// implementing EventsConsumer. Long-lived like Accounting; every build a reload makes gets the
	// same Emitter, so its producer.seq and per-thread state survive the reload.
	Events *events.Emitter
}

// AccountingConsumer is implemented by plugins that read the accountant's figures: the
// inference parser, which asks for a request's Result when it settles the cost; context-guru,
// which hands it its keep-alive pings; and session-budget, which counts those pings
// (Host.AddPingListener).
type AccountingConsumer interface {
	SetAccounting(*accounting.Host)
}

// EventsConsumer is implemented by plugins that emit the structural accountant.request /
// keep-alive (accountant.call, reason keepalive) events (accountant#85, docs/events/events.md §8): the inference parser, once
// per completed request, and context-guru, once per keep-alive ping.
type EventsConsumer interface {
	SetEvents(*events.Emitter)
}

// LocalInstallConsumer is implemented by plugins that behave differently on a
// local install. BuildWithDeps tells every such plugin, before Configure, whether
// this is one — false included, since false is the safe answer and must not depend
// on a plugin's zero value.
type LocalInstallConsumer interface {
	SetLocalInstall(bool)
}

// PortableConsumer is implemented by plugins that may do in portable mode what they do on a
// local install: the script plugin, which runs the user's own scripts from the portable
// directory. BuildWithDeps tells every such plugin, before Configure, false included.
type PortableConsumer interface {
	SetPortable(bool)
}

// Check configures a new instance of the plugin registered as e.Name with e.Config, as
// BuildWithDeps does, and returns what Configure refuses or what listener cannot honor. An
// entry with settings, of a plugin that takes a dependency BuildWithDeps injects, is not
// configured, since its settings may need that dependency to validate. It runs nothing.
func Check(e config.PluginEntry, listener pipeline.ListenerSupport) error {
	factory, ok := factoryFor(e.Name)
	if !ok {
		return fmt.Errorf("unknown plugin %q", e.Name)
	}
	p := factory()
	hasSettings := len(e.Config) > 0 && string(e.Config) != "null" && string(e.Config) != "{}"
	if c, ok := p.(pipeline.Configurable); ok && !(hasSettings && takesDeps(p)) {
		if err := c.Configure(e.Config); err != nil {
			return err
		}
	} else if !ok && len(e.Config) > 0 {
		return fmt.Errorf("plugin %q does not accept configuration", e.Name)
	}
	if c := listener.Unsupported(p.Capabilities()); c != "" {
		return fmt.Errorf("it declares %s, which the %s does not honor", c, listener.Name())
	}
	return nil
}

// takesDeps reports whether p takes a dependency BuildWithDeps injects before Configure.
func takesDeps(p pipeline.Plugin) bool {
	switch p.(type) {
	case spiffe.ProviderConsumer, pricing.ResolverConsumer, storage.StoreConsumer, session.HistoryConsumer,
		AccountingConsumer, EventsConsumer:
		return true
	}
	return false
}

// BuildWithDeps constructs a pipeline from an ordered list of plugin entries,
// injecting each supplied dependency into the plugins that consume it.
//
// For every plugin implementing pipeline.Configurable, Configure is called with the
// entry's Config bytes (nil when omitted). Passing config to a plugin that does not
// implement Configurable is rejected, so stale or misplaced config blocks fail at
// startup instead of being silently ignored. Unknown plugin names fail fast with an
// error listing every registered plugin.
//
// Dependencies are injected BEFORE Configure runs, so configuration code can use
// them. That ordering is the contract, not an implementation detail: a plugin's
// Configure may build rate- or identity-dependent state, and an injection landing
// afterwards would be silently too late.
//
// A nil dependency is NOT injected, rather than injected as nil. Handing a plugin a
// typed-nil interface would make its own `!= nil` guard true while every call
// through it panicked.
//
// This is the single builder. Build and BuildWithSPIFFE delegate here; before this
// they were two copies of the same forty lines, differing only in one injection.
func BuildWithDeps(entries []config.PluginEntry, deps Deps, opts ...pipeline.Option) (*pipeline.Pipeline, error) {
	ps := make([]pipeline.Plugin, 0, len(entries))
	policies := make([]pipeline.ErrorPolicy, 0, len(entries))

	for _, e := range entries {
		// ErrorPolicyOff removes the plugin from the running pipeline entirely — no
		// Configure, no Init, no dispatch. Operators use off as a kill-switch
		// without deleting the entry from YAML, which makes re-enabling a one-line
		// edit.
		if e.OnError.Resolved() == pipeline.ErrorPolicyOff {
			continue
		}
		factory, ok := factoryFor(e.Name)
		if !ok {
			pluginNames := RegisteredPlugins()
			if len(pluginNames) == 0 {
				slog.Warn("No registered plugins -- Build with --tags or use `go run .` to enable")
			}
			return nil, fmt.Errorf("unknown plugin %q (registered: %v)", e.Name, pluginNames)
		}
		p := factory()
		// Read before Configure: what an unconfigured instance reports is the ceiling
		// the catalog advertises for this name, and the configured instance is held to
		// it below.
		ceiling := p.Capabilities()

		if c, ok := p.(spiffe.ProviderConsumer); ok && deps.SPIFFE != nil {
			c.SetSPIFFEProvider(deps.SPIFFE)
		}
		if c, ok := p.(pricing.ResolverConsumer); ok && deps.Pricing != nil {
			c.SetPricingResolver(deps.Pricing)
		}
		if c, ok := p.(storage.StoreConsumer); ok && deps.Store != nil {
			c.SetStore(deps.Store)
		}
		if c, ok := p.(session.HistoryConsumer); ok && deps.History != nil {
			c.SetHistory(deps.History)
		}
		if c, ok := p.(LocalInstallConsumer); ok {
			c.SetLocalInstall(deps.LocalInstall)
		}
		if c, ok := p.(PortableConsumer); ok {
			c.SetPortable(deps.Portable)
		}
		if c, ok := p.(AccountingConsumer); ok && deps.Accounting != nil {
			c.SetAccounting(deps.Accounting)
		}
		if c, ok := p.(EventsConsumer); ok && deps.Events != nil {
			c.SetEvents(deps.Events)
		}

		if c, ok := p.(pipeline.Configurable); ok {
			if err := c.Configure(e.Config); err != nil {
				return nil, fmt.Errorf("configure %q: %w", e.Name, err)
			}
			// Wrap so the session API can surface the raw config on /v1/pipeline.
			p = pipeline.WrapConfigured(p, e.Config)
		} else if len(e.Config) > 0 {
			return nil, fmt.Errorf("plugin %q does not accept configuration", e.Name)
		}
		if c := deps.Listener.Unsupported(p.Capabilities()); c != "" {
			return nil, fmt.Errorf("plugin %q declares %s, which the %s does not honor", e.Name, c, deps.Listener.Name())
		}
		// A configured instance may narrow its capabilities. One the catalog does not
		// describe — it declares more than the ceiling, or a chain the catalog accepts
		// could refuse it — is reported, but not refused: the rule before narrowing existed
		// said capabilities never vary, nothing enforced it, and a plugin outside this
		// tree that widens from config would stop building if it were refused now.
		if diff := p.Capabilities().WithinCeiling(ceiling); diff != "" {
			slog.Warn("plugin's capabilities once configured differ from its unconfigured instance's; the catalog misdescribes it",
				"plugin", e.Name, "difference", diff)
		}
		ps = append(ps, p)
		policies = append(policies, e.OnError.Resolved())
	}

	if err := validateRelationships(ps); err != nil {
		return nil, err
	}
	opts = append(opts, pipeline.WithPolicies(policies...))
	// Checked on the pointer: a nil *Host wrapped in the interface would look set to the
	// pipeline and every hook call would go to a nil receiver.
	if deps.Accounting != nil {
		opts = append(opts, pipeline.WithAccountant(deps.Accounting))
	}
	return pipeline.New(ps, opts...)
}

// PricingConsumerPlugins lists the registered plugins whose instances implement
// pricing.ResolverConsumer — the plugins BuildWithDeps would inject the Registry
// into.
//
// Callers that gate Registry construction on actual need use this to assert their
// need-detection covers every consumer; a new consumer slipping past the predicate
// would otherwise silently receive no resolver and report its traffic as unpriced,
// which looks identical to having no rates configured.
//
// Probes by constructing each plugin and type-asserting, which is safe because
// PluginFactory is contractually a cheap, side-effect-free constructor. Mirrors
// SPIFFEConsumerPlugins; if a factory ever gains construction-time side effects,
// both switch to a static capability tag instead of a live probe.
func PricingConsumerPlugins() []string {
	registryMu.RLock()
	defer registryMu.RUnlock()
	var names []string
	for name, factory := range registry {
		if _, ok := factory().(pricing.ResolverConsumer); ok {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}
