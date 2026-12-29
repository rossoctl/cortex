package config

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// EventsConfig is the top-level `events:` block: where Cortex exports the accountant's structural
// events (one OTel log record for each request and each keep-alive ping, accountant#85), over
// OTLP/HTTP, to a collector. It mirrors MetricsPushConfig: the host owns the OTel SDK, the
// exporter, the URL and the token, and the accountant/events module only builds records.
//
//	events:
//	  enabled: true           # default true, but with no URL nothing is exported
//	  url: ""                 # no default; EVENTS_URL overrides
//	  token: ""               # EVENTS_TOKEN; sent as Authorization: Bearer <token>
//	  hash_key_file: ""       # EVENTS_HASH_KEY_FILE; a file with the HMAC key that hashes every id
//	  hash_key_id: ""         # EVENTS_HASH_KEY_ID; names the key, so a rotation never joins old hashes
//	  prefix_at_messages: true # default true in Cortex; EVENTS_PREFIX_AT_MESSAGES overrides
//
// There is no default URL in code: with no URL nothing leaves the machine. Every identifier in an
// event is a keyed hash (accountant/events §5); the key is read from hash_key_file, never from the
// config, so the config file carries no secret but the token. A rotation of the key uses a new
// hash_key_id.
//
// NOT HOT-RELOADABLE: the export is started once at boot, so a reload that changes the block is
// refused (reloader.validateReloadable), as for metrics_push.*. The token is never logged; /config
// serves it redacted (core/redact matches the key "token").
type EventsConfig struct {
	// Enabled is nil for the default, true.
	Enabled *bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	// URL is the collector's base URL; the exporter posts to <url>/v1/logs. https, or http to a
	// loopback address only.
	URL string `yaml:"url,omitempty" json:"url,omitempty"`
	// Token is the collector's bearer token. Empty sends no Authorization header.
	Token string `yaml:"token,omitempty" json:"token,omitempty"`
	// HashKeyFile is the path to the HMAC key that hashes every identifier (accountant/events
	// NewHasher needs at least 32 bytes). Empty means no key, so no events are exported.
	HashKeyFile string `yaml:"hash_key_file,omitempty" json:"hash_key_file,omitempty"`
	// HashKeyID names the key the hashes were made with (accountant/events §6.1 hash_key_id). It
	// must match ^[a-z0-9][a-z0-9_.-]{0,31}$; accountant/events NewHasher checks it again.
	HashKeyID string `yaml:"hash_key_id,omitempty" json:"hash_key_id,omitempty"`
	// PrefixAtMessages is nil for the default, true, which turns on accountant/events'
	// WithPrefixAtMessages option (accountant#243): one keyed hash plus a cumulative byte count
	// per message position, on the forwarded body only (body.out, never body.in or a denied
	// response). This is ON by default in Cortex, unlike the option's own default and unlike
	// context-guru's own events.prefix_at_messages (off by default there,
	// rossoctl/context-guru#1842) -- a deliberate product decision for Cortex, not a copy of
	// context-guru's choice. Set it to false to turn it off; EVENTS_PREFIX_AT_MESSAGES overrides.
	PrefixAtMessages *bool `yaml:"prefix_at_messages,omitempty" json:"prefix_at_messages,omitempty"`
}

