package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"relay/internal/clientip"
	"relay/internal/config"
	"relay/internal/federation"
	"relay/internal/metadata"
	"relay/internal/metrics"
	"relay/internal/oidc"
	"relay/internal/quota"
	"relay/internal/storage"
	"relay/internal/transport"
	"relay/internal/upstream"
)

type sessionView struct {
	storage.PlaybackSession
	HTTPConnections       int64 `json:"http_connections"`
	ActiveHTTPConnections int64 `json:"active_http_connections"`
}

type overviewResponse struct {
	ServerName            string             `json:"server_name"`
	Version               string             `json:"version"`
	UptimeSeconds         int64              `json:"uptime_seconds"`
	UpstreamsTotal        int                `json:"upstreams_total"`
	UpstreamsOnline       int                `json:"upstreams_online"`
	UpstreamsDegraded     int                `json:"upstreams_degraded"`
	UpstreamsOffline      int                `json:"upstreams_offline"`
	ActiveSessions        int                `json:"active_sessions"`
	ActiveHTTPConnections int64              `json:"active_http_connections"`
	RegisteredDevices     int                `json:"registered_devices"`
	OnlineDevices         int                `json:"online_devices"`
	CurrentInBPS          int64              `json:"current_in_bps"`
	CurrentOutBPS         int64              `json:"current_out_bps"`
	TodayBytesIn          int64              `json:"today_bytes_in"`
	TodayBytesOut         int64              `json:"today_bytes_out"`
	MonthBytesIn          int64              `json:"month_bytes_in"`
	MonthBytesOut         int64              `json:"month_bytes_out"`
	QuotaScope            string             `json:"quota_scope"`
	RecentLogs            []storage.AuditLog `json:"recent_logs"`
	RecentSessions        []sessionView      `json:"recent_sessions"`
}

type liveStatsEvent struct {
	ActiveSessions        int       `json:"active_sessions"`
	ActiveHTTPConnections int64     `json:"active_http_connections"`
	CurrentInBPS          int64     `json:"current_in_bps"`
	CurrentOutBPS         int64     `json:"current_out_bps"`
	Timestamp             time.Time `json:"timestamp"`
}

type eventTicketResponse struct {
	Ticket    string `json:"ticket"`
	ExpiresIn int    `json:"expires_in"`
}

type updateSettingsRequest struct {
	PublicURL                   *string   `json:"public_url"`
	ServerName                  *string   `json:"server_name"`
	TrustedProxies              *[]string `json:"trusted_proxies"`
	MaskLogIPs                  *bool     `json:"mask_log_ips"`
	TransportDefaultMode        *string   `json:"transport_default_mode"`
	TransportDisabledClients    *[]string `json:"transport_disabled_clients"`
	SearchMaxConcurrency        *int      `json:"search_max_concurrency"`
	SearchUpstreamTimeoutMS     *int      `json:"search_upstream_timeout_ms"`
	SearchGracePeriodMS         *int      `json:"search_grace_period_ms"`
	SearchTotalTimeoutMS        *int      `json:"search_total_timeout_ms"`
	SearchCacheTTLSeconds       *int      `json:"search_cache_ttl_seconds"`
	SearchMaxResultsPerUpstream *int      `json:"search_max_results_per_upstream"`
	SearchBackgroundCompletion  *bool     `json:"search_background_completion"`
	SearchDeduplication         *bool     `json:"search_deduplication"`
	SearchFullLibraryScan       *bool     `json:"search_full_library_scan"`
	SchedulerDefaultMode        *string   `json:"scheduler_default_mode"`
	OIDCEnabled                 *bool     `json:"oidc_enabled"`
	OIDCProviderName            *string   `json:"oidc_provider_name"`
	OIDCIssuer                  *string   `json:"oidc_issuer"`
	OIDCClientID                *string   `json:"oidc_client_id"`
	OIDCClientSecret            *string   `json:"oidc_client_secret"`
	OIDCClearClientSecret       *bool     `json:"oidc_clear_client_secret"`
	OIDCTokenAuthMethod         *string   `json:"oidc_token_auth_method"`
	OIDCScopes                  *string   `json:"oidc_scopes"`
	OIDCRedirectURI             *string   `json:"oidc_redirect_uri"`
}

