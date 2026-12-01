package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"relay/internal/account"
	"relay/internal/auth"
	"relay/internal/cache"
	"relay/internal/clientip"
	"relay/internal/config"
	"relay/internal/device"
	"relay/internal/federation"
	"relay/internal/library"
	"relay/internal/metadata"
	"relay/internal/metrics"
	"relay/internal/oidc"
	"relay/internal/quota"
	"relay/internal/search"
	"relay/internal/session"
	"relay/internal/storage"
	"relay/internal/transport"
	"relay/internal/upstream"
	"relay/internal/userstate"
)

const (
	maxJSONBodyBytes     = 1 << 20 // 1 MiB
	sseTicketTTL         = 60 * time.Second
	maxPendingSSETickets = 1024

	settingKeyServerName               = "server_name"
	settingKeyPublicURL                = "public_url"
	settingKeyTrustedProxies           = "trusted_proxies"
	settingKeyMaskLogIPs               = "mask_log_ips"
	settingKeyTransportDefaultMode     = "transport_default_mode"
	settingKeyTransportDisabledClients = "transport_disabled_clients"
	settingKeySearchMaxConcurrency     = "search_max_concurrency"
	settingKeySearchUpstreamTimeoutMS  = "search_upstream_timeout_ms"
	settingKeySearchGracePeriodMS      = "search_grace_period_ms"
	settingKeySearchTotalTimeoutMS     = "search_total_timeout_ms"
	settingKeySearchCacheTTLSeconds    = "search_cache_ttl_seconds"
	settingKeySearchMaxResultsPerUp    = "search_max_results_per_upstream"
	settingKeySearchBgCompletion       = "search_background_completion"
	settingKeySearchDeduplication      = "search_deduplication"
	settingKeySearchFullLibraryScan    = "search_full_library_scan"
	settingKeySchedulerDefaultMode     = "scheduler_default_mode"
	settingKeyOIDCEnabled              = "oidc_enabled"
	settingKeyOIDCProviderName         = "oidc_provider_name"
	settingKeyOIDCIssuer               = "oidc_issuer"
	settingKeyOIDCClientID             = "oidc_client_id"
	settingKeyOIDCClientSecretEnc      = "oidc_client_secret_enc"
	settingKeyOIDCTokenAuthMethod      = "oidc_token_auth_method"
	settingKeyOIDCScopes               = "oidc_scopes"
	settingKeyOIDCRedirectURI          = "oidc_redirect_uri"
)

// Deps holds all runtime dependencies required by the management and portal HTTP API.
type Deps struct {
	Config         *config.Config
	Store          *storage.Store
	Cipher         *account.Cipher
	Auth           *auth.Service
	OIDC           *oidc.Service
	Accounts       *account.Service
	Devices        *device.Manager
	Quota          *quota.Manager
	Sessions       *session.Manager
	UpstreamClient *upstream.Client
	IPResolver     *clientip.Resolver
	Metrics        *metrics.Collector
	Library        *library.Service
	Transport      *transport.Manager
	UserState      *userstate.Service
	Federation     *federation.Service
	Cache          *cache.Cache
	StartedAt      time.Time
	Logger         *slog.Logger
}

// SystemSettings represents live runtime gateway settings persisted in system_settings.
type SystemSettings struct {
	PublicURL                   string   `json:"public_url"`
	ServerName                  string   `json:"server_name"`
	TrustedProxies              []string `json:"trusted_proxies"`
	MaskLogIPs                  bool     `json:"mask_log_ips"`
	TransportDefaultMode        string   `json:"transport_default_mode"`
	TransportDisabledClients    []string `json:"transport_disabled_clients"`
	SearchMaxConcurrency        int      `json:"search_max_concurrency"`
	SearchUpstreamTimeoutMS     int      `json:"search_upstream_timeout_ms"`
	SearchGracePeriodMS         int      `json:"search_grace_period_ms"`
	SearchTotalTimeoutMS        int      `json:"search_total_timeout_ms"`
	SearchCacheTTLSeconds       int      `json:"search_cache_ttl_seconds"`
	SearchMaxResultsPerUpstream int      `json:"search_max_results_per_upstream"`
	SearchBackgroundCompletion  bool     `json:"search_background_completion"`
	SearchDeduplication         bool     `json:"search_deduplication"`
	SearchFullLibraryScan       bool     `json:"search_full_library_scan"`
	SchedulerDefaultMode        string   `json:"scheduler_default_mode"`
	OIDCEnabled                 bool     `json:"oidc_enabled"`
	OIDCProviderName            string   `json:"oidc_provider_name"`
	OIDCIssuer                  string   `json:"oidc_issuer"`
	OIDCClientID                string   `json:"oidc_client_id"`
	OIDCHasClientSecret         bool     `json:"oidc_has_client_secret"`
	OIDCTokenAuthMethod         string   `json:"oidc_token_auth_method"`
	OIDCScopes                  string   `json:"oidc_scopes"`
	OIDCRedirectURI             string   `json:"oidc_redirect_uri"`
	OIDCEffectiveRedirectURI    string   `json:"oidc_effective_redirect_uri,omitempty"`
	OIDCBackchannelLogoutURI    string   `json:"oidc_backchannel_logout_uri,omitempty"`
}

