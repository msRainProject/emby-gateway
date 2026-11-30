package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"relay/internal/auth"
	"relay/internal/quota"
	"relay/internal/session"
	"relay/internal/storage"
	"relay/internal/userstate"
)

type userListItem struct {
	User         storage.User                `json:"user"`
	Permissions  []storage.UserPermission    `json:"permissions"`
	StateSummary *userstate.UserStateSummary `json:"state_summary,omitempty"`
	OIDCIdentity *storage.UserOIDCIdentity   `json:"oidc_identity,omitempty"`
}

type createUserPayload struct {
	Username              string  `json:"username"`
	DisplayName           string  `json:"display_name"`
	Password              string  `json:"password"`
	Role                  string  `json:"role"`
	AuthMode              string  `json:"auth_mode"`
	Enabled               *bool   `json:"enabled"`
	ExpiresAt             *string `json:"expires_at"`
	MaxConcurrentSessions *int    `json:"max_concurrent_sessions"`
	MaxDevices            *int    `json:"max_devices"`
	BandwidthLimitBPS     *int64  `json:"bandwidth_limit_bps"`
	TrafficLimitBytes     *int64  `json:"traffic_limit_bytes"`
}

type updateUserPayload struct {
	DisplayName           *string `json:"display_name"`
	Password              string  `json:"password"`
	Role                  string  `json:"role"`
	AuthMode              string  `json:"auth_mode"`
	Enabled               *bool   `json:"enabled"`
	ExpiresAt             *string `json:"expires_at"`
	MaxConcurrentSessions *int    `json:"max_concurrent_sessions"`
	MaxDevices            *int    `json:"max_devices"`
	BandwidthLimitBPS     *int64  `json:"bandwidth_limit_bps"`
	TrafficLimitBytes     *int64  `json:"traffic_limit_bytes"`
}

type userPermissionPayload struct {
	UpstreamID           string `json:"upstream_id"`
	UpstreamAccountID    string `json:"upstream_account_id"`
	AccessMode           string `json:"access_mode"`
	AllowedLibrariesJSON string `json:"allowed_libraries_json"`
	CanPlayback          *bool  `json:"can_playback"`
	CanDownload          *bool  `json:"can_download"`
	Enabled              *bool  `json:"enabled"`
}

type deviceListItem struct {
	Device         storage.Device                `json:"device"`
	Authorizations []storage.DeviceAuthorization `json:"authorizations"`
}

type blockDevicePayload struct {
	Blocked bool `json:"blocked"`
}

