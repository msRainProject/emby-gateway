package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"relay/internal/clientip"
	"relay/internal/storage"
	"relay/internal/transport"
	"relay/internal/upstream"
)

type upstreamView struct {
	storage.Upstream
	AllowPrivateCIDRs []string `json:"allow_private_cidrs"`
}

type upstreamAccountView struct {
	ID                  string     `json:"id"`
	UpstreamID          string     `json:"upstream_id"`
	Label               string     `json:"label"`
	AuthMode            string     `json:"auth_mode"`
	OwnerUserID         *string    `json:"owner_user_id,omitempty"`
	UpstreamUserID      string     `json:"upstream_user_id"`
	UpstreamUsername    string     `json:"upstream_username"`
	Enabled             bool       `json:"enabled"`
	MaxPlaybackSessions int        `json:"max_playback_sessions"`
	MaxDevices          int        `json:"max_devices"`
	Status              string     `json:"status"`
	LastError           string     `json:"last_error"`
	HasPassword         bool       `json:"has_password"`
	HasToken            bool       `json:"has_token"`
	LastAuthAt          *time.Time `json:"last_auth_at,omitempty"`
}

type upstreamListItem struct {
	Upstream       upstreamView           `json:"upstream"`
	Health         storage.UpstreamHealth `json:"health"`
	Accounts       []upstreamAccountView  `json:"accounts"`
	ActiveSessions int                    `json:"active_sessions"`
}

type upstreamPayload struct {
	Name                string                  `json:"name"`
	BaseURL             string                  `json:"base_url"`
	Enabled             *bool                   `json:"enabled"`
	Priority            *int                    `json:"priority"`
	PrimaryCatalog      *bool                   `json:"primary_catalog"`
	SearchEnabled       *bool                   `json:"search_enabled"`
	PlaybackEnabled     *bool                   `json:"playback_enabled"`
	ClientIPMode        string                  `json:"client_ip_mode"`
	ForwardRealIP       *bool                   `json:"forward_real_ip"`
	AllowPrivateCIDRs   []string                `json:"allow_private_cidrs"`
	CustomHeadersJSON   *string                 `json:"custom_headers_json"`
	OutboundProxyURL    string                  `json:"outbound_proxy_url"`
	ClientIdentityJSON  *string                 `json:"client_identity_json"`
	ConnectTimeoutMS    *int                    `json:"connect_timeout_ms"`
	RequestTimeoutMS    *int                    `json:"request_timeout_ms"`
	RateLimitRPS        *float64                `json:"rate_limit_rps"`
	MaxPlaybackSessions *int                    `json:"max_playback_sessions"`
	MaxDevices          *int                    `json:"max_devices"`
	MaxOnlineDevices    *int                    `json:"max_online_devices"`
	TransportMode       *string                 `json:"transport_mode"`
	AllowDirectRedirect *bool                   `json:"allow_direct_redirect"`
	AllowTokenRedirect  *bool                   `json:"allow_token_redirect"`
	Account             *upstreamAccountPayload `json:"account"`
	InitialAccount      *upstreamAccountPayload `json:"initial_account"`
}

type upstreamRolesPayload struct {
	PrimaryCatalog  *bool `json:"primary_catalog"`
	SearchEnabled   *bool `json:"search_enabled"`
	PlaybackEnabled *bool `json:"playback_enabled"`
}

type upstreamAccountPayload struct {
	ID                  string  `json:"id"`
	Label               string  `json:"label"`
	AuthMode            string  `json:"auth_mode"`
	OwnerUserID         *string `json:"owner_user_id"`
	UpstreamUsername    string  `json:"upstream_username"`
	Password            string  `json:"password"`
	AccessToken         string  `json:"access_token"`
	UpstreamUserID      *string `json:"upstream_user_id"`
	MaxPlaybackSessions *int    `json:"max_playback_sessions"`
	MaxDevices          *int    `json:"max_devices"`
	Enabled             *bool   `json:"enabled"`
}