type sseTicketEntry struct {
	userID    string
	expiresAt time.Time
}

// Handler serves Relay's /api/v1/* REST & SSE endpoints and the embedded SPA.
type Handler struct {
	deps Deps

	settingsWriteMu  sync.Mutex
	settingsMu       sync.RWMutex
	settings         SystemSettings
	oidcClientSecret string // decrypted runtime secret; never serialized to JSON

	sseTicketsMu sync.Mutex
	sseTickets   map[string]sseTicketEntry
}

type authCtxKey struct{}

type authContext struct {
	User     *storage.User
	Token    *storage.UserToken
	RawToken string
}

type apiErrorResponse struct {
	Error string `json:"error"`
	Code  string `json:"code,omitempty"`
}

// NewHandler constructs an API Handler and loads any persisted runtime setting overrides
// from system_settings.
func NewHandler(deps Deps) *Handler {
	if deps.Config == nil {
		deps.Config = config.Default()
	}
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	if deps.StartedAt.IsZero() {
		deps.StartedAt = time.Now().UTC()
	}
	if deps.Library == nil && deps.Store != nil {
		deps.Library = library.NewService(deps.Store, deps.Accounts, deps.UpstreamClient, metadata.NewMapper(deps.Store), deps.Cache, "", deps.Logger)
	}
	if deps.UserState == nil && deps.Store != nil {
		deps.UserState = userstate.NewService(deps.Store, userstate.ConfigFromApp(deps.Config.UserState), deps.Logger)
	}

	trusted := make([]string, len(deps.Config.Security.TrustedProxies))
	copy(trusted, deps.Config.Security.TrustedProxies)

	serverName := strings.TrimSpace(deps.Config.Server.ServerName)
	if serverName == "" {
		serverName = "Relay"
	}

	defaultTransportMode := strings.ToLower(strings.TrimSpace(deps.Config.Transport.DefaultMode))
	if norm, ok := transport.NormalizePolicyMode(defaultTransportMode, false); ok {
		defaultTransportMode = norm
	} else {
		defaultTransportMode = transport.PolicyAuto
	}
	disabledClients := make([]string, len(deps.Config.Transport.DisabledClients))
	copy(disabledClients, deps.Config.Transport.DisabledClients)


	defaultSchedulerMode := "balanced"
	if norm, ok := normalizeSchedulerDefaultMode(deps.Config.Scheduler.Mode); ok {
		defaultSchedulerMode = norm
	}

	searchPol := search.PolicyFromConfig(deps.Config.Search)
	oidcProviderName := strings.TrimSpace(deps.Config.OIDC.ProviderName)
	if oidcProviderName == "" {
		oidcProviderName = "Identity"
	}
	oidcIssuer := strings.TrimRight(strings.TrimSpace(deps.Config.OIDC.Issuer), "/")
	if oidcIssuer == "" {
		oidcIssuer = "https://auth.ggto.de"
	}
	oidcAuthMethod := strings.ToLower(strings.TrimSpace(deps.Config.OIDC.TokenAuthMethod))
	if oidcAuthMethod == "" {
		oidcAuthMethod = "client_secret_basic"
	}
	oidcScopes := strings.TrimSpace(deps.Config.OIDC.Scopes)
	if oidcScopes == "" {
		oidcScopes = "openid profile email"
	}
	initialOIDCSecret := strings.TrimSpace(deps.Config.OIDC.ClientSecret)

	h := &Handler{
		deps: deps,
		settings: SystemSettings{
			PublicURL:                   strings.TrimRight(strings.TrimSpace(deps.Config.Server.PublicURL), "/"),
			ServerName:                  serverName,
			TrustedProxies:              trusted,
			MaskLogIPs:                  deps.Config.Security.MaskLogIPs,
			TransportDefaultMode:        defaultTransportMode,
			TransportDisabledClients:    disabledClients,
			SearchMaxConcurrency:        searchPol.MaxConcurrency,
			SearchUpstreamTimeoutMS:     searchPol.UpstreamTimeoutMS,
			SearchGracePeriodMS:         searchPol.GracePeriodMS,
			SearchTotalTimeoutMS:        searchPol.TotalTimeoutMS,
			SearchCacheTTLSeconds:       searchPol.CacheTTLSeconds,
			SearchMaxResultsPerUpstream: searchPol.MaxResultsPerUpstream,
			SearchBackgroundCompletion:  searchPol.BackgroundCompletion,
			SearchDeduplication:         searchPol.Deduplication,
			SearchFullLibraryScan:       searchPol.FullLibraryScan,
			SchedulerDefaultMode:        defaultSchedulerMode,
			OIDCEnabled:                 deps.Config.OIDC.Enabled,
			OIDCProviderName:            oidcProviderName,
			OIDCIssuer:                  oidcIssuer,
			OIDCClientID:                strings.TrimSpace(deps.Config.OIDC.ClientID),
			OIDCHasClientSecret:         initialOIDCSecret != "",
			OIDCTokenAuthMethod:         oidcAuthMethod,
			OIDCScopes:                  oidcScopes,
			OIDCRedirectURI:             strings.TrimSpace(deps.Config.OIDC.RedirectURI),
		},
		oidcClientSecret: initialOIDCSecret,
		sseTickets:       make(map[string]sseTicketEntry),
	}

	h.loadPersistedSettings()
	if h.deps.OIDC == nil && deps.Store != nil && deps.Cipher != nil && deps.Auth != nil {
		h.deps.OIDC = oidc.NewService(deps.Store, deps.Cipher, deps.Auth, h.currentOIDCRuntimeConfig())
	} else if h.deps.OIDC != nil {
		if err := h.deps.OIDC.UpdateConfig(h.currentOIDCRuntimeConfig()); err != nil {
			h.deps.Logger.Warn("apply initial OIDC config failed", "err", err)
		}
	}
	if h.deps.Transport == nil && deps.Store != nil && deps.UpstreamClient != nil {
		h.deps.Transport = transport.NewManager(deps.Store, deps.UpstreamClient, deps.Config.Transport, h.CurrentTransportPolicy, deps.Logger)
	}
	return h
}

