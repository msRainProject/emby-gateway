package api

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-chi/chi/v5"

	"relay/internal/auth"
	"relay/internal/oidc"
	"relay/internal/storage"
)

const (
	oidcBindingCookieSecureName = "__Host-relay_oidc_binding"
	oidcBindingCookiePlainName  = "relay_oidc_binding"
	maxBackchannelLogoutBody    = 16 << 10 // 16 KiB
)

type oidcExchangeRequest struct {
	Code           string `json:"code"`
	ClientVerifier string `json:"client_verifier"`
}

type oidcExchangeResponse struct {
	User      *storage.User `json:"user"`
	Token     string        `json:"token"`
	CSRFToken string        `json:"csrf_token"`
	ReturnTo  string        `json:"return_to,omitempty"`
}

type oidcStartBindRequest struct {
	CurrentPassword string `json:"current_password"`
	ClientChallenge string `json:"client_challenge"`
	ReturnTo        string `json:"return_to"`
}

type oidcCompleteBindRequest struct {
	Code           string `json:"code"`
	ClientVerifier string `json:"client_verifier"`
}

type oidcAccountStatusResponse struct {
	Enabled      bool                      `json:"enabled"`
	ProviderName string                    `json:"provider_name"`
	Issuer       string                    `json:"issuer"`
	Identity     *storage.UserOIDCIdentity `json:"identity"`
}

type testOIDCSettingsRequest struct {
	Issuer            string `json:"oidc_issuer"`
	ClientID          string `json:"oidc_client_id"`
	ClientSecret      string `json:"oidc_client_secret"`
	ClearClientSecret bool   `json:"oidc_clear_client_secret"`
	TokenAuthMethod   string `json:"oidc_token_auth_method"`
}

func setOIDCNoStoreHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Referrer-Policy", "no-referrer")
}

func (h *Handler) effectiveOIDCRedirectURI(r *http.Request) string {
	s := h.CurrentSettings()
	if strings.TrimSpace(s.OIDCRedirectURI) != "" {
		return strings.TrimSpace(s.OIDCRedirectURI)
	}
	pub, _ := h.resolvePublicEndpoints(r)
	if pub == "" {
		return ""
	}
	return strings.TrimRight(pub, "/") + oidc.CallbackPath
}

func (h *Handler) effectiveOIDCBackchannelLogoutURI(r *http.Request) string {
	redir := h.effectiveOIDCRedirectURI(r)
	if redir != "" {
		if parsed, err := url.Parse(redir); err == nil && parsed.Scheme != "" && parsed.Host != "" {
			return strings.ToLower(parsed.Scheme) + "://" + parsed.Host + oidc.BackchannelLogoutPath
		}
	}
	pub, _ := h.resolvePublicEndpoints(r)
	if pub == "" {
		return ""
	}
	return strings.TrimRight(pub, "/") + oidc.BackchannelLogoutPath
}

func (h *Handler) oidcUseSecureCookie(r *http.Request, redirectURI string) bool {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(redirectURI)), "https://") {
		return true
	}
	if r != nil {
		if r.TLS != nil {
			return true
		}
		if strings.EqualFold(h.resolveClientIP(r).Proto, "https") {
			return true
		}
	}
	return false
}

func (h *Handler) readOIDCBindingCookie(r *http.Request, secure bool) string {
	name := oidcBindingCookiePlainName
	if secure {
		name = oidcBindingCookieSecureName
	}
	if c, err := r.Cookie(name); err == nil && strings.TrimSpace(c.Value) != "" {
		return strings.TrimSpace(c.Value)
	}
	// Fallback read in case request proto changed behind a proxy between start and callback.
	alt := oidcBindingCookieSecureName
	if secure {
		alt = oidcBindingCookiePlainName
	}
	if c, err := r.Cookie(alt); err == nil && strings.TrimSpace(c.Value) != "" {
		return strings.TrimSpace(c.Value)
	}
	return ""
}

func (h *Handler) setOIDCBindingCookie(w http.ResponseWriter, secure bool, value string) {
	name := oidcBindingCookiePlainName
	cookiePath := "/api/v1/auth/oidc"
	if secure {
		name = oidcBindingCookieSecureName
		cookiePath = "/"
	}
	maxAge := 360
	if h.deps.OIDC != nil {
		if configured := h.deps.OIDC.BindingCookieMaxAge(); configured > 0 {
			maxAge = configured
		}
	}
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     cookiePath,
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	})
}

