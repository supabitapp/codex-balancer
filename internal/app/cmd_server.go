package app

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/supabitapp/codex-balancer/internal/logrotate"
)

const serverHelp = `Serve the balancing proxy.

Usage:
  codex-balancer server [flags]

Merge these settings into ~/.codex/config.toml, keeping existing table entries:

  model_provider = "balancer"

  [features]
  standalone_web_search = true

  [model_providers.balancer]
  name = "OpenAI"
  base_url = "http://127.0.0.1:8317/v1"
  model_catalog_url = "http://127.0.0.1:8317/v1/models"
  env_key = "CODEX_BALANCER_API_KEY"
  requires_openai_auth = true
  supports_websockets = true
  supports_standalone_web_search = true

Provision a key with "codex-balancer keys add <name>", then set
CODEX_BALANCER_API_KEY to that key before launching Codex.

The server reads API keys from the state database. During an upgrade, it
imports the deprecated -key flag or CODEX_BALANCER_API_KEY server environment
variable if the database contains no key records.

Flags:
`

func serverCmd(args []string) (resultErr error) {
	fs := flag.NewFlagSet("server", flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, serverHelp)
		fs.PrintDefaults()
	}
	addr := fs.String("addr", "127.0.0.1:8317", "address to listen on")
	path := fs.String("state", defaultStatePath(), "state database")
	upstream := fs.String("upstream", "https://chatgpt.com/backend-api/codex", "upstream Codex base URL")
	legacyKey := fs.String("key", os.Getenv("CODEX_BALANCER_API_KEY"), "deprecated bearer key to import into an empty state database")
	insecure := fs.Bool("no-auth", false, "serve without a bearer key; any local process can spend your quota")
	jsonLogs := fs.Bool("json", false, "format logs as JSON")
	otelTracing := fs.Bool("otel", false, "export OpenTelemetry traces using OTLP HTTP environment settings")
	plain := fs.Bool("no-tui", false, "show logs on stderr instead of the dashboard")
	logPath := fs.String("log-file", defaultLogPath(), "log file; empty disables file logging")
	poll := fs.Duration("poll", 10*time.Minute, "how often to refresh account limits; 0 disables polling and automatic reset redemption")
	if err := fs.Parse(args); err != nil {
		return err
	}
	store, err := openStateStore(*path)
	if err != nil {
		return err
	}
	defer store.Close()
	var lookupAPIKey func(string) (string, bool, error)
	if !*insecure {
		if err := importLegacyAPIKey(store, *legacyKey); err != nil {
			return fmt.Errorf("import legacy API key: %w", err)
		}
		count, err := store.activeAPIKeyCount()
		if err != nil {
			return fmt.Errorf("load API keys: %w", err)
		}
		if count == 0 {
			return errors.New("no active API keys; run \"codex-balancer keys add <name>\" or pass -no-auth")
		}
		lookupAPIKey = store.apiKeyName
	}
	pool, err := loadPool(store)
	if err != nil {
		return err
	}

	log, logFile, err := newLogger(*jsonLogs, *plain, *logPath)
	if err != nil {
		return err
	}
	if logFile != nil {
		defer logFile.Close()
	}
	prices := newPriceCatalog()
	stats, err := newPersistentStats(store, prices.current(), func(err error) {
		log.Error("state write failed", "error", err)
	})
	if err != nil {
		return fmt.Errorf("load dashboard state: %w", err)
	}
	catalog := newModelCatalog()
	signalCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	telemetry, err := newTelemetry(ctx, *otelTracing)
	if err != nil {
		return err
	}
	if telemetry != nil {
		defer func() {
			shutdown, stop := context.WithTimeout(context.Background(), telemetryShutdownTimeout)
			defer stop()
			if err := telemetry.Shutdown(shutdown); err != nil {
				log.Warn("telemetry shutdown incomplete", "error_type", telemetryErrorClass(err))
			}
		}()
	}
	srv := &server{
		ctx:          ctx,
		pool:         pool,
		catalog:      catalog,
		prices:       prices,
		stats:        stats,
		upstream:     *upstream,
		lookupAPIKey: lookupAPIKey,
		client:       newProxyClient(),
		log:          log,
		admission:    newAdmissionGate(maxActiveProxyRequests),
		resources:    newResourceMonitor(),
	}
	if telemetry != nil {
		srv.tracer = telemetry.Tracer(telemetryScope)
	}
	log.Info("HTTP Responses observability configured", "structured_request_logs", true, "otel_enabled", telemetry != nil)
	// This defer also runs before telemetry shutdown, so late shared refresh
	// completion spans are ended before the exporter is flushed.
	// Every exit path must join refresh publication before deferred store.Close.
	defer func() { resultErr = errors.Join(resultErr, srv.stopRefreshes(cancel)) }()
	if err := srv.reloadSettings(); err != nil {
		return fmt.Errorf("load settings: %w", err)
	}
	if version, err := store.raw.ModelsClientVersion(); err != nil {
		return fmt.Errorf("load model client version: %w", err)
	} else if version != "" {
		catalog.seed(version)
	}
	go srv.watchSettings(ctx)
	pool.watch(ctx, func(change poolChange) {
		log.Info("accounts updated", "added", change.added, "removed", change.removed, "updated", change.updated)
		stats.note("accounts updated", "", fmt.Sprintf("%d added, %d removed, %d updated", change.added, change.removed, change.updated))
		for _, account := range change.unavailable {
			srv.invalidateAccount(account.id, account.reason)
		}
		srv.catalog.invalidate()
		go func() {
			if err := srv.refreshModels(ctx, srv.catalog.version()); err != nil && ctx.Err() == nil {
				log.Warn("model refresh failed", "error", err)
			}
		}()
	}, func(err error) {
		log.Warn("account watch failed", "error", err)
		stats.note("account watch failed", "", err.Error())
	})

	httpServer := &http.Server{
		Addr:              *addr,
		Handler:           srv.routes(),
		ReadHeaderTimeout: 30 * time.Second,
	}
	shutdownDone := make(chan struct{})
	var shutdownErr error
	var shutdownOnce sync.Once
	startShutdown := func() {
		shutdownOnce.Do(func() {
			go func() {
				shutdownErr = drainServer(httpServer, srv, cancel)
				close(shutdownDone)
			}()
		})
	}
	go func() {
		<-signalCtx.Done()
		startShutdown()
	}()
	listener, err := serverListener(*addr)
	if err != nil {
		return err
	}
	defer listener.Close()

	log.Info("loading initial account quotas", "accounts", pool.count())
	srv.pollAllUsage(ctx)
	log.Info("initial account quota refresh complete", "accounts", pool.count())

	go srv.watchUsage(ctx, *poll)
	go srv.watchModels(ctx)
	go srv.watchPriceCatalog(ctx)

	serving := make(chan error, 1)
	go func() {
		err := httpServer.Serve(listener)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		serving <- err
	}()
	log.Info("listening", "addr", listener.Addr().String(), "accounts", pool.count(), "upstream", *upstream, "log_file", *logPath)

	if !*plain {
		board := dashboard{pool: pool, stats: stats, server: srv, countries: &srv.countries, addr: listener.Addr().String()}
		if _, err := tea.NewProgram(board, tea.WithContext(signalCtx)).Run(); err != nil &&
			!errors.Is(err, context.Canceled) {
			return err
		}
		startShutdown()
		err := <-serving
		<-shutdownDone
		return errors.Join(err, shutdownErr)
	}

	err = <-serving
	if signalCtx.Err() != nil {
		<-shutdownDone
		err = errors.Join(err, shutdownErr)
	}
	return err
}

