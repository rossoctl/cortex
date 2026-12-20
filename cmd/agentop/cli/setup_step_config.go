package cli

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/rossoctl/cortex/cmd/agentop/checklist"
	"github.com/rossoctl/cortex/core/config"
)

// configStep writes the built-in config through the installed cortex, or keeps
// the existing one, and runs both migrations itself, so service install's are
// no-ops after it.
type configStep struct{}

func (configStep) name() string { return "config" }

func (configStep) plan(env *setupEnv) (stepPlan, *problem) {
	p := stepPlan{label: "config"}
	cfg := env.configPath()
	if env.opts.praxis {
		if prob := praxisGatewayProblem(env); prob != nil {
			return p, prob
		}
	}
	// Without the plugin, the edited config does not build, and the proxy does not start.
	if env.opts.ibac && !ibacLinked() {
		return p, &problem{reason: "this cortex has no ibac plugin (a PROFILE=local build?)",
			fix: []string{"install a cortex with the full build profile, then " + env.rerun()}}
	}
	if !fileExists(cfg) {
		env.configFresh = true
		// The consent row names the push, as it does for an upgrade that adds it:
		// the built-in config sends data to a remote collector.
		p.verb, p.what, p.where = "write", "the cortex config (metrics push on)", env.tilde(cfg)
		if env.opts.ibac {
			p.what = "the cortex config (metrics push on, " + ibacConsent + ")"
		}
		return p, nil
	}
	loaded, err := config.Load(cfg)
	if err != nil {
		return p, &problem{reason: env.tilde(cfg) + " will not load: " + err.Error(),
			fix: []string{"correct it, then " + env.rerun(),
				"or, to start over from the built-in config, move it aside first: mv " +
					env.shellPath(cfg) + " " + env.shellPath(cfg+".broken")}}
	}
	// A plain re-run of the installer on a praxis install stages no gateway. The
	// new cortex then refuses the old one, and the proxy answers 503.
	if !env.opts.praxis && env.fromDir != "" && loaded.PraxisEnabled() {
		if prob := praxisGatewayProblem(env); prob != nil {
			prob.reason = "praxis mode is on in " + env.tilde(cfg) + ", and " + gatewayBinary + " is not staged"
			return p, prob
		}
	}
	pending, err := configMigrationPending(cfg)
	if err != nil {
		return p, &problem{reason: err.Error()}
	}
	// Listeners on every interface that the pins cannot bind to loopback are what
	// apply and service install refuse, whether or not a migration is pending.
	// Refused here, the run stops before any step changes anything.
	if listenerPinsBlocked(cfg) {
		if exposed := wildcardListeners(cfg); len(exposed) > 0 {
			return p, &problem{reason: env.tilde(cfg) + " binds " + strings.Join(exposed, ", ") +
				" on every interface, and the listener pins cannot be added",
				fix: []string{pinsRemedy}}
		}
	}
	praxisPending := false
	if env.opts.praxis {
		raw, err := os.ReadFile(cfg) //nolint:gosec // the user's config
		if err != nil {
			return p, &problem{reason: err.Error()}
		}
		if _, praxisPending, err = enablePraxisText(string(raw)); err != nil {
			return p, &problem{reason: env.tilde(cfg) + ": " + err.Error(),
				fix: []string{praxisHandFix + ", then " + env.rerun()}}
		}
	}
	ibacPending := false
	if env.opts.ibac {
		raw, err := os.ReadFile(cfg) //nolint:gosec // the user's config
		if err != nil {
			return p, &problem{reason: err.Error()}
		}
		if _, ibacPending, err = enableIBACText(string(raw)); err != nil {
			return p, &problem{reason: env.tilde(cfg) + ": " + err.Error(),
				fix: []string{ibacHandFix + ", then " + env.rerun()}}
		}
	}
	if !pending && !praxisPending && !ibacPending {
		p.done, p.doneMsg = true, env.tilde(cfg)+" (kept)"
		if note := keptIBACNote(loaded); env.opts.ibac && note != "" {
			p.doneMsg += " · " + note
		}
		return p, nil
	}
	// The praxis block, the metrics push and accounting for a new context-guru
	// entry, as the pins, take effect only on a restart.
	env.configPinsPending = listenerPinsPending(cfg) || praxisPending || configRestartPending(cfg)
	p.verb, p.what, p.where = "update", "the cortex config", env.tilde(cfg)+" (previous kept)"
	// The consent row names the push and the export: each starts to send data to
	// a remote collector.
	if raw, err := os.ReadFile(cfg); err == nil { //nolint:gosec // the user's config
		if metricsPushPending(string(raw)) {
			p.what += " and turn on metrics push"
		}
		if eventsPending(cfg, string(raw)) {
			p.what += " and turn on events export"
		}
	}
	// And IBAC: it starts to send typed prompts to a judge.
	if ibacPending {
		p.what += " and turn on " + ibacConsent
	}
	return p, nil
}