type searchDiagnoseRequest struct {
	Query            string   `json:"query"`
	Mode             string   `json:"mode"` // items | hints
	ItemTypes        []string `json:"item_types"`
	VirtualLibraryID string   `json:"virtual_library_id"`
	Limit            int      `json:"limit"`
	BypassCache      bool     `json:"bypass_cache"`
}

func (h *Handler) handleOverview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	now := time.Now().UTC()

	upstreams, err := h.deps.Store.ListUpstreams(ctx)
	if err != nil {
		h.deps.Logger.Error("list upstreams for overview failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load upstreams")
		return
	}

	var online, degraded, offline int
	for _, up := range upstreams {
		health, err := h.deps.Store.GetUpstreamHealth(ctx, up.ID)
		if err != nil {
			h.deps.Logger.Warn("get upstream health failed", "upstream_id", up.ID, "err", err)
			continue
		}
		switch health.Status {
		case "online":
			online++
		case "degraded":
			degraded++
		case "offline":
			offline++
		}
	}

	var qSummary quota.Summary
	if h.deps.Quota != nil {
		qSummary, err = h.deps.Quota.Summary(ctx)
		if err != nil {
			h.deps.Logger.Error("load quota summary failed", "err", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to load quota summary")
			return
		}
	} else {
		counts, countErr := h.deps.Store.GetQuotaCounts(ctx, now.Add(-5*time.Minute))
		if countErr != nil {
			h.deps.Logger.Error("load quota counts failed", "err", countErr)
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to load quota counts")
			return
		}
		qSummary = quota.Summary{
			Scope:                  quota.ScopeLocalTracked,
			RegisteredDevices:      counts.RegisteredDevices,
			OnlineDevices:          counts.OnlineDevices,
			ActivePlaybackSessions: counts.ActivePlaybackSession,
		}
	}

	var snap metrics.Snapshot
	if h.deps.Metrics != nil {
		snap = h.deps.Metrics.Snapshot()
	}
	activeHTTPConns := qSummary.ActiveHTTPConnections
	if h.deps.Metrics != nil {
		activeHTTPConns = snap.ActiveHTTPConnections
	}

	traffic, err := h.deps.Store.GetTrafficTotals(ctx, now)
	if err != nil {
		h.deps.Logger.Error("load traffic totals failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load traffic totals")
		return
	}

	recentLogs, err := h.deps.Store.ListAuditLogs(ctx, "", 10)
	if err != nil {
		h.deps.Logger.Error("load recent audit logs failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load recent logs")
		return
	}
	if recentLogs == nil {
		recentLogs = []storage.AuditLog{}
	}

	rawSessions, err := h.deps.Store.ListPlaybackSessions(ctx, false, "", 10)
	if err != nil {
		h.deps.Logger.Error("load recent sessions failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load recent sessions")
		return
	}
	recentSessions := make([]sessionView, 0, len(rawSessions))
	for _, s := range rawSessions {
		conns := h.sessionHTTPConns(s.ID)
		recentSessions = append(recentSessions, sessionView{
			PlaybackSession:       s,
			HTTPConnections:       conns,
			ActiveHTTPConnections: conns,
		})
	}

	uptime := int64(now.Sub(h.deps.StartedAt).Seconds())
	if uptime < 0 {
		uptime = 0
	}

	settings := h.CurrentSettings()
	quotaScope := qSummary.Scope
	if quotaScope == "" {
		quotaScope = quota.ScopeLocalTracked
	}

	writeJSON(w, http.StatusOK, overviewResponse{
		ServerName:            settings.ServerName,
		Version:               config.Version,
		UptimeSeconds:         uptime,
		UpstreamsTotal:        len(upstreams),
		UpstreamsOnline:       online,
		UpstreamsDegraded:     degraded,
		UpstreamsOffline:      offline,
		ActiveSessions:        qSummary.ActivePlaybackSessions,
		ActiveHTTPConnections: activeHTTPConns,
		RegisteredDevices:     qSummary.RegisteredDevices,
		OnlineDevices:         qSummary.OnlineDevices,
		CurrentInBPS:          snap.CurrentInBPS,
		CurrentOutBPS:         snap.CurrentOutBPS,
		TodayBytesIn:          traffic.TodayBytesIn,
		TodayBytesOut:         traffic.TodayBytesOut,
		MonthBytesIn:          traffic.MonthBytesIn,
		MonthBytesOut:         traffic.MonthBytesOut,
		QuotaScope:            quotaScope,
		RecentLogs:            recentLogs,
		RecentSessions:        recentSessions,
	})
}