func drainServer(httpServer *http.Server, srv *server, cancel context.CancelFunc) error {
	shutdown, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	srv.admission.beginDrain()
	httpServer.Shutdown(shutdown)
	srv.admission.wait(shutdown)
	return srv.stopRefreshes(cancel)
}

func (s *server) stopRefreshes(cancel context.CancelFunc) error {
	completion, stop := context.WithTimeout(context.Background(), refreshCompletionTimeout)
	defer stop()
	return s.stopRefreshesContext(completion, cancel)
}

func (s *server) stopRefreshesContext(completion context.Context, cancel context.CancelFunc) error {
	s.refreshes.stop() // close registration before canceling request/network work
	cancel()
	if err := s.refreshes.wait(completion); err != nil {
		return fmt.Errorf("refresh completion shutdown failed: %w", err)
	}
	return nil
}

func defaultLogPath() string {
	return filepath.Join(homeDir(), ".codex-balancer", "server.log")
}

func newLogger(asJSON, stderr bool, path string) (*slog.Logger, io.Closer, error) {
	var writers []io.Writer
	var file io.WriteCloser
	if path != "" {
		var err error
		file, err = logrotate.Open(path, time.Now)
		if err != nil {
			return nil, nil, err
		}
		writers = append(writers, file)
	}
	if stderr {
		writers = append(writers, os.Stderr)
	}
	if len(writers) == 0 {
		return slog.New(slog.DiscardHandler), nil, nil
	}
	options := &slog.HandlerOptions{Level: slog.LevelDebug}
	output := io.MultiWriter(writers...)
	if asJSON {
		return slog.New(slog.NewJSONHandler(output, options)), file, nil
	}
	return slog.New(slog.NewTextHandler(output, options)), file, nil
}
