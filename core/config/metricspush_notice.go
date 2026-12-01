package config

// The notice a fresh config's metrics push comes with. cortex --local prints it when it writes
// the built-in config, and agentop setup prints it under its config row, so every OS and every
// way in says the same: what is sent, how to stop it, and how to make the stop take effect.

const (
	// MetricsPushSendsLine says what the push sends.
	MetricsPushSendsLine = "It sends the savings, inference, keep-alive and cache counters, with a random machine id as service.instance.id. It sends no prompt, path, host, session or key."
	// MetricsPushStopLine says how to stop it.
	MetricsPushStopLine = "To stop it, set metrics_push.enabled: false, or METRICS_PUSH=false in the proxy's environment."
)

// MetricsPushRestartLine says how to make a change to metrics_push take effect on goos (a
// runtime.GOOS value). The block is restart-only: until the proxy restarts, the reloader refuses
// the edited file, the rest of the save with it.
//
// There is no `agentop service` on Windows (#1520): the proxy is the cortex --local a user
// started in a terminal.
func MetricsPushRestartLine(goos string) string {
	if goos == "windows" {
		return "Then restart the proxy: Ctrl-C in the terminal running cortex --local, and start it again."
	}
	return "Then restart the proxy: agentop service restart (or, for a cortex --local you started by hand, Ctrl-C and start it again)."
}

// MetricsPushOnNotice is what a fresh config with the push on is announced with: a first line
// naming where the counters go, then the sends, stop and restart lines.
func MetricsPushOnNotice(url, goos string) []string {
	return []string{
		"Metrics push is on: every 60s Cortex pushes its counters to " + url + ".",
		MetricsPushSendsLine,
		MetricsPushStopLine,
		MetricsPushRestartLine(goos),
	}
}
