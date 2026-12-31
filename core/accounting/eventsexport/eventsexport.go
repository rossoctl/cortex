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
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/cortex/core/accounting/push"
	"github.com/rossoctl/cortex/core/config"
	"go.opentelemetry.io/otel"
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

// exportErrorWarnEvery bounds how often Start's global OTel error handler logs a WARN, the same
// rate core/accounting/push's exporter uses for its own export-failure WARN (push.go, warnEvery):
// at most once a minute, so a long collector outage costs one WARN line a minute, not one a batch.
// stats.export_errors (accountant/events) keeps counting every error regardless of this limit.
const exportErrorWarnEvery = time.Minute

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
//
// names is the host's full allowlist (events.WithNames, docs/events/events.md §8): every operator,
// component, plugin, builtin tool and preset name the caller may send in clear. The caller (cmd/cortex)
// assembles it across the packages that can each see their own part (core/accounting.EventNames,
// core/plugins/all.ContextGuruEventNames, core/sessionexport.AllBuiltinToolNames): this package sits
// too low to see any of them itself, and a names with no Operators/Components/etc. (the zero value)
// makes every one of those fields "other" on every event (E1) -- which is what happened before this
// parameter existed.
//
// extraOpts are appended after this package's own EmitterOptions, same reason as names: a context-guru-
// sourced declaration such as cgevents.ThreadKindExtra() (context-guru#1916) needs
// github.com/rossoctl/context-guru itself, which this package may not import (its own doc comment).
// The caller passes core/plugins/all.ContextGuruEventOptions(), empty without include_plugin_contextguru.
func Start(cfg config.EventsConfig, version, machineIDPath string, names events.Names, extraOpts ...events.Option) (*events.Emitter, func(context.Context) error, error) {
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
	key, err := ensureHashKey(cfg.HashKeyFile)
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
	if v := contextGuruVersion(); v != "" {
		producer.EngineVersion = normalizeVersion(v)
	}
	exp, err := newExporter(cfg)
	if err != nil {
		return nil, noop, err
	}
	lp := newLoggerProvider(resource.NewSchemaless(events.ResourceAttributes(producer)...), sdklog.NewBatchProcessor(exp))
	opts := append(EmitterOptions(names, cfg.IsPrefixAtMessagesOn()), extraOpts...)
	emitter, err := events.New(lp.Logger(loggerName), hasher, producer, opts...)
	if err != nil {
		_ = lp.Shutdown(context.Background())
		return nil, noop, fmt.Errorf("events export: %w", err)
	}
	// The handler is GLOBAL (otel.SetErrorHandler), so it also counts other OTel SDK errors:
	// logger.Emit processor errors, resource.Merge, an invalid OTEL_* setting, and the metric
	// reader's own collect errors. It does NOT count a metrics push failure: push.exporter.Export
	// (core/accounting/push/push.go) logs that itself and returns nil, so it never reaches
	// otel.Handle. accountant docs/events/events.md §6.11 already says to read stats.export_errors
	// as a signal, not an exact count of this Emitter's own failures, for that reason.
	//
	// Registering a handler here replaces the OTel SDK default (ErrDelegator), which logs each
	// error itself (log.Print, which bootstrap.InitLogging routes to slog at ERROR). Without a WARN
	// of our own, a collector outage would go silent except for the shutdown snapshot -- which
	// exports to the very collector that is failing. So this handler counts AND logs, with the log
	// rate-limited the way core/accounting/push's exporter rate-limits its own WARN (push.go,
	// warnEvery): at most once a minute, so a long outage costs one WARN line a minute, not one a
	// batch. It never calls otel.GetErrorHandler() from inside the new handler: OTel's default
	// delegator forwards to whatever SetErrorHandler installs, so calling that from here would
	// recurse without end.
	exportErrors := emitter.ExportErrorHandler()
	var warnMu sync.Mutex
	var lastWarn time.Time
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		exportErrors.Handle(err)
		warnMu.Lock()
		warn := lastWarn.IsZero() || time.Since(lastWarn) >= exportErrorWarnEvery
		if warn {
			lastWarn = time.Now()
		}
		warnMu.Unlock()
		if warn {
			slog.Warn("events export: an OTel error was reported (counted in stats.export_errors; logged at most once a minute)",
				"error", err)
		}
	}))
	slog.Info("events export on", "url", config.SafeURL(cfg.URL), "hash_key_id", cfg.HashKeyID, "token", cfg.Token != "")
	shutdown := func(ctx context.Context) error {
		// Close emits the final accountant.stats snapshot through lp, so it runs before Shutdown.
		emitter.Close()
		return lp.Shutdown(ctx)
	}
	return emitter, shutdown, nil
}

