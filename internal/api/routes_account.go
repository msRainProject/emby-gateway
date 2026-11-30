package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"relay/internal/auth"
	"relay/internal/session"
	"relay/internal/storage"
)

type accountAuthorizedUpstream struct {
	ID           string `json:"id"`
	UpstreamID   string `json:"upstream_id"`
	Name         string `json:"name"`
	UpstreamName string `json:"upstream_name"`
	Status       string `json:"status"`
	HealthStatus string `json:"health_status"`
	AccessMode   string `json:"access_mode"`
	CanPlayback  bool   `json:"can_playback"`
	Enabled      bool   `json:"enabled"`
	LatencyMS    int    `json:"latency_ms"`
	AccountLabel string `json:"account_label"`
}

type accountSummaryResponse struct {
	User                *storage.User               `json:"user"`
	PublicURL           string                      `json:"public_url"`
	EmbyEndpoint        string                      `json:"emby_endpoint"`
	AuthorizedUpstreams []accountAuthorizedUpstream `json:"authorized_upstreams"`
	Devices             []storage.Device            `json:"devices"`
	ActiveSessions      []sessionView               `json:"active_sessions"`
	OIDCEnabled         bool                        `json:"oidc_enabled"`
	OIDCProviderName    string                      `json:"oidc_provider_name,omitempty"`
	OIDCIdentity        *storage.UserOIDCIdentity   `json:"oidc_identity,omitempty"`
}

type accountChangePasswordRequest struct {
	CurrentPassword string `json:"current_password"`
	NewPassword     string `json:"new_password"`
}

type accountChangePasswordResponse struct {
	User          *storage.User `json:"user"`
	Token         string        `json:"token"`
	CSRFToken     string        `json:"csrf_token"`
	RevokedTokens int64         `json:"revoked_tokens"`
}

