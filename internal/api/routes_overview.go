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
	"relay/internal/metrics"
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
	PublicURL                *string   `json:"public_url"`
	ServerName               *string   `json:"server_name"`
	TrustedProxies           *[]string `json:"trusted_proxies"`
	MaskLogIPs               *bool     `json:"mask_log_ips"`
	TransportDefaultMode     *string   `json:"transport_default_mode"`
	TransportDisabledClients *[]string `json:"transport_disabled_clients"`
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
	writeJSON(w, http.StatusOK, h.CurrentSettings())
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
			writeError(w, http.StatusBadRequest, "invalid_transport_mode", "transport_default_mode must be auto, redirect, or proxy")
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
		PublicURL:                next.PublicURL,
		ServerName:               next.ServerName,
		TrustedProxies:           append([]string(nil), next.TrustedProxies...),
		MaskLogIPs:               next.MaskLogIPs,
		TransportDefaultMode:     next.TransportDefaultMode,
		TransportDisabledClients: append([]string(nil), next.TransportDisabledClients...),
	}
	h.settingsMu.Unlock()

	ac, _ := authFromContext(r.Context())
	actorID := ""
	if ac.User != nil {
		actorID = ac.User.ID
	}
	ipInfo := h.resolveClientIP(r)
	h.recordAudit(r.Context(), "system", "info", actorID, "", ipInfo.ClientRealIP, "settings.update",
		"Gateway runtime settings updated",
		map[string]any{
			"server_name":           next.ServerName,
			"public_url":            next.PublicURL,
			"trusted_proxies_count": len(next.TrustedProxies),
			"mask_log_ips":          next.MaskLogIPs,
		},
	)

	writeJSON(w, http.StatusOK, h.CurrentSettings())
}