// apply snapshots the config and every migration backup, so the undo puts back
// exactly what was there. Its migration failures follow service install's rule.
// A failed pin migration fails the step only when the config binds a listener on
// every interface, and otherwise warns in the detail line. A Bob pricing failure
// only warns, because an unpriced Bob exposes nothing. A context-guru or metrics
// push failure also only warns: the proxy runs as it did before.
func (configStep) apply(env *setupEnv, _ *checklist.Running) (string, undo, error) {
	cfg := env.configPath()
	// Whether ~/.cortex was there before this step, not before this run: the undo
	// keeps one an earlier step made, as the binaries step does for previous/.
	_, statErr := os.Stat(env.cortexDir)
	dirExisted := statErr == nil
	var snaps []fileSnapshot
	for _, f := range []string{cfg, cfg + ".before-agentop-migrate", cfg + ".before-agentop-pricing",
		cfg + ".before-agentop-context-guru", cfg + ".before-agentop-metrics", cfg + ".before-agentop-events"} {
		s, err := snapshotFile(f)
		if err != nil {
			return "", undo{}, err
		}
		snaps = append(snaps, s)
	}
	u := undo{label: env.tilde(cfg), fn: func() error {
		var errs []error
		for _, s := range snaps {
			errs = append(errs, s.restore())
		}
		if !dirExisted {
			_ = os.Remove(env.cortexDir) // only succeeds when empty, which is the point
		}
		return errors.Join(errs...)
	}}
	manual := func(bak string) string {
		return "restore " + env.tilde(cfg) + " from " + env.tilde(cfg) + bak + ", or delete it on a fresh install"
	}
	u.manual = manual(".before-agentop-migrate")
	detail := env.tilde(cfg)
	if env.configFresh {
		// No timeout: --write-config writes one file and exits, and a hang here is
		// a hang of setup.
		out, err := exec.Command(filepath.Join(env.binDir, proxyBinary), "--local", "--write-config").CombinedOutput() //nolint:gosec
		if err != nil {
			return "", u, stepError{reason: "cortex --local --write-config failed", detail: tailLines(string(out), 5)}
		}
		if !fileExists(cfg) {
			return "", u, stepError{reason: "cortex --local --write-config wrote no " + env.tilde(cfg)}
		}
	}
	// wildcardListeners reports nothing for a config that will not load, so such a
	// config is refused here, as service install refuses it before migrating.
	if _, err := config.Load(cfg); err != nil {
		return "", u, stepError{reason: env.tilde(cfg) + " will not load", detail: []string{firstLine(err)}}
	}
	var log bytes.Buffer
	changed, pinsErr := migrateConfig(cfg, &log)
	// Not Bob's rate: a running proxy reloads pricing from the file by itself.
	env.configPinsChanged = changed
	if pinsErr != nil {
		if exposed := wildcardListeners(cfg); len(exposed) > 0 {
			return "", u, stepError{
				reason: env.tilde(cfg) + " binds " + strings.Join(exposed, ", ") +
					" on every interface, and the listener pins could not be added",
				detail: []string{firstLine(pinsErr), pinsRemedy},
			}
		}
	}
	priced, bobErr := migrateBobPricing(cfg, &log)
	cgChanged, cgRestart, cgErr := migrateContextGuru(cfg, &log)
	metricsChanged, metricsErr := migrateMetricsPush(cfg, &log)
	eventsChanged, eventsErr := migrateEvents(cfg, &log)
	// Not a context-guru change alone: a running proxy reloads it from the file.
	env.configPinsChanged = env.configPinsChanged || metricsChanged || eventsChanged || cgRestart
	// The backup of the first migration that ran holds the file from before this
	// run. .before-agentop-migrate is written once, so it may be older than this
	// run; each later migration rewrites its own backup.
	switch {
	case changed:
	case priced:
		u.manual = manual(".before-agentop-pricing")
	case cgChanged:
		u.manual = manual(".before-agentop-context-guru")
	case metricsChanged:
		u.manual = manual(".before-agentop-metrics")
	case eventsChanged:
		u.manual = manual(".before-agentop-events")
	}
	praxisOn := false
	if env.opts.praxis {
		var perr error
		if praxisOn, perr = enablePraxis(cfg); perr != nil {
			return "", u, stepError{reason: "praxis mode could not be turned on in " + env.tilde(cfg),
				detail: []string{firstLine(perr), praxisHandFix}}
		}
		env.configPinsChanged = env.configPinsChanged || praxisOn
	}
	// No restart: a running proxy hot-reloads the pipeline.
	ibacOn := false
	if env.opts.ibac {
		var ierr error
		if ibacOn, ierr = enableIBAC(cfg); ierr != nil {
			return "", u, stepError{reason: "IBAC could not be turned on in " + env.tilde(cfg),
				detail: []string{firstLine(ierr), ibacHandFix}}
		}
	}
	if !env.configFresh && (changed || priced || cgChanged || metricsChanged || eventsChanged || praxisOn || ibacOn) {
		detail += " · updated"
	}
	if praxisOn {
		detail += " · praxis mode on"
	}
	if ibacOn {
		detail += " · IBAC on (observe)"
	} else if env.opts.ibac {
		if c, err := config.Load(cfg); err == nil {
			if note := keptIBACNote(c); note != "" {
				detail += " · " + note
			}
		}
	}
	if pinsErr != nil {
		detail += " · listener pins not added (" + firstLine(pinsErr) + ")"
	}
	if bobErr != nil {
		detail += " · IBM Bob left unpriced (" + firstLine(bobErr) + ")"
	}
	if cgErr != nil {
		detail += " · context-guru not added (" + firstLine(cgErr) + ")"
	}
	if metricsErr != nil {
		detail += " · metrics push not added (" + firstLine(metricsErr) + ")"
	}
	if eventsErr != nil {
		detail += " · structural events not added (" + firstLine(eventsErr) + ")"
	}
	// What each new feature does goes under the row, as the migrations print it.
	var notes []string
	if cgChanged {
		detail += " · context-guru on"
		notes = append(notes, contextGuruOnLine)
	}
	// A fresh config is announced as a migrated one is: the built-in config pushes,
	// and the row should not be the only place a new install never hears of it.
	if metricsChanged || (env.configFresh && metricsPushOnIn(cfg)) {
		detail += " · metrics push on"
		notes = append(notes, metricsPushSendsLine, metricsPushStopLine, config.MetricsPushRestartLine(runtime.GOOS))
	}
	if eventsChanged || (env.configFresh && eventsOnIn(cfg)) {
		detail += " · events on"
		notes = append(notes, eventsSendsLine, eventsStopLine)
		if !eventsHasTokenIn(cfg) {
			notes = append(notes, "No token is set: until events.token (or EVENTS_TOKEN) is added, the collector refuses every record.")
		}
	}
	if ibacOn {
		notes = append(notes, ibacPullLine)
	}
	if len(notes) > 0 {
		detail += "\n" + strings.Join(notes, "\n")
	}
	return detail, u, nil
}

