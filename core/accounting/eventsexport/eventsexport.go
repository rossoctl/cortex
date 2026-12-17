// Package eventsexport exports Cortex's accountant structural events (one OTel log record for each
// request and each keep-alive ping, accountant#85) to a collector over OTLP/HTTP. It owns what the
// accountant/events module leaves to the host: the OTel logs SDK, the exporter, the URL, the token
// and the HMAC key. The events module only builds records and calls log.Logger.Emit.
//
// It is the logs sibling of core/accounting/push (which pushes the llm.savings.* metrics). It uses
// the same persisted machine id as the metrics push for service.instance.id, so one process is one
// service.instance.id across both signals.
//
// This is Sub-plan A of the events integration (docs/accountant/events-integration-plan.md): the
// scaffold only. It builds the LoggerProvider, the exporter and the events.Emitter, and wires the
// shutdown. It does not yet emit any real request or ping event; later sub-plans call the Emitter.
package eventsexport

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/cortex/core/accounting/push"
	"github.com/rossoctl/cortex/core/config"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/resource"
)

// ProducerKind is the events producer's service.name: this host's name.
const ProducerKind = push.ServiceName

// loggerName is the OTel logger name the Emitter emits through (accountant/events §9).
const loggerName = "github.com/rossoctl/accountant/events"

// exportTimeout bounds one export. A collector that does not answer costs one export, never more:
// retries are off.
const exportTimeout = 10 * time.Second

// Start builds the LoggerProvider that exports to cfg.URL + "/v1/logs", constructs the
// events.Emitter that emits through it, and returns the Emitter with the function that flushes and
// stops the export. The Emitter is not called here; later sub-plans emit real events through it.
//
// cfg is the resolved block (config.EventsConfig.Resolve). With no URL, or disabled, it logs one
// INFO line and returns a nil Emitter: nothing is exported. It FAILS OPEN on every other problem
// (a bad URL, a missing or short hash key, a version the events schema refuses): it returns an
// error, which the caller turns into a WARN and no export, and the proxy runs. The token is never
// logged.
//
// machineIDPath is where the machine id is kept (push.MachineID); empty gives a per-process id. It
// is the SAME path the metrics push uses, so both signals share one service.instance.id.
func Start(cfg config.EventsConfig, version, machineIDPath string) (*events.Emitter, func(context.Context) error, error) {
	noop := func(context.Context) error { return nil }
	if !cfg.IsEnabled() {
		slog.Info("events export off — events.enabled is false; no events leave this process")
		return nil, noop, nil
	}
	if cfg.URL == "" {
		slog.Info("events export off — no events.url (EVENTS_URL) is set; no events leave this process")
		return nil, noop, nil
	}
	// The env-resolved block, checked again: config.Validate saw only the YAML. A refusal here is
	// the caller's WARN, and the proxy runs without the export.
	if err := cfg.Validate(); err != nil {
		return nil, noop, err
	}
	key, err := loadHashKey(cfg.HashKeyFile)
	if err != nil {
		return nil, noop, err
	}
	hasher, err := events.NewHasher(key, cfg.HashKeyID)
	if err != nil {
		// The error can quote the key id but never the key bytes.
		return nil, noop, fmt.Errorf("events export: %w", err)
	}
	producer, err := events.NewProducer(push.MachineID(machineIDPath), ProducerKind, normalizeVersion(version))
	if err != nil {
		return nil, noop, fmt.Errorf("events export: %w", err)
	}
	exp, err := newExporter(cfg)
	if err != nil {
		return nil, noop, err
	}
	res := resource.NewSchemaless(events.ResourceAttributes(producer)...)
	lp := sdklog.NewLoggerProvider(
		sdklog.WithResource(res),
		sdklog.WithProcessor(sdklog.NewBatchProcessor(exp)),
	)
	emitter, err := events.New(lp.Logger(loggerName), hasher, producer)
	if err != nil {
		_ = lp.Shutdown(context.Background())
		return nil, noop, fmt.Errorf("events export: %w", err)
	}
	slog.Info("events export on", "url", config.SafeURL(cfg.URL), "hash_key_id", cfg.HashKeyID, "token", cfg.Token != "")
	shutdown := func(ctx context.Context) error {
		// Close emits the final accountant.stats snapshot through lp, so it runs before Shutdown.
		emitter.Close()
		return lp.Shutdown(ctx)
	}
	return emitter, shutdown, nil
}

// producerVersionPattern is accountant/events' own producerVersionPattern (events/producer.go),
// restated here so normalizeVersion can tell a real semver string from a build that is not one,
// without exporting the pattern from accountant for one regexp.
var producerVersionPattern = regexp.MustCompile(`^\d+\.\d+\.\d+([-.][0-9A-Za-z.]{1,16})?$`)

