package plugins

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/pipeline"
)

// strictConsumer takes the SPIFFE provider and refuses a config with no token_url.
type strictConsumer struct{ consumerPlugin }

func (p *strictConsumer) Configure(raw json.RawMessage) error {
	var c struct {
		TokenURL string `json:"token_url"`
	}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &c)
	}
	if c.TokenURL == "" {
		return errors.New("token_url is required")
	}
	return nil
}

// Check configures an entry with no settings even when the plugin takes a dependency, and
// leaves an entry with settings to startup, which injects it.
func TestCheck_ConfiguresAnEntryWithNoSettings(t *testing.T) {
	const name = "test-check-strict-consumer"
	RegisterPlugin(name, func() pipeline.Plugin { return &strictConsumer{consumerPlugin{name: name}} })
	t.Cleanup(func() { UnregisterPlugin(name) })
	if err := Check(config.PluginEntry{Name: name}, pipeline.ListenerSupport{}); err == nil {
		t.Error("an entry with no settings was not configured")
	}
	if err := Check(config.PluginEntry{Name: name, Config: json.RawMessage(`{"audience":"a"}`)}, pipeline.ListenerSupport{}); err != nil {
		t.Errorf("an entry with settings was configured without its dependency: %v", err)
	}
}
