package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"relay/internal/account"
	"relay/internal/api"
	"relay/internal/auth"
	"relay/internal/cache"
	"relay/internal/clientip"
	"relay/internal/config"
	"relay/internal/device"
	"relay/internal/emby"
	"relay/internal/federation"
	"relay/internal/library"
	"relay/internal/metadata"
	"relay/internal/metrics"
	"relay/internal/proxy"
	"relay/internal/quota"
	"relay/internal/session"
	"relay/internal/storage"
	"relay/internal/transport"
	"relay/internal/upstream"
	"relay/migrations"
)

const settingKeyServerID = "server_id"

// App wires all Relay control-plane and streaming data-plane components together.
type App struct {
	Config         *config.Config
	Store          *storage.Store
	Cipher         *account.Cipher
	Auth           *auth.Service
	Accounts       *account.Service
	Devices        *device.Manager
	Metrics        *metrics.Collector
	Quota          *quota.Manager
	Sessions       *session.Manager
	IPResolver     *clientip.Resolver
	UpstreamClient *upstream.Client
	Mapper         *metadata.Mapper
	Cache          *cache.Cache
	Library        *library.Service
	Transport      *transport.Manager
	Federation     *federation.Service
	Proxy          *proxy.Streamer
	APIHandler     *api.Handler
	EmbyHandler    *emby.Handler
	Router         http.Handler
	ServerID       string
	MasterKeySrc   string
	MasterKeyNew   bool
	Logger         *slog.Logger
	StartedAt      time.Time
}

// New initializes storage, migrations, encryption, services, and the unified HTTP router.
func New(ctx context.Context, cfg *config.Config, logger *slog.Logger) (*App, error) {
	if cfg == nil {
		cfg = config.Default()
	}
	if logger == nil {
		logger = slog.Default()
	}

	masterKey, created, keySource, err := config.LoadOrCreateMasterKey(cfg.Security.MasterKeyFile)
	if err != nil {
		return nil, fmt.Errorf("load master key: %w", err)
	}
	cipher, err := account.NewCipher(masterKey)
	if err != nil {
		return nil, fmt.Errorf("init credential cipher: %w", err)
	}

	store, err := storage.Open(cfg.Storage.DBPath)
	if err != nil {
		return nil, fmt.Errorf("open storage: %w", err)
	}
	if err := store.Migrate(ctx, migrations.FS); err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("apply migrations: %w", err)
	}

	serverID, err := ensureServerID(ctx, store)
	if err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("ensure server_id: %w", err)
	}

	ipResolver, err := clientip.NewResolver(cfg.Security.TrustedProxies)
	if err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("init client IP resolver: %w", err)
	}

	authSvc, err := auth.NewService(store, cfg.Security)
	if err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("init auth service: %w", err)
	}

	accountSvc := account.NewService(store, cipher)
	deviceMgr := device.NewManager(store)
	metricsCol := metrics.NewCollector(store, cfg.Metrics.FlushInterval)
	quotaMgr := quota.NewManager(store, metricsCol, cfg.Security.SessionIdleTimeout)
	sessMgr := session.NewManager(store, quotaMgr)
	upClient := upstream.NewClient(logger)
	mapper := metadata.NewMapper(store)
	cacheStore := cache.New(cfg.Cache.DefaultTTL, cfg.Cache.MaxEntries)
	libSvc := library.NewService(store, accountSvc, upClient, mapper, cacheStore, serverID, logger)

	// Recover any leftover active playback sessions and orphaned library syncs from a previous crash/restart.
	if cleaned, err := quotaMgr.CleanupOnBoot(ctx); err != nil {
		logger.Warn("failed to cleanup stale playback sessions on boot", "error", err)
	} else if cleaned > 0 {
		logger.Info("cleaned up stale playback sessions from previous run", "count", cleaned)
	}
	if recovered, err := libSvc.RecoverStaleSyncs(ctx); err != nil {
		logger.Warn("failed to recover stale library sync states on boot", "error", err)
	} else if recovered > 0 {
		logger.Info("recovered orphaned syncing library states from previous run", "count", recovered)
	}

	startedAt := time.Now().UTC()

	apiHandler := api.NewHandler(api.Deps{
		Config:         cfg,
		Store:          store,
		Auth:           authSvc,
		Accounts:       accountSvc,
		Devices:        deviceMgr,
		Quota:          quotaMgr,
		Sessions:       sessMgr,
		UpstreamClient: upClient,
		IPResolver:     ipResolver,
		Metrics:        metricsCol,
		Library:        libSvc,
		Cache:          cacheStore,
		StartedAt:      startedAt,
		Logger:         logger,
	})

	transportMgr := transport.NewManager(store, upClient, cfg.Transport, apiHandler.CurrentTransportPolicy, logger)
	apiHandler.SetTransportManager(transportMgr)

	fedSvc := federation.NewService(
		store,
		accountSvc,
		deviceMgr,
		upClient,
		mapper,
		sessMgr,
		cacheStore,
		serverID,
		logger,
	)
	fedSvc.SetLibraryService(libSvc)

	streamer := proxy.NewStreamer(upClient, sessMgr, metricsCol, logger)
	streamer.SetTransportManager(transportMgr)

	embyHandler := emby.NewHandler(emby.Deps{
		Store:      store,
		Auth:       authSvc,
		Devices:    deviceMgr,
		Sessions:   sessMgr,
		Federation: fedSvc,
		Proxy:      streamer,
		ServerID:   serverID,
		GetServerName: func() string {
			return apiHandler.CurrentSettings().ServerName
		},
		GetPublicURL: func() string {
			return apiHandler.CurrentSettings().PublicURL
		},
		MaskLogIPs: func() bool {
			return apiHandler.CurrentSettings().MaskLogIPs
		},
		Logger: logger,
	})

	router := buildRouter(ipResolver, apiHandler, embyHandler, logger)

	return &App{
		Config:         cfg,
		Store:          store,
		Cipher:         cipher,
		Auth:           authSvc,
		Accounts:       accountSvc,
		Devices:        deviceMgr,
		Metrics:        metricsCol,
		Quota:          quotaMgr,
		Sessions:       sessMgr,
		IPResolver:     ipResolver,
		UpstreamClient: upClient,
		Mapper:         mapper,
		Cache:          cacheStore,
		Library:        libSvc,
		Transport:      transportMgr,
		Federation:     fedSvc,
		Proxy:          streamer,
		APIHandler:     apiHandler,
		EmbyHandler:    embyHandler,
		Router:         router,
		ServerID:       serverID,
		MasterKeySrc:   keySource,
		MasterKeyNew:   created,
		Logger:         logger,
		StartedAt:      startedAt,
	}, nil
}