// normalizeVersion maps v -- cmd/cortex's main.version -- to a string events.NewProducer accepts
// (the client.version format, docs/events/events.md §6.3): three dot-separated numbers, with an
// optional one-part suffix of up to 16 [0-9A-Za-z.] characters.
//
// main.version is never that shape on its own. A release tag is "v0.11.0" or "v0.12.0-rc.1" (the
// leading "v" refused); a rolling build is "main-<sha7>"; the default build is "dev". Without this,
// Start's call to NewProducer fails in EVERY build cortex ships (clawgenti on #2526), and the
// export never starts.
//
// A release tag keeps its real version, with only the "v" stripped, so a release's events carry
// its actual semver. Anything else -- a rolling build, "dev", a version flag nobody expects to be
// semver -- becomes a synthetic "0.0.0-<sanitized>": invalid characters (most importantly "-",
// which the suffix's character class excludes) become ".", and the result is capped at 16 runes, so
// a build string still reaches the schema instead of failing it.
func normalizeVersion(v string) string {
	v = strings.TrimPrefix(v, "v")
	if producerVersionPattern.MatchString(v) {
		return v
	}
	suffix := sanitizeVersionSuffix(v)
	if suffix == "" {
		return "0.0.0"
	}
	return "0.0.0-" + suffix
}

// sanitizeVersionSuffix is v with every character outside [0-9A-Za-z.] replaced by ".", capped at
// 16 runes (producerVersionPattern's suffix limit), with leading and trailing "." trimmed.
func sanitizeVersionSuffix(v string) string {
	var b strings.Builder
	for _, r := range v {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '.':
			b.WriteRune(r)
		default:
			b.WriteRune('.')
		}
	}
	s := strings.Trim(b.String(), ".")
	if len(s) > 16 {
		s = strings.Trim(s[:16], ".")
	}
	return s
}

// minHashKeyLen is the shortest hash key Start accepts, the same floor accountant/events NewHasher
// enforces. Checked here too, so a short key gives a clear "events export" error.
const minHashKeyLen = 32

// loadHashKey reads the HMAC key from path and trims one trailing newline, so a key written with a
// text editor works. An empty path, a missing file, or a key shorter than minHashKeyLen is an
// error, so the export fails open rather than hashing with a weak or empty key.
func loadHashKey(path string) ([]byte, error) {
	if path == "" {
		return nil, errors.New("events export: no events.hash_key_file (EVENTS_HASH_KEY_FILE) is set; a hash key is required")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		// The error names the path, which is not a secret; the key bytes are never quoted.
		return nil, fmt.Errorf("events export: the hash key file could not be read: %w", err)
	}
	b = []byte(strings.TrimRight(string(b), "\r\n"))
	if len(b) < minHashKeyLen {
		return nil, fmt.Errorf("events export: the hash key is %d bytes; at least %d are required", len(b), minHashKeyLen)
	}
	return b, nil
}

// newExporter is the OTLP/HTTP logs exporter for cfg: no retries, bounded by exportTimeout, with
// the bearer token when there is one. It mirrors core/accounting/push.newExporter.
func newExporter(cfg config.EventsConfig) (sdklog.Exporter, error) {
	opts := []otlploghttp.Option{
		// The safe form: the exporter's own errors quote its endpoint, and a credential in the
		// URL's user info or query must not reach them. The token travels in the header.
		otlploghttp.WithEndpointURL(endpointURL(config.SafeURL(cfg.URL))),
		otlploghttp.WithTimeout(exportTimeout),
		otlploghttp.WithRetry(otlploghttp.RetryConfig{Enabled: false}),
		// Treat any redirect as a failed export rather than following it: Go's net/http keeps the
		// Authorization header on a same-host redirect — including an https-to-http downgrade — so
		// a misbehaving collector could move the export to an arbitrary destination with the token
		// in cleartext. Validate() only checks the CONFIGURED URL; this covers the EFFECTIVE one.
		otlploghttp.WithHTTPClient(&http.Client{
			Timeout: exportTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}),
	}
	// Always pass an explicit header map, even an empty one: with no WithHeaders option,
	// otlploghttp sends OTEL_EXPORTER_OTLP_HEADERS / OTEL_EXPORTER_OTLP_LOGS_HEADERS, which are
	// often set for another OTLP backend, so that backend's key would reach this collector. An
	// empty Token must send no Authorization header.
	headers := map[string]string{}
	if cfg.Token != "" {
		headers["Authorization"] = "Bearer " + cfg.Token
	}
	opts = append(opts, otlploghttp.WithHeaders(headers))
	exp, err := otlploghttp.New(context.Background(), opts...)
	if err != nil {
		// The exporter's error can quote its options; say only what failed.
		return nil, errors.New("events export: the OTLP logs exporter could not be built")
	}
	return exp, nil
}

// endpointURL is the OTLP logs path under base: base + "/v1/logs", unless base already ends with
// it.
func endpointURL(base string) string {
	base = strings.TrimRight(base, "/")
	if strings.HasSuffix(base, "/v1/logs") {
		return base
	}
	return base + "/v1/logs"
}