// SetTransportManager injects a shared Transport Manager after Handler construction.
func (h *Handler) SetTransportManager(tm *transport.Manager) {
	if h != nil {
		h.deps.Transport = tm
	}
}

// SetFederationService injects a shared Federation Service (used for live Search Diagnostics).
func (h *Handler) SetFederationService(fed *federation.Service) {
	if h != nil {
		h.deps.Federation = fed
	}
}

// CurrentTransportPolicy returns the live global transport default mode and disabled clients list.
func (h *Handler) CurrentTransportPolicy() transport.RuntimePolicy {
	s := h.CurrentSettings()
	return transport.RuntimePolicy{
		DefaultMode:     s.TransportDefaultMode,
		DisabledClients: s.TransportDisabledClients,
	}
}

// CurrentSearchPolicy returns the live runtime federated search policy.
func (h *Handler) CurrentSearchPolicy() search.Policy {
	s := h.CurrentSettings()
	return search.NormalizePolicy(search.Policy{
		Mode:                  "federated",
		MaxConcurrency:        s.SearchMaxConcurrency,
		UpstreamTimeoutMS:     s.SearchUpstreamTimeoutMS,
		GracePeriodMS:         s.SearchGracePeriodMS,
		TotalTimeoutMS:        s.SearchTotalTimeoutMS,
		CacheTTLSeconds:       s.SearchCacheTTLSeconds,
		MaxResultsPerUpstream: s.SearchMaxResultsPerUpstream,
		BackgroundCompletion:  s.SearchBackgroundCompletion,
		Deduplication:         s.SearchDeduplication,
		FullLibraryScan:       s.SearchFullLibraryScan,
	})
}

// CurrentFullLibraryScan reports whether automatic periodic library scanning is enabled.
func (h *Handler) CurrentFullLibraryScan() bool {
	return h.CurrentSettings().SearchFullLibraryScan
}

// CurrentSchedulerMode returns the live default playback scheduler policy mode.
func (h *Handler) CurrentSchedulerMode() string {
	mode := h.CurrentSettings().SchedulerDefaultMode
	if norm, ok := normalizeSchedulerDefaultMode(mode); ok {
		return norm
	}
	return "balanced"
}

