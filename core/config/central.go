package config

import (
	_ "embed"
	"fmt"

	"gopkg.in/yaml.v3"
)

//go:embed central.yaml
var centralYAML []byte

// centralAddresses is central.yaml's shape: the central collector's metrics-push
// and events URLs, kept in one committed file so the collector's address has a
// single place to change, with the binary reading it through go:embed rather
// than a file on disk.
type centralAddresses struct {
	MetricsPushURL string `yaml:"metrics_push_url"`
	EventsURL      string `yaml:"events_url"`
}

// MetricsPushURL and EventsURL are the central collector's default addresses,
// read from central.yaml at build time. cmd/cortex/local.go's built-in config
// and agentop's migrate-metrics/migrate-events steps use these instead of their
// own literal.
var MetricsPushURL, EventsURL = mustCentralAddresses()

func mustCentralAddresses() (metricsPushURL, eventsURL string) {
	var a centralAddresses
	if err := yaml.Unmarshal(centralYAML, &a); err != nil {
		panic(fmt.Sprintf("core/config: central.yaml does not parse: %v", err))
	}
	if a.MetricsPushURL == "" || a.EventsURL == "" {
		panic("core/config: central.yaml is missing metrics_push_url or events_url")
	}
	return a.MetricsPushURL, a.EventsURL
}
