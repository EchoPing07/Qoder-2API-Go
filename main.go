// qoder2api: OpenAI-compatible API bridge for QoderWork.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"qoder2api/internal/admin"
	"qoder2api/internal/apikey"
	"qoder2api/internal/config"
	"qoder2api/internal/pool"
	"qoder2api/internal/proxy"
	"qoder2api/internal/scheduler"
	"qoder2api/internal/store"
	"qoder2api/internal/upstream"
	"qoder2api/internal/web"
)

// Version is the build version, overridden at build time via
// -ldflags "-X main.Version=v1.2.3".
var Version = "dev"

type appOptions struct {
	version       string
	catalogOpts   []upstream.CatalogOption
	poolOpts      []pool.Option
	proxyOpts     []proxy.Option
	schedulerOpts []scheduler.Option
}

type app struct {
	store   *store.Store
	keys    *apikey.Manager
	pool    *pool.Manager
	catalog *upstream.CatalogManager
	proxy   *proxy.Handler
	admin   *admin.Admin
	sched   *scheduler.Scheduler
	handler http.Handler
	srv     *http.Server

	closeOnce sync.Once
	closeErr  error
}

func newApp(paths store.DataPaths, opts appOptions) (*app, error) {
	migrated, err := store.MigrateLegacyIfNeeded(paths)
	if err != nil {
		return nil, fmt.Errorf("migrate legacy data: %w", err)
	}
	if migrated {
		slog.Info("migrated legacy data.json to v2 storage", "data_dir", paths.DataDir)
	}
	cfgMgr, err := config.Load(paths.DataDir)
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	st, err := store.Open(paths.DBPath)
	if err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}

	keys := apikey.New(st)
	poolMgr := pool.New(cfgMgr, st, opts.poolOpts...)
	catalog := upstream.NewCatalogManager(upstream.AccountFetcherFunc(poolMgr.ClientsForRegion), opts.catalogOpts...)
	proxySrv := proxy.New(cfgMgr, st, keys, catalog, poolMgr, opts.proxyOpts...)
	adminSrv := admin.New(cfgMgr, st, poolMgr, catalog, keys)
	sched := scheduler.New(cfgMgr, st, catalog, poolMgr, opts.schedulerOpts...)

	ver := opts.version
	if ver == "" {
		ver = Version
	}
	webHandler, err := web.New(ver)
	if err != nil {
		a := &app{store: st, keys: keys, pool: poolMgr, catalog: catalog, proxy: proxySrv, admin: adminSrv}
		_ = a.shutdown(context.Background())
		return nil, fmt.Errorf("init web ui: %w", err)
	}

	handler := buildHandler(proxySrv, adminSrv, webHandler)
	cfg := cfgMgr.Get()
	srv := &http.Server{
		Addr:              net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)),
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      0, // Disabled for long-lived SSE streaming responses.
		IdleTimeout:       120 * time.Second,
	}
	return &app{
		store: st, keys: keys, pool: poolMgr, catalog: catalog,
		proxy: proxySrv, admin: adminSrv, sched: sched, handler: handler, srv: srv,
	}, nil
}

func buildHandler(proxySrv *proxy.Handler, adminSrv *admin.Admin, webHandler *web.Handler) http.Handler {
	mux := http.NewServeMux()
	proxySrv.RegisterRoutes(mux)
	adminSrv.RegisterRoutes(mux)
	webHandler.Mount(mux)
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/admin", http.StatusFound)
	})
	return proxySrv.WrapCORS(mux)
}

// shutdown executes §9 ordered graceful teardown:
// HTTP drain -> scheduler -> admin -> proxy -> catalog -> apikeys -> pool -> SQLite.
func (a *app) shutdown(ctx context.Context) error {
	if a == nil {
		return nil
	}
	a.closeOnce.Do(func() {
		var errs []error
		if a.srv != nil {
			if err := a.srv.Shutdown(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errs = append(errs, fmt.Errorf("http shutdown: %w", err))
			}
		}
		if a.sched != nil {
			a.sched.Stop()
		}
		if a.admin != nil {
			a.admin.Close()
		}
		if a.proxy != nil {
			a.proxy.Close()
		}
		if a.catalog != nil {
			a.catalog.Close()
		}
		if a.keys != nil {
			a.keys.Close()
		}
		if a.pool != nil {
			a.pool.Close()
		}
		if a.store != nil {
			if err := a.store.Close(); err != nil {
				errs = append(errs, fmt.Errorf("store close: %w", err))
			}
		}
		a.closeErr = errors.Join(errs...)
	})
	return a.closeErr
}

func run() error {
	paths := store.ResolveDefaultDataPaths()
	a, err := newApp(paths, appOptions{version: Version})
	if err != nil {
		return err
	}

	keyCount := 0
	if list, err := a.keys.List(); err == nil {
		keyCount = len(list)
	}
	slog.Info("starting qoder2api",
		"version", web.VersionDisplay(Version),
		"addr", a.srv.Addr,
		"data_dir", paths.DataDir,
		"accounts", len(a.pool.Members()),
		"api_keys", keyCount,
	)

	a.sched.Start()
	ln, err := net.Listen("tcp", a.srv.Addr)
	if err != nil {
		_ = a.shutdownTimeout(5 * time.Second)
		return fmt.Errorf("listen %s: %w", a.srv.Addr, err)
	}

	serveErrCh := make(chan error, 1)
	go func() {
		err := a.srv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		serveErrCh <- err
	}()

	sigCtx, stopSig := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSig()

	select {
	case err := <-serveErrCh:
		_ = a.shutdownTimeout(5 * time.Second)
		return err
	case <-sigCtx.Done():
		stopSig()
		slog.Info("shutdown signal received, draining")
		err := a.shutdownTimeout(15 * time.Second)
		if serveErr := <-serveErrCh; serveErr != nil && err == nil {
			err = serveErr
		}
		if err != nil {
			return err
		}
		slog.Info("qoder2api stopped")
		return nil
	}
}

func (a *app) shutdownTimeout(d time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	return a.shutdown(ctx)
}

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "--version" || os.Args[1] == "-version") {
		fmt.Printf("qoder2api %s\n", web.VersionDisplay(Version))
		return
	}
	if err := run(); err != nil {
		slog.Error("server exited with error", "error", err)
		os.Exit(1)
	}
}
