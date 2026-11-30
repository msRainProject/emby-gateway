package emby

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"relay/internal/auth"
	"relay/internal/clientip"
	"relay/internal/config"
	"relay/internal/device"
	"relay/internal/federation"
	"relay/internal/metadata"
	"relay/internal/proxy"
	"relay/internal/scheduler"
	"relay/internal/session"
	"relay/internal/storage"
	"relay/internal/upstream"
)

const (
	embyCompatVersion              = "4.8.10.0"
	relayProductName               = "Relay Emby Gateway"
	maxRequestBodyBytes            = 1 << 20 // 1 MiB
	ephemeralSessionCleanupTimeout = 2 * time.Second
)

// Deps holds all runtime dependencies required by the Emby REST compatibility Handler.
type Deps struct {
	Store         *storage.Store
	Auth          *auth.Service
	Devices       *device.Manager
	Sessions      *session.Manager
	Federation    *federation.Service
	Proxy         *proxy.Streamer
	ServerID      string
	GetServerName func() string
	GetPublicURL  func() string
	MaskLogIPs    func() bool
	Logger        *slog.Logger
}

// Handler implements Relay's Emby-compatible REST API surface.
type Handler struct {
	deps Deps
}

type embyAuthCtxKey struct{}

type embyAuthContext struct {
	User       *storage.User
	Token      *storage.UserToken
	RawToken   string
	Device     *storage.Device
	ClientAuth ClientAuth
}

type errorBody struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

// NewHandler constructs a new Emby compatibility Handler.
func NewHandler(deps Deps) *Handler {
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	return &Handler{deps: deps}
}

// RegisterRoutes mounts all Phase 1 Emby-compatible public and authenticated endpoints onto r.
// Callers are expected to mount PathNormalizerMiddleware at the top-level router so optional
// /emby prefixes and case-insensitive static segments are canonicalized prior to route matching.
func (h *Handler) RegisterRoutes(r chi.Router) {
	r.Group(func(r chi.Router) {
		r.Use(h.embyAccessLogMiddleware)

		// Public Emby discovery, ping, and authentication endpoints (no auth token required).
		r.Get("/System/Info/Public", h.handleSystemInfoPublic)
		r.Get("/System/Ping", h.handleSystemPing)
		r.Post("/System/Ping", h.handleSystemPing)
		r.Get("/Users/Public", h.handleUsersPublic)
		r.Post("/Users/AuthenticateByName", h.handleAuthenticateByName)

		// Authenticated Emby endpoints.
		r.Group(func(r chi.Router) {
			r.Use(h.requireEmbyAuth)

			r.Get("/System/Info", h.handleSystemInfo)
			r.Post("/Sessions/Logout", h.handleSessionsLogout)
			r.Post("/Sessions/Capabilities/Full", h.handleSessionsCapabilitiesFull)

			r.Get("/Users/Me", h.handleUsersMe)
			r.Get("/Users/{userId}", h.handleUsersByID)

			r.Get("/Users/{userId}/Views", h.handleUserViewsScoped)
			r.Get("/UserViews", h.handleUserViews)

			r.Get("/Users/{userId}/Items", h.handleUserItemsScoped)
			r.Get("/Items", h.handleItems)

			r.Get("/Users/{userId}/Items/Latest", h.handleUserItemsLatest)
			r.Get("/Items/Latest", h.handleItemsLatest)
			r.Get("/Users/{userId}/Items/Resume", h.handleUserItemsResume)
			r.Get("/Items/Resume", h.handleItemsResume)
			r.Get("/Users/{userId}/Items/{itemId}", h.handleUserItemScoped)
			r.Get("/Items/{itemId}", h.handleItem)

			r.Get("/Genres", h.handleGenres)
			r.Get("/Genres/{name}", h.handleGenreByName)
			r.Get("/Users/{userId}/Genres", h.handleUserGenresScoped)
			r.Get("/Users/{userId}/Genres/{name}", h.handleUserGenreByNameScoped)
			r.Get("/Persons", h.handlePersons)
			r.Get("/Persons/{name}", h.handlePersonByName)
			r.Get("/Users/{userId}/Persons", h.handleUserPersonsScoped)
			r.Get("/Users/{userId}/Persons/{name}", h.handleUserPersonByNameScoped)

			r.Get("/Shows/NextUp", h.handleShowsNextUp)
			r.Get("/Users/{userId}/Shows/NextUp", h.handleUserShowsNextUp)
			r.Get("/Shows/{itemId}/Seasons", h.handleShowSeasons)
			r.Get("/Shows/{itemId}/Episodes", h.handleShowEpisodes)

			r.Get("/Search/Hints", h.handleSearchHints)

			r.Get("/Items/{itemId}/PlaybackInfo", h.handlePlaybackInfo)
			r.Post("/Items/{itemId}/PlaybackInfo", h.handlePlaybackInfo)
			r.Get("/Users/{userId}/Items/{itemId}/PlaybackInfo", h.handleUserItemPlaybackInfo)
			r.Post("/Users/{userId}/Items/{itemId}/PlaybackInfo", h.handleUserItemPlaybackInfo)

			r.Get("/Videos/{itemId}/stream", h.handleVideoStream)
			r.Head("/Videos/{itemId}/stream", h.handleVideoStream)
			r.Get("/Videos/{itemId}/stream.{container}", h.handleVideoStream)
			r.Head("/Videos/{itemId}/stream.{container}", h.handleVideoStream)
			r.Get("/Videos/{itemId}/original", h.handleVideoStream)
			r.Head("/Videos/{itemId}/original", h.handleVideoStream)
			r.Get("/Videos/{itemId}/original.{container}", h.handleVideoStream)
			r.Head("/Videos/{itemId}/original.{container}", h.handleVideoStream)
			r.Get("/Videos/{itemId}/universal", h.handleVideoStream)
			r.Head("/Videos/{itemId}/universal", h.handleVideoStream)
			r.Get("/Videos/{itemId}/{mediaSourceId}/stream", h.handleVideoStream)
			r.Head("/Videos/{itemId}/{mediaSourceId}/stream", h.handleVideoStream)
			r.Get("/Videos/{itemId}/{mediaSourceId}/stream.{container}", h.handleVideoStream)
			r.Head("/Videos/{itemId}/{mediaSourceId}/stream.{container}", h.handleVideoStream)
			r.Get("/Videos/{itemId}/{mediaSourceId}/original", h.handleVideoStream)
			r.Head("/Videos/{itemId}/{mediaSourceId}/original", h.handleVideoStream)
			r.Get("/Videos/{itemId}/{mediaSourceId}/original.{container}", h.handleVideoStream)
			r.Head("/Videos/{itemId}/{mediaSourceId}/original.{container}", h.handleVideoStream)
			r.Get("/Items/{itemId}/Download", h.handleDownloadStream)
			r.Head("/Items/{itemId}/Download", h.handleDownloadStream)
			r.Get("/Items/{itemId}/File", h.handleDownloadStream)
			r.Head("/Items/{itemId}/File", h.handleDownloadStream)

			r.Get("/Videos/{itemId}/master.m3u8", h.handleHLSNotImplemented)
			r.Head("/Videos/{itemId}/master.m3u8", h.handleHLSNotImplemented)
			r.Get("/Videos/{itemId}/main.m3u8", h.handleHLSNotImplemented)
			r.Head("/Videos/{itemId}/main.m3u8", h.handleHLSNotImplemented)
			r.Get("/Videos/{itemId}/live.m3u8", h.handleHLSNotImplemented)
			r.Head("/Videos/{itemId}/live.m3u8", h.handleHLSNotImplemented)

			r.Get("/Videos/{itemId}/{mediaSourceId}/Subtitles/{index}/Stream.{format}", h.handleSubtitle)
			r.Head("/Videos/{itemId}/{mediaSourceId}/Subtitles/{index}/Stream.{format}", h.handleSubtitle)
			r.Get("/Videos/{itemId}/{mediaSourceId}/Subtitles/{index}/{startPositionTicks}/Stream.{format}", h.handleSubtitle)
			r.Head("/Videos/{itemId}/{mediaSourceId}/Subtitles/{index}/{startPositionTicks}/Stream.{format}", h.handleSubtitle)

			r.Get("/Items/{itemId}/Images/{imageType}", h.handleImage)
			r.Head("/Items/{itemId}/Images/{imageType}", h.handleImage)
			r.Get("/Items/{itemId}/Images/{imageType}/{imageIndex}", h.handleImage)
			r.Head("/Items/{itemId}/Images/{imageType}/{imageIndex}", h.handleImage)

			r.Post("/Sessions/Playing", h.handlePlaybackEvent(""))
			r.Post("/Sessions/Playing/Progress", h.handlePlaybackEvent("/Progress"))
			r.Post("/Sessions/Playing/Stopped", h.handlePlaybackEvent("/Stopped"))

			r.Post("/Users/{userId}/FavoriteItems/{itemId}", h.handleSetFavorite(true))
			r.Delete("/Users/{userId}/FavoriteItems/{itemId}", h.handleSetFavorite(false))
			r.Post("/Users/{userId}/FavoriteItems/{itemId}/Delete", h.handleSetFavorite(false))

			r.Post("/Users/{userId}/PlayedItems/{itemId}", h.handleSetPlayed(true))
			r.Delete("/Users/{userId}/PlayedItems/{itemId}", h.handleSetPlayed(false))
			r.Post("/Users/{userId}/PlayedItems/{itemId}/Delete", h.handleSetPlayed(false))
		})
	})
}

type statusResponseWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (w *statusResponseWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.status = code
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.status = http.StatusOK
		w.wroteHeader = true
	}
	return w.ResponseWriter.Write(p)
}

func (w *statusResponseWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (h *Handler) embyAccessLogMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		clientAuth := ParseClientAuth(r)
		sw := &statusResponseWriter{
			ResponseWriter: w,
			status:         http.StatusOK,
		}
		next.ServeHTTP(sw, r)

		reqPath := ""
		if r.URL != nil {
			reqPath = r.URL.Path
		}
		// Never log tokens, passwords, or full query strings.
		h.deps.Logger.Info("emby request",
			"method", r.Method,
			"path", reqPath,
			"status", sw.status,
			"client", clientAuth.Client,
			"has_token", clientAuth.Token != "",
			"duration_ms", time.Since(start).Milliseconds(),
		)
	})
}

// ServeNotImplemented returns an honest HTTP 501 Not Implemented JSON response for
// Emby endpoints that are not implemented in Relay Phase 1.
func (h *Handler) ServeNotImplemented(w http.ResponseWriter, r *http.Request) {
	reqPath := ""
	if r != nil && r.URL != nil {
		reqPath = r.URL.Path
	}
	writeJSON(w, http.StatusNotImplemented, map[string]any{
		"error":   "not_implemented",
		"message": "This Emby endpoint is not implemented in Relay Phase 1",
		"path":    reqPath,
	})
}

// --- Public Handlers ---

func (h *Handler) handleSystemInfoPublic(w http.ResponseWriter, r *http.Request) {
	pubURL := h.publicURL(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"Id":                     h.serverID(),
		"ServerName":             h.serverName(),
		"Version":                embyCompatVersion,
		"ProductName":            relayProductName,
		"LocalAddress":           pubURL,
		"WanAddress":             pubURL,
		"StartupWizardCompleted": true,
	})
}

func (h *Handler) handleSystemPing(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "Emby Server")
}

func (h *Handler) handleUsersPublic(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, []any{})
}

type authenticateByNameRequest struct {
	Username string `json:"Username"`
	Pw       string `json:"Pw"`
	Password string `json:"Password"`
}

func (h *Handler) handleAuthenticateByName(w http.ResponseWriter, r *http.Request) {
	if h.deps.Auth == nil || h.deps.Devices == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "service_unavailable", "authentication service is not configured")
		return
	}

	reqBody, err := readLimitedBody(w, r, maxRequestBodyBytes)
	if err != nil {
		return
	}

	var creds authenticateByNameRequest
	contentType := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	if strings.HasPrefix(contentType, "application/x-www-form-urlencoded") {
		vals, parseErr := url.ParseQuery(string(reqBody))
		if parseErr != nil {
			writeEmbyError(w, http.StatusBadRequest, "invalid_request", "invalid form-encoded credentials payload")
			return
		}
		creds.Username = firstNonEmpty(vals.Get("Username"), vals.Get("username"))
		if vals.Has("Pw") {
			creds.Pw = vals.Get("Pw")
		} else if vals.Has("pw") {
			creds.Pw = vals.Get("pw")
		}
		if vals.Has("Password") {
			creds.Password = vals.Get("Password")
		} else if vals.Has("password") {
			creds.Password = vals.Get("password")
		}
	} else {
		if len(bytes.TrimSpace(reqBody)) == 0 {
			writeEmbyError(w, http.StatusBadRequest, "invalid_json", "request body must not be empty")
			return
		}
		if err := json.Unmarshal(reqBody, &creds); err != nil {
			writeEmbyError(w, http.StatusBadRequest, "invalid_json", "invalid JSON request body")
			return
		}
	}

	password := creds.Pw
	if password == "" {
		password = creds.Password
	}

	ipInfo := h.clientIP(r)
	clientAuth := ParseClientAuth(r)
	cleanUsername := strings.TrimSpace(creds.Username)

	user, err := h.deps.Auth.Authenticate(r.Context(), cleanUsername, password, ipInfo.ClientRealIP)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrRateLimited):
			h.recordAudit(r.Context(), "auth", "warn", "", "", ipInfo.ClientRealIP, "emby.auth.rate_limited",
				"Emby authentication rate limited",
				map[string]any{"username": cleanUsername, "client": clientAuth.Client},
			)
			writeEmbyError(w, http.StatusTooManyRequests, "rate_limited", "too many authentication attempts; try again later")
		case errors.Is(err, auth.ErrInvalidCredentials):
			h.recordAudit(r.Context(), "auth", "warn", "", "", ipInfo.ClientRealIP, "emby.auth.failed",
				"Invalid Emby authentication credentials",
				map[string]any{"username": cleanUsername, "client": clientAuth.Client},
			)
			writeEmbyError(w, http.StatusUnauthorized, "invalid_credentials", "invalid username or password")
		case errors.Is(err, auth.ErrUserDisabled):
			h.recordAudit(r.Context(), "auth", "warn", "", "", ipInfo.ClientRealIP, "emby.auth.disabled",
				"Disabled user attempted Emby login",
				map[string]any{"username": cleanUsername, "client": clientAuth.Client},
			)
			writeEmbyError(w, http.StatusForbidden, "user_disabled", "user account is disabled")
		case errors.Is(err, auth.ErrUserExpired):
			h.recordAudit(r.Context(), "auth", "warn", "", "", ipInfo.ClientRealIP, "emby.auth.expired",
				"Expired user attempted Emby login",
				map[string]any{"username": cleanUsername, "client": clientAuth.Client},
			)
			writeEmbyError(w, http.StatusForbidden, "user_expired", "user account has expired")
		default:
			h.deps.Logger.Error("emby authenticate failed", "err", err)
			writeEmbyError(w, http.StatusInternalServerError, "internal_error", "authentication failed")
		}
		return
	}

	dev, err := h.deps.Devices.RegisterOrUpdate(r.Context(), user.ID, device.ClientContext{
		ClientDeviceID: clientAuth.DeviceID,
		DeviceName:     clientAuth.Device,
		ClientName:     clientAuth.Client,
		ClientVersion:  clientAuth.Version,
		UserAgent:      clientAuth.UserAgent,
		RealIP:         ipInfo.ClientRealIP,
		InboundIP:      ipInfo.RelayInboundIP,
	})
	if err != nil {
		switch {
		case errors.Is(err, device.ErrDeviceBlocked):
			h.recordAudit(r.Context(), "auth", "warn", user.ID, "", ipInfo.ClientRealIP, "emby.auth.device_blocked",
				"Blocked device attempted Emby login",
				map[string]any{"username": user.Username, "client": clientAuth.Client, "device": clientAuth.Device},
			)
			writeEmbyError(w, http.StatusForbidden, "device_blocked", "device is blocked")
		case errors.Is(err, storage.ErrConflict):
			h.recordAudit(r.Context(), "quota_error", "warn", user.ID, "", ipInfo.ClientRealIP, "emby.auth.device_limit",
				"Device registration rejected: user device limit exceeded",
				map[string]any{"username": user.Username, "client": clientAuth.Client, "device": clientAuth.Device},
			)
			writeEmbyError(w, http.StatusForbidden, "device_limit_exceeded", err.Error())
		default:
			h.deps.Logger.Error("register emby device failed", "user_id", user.ID, "err", err)
			writeEmbyError(w, http.StatusInternalServerError, "internal_error", "failed to register device")
		}
		return
	}

	label := strings.TrimSpace(dev.ClientName)
	if dev.DeviceName != "" {
		if label != "" {
			label += " / " + dev.DeviceName
		} else {
			label = dev.DeviceName
		}
	}
	if label == "" {
		label = "emby-client"
	}

	rawToken, tok, err := h.deps.Auth.IssueToken(r.Context(), user.ID, &dev.ID, "emby", label)
	if err != nil {
		h.deps.Logger.Error("issue emby token failed", "user_id", user.ID, "device_id", dev.ID, "err", err)
		writeEmbyError(w, http.StatusInternalServerError, "internal_error", "failed to issue access token")
		return
	}

	h.recordAudit(r.Context(), "auth", "info", user.ID, "", ipInfo.ClientRealIP, "emby.auth.login",
		"Emby client authenticated",
		map[string]any{
			"username":    user.Username,
			"device_id":   dev.ID,
			"client_name": dev.ClientName,
			"device_name": dev.DeviceName,
		},
	)

	writeJSON(w, http.StatusOK, map[string]any{
		"User":        h.buildUserDTO(user),
		"SessionInfo": h.buildSessionInfoDTO(user, dev, tok, ipInfo),
		"AccessToken": rawToken,
		"ServerId":    h.serverID(),
	})
}

// --- Auth Middleware ---