func (h *Handler) handleCreateEventTicket(w http.ResponseWriter, r *http.Request) {
	ac, ok := authFromContext(r.Context())
	if !ok || ac.User == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}

	ticket, err := h.issueSSETicket(ac.User.ID)
	if err != nil {
		h.deps.Logger.Error("issue SSE ticket failed", "user_id", ac.User.ID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to issue event stream ticket")
		return
	}

	writeJSON(w, http.StatusOK, eventTicketResponse{
		Ticket:    ticket,
		ExpiresIn: int(sseTicketTTL.Seconds()),
	})
}

func (h *Handler) handleEvents(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	var (
		subCh <-chan metrics.Snapshot
		unsub func()
	)
	if h.deps.Metrics != nil {
		subCh, unsub = h.deps.Metrics.Subscribe()
		defer unsub()
	}

	sendStats := func(snap metrics.Snapshot) bool {
		ts := snap.Timestamp
		if ts.IsZero() {
			ts = time.Now().UTC()
		}
		ev := liveStatsEvent{
			ActiveSessions:        h.activeSessionCount(r.Context()),
			ActiveHTTPConnections: snap.ActiveHTTPConnections,
			CurrentInBPS:          snap.CurrentInBPS,
			CurrentOutBPS:         snap.CurrentOutBPS,
			Timestamp:             ts,
		}
		encoded, err := json.Marshal(ev)
		if err != nil {
			return false
		}
		if _, err := fmt.Fprintf(w, "event: stats\ndata: %s\n\n", encoded); err != nil {
			return false
		}
		if err := rc.Flush(); err != nil {
			return false
		}
		return true
	}

	var initialSnap metrics.Snapshot
	if h.deps.Metrics != nil {
		initialSnap = h.deps.Metrics.Snapshot()
	} else {
		initialSnap.Timestamp = time.Now().UTC()
	}
	if !sendStats(initialSnap) {
		return
	}

	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case snap, ok := <-subCh:
			if !ok {
				return
			}
			if !sendStats(snap) {
				return
			}
		case <-keepalive.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			if err := rc.Flush(); err != nil {
				return
			}
		}
	}
}

func (h *Handler) activeSessionCount(ctx context.Context) int {
	queryCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	if h.deps.Quota != nil {
		if sum, err := h.deps.Quota.Summary(queryCtx); err == nil {
			return sum.ActivePlaybackSessions
		}
		return 0
	}
	if h.deps.Store != nil {
		if counts, err := h.deps.Store.GetQuotaCounts(queryCtx, time.Now().UTC().Add(-5*time.Minute)); err == nil {
			return counts.ActivePlaybackSession
		}
	}
	return 0
}

