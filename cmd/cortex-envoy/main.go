// Package main is the envoy-sidecar authbridge binary: an ext_proc
// gRPC server intended to run alongside Envoy in a sidecar (or as a
// shared service hooked into Envoy's external_processor filter).
//
// It links only the plugins its build tags name — nothing is compiled in
// by default. Every plugin has its own core/plugins/all/plugins_<name>.go
// file gated by `//go:build include_plugin_<name>`, and this binary's set is the
// `envoy` profile in scripts/profile-tags. main.go imports no
// plugin package directly.
//
// Mode is hardcoded to envoy-sidecar; YAML configs that specify a
// different mode are rejected at boot. For proxy-sidecar mode (HTTP
// forward/reverse proxies, no Envoy), use cmd/cortex.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
	"time"

	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"

	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/accounting/push"
	"github.com/rossoctl/cortex/core/auth"
	"github.com/rossoctl/cortex/core/bootstrap"
	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/cost/pricing"
	"github.com/rossoctl/cortex/core/memstore"
	"github.com/rossoctl/cortex/core/observe"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/plugins"
	"github.com/rossoctl/cortex/core/reloader"
	"github.com/rossoctl/cortex/core/session"
	"github.com/rossoctl/cortex/core/sessionapi"
	"github.com/rossoctl/cortex/core/spiffe"

	// Only the ext_proc listener is compiled in (no HTTP proxies).
	"github.com/rossoctl/cortex/core/listener/extproc"
	"github.com/rossoctl/cortex/core/listener/skiphost"

	// Plugins: one tag-gated file per plugin, shared with cmd/cortex.
	_ "github.com/rossoctl/cortex/core/plugins/all"
)

// warnCostLedgerInert says out loud that a cost_ledger block in this binary's config
// does nothing. Safe to call unconditionally; silent when the block is absent.
//
// INERT BY DESIGN, not an oversight, and that is why this is a log line rather than
// wiring or a refusal:
//
//   - Wiring it would be wrong here. cortex-envoy is an ext_proc sidecar, which
//     is a Kubernetes shape, and the ledger is deliberately OFF in Kubernetes (see
//     CostLedgerConfig): a pod's filesystem is ephemeral, one replica's day files are
//     invisible to the next, and the right sink for fleet-wide spend is a central
//     collector rather than N per-pod files nobody collects. Wiring it would
//     manufacture exactly the arrangement the proxy's own comment argues against.
//
//   - Refusing it at load would be wrong too. config.Validate is shared by every
//     binary, and the gap is per-BINARY rather than per-mode, so a mode-keyed
//     refusal would turn a stray inherited key into a crash-loop over an
//     observability nicety. main.go already makes that trade the other way for a
//     ledger it cannot open.
//
// What is NOT defensible is what it did before: load the key, validate it, and
// discard it without a word. The line names the key, says it is inert, and points at
// the binary that does honour it.
func warnCostLedgerInert(cfg *config.Config, logger *slog.Logger) {
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.CostLedger == nil {
		return
	}
	logger.Warn("cost_ledger is configured but INERT in cortex-envoy — no cost history will be written",
		"reason", "this binary wires no cost ledger and no usage aggregator; the ext_proc sidecar is a Kubernetes shape, where per-pod day files are the wrong sink for spend (use a central collector)",
		"effect", "the whole cost_ledger block is ignored, including dir and retention_days",
		"fix", "remove the cost_ledger block here; for durable local cost history run cortex --local, which does honour it")
}

// setExtProcBodyMode passes listener.ext_proc_body_mode and ext_proc_max_body_bytes to srv,
// and logs the effective cap when full_duplex is on.
func setExtProcBodyMode(srv *extproc.Server, cfg *config.Config, logger *slog.Logger) {
	srv.FullDuplex = cfg.Listener.ExtProcBodyMode == config.ExtProcBodyModeFullDuplex
	srv.MaxBodyBytes = cfg.Listener.ExtProcMaxBodyBytes
	if srv.FullDuplex {
		logger.Info("ext_proc: full_duplex body mode", "max_body_bytes", srv.BodyLimit())
	}
}