func (h *Handler) handleListUpstreams(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	upstreams, err := h.deps.Store.ListUpstreams(ctx)
	if err != nil {
		h.deps.Logger.Error("list upstreams failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load upstreams")
		return
	}

	activeByUpstream := make(map[string]int)
	if sessions, err := h.deps.Store.ListPlaybackSessions(ctx, true, "", 0); err == nil {
		for _, s := range sessions {
			activeByUpstream[s.UpstreamID]++
		}
	}

	items := make([]upstreamListItem, 0, len(upstreams))
	for _, up := range upstreams {
		item, err := h.buildUpstreamListItem(ctx, up, activeByUpstream[up.ID])
		if err != nil {
			h.deps.Logger.Error("build upstream view failed", "upstream_id", up.ID, "err", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to load upstream details")
			return
		}
		items = append(items, item)
	}

	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handler) handleCreateUpstream(w http.ResponseWriter, r *http.Request) {
	var req upstreamPayload
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}

	up, err := buildValidatedUpstream(req, nil)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_upstream", err.Error())
		return
	}

	initAcc := req.Account
	if initAcc == nil {
		initAcc = req.InitialAccount
	}
	var accModel *storage.UpstreamAccount
	var accPlainPassword, accPlainToken string
	if initAcc != nil {
		var err error
		accModel, accPlainPassword, accPlainToken, err = h.validateNewAccountPayload(r.Context(), *initAcc)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_account", err.Error())
			return
		}
	}

	if err := h.deps.Store.CreateUpstream(r.Context(), up); err != nil {
		if isUniqueConstraintErr(err) {
			writeError(w, http.StatusConflict, "conflict", "an upstream with this name already exists")
			return
		}
		h.deps.Logger.Error("create upstream failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to create upstream")
		return
	}

	if accModel != nil {
		accModel.UpstreamID = up.ID
		if err := h.deps.Accounts.CreateAccount(r.Context(), accModel, accPlainPassword, accPlainToken); err != nil {
			_ = h.deps.Store.DeleteUpstream(r.Context(), up.ID)
			h.deps.Logger.Error("create initial upstream account failed", "upstream_id", up.ID, "err", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to create initial upstream account")
			return
		}
	}

	ac, _ := authFromContext(r.Context())
	actorID := ""
	if ac.User != nil {
		actorID = ac.User.ID
	}
	ipInfo := h.resolveClientIP(r)
	h.recordAudit(r.Context(), "upstream_api", "info", actorID, up.ID, ipInfo.ClientRealIP, "upstream.create",
		fmt.Sprintf("Created upstream %q", up.Name),
		map[string]any{
			"name":             up.Name,
			"base_url":         up.BaseURL,
			"client_ip_mode":   up.ClientIPMode,
			"primary_catalog":  up.PrimaryCatalog,
			"search_enabled":   up.SearchEnabled,
			"playback_enabled": up.PlaybackEnabled,
			"has_account":      accModel != nil,
		},
	)

	item, err := h.buildUpstreamListItem(r.Context(), *up, 0)
	if err != nil {
		h.deps.Logger.Error("load created upstream failed", "upstream_id", up.ID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load created upstream")
		return
	}
	h.invalidateFederationCache()
	writeJSON(w, http.StatusCreated, item)
}

func (h *Handler) handleUpdateUpstream(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "invalid_id", "upstream id is required")
		return
	}

	existing, err := h.deps.Store.GetUpstreamByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "upstream not found")
			return
		}
		h.deps.Logger.Error("get upstream failed", "upstream_id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load upstream")
		return
	}

	var req upstreamPayload
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}

	updated, err := buildValidatedUpstream(req, existing)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_upstream", err.Error())
		return
	}
	updated.ID = existing.ID

	if err := h.deps.Store.UpdateUpstream(r.Context(), updated); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "upstream not found")
			return
		}
		if isUniqueConstraintErr(err) {
			writeError(w, http.StatusConflict, "conflict", "an upstream with this name already exists")
			return
		}
		h.deps.Logger.Error("update upstream failed", "upstream_id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to update upstream")
		return
	}

	ac, _ := authFromContext(r.Context())
	actorID := ""
	if ac.User != nil {
		actorID = ac.User.ID
	}
	ipInfo := h.resolveClientIP(r)
	h.recordAudit(r.Context(), "upstream_api", "info", actorID, updated.ID, ipInfo.ClientRealIP, "upstream.update",
		fmt.Sprintf("Updated upstream %q", updated.Name),
		map[string]any{
			"name":              updated.Name,
			"base_url":          updated.BaseURL,
			"enabled":           updated.Enabled,
			"primary_catalog":   updated.PrimaryCatalog,
			"search_enabled":    updated.SearchEnabled,
			"playback_enabled":  updated.PlaybackEnabled,
			"client_ip_mode":    updated.ClientIPMode,
			"ip_forward_status": updated.IPForwardStatus,
		},
	)

	activeCount := 0
	if sessions, err := h.deps.Store.ListPlaybackSessions(r.Context(), true, "", 0); err == nil {
		for _, s := range sessions {
			if s.UpstreamID == updated.ID {
				activeCount++
			}
		}
	}

	item, err := h.buildUpstreamListItem(r.Context(), *updated, activeCount)
	if err != nil {
		h.deps.Logger.Error("reload updated upstream failed", "upstream_id", updated.ID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load updated upstream")
		return
	}
	h.invalidateFederationCache()
	writeJSON(w, http.StatusOK, item)
}

