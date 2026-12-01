package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"
	"golang.org/x/crypto/acme/autocert"

	"github.com/MikaelBrenner/rhea/internal/admin"
	"github.com/MikaelBrenner/rhea/internal/cache"
	"github.com/MikaelBrenner/rhea/internal/config"
	"github.com/MikaelBrenner/rhea/internal/proxy"
	"github.com/MikaelBrenner/rhea/internal/router"
)

// BuildLogger constructs a structured slog.Logger according to logging config.
func BuildLogger(cfg config.LoggingConfig, w io.Writer) *slog.Logger {
	if w == nil {
		w = os.Stdout
	}
	var level slog.Level
	switch cfg.Level {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}
	opts := &slog.HandlerOptions{Level: level}
	if cfg.Format == "json" {
		return slog.New(slog.NewJSONHandler(w, opts))
	}
	return slog.New(slog.NewTextHandler(w, opts))
}

// Server orchestrates the proxy listener, optional TLS (static or ACME), admin HTTP API,
// background cache reaper, config hot-reload (SIGHUP + file watch), and graceful shutdown.
type Server struct {
	configPath string
	cfg        atomic.Pointer[config.Config]
	log        *slog.Logger

	store        *cache.Store
	proxyHandler *proxy.Handler
	adminHandler *admin.Handler

	proxySrv    *http.Server
	adminSrv    *http.Server
	acmeHTTPSrv *http.Server

	proxyLn    net.Listener
	adminLn    net.Listener
	acmeHTTPLn net.Listener

	staticCert atomic.Pointer[tls.Certificate]
	acmeMgr    *autocert.Manager

	reloadMu sync.Mutex

	baseCtx    context.Context
	baseCancel context.CancelFunc

	serveErrCh   chan error
	shutdownOnce sync.Once
	watcherDone  chan struct{}
}

// New constructs a Server from a validated configuration without binding ports yet.
func New(configPath string, cfg *config.Config, logger *slog.Logger) (*Server, error) {
	if logger == nil {
		logger = BuildLogger(cfg.Logging, os.Stdout)
	}

	baseCtx, baseCancel := context.WithCancel(context.Background())

	store := cache.NewStore(cache.StoreOptions{
		MaxMemory:       int64(cfg.Cache.MaxMemory),
		Shards:          cfg.Cache.Shards,
		RouteMaxEntries: extractRouteLimits(cfg),
	})

	rt := router.New(cfg)
	proxyHandler := proxy.NewHandler(proxy.Options{
		BaseContext:     baseCtx,
		Router:          rt,
		Store:           store,
		MaxBodySize:     int64(cfg.Cache.MaxBodySize),
		UpstreamTimeout: cfg.Server.UpstreamTimeout.Duration,
		Logger:          logger,
	})

	s := &Server{
		configPath:   configPath,
		log:          logger,
		store:        store,
		proxyHandler: proxyHandler,
		baseCtx:      baseCtx,
		baseCancel:   baseCancel,
		serveErrCh:   make(chan error, 3),
	}
	s.cfg.Store(cfg)

	if cfg.Admin.IsEnabled() {
		s.adminHandler = admin.NewHandler(admin.Options{
			Store:       store,
			BearerToken: cfg.Admin.BearerToken,
			ReloadFn:    s.Reload,
			Logger:      logger,
		})
	}

	if cfg.Server.TLS.IsStatic() {
		cert, err := tls.LoadX509KeyPair(cfg.Server.TLS.CertFile, cfg.Server.TLS.KeyFile)
		if err != nil {
			baseCancel()
			rt.CloseIdleConnections()
			return nil, fmt.Errorf("load TLS cert/key: %w", err)
		}
		s.staticCert.Store(&cert)
	} else if cfg.Server.TLS.IsACME() {
		s.acmeMgr = &autocert.Manager{
			Prompt:     autocert.AcceptTOS,
			HostPolicy: autocert.HostWhitelist(cfg.Server.TLS.ACMEDomains...),
			Email:      cfg.Server.TLS.ACMEEmail,
			Cache:      autocert.DirCache(cfg.Server.TLS.ACMECacheDir),
		}
	}

	return s, nil
}

