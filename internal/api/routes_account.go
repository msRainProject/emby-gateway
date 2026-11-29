package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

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

	writeJSON(w, http.StatusOK, accountSummaryResponse{
		User:                ac.User,
		PublicURL:           publicURL,
		EmbyEndpoint:        embyEndpoint,
		AuthorizedUpstreams: upViews,
		Devices:             devices,
		ActiveSessions:      sessions,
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