// metricsPushOnIn reports whether the config at path pushes metrics: the block is
// on and names a collector. A config that will not load reads as false.
func metricsPushOnIn(path string) bool {
	c, err := config.Load(path)
	if err != nil {
		return false
	}
	m := c.MetricsPush
	return m != nil && m.IsEnabled() && m.URL != ""
}

// eventsOnIn reports whether the config at path exports events: the block is on
// and names a collector. A config that will not load reads as false.
func eventsOnIn(path string) bool {
	c, err := config.Load(path)
	if err != nil {
		return false
	}
	return c.Events != nil && c.Events.On()
}

// eventsHasTokenIn reports whether the config at path, or its environment,
// carries an events token. A config that will not load reads as false.
func eventsHasTokenIn(path string) bool {
	c, err := config.Load(path)
	if err != nil {
		return false
	}
	if c.Events == nil {
		return false
	}
	return c.Events.Resolve(os.Getenv).Token != ""
}

// pinsRemedy is service install's remedy for listeners the pin migration cannot
// bind to loopback.
const pinsRemedy = "add `bind_loopback_only: true` under listener:, or delete the file and run: cortex --local --write-config"

// listenerPinsBlocked reports whether the file at path lacks listener pins that
// migrateConfig cannot add.
func listenerPinsBlocked(path string) bool {
	raw, err := os.ReadFile(path) //nolint:gosec // the user's config
	if err != nil {
		return false
	}
	missing, err := missingListenerPins(raw)
	return err == nil && len(missing) > 0 && !listenerPinsPending(path)
}

// listenerPinsPending is pinsMigrationPending for the file at path, with any
// error, the file's own included, read as not pending.
func listenerPinsPending(path string) bool {
	raw, err := os.ReadFile(path) //nolint:gosec // the user's config
	if err != nil {
		return false
	}
	pending, err := pinsMigrationPending(raw)
	return err == nil && pending
}

// firstLine is err's message up to its first newline.
func firstLine(err error) string { return strings.SplitN(err.Error(), "\n", 2)[0] }

// tailLines is the last n non-empty lines of s.
func tailLines(s string, n int) []string {
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(s), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines
}