func (h *Handler) handleUpdateUpstreamRoles(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "invalid_id", "upstream id is required")
		return
	}

	var req upstreamRolesPayload
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}

	updated, err := h.deps.Store.UpdateUpstreamRoles(r.Context(), id, req.PrimaryCatalog, req.SearchEnabled, req.PlaybackEnabled)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "upstream not found")
			return
		}
		h.deps.Logger.Error("update upstream roles failed", "upstream_id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to update upstream roles")
		return
	}

	// Switching Primary Catalog or search/playback participation must invalidate cached views/search
	// cleanly while preserving persistent item_mappings, favorites, and playback_history.
	h.invalidateFederationCache()

	ac, _ := authFromContext(r.Context())
	actorID := ""
	if ac.User != nil {
		actorID = ac.User.ID
	}
	ipInfo := h.resolveClientIP(r)
	h.recordAudit(r.Context(), "upstream_api", "info", actorID, updated.ID, ipInfo.ClientRealIP, "upstream.roles.update",
		fmt.Sprintf("Updated roles for upstream %q (primary_catalog=%v, search_enabled=%v, playback_enabled=%v)",
			updated.Name, updated.PrimaryCatalog, updated.SearchEnabled, updated.PlaybackEnabled),
		map[string]any{
			"name":             updated.Name,
			"primary_catalog":  updated.PrimaryCatalog,
			"search_enabled":   updated.SearchEnabled,
			"playback_enabled": updated.PlaybackEnabled,
		},
	)

	activeCount := 0
	if sessions, err := h.deps.Store.ListPlaybackSessions(r.Context(), true, "", 0); err == nil {
		for _, s := range sessions {
			if s.UpstreamID == updated.ID {
				activeCount++
			}
		}
	}

	item, err := h.buildUpstreamListItem(r.Context(), *updated, activeCount)
	if err != nil {
		h.deps.Logger.Error("reload updated upstream roles failed", "upstream_id", updated.ID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load updated upstream")
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (h *Handler) handleDeleteUpstream(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "invalid_id", "upstream id is required")
		return
	}

	if err := h.deps.Store.DeleteUpstream(r.Context(), id); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "upstream not found")
			return
		}
		h.deps.Logger.Error("delete upstream failed", "upstream_id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to delete upstream")
		return
	}

	ac, _ := authFromContext(r.Context())
	actorID := ""
	if ac.User != nil {
		actorID = ac.User.ID
	}
	ipInfo := h.resolveClientIP(r)
	h.recordAudit(r.Context(), "upstream_api", "warn", actorID, id, ipInfo.ClientRealIP, "upstream.delete",
		"Deleted upstream server",
		map[string]any{"upstream_id": id},
	)

	h.invalidateFederationCache()
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleSaveUpstreamAccount(w http.ResponseWriter, r *http.Request) {
	upstreamID := strings.TrimSpace(chi.URLParam(r, "id"))
	if upstreamID == "" {
		writeError(w, http.StatusBadRequest, "invalid_id", "upstream id is required")
		return
	}

	if _, err := h.deps.Store.GetUpstreamByID(r.Context(), upstreamID); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "upstream not found")
			return
		}
		h.deps.Logger.Error("lookup upstream for account failed", "upstream_id", upstreamID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load upstream")
		return
	}

	var req upstreamAccountPayload
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}

	ac, _ := authFromContext(r.Context())
	actorID := ""
	if ac.User != nil {
		actorID = ac.User.ID
	}
	ipInfo := h.resolveClientIP(r)

	accountID := strings.TrimSpace(req.ID)
	if accountID != "" {
		existing, _, err := h.deps.Store.GetUpstreamAccountWithCred(r.Context(), accountID)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				writeError(w, http.StatusNotFound, "not_found", "upstream account not found")
				return
			}
			h.deps.Logger.Error("lookup upstream account failed", "account_id", accountID, "err", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to load upstream account")
			return
		}
		if existing.UpstreamID != upstreamID {
			writeError(w, http.StatusNotFound, "not_found", "upstream account does not belong to this upstream")
			return
		}

		authMode := strings.TrimSpace(req.AuthMode)
		if authMode == "" {
			authMode = existing.AuthMode
		}
		if !isValidAuthMode(authMode) {
			writeError(w, http.StatusBadRequest, "invalid_auth_mode", "auth_mode must be personal, user_binding, or authorized_shared")
			return
		}

		ownerUserID, err := h.validateOwnerUserID(r.Context(), req.OwnerUserID)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_owner_user_id", err.Error())
			return
		}

		label := strings.TrimSpace(req.Label)
		if label == "" {
			label = existing.Label
		}
		upstreamUsername := strings.TrimSpace(req.UpstreamUsername)
		upstreamUserID := existing.UpstreamUserID
		if req.UpstreamUserID != nil && strings.TrimSpace(*req.UpstreamUserID) != "" {
			upstreamUserID = strings.TrimSpace(*req.UpstreamUserID)
		}

		maxSessions := existing.MaxPlaybackSessions
		if req.MaxPlaybackSessions != nil {
			if *req.MaxPlaybackSessions < 0 {
				writeError(w, http.StatusBadRequest, "invalid_quota", "max_playback_sessions must be non-negative")
				return
			}
			maxSessions = *req.MaxPlaybackSessions
		}

		maxDevices := existing.MaxDevices
		if req.MaxDevices != nil {
			if *req.MaxDevices < 0 {
				writeError(w, http.StatusBadRequest, "invalid_quota", "max_devices must be non-negative")
				return
			}
			maxDevices = *req.MaxDevices
		}

		enabled := existing.Enabled
		if req.Enabled != nil {
			enabled = *req.Enabled
		}

		credsUpdated := req.Password != "" || strings.TrimSpace(req.AccessToken) != ""
		status := existing.Status
		lastError := existing.LastError
		if !enabled {
			status = "disabled"
		} else if status == "disabled" || credsUpdated {
			status = "active"
			lastError = ""
		}

		enabledInt := 0
		if enabled {
			enabledInt = 1
		}
		now := time.Now().UTC()
		_, err = h.deps.Store.Writer().ExecContext(r.Context(), `
			UPDATE upstream_accounts
			SET label = ?, auth_mode = ?, owner_user_id = ?, upstream_user_id = ?, upstream_username = ?,
				enabled = ?, max_playback_sessions = ?, max_devices = ?, status = ?, last_error = ?, updated_at = ?
			WHERE id = ? AND upstream_id = ?`,
			label, authMode, ownerUserID, upstreamUserID, upstreamUsername,
			enabledInt, maxSessions, maxDevices, status, lastError, now, existing.ID, upstreamID,
		)
		if err != nil {
			h.deps.Logger.Error("update upstream account metadata failed", "account_id", existing.ID, "err", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to update upstream account")
			return
		}

		if credsUpdated {
			if err := h.deps.Accounts.UpdateCredentials(r.Context(), existing.ID, req.Password, strings.TrimSpace(req.AccessToken)); err != nil {
				h.deps.Logger.Error("update encrypted upstream credentials failed", "account_id", existing.ID, "err", err)
				writeError(w, http.StatusInternalServerError, "internal_error", "failed to update encrypted credentials")
				return
			}
		}

		refreshed, cred, err := h.deps.Store.GetUpstreamAccountWithCred(r.Context(), existing.ID)
		if err != nil {
			h.deps.Logger.Error("reload updated upstream account failed", "account_id", existing.ID, "err", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to load updated account")
			return
		}

		h.recordAudit(r.Context(), "upstream_api", "info", actorID, upstreamID, ipInfo.ClientRealIP, "upstream.account.update",
			fmt.Sprintf("Updated upstream account %q", refreshed.Label),
			map[string]any{
				"account_id":       refreshed.ID,
				"auth_mode":        refreshed.AuthMode,
				"enabled":          refreshed.Enabled,
				"password_updated": req.Password != "",
				"token_updated":    strings.TrimSpace(req.AccessToken) != "",
			},
		)

		h.invalidateFederationCache()
		writeJSON(w, http.StatusOK, toUpstreamAccountView(*refreshed, cred.EncryptedPassword != "", cred.EncryptedAccessToken != ""))
		return
	}

	accModel, plainPassword, plainToken, err := h.validateNewAccountPayload(r.Context(), req)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_account", err.Error())
		return
	}
	accModel.UpstreamID = upstreamID

	if err := h.deps.Accounts.CreateAccount(r.Context(), accModel, plainPassword, plainToken); err != nil {
		h.deps.Logger.Error("create upstream account failed", "upstream_id", upstreamID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to create upstream account")
		return
	}

	h.recordAudit(r.Context(), "upstream_api", "info", actorID, upstreamID, ipInfo.ClientRealIP, "upstream.account.create",
		fmt.Sprintf("Created upstream account %q", accModel.Label),
		map[string]any{
			"account_id":   accModel.ID,
			"auth_mode":    accModel.AuthMode,
			"has_password": plainPassword != "",
			"has_token":    plainToken != "",
		},
	)

	h.invalidateFederationCache()
	writeJSON(w, http.StatusCreated, toUpstreamAccountView(*accModel, plainPassword != "", plainToken != ""))
}

