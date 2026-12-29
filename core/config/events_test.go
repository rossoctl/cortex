package config

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/rossoctl/cortex/core/redact"
	"gopkg.in/yaml.v3"
)

func TestEventsConfig_ResolveDefaults(t *testing.T) {
	got := (*EventsConfig)(nil).Resolve(envOf(nil))
	if !got.IsEnabled() || got.URL != "" || got.Token != "" || got.HashKeyFile != "" || got.HashKeyID != "" {
		t.Errorf("Resolve(nil) = %+v, want enabled, no URL, no token, no hash key", got)
	}
	if !got.IsPrefixAtMessagesOn() {
		t.Error("IsPrefixAtMessagesOn() = false, want true: an absent key defaults to on in Cortex")
	}
	if got.On() {
		t.Error("On() with no URL, want false: nothing is exported without a URL")
	}
}

// prefix_at_messages defaults to ON in Cortex, unlike the accountant option's own default and
// unlike context-guru's events.prefix_at_messages (off by default there, context-guru#1842). An
// absent key leaves it on; an explicit false, in the file or EVENTS_PREFIX_AT_MESSAGES, turns it
// off.
func TestEventsConfig_PrefixAtMessagesDefaultsOn(t *testing.T) {
	if (EventsConfig{}).IsPrefixAtMessagesOn() != true {
		t.Error("the zero value should default prefix_at_messages to on")
	}
	off := false
	if (EventsConfig{PrefixAtMessages: &off}).IsPrefixAtMessagesOn() {
		t.Error("an explicit false should turn prefix_at_messages off")
	}
	on := true
	if !(EventsConfig{PrefixAtMessages: &on}).IsPrefixAtMessagesOn() {
		t.Error("an explicit true should keep prefix_at_messages on")
	}
}

// EVENTS_PREFIX_AT_MESSAGES overrides the file, same as the other EVENTS_* variables; an
// unreadable value turns it off, the same fail-safe rule as EVENTS itself.
func TestEventsConfig_ResolvePrefixAtMessagesEnvOverride(t *testing.T) {
	on := true
	e := &EventsConfig{PrefixAtMessages: &on}
	if got := e.Resolve(envOf(map[string]string{"EVENTS_PREFIX_AT_MESSAGES": "false"})); got.IsPrefixAtMessagesOn() {
		t.Error("EVENTS_PREFIX_AT_MESSAGES=false left it on")
	}
	if got := e.Resolve(envOf(map[string]string{"EVENTS_PREFIX_AT_MESSAGES": "not-a-bool"})); got.IsPrefixAtMessagesOn() {
		t.Error("an unreadable EVENTS_PREFIX_AT_MESSAGES left it on")
	}
	// The receiver is not changed.
	if !*e.PrefixAtMessages {
		t.Errorf("Resolve changed its receiver: %+v", e)
	}
	// With no override, the file's own value (even an explicit false) survives Resolve.
	off := false
	e2 := &EventsConfig{PrefixAtMessages: &off}
	if got := e2.Resolve(envOf(nil)); got.IsPrefixAtMessagesOn() {
		t.Error("Resolve with no env override should keep the file's explicit false")
	}
}

func TestEventsConfig_ResolveEnvOverrides(t *testing.T) {
	off := false
	e := &EventsConfig{Enabled: &off, URL: "https://a.example", Token: "file", HashKeyFile: "/a/key", HashKeyID: "k1"}
	got := e.Resolve(envOf(map[string]string{
		"EVENTS":               "true",
		"EVENTS_URL":           "https://b.example",
		"EVENTS_TOKEN":         "env",
		"EVENTS_HASH_KEY_FILE": "/b/key",
		"EVENTS_HASH_KEY_ID":   "k2",
	}))
	if !got.IsEnabled() || got.URL != "https://b.example" || got.Token != "env" ||
		got.HashKeyFile != "/b/key" || got.HashKeyID != "k2" {
		t.Errorf("Resolve = %+v, want the env values", got)
	}
	if !got.On() {
		t.Error("On() = false, want true")
	}
	// The receiver is not changed.
	if *e.Enabled || e.URL != "https://a.example" || e.HashKeyID != "k1" {
		t.Errorf("Resolve changed its receiver: %+v", e)
	}
	// An unreadable EVENTS turns the export off: nothing leaves the machine on a typo.
	if got := e.Resolve(envOf(map[string]string{"EVENTS": "yes please", "EVENTS_URL": "https://b.example"})); got.On() {
		t.Error("an unreadable EVENTS left the export on")
	}
}