func (h *Handler) handleListLogs(w http.ResponseWriter, r *http.Request) {
	category := strings.TrimSpace(r.URL.Query().Get("category"))
	if strings.EqualFold(category, "all") {
		category = ""
	}
	if category != "" && !isValidAuditCategory(category) {
		writeError(w, http.StatusBadRequest, "invalid_category", "unsupported audit log category")
		return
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

	items, err := h.deps.Store.ListAuditLogs(r.Context(), category, limit)
	if err != nil {
		h.deps.Logger.Error("list audit logs failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load audit logs")
		return
	}
	if items == nil {
		items = []storage.AuditLog{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func isValidAuditCategory(c string) bool {
	switch c {
	case "system", "upstream_api", "auth", "playback", "routing", "network_error", "quota_error":
		return true
	default:
		return false
	}
}

func (h *Handler) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	s := h.CurrentSettings()
	s.OIDCEffectiveRedirectURI = h.effectiveOIDCRedirectURI(r)
	s.OIDCBackchannelLogoutURI = h.effectiveOIDCBackchannelLogoutURI(r)
	writeJSON(w, http.StatusOK, s)
}

func (h *Handler) handleUpdateSettings(w http.ResponseWriter, r *http.Request) {
	var req updateSettingsRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}

	h.settingsWriteMu.Lock()
	defer h.settingsWriteMu.Unlock()

	next := h.CurrentSettings()

	if req.ServerName != nil {
		name := strings.TrimSpace(*req.ServerName)
		if name == "" {
			writeError(w, http.StatusBadRequest, "invalid_server_name", "server_name must not be empty")
			return
		}
		next.ServerName = name
	}

	if req.PublicURL != nil {
		pubURL := strings.TrimRight(strings.TrimSpace(*req.PublicURL), "/")
		if pubURL != "" {
			if _, err := upstream.ValidateUpstreamURL(pubURL); err != nil {
				writeError(w, http.StatusBadRequest, "invalid_public_url", fmt.Sprintf("invalid public_url: %v", err))
				return
			}
		}
		next.PublicURL = pubURL
	}

	if req.TrustedProxies != nil {
		cleaned := make([]string, 0, len(*req.TrustedProxies))
		for _, entry := range *req.TrustedProxies {
			if trimmed := strings.TrimSpace(entry); trimmed != "" {
				cleaned = append(cleaned, trimmed)
			}
		}
		if _, err := clientip.ParseCIDRs(cleaned); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_trusted_proxies", fmt.Sprintf("invalid trusted_proxies: %v", err))
			return
		}
		next.TrustedProxies = cleaned
	}

	if req.MaskLogIPs != nil {
		next.MaskLogIPs = *req.MaskLogIPs
	}

	if req.TransportDefaultMode != nil {
		norm, ok := transport.NormalizePolicyMode(*req.TransportDefaultMode, false)
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid_transport_mode", "transport_default_mode must be auto, direct, or proxy (relay); redirect is stored as direct")

			return
		}
		next.TransportDefaultMode = norm
	}

	if req.TransportDisabledClients != nil {
		cleaned := make([]string, 0, len(*req.TransportDisabledClients))
		seen := make(map[string]struct{})
		for _, entry := range *req.TransportDisabledClients {
			trimmed := strings.TrimSpace(entry)
			if trimmed == "" {
				continue
			}
			key := strings.ToLower(trimmed)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			cleaned = append(cleaned, trimmed)
		}
		next.TransportDisabledClients = cleaned
	}

	searchChanged := false
	if req.SearchMaxConcurrency != nil {
		v := *req.SearchMaxConcurrency
		if v < 1 || v > 32 {
			writeError(w, http.StatusBadRequest, "invalid_search_setting", "search_max_concurrency must be between 1 and 32")
			return
		}
		next.SearchMaxConcurrency = v
		searchChanged = true
	}
	if req.SearchUpstreamTimeoutMS != nil {
		v := *req.SearchUpstreamTimeoutMS
		if v < 500 || v > 30000 {
			writeError(w, http.StatusBadRequest, "invalid_search_setting", "search_upstream_timeout_ms must be between 500 and 30000")
			return
		}
		next.SearchUpstreamTimeoutMS = v
		searchChanged = true
	}
	if req.SearchGracePeriodMS != nil {
		v := *req.SearchGracePeriodMS
		if v < 0 || v > 10000 {
			writeError(w, http.StatusBadRequest, "invalid_search_setting", "search_grace_period_ms must be between 0 and 10000")
			return
		}
		next.SearchGracePeriodMS = v
		searchChanged = true
	}
	if req.SearchTotalTimeoutMS != nil {
		v := *req.SearchTotalTimeoutMS
		if v < 1000 || v > 30000 {
			writeError(w, http.StatusBadRequest, "invalid_search_setting", "search_total_timeout_ms must be between 1000 and 30000")
			return
		}
		next.SearchTotalTimeoutMS = v
		searchChanged = true
	}
	if next.SearchTotalTimeoutMS < next.SearchUpstreamTimeoutMS {
		next.SearchTotalTimeoutMS = next.SearchUpstreamTimeoutMS
	}
	if req.SearchCacheTTLSeconds != nil {
		v := *req.SearchCacheTTLSeconds
		if v < 0 || v > 600 {
			writeError(w, http.StatusBadRequest, "invalid_search_setting", "search_cache_ttl_seconds must be between 0 and 600")
			return
		}
		next.SearchCacheTTLSeconds = v
		searchChanged = true
	}
	if req.SearchMaxResultsPerUpstream != nil {
		v := *req.SearchMaxResultsPerUpstream
		if v < 10 || v > 200 {
			writeError(w, http.StatusBadRequest, "invalid_search_setting", "search_max_results_per_upstream must be between 10 and 200")
			return
		}
		next.SearchMaxResultsPerUpstream = v
		searchChanged = true
	}
	if req.SearchBackgroundCompletion != nil {
		next.SearchBackgroundCompletion = *req.SearchBackgroundCompletion
		searchChanged = true
	}
	if req.SearchDeduplication != nil {
		next.SearchDeduplication = *req.SearchDeduplication
		searchChanged = true
	}
	if req.SearchFullLibraryScan != nil {
		next.SearchFullLibraryScan = *req.SearchFullLibraryScan
		searchChanged = true
	}

	schedulerChanged := false
	if req.SchedulerDefaultMode != nil {
		norm, ok := normalizeSchedulerDefaultMode(*req.SchedulerDefaultMode)
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid_scheduler_mode", "scheduler_default_mode must be balanced, quality_first, speed_first, or primary_first")
			return
		}
		if next.SchedulerDefaultMode != norm {
			schedulerChanged = true
		}
		next.SchedulerDefaultMode = norm
	}

	h.settingsMu.RLock()
	nextOIDCSecret := h.oidcClientSecret
	h.settingsMu.RUnlock()
	oidcSecretChanged := false

	if req.OIDCEnabled != nil {
		next.OIDCEnabled = *req.OIDCEnabled
	}
	if req.OIDCProviderName != nil {
		name := strings.TrimSpace(*req.OIDCProviderName)
		if name == "" {
			name = "Identity"
		}
		next.OIDCProviderName = name
	}
	if req.OIDCIssuer != nil {
		rawIssuer := strings.TrimSpace(*req.OIDCIssuer)
		if rawIssuer == "" {
			next.OIDCIssuer = ""
		} else {
			normIssuer, err := oidc.NormalizeIssuer(rawIssuer)
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid_oidc_issuer", err.Error())
				return
			}
			next.OIDCIssuer = normIssuer
		}
	}
	if req.OIDCClientID != nil {
		next.OIDCClientID = strings.TrimSpace(*req.OIDCClientID)
	}
	if req.OIDCTokenAuthMethod != nil {
		normMethod, err := oidc.ValidateTokenAuthMethod(*req.OIDCTokenAuthMethod)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_oidc_auth_method", err.Error())
			return
		}
		next.OIDCTokenAuthMethod = normMethod
	}
	if req.OIDCScopes != nil {
		normScopes, err := oidc.NormalizeScopes(*req.OIDCScopes)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_oidc_scopes", err.Error())
			return
		}
		next.OIDCScopes = normScopes
	}
	if req.OIDCRedirectURI != nil {
		normRedir, err := oidc.ValidateRedirectURI(*req.OIDCRedirectURI)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_oidc_redirect_uri", err.Error())
			return
		}
		next.OIDCRedirectURI = normRedir
	}
	if req.OIDCClearClientSecret != nil && *req.OIDCClearClientSecret {
		nextOIDCSecret = ""
		oidcSecretChanged = true
	} else if req.OIDCClientSecret != nil {
		trimmedSecret := strings.TrimSpace(*req.OIDCClientSecret)
		if trimmedSecret != "" {
			nextOIDCSecret = trimmedSecret
			oidcSecretChanged = true
		}
	}
	next.OIDCHasClientSecret = nextOIDCSecret != ""

	if next.OIDCEnabled {
		if _, err := oidc.NormalizeIssuer(next.OIDCIssuer); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_oidc_config", "a valid HTTPS OIDC issuer is required when OIDC is enabled")
			return
		}
		if next.OIDCClientID == "" {
			writeError(w, http.StatusBadRequest, "invalid_oidc_config", "oidc_client_id is required when OIDC is enabled")
			return
		}
		if next.OIDCTokenAuthMethod != "none" && nextOIDCSecret == "" {
			writeError(w, http.StatusBadRequest, "invalid_oidc_config", "oidc_client_secret is required unless token_auth_method is none")
			return
		}
	}

	var encryptedOIDCSecret string
	if oidcSecretChanged {
		if nextOIDCSecret != "" {
			if h.deps.Cipher == nil {
				writeError(w, http.StatusInternalServerError, "cipher_unavailable", "master key cipher is unavailable to encrypt OIDC client secret")
				return
			}
			enc, err := h.deps.Cipher.Encrypt(nextOIDCSecret)
			if err != nil {
				h.deps.Logger.Error("encrypt oidc client secret failed", "err", err)
				writeError(w, http.StatusInternalServerError, "internal_error", "failed to encrypt OIDC client secret")
				return
			}
			encryptedOIDCSecret = enc
		}
	}

	// Persist settings to system_settings atomically in a single transaction, then apply live.
	pairs := []struct {
		key string
		val any
	}{
		{settingKeyServerName, next.ServerName},
		{settingKeyPublicURL, next.PublicURL},
		{settingKeyTrustedProxies, next.TrustedProxies},
		{settingKeyMaskLogIPs, next.MaskLogIPs},
		{settingKeyTransportDefaultMode, next.TransportDefaultMode},
		{settingKeyTransportDisabledClients, next.TransportDisabledClients},
		{settingKeySearchMaxConcurrency, next.SearchMaxConcurrency},
		{settingKeySearchUpstreamTimeoutMS, next.SearchUpstreamTimeoutMS},
		{settingKeySearchGracePeriodMS, next.SearchGracePeriodMS},
		{settingKeySearchTotalTimeoutMS, next.SearchTotalTimeoutMS},
		{settingKeySearchCacheTTLSeconds, next.SearchCacheTTLSeconds},
		{settingKeySearchMaxResultsPerUp, next.SearchMaxResultsPerUpstream},
		{settingKeySearchBgCompletion, next.SearchBackgroundCompletion},
		{settingKeySearchDeduplication, next.SearchDeduplication},
		{settingKeySearchFullLibraryScan, next.SearchFullLibraryScan},
		{settingKeySchedulerDefaultMode, next.SchedulerDefaultMode},
		{settingKeyOIDCEnabled, next.OIDCEnabled},
		{settingKeyOIDCProviderName, next.OIDCProviderName},
		{settingKeyOIDCIssuer, next.OIDCIssuer},
		{settingKeyOIDCClientID, next.OIDCClientID},
		{settingKeyOIDCTokenAuthMethod, next.OIDCTokenAuthMethod},
		{settingKeyOIDCScopes, next.OIDCScopes},
		{settingKeyOIDCRedirectURI, next.OIDCRedirectURI},
	}
	if oidcSecretChanged {
		pairs = append(pairs, struct {
			key string
			val any
		}{settingKeyOIDCClientSecretEnc, encryptedOIDCSecret})
	}
	encodedPairs := make(map[string]string, len(pairs))
	for _, p := range pairs {
		encoded, err := json.Marshal(p.val)
		if err != nil {
			h.deps.Logger.Error("marshal system setting failed", "key", p.key, "err", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to encode settings")
			return
		}
		encodedPairs[p.key] = string(encoded)
	}
	if err := h.deps.Store.SetSettingsBatch(r.Context(), encodedPairs); err != nil {
		h.deps.Logger.Error("persist system settings failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to save settings")
		return
	}

	if h.deps.IPResolver != nil {
		if err := h.deps.IPResolver.UpdateTrustedProxies(next.TrustedProxies); err != nil {
			h.deps.Logger.Error("update live trusted proxies failed", "err", err)
			writeError(w, http.StatusBadRequest, "invalid_trusted_proxies", err.Error())
			return
		}
	}

	h.settingsMu.Lock()
	h.settings = SystemSettings{
		PublicURL:                   next.PublicURL,
		ServerName:                  next.ServerName,
		TrustedProxies:              append([]string(nil), next.TrustedProxies...),
		MaskLogIPs:                  next.MaskLogIPs,
		TransportDefaultMode:        next.TransportDefaultMode,
		TransportDisabledClients:    append([]string(nil), next.TransportDisabledClients...),
		SearchMaxConcurrency:        next.SearchMaxConcurrency,
		SearchUpstreamTimeoutMS:     next.SearchUpstreamTimeoutMS,
		SearchGracePeriodMS:         next.SearchGracePeriodMS,
		SearchTotalTimeoutMS:        next.SearchTotalTimeoutMS,
		SearchCacheTTLSeconds:       next.SearchCacheTTLSeconds,
		SearchMaxResultsPerUpstream: next.SearchMaxResultsPerUpstream,
		SearchBackgroundCompletion:  next.SearchBackgroundCompletion,
		SearchDeduplication:         next.SearchDeduplication,
		SearchFullLibraryScan:       next.SearchFullLibraryScan,
		SchedulerDefaultMode:        next.SchedulerDefaultMode,
		OIDCEnabled:                 next.OIDCEnabled,
		OIDCProviderName:            next.OIDCProviderName,
		OIDCIssuer:                  next.OIDCIssuer,
		OIDCClientID:                next.OIDCClientID,
		OIDCHasClientSecret:         next.OIDCHasClientSecret,
		OIDCTokenAuthMethod:         next.OIDCTokenAuthMethod,
		OIDCScopes:                  next.OIDCScopes,
		OIDCRedirectURI:             next.OIDCRedirectURI,
	}
	h.oidcClientSecret = nextOIDCSecret
	h.settingsMu.Unlock()

	if h.deps.OIDC != nil {
		if err := h.deps.OIDC.UpdateConfig(h.currentOIDCRuntimeConfig()); err != nil {
			h.deps.Logger.Warn("failed to hot-reload OIDC service config", "err", err)
		}
	}

	if searchChanged || schedulerChanged {
		h.invalidateFederationCache()
	}

	ac, _ := authFromContext(r.Context())
	actorID := ""
	if ac.User != nil {
		actorID = ac.User.ID
	}
	ipInfo := h.resolveClientIP(r)
	h.recordAudit(r.Context(), "system", "info", actorID, "", ipInfo.ClientRealIP, "settings.update",
		"Gateway runtime settings updated",
		map[string]any{
			"server_name":            next.ServerName,
			"public_url":             next.PublicURL,
			"trusted_proxies_count":  len(next.TrustedProxies),
			"mask_log_ips":           next.MaskLogIPs,
			"search_grace_ms":        next.SearchGracePeriodMS,
			"search_deduplication":   next.SearchDeduplication,
			"search_full_scan":       next.SearchFullLibraryScan,
			"scheduler_default_mode": next.SchedulerDefaultMode,
			"oidc_enabled":           next.OIDCEnabled,
			"oidc_issuer":            next.OIDCIssuer,
			"oidc_secret_updated":    oidcSecretChanged,
		},
	)

	respSettings := h.CurrentSettings()
	respSettings.OIDCEffectiveRedirectURI = h.effectiveOIDCRedirectURI(r)
	respSettings.OIDCBackchannelLogoutURI = h.effectiveOIDCBackchannelLogoutURI(r)
	writeJSON(w, http.StatusOK, respSettings)
}