func (h *Handler) handleListUsers(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	users, err := h.deps.Store.ListUsers(ctx)
	if err != nil {
		h.deps.Logger.Error("list users failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load users")
		return
	}

	perms, err := h.deps.Store.ListUserPermissions(ctx, "")
	if err != nil {
		h.deps.Logger.Error("list user permissions failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load user permissions")
		return
	}

	permsByUser := make(map[string][]storage.UserPermission, len(users))
	for _, p := range perms {
		permsByUser[p.UserID] = append(permsByUser[p.UserID], p)
	}

	var summaries map[string]userstate.UserStateSummary
	if h.deps.UserState != nil {
		if loaded, sErr := h.deps.UserState.GetAllUserSummaries(ctx); sErr == nil {
			summaries = loaded
		} else {
			h.deps.Logger.Warn("load user state summaries failed", "err", sErr)
		}
	}

	oidcByUser := make(map[string]storage.UserOIDCIdentity)
	if idents, oErr := h.deps.Store.ListAllOIDCIdentities(ctx); oErr == nil {
		for _, idRec := range idents {
			oidcByUser[idRec.UserID] = idRec
		}
	} else {
		h.deps.Logger.Warn("load user oidc identities failed", "err", oErr)
	}

	items := make([]userListItem, 0, len(users))
	for _, u := range users {
		up := permsByUser[u.ID]
		if up == nil {
			up = []storage.UserPermission{}
		}
		var sumPtr *userstate.UserStateSummary
		if summaries != nil {
			s := summaries[u.ID]
			sumPtr = &s
		}
		var oidcPtr *storage.UserOIDCIdentity
		if idRec, ok := oidcByUser[u.ID]; ok {
			copyRec := idRec
			oidcPtr = &copyRec
		}
		items = append(items, userListItem{
			User:         u,
			Permissions:  up,
			StateSummary: sumPtr,
			OIDCIdentity: oidcPtr,
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handler) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	var req createUserPayload
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}

	username, err := validateLocalUsername(req.Username)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_username", err.Error())
		return
	}

	role := strings.TrimSpace(req.Role)
	if role == "" {
		role = "user"
	}
	if !isValidRole(role) {
		writeError(w, http.StatusBadRequest, "invalid_role", "role must be admin or user")
		return
	}

	authMode := strings.TrimSpace(req.AuthMode)
	if authMode == "" {
		authMode = "user_binding"
	}
	if !isValidAuthMode(authMode) {
		writeError(w, http.StatusBadRequest, "invalid_auth_mode", "auth_mode must be personal, user_binding, or authorized_shared")
		return
	}

	if err := auth.ValidatePasswordStrength(req.Password, role == "admin"); err != nil {
		writeError(w, http.StatusBadRequest, "weak_password", err.Error())
		return
	}

	pwHash, err := auth.HashPassword(req.Password)
	if err != nil {
		h.deps.Logger.Error("hash user password failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to hash password")
		return
	}

	displayName := strings.TrimSpace(req.DisplayName)
	if displayName == "" {
		displayName = username
	}

	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	maxSessions := 2
	if req.MaxConcurrentSessions != nil {
		if *req.MaxConcurrentSessions < 0 {
			writeError(w, http.StatusBadRequest, "invalid_quota", "max_concurrent_sessions must be non-negative")
			return
		}
		maxSessions = *req.MaxConcurrentSessions
	}

	maxDevices := 5
	if req.MaxDevices != nil {
		if *req.MaxDevices < 0 {
			writeError(w, http.StatusBadRequest, "invalid_quota", "max_devices must be non-negative")
			return
		}
		maxDevices = *req.MaxDevices
	}

	var bandwidthLimit, trafficLimit int64
	if req.BandwidthLimitBPS != nil {
		if *req.BandwidthLimitBPS < 0 {
			writeError(w, http.StatusBadRequest, "invalid_quota", "bandwidth_limit_bps must be non-negative")
			return
		}
		bandwidthLimit = *req.BandwidthLimitBPS
	}
	if req.TrafficLimitBytes != nil {
		if *req.TrafficLimitBytes < 0 {
			writeError(w, http.StatusBadRequest, "invalid_quota", "traffic_limit_bytes must be non-negative")
			return
		}
		trafficLimit = *req.TrafficLimitBytes
	}

	expiresAt, err := parseOptionalTimestamp(req.ExpiresAt)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_expires_at", err.Error())
		return
	}

	user := &storage.User{
		Username:              username,
		DisplayName:           displayName,
		PasswordHash:          pwHash,
		Role:                  role,
		AuthMode:              authMode,
		Enabled:               enabled,
		ExpiresAt:             expiresAt,
		MaxConcurrentSessions: maxSessions,
		MaxDevices:            maxDevices,
		BandwidthLimitBPS:     bandwidthLimit,
		TrafficLimitBytes:     trafficLimit,
	}

	if err := h.deps.Store.CreateUser(r.Context(), user); err != nil {
		if isUniqueConstraintErr(err) {
			writeError(w, http.StatusConflict, "conflict", "username already exists")
			return
		}
		h.deps.Logger.Error("create user failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to create user")
		return
	}

	ac, _ := authFromContext(r.Context())
	actorID := ""
	if ac.User != nil {
		actorID = ac.User.ID
	}
	ipInfo := h.resolveClientIP(r)
	h.recordAudit(r.Context(), "auth", "info", actorID, "", ipInfo.ClientRealIP, "user.create",
		fmt.Sprintf("Created local user %q", user.Username),
		map[string]any{
			"target_user_id": user.ID,
			"username":       user.Username,
			"role":           user.Role,
		},
	)

	writeJSON(w, http.StatusCreated, userListItem{
		User:        *user,
		Permissions: []storage.UserPermission{},
	})
}