func (h *Handler) checkSameOriginHeader(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	parsedOrigin, err := url.Parse(origin)
	if err != nil || parsedOrigin.Scheme == "" || parsedOrigin.Host == "" {
		return false
	}
	normOrigin := strings.ToLower(parsedOrigin.Scheme) + "://" + strings.ToLower(parsedOrigin.Host)

	allowed := make([]string, 0, 2)
	if pub, _ := h.resolvePublicEndpoints(r); pub != "" {
		if p, err := url.Parse(pub); err == nil && p.Scheme != "" && p.Host != "" {
			allowed = append(allowed, strings.ToLower(p.Scheme)+"://"+strings.ToLower(p.Host))
		}
	}
	if host := strings.TrimSpace(r.Host); host != "" {
		proto := h.resolveClientIP(r).Proto
		if proto != "http" && proto != "https" {
			proto = "http"
			if r.TLS != nil {
				proto = "https"
			}
		}
		allowed = append(allowed, strings.ToLower(proto)+"://"+strings.ToLower(host))
	}
	for _, candidate := range allowed {
		if normOrigin == candidate {
			return true
		}
	}
	return false
}

func (h *Handler) handleOIDCOptions(w http.ResponseWriter, _ *http.Request) {
	setOIDCNoStoreHeaders(w)
	if h.deps.OIDC == nil {
		writeJSON(w, http.StatusOK, oidc.Options{Enabled: false})
		return
	}
	writeJSON(w, http.StatusOK, h.deps.OIDC.Options())
}

func (h *Handler) handleOIDCLogin(w http.ResponseWriter, r *http.Request) {
	setOIDCNoStoreHeaders(w)
	if h.deps.OIDC == nil {
		http.Redirect(w, r, "/admin/login?oidc_error=oidc_disabled", http.StatusFound)
		return
	}

	redir := h.effectiveOIDCRedirectURI(r)
	secure := h.oidcUseSecureCookie(r, redir)
	res, err := h.deps.OIDC.BeginLogin(r.Context(), oidc.BeginLoginInput{
		RedirectURI:     redir,
		ReturnTo:        r.URL.Query().Get("return_to"),
		ClientChallenge: r.URL.Query().Get("client_challenge"),
		BrowserBinding:  h.readOIDCBindingCookie(r, secure),
	})
	if err != nil {
		reason := oidc.FailureReason(err)
		ipInfo := h.resolveClientIP(r)
		h.recordAudit(r.Context(), "auth", "warn", "", "", ipInfo.ClientRealIP, "auth.oidc.login.failed",
			"Failed to start OIDC login flow",
			map[string]any{"reason": reason},
		)
		http.Redirect(w, r, "/admin/login?oidc_error="+url.QueryEscape(reason), http.StatusFound)
		return
	}

	h.setOIDCBindingCookie(w, secure, res.BrowserBinding)
	ipInfo := h.resolveClientIP(r)
	h.recordAudit(r.Context(), "auth", "info", "", "", ipInfo.ClientRealIP, "auth.oidc.login.start",
		"Started OIDC login redirect",
		map[string]any{"issuer": res.Issuer},
	)
	http.Redirect(w, r, res.AuthorizationURL, http.StatusFound)
}

func (h *Handler) handleOIDCBindAuthorize(w http.ResponseWriter, r *http.Request) {
	setOIDCNoStoreHeaders(w)
	if h.deps.OIDC == nil {
		http.Redirect(w, r, "/account?oidc_error=oidc_disabled", http.StatusFound)
		return
	}

	redir := h.effectiveOIDCRedirectURI(r)
	secure := h.oidcUseSecureCookie(r, redir)
	res, err := h.deps.OIDC.BeginBindFromTicket(
		r.Context(),
		r.URL.Query().Get("ticket"),
		redir,
		h.readOIDCBindingCookie(r, secure),
	)
	if err != nil {
		reason := oidc.FailureReason(err)
		ipInfo := h.resolveClientIP(r)
		h.recordAudit(r.Context(), "auth", "warn", "", "", ipInfo.ClientRealIP, "auth.oidc.bind.failed",
			"Failed to start OIDC account binding redirect",
			map[string]any{"reason": reason},
		)
		http.Redirect(w, r, "/account?oidc_error="+url.QueryEscape(reason), http.StatusFound)
		return
	}

	h.setOIDCBindingCookie(w, secure, res.BrowserBinding)
	ipInfo := h.resolveClientIP(r)
	h.recordAudit(r.Context(), "auth", "info", res.UserID, "", ipInfo.ClientRealIP, "auth.oidc.bind.start",
		"Started OIDC account binding redirect",
		map[string]any{"issuer": res.Issuer},
	)
	http.Redirect(w, r, res.AuthorizationURL, http.StatusFound)
}