// version is the cortex-envoy build version, sent as the metrics push's service.version.
// Set at build time with -ldflags "-X main.version=<tag>": cmd/cortex-envoy/Dockerfile does it
// from the VERSION build-arg, which .github/workflows/build.yaml sets to the image tag. "dev" in a
// plain go build.
var version = "dev"

func main() {
	configPath := flag.String("config", "", "path to config YAML file")
	flag.Parse()

	bootstrap.InitLogging("cortex-envoy")
	bootstrap.StartSignalToggle()

	if *configPath == "" {
		log.Fatal("--config is required and must point to a YAML file")
	}

	// Build the SPIFFE Provider when the spiffe block is configured.
	// envoy-sidecar mode terminates mTLS in Envoy itself (via the
	// file-based DownstreamTlsContext / UpstreamTlsContext referencing
	// /opt/svid*.pem in the rendered envoy-config) — this binary
	// doesn't see the TLS bytes directly, so X509Source() isn't read
	// here. The Provider is still needed because token-exchange's
	// spiffe identity path consumes a JWTSource via DI, and the file
	// mirror is what keeps /opt/svid.pem, /opt/svid_key.pem,
	// /opt/svid_bundle.pem, and /opt/jwt_svid.token fresh on disk for
	// Envoy and other consumers.
	//
	// We need cfg first to read the spiffe block, so do a one-shot
	// Load before buildPipelines runs (buildPipelines re-Loads
	// internally for hot-reload). The Provider is captured by
	// buildPipelines via closure so reload-time pipeline rebuilds
	// inject the same Provider into freshly constructed plugin
	// instances.
	bootCfg, err := config.Load(*configPath)
	if err != nil {
		log.Fatalf("failed to load config %q: %v", *configPath, err)
	}
	slog.Debug("config loaded", "configPath", *configPath)

	var provider *spiffe.Provider
	if bootCfg.SPIFFE != nil {
		mirrorFiles := true
		if bootCfg.SPIFFE.MirrorFiles != nil {
			mirrorFiles = *bootCfg.SPIFFE.MirrorFiles
		}
		slog.Debug("About to create SPIFFE Provider", "bootCfg.SPIFFE.Socket", bootCfg.SPIFFE.Socket)
		provider, err = spiffe.NewProvider(context.Background(), spiffe.ProviderConfig{
			SocketPath:  bootCfg.SPIFFE.Socket,
			MirrorFiles: mirrorFiles,
			MirrorDir:   bootCfg.SPIFFE.MirrorDir,
		})
		if err != nil {
			log.Fatalf("spiffe provider: %v", err)
		}
		defer provider.Close()
		slog.Debug("SPIFFE provider created", "bootCfg.SPIFFE.Socket", bootCfg.SPIFFE.Socket)
	} else {
		slog.Debug("Config does not use SPIFFE")
	}

	// Built once, outside buildPipelines, because the reloader re-invokes that
	// closure while anything sharing these rates outlives the rebuild. Without this
	// the binary injected no resolver at all: tool-prune is linked here by default
	// and used to ship its own rate table, so `$ saved` worked unconfigured — and
	// config.Validate builds the pricing table and discards it, so an operator's
	// `pricing:` block validated cleanly and was then never applied.
	//
	// Starts EMPTY. The initial build below loads the config and applyPricing
	// puts its table in before anything reads this, so building one here too was
	// duplicate work — and in this binary it ran before the mode check and
	// Validate, so a wrong-mode config reported a pricing error instead of the
	// clearer mode error.
	pricingRegistry := pricing.NewRegistry(nil)

	// The table a build prepared but the reloader has not accepted yet.
	// See applyPricing below.
	var pendingPricing *pricing.Table

	// The process's accountant host, nil when accounting is off: one per process, made by the
	// first build and handed to every later one, as in cmd/cortex. No snapshot: this binary is a
	// Kubernetes shape, where a pod restart starts fresh (design §5.4). It wires no cost
	// Recorder either (see warnCostLedgerInert), so none is added.
	var acctHost *accounting.Host
	acctDecided := false
	// stopMetricsPush flushes and stops the metrics push started with the host. The machine id
	// is per process here: a pod keeps no ~/.cortex.
	stopMetricsPush := func(context.Context) error { return nil }

	buildPipelines := func() (*pipeline.Pipeline, *pipeline.Pipeline, *config.Config, error) {
		c, err := config.Load(*configPath)
		if err != nil {
			return nil, nil, nil, err
		}
		if c.Mode != "" && c.Mode != config.ModeEnvoySidecar {
			return nil, nil, nil, fmt.Errorf(
				"cortex-envoy supports only mode=%q (got %q); use cmd/authbridge for other modes",
				config.ModeEnvoySidecar, c.Mode)
		}
		c.Mode = config.ModeEnvoySidecar
		config.ApplyPreset(c)
		if err := config.Validate(c); err != nil {
			return nil, nil, nil, err
		}
		config.WarnEmptyPipelines(c, slog.Default())
		// Rates are prepared with the rest of the config and applied only once
		// the reloader accepts it (see pendingPricing / applyPricing below).
		tab, err := pricing.Build(c.Pricing)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("pricing: %w", err)
		}

		// ext_proc answers Envoy with header and body mutations only, so it honors no
		// redirect on either chain; a WritesDestination plugin fails the build here
		// instead of recording redirects that never happen. Plugins only store the
		// resolver during Configure and never resolve through it, so building against
		// the still-live previous table is safe.
		if !acctDecided {
			acctDecided = true
			if c.AccountingOn() {
				var sink *accounting.Sink
				mp, stop, perr := push.Start(c.MetricsPush.Resolve(os.Getenv), version, "")
				// config.Load already refused a bad YAML block; a refusal here comes from the
				// METRICS_PUSH_* environment, which only WARNs and turns the push off.
				if perr != nil {
					slog.Warn("metrics push off — the metrics_push block was refused", "error", perr)
				} else {
					sink, stopMetricsPush = accounting.NewSink(mp, pricingRegistry), stop
				}
				acctHost = accounting.New(accounting.OptionsFrom(c, pricingRegistry, sink))
				slog.Info("accounting enabled — context savings are computed by the accountant")
			}
		}
		deps := plugins.Deps{SPIFFE: provider, Pricing: pricingRegistry, Listener: extproc.Support()}
		in, err := plugins.BuildWithDeps(c.Pipeline.Inbound.Plugins, deps)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("inbound: %w", err)
		}
		// The accountant on the outbound chain only: inference requests leave through it.
		outDeps := deps
		// Only while this config resolves accounting on: a reload may turn it off, and the host
		// then stays idle until a later reload turns it back on (reloader.validateAccounting).
		if c.AccountingOn() {
			outDeps.Accounting = acctHost
		}
		out, err := plugins.BuildWithDeps(c.Pipeline.Outbound.Plugins, outDeps)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("outbound: %w", err)
		}
		// PREPARED, NOT APPLIED — the same fix cmd/cortex got: build runs before
		// the reloader's unreloadable-field check, so a save touching pricing.*
		// together with a refused field was rejected with pipelines untouched
		// while live traffic was already priced from the rejected file.
		// applyPricing below runs from the reloader's commit hook, and from the
		// initial build, so the table only ever takes effect on an accepted config.
		pendingPricing = tab
		return in, out, c, nil
	}

	// applyPricing puts a prepared table into effect. Called on the reload
	// goroutine, which is serialised, so the single pending slot needs no lock.
	applyPricing := func(c *config.Config) {
		if pendingPricing != nil && c != nil {
			pricingRegistry.Swap(pendingPricing)
		}
		pendingPricing = nil
		if c != nil {
			c.Pricing.WarnIfUnpinned(slog.Default())
		}
	}

	inboundPipeline, outboundPipeline, cfg, err := buildPipelines()
	if err != nil {
		log.Fatalf("initial pipeline build: %v", err)
	}
	// The startup build has no reload to accept it, so it applies its own
	// table. Without this the process would run with an empty registry
	// until the first successful reload.
	applyPricing(cfg)

	initCtx, initCancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer initCancel()
	if err := inboundPipeline.Start(initCtx); err != nil {
		log.Fatalf("inbound pipeline Start: %v", err)
	}
	if err := outboundPipeline.Start(initCtx); err != nil {
		log.Fatalf("outbound pipeline Start: %v", err)
	}

	inboundH := pipeline.NewHolder(inboundPipeline)
	outboundH := pipeline.NewHolder(outboundPipeline)

	// The Go runtime's soft memory limit, applied once at boot — memory.* is
	// refused on reload, so this is the only place it can take effect. No
	// local-install default here: envoy-sidecar is a pod, never a laptop
	// service, so only an explicit limit_mb applies. See MemoryConfig.
	if limit := cfg.MemoryLimitBytes(false); limit > 0 {
		debug.SetMemoryLimit(limit)
		slog.Info("cortex-envoy: soft memory limit set",
			"limitMB", limit>>20,
			"note", "soft — the GC works harder near it; a live heap over it still grows")
	}

	ctx, cancelCtx := context.WithCancel(context.Background())
	defer cancelCtx()
	rld := reloader.New(*configPath, inboundH, outboundH, buildPipelines, cfg,
		reloader.WithOnCommit(applyPricing))
	if err := rld.Start(ctx); err != nil {
		log.Fatalf("reloader: %v", err)
	}

	var sessions *session.Store
	if cfg.Session.SessionEnabled() {
		// Store parameters come from config.SessionConfig.Limits, which is where the
		// defaults and the reasoning behind them live — one home for what used to be
		// this same block in three main packages.
		lim, err := cfg.Session.Limits()
		if err != nil {
			slog.Warn("invalid session.ttl, using default", "value", cfg.Session.TTL, "error", err)
		}
		sessions = session.New(lim.TTL, lim.MaxEvents, lim.MaxSessions)
		slog.Info("session tracking enabled", lim.LogAttrs()...)
	} else {
		slog.Info("session tracking disabled")
	}
	arch := openEnvoyArchive(cfg, sessions)
	// This binary builds a session store and stops there — no usage aggregator, no
	// cost ledger — so a cost_ledger block in its config is loaded, validated, and
	// thrown away. That is a deliberate absence (see the helper), but silence about
	// it is not.
	warnCostLedgerInert(cfg, slog.Default())

	store := memstore.New()
	defer store.Close() // stop the TTL janitor on normal main return

	// SkipHosts: outbound destinations that bypass the pipeline AND
	// session recording entirely. See ListenerConfig.SkipHosts for the
	// motivating case (chatty observability sidecars evicting the
	// inbound A2A user intent from the session FIFO).
	skipHosts, err := skiphost.New(cfg.Listener.SkipHosts)
	if err != nil {
		log.Fatalf("listener.skip_hosts: %v", err)
	}

	// Before any server starts, so a process that serves takes SIGTERM through the
	// shutdown below, which stops the plugins and closes the session store.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)

	var grpcServers []*grpc.Server
	extProcSrv := &extproc.Server{
		InboundPipeline:  inboundH,
		OutboundPipeline: outboundH,
		Sessions:         sessions,
		Shared:           store,
		SkipHosts:        skipHosts,
		// The raw field, not SessionIDHeaders(): nil keeps the active-session filing.
		SessionIDHeaders:     cfg.Session.IDHeaders,
		IdentityHeader:       cfg.Listener.ExtProcIdentityHeader,
		OutboundOnly:         cfg.Listener.ExtProcOutboundOnly,
		RecordAll:            cfg.Listener.ExtProcRecordAll,
		StampMaxNewPerMinute: cfg.Session.StampNewPerMinute(),
	}
	setExtProcBodyMode(extProcSrv, cfg, slog.Default())
	grpcServers = append(grpcServers, startGRPCExtProc(extProcSrv, cfg.Listener.ExtProcAddr))

	statsProvider := func() *auth.Stats {
		sources := plugins.CollectStats(inboundH.Load())
		sources = append(sources, plugins.CollectStats(outboundH.Load())...)
		return auth.MergeStats(sources...)
	}
	statSrv, statErr := bootstrap.StartStatServer(cfg, rld.ConfigProvider(), statsProvider, rld.Handler(), pricingRegistry.Handler(), cfg.Stats.StatsAddress,
		observe.WithExtraStats("ext_proc", extProcSrv.StampStats))
	if statErr != nil {
		log.Fatalf("stat server listen: %v", statErr)
	}

	// Warm the plugin catalog at boot so any factory that violates the
	// constructor contract surfaces here rather than on the first
	// /v1/plugins request.
	plugins.WarmCatalog()

	var sessionAPISrv *sessionapi.Server
	if cfg.Listener.SessionAPIAddr != "" && sessions != nil {
		apiOpts := []sessionapi.Option{
			sessionapi.WithPipelines(inboundH, outboundH),
			sessionapi.WithCatalog(sessionapi.PluginsCatalog),
		}
		if arch != nil {
			apiOpts = append(apiOpts, sessionapi.WithArchive(arch))
		}
		sessionAPISrv = sessionapi.New(cfg.Listener.SessionAPIAddr, sessions, apiOpts...)
		go func() {
			slog.Warn("session API listening — UNAUTHENTICATED; contains raw user content; never expose via ingress",
				"addr", cfg.Listener.SessionAPIAddr)
			if err := sessionAPISrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				log.Fatalf("session API: %v", err)
			}
		}()
	}

	slog.Info("cortex-envoy starting", "mode", cfg.Mode, "logLevel", bootstrap.LogLevel().String())

	healthSrv, healthErr := bootstrap.StartHealthServer(inboundH, outboundH, cfg.Listener.HealthAddr)
	if healthErr != nil {
		log.Fatalf("health server listen: %v", healthErr)
	}

	sig := <-sigCh
	slog.Info("shutting down", "signal", sig)

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer shutdownCancel()

	for _, srv := range grpcServers {
		go func(s *grpc.Server) {
			<-shutdownCtx.Done()
			s.Stop()
		}(srv)
		srv.GracefulStop()
	}
	statSrv.Shutdown(shutdownCtx)
	healthSrv.Shutdown(shutdownCtx)
	if sessionAPISrv != nil {
		sessionAPISrv.Shutdown(shutdownCtx)
	}

	rld.Close(shutdownCtx)
	_ = acctHost.Close() // no snapshot here, so nothing to report

	if sessions != nil {
		sessions.Close()
	}
	// After the store, so the archive writes every event the store handed it.
	if arch != nil {
		if err := arch.Close(); err != nil {
			slog.Warn("session archive: final flush failed", "error", err)
		}
	}

	// The metrics push last, once the accountant has stopped observing: this flush carries
	// every counter, and a collector that does not answer delays nothing above.
	metricsCtx, metricsCancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := stopMetricsPush(metricsCtx); err != nil {
		slog.Warn("metrics push: the final push failed", "error", err)
	}
	metricsCancel()
}