func (h *Handler) handleUpdateUser(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "invalid_id", "user id is required")
		return
	}

	existing, err := h.deps.Store.GetUserByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "user not found")
			return
		}
		h.deps.Logger.Error("lookup user failed", "user_id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load user")
		return
	}

	var req updateUserPayload
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}

	updated := *existing

	if req.DisplayName != nil {
		dn := strings.TrimSpace(*req.DisplayName)
		if dn == "" {
			dn = updated.Username
		}
		updated.DisplayName = dn
	}

	if req.Role != "" {
		role := strings.TrimSpace(req.Role)
		if !isValidRole(role) {
			writeError(w, http.StatusBadRequest, "invalid_role", "role must be admin or user")
			return
		}
		if existing.Role == "admin" && role != "admin" {
			adminCount, err := h.deps.Store.CountAdmins(r.Context())
			if err != nil {
				h.deps.Logger.Error("count admins failed", "err", err)
				writeError(w, http.StatusInternalServerError, "internal_error", "failed to verify admin count")
				return
			}
			if adminCount <= 1 {
				writeError(w, http.StatusBadRequest, "last_admin", "cannot demote the last administrator")
				return
			}
		}
		updated.Role = role
	}

	if req.AuthMode != "" {
		authMode := strings.TrimSpace(req.AuthMode)
		if !isValidAuthMode(authMode) {
			writeError(w, http.StatusBadRequest, "invalid_auth_mode", "auth_mode must be personal, user_binding, or authorized_shared")
			return
		}
		updated.AuthMode = authMode
	}

	ac, _ := authFromContext(r.Context())
	actorID := ""
	if ac.User != nil {
		actorID = ac.User.ID
	}

	if req.Enabled != nil {
		if !*req.Enabled && existing.ID == actorID {
			writeError(w, http.StatusBadRequest, "cannot_disable_self", "cannot disable your own administrator account")
			return
		}
		updated.Enabled = *req.Enabled
	}

	if req.ExpiresAt != nil {
		exp, err := parseOptionalTimestamp(req.ExpiresAt)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_expires_at", err.Error())
			return
		}
		updated.ExpiresAt = exp
	}

	if req.MaxConcurrentSessions != nil {
		if *req.MaxConcurrentSessions < 0 {
			writeError(w, http.StatusBadRequest, "invalid_quota", "max_concurrent_sessions must be non-negative")
			return
		}
		updated.MaxConcurrentSessions = *req.MaxConcurrentSessions
	}
	if req.MaxDevices != nil {
		if *req.MaxDevices < 0 {
			writeError(w, http.StatusBadRequest, "invalid_quota", "max_devices must be non-negative")
			return
		}
		updated.MaxDevices = *req.MaxDevices
	}
	if req.BandwidthLimitBPS != nil {
		if *req.BandwidthLimitBPS < 0 {
			writeError(w, http.StatusBadRequest, "invalid_quota", "bandwidth_limit_bps must be non-negative")
			return
		}
		updated.BandwidthLimitBPS = *req.BandwidthLimitBPS
	}
	if req.TrafficLimitBytes != nil {
		if *req.TrafficLimitBytes < 0 {
			writeError(w, http.StatusBadRequest, "invalid_quota", "traffic_limit_bytes must be non-negative")
			return
		}
		updated.TrafficLimitBytes = *req.TrafficLimitBytes
	}

	var newPasswordHash string
	if req.Password != "" {
		if err := auth.ValidatePasswordStrength(req.Password, updated.Role == "admin"); err != nil {
			writeError(w, http.StatusBadRequest, "weak_password", err.Error())
			return
		}
		newPasswordHash, err = auth.HashPassword(req.Password)
		if err != nil {
			h.deps.Logger.Error("hash updated password failed", "user_id", id, "err", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to hash password")
			return
		}
	}

	if err := h.deps.Store.UpdateUser(r.Context(), &updated); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "user not found")
			return
		}
		h.deps.Logger.Error("update user failed", "user_id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to update user")
		return
	}

	var newSelfToken, newSelfCSRF string
	var revokedTokens int64
	if newPasswordHash != "" {
		if err := h.deps.Store.UpdateUserPassword(r.Context(), id, newPasswordHash); err != nil {
			h.deps.Logger.Error("update user password failed", "user_id", id, "err", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to update password")
			return
		}
		revoked, revErr := h.deps.Store.RevokeUserTokens(r.Context(), id)
		if revErr != nil {
			h.deps.Logger.Error("revoke user tokens after password change failed", "user_id", id, "err", revErr)
			writeError(w, http.StatusInternalServerError, "internal_error", "password updated but failed to revoke existing sessions")
			return
		}
		revokedTokens = revoked
		if id == actorID {
			rawTok, _, tokErr := h.deps.Auth.IssueToken(r.Context(), id, nil, "web", "password-rotation")
			if tokErr == nil {
				newSelfToken = rawTok
				newSelfCSRF = auth.CSRFToken(rawTok)
			}
		}
	}

	ipInfo := h.resolveClientIP(r)
	h.recordAudit(r.Context(), "auth", "info", actorID, "", ipInfo.ClientRealIP, "user.update",
		fmt.Sprintf("Updated user %q", updated.Username),
		map[string]any{
			"target_user_id":   updated.ID,
			"role":             updated.Role,
			"enabled":          updated.Enabled,
			"password_updated": newPasswordHash != "",
			"revoked_tokens":   revokedTokens,
		},
	)

	perms, err := h.deps.Store.ListUserPermissions(r.Context(), updated.ID)
	if err != nil {
		perms = []storage.UserPermission{}
	}
	if perms == nil {
		perms = []storage.UserPermission{}
	}

	resp := map[string]any{
		"user":        updated,
		"permissions": perms,
	}
	if newSelfToken != "" {
		resp["new_token"] = newSelfToken
		resp["csrf_token"] = newSelfCSRF
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) handleRevokeUserTokens(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "invalid_id", "user id is required")
		return
	}

	target, err := h.deps.Store.GetUserByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "user not found")
			return
		}
		h.deps.Logger.Error("lookup user for token revoke failed", "user_id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load user")
		return
	}

	revoked, err := h.deps.Store.RevokeUserTokens(r.Context(), id)
	if err != nil {
		h.deps.Logger.Error("revoke user tokens failed", "user_id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to revoke user tokens")
		return
	}

	ac, _ := authFromContext(r.Context())
	actorID := ""
	if ac.User != nil {
		actorID = ac.User.ID
	}
	ipInfo := h.resolveClientIP(r)
	h.recordAudit(r.Context(), "auth", "warn", actorID, "", ipInfo.ClientRealIP, "user.revoke_tokens",
		fmt.Sprintf("Revoked %d token(s) for user %q", revoked, target.Username),
		map[string]any{
			"target_user_id": target.ID,
			"revoked":        revoked,
		},
	)

	writeJSON(w, http.StatusOK, map[string]any{"revoked": revoked})
}