// StartBackground launches the metrics aggregator, idle playback session reaper, and periodic library index sync.
func (a *App) StartBackground(ctx context.Context) {
	go a.Metrics.Start(ctx)
	go a.Quota.StartReaper(ctx, 30*time.Second)
	if a.Library != nil {
		go a.Library.StartPeriodicSync(ctx)
	}
}

// Close cancels background library syncs, flushes pending metrics, and closes SQLite storage cleanly.
func (a *App) Close() error {
	if a.Library != nil {
		a.Library.Close()
	}
	flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.Metrics.Flush(flushCtx); err != nil && a.Logger != nil {
		a.Logger.Warn("failed final metrics flush on close", "error", err)
	}
	if a.Store != nil {
		return a.Store.Close()
	}
	return nil
}

func buildRouter(ipResolver *clientip.Resolver, apiHandler *api.Handler, embyHandler *emby.Handler, logger *slog.Logger) http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.Recoverer)
	r.Use(ipResolver.Middleware)
	r.Use(emby.PathNormalizerMiddleware)

	// Health probe (lightweight, unauthenticated).
	r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})

	// Management & Account REST + SSE API (/api/v1/*).
	apiHandler.RegisterRoutes(r)

	// Emby Protocol Compatibility Endpoints (normalized from / and /emby).
	embyHandler.RegisterRoutes(r)

	// Embedded Web UI SPA (/ , /admin/* , /account/* , /_app/* , /favicon*).
	spa := apiHandler.SPAHandler()
	r.Get("/", spa.ServeHTTP)
	r.Handle("/admin", spa)
	r.Handle("/admin/*", spa)
	r.Handle("/account", spa)
	r.Handle("/account/*", spa)
	r.Handle("/_app/*", spa)
	r.Handle("/favicon.ico", spa)
	r.Handle("/favicon.svg", spa)

	// Honest fallback: unmatched /api/* gets JSON 404, unmatched Emby paths get honest 501 Not Implemented.
	r.NotFound(func(w http.ResponseWriter, req *http.Request) {
		p := req.URL.Path
		if strings.HasPrefix(strings.ToLower(p), "/api/") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not_found"}`))
			return
		}
		if logger != nil {
			origPath := emby.OriginalPathFromContext(req.Context())
			if origPath == "" {
				origPath = p
			}
			logger.Warn("unimplemented emby endpoint invoked", "method", req.Method, "path", p, "raw_path", origPath)
		}
		embyHandler.ServeNotImplemented(w, req)
	})

	return r
}

func ensureServerID(ctx context.Context, store *storage.Store) (string, error) {
	raw, err := store.GetSetting(ctx, settingKeyServerID)
	if err == nil {
		var id string
		if json.Unmarshal([]byte(raw), &id) == nil && strings.TrimSpace(id) != "" {
			return id, nil
		}
	} else if !errors.Is(err, storage.ErrNotFound) {
		return "", err
	}
	id := storage.NewID()
	encoded, _ := json.Marshal(id)
	if err := store.SetSetting(ctx, settingKeyServerID, string(encoded)); err != nil {
		return "", err
	}
	return id, nil
}