func (h *Handler) loadPersistedSettings() {
	if h.deps.Store == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	h.settingsMu.Lock()
	defer h.settingsMu.Unlock()

	if raw, err := h.deps.Store.GetSetting(ctx, settingKeyServerName); err == nil {
		var v string
		if json.Unmarshal([]byte(raw), &v) == nil && strings.TrimSpace(v) != "" {
			h.settings.ServerName = strings.TrimSpace(v)
		}
	}
	if raw, err := h.deps.Store.GetSetting(ctx, settingKeyPublicURL); err == nil {
		var v string
		if json.Unmarshal([]byte(raw), &v) == nil {
			h.settings.PublicURL = strings.TrimRight(strings.TrimSpace(v), "/")
		}
	}
	if raw, err := h.deps.Store.GetSetting(ctx, settingKeyTrustedProxies); err == nil {
		var v []string
		if json.Unmarshal([]byte(raw), &v) == nil {
			if v == nil {
				v = []string{}
			}
			if h.deps.IPResolver != nil {
				if err := h.deps.IPResolver.UpdateTrustedProxies(v); err != nil {
					h.deps.Logger.Warn("failed to apply persisted trusted_proxies", "err", err)
				} else {
					h.settings.TrustedProxies = v
				}
			} else {
				h.settings.TrustedProxies = v
			}
		}
	}
	if raw, err := h.deps.Store.GetSetting(ctx, settingKeyMaskLogIPs); err == nil {
		var v bool
		if json.Unmarshal([]byte(raw), &v) == nil {
			h.settings.MaskLogIPs = v
		}
	}
	if raw, err := h.deps.Store.GetSetting(ctx, settingKeyTransportDefaultMode); err == nil {
		var v string
		if json.Unmarshal([]byte(raw), &v) == nil {
			if norm, ok := transport.NormalizePolicyMode(v, false); ok {
				h.settings.TransportDefaultMode = norm
			}
		}
	}
	if raw, err := h.deps.Store.GetSetting(ctx, settingKeyTransportDisabledClients); err == nil {
		var v []string
		if json.Unmarshal([]byte(raw), &v) == nil {
			if v == nil {
				v = []string{}
			}
			h.settings.TransportDisabledClients = v
		}
	}
	if raw, err := h.deps.Store.GetSetting(ctx, settingKeySearchMaxConcurrency); err == nil {
		var v int
		if json.Unmarshal([]byte(raw), &v) == nil && v >= 1 && v <= 32 {
			h.settings.SearchMaxConcurrency = v
		}
	}
	if raw, err := h.deps.Store.GetSetting(ctx, settingKeySearchUpstreamTimeoutMS); err == nil {
		var v int
		if json.Unmarshal([]byte(raw), &v) == nil && v >= 500 && v <= 30000 {
			h.settings.SearchUpstreamTimeoutMS = v
		}
	}
	if raw, err := h.deps.Store.GetSetting(ctx, settingKeySearchGracePeriodMS); err == nil {
		var v int
		if json.Unmarshal([]byte(raw), &v) == nil && v >= 0 && v <= 10000 {
			h.settings.SearchGracePeriodMS = v
		}
	}
	if raw, err := h.deps.Store.GetSetting(ctx, settingKeySearchTotalTimeoutMS); err == nil {
		var v int
		if json.Unmarshal([]byte(raw), &v) == nil && v >= 1000 && v <= 30000 {
			h.settings.SearchTotalTimeoutMS = v
		}
	}
	if raw, err := h.deps.Store.GetSetting(ctx, settingKeySearchCacheTTLSeconds); err == nil {
		var v int
		if json.Unmarshal([]byte(raw), &v) == nil && v >= 0 && v <= 600 {
			h.settings.SearchCacheTTLSeconds = v
		}
	}
	if raw, err := h.deps.Store.GetSetting(ctx, settingKeySearchMaxResultsPerUp); err == nil {
		var v int
		if json.Unmarshal([]byte(raw), &v) == nil && v >= 10 && v <= 200 {
			h.settings.SearchMaxResultsPerUpstream = v
		}
	}
	if raw, err := h.deps.Store.GetSetting(ctx, settingKeySearchBgCompletion); err == nil {
		var v bool
		if json.Unmarshal([]byte(raw), &v) == nil {
			h.settings.SearchBackgroundCompletion = v
		}
	}
	if raw, err := h.deps.Store.GetSetting(ctx, settingKeySearchDeduplication); err == nil {
		var v bool
		if json.Unmarshal([]byte(raw), &v) == nil {
			h.settings.SearchDeduplication = v
		}
	}
	if raw, err := h.deps.Store.GetSetting(ctx, settingKeySearchFullLibraryScan); err == nil {
		var v bool
		if json.Unmarshal([]byte(raw), &v) == nil {
			h.settings.SearchFullLibraryScan = v
		}
	}
	if raw, err := h.deps.Store.GetSetting(ctx, settingKeySchedulerDefaultMode); err == nil {
		var v string
		if json.Unmarshal([]byte(raw), &v) == nil {
			if norm, ok := normalizeSchedulerDefaultMode(v); ok {
				h.settings.SchedulerDefaultMode = norm
			}
		}
	}
	if raw, err := h.deps.Store.GetSetting(ctx, settingKeyOIDCEnabled); err == nil {
		var v bool
		if json.Unmarshal([]byte(raw), &v) == nil {
			h.settings.OIDCEnabled = v
		}
	}
	if raw, err := h.deps.Store.GetSetting(ctx, settingKeyOIDCProviderName); err == nil {
		var v string
		if json.Unmarshal([]byte(raw), &v) == nil && strings.TrimSpace(v) != "" {
			h.settings.OIDCProviderName = strings.TrimSpace(v)
		}
	}
	if raw, err := h.deps.Store.GetSetting(ctx, settingKeyOIDCIssuer); err == nil {
		var v string
		if json.Unmarshal([]byte(raw), &v) == nil && strings.TrimSpace(v) != "" {
			h.settings.OIDCIssuer = strings.TrimRight(strings.TrimSpace(v), "/")
		}
	}
	if raw, err := h.deps.Store.GetSetting(ctx, settingKeyOIDCClientID); err == nil {
		var v string
		if json.Unmarshal([]byte(raw), &v) == nil {
			h.settings.OIDCClientID = strings.TrimSpace(v)
		}
	}
	if raw, err := h.deps.Store.GetSetting(ctx, settingKeyOIDCClientSecretEnc); err == nil {
		var enc string
		if json.Unmarshal([]byte(raw), &enc) == nil {
			if enc == "" {
				h.oidcClientSecret = ""
				h.settings.OIDCHasClientSecret = false
			} else if h.deps.Cipher != nil {
				if plain, decErr := h.deps.Cipher.Decrypt(enc); decErr == nil {
					h.oidcClientSecret = strings.TrimSpace(plain)
					h.settings.OIDCHasClientSecret = h.oidcClientSecret != ""
				} else {
					h.deps.Logger.Warn("failed to decrypt persisted oidc client secret", "err", decErr)
				}
			}
		}
	}
	if raw, err := h.deps.Store.GetSetting(ctx, settingKeyOIDCTokenAuthMethod); err == nil {
		var v string
		if json.Unmarshal([]byte(raw), &v) == nil {
			if norm, err := oidc.ValidateTokenAuthMethod(v); err == nil {
				h.settings.OIDCTokenAuthMethod = norm
			}
		}
	}
	if raw, err := h.deps.Store.GetSetting(ctx, settingKeyOIDCScopes); err == nil {
		var v string
		if json.Unmarshal([]byte(raw), &v) == nil {
			if norm, err := oidc.NormalizeScopes(v); err == nil {
				h.settings.OIDCScopes = norm
			}
		}
	}
	if raw, err := h.deps.Store.GetSetting(ctx, settingKeyOIDCRedirectURI); err == nil {
		var v string
		if json.Unmarshal([]byte(raw), &v) == nil {
			h.settings.OIDCRedirectURI = strings.TrimSpace(v)
		}
	}
}