func (h *Handler) requireEmbyAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.deps.Auth == nil {
			writeEmbyError(w, http.StatusServiceUnavailable, "service_unavailable", "authentication service is not configured")
			return
		}

		clientAuth := ParseClientAuth(r)
		if clientAuth.Token == "" {
			writeEmbyError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}

		tok, user, err := h.deps.Auth.ValidateToken(r.Context(), clientAuth.Token)
		if err != nil {
			switch {
			case errors.Is(err, auth.ErrUserDisabled):
				writeEmbyError(w, http.StatusForbidden, "user_disabled", "user account is disabled")
			case errors.Is(err, auth.ErrUserExpired):
				writeEmbyError(w, http.StatusForbidden, "user_expired", "user account has expired")
			case errors.Is(err, auth.ErrInvalidToken):
				writeEmbyError(w, http.StatusUnauthorized, "invalid_token", "invalid or expired token")
			default:
				h.deps.Logger.Error("validate emby token failed", "err", err)
				writeEmbyError(w, http.StatusInternalServerError, "internal_error", "authentication verification failed")
			}
			return
		}

		if tok.TokenType != "emby" {
			writeEmbyError(w, http.StatusUnauthorized, "invalid_token", "emby access token required")
			return
		}

		ipInfo := h.clientIP(r)
		dev, status, code, msg := h.resolveRequestDevice(r.Context(), user, tok, clientAuth, ipInfo)
		if status != 0 {
			writeEmbyError(w, status, code, msg)
			return
		}

		ac := embyAuthContext{
			User:       user,
			Token:      tok,
			RawToken:   clientAuth.Token,
			Device:     dev,
			ClientAuth: clientAuth,
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), embyAuthCtxKey{}, ac)))
	})
}

func (h *Handler) resolveRequestDevice(
	ctx context.Context,
	user *storage.User,
	tok *storage.UserToken,
	clientAuth ClientAuth,
	ipInfo clientip.Info,
) (*storage.Device, int, string, string) {
	// If the token is already bound to a device, verify that bound device is not blocked
	// (prevents bypassing a device block by sending a different DeviceId header with an old token).
	var boundDev *storage.Device
	if tok != nil && tok.DeviceID != nil && strings.TrimSpace(*tok.DeviceID) != "" && h.deps.Store != nil {
		d, err := h.deps.Store.GetDeviceByID(ctx, strings.TrimSpace(*tok.DeviceID))
		if err == nil && d != nil {
			if d.UserID != user.ID {
				return nil, http.StatusForbidden, "device_unauthorized", "token device binding mismatch"
			}
			if d.IsBlocked {
				return nil, http.StatusForbidden, "device_blocked", "device is blocked"
			}
			boundDev = d
		} else if err != nil && !errors.Is(err, storage.ErrNotFound) {
			h.deps.Logger.Error("load bound device failed", "user_id", user.ID, "err", err)
			return nil, http.StatusInternalServerError, "internal_error", "failed to verify device"
		}
	}

	if boundDev != nil {
		if clientAuth.DeviceID != "" && clientAuth.DeviceID != boundDev.ClientDeviceID {
			return nil, http.StatusForbidden, "device_unauthorized", "token is bound to a different device"
		}
		if h.deps.Devices != nil {
			dev, err := h.deps.Devices.RegisterOrUpdate(ctx, user.ID, device.ClientContext{
				ClientDeviceID: boundDev.ClientDeviceID,
				DeviceName:     clientAuth.Device,
				ClientName:     clientAuth.Client,
				ClientVersion:  clientAuth.Version,
				UserAgent:      clientAuth.UserAgent,
				RealIP:         ipInfo.ClientRealIP,
				InboundIP:      ipInfo.RelayInboundIP,
			})
			if err != nil {
				switch {
				case errors.Is(err, device.ErrDeviceBlocked):
					return nil, http.StatusForbidden, "device_blocked", "device is blocked"
				default:
					h.deps.Logger.Error("update bound request device failed", "user_id", user.ID, "err", err)
					return nil, http.StatusInternalServerError, "internal_error", "failed to resolve device"
				}
			}
			return dev, 0, "", ""
		}
		return boundDev, 0, "", ""
	}

	if clientAuth.DeviceID != "" {
		if h.deps.Devices == nil {
			return boundDev, 0, "", ""
		}
		dev, err := h.deps.Devices.RegisterOrUpdate(ctx, user.ID, device.ClientContext{
			ClientDeviceID: clientAuth.DeviceID,
			DeviceName:     clientAuth.Device,
			ClientName:     clientAuth.Client,
			ClientVersion:  clientAuth.Version,
			UserAgent:      clientAuth.UserAgent,
			RealIP:         ipInfo.ClientRealIP,
			InboundIP:      ipInfo.RelayInboundIP,
		})
		if err != nil {
			switch {
			case errors.Is(err, device.ErrDeviceBlocked):
				return nil, http.StatusForbidden, "device_blocked", "device is blocked"
			case errors.Is(err, storage.ErrConflict):
				return nil, http.StatusForbidden, "device_limit_exceeded", err.Error()
			default:
				h.deps.Logger.Error("update request device failed", "user_id", user.ID, "err", err)
				return nil, http.StatusInternalServerError, "internal_error", "failed to resolve device"
			}
		}
		return dev, 0, "", ""
	}

	if boundDev != nil {
		return boundDev, 0, "", ""
	}

	if h.deps.Devices != nil {
		dev, err := h.deps.Devices.RegisterOrUpdate(ctx, user.ID, device.ClientContext{
			DeviceName:    clientAuth.Device,
			ClientName:    clientAuth.Client,
			ClientVersion: clientAuth.Version,
			UserAgent:     clientAuth.UserAgent,
			RealIP:        ipInfo.ClientRealIP,
			InboundIP:     ipInfo.RelayInboundIP,
		})
		if err != nil {
			switch {
			case errors.Is(err, device.ErrDeviceBlocked):
				return nil, http.StatusForbidden, "device_blocked", "device is blocked"
			case errors.Is(err, storage.ErrConflict):
				return nil, http.StatusForbidden, "device_limit_exceeded", err.Error()
			default:
				h.deps.Logger.Error("register fallback device failed", "user_id", user.ID, "err", err)
				return nil, http.StatusInternalServerError, "internal_error", "failed to resolve device"
			}
		}
		return dev, 0, "", ""
	}

	return nil, 0, "", ""
}

func authFromContext(ctx context.Context) (embyAuthContext, bool) {
	ac, ok := ctx.Value(embyAuthCtxKey{}).(embyAuthContext)
	return ac, ok
}

// --- Authenticated System, Session & User Handlers ---

func (h *Handler) handleSystemInfo(w http.ResponseWriter, r *http.Request) {
	pubURL := h.publicURL(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"Id":                       h.serverID(),
		"ServerName":               h.serverName(),
		"Version":                  embyCompatVersion,
		"ProductName":              relayProductName,
		"RelayVersion":             config.Version,
		"LocalAddress":             pubURL,
		"WanAddress":               pubURL,
		"OperatingSystem":          runtime.GOOS,
		"HasPendingRestart":        false,
		"IsShuttingDown":           false,
		"SupportsLibraryMonitor":   false,
		"CanSelfRestart":           false,
		"CanLaunchWebBrowser":      false,
		"HasUpdateAvailable":       false,
		"SupportsAutoRunAtStartup": false,
		"StartupWizardCompleted":   true,
	})
}

func (h *Handler) handleSessionsLogout(w http.ResponseWriter, r *http.Request) {
	ac, ok := authFromContext(r.Context())
	if !ok || ac.User == nil {
		writeEmbyError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}

	if err := h.deps.Auth.RevokeToken(r.Context(), ac.RawToken); err != nil {
		h.deps.Logger.Error("revoke emby token failed", "user_id", ac.User.ID, "err", err)
		writeEmbyError(w, http.StatusInternalServerError, "internal_error", "failed to revoke token")
		return
	}

	ipInfo := h.clientIP(r)
	details := map[string]any{"username": ac.User.Username}
	if ac.Device != nil {
		details["device_id"] = ac.Device.ID
	}
	h.recordAudit(r.Context(), "auth", "info", ac.User.ID, "", ipInfo.ClientRealIP, "emby.auth.logout",
		"Emby client signed out", details,
	)

	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleSessionsCapabilitiesFull(w http.ResponseWriter, r *http.Request) {
	ac, ok := authFromContext(r.Context())
	if !ok || ac.User == nil {
		writeEmbyError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}

	body, err := readLimitedBody(w, r, maxRequestBodyBytes)
	if err != nil {
		return
	}
	trimmed := bytes.TrimSpace(body)
	capsJSON := "{}"
	if len(trimmed) > 0 {
		if !json.Valid(trimmed) {
			writeEmbyError(w, http.StatusBadRequest, "invalid_json", "capabilities payload must be valid JSON")
			return
		}
		capsJSON = string(trimmed)
	}

	if h.deps.Store != nil && ac.Device != nil && ac.Device.ID != "" {
		if err := h.deps.Store.UpdateDeviceCapabilities(r.Context(), ac.Device.ID, capsJSON); err != nil {
			h.deps.Logger.Error("update device capabilities failed", "device_id", ac.Device.ID, "err", err)
			writeEmbyError(w, http.StatusInternalServerError, "internal_error", "failed to save capabilities")
			return
		}
	}

	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleUsersMe(w http.ResponseWriter, r *http.Request) {
	ac, ok := authFromContext(r.Context())
	if !ok || ac.User == nil {
		writeEmbyError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	writeJSON(w, http.StatusOK, h.buildUserDTO(ac.User))
}

func (h *Handler) handleUsersByID(w http.ResponseWriter, r *http.Request) {
	ac, ok := authFromContext(r.Context())
	if !ok || ac.User == nil {
		writeEmbyError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}

	targetID := chi.URLParam(r, "userId")
	if targetID != ac.User.ID && ac.User.Role != "admin" {
		writeEmbyError(w, http.StatusForbidden, "forbidden", "cannot access another user's profile")
		return
	}
	if targetID == ac.User.ID {
		writeJSON(w, http.StatusOK, h.buildUserDTO(ac.User))
		return
	}

	if h.deps.Store == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "service_unavailable", "storage unavailable")
		return
	}
	targetUser, err := h.deps.Store.GetUserByID(r.Context(), targetID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeEmbyError(w, http.StatusNotFound, "not_found", "user not found")
			return
		}
		h.deps.Logger.Error("lookup target user failed", "target_user_id", targetID, "err", err)
		writeEmbyError(w, http.StatusInternalServerError, "internal_error", "failed to load user")
		return
	}
	writeJSON(w, http.StatusOK, h.buildUserDTO(targetUser))
}