// newLoggerProvider has no attribute count limit. The SDK default of 128 silently dropped every
// attribute after the 128th, so cg.ka.* and cg.expand.* never reached the collector
// (context-guru#1783, #1784). The collector's allowlist bounds what is stored.
func newLoggerProvider(res *resource.Resource, proc sdklog.Processor) *sdklog.LoggerProvider {
	return sdklog.NewLoggerProvider(
		sdklog.WithResource(res),
		sdklog.WithProcessor(proc),
		sdklog.WithAttributeCountLimit(-1),
	)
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

// contextGuruEngineModule is the module path Start looks up in its own build info for cg.engine.version
// (docs/events/events.md §6.1): the context-guru engine this host's binary was built against.
const contextGuruEngineModule = "github.com/rossoctl/context-guru"

// contextGuruVersion gives the context-guru module's build-time version from this binary's own
// debug.ReadBuildInfo, or "" when that information is unavailable (a build with no module info) or
// the module is not a dependency of THIS BINARY at all -- debug.ReadBuildInfo's Deps lists only the
// modules actually linked in, so a binary that never imports context-guru (this package's own test
// binary, say) always gets "" here, correctly: it has no engine to report a version for. cmd/cortex
// does import it (core/plugins/contextguru, registered behind its own build tag), so a real cortex
// binary finds the real version. normalizeVersion still runs on the result before it reaches
// Producer.EngineVersion: a replace directive or a pseudo-version is not guaranteed to already match
// the client.version format NewProducer/checkProducer enforce.
func contextGuruVersion() string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	for _, dep := range bi.Deps {
		if dep.Path != contextGuruEngineModule {
			continue
		}
		if dep.Replace != nil {
			return dep.Replace.Version
		}
		return dep.Version
	}
	return ""
}

// minHashKeyLen is the shortest hash key Start accepts, the same floor accountant/events NewHasher
// enforces. Checked here too, so a short key gives a clear "events export" error.
const minHashKeyLen = 32

// hashKeyGenLen is how many random bytes ensureHashKey generates for a fresh key: above
// minHashKeyLen with room to spare, so a future rise in that floor does not need a fresh key.
const hashKeyGenLen = 48

// ensureHashKey reads the HMAC key from path, hex-decoded (the format `openssl rand -hex 48 >
// path` produces, and the one a text editor can safely round-trip: hex has no newline or
// whitespace character, so trimming either around it never changes the decoded bytes). An empty
// path is an error: a hash key is required and nothing invents a path. A MISSING file is not an
// error: this is "cortex setup" / a fresh --local config's normal first run, not a
// misconfiguration, so ensureHashKey generates minHashKeyLen-or-more random bytes and persists
// them, hex-encoded, at path (0600, through a synced temp file, mirroring push.writeID) before
// returning them.
//
// A key this process cannot see again on the next restart must never be used even once — every
// identifier it hashes (accountant/events §5) would then be unjoinable across a restart, with
// nothing to say why — so a failure to persist a freshly generated key is returned as an error,
// same as every other failure here: the export fails open (no export), rather than hashing with a
// key that will not be there next time, or one that is weak, empty or merely too short. The same
// reasoning rules out storing the key's raw bytes directly: trimming a text editor's trailing
// newline off raw bytes can silently shorten the key, which changes it on every reload a random
// byte happens to end in \r or \n (about 1 in 128 of them).
func ensureHashKey(path string) ([]byte, error) {
	if path == "" {
		return nil, errors.New("events export: no events.hash_key_file (EVENTS_HASH_KEY_FILE) is set; a hash key is required")
	}
	raw, err := os.ReadFile(path)
	switch {
	case err == nil:
		b, derr := hex.DecodeString(strings.TrimSpace(string(raw)))
		if derr != nil {
			return nil, fmt.Errorf("events export: the hash key file is not valid hex: %w", derr)
		}
		if len(b) < minHashKeyLen {
			return nil, fmt.Errorf("events export: the hash key is %d bytes; at least %d are required", len(b), minHashKeyLen)
		}
		return b, nil
	case errors.Is(err, os.ErrNotExist):
		key := make([]byte, hashKeyGenLen)
		if _, rerr := rand.Read(key); rerr != nil {
			return nil, fmt.Errorf("events export: could not generate a hash key: %w", rerr)
		}
		if werr := writeHashKey(path, key); werr != nil {
			return nil, fmt.Errorf("events export: generated a hash key but could not keep it at %s, so it was not used: %w", path, werr)
		}
		slog.Info("events export: generated a new hash key", "path", path)
		return key, nil
	default:
		// The error names the path, which is not a secret; the key bytes are never quoted.
		return nil, fmt.Errorf("events export: the hash key file could not be read: %w", err)
	}
}

// writeHashKey hex-encodes key and writes it to path through a synced temporary file, so a crash
// never leaves a half-written key or a key no later restart can find. Mirrors push.writeID.
func writeHashKey(path string, key []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".events-hash-key-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.WriteString(hex.EncodeToString(key)); err != nil {
		f.Close()
		return err
	}
	// Synced before the rename, or a power loss can leave the renamed file empty (#1547).
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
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

// EmitterOptions are the options Start gives events.New. names is the host's allowlist
// (events.WithNames). events.WithKeepAliveCalls sends each keep-alive as an accountant.call event
// with call.reason "keepalive", not as the deprecated accountant.ping (accountant
// docs/events/events.md §6.15.3). One run sends each keep-alive under one name only, so a consumer
// reads keep-alives from call events from this version on.
//
// prefixAtMessages turns on events.WithPrefixAtMessages (accountant#243): a {hash, bytes} pair per
// message position of body.out, the forwarded body. It comes from
// config.EventsConfig.IsPrefixAtMessagesOn, which defaults it to true in Cortex -- unlike the
// option's own default, and unlike context-guru's own events.prefix_at_messages, which is off by
// default there (rossoctl/context-guru#1842).
func EmitterOptions(names events.Names, prefixAtMessages bool) []events.Option {
	opts := []events.Option{events.WithNames(names), events.WithKeepAliveCalls()}
	if prefixAtMessages {
		opts = append(opts, events.WithPrefixAtMessages())
	}
	return opts
}