// Start binds all configured network listeners and begins serving in background goroutines.
func (s *Server) Start() error {
	cfg := s.cfg.Load()

	// Bind primary proxy listener.
	rawLn, err := net.Listen("tcp", cfg.Server.Listen)
	if err != nil {
		return fmt.Errorf("listen proxy %q: %w", cfg.Server.Listen, err)
	}

	var tlsCfg *tls.Config
	if cfg.Server.TLS.IsStatic() {
		tlsCfg = &tls.Config{
			MinVersion: tls.VersionTLS12,
			NextProtos: []string{"h2", "http/1.1"},
			GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
				cert := s.staticCert.Load()
				if cert == nil {
					return nil, errors.New("no TLS certificate loaded")
				}
				return cert, nil
			},
		}
	} else if cfg.Server.TLS.IsACME() {
		tlsCfg = s.acmeMgr.TLSConfig()
		tlsCfg.MinVersion = tls.VersionTLS12
	}

	s.proxySrv = &http.Server{
		Handler:           s.proxyHandler,
		ReadHeaderTimeout: cfg.Server.ReadHeaderTimeout.Duration,
		IdleTimeout:       cfg.Server.IdleTimeout.Duration,
		TLSConfig:         tlsCfg,
	}

	if tlsCfg != nil {
		s.proxyLn = tls.NewListener(rawLn, tlsCfg)
	} else {
		s.proxyLn = rawLn
	}

	// Bind optional admin API listener.
	if cfg.Admin.IsEnabled() {
		adminLn, err := net.Listen("tcp", cfg.Admin.Listen)
		if err != nil {
			_ = s.proxyLn.Close()
			return fmt.Errorf("listen admin %q: %w", cfg.Admin.Listen, err)
		}
		s.adminLn = adminLn
		s.adminSrv = &http.Server{
			Handler:           s.adminHandler,
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       60 * time.Second,
		}
	}

	// Bind optional ACME HTTP-01 challenge + HTTPS redirect listener.
	if cfg.Server.TLS.IsACME() {
		httpAddr := cfg.Server.TLS.ACMEHTTPListen
		if httpAddr == "" {
			httpAddr = ":80"
		}
		acmeLn, err := net.Listen("tcp", httpAddr)
		if err != nil {
			_ = s.proxyLn.Close()
			if s.adminLn != nil {
				_ = s.adminLn.Close()
			}
			return fmt.Errorf("listen ACME HTTP %q: %w", httpAddr, err)
		}
		s.acmeHTTPLn = acmeLn
		s.acmeHTTPSrv = &http.Server{
			Handler:           s.acmeMgr.HTTPHandler(nil),
			ReadHeaderTimeout: 10 * time.Second,
		}
	}

	// Start periodic expired-entry reaper.
	s.store.StartReaper(s.baseCtx, cfg.Cache.ReapInterval.Duration)

	// Start proxy serve loop.
	go func() {
		if err := s.proxySrv.Serve(s.proxyLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.serveErrCh <- fmt.Errorf("proxy server: %w", err)
		}
	}()

	// Start admin serve loop.
	if s.adminSrv != nil && s.adminLn != nil {
		go func() {
			if err := s.adminSrv.Serve(s.adminLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				s.serveErrCh <- fmt.Errorf("admin server: %w", err)
			}
		}()
	}

	// Start ACME HTTP-01 challenge server if configured.
	if s.acmeHTTPSrv != nil && s.acmeHTTPLn != nil {
		go func() {
			if err := s.acmeHTTPSrv.Serve(s.acmeHTTPLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				s.serveErrCh <- fmt.Errorf("ACME HTTP server: %w", err)
			}
		}()
	}

	// Start optional fsnotify config file watcher.
	if cfg.Reload.WatchFile && s.configPath != "" {
		if err := s.startFileWatcher(); err != nil {
			s.log.Warn("failed to start config file watcher; SIGHUP and POST /reload remain active", "error", err)
		}
	}

	s.log.Info("rhea started",
		"proxy_addr", s.ProxyAddr(),
		"tls", cfg.Server.TLS.Enabled,
		"admin_addr", s.AdminAddr(),
		"upstreams", len(cfg.Upstreams),
	)
	return nil
}