func (h *Handler) handlePutUserPermission(w http.ResponseWriter, r *http.Request) {
	userID := strings.TrimSpace(chi.URLParam(r, "id"))
	if userID == "" {
		writeError(w, http.StatusBadRequest, "invalid_id", "user id is required")
		return
	}

	targetUser, err := h.deps.Store.GetUserByID(r.Context(), userID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "user not found")
			return
		}
		h.deps.Logger.Error("lookup user for permission failed", "user_id", userID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load user")
		return
	}

	var req userPermissionPayload
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}

	upstreamID := strings.TrimSpace(req.UpstreamID)
	accountID := strings.TrimSpace(req.UpstreamAccountID)
	if upstreamID == "" || accountID == "" {
		writeError(w, http.StatusBadRequest, "invalid_permission", "upstream_id and upstream_account_id are required")
		return
	}

	if _, err := h.deps.Store.GetUpstreamByID(r.Context(), upstreamID); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "upstream_not_found", "upstream not found")
			return
		}
		h.deps.Logger.Error("lookup upstream for permission failed", "upstream_id", upstreamID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load upstream")
		return
	}

	acc, _, err := h.deps.Store.GetUpstreamAccountWithCred(r.Context(), accountID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "account_not_found", "upstream account not found")
			return
		}
		h.deps.Logger.Error("lookup upstream account for permission failed", "account_id", accountID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load upstream account")
		return
	}

	// CRITICAL: Prevent cross-upstream account misbinding.
	if acc.UpstreamID != upstreamID {
		writeError(w, http.StatusBadRequest, "upstream_account_mismatch", "upstream_account_id does not belong to the specified upstream_id")
		return
	}

	// Enforce per-user account ownership isolation when account is non-shared.
	if acc.OwnerUserID != nil && strings.TrimSpace(*acc.OwnerUserID) != "" &&
		acc.AuthMode != "authorized_shared" && strings.TrimSpace(*acc.OwnerUserID) != userID {
		writeError(w, http.StatusBadRequest, "account_owner_mismatch", "upstream account is owned by a different user")
		return
	}

	accessMode := strings.TrimSpace(req.AccessMode)
	if accessMode == "" {
		accessMode = "user_binding"
	}
	if !isValidAuthMode(accessMode) {
		writeError(w, http.StatusBadRequest, "invalid_access_mode", "access_mode must be personal, user_binding, or authorized_shared")
		return
	}

	allowedLibs := strings.TrimSpace(req.AllowedLibrariesJSON)
	if allowedLibs == "" {
		allowedLibs = "[]"
	} else {
		var libs []string
		if err := json.Unmarshal([]byte(allowedLibs), &libs); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_libraries", "allowed_libraries_json must be a JSON string array")
			return
		}
	}

	canPlayback := true
	if req.CanPlayback != nil {
		canPlayback = *req.CanPlayback
	}
	canDownload := false
	if req.CanDownload != nil {
		canDownload = *req.CanDownload
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	perm := &storage.UserPermission{
		UserID:               targetUser.ID,
		UpstreamID:           upstreamID,
		UpstreamAccountID:    accountID,
		AccessMode:           accessMode,
		AllowedLibrariesJSON: allowedLibs,
		CanPlayback:          canPlayback,
		CanDownload:          canDownload,
		Enabled:              enabled,
	}

	if err := h.deps.Store.UpsertUserPermission(r.Context(), perm); err != nil {
		h.deps.Logger.Error("upsert user permission failed", "user_id", userID, "upstream_id", upstreamID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to save user permission")
		return
	}

	ac, _ := authFromContext(r.Context())
	actorID := ""
	if ac.User != nil {
		actorID = ac.User.ID
	}
	ipInfo := h.resolveClientIP(r)
	h.recordAudit(r.Context(), "auth", "info", actorID, upstreamID, ipInfo.ClientRealIP, "user.permission.upsert",
		fmt.Sprintf("Updated upstream binding for user %q", targetUser.Username),
		map[string]any{
			"target_user_id":      targetUser.ID,
			"upstream_account_id": accountID,
			"access_mode":         accessMode,
			"can_playback":        canPlayback,
			"enabled":             enabled,
		},
	)

	if h.deps.Cache != nil {
		h.deps.Cache.InvalidateUser(targetUser.ID)
	}
	writeJSON(w, http.StatusOK, perm)
}

func (h *Handler) handleDeleteUserPermission(w http.ResponseWriter, r *http.Request) {
	userID := strings.TrimSpace(chi.URLParam(r, "id"))
	upstreamID := strings.TrimSpace(chi.URLParam(r, "upstreamId"))
	if userID == "" || upstreamID == "" {
		writeError(w, http.StatusBadRequest, "invalid_id", "user id and upstreamId are required")
		return
	}

	if _, err := h.deps.Store.GetUserByID(r.Context(), userID); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "user not found")
			return
		}
		h.deps.Logger.Error("lookup user for permission delete failed", "user_id", userID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load user")
		return
	}

	if err := h.deps.Store.DeleteUserPermission(r.Context(), userID, upstreamID); err != nil {
		h.deps.Logger.Error("delete user permission failed", "user_id", userID, "upstream_id", upstreamID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to delete user permission")
		return
	}

	ac, _ := authFromContext(r.Context())
	actorID := ""
	if ac.User != nil {
		actorID = ac.User.ID
	}
	ipInfo := h.resolveClientIP(r)
	h.recordAudit(r.Context(), "auth", "info", actorID, upstreamID, ipInfo.ClientRealIP, "user.permission.delete",
		"Removed user upstream binding",
		map[string]any{
			"target_user_id": userID,
			"upstream_id":    upstreamID,
		},
	)

	if h.deps.Cache != nil {
		h.deps.Cache.InvalidateUser(userID)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleListDevices(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	devices, err := h.deps.Store.ListDevices(ctx, "")
	if err != nil {
		h.deps.Logger.Error("list devices failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load devices")
		return
	}

	auths, err := h.deps.Store.ListDeviceAuthorizations(ctx, "")
	if err != nil {
		h.deps.Logger.Error("list device authorizations failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load device authorizations")
		return
	}

	authsByDevice := make(map[string][]storage.DeviceAuthorization, len(devices))
	for _, da := range auths {
		authsByDevice[da.DeviceID] = append(authsByDevice[da.DeviceID], da)
	}

	items := make([]deviceListItem, 0, len(devices))
	for _, dev := range devices {
		da := authsByDevice[dev.ID]
		if da == nil {
			da = []storage.DeviceAuthorization{}
		}
		items = append(items, deviceListItem{
			Device:         dev,
			Authorizations: da,
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handler) handleBlockDevice(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "invalid_id", "device id is required")
		return
	}

	var req blockDevicePayload
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}

	if err := h.deps.Store.SetDeviceBlocked(r.Context(), id, req.Blocked); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "device not found")
			return
		}
		h.deps.Logger.Error("set device blocked failed", "device_id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to update device block status")
		return
	}

	dev, err := h.deps.Store.GetDeviceByID(r.Context(), id)
	if err != nil {
		h.deps.Logger.Error("reload device after block update failed", "device_id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to reload device")
		return
	}

	ac, _ := authFromContext(r.Context())
	actorID := ""
	if ac.User != nil {
		actorID = ac.User.ID
	}
	action := "device.unblock"
	msg := fmt.Sprintf("Unblocked device %q", dev.DeviceName)
	level := "info"
	if req.Blocked {
		action = "device.block"
		msg = fmt.Sprintf("Blocked device %q", dev.DeviceName)
		level = "warn"
	}
	ipInfo := h.resolveClientIP(r)
	h.recordAudit(r.Context(), "auth", level, actorID, "", ipInfo.ClientRealIP, action, msg,
		map[string]any{
			"device_id":      dev.ID,
			"target_user_id": dev.UserID,
			"blocked":        req.Blocked,
		},
	)

	writeJSON(w, http.StatusOK, dev)
}

