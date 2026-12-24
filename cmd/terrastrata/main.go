// Command terrastrata is a pull-through cache proxy implementing the Terraform
// provider network mirror protocol.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/pascalinthecloud/terrastrata/internal/cache"
	"github.com/pascalinthecloud/terrastrata/internal/config"
	"github.com/pascalinthecloud/terrastrata/internal/fetch"
	"github.com/pascalinthecloud/terrastrata/internal/httpx"
	"github.com/pascalinthecloud/terrastrata/internal/mirror"
	"github.com/pascalinthecloud/terrastrata/internal/modules"
	"github.com/pascalinthecloud/terrastrata/internal/observ"
	"github.com/pascalinthecloud/terrastrata/internal/prewarm"
)

// Build metadata, injected via -ldflags at build time (see Makefile).
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

// clientStallTimeout is how long a client may accept no data before its
// connection is cut.
const clientStallTimeout = time.Minute

func main() {
	if err := run(); err != nil {
		slog.Error("terrastrata exited", "err", err)
		os.Exit(1)
	}
}

func run() error {
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Printf("terrastrata %s (commit %s, built %s)\n", version, commit, date)
		return nil
	}

	cfg, err := config.FromEnv()
	if err != nil {
		return err
	}

	logger := observ.NewLogger(os.Stdout, cfg.LogLevel)
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	// Give the signals their default effect back once shutdown has begun, so that
	// a second one ends the process right away.
	context.AfterFunc(ctx, stop)

	a, err := newApp(ctx, cfg, logger)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return err
	}
	return a.run(ctx, ln)
}

// app is the wired-up service.
type app struct {
	cfg     config.Config
	log     *slog.Logger
	metrics *observ.Metrics
	cache   *cache.Layered
	evictor *cache.Evictor
	mirror  *mirror.Handler
	srv     *http.Server
}

// newApp builds the service from its configuration. Nothing runs yet.
func newApp(ctx context.Context, cfg config.Config, logger *slog.Logger) (*app, error) {
	metrics := observ.NewMetrics()
	metrics.SetBuildInfo(version, commit)
	metrics.SetCacheBudget(cfg.CacheMaxBytes)
	userAgent := "terrastrata/" + version

	// One upstream client per mirrored registry. They share the cache, which is
	// safe because every cache key is namespaced by hostname.
	upstreams := make(map[string]*mirror.Upstream, len(cfg.Upstreams))
	for _, up := range cfg.Upstreams {
		hostname := strings.ToLower(up.Hostname)
		upstreams[hostname] = mirror.NewUpstream(up.Base, userAgent, cfg.UpstreamTimeout,
			fetch.WithMetrics(hostname, metrics))
	}

	evictor := cache.NewEvictor(cfg.CacheDir, cfg.CacheMaxBytes, metrics, logger)
	blobCache, err := newCache(ctx, cfg, upstreams, evictor, metrics, logger)
	if err != nil {
		return nil, err
	}

	// Stage archives under the cache dir: the container root filesystem is
	// read-only, so this is the writable volume available for verification.
	stagingDir := filepath.Join(cfg.CacheDir, ".staging")
	handler, err := mirror.NewHandler(mirror.Options{
		Cache:      blobCache,
		Upstreams:  upstreams,
		Metrics:    metrics,
		StagingDir: stagingDir,
		IndexTTL:   cfg.IndexTTL,
		Logger:     logger,
	})
	if err != nil {
		return nil, err
	}

	// Optional module registry. Unlike providers there is no mirror protocol
	// for modules, so terrastrata serves the registry protocol directly and
	// clients address it by source = "<this host>/<ns>/<name>/<system>".
	var modHandler *modules.Handler
	if cfg.Modules.Enabled {
		modHandler, err = modules.NewHandler(modules.Options{
			Cache: blobCache,
			Upstream: modules.NewUpstream(cfg.Modules.UpstreamBase, userAgent, cfg.UpstreamTimeout, logger,
				fetch.WithMetrics(hostOf(cfg.Modules.UpstreamBase), metrics)),
			Metrics:     metrics,
			StagingDir:  stagingDir,
			VersionsTTL: cfg.IndexTTL,
			// The archive route cannot carry a bearer header (Terraform sends
			// none on the X-Terraform-Get fetch), so the token is used to sign
			// the archive URLs the download endpoint hands out instead.
			AuthToken: cfg.AuthToken,
			Logger:    logger,
		})
		if err != nil {
			return nil, err
		}
	}

	return &app{
		cfg:     cfg,
		log:     logger,
		metrics: metrics,
		cache:   blobCache,
		evictor: evictor,
		mirror:  handler,
		srv:     buildServer(cfg, handler, modHandler, metrics, logger),
	}, nil
}

