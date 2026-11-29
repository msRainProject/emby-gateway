package api

import (
	"errors"
	"net/http"
	"strings"

	"relay/internal/auth"
	"relay/internal/config"
	"relay/internal/storage"
)

type setupStatusResponse struct {
	SetupRequired bool   `json:"setup_required"`
	ServerName    string `json:"server_name"`
	Version       string `json:"version"`
}

type setupAdminRequest struct {
	SetupToken  string `json:"setup_token"`
	Username    string `json:"username"`
	Password    string `json:"password"`
	DisplayName string `json:"display_name"`
}

type loginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type authResponse struct {
	User      *storage.User `json:"user"`
	Token     string        `json:"token"`
	CSRFToken string        `json:"csrf_token"`
}

type authMeResponse struct {
	User         *storage.User `json:"user"`
	PublicURL    string        `json:"public_url"`
	EmbyEndpoint string        `json:"emby_endpoint"`
	ServerName   string        `json:"server_name"`
	Version      string        `json:"version"`
}

func (h *Handler) handleSetupStatus(w http.ResponseWriter, r *http.Request) {
	setupRequired, err := h.deps.Auth.SetupRequired(r.Context())
	if err != nil {
		h.deps.Logger.Error("check setup status failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to check setup status")
		return
	}

	s := h.CurrentSettings()
	writeJSON(w, http.StatusOK, setupStatusResponse{
		SetupRequired: setupRequired,
		ServerName:    s.ServerName,
		Version:       config.Version,
	})
}

func (h *Handler) handleSetupAdmin(w http.ResponseWriter, r *http.Request) {
	var req setupAdminRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}

	ipInfo := h.resolveClientIP(r)
	user, rawToken, err := h.deps.Auth.SetupInitialAdmin(
		r.Context(),
		strings.TrimSpace(req.SetupToken),
		req.Username,
		req.DisplayName,
		req.Password,
	)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrSetupAlreadyDone):
			writeError(w, http.StatusConflict, "setup_already_done", "initial setup has already been completed")
		case errors.Is(err, auth.ErrInvalidSetupToken):
			h.recordAudit(r.Context(), "auth", "warn", "", "", ipInfo.ClientRealIP, "setup.admin.failed", "Initial setup rejected: invalid setup token", nil)
			writeError(w, http.StatusForbidden, "invalid_setup_token", "invalid setup token")
		case errors.Is(err, auth.ErrWeakPassword):
			writeError(w, http.StatusBadRequest, "weak_password", err.Error())
		case isUniqueConstraintErr(err):
			writeError(w, http.StatusConflict, "conflict", "username already exists")
		case strings.Contains(err.Error(), "username"):
			writeError(w, http.StatusBadRequest, "invalid_username", err.Error())
		default:
			h.deps.Logger.Error("initial admin setup failed", "err", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to complete initial setup")
		}
		return
	}

	h.recordAudit(r.Context(), "auth", "info", user.ID, "", ipInfo.ClientRealIP, "setup.admin.completed",
		"Initial administrator account created",
		map[string]any{
			"username": user.Username,
			"role":     user.Role,
		},
	)

	writeJSON(w, http.StatusCreated, authResponse{
		User:      user,
		Token:     rawToken,
		CSRFToken: auth.CSRFToken(rawToken),
	})
}

func (h *Handler) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req loginRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}

	ipInfo := h.resolveClientIP(r)
	user, err := h.deps.Auth.Authenticate(r.Context(), req.Username, req.Password, ipInfo.ClientRealIP)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrRateLimited):
			h.recordAudit(r.Context(), "auth", "warn", "", "", ipInfo.ClientRealIP, "auth.login.rate_limited",
				"Web login rate limited",
				map[string]any{"username": strings.TrimSpace(req.Username)},
			)
			writeError(w, http.StatusTooManyRequests, "rate_limited", "too many authentication attempts; try again later")
		case errors.Is(err, auth.ErrInvalidCredentials):
			h.recordAudit(r.Context(), "auth", "warn", "", "", ipInfo.ClientRealIP, "auth.login.failed",
				"Invalid web login credentials",
				map[string]any{"username": strings.TrimSpace(req.Username)},
			)
			writeError(w, http.StatusUnauthorized, "invalid_credentials", "invalid username or password")
		case errors.Is(err, auth.ErrUserDisabled):
			h.recordAudit(r.Context(), "auth", "warn", "", "", ipInfo.ClientRealIP, "auth.login.disabled",
				"Disabled user attempted web login",
				map[string]any{"username": strings.TrimSpace(req.Username)},
			)
			writeError(w, http.StatusForbidden, "user_disabled", "user account is disabled")
		case errors.Is(err, auth.ErrUserExpired):
			h.recordAudit(r.Context(), "auth", "warn", "", "", ipInfo.ClientRealIP, "auth.login.expired",
				"Expired user attempted web login",
				map[string]any{"username": strings.TrimSpace(req.Username)},
			)
			writeError(w, http.StatusForbidden, "user_expired", "user account has expired")
		default:
			h.deps.Logger.Error("web login failed", "err", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "authentication failed")
		}
		return
	}

	rawToken, _, err := h.deps.Auth.IssueToken(r.Context(), user.ID, nil, "web", "web-login")
	if err != nil {
		h.deps.Logger.Error("issue web token failed", "user_id", user.ID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to issue session token")
		return
	}

	h.recordAudit(r.Context(), "auth", "info", user.ID, "", ipInfo.ClientRealIP, "auth.login.success",
		"Web session authenticated",
		map[string]any{
			"username": user.Username,
			"role":     user.Role,
		},
	)

	writeJSON(w, http.StatusOK, authResponse{
		User:      user,
		Token:     rawToken,
		CSRFToken: auth.CSRFToken(rawToken),
	})
}

func (h *Handler) handleLogout(w http.ResponseWriter, r *http.Request) {
	ac, ok := authFromContext(r.Context())
	if !ok || ac.User == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}

	if err := h.deps.Auth.RevokeToken(r.Context(), ac.RawToken); err != nil {
		h.deps.Logger.Error("revoke web token failed", "user_id", ac.User.ID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to revoke token")
		return
	}

	ipInfo := h.resolveClientIP(r)
	h.recordAudit(r.Context(), "auth", "info", ac.User.ID, "", ipInfo.ClientRealIP, "auth.logout",
		"Web session signed out",
		map[string]any{"username": ac.User.Username},
	)

	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleAuthMe(w http.ResponseWriter, r *http.Request) {
	ac, ok := authFromContext(r.Context())
	if !ok || ac.User == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}

	s := h.CurrentSettings()
	publicURL, embyEndpoint := h.resolvePublicEndpoints(r)

	writeJSON(w, http.StatusOK, authMeResponse{
		User:         ac.User,
		PublicURL:    publicURL,
		EmbyEndpoint: embyEndpoint,
		ServerName:   s.ServerName,
		Version:      config.Version,
	})
}