func (h *Handler) handleTestUpstream(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "invalid_id", "upstream id is required")
		return
	}

	up, err := h.deps.Store.GetUpstreamByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "upstream not found")
			return
		}
		h.deps.Logger.Error("lookup upstream for test failed", "upstream_id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load upstream")
		return
	}

	accounts, err := h.deps.Store.ListUpstreamAccounts(r.Context(), up.ID)
	if err != nil {
		h.deps.Logger.Error("list upstream accounts for test failed", "upstream_id", up.ID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load upstream accounts")
		return
	}

	var selectedAcc *storage.UpstreamAccount
	for i := range accounts {
		if accounts[i].Enabled {
			acc := accounts[i]
			selectedAcc = &acc
			break
		}
	}

	ipInfo := h.resolveClientIP(r)
	cc := upstream.CallContext{
		Upstream: *up,
		ClientIP: ipInfo,
	}

	if selectedAcc != nil {
		accLoaded, creds, err := h.deps.Accounts.GetAccountCredentials(r.Context(), selectedAcc.ID)
		if err != nil {
			h.deps.Logger.Error("decrypt upstream credentials for test failed", "upstream_id", up.ID, "account_id", selectedAcc.ID, "err", err)
			writeError(w, http.StatusInternalServerError, "credential_decrypt_error", "failed to decrypt upstream credentials")
			return
		}
		selectedAcc = accLoaded
		cc.Account = *accLoaded
		cc.Password = creds.Password
		cc.AccessToken = creds.AccessToken
	}

	report := h.deps.UpstreamClient.RunDiagnostics(r.Context(), cc)
	now := time.Now().UTC()

	// Persist discovered upstream server info and honest IP forwarding telemetry.
	if report.PublicInfo != nil {
		if sid := strings.TrimSpace(report.PublicInfo.ID); sid != "" {
			up.ServerID = sid
		}
		if ver := strings.TrimSpace(report.PublicInfo.Version); ver != "" {
			up.ServerVersion = ver
		}
	}
	if status := report.IPForward.VerificationStatus; status == clientip.VerifyNotApplicable ||
		status == clientip.VerifyUnverified ||
		status == clientip.VerifyVerified ||
		status == clientip.VerifyRejected {
		up.IPForwardStatus = status
		switch status {
		case clientip.VerifyVerified:
			t := now
			up.IPForwardVerifiedAt = &t
		case clientip.VerifyNotApplicable, clientip.VerifyRejected:
			up.IPForwardVerifiedAt = nil
		}
	}
	up.LastObservedIP = report.IPForward.UpstreamObservedIP

	if err := h.deps.Store.UpdateUpstream(r.Context(), up); err != nil {
		h.deps.Logger.Warn("failed to persist upstream diagnostic metadata", "upstream_id", up.ID, "err", err)
	}

	// Persist account auth outcome and any newly issued upstream access token (encrypted at rest).
	if selectedAcc != nil && report.Connection.OK {
		if report.Auth.OK {
			newUID := selectedAcc.UpstreamUserID
			newToken := ""
			if report.AuthResult != nil {
				if uid := strings.TrimSpace(report.AuthResult.User.ID); uid != "" {
					newUID = uid
				}
				if tok := strings.TrimSpace(report.AuthResult.AccessToken); tok != "" {
					newToken = tok
				}
			}
			if err := h.deps.Accounts.SaveAuthResult(r.Context(), selectedAcc.ID, newUID, "active", "", newToken); err != nil {
				h.deps.Logger.Warn("failed to save upstream auth result", "account_id", selectedAcc.ID, "err", err)
			}
		} else {
			accStatus := "auth_failed"
			if report.Auth.ErrorCategory == string(upstream.CategoryTokenExpired) {
				accStatus = "token_expired"
			}
			if err := h.deps.Accounts.SaveAuthResult(r.Context(), selectedAcc.ID, "", accStatus, report.Auth.Message, ""); err != nil {
				h.deps.Logger.Warn("failed to save upstream auth failure", "account_id", selectedAcc.ID, "err", err)
			}
		}
	}

	// Persist upstream health snapshot.
	prevHealth, _ := h.deps.Store.GetUpstreamHealth(r.Context(), up.ID)
	prevFailures := 0
	if prevHealth != nil {
		prevFailures = prevHealth.ConsecutiveFailures
	}

	rangeSkipped := !report.Range.OK && report.Range.StatusCode == 0 && report.Range.ErrorCategory == ""

	health := &storage.UpstreamHealth{
		UpstreamID:       up.ID,
		LatencyMS:        int(report.LatencyMS),
		APILatencyMS:     int(report.LatencyMS),
		LastCheckAt:      &now,
		LastErrorCode:    report.ErrorCategory,
		LastErrorMessage: firstDiagnosticError(report),
		RangeSupported:   report.Range.OK && report.Range.StatusCode == http.StatusPartialContent,
	}
	switch {
	case !report.Connection.OK:
		health.Status = "offline"
		health.ConsecutiveFailures = prevFailures + 1
	case report.Auth.OK && report.API.OK && (report.Range.OK || rangeSkipped):
		health.Status = "online"
		health.ConsecutiveFailures = 0
		health.LastSuccessAt = &now
		health.LastErrorMessage = ""
	default:
		health.Status = "degraded"
		health.ConsecutiveFailures = prevFailures + 1
	}

	if err := h.deps.Store.UpsertUpstreamHealth(r.Context(), health); err != nil {
		h.deps.Logger.Warn("failed to persist upstream health", "upstream_id", up.ID, "err", err)
	}

	ac, _ := authFromContext(r.Context())
	actorID := ""
	if ac.User != nil {
		actorID = ac.User.ID
	}
	auditCategory := "upstream_api"
	auditLevel := "info"
	if !report.Connection.OK {
		auditCategory = "network_error"
		auditLevel = "error"
	} else if !report.Auth.OK || !report.API.OK || (!report.Range.OK && !rangeSkipped) {
		auditLevel = "warn"
	}
	h.recordAudit(r.Context(), auditCategory, auditLevel, actorID, up.ID, ipInfo.ClientRealIP, "upstream.test",
		fmt.Sprintf("Diagnostic probe completed for %q (health=%s)", up.Name, health.Status),
		map[string]any{
			"health_status":     health.Status,
			"connection_ok":     report.Connection.OK,
			"auth_ok":           report.Auth.OK,
			"api_ok":            report.API.OK,
			"range_ok":          report.Range.OK,
			"ip_forward_status": report.IPForward.VerificationStatus,
			"error_category":    report.ErrorCategory,
			"latency_ms":        report.LatencyMS,
		},
	)

	// CRITICAL: Never expose upstream plaintext AccessToken in API responses.
	sanitized := report
	sanitized.AuthResult = nil

	writeJSON(w, http.StatusOK, sanitized)
}