func TestEventsConfig_Validate(t *testing.T) {
	for _, c := range []struct {
		url string
		ok  bool
	}{
		{"", true},
		{"https://collector.example.com", true},
		{"https://collector.example.com/cortex", true},
		{"http://localhost:4318", true},
		{"http://127.0.0.1:4318/cortex", true},
		{"http://[::1]:4318", true},
		{"http://collector.example.com", false},
		{"http://10.0.0.5:4318", false},
		{"ftp://collector.example.com", false},
		{"collector.example.com", false},
	} {
		err := EventsConfig{URL: c.url}.Validate()
		if (err == nil) != c.ok {
			t.Errorf("Validate(%q) = %v, want ok=%v", c.url, err, c.ok)
		}
	}
}

func TestEventsConfig_ValidateHashKeyID(t *testing.T) {
	for _, c := range []struct {
		id string
		ok bool
	}{
		{"", true},
		{"k1", true},
		{"cortex-prod.2026", true},
		{"a0_b-c.d", true},
		{"_leading", false}, // must start with [a-z0-9]
		{"-leading", false},
		{"UPPER", false},
		{strings.Repeat("a", 33), false}, // at most 32
	} {
		err := EventsConfig{HashKeyID: c.id}.Validate()
		if (err == nil) != c.ok {
			t.Errorf("Validate(hash_key_id=%q) = %v, want ok=%v", c.id, err, c.ok)
		}
	}
}

// A bad events block fails config.Validate, like every block.
func TestEventsConfig_YAMLAndValidateRefusesHTTP(t *testing.T) {
	var c Config
	src := "events:\n  enabled: true\n  url: http://collector.example.com\n  token: t\n  hash_key_id: k1\n"
	if err := yaml.Unmarshal([]byte(src), &c); err != nil {
		t.Fatal(err)
	}
	if c.Events == nil || c.Events.URL != "http://collector.example.com" || c.Events.HashKeyID != "k1" {
		t.Fatalf("decoded %+v", c.Events)
	}
	c.Mode = ModeProxySidecar
	ApplyPreset(&c)
	c.Listener.ReverseProxyBackend = "http://127.0.0.1:9"
	if err := Validate(&c); err == nil || !strings.Contains(err.Error(), "events.url") {
		t.Errorf("Validate = %v, want an events.url error", err)
	}
}

// prefix_at_messages round-trips through YAML like the other events.* fields.
func TestEventsConfig_PrefixAtMessagesYAMLRoundTrips(t *testing.T) {
	var c Config
	src := "events:\n  enabled: true\n  url: https://c.example\n  hash_key_id: k1\n  prefix_at_messages: false\n"
	if err := yaml.Unmarshal([]byte(src), &c); err != nil {
		t.Fatal(err)
	}
	if c.Events == nil || c.Events.PrefixAtMessages == nil || *c.Events.PrefixAtMessages {
		t.Fatalf("decoded %+v, want prefix_at_messages: false", c.Events)
	}
	if c.Events.IsPrefixAtMessagesOn() {
		t.Error("IsPrefixAtMessagesOn() = true, want false")
	}
}

// With no prefix_at_messages key at all, a loaded block defaults to on.
func TestEventsConfig_PrefixAtMessagesAbsentKeyDefaultsOn(t *testing.T) {
	var c Config
	src := "events:\n  enabled: true\n  url: https://c.example\n  hash_key_id: k1\n"
	if err := yaml.Unmarshal([]byte(src), &c); err != nil {
		t.Fatal(err)
	}
	if c.Events == nil || !c.Events.IsPrefixAtMessagesOn() {
		t.Fatalf("decoded %+v, want prefix_at_messages on by default", c.Events)
	}
}

// The token is served redacted on /config, which marshals the Config as JSON.
func TestEventsConfig_TokenIsRedactedOnConfig(t *testing.T) {
	raw, err := json.Marshal(&Config{Events: &EventsConfig{URL: "https://c.example", Token: "s3cret-token"}})
	if err != nil {
		t.Fatal(err)
	}
	if out := string(redact.JSON(raw)); strings.Contains(out, "s3cret-token") {
		t.Errorf("redacted /config still holds the token: %s", out)
	}
}

// A credential in the URL's user info or query never reaches an error: Validate quotes the URL
// only as SafeURL gives it.
func TestEventsConfig_ErrorsNeverQuoteURLCredentials(t *testing.T) {
	for _, raw := range []string{"http://u:p@collector.example.com/x?token=t", "https://u:p@collector.example.com/x?token=t"} {
		err := EventsConfig{URL: raw}.Validate()
		if err == nil {
			t.Fatalf("Validate(%q) accepted it", raw)
		}
		for _, secret := range []string{"u:p", "token=t", raw} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("Validate(%q) = %q, quotes %q", raw, err, secret)
			}
		}
	}
}