// --- Library & Catalog Federation Handlers ---

func (h *Handler) handleUserViewsScoped(w http.ResponseWriter, r *http.Request) {
	ac, ok := h.requireSelfUserParam(w, r)
	if !ok {
		return
	}
	h.serveViews(w, r, ac)
}

func (h *Handler) handleUserViews(w http.ResponseWriter, r *http.Request) {
	ac, ok := h.requireSelfQueryUser(w, r)
	if !ok {
		return
	}
	h.serveViews(w, r, ac)
}

func (h *Handler) serveViews(w http.ResponseWriter, r *http.Request, ac embyAuthContext) {
	if h.deps.Federation == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "service_unavailable", "federation service unavailable")
		return
	}
	res, err := h.deps.Federation.GetViews(r.Context(), ac.User.ID, ac.Device, h.clientIP(r))
	if err != nil {
		h.writeFederationError(w, r, ac, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleUserItemsScoped(w http.ResponseWriter, r *http.Request) {
	ac, ok := h.requireSelfUserParam(w, r)
	if !ok {
		return
	}
	h.serveItems(w, r, ac, true)
}

func (h *Handler) handleItems(w http.ResponseWriter, r *http.Request) {
	ac, ok := h.requireSelfQueryUser(w, r)
	if !ok {
		return
	}
	h.serveItems(w, r, ac, false)
}

func (h *Handler) serveItems(w http.ResponseWriter, r *http.Request, ac embyAuthContext, userScoped bool) {
	if h.deps.Federation == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "service_unavailable", "federation service unavailable")
		return
	}
	res, err := h.deps.Federation.GetItems(r.Context(), ac.User.ID, ac.Device, h.clientIP(r), userScoped, r.URL.Query())
	if err != nil {
		h.writeFederationError(w, r, ac, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleUserItemScoped(w http.ResponseWriter, r *http.Request) {
	ac, ok := h.requireSelfUserParam(w, r)
	if !ok {
		return
	}
	h.serveItem(w, r, ac)
}

func (h *Handler) handleItem(w http.ResponseWriter, r *http.Request) {
	ac, ok := h.requireSelfQueryUser(w, r)
	if !ok {
		return
	}
	h.serveItem(w, r, ac)
}

func (h *Handler) serveItem(w http.ResponseWriter, r *http.Request, ac embyAuthContext) {
	if h.deps.Federation == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "service_unavailable", "federation service unavailable")
		return
	}
	itemID := chi.URLParam(r, "itemId")
	res, err := h.deps.Federation.GetItem(r.Context(), ac.User.ID, ac.Device, h.clientIP(r), itemID, r.URL.Query())
	if err != nil {
		h.writeFederationError(w, r, ac, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleUserItemsLatest(w http.ResponseWriter, r *http.Request) {
	ac, ok := h.requireSelfUserParam(w, r)
	if !ok {
		return
	}
	h.serveItemsLatest(w, r, ac)
}

func (h *Handler) handleItemsLatest(w http.ResponseWriter, r *http.Request) {
	ac, ok := h.requireSelfQueryUser(w, r)
	if !ok {
		return
	}
	h.serveItemsLatest(w, r, ac)
}

func (h *Handler) serveItemsLatest(w http.ResponseWriter, r *http.Request, ac embyAuthContext) {
	if h.deps.Federation == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "service_unavailable", "federation service unavailable")
		return
	}
	items, err := h.deps.Federation.GetLatest(r.Context(), ac.User.ID, ac.Device, h.clientIP(r), r.URL.Query())
	if err != nil {
		h.writeFederationError(w, r, ac, err)
		return
	}
	if items == nil {
		items = []map[string]any{}
	}
	writeJSON(w, http.StatusOK, items)
}

func (h *Handler) handleUserItemsResume(w http.ResponseWriter, r *http.Request) {
	ac, ok := h.requireSelfUserParam(w, r)
	if !ok {
		return
	}
	h.serveItemsResume(w, r, ac)
}

func (h *Handler) handleItemsResume(w http.ResponseWriter, r *http.Request) {
	ac, ok := h.requireSelfQueryUser(w, r)
	if !ok {
		return
	}
	h.serveItemsResume(w, r, ac)
}

func (h *Handler) serveItemsResume(w http.ResponseWriter, r *http.Request, ac embyAuthContext) {
	if h.deps.Federation == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "service_unavailable", "federation service unavailable")
		return
	}
	res, err := h.deps.Federation.GetResume(r.Context(), ac.User.ID, ac.Device, h.clientIP(r), r.URL.Query())
	if err != nil {
		h.writeFederationError(w, r, ac, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleGenres(w http.ResponseWriter, r *http.Request) {
	ac, ok := h.requireSelfQueryUser(w, r)
	if !ok {
		return
	}
	h.serveGenres(w, r, ac)
}

func (h *Handler) handleUserGenresScoped(w http.ResponseWriter, r *http.Request) {
	ac, ok := h.requireSelfUserParam(w, r)
	if !ok {
		return
	}
	h.serveGenres(w, r, ac)
}

func (h *Handler) serveGenres(w http.ResponseWriter, r *http.Request, ac embyAuthContext) {
	if h.deps.Federation == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "service_unavailable", "federation service unavailable")
		return
	}
	res, err := h.deps.Federation.GetGenres(r.Context(), ac.User.ID, ac.Device, h.clientIP(r), r.URL.Query())
	if err != nil {
		h.writeFederationError(w, r, ac, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleGenreByName(w http.ResponseWriter, r *http.Request) {
	ac, ok := h.requireSelfQueryUser(w, r)
	if !ok {
		return
	}
	h.serveGenreByName(w, r, ac)
}

func (h *Handler) handleUserGenreByNameScoped(w http.ResponseWriter, r *http.Request) {
	ac, ok := h.requireSelfUserParam(w, r)
	if !ok {
		return
	}
	h.serveGenreByName(w, r, ac)
}

func (h *Handler) serveGenreByName(w http.ResponseWriter, r *http.Request, ac embyAuthContext) {
	if h.deps.Federation == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "service_unavailable", "federation service unavailable")
		return
	}
	name := urlPathParamDecoded(r, "name")
	res, err := h.deps.Federation.GetGenreByName(r.Context(), ac.User.ID, ac.Device, h.clientIP(r), name, r.URL.Query())
	if err != nil {
		h.writeFederationError(w, r, ac, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handlePersons(w http.ResponseWriter, r *http.Request) {
	ac, ok := h.requireSelfQueryUser(w, r)
	if !ok {
		return
	}
	h.servePersons(w, r, ac)
}

func (h *Handler) handleUserPersonsScoped(w http.ResponseWriter, r *http.Request) {
	ac, ok := h.requireSelfUserParam(w, r)
	if !ok {
		return
	}
	h.servePersons(w, r, ac)
}

func (h *Handler) servePersons(w http.ResponseWriter, r *http.Request, ac embyAuthContext) {
	if h.deps.Federation == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "service_unavailable", "federation service unavailable")
		return
	}
	res, err := h.deps.Federation.GetPersons(r.Context(), ac.User.ID, ac.Device, h.clientIP(r), r.URL.Query())
	if err != nil {
		h.writeFederationError(w, r, ac, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handlePersonByName(w http.ResponseWriter, r *http.Request) {
	ac, ok := h.requireSelfQueryUser(w, r)
	if !ok {
		return
	}
	h.servePersonByName(w, r, ac)
}

func (h *Handler) handleUserPersonByNameScoped(w http.ResponseWriter, r *http.Request) {
	ac, ok := h.requireSelfUserParam(w, r)
	if !ok {
		return
	}
	h.servePersonByName(w, r, ac)
}

func (h *Handler) servePersonByName(w http.ResponseWriter, r *http.Request, ac embyAuthContext) {
	if h.deps.Federation == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "service_unavailable", "federation service unavailable")
		return
	}
	name := urlPathParamDecoded(r, "name")
	res, err := h.deps.Federation.GetPersonByName(r.Context(), ac.User.ID, ac.Device, h.clientIP(r), name, r.URL.Query())
	if err != nil {
		h.writeFederationError(w, r, ac, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func urlPathParamDecoded(r *http.Request, key string) string {
	val := chi.URLParam(r, key)
	if r != nil && r.URL != nil && r.URL.RawPath != "" && val != "" {
		if unescaped, err := url.PathUnescape(val); err == nil {
			return unescaped
		}
	}
	return val
}

func (h *Handler) handleShowSeasons(w http.ResponseWriter, r *http.Request) {
	ac, ok := h.requireSelfQueryUser(w, r)
	if !ok {
		return
	}
	if h.deps.Federation == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "service_unavailable", "federation service unavailable")
		return
	}
	itemID := chi.URLParam(r, "itemId")
	res, err := h.deps.Federation.GetSeasons(r.Context(), ac.User.ID, ac.Device, h.clientIP(r), itemID, r.URL.Query())
	if err != nil {
		h.writeFederationError(w, r, ac, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleShowEpisodes(w http.ResponseWriter, r *http.Request) {
	ac, ok := h.requireSelfQueryUser(w, r)
	if !ok {
		return
	}
	if h.deps.Federation == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "service_unavailable", "federation service unavailable")
		return
	}
	itemID := chi.URLParam(r, "itemId")
	res, err := h.deps.Federation.GetEpisodes(r.Context(), ac.User.ID, ac.Device, h.clientIP(r), itemID, r.URL.Query())
	if err != nil {
		h.writeFederationError(w, r, ac, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleShowsNextUp(w http.ResponseWriter, r *http.Request) {
	ac, ok := h.requireSelfQueryUser(w, r)
	if !ok {
		return
	}
	h.serveShowsNextUp(w, r, ac)
}

func (h *Handler) handleUserShowsNextUp(w http.ResponseWriter, r *http.Request) {
	ac, ok := h.requireSelfUserParam(w, r)
	if !ok {
		return
	}
	h.serveShowsNextUp(w, r, ac)
}

func (h *Handler) serveShowsNextUp(w http.ResponseWriter, r *http.Request, ac embyAuthContext) {
	if h.deps.Federation == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "service_unavailable", "federation service unavailable")
		return
	}
	res, err := h.deps.Federation.GetNextUp(r.Context(), ac.User.ID, ac.Device, h.clientIP(r), r.URL.Query())
	if err != nil {
		h.writeFederationError(w, r, ac, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleSearchHints(w http.ResponseWriter, r *http.Request) {
	ac, ok := h.requireSelfQueryUser(w, r)
	if !ok {
		return
	}
	if h.deps.Federation == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "service_unavailable", "federation service unavailable")
		return
	}
	res, err := h.deps.Federation.GetSearchHints(r.Context(), ac.User.ID, ac.Device, h.clientIP(r), r.URL.Query())
	if err != nil {
		h.writeFederationError(w, r, ac, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// --- Playback Resolution, Streaming, Subtitles, Images & Lifecycle ---

func (h *Handler) handleUserItemPlaybackInfo(w http.ResponseWriter, r *http.Request) {
	ac, ok := h.requireSelfUserParam(w, r)
	if !ok {
		return
	}
	h.servePlaybackInfo(w, r, ac)
}

func (h *Handler) handlePlaybackInfo(w http.ResponseWriter, r *http.Request) {
	ac, ok := h.requireSelfQueryUser(w, r)
	if !ok {
		return
	}
	h.servePlaybackInfo(w, r, ac)
}

func (h *Handler) servePlaybackInfo(w http.ResponseWriter, r *http.Request, ac embyAuthContext) {
	if h.deps.Federation == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "service_unavailable", "federation service unavailable")
		return
	}

	var body []byte
	if r.Method == http.MethodPost && r.Body != nil {
		var err error
		body, err = readLimitedBody(w, r, maxRequestBodyBytes)
		if err != nil {
			return
		}
		if len(bytes.TrimSpace(body)) > 0 {
			var bodyMap map[string]any
			if err := json.Unmarshal(body, &bodyMap); err != nil {
				writeEmbyError(w, http.StatusBadRequest, "invalid_json", "invalid JSON playback request body")
				return
			}
			if bodyUID := extractStringFieldCI(bodyMap, "UserId"); bodyUID != "" && bodyUID != ac.User.ID {
				writeEmbyError(w, http.StatusForbidden, "forbidden", "cannot request playback info for another user")
				return
			}
		}
	}

	itemID := chi.URLParam(r, "itemId")
	ipInfo := h.clientIP(r)
	res, err := h.deps.Federation.ResolvePlayback(
		r.Context(),
		ac.User.ID,
		ac.Device,
		ipInfo,
		itemID,
		r.URL.Query(),
		body,
		URLPrefixFromContext(r.Context()),
	)
	if err != nil {
		h.handlePlaybackResolveError(w, r, ac, ipInfo, itemID, res, err)
		return
	}

	h.recordPlaybackResolvedAudit(r.Context(), ac, ipInfo, itemID, res, false)
	writeJSON(w, http.StatusOK, res.Response)
}

func (h *Handler) handleVideoStream(w http.ResponseWriter, r *http.Request) {
	h.serveStream(w, r, false)
}

func (h *Handler) handleDownloadStream(w http.ResponseWriter, r *http.Request) {
	h.serveStream(w, r, true)
}

func (h *Handler) serveStream(w http.ResponseWriter, r *http.Request, requireDownload bool) {
	ac, ok := h.requireSelfQueryUser(w, r)
	if !ok {
		return
	}
	if h.deps.Sessions == nil || h.deps.Federation == nil || h.deps.Proxy == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "service_unavailable", "streaming service unavailable")
		return
	}

	itemID := chi.URLParam(r, "itemId")
	container := chi.URLParam(r, "container")
	q := r.URL.Query()
	playSessionID := queryParamCI(q, "PlaySessionId")
	mediaSourceID := queryParamCI(q, "MediaSourceId")
	if mediaSourceID == "" {
		mediaSourceID = chi.URLParam(r, "mediaSourceId")
		if mediaSourceID != "" {
			q.Set("MediaSourceId", mediaSourceID)
		}
	}
	ipInfo := h.clientIP(r)

	var sess *storage.PlaybackSession
	if playSessionID != "" {
		// STRICT session affinity: when PlaySessionId is present, NEVER fall back if
		// validation fails (invalid, expired, wrong user, or mismatched item/media source).
		var err error
		reqDevID := ""
		if ac.Device != nil {
			reqDevID = ac.Device.ID
		}
		sess, err = h.deps.Sessions.ValidateStreamAccess(r.Context(), playSessionID, ac.User.ID, reqDevID, itemID, mediaSourceID)
		if err != nil {
			h.writeSessionError(w, err)
			return
		}
	} else {
		// Direct stream/download URL without a prior PlaySessionId: enforce full playback
		// (and download when requireDownload=true) authorization, device checks, scheduling,
		// and concurrency quotas.
		var (
			res *federation.PlaybackResolution
			err error
		)
		if requireDownload {
			res, err = h.deps.Federation.ResolveDownload(
				r.Context(),
				ac.User.ID,
				ac.Device,
				ipInfo,
				itemID,
				q,
				nil,
				URLPrefixFromContext(r.Context()),
			)
		} else {
			res, err = h.deps.Federation.ResolvePlayback(
				r.Context(),
				ac.User.ID,
				ac.Device,
				ipInfo,
				itemID,
				q,
				nil,
				URLPrefixFromContext(r.Context()),
			)
		}
		if err != nil {
			h.handlePlaybackResolveError(w, r, ac, ipInfo, itemID, res, err)
			return
		}
		sess = res.Session
		h.recordPlaybackResolvedAudit(r.Context(), ac, ipInfo, itemID, res, true)

		// Release ephemeral session once this stream finishes so clients without
		// PlaySessionId cannot leak concurrency quota slots. TerminateByUser avoids
		// overwriting existing playback history position.
		defer func(sessionID, userID string) {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), ephemeralSessionCleanupTimeout)
			defer cancel()
			if err := h.deps.Sessions.TerminateByUser(cleanupCtx, sessionID, userID); err != nil && !errors.Is(err, session.ErrSessionNotFound) {
				h.deps.Logger.Warn("failed to release ephemeral direct stream session",
					"session_id", sessionID,
					"user_id", userID,
					"err", err,
				)
			}
		}(sess.ID, ac.User.ID)
	}

	var (
		cc  upstream.CallContext
		err error
	)
	if requireDownload {
		cc, err = h.deps.Federation.BuildDownloadSessionCallContext(r.Context(), sess, ac.Device, ipInfo)
	} else {
		cc, err = h.deps.Federation.BuildSessionCallContext(r.Context(), sess, ac.Device, ipInfo)
	}
	if err != nil {
		h.writeFederationError(w, r, ac, err)
		return
	}

	if sess.ClientName == "" && ac.Device != nil {
		sess.ClientName = ac.Device.ClientName
	}

	h.deps.Proxy.ServeVideoStreamWithOptions(w, r, sess, cc, container, proxy.StreamOptions{
		ForceProxy: requireDownload,
	})
}

func (h *Handler) handleHLSNotImplemented(w http.ResponseWriter, r *http.Request) {
	if h.deps.Proxy != nil {
		h.deps.Proxy.ServeHLSNotImplemented(w, r)
		return
	}
	h.ServeNotImplemented(w, r)
}

func (h *Handler) handleSubtitle(w http.ResponseWriter, r *http.Request) {
	ac, ok := h.requireSelfQueryUser(w, r)
	if !ok {
		return
	}
	if h.deps.Federation == nil || h.deps.Proxy == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "service_unavailable", "subtitle proxy unavailable")
		return
	}

	itemID := chi.URLParam(r, "itemId")
	mediaSourceID := chi.URLParam(r, "mediaSourceId")
	index := chi.URLParam(r, "index")
	format := chi.URLParam(r, "format")
	startTicks := chi.URLParam(r, "startPositionTicks")
	req := r
	if startTicks != "" {
		if len(startTicks) > 20 {
			writeEmbyError(w, http.StatusBadRequest, "invalid_subtitle_ticks", "invalid subtitle start position ticks")
			return
		}
		for i := 0; i < len(startTicks); i++ {
			if startTicks[i] < '0' || startTicks[i] > '9' {
				writeEmbyError(w, http.StatusBadRequest, "invalid_subtitle_ticks", "invalid subtitle start position ticks")
				return
			}
		}
		if queryParamCI(r.URL.Query(), "StartPositionTicks") == "" {
			cloned := r.Clone(r.Context())
			q := cloned.URL.Query()
			q.Set("StartPositionTicks", startTicks)
			cloned.URL.RawQuery = q.Encode()
			req = cloned
		}
	}

	cc, msRec, err := h.deps.Federation.ResolveMediaSourceCallContext(r.Context(), ac.User.ID, ac.Device, h.clientIP(r), itemID, mediaSourceID)
	if err != nil {
		h.writeFederationError(w, r, ac, err)
		return
	}

	h.deps.Proxy.ServeSubtitle(w, req, ac.User.ID, cc, msRec.UpstreamItemID, msRec.UpstreamMediaSourceID, index, format)
}

func (h *Handler) handleImage(w http.ResponseWriter, r *http.Request) {
	ac, ok := h.requireSelfQueryUser(w, r)
	if !ok {
		return
	}
	if h.deps.Federation == nil || h.deps.Proxy == nil {
		writeEmbyError(w, http.StatusServiceUnavailable, "service_unavailable", "image proxy unavailable")
		return
	}

	itemID := chi.URLParam(r, "itemId")
	imageType := chi.URLParam(r, "imageType")
	imageIndex := chi.URLParam(r, "imageIndex")

	cands, err := h.deps.Federation.ResolveItemImageCandidates(r.Context(), ac.User.ID, ac.Device, h.clientIP(r), itemID)
	if err != nil {
		h.writeFederationError(w, r, ac, err)
		return
	}
	imgCands := make([]proxy.ImageCandidate, 0, len(cands))
	for _, c := range cands {
		imgCands = append(imgCands, proxy.ImageCandidate{
			CallContext:    c.CallContext,
			UpstreamItemID: c.UpstreamItemID,
		})
	}
	h.deps.Proxy.ServeImageCandidates(w, r, ac.User.ID, imgCands, imageType, imageIndex)
}

func (h *Handler) handlePlaybackEvent(subPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ac, ok := authFromContext(r.Context())
		if !ok || ac.User == nil {
			writeEmbyError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		if h.deps.Sessions == nil {
			writeEmbyError(w, http.StatusServiceUnavailable, "service_unavailable", "session service unavailable")
			return
		}

		rawBody, err := readLimitedBody(w, r, maxRequestBodyBytes)
		if err != nil {
			return
		}

		payload := map[string]any{}
		if len(bytes.TrimSpace(rawBody)) > 0 {
			dec := json.NewDecoder(bytes.NewReader(rawBody))
			dec.UseNumber()
			if err := dec.Decode(&payload); err != nil {
				writeEmbyError(w, http.StatusBadRequest, "invalid_json", "invalid playback event JSON payload")
				return
			}
		}

		q := r.URL.Query()
		playSessionID := firstNonEmpty(extractStringFieldCI(payload, "PlaySessionId"), queryParamCI(q, "PlaySessionId"))
		itemID := firstNonEmpty(extractStringFieldCI(payload, "ItemId"), queryParamCI(q, "ItemId"))
		mediaSourceID := firstNonEmpty(extractStringFieldCI(payload, "MediaSourceId"), queryParamCI(q, "MediaSourceId"))

		posTicks, hasPos := extractInt64FieldCI(payload, "PositionTicks")
		if !hasPos {
			if rawPos := queryParamCI(q, "PositionTicks"); rawPos != "" {
				if parsed, parseErr := strconv.ParseInt(rawPos, 10, 64); parseErr == nil {
					posTicks = parsed
					hasPos = true
					payload["PositionTicks"] = posTicks
				}
			}
		}
		if !hasPos {
			posTicks = -1
		}

		isPaused, hasPaused := extractBoolFieldCI(payload, "IsPaused")
		if !hasPaused {
			if rawPaused := queryParamCI(q, "IsPaused"); rawPaused != "" {
				if parsed, parseErr := strconv.ParseBool(rawPaused); parseErr == nil {
					isPaused = parsed
					payload["IsPaused"] = isPaused
				}
			}
		}

		if playSessionID == "" {
			if itemID != "" && h.deps.Federation != nil {
				if err := h.deps.Federation.RecordDirectPlaybackEvent(
					r.Context(),
					ac.User.ID,
					ac.Device,
					itemID,
					mediaSourceID,
					subPath,
					posTicks,
					isPaused,
				); err != nil {
					h.writeFederationError(w, r, ac, err)
					return
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
			writeEmbyError(w, http.StatusBadRequest, "missing_play_session_id", "PlaySessionId is required")
			return
		}

		var sess *storage.PlaybackSession
		switch subPath {
		case "":
			sess, err = h.deps.Sessions.MarkPlaying(r.Context(), playSessionID, ac.User.ID, posTicks)
		case "/Progress":
			sess, err = h.deps.Sessions.ReportProgress(r.Context(), playSessionID, ac.User.ID, posTicks, isPaused)
		case "/Stopped":
			sess, err = h.deps.Sessions.Stop(r.Context(), playSessionID, ac.User.ID, posTicks)
		default:
			writeEmbyError(w, http.StatusInternalServerError, "internal_error", "unknown playback event type")
			return
		}
		if err != nil {
			h.writeSessionError(w, err)
			return
		}

		ipInfo := h.clientIP(r)
		if subPath == "/Stopped" {
			h.recordAudit(r.Context(), "playback", "info", ac.User.ID, sess.UpstreamID, ipInfo.ClientRealIP, "emby.playback.stopped",
				fmt.Sprintf("Playback stopped for %s", sess.ItemTitle),
				map[string]any{
					"session_id":      sess.ID,
					"virtual_item_id": sess.VirtualItemID,
					"position_ticks":  sess.PositionTicks,
					"bytes_sent":      sess.BytesSent,
				},
			)
		} else if subPath == "" {
			h.recordAudit(r.Context(), "playback", "info", ac.User.ID, sess.UpstreamID, ipInfo.ClientRealIP, "emby.playback.started",
				fmt.Sprintf("Playback started for %s", sess.ItemTitle),
				map[string]any{
					"session_id":      sess.ID,
					"virtual_item_id": sess.VirtualItemID,
					"position_ticks":  sess.PositionTicks,
				},
			)
		}

		// Best-effort forward to the bound upstream server after local state/quota update.
		if h.deps.Federation != nil {
			if fwdErr := h.deps.Federation.ForwardPlaybackEvent(r.Context(), sess, ac.Device, ipInfo, subPath, payload); fwdErr != nil {
				h.deps.Logger.Warn("best-effort forward playback event to upstream failed",
					"sub_path", subPath,
					"session_id", sess.ID,
					"upstream_id", sess.UpstreamID,
					"err", fwdErr,
				)
			}
		}

		w.WriteHeader(http.StatusNoContent)
	}
}

func (h *Handler) handleSetFavorite(fav bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ac, ok := h.requireSelfUserParam(w, r)
		if !ok {
			return
		}
		if h.deps.Federation == nil {
			writeEmbyError(w, http.StatusServiceUnavailable, "service_unavailable", "federation service unavailable")
			return
		}
		itemID := chi.URLParam(r, "itemId")
		res, err := h.deps.Federation.SetFavorite(r.Context(), ac.User.ID, ac.Device, h.clientIP(r), itemID, fav)
		if err != nil {
			h.writeFederationError(w, r, ac, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	}
}

func (h *Handler) handleSetPlayed(played bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ac, ok := h.requireSelfUserParam(w, r)
		if !ok {
			return
		}
		if h.deps.Federation == nil {
			writeEmbyError(w, http.StatusServiceUnavailable, "service_unavailable", "federation service unavailable")
			return
		}
		itemID := chi.URLParam(r, "itemId")
		res, err := h.deps.Federation.SetPlayed(r.Context(), ac.User.ID, ac.Device, h.clientIP(r), itemID, played)
		if err != nil {
			h.writeFederationError(w, r, ac, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	}
}

// --- User Isolation Helpers ---

func (h *Handler) requireSelfUserParam(w http.ResponseWriter, r *http.Request) (embyAuthContext, bool) {
	ac, ok := authFromContext(r.Context())
	if !ok || ac.User == nil {
		writeEmbyError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return embyAuthContext{}, false
	}
	pathUserID := chi.URLParam(r, "userId")
	if pathUserID != ac.User.ID {
		writeEmbyError(w, http.StatusForbidden, "forbidden", "cannot access another user's resources")
		return embyAuthContext{}, false
	}
	if qUserID := queryParamCI(r.URL.Query(), "UserId"); qUserID != "" && qUserID != ac.User.ID {
		writeEmbyError(w, http.StatusForbidden, "forbidden", "cannot access another user's resources")
		return embyAuthContext{}, false
	}
	return ac, true
}

func (h *Handler) requireSelfQueryUser(w http.ResponseWriter, r *http.Request) (embyAuthContext, bool) {
	ac, ok := authFromContext(r.Context())
	if !ok || ac.User == nil {
		writeEmbyError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return embyAuthContext{}, false
	}
	if qUserID := queryParamCI(r.URL.Query(), "UserId"); qUserID != "" && qUserID != ac.User.ID {
		writeEmbyError(w, http.StatusForbidden, "forbidden", "cannot access another user's resources")
		return embyAuthContext{}, false
	}
	return ac, true
}

// --- Error Mapping & Audit Logging ---

func (h *Handler) recordPlaybackResolvedAudit(
	ctx context.Context,
	ac embyAuthContext,
	ipInfo clientip.Info,
	itemID string,
	res *federation.PlaybackResolution,
	directWithoutSessionID bool,
) {
	if res == nil || res.Session == nil {
		return
	}
	upstreamID := res.Session.UpstreamID
	deviceID := ""
	if ac.Device != nil {
		deviceID = ac.Device.ID
	}

	h.recordAudit(ctx, "routing", "info", ac.User.ID, upstreamID, ipInfo.ClientRealIP, "emby.playback.routed",
		res.Decision.Reason,
		map[string]any{
			"virtual_item_id": itemID,
			"session_id":      res.Session.ID,
			"mode":            res.Decision.Mode,
			"evaluations":     res.Decision.Evaluations,
		},
	)
	h.recordAudit(ctx, "playback", "info", ac.User.ID, upstreamID, ipInfo.ClientRealIP, "emby.playback.resolved",
		fmt.Sprintf("Playback resolved for %s: %s", res.Session.ItemTitle, res.Decision.Reason),
		map[string]any{
			"session_id":              res.Session.ID,
			"virtual_item_id":         itemID,
			"virtual_media_source_id": res.Session.VirtualMediaSourceID,
			"device_id":               deviceID,
			"route_reason":            res.Decision.Reason,
			"direct_without_session":  directWithoutSessionID,
		},
	)
}

func (h *Handler) handlePlaybackResolveError(
	w http.ResponseWriter,
	r *http.Request,
	ac embyAuthContext,
	ipInfo clientip.Info,
	itemID string,
	res *federation.PlaybackResolution,
	err error,
) {
	var dec scheduler.Decision
	upstreamID := ""
	if res != nil {
		dec = res.Decision
		if dec.Selected != nil {
			upstreamID = dec.Selected.Authorized.Upstream.ID
		}
	}

	switch {
	case errors.Is(err, storage.ErrQuotaExceeded):
		h.recordAudit(r.Context(), "quota_error", "warn", ac.User.ID, upstreamID, ipInfo.ClientRealIP, "emby.playback.quota_exceeded",
			err.Error(),
			map[string]any{
				"virtual_item_id": itemID,
				"route_reason":    dec.Reason,
			},
		)
		writeEmbyError(w, http.StatusTooManyRequests, "quota_exceeded", err.Error())
		return

	case errors.Is(err, scheduler.ErrNoEligibleSource):
		status, code, auditCat, msg := classifyNoEligibleSource(dec)
		h.recordAudit(r.Context(), auditCat, "warn", ac.User.ID, upstreamID, ipInfo.ClientRealIP, "emby.playback.no_eligible_source",
			msg,
			map[string]any{
				"virtual_item_id": itemID,
				"mode":            dec.Mode,
				"evaluations":     dec.Evaluations,
			},
		)
		writeEmbyError(w, status, code, msg)
		return

	case errors.Is(err, device.ErrDeviceBlocked):
		h.recordAudit(r.Context(), "auth", "warn", ac.User.ID, upstreamID, ipInfo.ClientRealIP, "emby.playback.device_blocked",
			"Playback rejected: device is blocked",
			map[string]any{"virtual_item_id": itemID},
		)
		writeEmbyError(w, http.StatusForbidden, "device_blocked", "device is blocked")
		return

	case errors.Is(err, device.ErrDeviceUnauthorized):
		h.recordAudit(r.Context(), "playback", "warn", ac.User.ID, upstreamID, ipInfo.ClientRealIP, "emby.playback.device_unauthorized",
			"Playback rejected: device is not authorized on upstream",
			map[string]any{"virtual_item_id": itemID},
		)
		writeEmbyError(w, http.StatusForbidden, "device_unauthorized", "device is not authorized on upstream")
		return
	}

	h.writeFederationError(w, r, ac, err)
}

func classifyNoEligibleSource(dec scheduler.Decision) (status int, code string, auditCat string, message string) {
	hasQuota := false
	hasDevice := false
	hasPermission := false
	reasons := make([]string, 0, len(dec.Evaluations))

	for _, ev := range dec.Evaluations {
		if ev.ExcludedReason == "" {
			continue
		}
		lower := strings.ToLower(ev.ExcludedReason)
		if strings.Contains(lower, "quota") {
			hasQuota = true
		}
		if strings.Contains(lower, "device") {
			hasDevice = true
		}
		if strings.Contains(lower, "permission") {
			hasPermission = true
		}
		label := ev.UpstreamName
		if label == "" {
			label = ev.UpstreamID
		}
		if label != "" {
			reasons = append(reasons, fmt.Sprintf("%s: %s", label, ev.ExcludedReason))
		} else {
			reasons = append(reasons, ev.ExcludedReason)
		}
	}

	msg := dec.Reason
	if msg == "" {
		msg = "no eligible playback source available"
	}
	if len(reasons) > 0 {
		msg = fmt.Sprintf("%s (%s)", msg, strings.Join(reasons, "; "))
	}

	switch {
	case hasQuota:
		return http.StatusTooManyRequests, "quota_exceeded", "quota_error", msg
	case hasDevice:
		return http.StatusForbidden, "device_unauthorized", "playback", msg
	case hasPermission:
		return http.StatusForbidden, "forbidden", "playback", msg
	default:
		return http.StatusServiceUnavailable, "no_eligible_source", "routing", msg
	}
}

func (h *Handler) writeSessionError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, session.ErrSessionNotFound):
		writeEmbyError(w, http.StatusNotFound, "session_not_found", "playback session not found")
	case errors.Is(err, session.ErrSessionForbidden):
		writeEmbyError(w, http.StatusForbidden, "session_forbidden", "playback session belongs to another user")
	case errors.Is(err, session.ErrSessionAffinityMismatch):
		writeEmbyError(w, http.StatusForbidden, "session_affinity_mismatch", "playback session media affinity mismatch")
	case errors.Is(err, session.ErrSessionInactive):
		writeEmbyError(w, http.StatusGone, "session_inactive", "playback session is no longer active")
	default:
		h.deps.Logger.Error("playback session error", "err", err)
		writeEmbyError(w, http.StatusInternalServerError, "internal_error", "playback session operation failed")
	}
}

func (h *Handler) writeFederationError(w http.ResponseWriter, r *http.Request, ac embyAuthContext, err error) {
	switch {
	case errors.Is(err, storage.ErrQuotaExceeded):
		ipInfo := h.clientIP(r)
		h.recordAudit(r.Context(), "quota_error", "warn", ac.User.ID, "", ipInfo.ClientRealIP, "emby.quota.exceeded", err.Error(), nil)
		writeEmbyError(w, http.StatusTooManyRequests, "quota_exceeded", err.Error())
		return
	case errors.Is(err, device.ErrDeviceBlocked):
		writeEmbyError(w, http.StatusForbidden, "device_blocked", "device is blocked")
		return
	case errors.Is(err, device.ErrDeviceUnauthorized):
		writeEmbyError(w, http.StatusForbidden, "device_unauthorized", "device is not authorized on upstream")
		return
	case errors.Is(err, metadata.ErrItemNotFound):
		writeEmbyError(w, http.StatusNotFound, "item_not_found", "requested item was not found")
		return
	case errors.Is(err, metadata.ErrItemUnauthorized):
		writeEmbyError(w, http.StatusForbidden, "item_unauthorized", "user is not authorized to access this item")
		return
	case errors.Is(err, federation.ErrDownloadNotAllowed):
		writeEmbyError(w, http.StatusForbidden, "download_not_allowed", "user is not authorized to download from this upstream")
		return
	case errors.Is(err, federation.ErrPrimaryCatalogUnavailable):
		userID := ""
		if ac.User != nil {
			userID = ac.User.ID
		}
		reqPath := ""
		if r != nil && r.URL != nil {
			reqPath = r.URL.Path
		}
		h.deps.Logger.Warn("primary catalog server unavailable",
			"user_id", userID,
			"path", reqPath,
			"err", err,
		)
		writeEmbyError(w, http.StatusServiceUnavailable, "primary_catalog_unavailable", "primary catalog server is not configured or not authorized for user")
		return
	case errors.Is(err, federation.ErrPrimaryCatalogOffline):
		userID := ""
		if ac.User != nil {
			userID = ac.User.ID
		}
		reqPath := ""
		if r != nil && r.URL != nil {
			reqPath = r.URL.Path
		}
		h.deps.Logger.Warn("primary catalog server offline",
			"user_id", userID,
			"path", reqPath,
			"err", err,
		)
		writeEmbyError(w, http.StatusServiceUnavailable, "primary_catalog_unavailable", "primary catalog server is currently offline or unreachable")
		return
	case errors.Is(err, federation.ErrNoAuthorizedUpstream):
		userID := ""
		username := ""
		if ac.User != nil {
			userID = ac.User.ID
			username = ac.User.Username
		}
		reqPath := ""
		if r != nil && r.URL != nil {
			reqPath = r.URL.Path
		}
		h.deps.Logger.Warn("emby user has no bound upstream permissions; assign upstreams in Admin -> Users",
			"user_id", userID,
			"username", username,
			"path", reqPath,
		)
		writeEmbyError(w, http.StatusForbidden, "no_authorized_upstream", "user has no authorized upstream server")
		return
	}

	var ue *upstream.UpstreamError
	if errors.As(err, &ue) {
		h.writeUpstreamError(w, r, ac, ue, err)
		return
	}

	if isTimeoutError(err) {
		writeEmbyError(w, http.StatusGatewayTimeout, string(upstream.CategoryNetwork), "upstream request timed out")
		return
	}

	h.deps.Logger.Warn("federation request failed", "user_id", ac.User.ID, "path", r.URL.Path, "err", err)
	writeEmbyError(w, http.StatusBadGateway, "upstream_error", "upstream request failed")
}

func (h *Handler) writeUpstreamError(w http.ResponseWriter, r *http.Request, ac embyAuthContext, ue *upstream.UpstreamError, origErr error) {
	cat := upstream.CategoryOf(origErr)
	status := http.StatusBadGateway
	code := string(cat)
	if code == "" {
		code = string(upstream.CategoryUnknown)
	}
	msg := "upstream server error"

	switch cat {
	case upstream.CategoryNotFound:
		status = http.StatusNotFound
		msg = "requested resource was not found on upstream"
	case upstream.CategoryDeviceUnauthorized:
		status = http.StatusForbidden
		msg = "device is not authorized on upstream"
	case upstream.CategoryIPPolicyRejected:
		status = http.StatusForbidden
		msg = "request rejected by upstream IP policy"
	case upstream.CategoryQuotaExceeded:
		status = http.StatusTooManyRequests
		msg = "upstream playback quota exceeded"
		ipInfo := h.clientIP(r)
		h.recordAudit(r.Context(), "quota_error", "warn", ac.User.ID, "", ipInfo.ClientRealIP, "emby.upstream.quota_exceeded", msg, nil)
	case upstream.CategoryRateLimited:
		status = http.StatusTooManyRequests
		msg = "upstream rate limit exceeded"
	case upstream.CategoryAuthFailed, upstream.CategoryTokenExpired:
		status = http.StatusBadGateway
		msg = "upstream account authentication failed"
	case upstream.CategoryUpstreamServer:
		if ue != nil && ue.StatusCode == http.StatusGatewayTimeout {
			status = http.StatusGatewayTimeout
			msg = "upstream server timed out"
		} else {
			status = http.StatusBadGateway
			msg = "upstream server error"
		}
	case upstream.CategoryNetwork:
		if isTimeoutError(origErr) {
			status = http.StatusGatewayTimeout
			msg = "upstream connection timed out"
		} else {
			status = http.StatusBadGateway
			msg = "failed to reach upstream server"
		}
	default:
		if ue != nil && ue.StatusCode == http.StatusBadRequest {
			status = http.StatusBadRequest
			msg = "upstream rejected request parameters"
		} else {
			status = http.StatusBadGateway
			msg = "unexpected upstream error"
		}
	}

	if ue != nil && ue.RetryAfter > 0 && status == http.StatusTooManyRequests {
		secs := int(math.Ceil(ue.RetryAfter.Seconds()))
		if secs > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(secs))
		}
	}

	h.deps.Logger.Warn("upstream emby call failed",
		"user_id", ac.User.ID,
		"path", r.URL.Path,
		"category", cat,
		"http_status", status,
		"err", origErr,
	)
	writeEmbyError(w, status, code, msg)
}

// --- DTO & Metadata Builders ---

func (h *Handler) buildUserDTO(u *storage.User) map[string]any {
	name := strings.TrimSpace(u.DisplayName)
	if name == "" {
		name = u.Username
	}
	return map[string]any{
		"Name":                      name,
		"ServerId":                  h.serverID(),
		"Id":                        u.ID,
		"HasPassword":               true,
		"HasConfiguredPassword":     true,
		"HasConfiguredEasyPassword": false,
		"EnableAutoLogin":           false,
		"Policy": map[string]any{
			"IsAdministrator":                u.Role == "admin",
			"IsHidden":                       false,
			"IsDisabled":                     !u.Enabled,
			"EnableMediaPlayback":            true,
			"EnableAudioPlaybackTranscoding": false,
			"EnableVideoPlaybackTranscoding": false,
			"EnablePlaybackRemuxing":         false,
			"EnableAllFolders":               true,
			"EnableContentDownloading":       false,
			"EnableRemoteAccess":             true,
			"MaxActiveSessions":              u.MaxConcurrentSessions,
		},
		"Configuration": map[string]any{
			"PlayDefaultAudioTrack":      true,
			"SubtitleMode":               "Default",
			"DisplayCollectionsView":     false,
			"RememberAudioSelections":    true,
			"RememberSubtitleSelections": true,
		},
	}
}

func (h *Handler) buildSessionInfoDTO(u *storage.User, dev *storage.Device, tok *storage.UserToken, ipInfo clientip.Info) map[string]any {
	sessionID := ""
	if tok != nil {
		sessionID = tok.ID
	}
	userName := strings.TrimSpace(u.DisplayName)
	if userName == "" {
		userName = u.Username
	}
	clientName := ""
	deviceID := ""
	deviceName := ""
	appVersion := ""
	if dev != nil {
		if sessionID == "" {
			sessionID = dev.ID
		}
		clientName = dev.ClientName
		deviceID = dev.ClientDeviceID
		deviceName = dev.DeviceName
		appVersion = dev.ClientVersion
	}

	return map[string]any{
		"Id":                    sessionID,
		"UserId":                u.ID,
		"UserName":              userName,
		"Client":                clientName,
		"DeviceId":              deviceID,
		"DeviceName":            deviceName,
		"ApplicationVersion":    appVersion,
		"ServerId":              h.serverID(),
		"RemoteEndPoint":        ipInfo.ClientRealIP,
		"LastActivityDate":      time.Now().UTC().Format(time.RFC3339Nano),
		"IsActive":              true,
		"SupportsRemoteControl": false,
		"PlayableMediaTypes":    []string{"Video", "Audio"},
		"SupportedCommands":     []string{},
	}
}

// --- General Helpers ---

func (h *Handler) serverID() string {
	if s := strings.TrimSpace(h.deps.ServerID); s != "" {
		return s
	}
	return "relay-emby-gateway"
}

func (h *Handler) serverName() string {
	if h.deps.GetServerName != nil {
		if s := strings.TrimSpace(h.deps.GetServerName()); s != "" {
			return s
		}
	}
	return "Relay Gateway"
}

func (h *Handler) publicURL(r *http.Request) string {
	if h.deps.GetPublicURL != nil {
		if s := strings.TrimRight(strings.TrimSpace(h.deps.GetPublicURL()), "/"); s != "" {
			return s
		}
	}
	if r != nil && strings.TrimSpace(r.Host) != "" {
		proto := h.clientIP(r).Proto
		if proto != "http" && proto != "https" {
			proto = "http"
			if r.TLS != nil {
				proto = "https"
			}
		}
		return fmt.Sprintf("%s://%s", proto, strings.TrimSpace(r.Host))
	}
	return ""
}

func (h *Handler) maskLogIPs() bool {
	if h.deps.MaskLogIPs != nil {
		return h.deps.MaskLogIPs()
	}
	return true
}

func (h *Handler) clientIP(r *http.Request) clientip.Info {
	if r == nil {
		return clientip.Info{}
	}
	info := clientip.FromContext(r.Context())
	if info.ClientRealIP != "" || info.RelayInboundIP != "" {
		return info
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

func (h *Handler) recordAudit(ctx context.Context, category, level, actorUserID, upstreamID, rawIP, action, message string, details map[string]any) {
	if h.deps.Store == nil {
		return
	}
	loggedIP := strings.TrimSpace(rawIP)
	if loggedIP != "" && h.maskLogIPs() {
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
		Message:        message,
		DetailsJSON:    detailsJSON,
	}
	if err := h.deps.Store.InsertAuditLog(ctx, entry); err != nil {
		h.deps.Logger.Warn("failed to insert emby audit log", "action", action, "err", err)
	}
}

func readLimitedBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	data, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeEmbyError(w, http.StatusRequestEntityTooLarge, "body_too_large", "request body exceeds maximum allowed size")
			return nil, err
		}
		writeEmbyError(w, http.StatusBadRequest, "invalid_body", "failed to read request body")
		return nil, err
	}
	return data, nil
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

func writeEmbyError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, errorBody{
		Error:   code,
		Message: message,
	})
}