func (h *Handler) buildUpstreamListItem(ctx context.Context, up storage.Upstream, activeSessions int) (upstreamListItem, error) {
	health, err := h.deps.Store.GetUpstreamHealth(ctx, up.ID)
	if err != nil {
		return upstreamListItem{}, err
	}

	accounts, err := h.deps.Store.ListUpstreamAccounts(ctx, up.ID)
	if err != nil {
		return upstreamListItem{}, err
	}

	accViews := make([]upstreamAccountView, 0, len(accounts))
	for _, acc := range accounts {
		hasPassword, hasToken, flagErr := h.deps.Accounts.CredentialFlags(ctx, acc.ID)
		if flagErr != nil {
			h.deps.Logger.Warn("load credential flags failed", "account_id", acc.ID, "err", flagErr)
		}
		accViews = append(accViews, toUpstreamAccountView(acc, hasPassword, hasToken))
	}

	return upstreamListItem{
		Upstream: upstreamView{
			Upstream:          up,
			AllowPrivateCIDRs: parseCIDRsJSON(up.AllowPrivateCIDRsJSON),
		},
		Health:         *health,
		Accounts:       accViews,
		ActiveSessions: activeSessions,
	}, nil
}

func toUpstreamAccountView(acc storage.UpstreamAccount, hasPassword, hasToken bool) upstreamAccountView {
	return upstreamAccountView{
		ID:                  acc.ID,
		UpstreamID:          acc.UpstreamID,
		Label:               acc.Label,
		AuthMode:            acc.AuthMode,
		OwnerUserID:         acc.OwnerUserID,
		UpstreamUserID:      acc.UpstreamUserID,
		UpstreamUsername:    acc.UpstreamUsername,
		Enabled:             acc.Enabled,
		MaxPlaybackSessions: acc.MaxPlaybackSessions,
		MaxDevices:          acc.MaxDevices,
		Status:              acc.Status,
		LastError:           acc.LastError,
		HasPassword:         hasPassword,
		HasToken:            hasToken,
		LastAuthAt:          acc.LastAuthAt,
	}
}