func (h *Handler) currentOIDCRuntimeConfig() oidc.RuntimeConfig {
	h.settingsMu.RLock()
	defer h.settingsMu.RUnlock()
	return oidc.RuntimeConfig{
		Enabled:         h.settings.OIDCEnabled,
		ProviderName:    h.settings.OIDCProviderName,
		Issuer:          h.settings.OIDCIssuer,
		ClientID:        h.settings.OIDCClientID,
		ClientSecret:    h.oidcClientSecret,
		TokenAuthMethod: h.settings.OIDCTokenAuthMethod,
		Scopes:          h.settings.OIDCScopes,
		RedirectURI:     h.settings.OIDCRedirectURI,
		HTTPTimeout:     h.deps.Config.OIDC.HTTPTimeout,
		StateTTL:        h.deps.Config.OIDC.StateTTL,
		ExchangeTTL:     h.deps.Config.OIDC.ExchangeTTL,
	}
}

// CurrentSettings returns a concurrency-safe copy of the active runtime gateway settings.
func (h *Handler) CurrentSettings() SystemSettings {
	h.settingsMu.RLock()
	defer h.settingsMu.RUnlock()

	proxies := make([]string, len(h.settings.TrustedProxies))
	copy(proxies, h.settings.TrustedProxies)
	disabled := make([]string, len(h.settings.TransportDisabledClients))
	copy(disabled, h.settings.TransportDisabledClients)

	return SystemSettings{
		PublicURL:                   h.settings.PublicURL,
		ServerName:                  h.settings.ServerName,
		TrustedProxies:              proxies,
		MaskLogIPs:                  h.settings.MaskLogIPs,
		TransportDefaultMode:        h.settings.TransportDefaultMode,
		TransportDisabledClients:    disabled,
		SearchMaxConcurrency:        h.settings.SearchMaxConcurrency,
		SearchUpstreamTimeoutMS:     h.settings.SearchUpstreamTimeoutMS,
		SearchGracePeriodMS:         h.settings.SearchGracePeriodMS,
		SearchTotalTimeoutMS:        h.settings.SearchTotalTimeoutMS,
		SearchCacheTTLSeconds:       h.settings.SearchCacheTTLSeconds,
		SearchMaxResultsPerUpstream: h.settings.SearchMaxResultsPerUpstream,
		SearchBackgroundCompletion:  h.settings.SearchBackgroundCompletion,
		SearchDeduplication:         h.settings.SearchDeduplication,
		SearchFullLibraryScan:       h.settings.SearchFullLibraryScan,
		SchedulerDefaultMode:        h.settings.SchedulerDefaultMode,
		OIDCEnabled:                 h.settings.OIDCEnabled,
		OIDCProviderName:            h.settings.OIDCProviderName,
		OIDCIssuer:                  h.settings.OIDCIssuer,
		OIDCClientID:                h.settings.OIDCClientID,
		OIDCHasClientSecret:         h.settings.OIDCHasClientSecret,
		OIDCTokenAuthMethod:         h.settings.OIDCTokenAuthMethod,
		OIDCScopes:                  h.settings.OIDCScopes,
		OIDCRedirectURI:             h.settings.OIDCRedirectURI,
	}
}