func (h *Handler) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	setOIDCNoStoreHeaders(w)
	if h.deps.OIDC == nil {
		http.Redirect(w, r, "/admin/login?oidc_error=oidc_disabled", http.StatusFound)
		return
	}

	redir := h.effectiveOIDCRedirectURI(r)
	secure := h.oidcUseSecureCookie(r, redir)
	res, err := h.deps.OIDC.HandleCallback(r.Context(), oidc.CallbackInput{
		Code:                     r.URL.Query().Get("code"),
		State:                    r.URL.Query().Get("state"),
		IssParam:                 r.URL.Query().Get("iss"),
		ProviderError:            r.URL.Query().Get("error"),
		ProviderErrorDescription: r.URL.Query().Get("error_description"),
		BrowserBinding:           h.readOIDCBindingCookie(r, secure),
		RequestRedirectURI:       redir,
	})
	if err != nil {
		reason := oidc.FailureReason(err)
		purpose := oidc.PurposeLogin
		var actorID, issuer, subject string
		var cbErr oidc.CallbackError
		if errors.As(err, &cbErr) {
			if cbErr.Purpose != "" {
				purpose = cbErr.Purpose
			}
			actorID = cbErr.UserID
			issuer = cbErr.Issuer
			subject = cbErr.Subject
		}

		ipInfo := h.resolveClientIP(r)
		details := map[string]any{"reason": reason}
		if issuer != "" {
			details["issuer"] = issuer
		}
		if subject != "" {
			details["subject"] = subject
		}
		if purpose == oidc.PurposeBind {
			h.recordAudit(r.Context(), "auth", "warn", actorID, "", ipInfo.ClientRealIP, "auth.oidc.bind.failed",
				"OIDC account binding callback rejected", details)
			http.Redirect(w, r, "/account?oidc_error="+url.QueryEscape(reason), http.StatusFound)
			return
		}
		h.recordAudit(r.Context(), "auth", "warn", actorID, "", ipInfo.ClientRealIP, "auth.oidc.login.failed",
			"OIDC login callback rejected", details)
		http.Redirect(w, r, "/admin/login?oidc_error="+url.QueryEscape(reason), http.StatusFound)
		return
	}

	if res.Purpose == oidc.PurposeBind {
		frag := url.Values{"oidc_bind_code": {res.ExchangeCode}}.Encode()
		http.Redirect(w, r, "/account#"+frag, http.StatusFound)
		return
	}

	fragVals := url.Values{"code": {res.ExchangeCode}}
	if res.ReturnTo != "" {
		fragVals.Set("return_to", res.ReturnTo)
	}
	http.Redirect(w, r, "/admin/oidc/callback#"+fragVals.Encode(), http.StatusFound)
}

func (h *Handler) handleOIDCExchange(w http.ResponseWriter, r *http.Request) {
	setOIDCNoStoreHeaders(w)
	if h.deps.OIDC == nil {
		writeError(w, http.StatusForbidden, "oidc_disabled", "oidc login is not enabled")
		return
	}
	if !h.checkSameOriginHeader(r) {
		writeError(w, http.StatusForbidden, "origin_not_allowed", "origin is not allowed")
		return
	}

	var req oidcExchangeRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}

	redir := h.effectiveOIDCRedirectURI(r)
	secure := h.oidcUseSecureCookie(r, redir)
	res, err := h.deps.OIDC.ExchangeLogin(r.Context(), oidc.ExchangeInput{
		Code:           strings.TrimSpace(req.Code),
		ClientVerifier: strings.TrimSpace(req.ClientVerifier),
		BrowserBinding: h.readOIDCBindingCookie(r, secure),
	})
	if err != nil {
		ipInfo := h.resolveClientIP(r)
		reason := oidc.FailureReason(err)
		h.recordAudit(r.Context(), "auth", "warn", "", "", ipInfo.ClientRealIP, "auth.oidc.login.failed",
			"OIDC login code exchange rejected",
			map[string]any{"reason": reason},
		)
		writeOIDCAPIError(w, err)
		return
	}

	ipInfo := h.resolveClientIP(r)
	h.recordAudit(r.Context(), "auth", "info", res.User.ID, "", ipInfo.ClientRealIP, "auth.oidc.login.success",
		"Web session authenticated via OIDC",
		map[string]any{
			"username": res.User.Username,
			"role":     res.User.Role,
			"issuer":   res.Issuer,
			"subject":  res.Subject,
		},
	)

	writeJSON(w, http.StatusOK, oidcExchangeResponse{
		User:      res.User,
		Token:     res.Token,
		CSRFToken: auth.CSRFToken(res.Token),
		ReturnTo:  res.ReturnTo,
	})
}