// newCache composes the cache layers: local always, S3 as the durable layer when
// configured.
func newCache(ctx context.Context, cfg config.Config, upstreams map[string]*mirror.Upstream, evictor *cache.Evictor, metrics *observ.Metrics, logger *slog.Logger) (*cache.Layered, error) {
	localOpts := []cache.LocalOption{cache.WithWriteObserver(evictor.Grew)}
	// Access tracking costs a syscall per read, and only eviction needs it.
	if cfg.CacheMaxBytes > 0 {
		localOpts = append(localOpts, cache.WithAccessTracking())
	}
	local, err := cache.NewLocal(cfg.CacheDir, localOpts...)
	if err != nil {
		return nil, err
	}
	if !cfg.S3.Enabled() {
		return cache.NewLayered(local, nil, logger, cache.WithMetrics(metrics)), nil
	}

	durable, err := cache.NewS3(ctx, cfg.S3)
	if err != nil {
		return nil, err
	}
	logger.Info("durable S3 cache enabled",
		"bucket", cfg.S3.Bucket, "endpoint", cfg.S3.Endpoint,
		"static_credentials", cfg.S3.AccessKey != "")

	// Verify what comes back from the durable layer. That layer is shared,
	// outlives every replica, and is writable by anything holding the bucket
	// credentials, so it is the one cache input this process did not produce and
	// check itself. The verifier needs to read the archives index back through
	// the whole cache, which is why it closes over layered: the closure only
	// runs during a Get, long after the assignment below.
	var layered *cache.Layered
	verifier := mirror.DurableVerifier(mirror.VerifierOptions{
		Index: cacheReaderFunc(func(ctx context.Context, key string) (io.ReadCloser, bool, error) {
			return layered.Get(ctx, key)
		}),
		Upstreams:    upstreams,
		OnUnverified: metrics.ArchiveUnverified,
		Logger:       logger,
	})
	layered = cache.NewLayered(local, durable, logger,
		cache.WithMetrics(metrics), cache.WithDurableVerifier(verifier))
	return layered, nil
}

// run serves on ln until ctx is cancelled (termination signal), then shuts down.
func (a *app) run(ctx context.Context, ln net.Listener) error {
	// Log every mirrored registry: with several configured, "which hostname maps
	// where" is the first thing to check when a client gets an unexpected 404.
	served := make([]string, 0, len(a.cfg.Upstreams))
	for _, up := range a.cfg.Upstreams {
		served = append(served, up.Hostname+" -> "+redact(up.Base))
	}
	a.log.Info("starting terrastrata",
		"version", version,
		"commit", commit,
		"addr", ln.Addr().String(),
		"upstreams", served,
		"cache_dir", a.cfg.CacheDir,
		"s3", a.cfg.S3.Enabled(),
		"auth", a.cfg.AuthToken != "",
		"index_ttl", a.cfg.IndexTTL,
		"prewarm", len(a.cfg.PrewarmProviders),
		"cache_max_bytes", a.cfg.CacheMaxBytes,
		"modules", a.cfg.Modules.Enabled,
	)

	// Runs without a size budget too: the cache still needs measuring, and
	// leftovers of a crash still need clearing out.
	go a.evictor.Run(ctx)

	// Pre-warm in the background so it never blocks startup or /health. It
	// replays requests against the raw mirror routes (no auth/middleware).
	if len(a.cfg.PrewarmProviders) > 0 {
		mirrorMux := http.NewServeMux()
		a.mirror.Routes(mirrorMux)
		go prewarm.Run(ctx, mirrorMux, a.cfg.MirrorHostname, a.cfg.PrewarmProviders, a.cfg.PrewarmPlatforms, a.metrics, a.log)
	}

	errCh := make(chan error, 1)
	go func() { errCh <- a.srv.Serve(ln) }()
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}
	return a.shutdown()
}