func (h *Handler) handleListSessions(w http.ResponseWriter, r *http.Request) {
	activeOnly := true
	if rawActive := strings.TrimSpace(r.URL.Query().Get("active")); rawActive != "" {
		parsed, err := strconv.ParseBool(rawActive)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_active", "active query parameter must be true or false")
			return
		}
		activeOnly = parsed
	}

	limit := 100
	if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed <= 0 {
			writeError(w, http.StatusBadRequest, "invalid_limit", "limit must be a positive integer")
			return
		}
		if parsed > 500 {
			parsed = 500
		}
		limit = parsed
	}

	sessions, err := h.deps.Store.ListPlaybackSessions(r.Context(), activeOnly, "", limit)
	if err != nil {
		h.deps.Logger.Error("list playback sessions failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load playback sessions")
		return
	}

	items := make([]sessionView, 0, len(sessions))
	for _, s := range sessions {
		conns := h.sessionHTTPConns(s.ID)
		items = append(items, sessionView{
			PlaybackSession:       s,
			HTTPConnections:       conns,
			ActiveHTTPConnections: conns,
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"items":       items,
		"quota_scope": quota.ScopeLocalTracked,
	})
}

func (h *Handler) handleTerminateSession(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "invalid_id", "session id is required")
		return
	}

	if err := h.deps.Sessions.Terminate(r.Context(), id); err != nil {
		if errors.Is(err, session.ErrSessionNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "playback session not found")
			return
		}
		h.deps.Logger.Error("admin terminate session failed", "session_id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to terminate playback session")
		return
	}

	ac, _ := authFromContext(r.Context())
	actorID := ""
	if ac.User != nil {
		actorID = ac.User.ID
	}
	ipInfo := h.resolveClientIP(r)
	h.recordAudit(r.Context(), "playback", "warn", actorID, "", ipInfo.ClientRealIP, "session.terminate",
		"Administrator terminated playback session",
		map[string]any{"session_id": id},
	)

	w.WriteHeader(http.StatusNoContent)
}

func validateLocalUsername(raw string) (string, error) {
	u := strings.TrimSpace(raw)
	if utf8.RuneCountInString(u) < 2 {
		return "", errors.New("username must be at least 2 characters")
	}
	for _, r := range u {
		if unicode.IsSpace(r) {
			return "", errors.New("username must not contain whitespace")
		}
	}
	return u, nil
}

func parseOptionalTimestamp(raw *string) (*time.Time, error) {
	if raw == nil {
		return nil, nil
	}
	s := strings.TrimSpace(*raw)
	if s == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return nil, errors.New("expires_at must be a valid RFC3339 timestamp")
	}
	utc := t.UTC()
	return &utc, nil
}