func (h *Handler) handleOIDCBackchannelLogout(w http.ResponseWriter, r *http.Request) {
	setOIDCNoStoreHeaders(w)
	if h.deps.OIDC == nil {
		writeError(w, http.StatusForbidden, "oidc_disabled", "oidc login is not enabled")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxBackchannelLogoutBody)
	if err := r.ParseForm(); err != nil || len(r.PostForm["logout_token"]) != 1 {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid back-channel logout payload")
		return
	}

	res, err := h.deps.OIDC.BackchannelLogout(r.Context(), r.PostForm.Get("logout_token"))
	if err != nil {
		ipInfo := h.resolveClientIP(r)
		h.recordAudit(r.Context(), "auth", "warn", "", "", ipInfo.ClientRealIP, "auth.oidc.backchannel_logout.rejected",
			"Rejected OIDC back-channel logout notification",
			map[string]any{"reason": oidc.FailureReason(err)},
		)
		switch {
		case errors.Is(err, oidc.ErrDisabled), errors.Is(err, oidc.ErrNotConfigured):
			writeError(w, http.StatusForbidden, oidc.FailureReason(err), err.Error())
		case errors.Is(err, oidc.ErrInvalidLogoutToken):
			writeError(w, http.StatusBadRequest, "invalid_logout_token", "invalid logout token")
		case errors.Is(err, oidc.ErrProviderUnavailable):
			writeError(w, http.StatusBadGateway, "provider_unavailable", "failed to verify logout token against OIDC JWKS")
		default:
			h.deps.Logger.Error("oidc backchannel logout failed", "err", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "back-channel logout failed")
		}
		return
	}

	ipInfo := h.resolveClientIP(r)
	h.recordAudit(r.Context(), "auth", "info", "", "", ipInfo.ClientRealIP, "auth.oidc.backchannel_logout",
		fmt.Sprintf("Processed OIDC back-channel logout (revoked %d web token(s))", res.RevokedTokens),
		map[string]any{
			"issuer":         res.Issuer,
			"has_sid":        res.SessionID != "",
			"has_sub":        res.Subject != "",
			"revoked_tokens": res.RevokedTokens,
		},
	)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) handleAccountGetOIDC(w http.ResponseWriter, r *http.Request) {
	setOIDCNoStoreHeaders(w)
	ac, ok := authFromContext(r.Context())
	if !ok || ac.User == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}

	var ident *storage.UserOIDCIdentity
	if h.deps.OIDC != nil {
		rec, err := h.deps.OIDC.GetUserIdentity(r.Context(), ac.User.ID)
		if err != nil {
			h.deps.Logger.Error("load user oidc identity failed", "user_id", ac.User.ID, "err", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to load OIDC binding status")
			return
		}
		ident = rec
	}

	opts := oidc.Options{}
	if h.deps.OIDC != nil {
		opts = h.deps.OIDC.Options()
	}
	s := h.CurrentSettings()
	providerName := opts.ProviderName
	if providerName == "" {
		providerName = s.OIDCProviderName
	}
	issuer := opts.Issuer
	if issuer == "" {
		issuer = s.OIDCIssuer
	}

	writeJSON(w, http.StatusOK, oidcAccountStatusResponse{
		Enabled:      opts.Enabled,
		ProviderName: providerName,
		Issuer:       issuer,
		Identity:     ident,
	})
}