// shutdown ends the service in the order that loses the least: first give load
// balancers time to stop sending requests, then finish the requests in progress,
// then the uploads those requests started.
func (a *app) shutdown() error {
	if a.cfg.ShutdownDelay > 0 {
		a.log.Info("shutdown signal received, still serving while load balancers catch up", "delay", a.cfg.ShutdownDelay)
		time.Sleep(a.cfg.ShutdownDelay)
	}
	a.log.Info("shutting down, draining connections", "timeout", a.cfg.ShutdownTimeout)

	ctx, cancel := context.WithTimeout(context.Background(), a.cfg.ShutdownTimeout)
	defer cancel()

	var errs []error
	if err := a.srv.Shutdown(ctx); err != nil {
		errs = append(errs, fmt.Errorf("graceful shutdown failed, cutting off the remaining connections: %w", err))
		_ = a.srv.Close()
	}
	if err := a.cache.Drain(ctx); err != nil {
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	a.log.Info("shutdown complete")
	return nil
}

// hostOf returns the host of a validated base URL, as a metric label.
func hostOf(base string) string {
	u, err := url.Parse(base)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Host)
}

// redact strips credentials from a validated base URL for logging.
func redact(base string) string {
	u, err := url.Parse(base)
	if err != nil {
		return ""
	}
	return fetch.Redact(u)
}

// buildServer assembles the routing tree and the hardened http.Server.
//
// Routing: /health and /metrics are unauthenticated operational endpoints; all
// mirror traffic is wrapped in optional bearer auth. Cross-cutting middleware
// (recovery, request-id, metrics, logging) wraps the whole tree.
//
// The provider mirror patterns are confined to their own mux on purpose. The
// module route /v1/modules/{ns}/{name}/{system}/{version}/download and the
// provider route /{hostname}/{ns}/{type}/{version}/download/{platform}/{filename}
// both match some paths with neither being more specific, so registering them on
// one ServeMux panics at startup. Keeping providers in mirrorMux and modules on
// root makes that collision structurally impossible.
func buildServer(cfg config.Config, h *mirror.Handler, mods *modules.Handler, metrics *observ.Metrics, logger *slog.Logger) *http.Server {
	mirrorMux := http.NewServeMux()
	h.Routes(mirrorMux)

	root := http.NewServeMux()
	root.Handle("GET /health", healthHandler())
	root.Handle("GET /metrics", metrics.Handler())
	root.Handle("/", httpx.BearerAuth(cfg.AuthToken)(mirrorMux))

	if mods != nil {
		moduleMux := http.NewServeMux()
		mods.RoutesMeta(moduleMux)

		// Service discovery must be unauthenticated: it is the first request a
		// client makes, before it looks up any credentials for the host.
		root.HandleFunc("GET /.well-known/terraform.json", mods.Discovery)
		// The archive endpoint sits outside the bearer middleware. Terraform
		// sends registry credentials only to registry endpoints; the go-getter
		// fetch of X-Terraform-Get that follows carries no Authorization header,
		// so putting the archive behind the header check would break terraform
		// init whenever AUTH_TOKEN is set. The handler authorizes it by the
		// signature the (authenticated) download endpoint puts in the URL
		// instead. The exact pattern takes precedence over the /v1/modules/
		// subtree below.
		root.HandleFunc(modules.ArchivePattern, mods.ArchiveHandler())
		root.Handle("/v1/modules/", httpx.BearerAuth(cfg.AuthToken)(moduleMux))
	}

	root.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "terrastrata: Terraform provider network mirror", http.StatusNotFound)
	})

	// Recovery sits innermost so the 500 it writes lands in the shared
	// ResponseRecorder and shows up in metrics and the access log.
	handler := httpx.Chain(root,
		httpx.StalledClients(clientStallTimeout),
		httpx.RequestID,
		metrics.Middleware, // creates the ResponseRecorder reused downstream
		httpx.Logging(logger, "/health", "/metrics"),
		httpx.Recovery(logger),
	)

	return &http.Server{
		Addr:    cfg.ListenAddr,
		Handler: handler,
		// Slowloris protection without capping large zip transfers: bound the
		// time to read headers and keep-alive idle, but leave WriteTimeout off so
		// big downloads on slow links are not severed mid-stream. StalledClients
		// covers clients that stop reading altogether.
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
		// Requests consist of a path and a handful of headers.
		MaxHeaderBytes: 64 << 10,
		ErrorLog:       slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}
}

// cacheReaderFunc adapts a function to mirror.CacheReader.
type cacheReaderFunc func(ctx context.Context, key string) (io.ReadCloser, bool, error)

// Get implements mirror.CacheReader.
func (f cacheReaderFunc) Get(ctx context.Context, key string) (io.ReadCloser, bool, error) {
	return f(ctx, key)
}

// healthHandler reports liveness/readiness. It is intentionally dependency-free:
// the local cache directory must exist for the process to have started, and the
// upstream is reached lazily, so a simple OK is the right liveness signal.
func healthHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"status":  "ok",
			"version": version,
		})
	})
}