// newExtProcServer builds the ext_proc gRPC server: the ONLY grpc.NewServer
// call in this binary, and therefore the only place its ServerOptions are
// chosen. It is passed none, so grpc-go's 4 MiB default MaxRecvMsgSize is the
// real ceiling on every ProcessingRequest Envoy sends — the third limit a large
// body meets in envoy-sidecar mode, behind Envoy's
// per_connection_buffer_limit_bytes and ahead of the listener's own 1 MiB cap.
// core/listener/parity/grpclimit_test.go documents the three together.
//
// Split out of startGRPCExtProc so that fact is reachable from a test without a
// listening socket: options cannot be added to a grpc.Server after
// construction, so pinning this function pins the binary's receive limit.
// TestStartGRPCExtProcKeepsDefaultRecvLimit does exactly that.
func newExtProcServer(es *extproc.Server) *grpc.Server {
	srv := grpc.NewServer()
	extprocv3.RegisterExternalProcessorServer(srv, es)
	registerHealth(srv)
	reflection.Register(srv)
	return srv
}

func startGRPCExtProc(es *extproc.Server, addr string) *grpc.Server {
	srv := newExtProcServer(es)

	go func() {
		lis, err := net.Listen("tcp", addr)
		if err != nil {
			log.Fatalf("ext_proc listen %s: %v", addr, err)
		}
		slog.Info("ext_proc gRPC listening", "addr", addr)
		if err := srv.Serve(lis); err != nil {
			log.Fatalf("ext_proc serve: %v", err)
		}
	}()
	return srv
}

func registerHealth(srv *grpc.Server) {
	healthSrv := health.NewServer()
	healthpb.RegisterHealthServer(srv, healthSrv)
	healthSrv.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
}