func queryParamCI(q url.Values, name string) string {
	if len(q) == 0 {
		return ""
	}
	if vals, ok := q[name]; ok && len(vals) > 0 {
		if v := strings.TrimSpace(vals[0]); v != "" {
			return v
		}
	}
	for k, vals := range q {
		if strings.EqualFold(k, name) && len(vals) > 0 {
			if v := strings.TrimSpace(vals[0]); v != "" {
				return v
			}
		}
	}
	return ""
}

func extractStringFieldCI(m map[string]any, key string) string {
	for k, v := range m {
		if strings.EqualFold(k, key) {
			if s, ok := v.(string); ok {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func extractInt64FieldCI(m map[string]any, key string) (int64, bool) {
	for k, v := range m {
		if !strings.EqualFold(k, key) || v == nil {
			continue
		}
		switch n := v.(type) {
		case json.Number:
			if i, err := n.Int64(); err == nil {
				return i, true
			}
			if f, err := n.Float64(); err == nil {
				return int64(f), true
			}
		case float64:
			return int64(n), true
		case int64:
			return n, true
		case int:
			return int64(n), true
		case string:
			if i, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64); err == nil {
				return i, true
			}
		}
	}
	return 0, false
}

func extractBoolFieldCI(m map[string]any, key string) (bool, bool) {
	for k, v := range m {
		if !strings.EqualFold(k, key) || v == nil {
			continue
		}
		switch b := v.(type) {
		case bool:
			return b, true
		case string:
			if parsed, err := strconv.ParseBool(strings.TrimSpace(b)); err == nil {
				return parsed, true
			}
		}
	}
	return false, false
}

func isTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}