// Run starts the server and blocks until ctx is canceled, SIGINT/SIGTERM is received,
// or a listener exits fatally. SIGHUP triggers validated zero-downtime hot-reload.
func (s *Server) Run(ctx context.Context) error {
	if err := s.Start(); err != nil {
		return err
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigCh)

	for {
		select {
		case <-ctx.Done():
			return s.Shutdown()
		case err := <-s.serveErrCh:
			_ = s.Shutdown()
			return err
		case sig := <-sigCh:
			if sig == syscall.SIGHUP {
				s.log.Info("received SIGHUP, reloading configuration")
				if _, err := s.Reload(); err != nil {
					s.log.Error("SIGHUP config reload failed; keeping active configuration", "error", err)
				}
				continue
			}
			s.log.Info("received shutdown signal", "signal", sig.String())
			return s.Shutdown()
		}
	}
}

// Reload parses and validates configPath from disk, atomically swaps the active router
// and cache limits, flushes ONLY removed or modified routes, and refreshes static TLS certs.
// If validation fails, the existing configuration and warm cache remain untouched.
func (s *Server) Reload() (admin.ReloadResult, error) {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()

	if s.configPath == "" {
		return admin.ReloadResult{}, errors.New("no config file path configured for reload")
	}

	newCfg, err := config.Load(s.configPath)
	if err != nil {
		return admin.ReloadResult{}, fmt.Errorf("validate new config: %w", err)
	}

	oldCfg := s.cfg.Load()

	// If static TLS is active, load and validate the new certificate pair BEFORE swapping anything.
	if oldCfg.Server.TLS.IsStatic() && newCfg.Server.TLS.IsStatic() {
		cert, err := tls.LoadX509KeyPair(newCfg.Server.TLS.CertFile, newCfg.Server.TLS.KeyFile)
		if err != nil {
			return admin.ReloadResult{}, fmt.Errorf("reload TLS cert/key: %w", err)
		}
		s.staticCert.Store(&cert)
	}

	if oldCfg.Server.Listen != newCfg.Server.Listen {
		s.log.Warn("server.listen changed during hot-reload; restart required to rebind listener",
			"active", oldCfg.Server.Listen, "configured", newCfg.Server.Listen)
	}
	if oldCfg.Admin.Listen != newCfg.Admin.Listen {
		s.log.Warn("admin.listen changed during hot-reload; restart required to rebind admin listener",
			"active", oldCfg.Admin.Listen, "configured", newCfg.Admin.Listen)
	}
	if oldCfg.Server.TLS.Enabled != newCfg.Server.TLS.Enabled {
		s.log.Warn("server.tls.enabled changed during hot-reload; restart required to change TLS listener mode")
	}

	flushed, kept := config.DiffRoutes(oldCfg, newCfg)

	newRouter := router.New(newCfg)
	s.store.Reconfigure(int64(newCfg.Cache.MaxMemory), extractRouteLimits(newCfg))

	prevRouter := s.proxyHandler.SwapRuntime(
		newRouter,
		int64(newCfg.Cache.MaxBodySize),
		newCfg.Server.UpstreamTimeout.Duration,
	)

	purgedEntries := 0
	for _, routeID := range flushed {
		purgedEntries += s.store.PurgeRoute(routeID)
	}

	if s.adminHandler != nil {
		s.adminHandler.UpdateBearerToken(newCfg.Admin.BearerToken)
	}

	s.cfg.Store(newCfg)
	if prevRouter != nil {
		prevRouter.CloseIdleConnections()
	}

	res := admin.ReloadResult{
		FlushedRoutes: flushed,
		KeptRoutes:    kept,
		PurgedEntries: purgedEntries,
	}
	s.log.Info("configuration reloaded",
		"flushed_routes", len(flushed),
		"kept_routes", len(kept),
		"purged_entries", purgedEntries,
	)
	return res, nil
}