func buildValidatedUpstream(req upstreamPayload, existing *storage.Upstream) (*storage.Upstream, error) {
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return nil, errors.New("upstream name is required")
	}

	rawURL := strings.TrimSpace(req.BaseURL)
	if _, err := upstream.ValidateUpstreamURL(rawURL); err != nil {
		return nil, err
	}
	baseURL := strings.TrimRight(rawURL, "/")

	ipMode := strings.TrimSpace(req.ClientIPMode)
	if ipMode == "" {
		if existing != nil && existing.ClientIPMode != "" {
			ipMode = existing.ClientIPMode
		} else {
			ipMode = clientip.ModeStandard
		}
	}
	if ipMode != clientip.ModeStandard && ipMode != clientip.ModeTrustedForward {
		return nil, fmt.Errorf("client_ip_mode must be %q or %q", clientip.ModeStandard, clientip.ModeTrustedForward)
	}

	forwardRealIP := false
	if ipMode == clientip.ModeTrustedForward {
		if req.ForwardRealIP != nil {
			forwardRealIP = *req.ForwardRealIP
		} else if existing != nil {
			forwardRealIP = existing.ForwardRealIP
		}
	}

	proxyURL := strings.TrimSpace(req.OutboundProxyURL)
	if proxyURL != "" {
		if err := validateOutboundProxyURL(proxyURL); err != nil {
			return nil, err
		}
	}

	var cidrsJSON string
	if req.AllowPrivateCIDRs != nil {
		cleaned := make([]string, 0, len(req.AllowPrivateCIDRs))
		for _, c := range req.AllowPrivateCIDRs {
			if trimmed := strings.TrimSpace(c); trimmed != "" {
				cleaned = append(cleaned, trimmed)
			}
		}
		if _, err := clientip.ParseCIDRs(cleaned); err != nil {
			return nil, fmt.Errorf("invalid allow_private_cidrs: %w", err)
		}
		encoded, err := json.Marshal(cleaned)
		if err != nil {
			return nil, fmt.Errorf("encode allow_private_cidrs: %w", err)
		}
		cidrsJSON = string(encoded)
	} else if existing != nil {
		cidrsJSON = existing.AllowPrivateCIDRsJSON
	} else {
		cidrsJSON = "[]"
	}

	customHeadersJSON := "{}"
	if existing != nil && existing.CustomHeadersJSON != "" {
		customHeadersJSON = existing.CustomHeadersJSON
	}
	if req.CustomHeadersJSON != nil {
		trimmed := strings.TrimSpace(*req.CustomHeadersJSON)
		if trimmed == "" {
			customHeadersJSON = "{}"
		} else {
			var parsed map[string]string
			if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
				return nil, fmt.Errorf("invalid custom_headers_json: %w", err)
			}
			customHeadersJSON = trimmed
		}
	}

	clientIdentityJSON := "{}"
	if existing != nil && existing.ClientIdentityJSON != "" {
		clientIdentityJSON = existing.ClientIdentityJSON
	}
	if req.ClientIdentityJSON != nil {
		trimmed := strings.TrimSpace(*req.ClientIdentityJSON)
		if trimmed == "" {
			clientIdentityJSON = "{}"
		} else {
			var parsed map[string]any
			if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
				return nil, fmt.Errorf("invalid client_identity_json: %w", err)
			}
			clientIdentityJSON = trimmed
		}
	}

	var up storage.Upstream
	if existing != nil {
		up = *existing
	} else {
		up.Enabled = true
		up.Priority = 100
		up.SearchEnabled = true
		up.PlaybackEnabled = true
		up.ConnectTimeoutMS = 10000
		up.RequestTimeoutMS = 30000
		up.RateLimitRPS = 20
		up.MaxPlaybackSessions = 10
		up.MaxDevices = 20
		up.MaxOnlineDevices = 10
		up.LibraryScopeJSON = "[]"
		up.AllowAutoSchedule = true
		up.TransportMode = transport.PolicyInherit
		up.AllowDirectRedirect = true
		up.AllowTokenRedirect = true
		up.DirectRedirectStatus = transport.StatusUnknown
	}

	up.Name = name
	up.BaseURL = baseURL
	if req.Enabled != nil {
		up.Enabled = *req.Enabled
	}
	if req.Priority != nil {
		up.Priority = *req.Priority
	}
	if req.PrimaryCatalog != nil || req.SearchEnabled != nil || req.PlaybackEnabled != nil {
		up.RolesExplicit = true
	}
	if req.PrimaryCatalog != nil {
		up.PrimaryCatalog = *req.PrimaryCatalog
	}
	if req.SearchEnabled != nil {
		up.SearchEnabled = *req.SearchEnabled
	}
	if req.PlaybackEnabled != nil {
		up.PlaybackEnabled = *req.PlaybackEnabled
	}
	if req.TransportMode != nil {
		norm, ok := transport.NormalizePolicyMode(*req.TransportMode, true)
		if !ok {
			return nil, errors.New("transport_mode must be inherit, auto, direct, or proxy (relay); redirect is stored as direct")

		}
		up.TransportMode = norm
	} else if up.TransportMode == "" {
		up.TransportMode = transport.PolicyInherit
	}
	if req.AllowDirectRedirect != nil {
		up.AllowDirectRedirect = *req.AllowDirectRedirect
	}
	if req.AllowTokenRedirect != nil {
		up.AllowTokenRedirect = *req.AllowTokenRedirect
	}
	up.ClientIPMode = ipMode
	up.ForwardRealIP = forwardRealIP
	up.AllowPrivateCIDRsJSON = cidrsJSON
	up.CustomHeadersJSON = customHeadersJSON
	up.OutboundProxyURL = proxyURL
	up.ClientIdentityJSON = clientIdentityJSON

	if req.ConnectTimeoutMS != nil {
		if *req.ConnectTimeoutMS < 0 {
			return nil, errors.New("connect_timeout_ms must be non-negative")
		}
		if *req.ConnectTimeoutMS > 0 {
			up.ConnectTimeoutMS = *req.ConnectTimeoutMS
		}
	}
	if req.RequestTimeoutMS != nil {
		if *req.RequestTimeoutMS < 0 {
			return nil, errors.New("request_timeout_ms must be non-negative")
		}
		if *req.RequestTimeoutMS > 0 {
			up.RequestTimeoutMS = *req.RequestTimeoutMS
		}
	}
	if req.RateLimitRPS != nil {
		if *req.RateLimitRPS < 0 {
			return nil, errors.New("rate_limit_rps must be non-negative")
		}
		if *req.RateLimitRPS > 0 {
			up.RateLimitRPS = *req.RateLimitRPS
		}
	}
	if req.MaxPlaybackSessions != nil {
		if *req.MaxPlaybackSessions < 0 {
			return nil, errors.New("max_playback_sessions must be non-negative")
		}
		up.MaxPlaybackSessions = *req.MaxPlaybackSessions
	}
	if req.MaxDevices != nil {
		if *req.MaxDevices < 0 {
			return nil, errors.New("max_devices must be non-negative")
		}
		up.MaxDevices = *req.MaxDevices
	}
	if req.MaxOnlineDevices != nil {
		if *req.MaxOnlineDevices < 0 {
			return nil, errors.New("max_online_devices must be non-negative")
		}
		up.MaxOnlineDevices = *req.MaxOnlineDevices
	}

	// Preserve or reset ip_forward_status honestly based on policy changes.
	if ipMode == clientip.ModeStandard || !forwardRealIP {
		up.IPForwardStatus = clientip.VerifyNotApplicable
		up.IPForwardVerifiedAt = nil
		up.LastObservedIP = ""
	} else {
		wasForwarding := existing != nil &&
			existing.ClientIPMode == clientip.ModeTrustedForward &&
			existing.ForwardRealIP
		targetChanged := existing != nil &&
			(existing.BaseURL != baseURL || existing.OutboundProxyURL != proxyURL)
		if !wasForwarding || targetChanged || existing.IPForwardStatus == "" || existing.IPForwardStatus == clientip.VerifyNotApplicable {
			up.IPForwardStatus = clientip.VerifyUnverified
			up.IPForwardVerifiedAt = nil
			up.LastObservedIP = ""
		} else {
			up.IPForwardStatus = existing.IPForwardStatus
			up.IPForwardVerifiedAt = existing.IPForwardVerifiedAt
			up.LastObservedIP = existing.LastObservedIP
		}
	}

	return &up, nil
}