func (h *Handler) handleAccountStartOIDCBind(w http.ResponseWriter, r *http.Request) {
	setOIDCNoStoreHeaders(w)
	ac, ok := authFromContext(r.Context())
	if !ok || ac.User == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if h.deps.OIDC == nil {
		writeError(w, http.StatusForbidden, "oidc_disabled", "oidc login is not enabled")
		return
	}

	var req oidcStartBindRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}

	ipInfo := h.resolveClientIP(r)
	res, err := h.deps.OIDC.PrepareBind(r.Context(), oidc.PrepareBindInput{
		UserID:          ac.User.ID,
		CurrentPassword: req.CurrentPassword,
		ClientChallenge: strings.TrimSpace(req.ClientChallenge),
		ReturnTo:        strings.TrimSpace(req.ReturnTo),
		RateKey:         ipInfo.ClientRealIP,
	})
	if err != nil {
		h.recordAudit(r.Context(), "auth", "warn", ac.User.ID, "", ipInfo.ClientRealIP, "auth.oidc.bind.failed",
			"Rejected OIDC account bind initiation",
			map[string]any{"reason": oidc.FailureReason(err)},
		)
		writeOIDCAPIError(w, err)
		return
	}

	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleAccountCompleteOIDCBind(w http.ResponseWriter, r *http.Request) {
	setOIDCNoStoreHeaders(w)
	ac, ok := authFromContext(r.Context())
	if !ok || ac.User == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if h.deps.OIDC == nil {
		writeError(w, http.StatusForbidden, "oidc_disabled", "oidc login is not enabled")
		return
	}
	if !h.checkSameOriginHeader(r) {
		writeError(w, http.StatusForbidden, "origin_not_allowed", "origin is not allowed")
		return
	}

	var req oidcCompleteBindRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}

	redir := h.effectiveOIDCRedirectURI(r)
	secure := h.oidcUseSecureCookie(r, redir)
	rec, err := h.deps.OIDC.CompleteBind(r.Context(), oidc.CompleteBindInput{
		UserID:         ac.User.ID,
		Code:           strings.TrimSpace(req.Code),
		ClientVerifier: strings.TrimSpace(req.ClientVerifier),
		BrowserBinding: h.readOIDCBindingCookie(r, secure),
	})
	if err != nil {
		ipInfo := h.resolveClientIP(r)
		h.recordAudit(r.Context(), "auth", "warn", ac.User.ID, "", ipInfo.ClientRealIP, "auth.oidc.bind.failed",
			"OIDC account binding completion rejected",
			map[string]any{"reason": oidc.FailureReason(err)},
		)
		writeOIDCAPIError(w, err)
		return
	}

	ipInfo := h.resolveClientIP(r)
	h.recordAudit(r.Context(), "auth", "info", ac.User.ID, "", ipInfo.ClientRealIP, "auth.oidc.bind.success",
		"Linked OIDC identity to local user",
		map[string]any{
			"username": ac.User.Username,
			"issuer":   rec.Issuer,
			"subject":  rec.Subject,
		},
	)
	writeJSON(w, http.StatusOK, rec)
}

func (h *Handler) handleAccountDeleteOIDC(w http.ResponseWriter, r *http.Request) {
	setOIDCNoStoreHeaders(w)
	ac, ok := authFromContext(r.Context())
	if !ok || ac.User == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if h.deps.OIDC == nil {
		writeError(w, http.StatusForbidden, "oidc_disabled", "oidc service unavailable")
		return
	}

	identityID := strings.TrimSpace(chi.URLParam(r, "id"))
	deleted, _, err := h.deps.OIDC.UnbindUserIdentity(r.Context(), ac.User.ID, identityID, false)
	if err != nil {
		writeOIDCAPIError(w, err)
		return
	}

	ipInfo := h.resolveClientIP(r)
	h.recordAudit(r.Context(), "auth", "info", ac.User.ID, "", ipInfo.ClientRealIP, "auth.oidc.unbind",
		"User unlinked own OIDC identity",
		map[string]any{
			"username": ac.User.Username,
			"issuer":   deleted.Issuer,
			"subject":  deleted.Subject,
		},
	)
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleAdminUnbindUserOIDC(w http.ResponseWriter, r *http.Request) {
	setOIDCNoStoreHeaders(w)
	targetUserID := strings.TrimSpace(chi.URLParam(r, "id"))
	if targetUserID == "" {
		writeError(w, http.StatusBadRequest, "invalid_id", "user id is required")
		return
	}
	if h.deps.OIDC == nil {
		writeError(w, http.StatusForbidden, "oidc_disabled", "oidc service unavailable")
		return
	}

	targetUser, err := h.deps.Store.GetUserByID(r.Context(), targetUserID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "user not found")
			return
		}
		h.deps.Logger.Error("lookup user for admin oidc unbind failed", "user_id", targetUserID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load user")
		return
	}

	deleted, revoked, err := h.deps.OIDC.UnbindUserIdentity(r.Context(), targetUser.ID, "", true)
	if err != nil {
		writeOIDCAPIError(w, err)
		return
	}

	ac, _ := authFromContext(r.Context())
	actorID := ""
	if ac.User != nil {
		actorID = ac.User.ID
	}
	ipInfo := h.resolveClientIP(r)
	h.recordAudit(r.Context(), "auth", "warn", actorID, "", ipInfo.ClientRealIP, "auth.oidc.admin_unbind",
		fmt.Sprintf("Administrator unlinked OIDC identity for user %q", targetUser.Username),
		map[string]any{
			"target_user_id": targetUser.ID,
			"issuer":         deleted.Issuer,
			"subject":        deleted.Subject,
			"revoked_tokens": revoked,
		},
	)
	writeJSON(w, http.StatusOK, map[string]any{
		"unlinked":       true,
		"revoked_tokens": revoked,
	})
}