func (h *Handler) handleAccountSummary(w http.ResponseWriter, r *http.Request) {
	ac, ok := authFromContext(r.Context())
	if !ok || ac.User == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}

	ctx := r.Context()
	userID := ac.User.ID

	authorized, err := h.deps.Store.ListAuthorizedUpstreamsForUser(ctx, userID)
	if err != nil {
		h.deps.Logger.Error("load account authorized upstreams failed", "user_id", userID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load authorized upstreams")
		return
	}

	upViews := make([]accountAuthorizedUpstream, 0, len(authorized))
	for _, au := range authorized {
		healthStatus := au.Health.Status
		if healthStatus == "" {
			healthStatus = "unknown"
		}
		upViews = append(upViews, accountAuthorizedUpstream{
			ID:           au.Upstream.ID,
			UpstreamID:   au.Upstream.ID,
			Name:         au.Upstream.Name,
			UpstreamName: au.Upstream.Name,
			Status:       healthStatus,
			HealthStatus: healthStatus,
			AccessMode:   au.Permission.AccessMode,
			CanPlayback:  au.Permission.CanPlayback,
			Enabled:      au.Permission.Enabled && au.Upstream.Enabled && au.Account.Enabled,
			LatencyMS:    au.Health.LatencyMS,
			AccountLabel: au.Account.Label,
		})
	}

	devices, err := h.deps.Store.ListDevices(ctx, userID)
	if err != nil {
		h.deps.Logger.Error("load account devices failed", "user_id", userID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load devices")
		return
	}
	if devices == nil {
		devices = []storage.Device{}
	}

	rawSessions, err := h.deps.Store.ListPlaybackSessions(ctx, true, userID, 100)
	if err != nil {
		h.deps.Logger.Error("load account sessions failed", "user_id", userID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load active sessions")
		return
	}

	sessions := make([]sessionView, 0, len(rawSessions))
	for _, s := range rawSessions {
		conns := h.sessionHTTPConns(s.ID)
		sessions = append(sessions, sessionView{
			PlaybackSession:       s,
			HTTPConnections:       conns,
			ActiveHTTPConnections: conns,
		})
	}

	publicURL, embyEndpoint := h.resolvePublicEndpoints(r)

	var oidcEnabled bool
	var oidcProviderName string
	var oidcIdentity *storage.UserOIDCIdentity
	if h.deps.OIDC != nil {
		opts := h.deps.OIDC.Options()
		oidcEnabled = opts.Enabled
		oidcProviderName = opts.ProviderName
		if rec, oErr := h.deps.OIDC.GetUserIdentity(ctx, userID); oErr == nil {
			oidcIdentity = rec
		} else {
			h.deps.Logger.Warn("load account oidc identity failed", "user_id", userID, "err", oErr)
		}
	}

	writeJSON(w, http.StatusOK, accountSummaryResponse{
		User:                ac.User,
		PublicURL:           publicURL,
		EmbyEndpoint:        embyEndpoint,
		AuthorizedUpstreams: upViews,
		Devices:             devices,
		ActiveSessions:      sessions,
		OIDCEnabled:         oidcEnabled,
		OIDCProviderName:    oidcProviderName,
		OIDCIdentity:        oidcIdentity,
	})
}

func (h *Handler) handleAccountChangePassword(w http.ResponseWriter, r *http.Request) {
	ac, ok := authFromContext(r.Context())
	if !ok || ac.User == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}

	var req accountChangePasswordRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}

	ipInfo := h.resolveClientIP(r)
	updatedUser, newToken, revoked, err := h.deps.Auth.ChangePassword(
		r.Context(),
		ac.User.ID,
		req.CurrentPassword,
		req.NewPassword,
		ipInfo.ClientRealIP,
	)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrRateLimited):
			writeError(w, http.StatusTooManyRequests, "rate_limited", "too many password verification attempts; try again later")
		case errors.Is(err, auth.ErrInvalidCredentials):
			h.recordAudit(r.Context(), "auth", "warn", ac.User.ID, "", ipInfo.ClientRealIP, "account.password.change_failed",
				"Self-service password change rejected: invalid current password", nil)
			writeError(w, http.StatusUnauthorized, "invalid_credentials", "current password is incorrect")
		case errors.Is(err, auth.ErrWeakPassword):
			writeError(w, http.StatusBadRequest, "weak_password", err.Error())
		case errors.Is(err, auth.ErrUserDisabled):
			writeError(w, http.StatusForbidden, "user_disabled", "user account is disabled")
		case errors.Is(err, auth.ErrUserExpired):
			writeError(w, http.StatusForbidden, "user_expired", "user account has expired")
		default:
			h.deps.Logger.Error("self-service password change failed", "user_id", ac.User.ID, "err", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to update password")
		}
		return
	}

	h.recordAudit(r.Context(), "auth", "info", ac.User.ID, "", ipInfo.ClientRealIP, "account.password.changed",
		"User rotated local/Emby password from account portal",
		map[string]any{
			"username":       updatedUser.Username,
			"revoked_tokens": revoked,
		},
	)

	writeJSON(w, http.StatusOK, accountChangePasswordResponse{
		User:          updatedUser,
		Token:         newToken,
		CSRFToken:     auth.CSRFToken(newToken),
		RevokedTokens: revoked,
	})
}

func (h *Handler) handleAccountTerminateSession(w http.ResponseWriter, r *http.Request) {
	ac, ok := authFromContext(r.Context())
	if !ok || ac.User == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}

	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "invalid_id", "session id is required")
		return
	}

	// Strictly enforce per-user ownership inside session.Manager.TerminateByUser.
	if err := h.deps.Sessions.TerminateByUser(r.Context(), id, ac.User.ID); err != nil {
		switch {
		case errors.Is(err, session.ErrSessionNotFound):
			writeError(w, http.StatusNotFound, "not_found", "playback session not found")
		case errors.Is(err, session.ErrSessionForbidden):
			writeError(w, http.StatusForbidden, "forbidden", "cannot terminate another user's playback session")
		default:
			h.deps.Logger.Error("user terminate own session failed", "user_id", ac.User.ID, "session_id", id, "err", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to terminate playback session")
		}
		return
	}

	ipInfo := h.resolveClientIP(r)
	h.recordAudit(r.Context(), "playback", "info", ac.User.ID, "", ipInfo.ClientRealIP, "account.session.terminate",
		"User terminated own playback session",
		map[string]any{"session_id": id},
	)

	w.WriteHeader(http.StatusNoContent)
}
