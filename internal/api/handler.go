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
	"relay/internal/library"
	"relay/internal/metadata"
	"relay/internal/metrics"
	"relay/internal/quota"
	"relay/internal/session"
	"relay/internal/storage"
	"relay/internal/transport"
	"relay/internal/upstream"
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
)

// Deps holds all runtime dependencies required by the management and portal HTTP API.
type Deps struct {
	Config         *config.Config
	Store          *storage.Store
	Auth           *auth.Service
	Accounts       *account.Service
	Devices        *device.Manager
	Quota          *quota.Manager
	Sessions       *session.Manager
	UpstreamClient *upstream.Client
	IPResolver     *clientip.Resolver
	Metrics        *metrics.Collector
	Library        *library.Service
	Transport      *transport.Manager
	Cache          *cache.Cache
	StartedAt      time.Time
	Logger         *slog.Logger
}

// SystemSettings represents live runtime gateway settings persisted in system_settings.
type SystemSettings struct {
	PublicURL                string   `json:"public_url"`
	ServerName               string   `json:"server_name"`
	TrustedProxies           []string `json:"trusted_proxies"`
	MaskLogIPs               bool     `json:"mask_log_ips"`
	TransportDefaultMode     string   `json:"transport_default_mode"`
	TransportDisabledClients []string `json:"transport_disabled_clients"`
}

type sseTicketEntry struct {
	userID    string
	expiresAt time.Time
}

// Handler serves Relay's /api/v1/* REST & SSE endpoints and the embedded SPA.
type Handler struct {
	deps Deps

	settingsWriteMu sync.Mutex
	settingsMu      sync.RWMutex
	settings        SystemSettings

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

	trusted := make([]string, len(deps.Config.Security.TrustedProxies))
	copy(trusted, deps.Config.Security.TrustedProxies)

	serverName := strings.TrimSpace(deps.Config.Server.ServerName)
	if serverName == "" {
		serverName = "Relay Gateway"
	}

	defaultTransportMode := strings.ToLower(strings.TrimSpace(deps.Config.Transport.DefaultMode))
	if defaultTransportMode == "" {
		defaultTransportMode = transport.PolicyAuto
	}
	disabledClients := make([]string, len(deps.Config.Transport.DisabledClients))
	copy(disabledClients, deps.Config.Transport.DisabledClients)

	h := &Handler{
		deps: deps,
		settings: SystemSettings{
			PublicURL:                strings.TrimRight(strings.TrimSpace(deps.Config.Server.PublicURL), "/"),
			ServerName:               serverName,
			TrustedProxies:           trusted,
			MaskLogIPs:               deps.Config.Security.MaskLogIPs,
			TransportDefaultMode:     defaultTransportMode,
			TransportDisabledClients: disabledClients,
		},
		sseTickets: make(map[string]sseTicketEntry),
	}

	h.loadPersistedSettings()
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

// CurrentTransportPolicy returns the live global transport default mode and disabled clients list.
func (h *Handler) CurrentTransportPolicy() transport.RuntimePolicy {
	s := h.CurrentSettings()
	return transport.RuntimePolicy{
		DefaultMode:     s.TransportDefaultMode,
		DisabledClients: s.TransportDisabledClients,
	}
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
		PublicURL:                h.settings.PublicURL,
		ServerName:               h.settings.ServerName,
		TrustedProxies:           proxies,
		MaskLogIPs:               h.settings.MaskLogIPs,
		TransportDefaultMode:     h.settings.TransportDefaultMode,
		TransportDisabledClients: disabled,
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

		// Authenticated endpoints (admin or regular user)
		r.Group(func(r chi.Router) {
			r.Use(h.requireAuth)

			r.Post("/auth/logout", h.handleLogout)
			r.Get("/auth/me", h.handleAuthMe)

			// Self-service Account Portal (strictly scoped to authenticated user)
			r.Get("/account/summary", h.handleAccountSummary)
			r.Post("/account/sessions/{id}/terminate", h.handleAccountTerminateSession)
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
			r.Put("/users/{id}/permissions", h.handlePutUserPermission)
			r.Delete("/users/{id}/permissions/{upstreamId}", h.handleDeleteUserPermission)

			r.Get("/devices", h.handleListDevices)
			r.Put("/devices/{id}/block", h.handleBlockDevice)

			r.Get("/sessions", h.handleListSessions)
			r.Post("/sessions/{id}/terminate", h.handleTerminateSession)

			r.Get("/logs", h.handleListLogs)

			r.Get("/settings", h.handleGetSettings)
			r.Put("/settings", h.handleUpdateSettings)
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

func (h *Handler) sessionHTTPConns(sessionID string) int64 {
	if h.deps.Metrics == nil {
		return 0
	}
	return h.deps.Metrics.SessionHTTPConns(sessionID)
}