func (h *Handler) handleTestOIDCSettings(w http.ResponseWriter, r *http.Request) {
	setOIDCNoStoreHeaders(w)
	if h.deps.OIDC == nil {
		writeError(w, http.StatusServiceUnavailable, "oidc_unavailable", "oidc service unavailable")
		return
	}

	var req testOIDCSettingsRequest
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeJSON(w, r, &req); err != nil {
			return
		}
	}

	draft := h.currentOIDCRuntimeConfig()
	if strings.TrimSpace(req.Issuer) != "" {
		draft.Issuer = strings.TrimSpace(req.Issuer)
	}
	if strings.TrimSpace(req.ClientID) != "" {
		draft.ClientID = strings.TrimSpace(req.ClientID)
	}
	if req.ClearClientSecret {
		draft.ClientSecret = ""
	} else if strings.TrimSpace(req.ClientSecret) != "" {
		draft.ClientSecret = strings.TrimSpace(req.ClientSecret)
	}
	if strings.TrimSpace(req.TokenAuthMethod) != "" {
		draft.TokenAuthMethod = strings.TrimSpace(req.TokenAuthMethod)
	}

	report := h.deps.OIDC.Probe(r.Context(), draft)
	writeJSON(w, http.StatusOK, report)
}

func writeOIDCAPIError(w http.ResponseWriter, err error) {
	reason := oidc.FailureReason(err)
	switch {
	case errors.Is(err, oidc.ErrDisabled), errors.Is(err, oidc.ErrNotConfigured):
		writeError(w, http.StatusForbidden, reason, err.Error())
	case errors.Is(err, oidc.ErrRateLimited):
		writeError(w, http.StatusTooManyRequests, reason, "too many password verification attempts; try again later")
	case errors.Is(err, oidc.ErrInvalidReturnTo), errors.Is(err, oidc.ErrInvalidChallenge), errors.Is(err, oidc.ErrInvalidConfig):
		writeError(w, http.StatusBadRequest, reason, err.Error())
	case errors.Is(err, oidc.ErrIdentityNotFound):
		writeError(w, http.StatusNotFound, reason, "linked OIDC identity not found")
	case errors.Is(err, oidc.ErrIdentityAlreadyBound), errors.Is(err, oidc.ErrUserAlreadyBound):
		writeError(w, http.StatusConflict, reason, err.Error())
	case errors.Is(err, oidc.ErrAccountDisabled), errors.Is(err, oidc.ErrAccountExpired), errors.Is(err, oidc.ErrIdentityUnbound):
		writeError(w, http.StatusForbidden, reason, err.Error())
	case errors.Is(err, oidc.ErrInvalidCredentials),
		errors.Is(err, oidc.ErrBrowserMismatch),
		errors.Is(err, oidc.ErrTransactionNotFound),
		errors.Is(err, oidc.ErrTransactionExpired),
		errors.Is(err, oidc.ErrExchangeNotFound),
		errors.Is(err, oidc.ErrExchangeExpired),
		errors.Is(err, oidc.ErrInvalidIDToken),
		errors.Is(err, oidc.ErrProviderRejected):
		writeError(w, http.StatusUnauthorized, reason, err.Error())
	case errors.Is(err, oidc.ErrProviderUnavailable):
		writeError(w, http.StatusBadGateway, reason, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, "internal_error", "OIDC operation failed")
	}
}