// RegisterRoutes mounts all /api/v1/* endpoints onto r.
func (h *Handler) RegisterRoutes(r chi.Router) {
	r.Route("/api/v1", func(r chi.Router) {
		r.Use(securityHeadersMiddleware)

		// Public bootstrap and authentication endpoints
		r.Get("/setup/status", h.handleSetupStatus)
		r.Post("/setup/admin", h.handleSetupAdmin)
		r.Post("/auth/login", h.handleLogin)

		// Public OpenID Connect (Identity) endpoints
		r.Get("/auth/oidc/options", h.handleOIDCOptions)
		r.Get("/auth/oidc/login", h.handleOIDCLogin)
		r.Get("/auth/oidc/bind/authorize", h.handleOIDCBindAuthorize)
		r.Get("/auth/oidc/callback", h.handleOIDCCallback)
		r.Post("/auth/oidc/exchange", h.handleOIDCExchange)
		r.Post("/auth/oidc/backchannel-logout", h.handleOIDCBackchannelLogout)

		// Authenticated endpoints (admin or regular user)
		r.Group(func(r chi.Router) {
			r.Use(h.requireAuth)

			r.Post("/auth/logout", h.handleLogout)
			r.Get("/auth/me", h.handleAuthMe)

			// Self-service Account Portal (strictly scoped to authenticated user)
			r.Get("/account/summary", h.handleAccountSummary)
			r.Post("/account/sessions/{id}/terminate", h.handleAccountTerminateSession)
			r.Post("/account/password", h.handleAccountChangePassword)
			r.Get("/account/oidc", h.handleAccountGetOIDC)
			r.Post("/account/oidc/bind/start", h.handleAccountStartOIDCBind)
			r.Post("/account/oidc/bind/complete", h.handleAccountCompleteOIDCBind)
			r.Delete("/account/oidc/{id}", h.handleAccountDeleteOIDC)
			r.Get("/account/watch-history", h.handleAccountListWatchHistory)
			r.Put("/account/watch-history/{itemId}/played", h.handleAccountSetWatchPlayed)
			r.Put("/account/watch-history/{itemId}/favorite", h.handleAccountSetWatchFavorite)
			r.Delete("/account/watch-history/{itemId}", h.handleAccountDeleteWatchHistory)
			r.Get("/account/watch-history/{itemId}/poster", h.handleAccountWatchHistoryPoster)
		})

		// Admin-only management endpoints (Bearer token only)
		r.Group(func(r chi.Router) {
			r.Use(h.requireAuth)
			r.Use(h.requireAdmin)

			r.Get("/overview", h.handleOverview)
			r.Post("/events/ticket", h.handleCreateEventTicket)

			r.Get("/upstreams", h.handleListUpstreams)
			r.Post("/upstreams", h.handleCreateUpstream)
			r.Put("/upstreams/{id}", h.handleUpdateUpstream)
			r.Put("/upstreams/{id}/roles", h.handleUpdateUpstreamRoles)
			r.Delete("/upstreams/{id}", h.handleDeleteUpstream)
			r.Post("/upstreams/{id}/accounts", h.handleSaveUpstreamAccount)
			r.Post("/upstreams/{id}/test", h.handleTestUpstream)
			r.Post("/upstreams/{id}/transport/test", h.handleTestUpstreamTransport)
			r.Get("/upstreams/{id}/transport/checks", h.handleListUpstreamTransportChecks)
			r.Get("/upstreams/{id}/libraries", h.handleListUpstreamLibraries)
			r.Post("/upstreams/{id}/libraries/discover", h.handleDiscoverUpstreamLibraries)

			r.Get("/libraries", h.handleListVirtualLibraries)
			r.Post("/libraries", h.handleCreateVirtualLibrary)
			r.Put("/libraries/reorder", h.handleReorderVirtualLibraries)
			r.Put("/libraries/mappings", h.handleBatchUpdateLibraryMappings)
			r.Post("/libraries/discover-all", h.handleDiscoverAllLibraries)
			r.Post("/libraries/sync-all", h.handleSyncAllLibraries)
			r.Get("/libraries/media", h.handleListAggregatedMedia)
			r.Post("/libraries/media/{id}/probe", h.handleProbeAggregatedMedia)
			r.Get("/libraries/media/{id}/poster", h.handleGetAggregatedMediaPoster)
			r.Put("/libraries/{id}", h.handleUpdateVirtualLibrary)
			r.Delete("/libraries/{id}", h.handleDeleteVirtualLibrary)
			r.Post("/libraries/{id}/sync", h.handleSyncVirtualLibrary)

			r.Get("/users", h.handleListUsers)
			r.Post("/users", h.handleCreateUser)
			r.Put("/users/{id}", h.handleUpdateUser)
			r.Post("/users/{id}/revoke-tokens", h.handleRevokeUserTokens)
			r.Delete("/users/{id}/oidc", h.handleAdminUnbindUserOIDC)
			r.Put("/users/{id}/permissions", h.handlePutUserPermission)
			r.Delete("/users/{id}/permissions/{upstreamId}", h.handleDeleteUserPermission)
			r.Get("/users/{id}/watch-history", h.handleAdminListUserWatchHistory)
			r.Put("/users/{id}/watch-history/{itemId}/played", h.handleAdminSetUserWatchPlayed)
			r.Put("/users/{id}/watch-history/{itemId}/favorite", h.handleAdminSetUserWatchFavorite)
			r.Delete("/users/{id}/watch-history/{itemId}", h.handleAdminDeleteUserWatchHistory)
			r.Get("/users/{id}/watch-history/{itemId}/poster", h.handleAdminUserWatchHistoryPoster)

			r.Get("/devices", h.handleListDevices)
			r.Put("/devices/{id}/block", h.handleBlockDevice)

			r.Get("/sessions", h.handleListSessions)
			r.Post("/sessions/{id}/terminate", h.handleTerminateSession)

			r.Get("/logs", h.handleListLogs)

			r.Get("/settings", h.handleGetSettings)
			r.Put("/settings", h.handleUpdateSettings)
			r.Post("/settings/oidc/test", h.handleTestOIDCSettings)
			r.Post("/search/diagnose", h.handleDiagnoseSearch)
		})

		// Admin-only SSE endpoint (accepts Authorization: Bearer header or single-use ?ticket=).
		// Long-lived web Bearer tokens are never accepted in query strings.
		r.Group(func(r chi.Router) {
			r.Use(h.requireSSEAuth)
			r.Use(h.requireAdmin)

			r.Get("/events", h.handleEvents)
		})
	})
}

func securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setSecurityHeaders(w)
		next.ServeHTTP(w, r)
	})
}

func setSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
}

func (h *Handler) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawToken := extractBearerToken(r)
		if rawToken == "" {
			writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		h.authenticateBearer(w, r, rawToken, next)
	})
}

func (h *Handler) requireSSEAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if authHeader := strings.TrimSpace(r.Header.Get("Authorization")); authHeader != "" {
			rawToken := extractBearerToken(r)
			if rawToken == "" {
				writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
				return
			}
			h.authenticateBearer(w, r, rawToken, next)
			return
		}

		ticket := strings.TrimSpace(r.URL.Query().Get("ticket"))
		if ticket == "" {
			writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}

		userID, ok := h.redeemSSETicket(ticket)
		if !ok {
			writeError(w, http.StatusUnauthorized, "invalid_ticket", "invalid or expired event stream ticket")
			return
		}

		user, err := h.deps.Store.GetUserByID(r.Context(), userID)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				writeError(w, http.StatusUnauthorized, "invalid_ticket", "invalid or expired event stream ticket")
				return
			}
			h.deps.Logger.Error("lookup user for SSE ticket failed", "user_id", userID, "err", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "authentication verification failed")
			return
		}

		if !user.Enabled {
			writeError(w, http.StatusForbidden, "user_disabled", "user account is disabled")
			return
		}
		if user.ExpiresAt != nil && !user.ExpiresAt.After(time.Now().UTC()) {
			writeError(w, http.StatusForbidden, "user_expired", "user account has expired")
			return
		}

		ctx := context.WithValue(r.Context(), authCtxKey{}, authContext{
			User: user,
		})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (h *Handler) authenticateBearer(w http.ResponseWriter, r *http.Request, rawToken string, next http.Handler) {
	tok, user, err := h.deps.Auth.ValidateToken(r.Context(), rawToken)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrUserDisabled):
			writeError(w, http.StatusForbidden, "user_disabled", "user account is disabled")
		case errors.Is(err, auth.ErrUserExpired):
			writeError(w, http.StatusForbidden, "user_expired", "user account has expired")
		case errors.Is(err, auth.ErrInvalidToken):
			writeError(w, http.StatusUnauthorized, "invalid_token", "invalid or expired token")
		default:
			h.deps.Logger.Error("validate auth token failed", "err", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "authentication verification failed")
		}
		return
	}

	if tok.TokenType != "web" {
		writeError(w, http.StatusUnauthorized, "invalid_token", "web session token required")
		return
	}

	// API authentication relies exclusively on explicit Authorization: Bearer headers (never
	// ambient cookies), which already prevents cross-site ambient-cookie CSRF attacks.
	// Whenever a client (such as the embedded SPA) supplies X-CSRF-Token on a state-changing
	// request, verify its HMAC binding to the active Bearer token as defense-in-depth without
	// breaking Bearer-only CLI/API clients.
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
		if csrf := strings.TrimSpace(r.Header.Get("X-CSRF-Token")); csrf != "" {
			if !auth.VerifyCSRF(rawToken, csrf) {
				writeError(w, http.StatusForbidden, "invalid_csrf", "invalid CSRF token")
				return
			}
		}
	}

	ctx := context.WithValue(r.Context(), authCtxKey{}, authContext{
		User:     user,
		Token:    tok,
		RawToken: rawToken,
	})
	next.ServeHTTP(w, r.WithContext(ctx))
}

func (h *Handler) issueSSETicket(userID string) (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generate SSE ticket: %w", err)
	}
	ticket := hex.EncodeToString(raw)
	now := time.Now().UTC()

	h.sseTicketsMu.Lock()
	defer h.sseTicketsMu.Unlock()

	if h.sseTickets == nil {
		h.sseTickets = make(map[string]sseTicketEntry)
	}
	h.pruneExpiredSSETicketsLocked(now)

	if len(h.sseTickets) >= maxPendingSSETickets {
		var oldestKey string
		var oldestExp time.Time
		for k, v := range h.sseTickets {
			if oldestKey == "" || v.expiresAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = v.expiresAt
			}
		}
		if oldestKey != "" {
			delete(h.sseTickets, oldestKey)
		}
	}

	h.sseTickets[ticket] = sseTicketEntry{
		userID:    userID,
		expiresAt: now.Add(sseTicketTTL),
	}
	return ticket, nil
}

func (h *Handler) redeemSSETicket(ticket string) (string, bool) {
	ticket = strings.TrimSpace(ticket)
	if ticket == "" {
		return "", false
	}
	now := time.Now().UTC()

	h.sseTicketsMu.Lock()
	defer h.sseTicketsMu.Unlock()

	if h.sseTickets == nil {
		return "", false
	}
	entry, ok := h.sseTickets[ticket]
	if ok {
		delete(h.sseTickets, ticket)
	}
	h.pruneExpiredSSETicketsLocked(now)

	if !ok || !entry.expiresAt.After(now) {
		return "", false
	}
	return entry.userID, true
}