func (h *Handler) validateNewAccountPayload(ctx context.Context, req upstreamAccountPayload) (*storage.UpstreamAccount, string, string, error) {
	authMode := strings.TrimSpace(req.AuthMode)
	if authMode == "" {
		authMode = "user_binding"
	}
	if !isValidAuthMode(authMode) {
		return nil, "", "", errors.New("auth_mode must be personal, user_binding, or authorized_shared")
	}

	ownerUserID, err := h.validateOwnerUserID(ctx, req.OwnerUserID)
	if err != nil {
		return nil, "", "", err
	}

	username := strings.TrimSpace(req.UpstreamUsername)
	token := strings.TrimSpace(req.AccessToken)
	label := strings.TrimSpace(req.Label)
	if label == "" {
		if username != "" {
			label = username
		} else {
			label = "Primary Account"
		}
	}

	upstreamUserID := ""
	if req.UpstreamUserID != nil {
		upstreamUserID = strings.TrimSpace(*req.UpstreamUserID)
	}

	maxSessions := 2
	if req.MaxPlaybackSessions != nil {
		if *req.MaxPlaybackSessions < 0 {
			return nil, "", "", errors.New("max_playback_sessions must be non-negative")
		}
		maxSessions = *req.MaxPlaybackSessions
	}

	maxDevices := 5
	if req.MaxDevices != nil {
		if *req.MaxDevices < 0 {
			return nil, "", "", errors.New("max_devices must be non-negative")
		}
		maxDevices = *req.MaxDevices
	}

	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	status := "active"
	if !enabled {
		status = "disabled"
	}

	acc := &storage.UpstreamAccount{
		Label:               label,
		AuthMode:            authMode,
		OwnerUserID:         ownerUserID,
		UpstreamUserID:      upstreamUserID,
		UpstreamUsername:    username,
		Enabled:             enabled,
		MaxPlaybackSessions: maxSessions,
		MaxDevices:          maxDevices,
		Status:              status,
	}
	return acc, req.Password, token, nil
}

func (h *Handler) validateOwnerUserID(ctx context.Context, raw *string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	trimmed := strings.TrimSpace(*raw)
	if trimmed == "" {
		return nil, nil
	}
	if _, err := h.deps.Store.GetUserByID(ctx, trimmed); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, errors.New("owner_user_id does not reference an existing user")
		}
		return nil, fmt.Errorf("lookup owner_user_id: %w", err)
	}
	return &trimmed, nil
}

func validateOutboundProxyURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid outbound_proxy_url: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return fmt.Errorf("unsupported outbound_proxy_url scheme %q", u.Scheme)
	}
	if strings.TrimSpace(u.Hostname()) == "" {
		return errors.New("outbound_proxy_url missing host")
	}
	return nil
}

func parseCIDRsJSON(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" {
		return []string{}
	}
	var cidrs []string
	if err := json.Unmarshal([]byte(trimmed), &cidrs); err != nil || cidrs == nil {
		return []string{}
	}
	return cidrs
}

func firstDiagnosticError(r upstream.DiagnosticReport) string {
	for _, step := range []upstream.TestStep{r.Connection, r.Auth, r.API, r.Range} {
		if !step.OK && strings.TrimSpace(step.Message) != "" {
			return step.Message
		}
	}
	return ""
}