// Resolve returns the block with the environment applied: EVENTS (a boolean), EVENTS_URL,
// EVENTS_TOKEN, EVENTS_HASH_KEY_FILE, EVENTS_HASH_KEY_ID and EVENTS_PREFIX_AT_MESSAGES override
// the file. Safe on a nil receiver; the receiver is not changed.
//
// An EVENTS that is not a boolean turns the export off, so a typo never sends anything (the same
// rule as METRICS_PUSH).
func (e *EventsConfig) Resolve(env func(string) string) EventsConfig {
	var out EventsConfig
	if e != nil {
		out = *e
		if e.Enabled != nil {
			v := *e.Enabled
			out.Enabled = &v
		}
		if e.PrefixAtMessages != nil {
			v := *e.PrefixAtMessages
			out.PrefixAtMessages = &v
		}
	}
	if env == nil {
		env = func(string) string { return "" }
	}
	if v := strings.TrimSpace(env("EVENTS")); v != "" {
		on, err := strconv.ParseBool(v)
		if err != nil {
			on = false
		}
		out.Enabled = &on
	}
	if v := strings.TrimSpace(env("EVENTS_URL")); v != "" {
		out.URL = v
	}
	if v := env("EVENTS_TOKEN"); v != "" {
		out.Token = v
	}
	if v := strings.TrimSpace(env("EVENTS_HASH_KEY_FILE")); v != "" {
		out.HashKeyFile = v
	}
	if v := strings.TrimSpace(env("EVENTS_HASH_KEY_ID")); v != "" {
		out.HashKeyID = v
	}
	if v := strings.TrimSpace(env("EVENTS_PREFIX_AT_MESSAGES")); v != "" {
		on, err := strconv.ParseBool(v)
		if err != nil {
			on = false
		}
		out.PrefixAtMessages = &on
	}
	return out
}

// IsPrefixAtMessagesOn is PrefixAtMessages with its default, true: an absent key, or an absent
// EVENTS_PREFIX_AT_MESSAGES override, leaves body.out.prefix_at_messages on; an explicit false (in
// the file or the environment) turns it off.
func (e EventsConfig) IsPrefixAtMessagesOn() bool {
	return e.PrefixAtMessages == nil || *e.PrefixAtMessages
}

// IsEnabled is Enabled with its default, true.
func (e EventsConfig) IsEnabled() bool { return e.Enabled == nil || *e.Enabled }

// On reports whether anything is exported: enabled, and a URL to export to.
func (e EventsConfig) On() bool { return e.IsEnabled() && e.URL != "" }

// Validate refuses a URL that is not https, other than http to a loopback address, a URL with
// user info or a query string (neither is sent: the credential belongs in Token), and a
// hash_key_id that is not empty and not of the form ^[a-z0-9][a-z0-9_.-]{0,31}$. An empty URL is
// valid: nothing is exported. The error never quotes the token, and quotes the URL only as SafeURL
// gives it.
//
// WHERE A BAD BLOCK IS CAUGHT: the block as written in the YAML is checked by config.Validate, so a
// bad one fails config.Load like any other block. The EVENTS_* environment is applied at runtime
// (Resolve) and checked again by the exporter's Start; a bad value only WARNs and turns the export
// off, and the proxy runs (events export fails open). The hash key file's contents are not read
// here — Start reads the file and fails open on a short or missing key.
func (e EventsConfig) Validate() error {
	if e.HashKeyID != "" && !validEventsHashKeyID(e.HashKeyID) {
		return fmt.Errorf("events.hash_key_id: %q is not of the form [a-z0-9][a-z0-9_.-]{0,31}", e.HashKeyID)
	}
	if e.URL == "" {
		return nil
	}
	u, err := url.Parse(e.URL)
	if err != nil || u.Host == "" {
		return fmt.Errorf("events.url: %q is not an absolute URL", SafeURL(e.URL))
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery {
		return fmt.Errorf("events.url: %q carries user info or a query string, which are not sent; "+
			"put the collector's credential in events.token (EVENTS_TOKEN)", SafeURL(e.URL))
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if isLoopbackHost(u.Hostname()) {
			return nil
		}
		return fmt.Errorf("events.url: %q is http to a non-loopback host; use https", SafeURL(e.URL))
	}
	return fmt.Errorf("events.url: scheme %q is not https", u.Scheme)
}

// validEventsHashKeyID is the same format accountant/events NewHasher enforces for hash_key_id
// (events §6.1): a lower-case start, then up to 31 of [a-z0-9_.-]. Checked here too, so a bad id in
// the YAML fails config.Load with a clear message, rather than only at export start.
func validEventsHashKeyID(s string) bool {
	if s == "" || len(s) > 32 {
		return false
	}
	for i, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		case i > 0 && (r == '_' || r == '.' || r == '-'):
		default:
			return false
		}
	}
	return true
}
