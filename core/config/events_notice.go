package config

// The notice a fresh config's events export comes with. cortex --local prints it when it writes
// the built-in config, and agentop setup prints it under its config row, so every OS and every
// way in says the same: what is sent, how to stop it, and how to make the stop take effect.
// KEEP IN STEP with metricspush_notice.go: events is announced the same way metrics_push is.

const (
	// EventsSendsLine says what the export sends.
	EventsSendsLine = "It sends the accountant's structural events: one OTel log record for each request and each keep-alive ping. Every identifier in a record is a keyed hash, not the identifier itself, but the OTel resource also carries the same random machine id as service.instance.id that metrics_push sends, so the two are linkable to the same machine."
	// EventsStopLine says how to stop it.
	EventsStopLine = "To stop it, set events.enabled: false and remove any true EVENTS override in the proxy's environment, or set EVENTS=false there."
)

// EventsRestartLine says how to make a change to events take effect on goos (a runtime.GOOS
// value). The block is restart-only, for the same reason metrics_push is.
func EventsRestartLine(goos string) string {
	if goos == "windows" {
		return "Then restart the proxy: Ctrl-C in the terminal running cortex --local, and start it again."
	}
	return "Then restart the proxy: cortex service restart (or, for a cortex --local you started by hand, Ctrl-C and start it again)."
}

// EventsOnNotice is what a fresh config with events on is announced with: a first line naming
// where the events go, then the sends, stop and restart lines.
func EventsOnNotice(url, goos string) []string {
	return []string{
		"Structural events export is on: every request and keep-alive ping is recorded to " + url + ".",
		EventsSendsLine,
		EventsStopLine,
		EventsRestartLine(goos),
	}
}