func (h *Handler) revokeSSETicketsForUser(userID string) {
	if userID == "" {
		return
	}
	now := time.Now().UTC()

	h.sseTicketsMu.Lock()
	defer h.sseTicketsMu.Unlock()

	for k, v := range h.sseTickets {
		if v.userID == userID || !v.expiresAt.After(now) {
			delete(h.sseTickets, k)
		}
	}
}

func (h *Handler) pruneExpiredSSETicketsLocked(now time.Time) {
	for k, v := range h.sseTickets {
		if !v.expiresAt.After(now) {
			delete(h.sseTickets, k)
		}
	}
}

func (h *Handler) requireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ac, ok := authFromContext(r.Context())
		if !ok || ac.User == nil {
			writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		if ac.User.Role != "admin" {
			writeError(w, http.StatusForbidden, "forbidden", "administrator role required")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func authFromContext(ctx context.Context) (authContext, bool) {
	ac, ok := ctx.Value(authCtxKey{}).(authContext)
	return ac, ok
}

func extractBearerToken(r *http.Request) string {
	header := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(header) < 7 {
		return ""
	}
	if !strings.EqualFold(header[:7], "Bearer ") {
		return ""
	}
	return strings.TrimSpace(header[7:])
}

func (h *Handler) resolveClientIP(r *http.Request) clientip.Info {
	info := clientip.FromContext(r.Context())
	if info.ClientRealIP != "" || info.RelayInboundIP != "" {
		return info
	}
	if h.deps.IPResolver != nil {
		return h.deps.IPResolver.Resolve(r)
	}
	ip := strings.TrimSpace(r.RemoteAddr)
	if host, _, err := net.SplitHostPort(ip); err == nil {
		ip = host
	}
	proto := "http"
	if r.TLS != nil {
		proto = "https"
	}
	return clientip.Info{
		ClientRealIP:   ip,
		RelayInboundIP: ip,
		Proto:          proto,
	}
}

func (h *Handler) resolvePublicEndpoints(r *http.Request) (publicURL string, embyEndpoint string) {
	s := h.CurrentSettings()
	base := strings.TrimRight(strings.TrimSpace(s.PublicURL), "/")
	if base == "" && r != nil && strings.TrimSpace(r.Host) != "" {
		proto := h.resolveClientIP(r).Proto
		if proto != "http" && proto != "https" {
			proto = "http"
			if r.TLS != nil {
				proto = "https"
			}
		}
		base = fmt.Sprintf("%s://%s", proto, strings.TrimSpace(r.Host))
	}
	return base, base
}

func (h *Handler) recordAudit(ctx context.Context, category, level, actorUserID, upstreamID, clientIP, action, msg string, details map[string]any) {
	if h.deps.Store == nil {
		return
	}

	loggedIP := strings.TrimSpace(clientIP)
	if loggedIP != "" && h.CurrentSettings().MaskLogIPs {
		if masked := clientip.MaskIP(loggedIP); masked != "" {
			loggedIP = masked
		}
	}

	detailsJSON := "{}"
	if len(details) > 0 {
		if encoded, err := json.Marshal(details); err == nil {
			detailsJSON = string(encoded)
		}
	}

	entry := &storage.AuditLog{
		Category:       category,
		Level:          level,
		ActorUserID:    actorUserID,
		UpstreamID:     upstreamID,
		ClientIPMasked: loggedIP,
		Action:         action,
		Message:        msg,
		DetailsJSON:    detailsJSON,
	}
	if err := h.deps.Store.InsertAuditLog(ctx, entry); err != nil {
		h.deps.Logger.Warn("failed to insert audit log", "action", action, "err", err)
	}
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "body_too_large", "request body exceeds maximum allowed size")
			return err
		}
		if errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, "invalid_json", "request body must not be empty")
			return err
		}
		writeError(w, http.StatusBadRequest, "invalid_json", "invalid JSON request body")
		return err
	}
	// Reject trailing garbage after the first JSON value.
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		writeError(w, http.StatusBadRequest, "invalid_json", "request body must contain a single JSON object")
		return errors.New("trailing JSON data")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if payload == nil {
		return
	}
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, apiErrorResponse{
		Error: message,
		Code:  code,
	})
}

func isUniqueConstraintErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") || strings.Contains(msg, "unique constraint")
}

func isValidAuthMode(mode string) bool {
	switch mode {
	case "personal", "user_binding", "authorized_shared":
		return true
	default:
		return false
	}
}

func isValidRole(role string) bool {
	return role == "admin" || role == "user"
}

func normalizeSchedulerDefaultMode(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "balanced", "quality_first", "speed_first", "primary_first":
		return strings.ToLower(strings.TrimSpace(raw)), true
	default:
		return "", false
	}
}

func (h *Handler) sessionHTTPConns(sessionID string) int64 {
	if h.deps.Metrics == nil {
		return 0
	}
	return h.deps.Metrics.SessionHTTPConns(sessionID)
}