func (h *Handler) handleDiagnoseSearch(w http.ResponseWriter, r *http.Request) {
	if h.deps.Federation == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "federation service unavailable")
		return
	}
	ac, ok := authFromContext(r.Context())
	if !ok || ac.User == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}

	var req searchDiagnoseRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		writeError(w, http.StatusBadRequest, "invalid_query", "query must not be empty")
		return
	}

	report, err := h.deps.Federation.DiagnoseSearch(r.Context(), ac.User.ID, nil, h.resolveClientIP(r), federation.SearchDiagnoseOptions{
		Query:            query,
		Mode:             req.Mode,
		ItemTypes:        req.ItemTypes,
		VirtualLibraryID: strings.TrimSpace(req.VirtualLibraryID),
		Limit:            req.Limit,
		BypassCache:      req.BypassCache,
	})
	if err != nil {
		switch {
		case err == federation.ErrNoAuthorizedUpstream:
			writeError(w, http.StatusBadRequest, "no_authorized_upstream", "current admin user has no authorized upstream servers configured")
		case err == metadata.ErrItemNotFound:
			writeError(w, http.StatusNotFound, "not_found", "virtual library not found")
		case err == metadata.ErrItemUnauthorized:
			writeError(w, http.StatusForbidden, "forbidden", "virtual library is disabled or not permitted")
		default:
			writeError(w, http.StatusBadGateway, "search_failed", err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, report)
}