// Shutdown gracefully drains active HTTP connections and stops all background workers.
func (s *Server) Shutdown() error {
	var shutdownErr error
	s.shutdownOnce.Do(func() {
		cfg := s.cfg.Load()
		timeout := cfg.Server.ShutdownTimeout.Duration
		if timeout <= 0 {
			timeout = 15 * time.Second
		}

		// Cancel background contexts (reaper, file watcher, SWR refreshes).
		s.baseCancel()

		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()

		var errs []error
		if s.proxySrv != nil {
			if err := s.proxySrv.Shutdown(ctx); err != nil {
				errs = append(errs, fmt.Errorf("shutdown proxy server: %w", err))
			}
		}
		if s.adminSrv != nil {
			if err := s.adminSrv.Shutdown(ctx); err != nil {
				errs = append(errs, fmt.Errorf("shutdown admin server: %w", err))
			}
		}
		if s.acmeHTTPSrv != nil {
			if err := s.acmeHTTPSrv.Shutdown(ctx); err != nil {
				errs = append(errs, fmt.Errorf("shutdown ACME HTTP server: %w", err))
			}
		}

		s.proxyHandler.WaitBackground()
		if s.watcherDone != nil {
			<-s.watcherDone
		}

		if prev := s.proxyHandler.SwapRuntime(nil, 0, 0); prev != nil {
			prev.CloseIdleConnections()
		}

		shutdownErr = errors.Join(errs...)
		s.log.Info("rhea stopped")
	})
	return shutdownErr
}

// ProxyAddr returns the bound proxy listener address (or empty string if not started).
func (s *Server) ProxyAddr() string {
	if s.proxyLn == nil {
		return ""
	}
	return s.proxyLn.Addr().String()
}

// AdminAddr returns the bound admin listener address (or empty string if disabled/not started).
func (s *Server) AdminAddr() string {
	if s.adminLn == nil {
		return ""
	}
	return s.adminLn.Addr().String()
}

// Store exposes the underlying cache Store (useful for diagnostics and tests).
func (s *Server) Store() *cache.Store {
	return s.store
}

func (s *Server) startFileWatcher() error {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	absPath, err := filepath.Abs(s.configPath)
	if err != nil {
		_ = watcher.Close()
		return err
	}
	// Watch the parent directory so atomic editor writes (write temp + rename) and
	// Kubernetes ConfigMap symlink swaps are reliably detected.
	if err := watcher.Add(filepath.Dir(absPath)); err != nil {
		_ = watcher.Close()
		return err
	}

	targetBase := filepath.Base(absPath)
	s.watcherDone = make(chan struct{})

	go func() {
		defer close(s.watcherDone)
		defer func() { _ = watcher.Close() }()

		const debounce = 150 * time.Millisecond
		var timer *time.Timer
		var timerCh <-chan time.Time

		for {
			select {
			case <-s.baseCtx.Done():
				if timer != nil {
					timer.Stop()
				}
				return
			case ev, ok := <-watcher.Events:
				if !ok {
					return
				}
				if filepath.Base(ev.Name) != targetBase {
					continue
				}
				if ev.Has(fsnotify.Write) || ev.Has(fsnotify.Create) || ev.Has(fsnotify.Rename) {
					if timer == nil {
						timer = time.NewTimer(debounce)
						timerCh = timer.C
					} else {
						if !timer.Stop() {
							select {
							case <-timer.C:
							default:
							}
						}
						timer.Reset(debounce)
					}
				}
			case err, ok := <-watcher.Errors:
				if !ok {
					return
				}
				s.log.Warn("config file watcher error", "error", err)
			case <-timerCh:
				timerCh = nil
				s.log.Info("config file change detected, reloading", "path", s.configPath)
				if _, err := s.Reload(); err != nil {
					s.log.Error("file-watch config reload failed; keeping active configuration", "error", err)
				}
			}
		}
	}()
	return nil
}

func extractRouteLimits(cfg *config.Config) map[string]int {
	limits := make(map[string]int)
	for _, u := range cfg.Upstreams {
		for _, r := range u.Routes {
			limits[r.ID] = r.MaxEntries
		}
	}
	return limits
}
