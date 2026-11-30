package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

func (s *Store) CreateUpstream(ctx context.Context, up *Upstream) error {
	now := time.Now().UTC()
	if up.ID == "" {
		up.ID = NewID()
	}
	if up.ClientIPMode == "" {
		up.ClientIPMode = "standard"
	}
	if up.IPForwardStatus == "" {
		if up.ClientIPMode == "trusted_forward" && up.ForwardRealIP {
			up.IPForwardStatus = "unverified"
		} else {
			up.IPForwardStatus = "not_applicable"
		}
	}
	if up.AllowPrivateCIDRsJSON == "" {
		up.AllowPrivateCIDRsJSON = "[]"
	}
	if up.CustomHeadersJSON == "" {
		up.CustomHeadersJSON = "{}"
	}
	if up.ClientIdentityJSON == "" {
		up.ClientIdentityJSON = "{}"
	}
	if up.LibraryScopeJSON == "" {
		up.LibraryScopeJSON = "[]"
	}
	if up.ConnectTimeoutMS <= 0 {
		up.ConnectTimeoutMS = 10000
	}
	if up.RequestTimeoutMS <= 0 {
		up.RequestTimeoutMS = 30000
	}
	if up.RateLimitRPS <= 0 {
		up.RateLimitRPS = 20
	}
	if up.MaxPlaybackSessions <= 0 {
		up.MaxPlaybackSessions = 10
	}
	if up.MaxDevices <= 0 {
		up.MaxDevices = 20
	}
	if up.MaxOnlineDevices <= 0 {
		up.MaxOnlineDevices = 10
	}
	if up.TransportMode == "" {
		up.TransportMode = "inherit"
	}
	if up.DirectRedirectStatus == "" {
		up.DirectRedirectStatus = "unknown"
	}
	if !up.RolesExplicit && !up.PrimaryCatalog && !up.SearchEnabled && !up.PlaybackEnabled {
		up.SearchEnabled = true
		up.PlaybackEnabled = true
	}
	up.CreatedAt = now
	up.UpdatedAt = now

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if up.PrimaryCatalog {
		if _, err := tx.ExecContext(ctx, `UPDATE upstreams SET primary_catalog = 0, updated_at = ? WHERE primary_catalog = 1`, now); err != nil {
			return err
		}
	} else if up.Enabled && !up.RolesExplicit {
		var existingPrimary int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM upstreams WHERE primary_catalog = 1`).Scan(&existingPrimary); err == nil && existingPrimary == 0 {
			up.PrimaryCatalog = true
		}
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO upstreams (
			id, name, base_url, enabled, priority, primary_catalog, search_enabled, playback_enabled,
			client_ip_mode, forward_real_ip, ip_forward_status,
			ip_forward_verified_at, last_observed_ip, allow_private_cidrs_json, custom_headers_json,
			outbound_proxy_url, client_identity_json, connect_timeout_ms, request_timeout_ms, rate_limit_rps,
			max_playback_sessions, max_devices, max_online_devices, bandwidth_limit_bps, traffic_limit_bytes,
			library_scope_json, allow_auto_schedule, allow_full_sync,
			transport_mode, allow_direct_redirect, allow_token_redirect, direct_redirect_status,
			server_id, server_version, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		up.ID, up.Name, up.BaseURL, boolToInt(up.Enabled), up.Priority,
		boolToInt(up.PrimaryCatalog), boolToInt(up.SearchEnabled), boolToInt(up.PlaybackEnabled),
		up.ClientIPMode, boolToInt(up.ForwardRealIP), up.IPForwardStatus,
		up.IPForwardVerifiedAt, up.LastObservedIP, up.AllowPrivateCIDRsJSON, up.CustomHeadersJSON,
		up.OutboundProxyURL, up.ClientIdentityJSON, up.ConnectTimeoutMS, up.RequestTimeoutMS, up.RateLimitRPS,
		up.MaxPlaybackSessions, up.MaxDevices, up.MaxOnlineDevices, up.BandwidthLimitBPS, up.TrafficLimitBytes,
		up.LibraryScopeJSON, boolToInt(up.AllowAutoSchedule), boolToInt(up.AllowFullSync),
		up.TransportMode, boolToInt(up.AllowDirectRedirect), boolToInt(up.AllowTokenRedirect), up.DirectRedirectStatus,
		up.ServerID, up.ServerVersion, now, now,
	)
	if err != nil {
		return err
	}

	// Ensure primary endpoint, health row, and policy row exist.
	_, err = tx.ExecContext(ctx, `
		INSERT INTO upstream_endpoints (id, upstream_id, url, is_primary, priority, enabled, created_at, updated_at)
		VALUES (?, ?, ?, 1, 1, 1, ?, ?)`, NewID(), up.ID, up.BaseURL, now, now)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO upstream_health (id, upstream_id, status, updated_at)
		VALUES (?, ?, 'unknown', ?)`, NewID(), up.ID, now)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO upstream_policies (id, upstream_id, updated_at)
		VALUES (?, ?, ?)`, NewID(), up.ID, now)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) UpdateUpstream(ctx context.Context, up *Upstream) error {
	now := time.Now().UTC()
	up.UpdatedAt = now
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if up.TransportMode == "" {
		up.TransportMode = "inherit"
	}
	if up.PrimaryCatalog {
		if _, err := tx.ExecContext(ctx, `UPDATE upstreams SET primary_catalog = 0, updated_at = ? WHERE primary_catalog = 1 AND id != ?`, now, up.ID); err != nil {
			return err
		}
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE upstreams SET
			name = ?, base_url = ?, enabled = ?, priority = ?,
			primary_catalog = ?, search_enabled = ?, playback_enabled = ?,
			client_ip_mode = ?, forward_real_ip = ?,
			ip_forward_status = ?, ip_forward_verified_at = ?, last_observed_ip = ?,
			allow_private_cidrs_json = ?, custom_headers_json = ?, outbound_proxy_url = ?,
			client_identity_json = ?, connect_timeout_ms = ?, request_timeout_ms = ?, rate_limit_rps = ?,
			max_playback_sessions = ?, max_devices = ?, max_online_devices = ?,
			bandwidth_limit_bps = ?, traffic_limit_bytes = ?, library_scope_json = ?,
			allow_auto_schedule = ?, allow_full_sync = ?,
			transport_mode = ?, allow_direct_redirect = ?, allow_token_redirect = ?,
			server_id = ?, server_version = ?, updated_at = ?
		WHERE id = ?`,
		up.Name, up.BaseURL, boolToInt(up.Enabled), up.Priority,
		boolToInt(up.PrimaryCatalog), boolToInt(up.SearchEnabled), boolToInt(up.PlaybackEnabled),
		up.ClientIPMode, boolToInt(up.ForwardRealIP),
		up.IPForwardStatus, up.IPForwardVerifiedAt, up.LastObservedIP,
		up.AllowPrivateCIDRsJSON, up.CustomHeadersJSON, up.OutboundProxyURL,
		up.ClientIdentityJSON, up.ConnectTimeoutMS, up.RequestTimeoutMS, up.RateLimitRPS,
		up.MaxPlaybackSessions, up.MaxDevices, up.MaxOnlineDevices,
		up.BandwidthLimitBPS, up.TrafficLimitBytes, up.LibraryScopeJSON,
		boolToInt(up.AllowAutoSchedule), boolToInt(up.AllowFullSync),
		up.TransportMode, boolToInt(up.AllowDirectRedirect), boolToInt(up.AllowTokenRedirect),
		up.ServerID, up.ServerVersion, now, up.ID,
	)
	if err != nil {
		return err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return ErrNotFound
	}
	_, _ = tx.ExecContext(ctx, `UPDATE upstream_endpoints SET url = ?, updated_at = ? WHERE upstream_id = ? AND is_primary = 1`, up.BaseURL, now, up.ID)
	return tx.Commit()
}

func (s *Store) DeleteUpstream(ctx context.Context, id string) error {
	res, err := s.writer.ExecContext(ctx, `DELETE FROM upstreams WHERE id = ?`, id)
	if err != nil {
		return err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

const upstreamSelectCols = `
	id, name, base_url, enabled, priority, primary_catalog, search_enabled, playback_enabled,
	client_ip_mode, forward_real_ip, ip_forward_status,
	ip_forward_verified_at, last_observed_ip, allow_private_cidrs_json, custom_headers_json,
	outbound_proxy_url, client_identity_json, connect_timeout_ms, request_timeout_ms, rate_limit_rps,
	max_playback_sessions, max_devices, max_online_devices, bandwidth_limit_bps, traffic_limit_bytes,
	library_scope_json, allow_auto_schedule, allow_full_sync,
	transport_mode, allow_direct_redirect, allow_token_redirect, direct_redirect_status, direct_cdn_detected,
	direct_ip_bound, direct_requires_auth_header, direct_range_supported,
	direct_last_checked_at, direct_check_expires_at, direct_last_result,
	direct_fail_reason, proxy_fallback_reason, last_success_transport_mode,
	server_id, server_version, created_at, updated_at`

func scanUpstream(row interface{ Scan(dest ...any) error }) (*Upstream, error) {
	var up Upstream
	var enabled, primaryCat, searchEn, playEn, fwd, autoSched, fullSync int
	var allowDirect, allowToken, cdnDet, ipBound, reqAuth, rangeSupp int
	var verifiedAt, checkedAt, expiresAt sql.NullTime
	err := row.Scan(
		&up.ID, &up.Name, &up.BaseURL, &enabled, &up.Priority, &primaryCat, &searchEn, &playEn,
		&up.ClientIPMode, &fwd, &up.IPForwardStatus,
		&verifiedAt, &up.LastObservedIP, &up.AllowPrivateCIDRsJSON, &up.CustomHeadersJSON,
		&up.OutboundProxyURL, &up.ClientIdentityJSON, &up.ConnectTimeoutMS, &up.RequestTimeoutMS, &up.RateLimitRPS,
		&up.MaxPlaybackSessions, &up.MaxDevices, &up.MaxOnlineDevices, &up.BandwidthLimitBPS, &up.TrafficLimitBytes,
		&up.LibraryScopeJSON, &autoSched, &fullSync,
		&up.TransportMode, &allowDirect, &allowToken, &up.DirectRedirectStatus, &cdnDet,
		&ipBound, &reqAuth, &rangeSupp,
		&checkedAt, &expiresAt, &up.DirectLastResult,
		&up.DirectFailReason, &up.ProxyFallbackReason, &up.LastSuccessTransportMode,
		&up.ServerID, &up.ServerVersion, &up.CreatedAt, &up.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	up.Enabled = enabled != 0
	up.PrimaryCatalog = primaryCat != 0
	up.SearchEnabled = searchEn != 0
	up.PlaybackEnabled = playEn != 0
	up.ForwardRealIP = fwd != 0
	up.AllowAutoSchedule = autoSched != 0
	up.AllowFullSync = fullSync != 0
	up.AllowDirectRedirect = allowDirect != 0
	up.AllowTokenRedirect = allowToken != 0
	up.DirectCDNDetected = cdnDet != 0
	up.DirectIPBound = ipBound != 0
	up.DirectRequiresAuthHeader = reqAuth != 0
	up.DirectRangeSupported = rangeSupp != 0
	if verifiedAt.Valid {
		t := verifiedAt.Time
		up.IPForwardVerifiedAt = &t
	}
	if checkedAt.Valid {
		t := checkedAt.Time
		up.DirectLastCheckedAt = &t
	}
	if expiresAt.Valid {
		t := expiresAt.Time
		up.DirectCheckExpiresAt = &t
	}
	return &up, nil
}

// SetPrimaryCatalog atomically switches the single global Primary Catalog upstream.
func (s *Store) SetPrimaryCatalog(ctx context.Context, upstreamID string) error {
	now := time.Now().UTC()
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM upstreams WHERE id = ?`, upstreamID).Scan(&exists); err != nil {
		return err
	}
	if exists == 0 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `UPDATE upstreams SET primary_catalog = 0, updated_at = ? WHERE primary_catalog = 1 AND id != ?`, now, upstreamID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE upstreams SET primary_catalog = 1, updated_at = ? WHERE id = ?`, now, upstreamID); err != nil {
		return err
	}
	return tx.Commit()
}

// UpdateUpstreamRoles atomically updates role flags (primary_catalog, search_enabled, playback_enabled).
func (s *Store) UpdateUpstreamRoles(ctx context.Context, upstreamID string, primaryCatalog, searchEnabled, playbackEnabled *bool) (*Upstream, error) {
	now := time.Now().UTC()
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var curPrimary, curSearch, curPlay int
	if err := tx.QueryRowContext(ctx, `SELECT primary_catalog, search_enabled, playback_enabled FROM upstreams WHERE id = ?`, upstreamID).Scan(&curPrimary, &curSearch, &curPlay); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	nextPrimary := curPrimary != 0
	nextSearch := curSearch != 0
	nextPlay := curPlay != 0
	if primaryCatalog != nil {
		nextPrimary = *primaryCatalog
	}
	if searchEnabled != nil {
		nextSearch = *searchEnabled
	}
	if playbackEnabled != nil {
		nextPlay = *playbackEnabled
	}
	if nextPrimary {
		if _, err := tx.ExecContext(ctx, `UPDATE upstreams SET primary_catalog = 0, updated_at = ? WHERE primary_catalog = 1 AND id != ?`, now, upstreamID); err != nil {
			return nil, err
		}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE upstreams SET primary_catalog = ?, search_enabled = ?, playback_enabled = ?, updated_at = ?
		WHERE id = ?`,
		boolToInt(nextPrimary), boolToInt(nextSearch), boolToInt(nextPlay), now, upstreamID,
	); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetUpstreamByID(ctx, upstreamID)
}

// GetPrimaryCatalogUpstream returns the single configured primary catalog upstream (if any).
func (s *Store) GetPrimaryCatalogUpstream(ctx context.Context) (*Upstream, error) {
	row := s.reader.QueryRowContext(ctx, `SELECT `+upstreamSelectCols+` FROM upstreams WHERE primary_catalog = 1 LIMIT 1`)
	return scanUpstream(row)
}

func (s *Store) GetUpstreamByID(ctx context.Context, id string) (*Upstream, error) {
	row := s.reader.QueryRowContext(ctx, `SELECT `+upstreamSelectCols+` FROM upstreams WHERE id = ?`, id)
	return scanUpstream(row)
}

func (s *Store) ListUpstreams(ctx context.Context) ([]Upstream, error) {
	rows, err := s.reader.QueryContext(ctx, `SELECT `+upstreamSelectCols+` FROM upstreams ORDER BY priority ASC, name ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Upstream, 0)
	for rows.Next() {
		u, err := scanUpstream(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *u)
	}
	return out, rows.Err()
}

func (s *Store) UpsertUpstreamHealth(ctx context.Context, h *UpstreamHealth) error {
	now := time.Now().UTC()
	h.UpdatedAt = now
	if h.ID == "" {
		h.ID = NewID()
	}
	apiLat := h.APILatencyMS
	if apiLat <= 0 && h.LatencyMS > 0 {
		apiLat = h.LatencyMS
	}
	_, err := s.writer.ExecContext(ctx, `
		INSERT INTO upstream_health (
			id, upstream_id, status, latency_ms, api_latency_ms, media_ttfb_ms,
			playback_success_count, playback_failure_count,
			last_check_at, last_success_at,
			last_error_code, last_error_message, consecutive_failures, movie_count, series_count, range_supported, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(upstream_id) DO UPDATE SET
			status = excluded.status,
			latency_ms = CASE WHEN excluded.latency_ms > 0 THEN excluded.latency_ms ELSE upstream_health.latency_ms END,
			api_latency_ms = CASE WHEN excluded.api_latency_ms > 0 THEN excluded.api_latency_ms ELSE upstream_health.api_latency_ms END,
			media_ttfb_ms = CASE WHEN excluded.media_ttfb_ms > 0 THEN excluded.media_ttfb_ms ELSE upstream_health.media_ttfb_ms END,
			playback_success_count = CASE WHEN excluded.playback_success_count > 0 THEN excluded.playback_success_count ELSE upstream_health.playback_success_count END,
			playback_failure_count = CASE WHEN excluded.playback_failure_count > 0 THEN excluded.playback_failure_count ELSE upstream_health.playback_failure_count END,
			last_check_at = excluded.last_check_at,
			last_success_at = COALESCE(excluded.last_success_at, upstream_health.last_success_at),
			last_error_code = excluded.last_error_code,
			last_error_message = excluded.last_error_message,
			consecutive_failures = excluded.consecutive_failures,
			movie_count = CASE WHEN excluded.movie_count > 0 THEN excluded.movie_count ELSE upstream_health.movie_count END,
			series_count = CASE WHEN excluded.series_count > 0 THEN excluded.series_count ELSE upstream_health.series_count END,
			range_supported = excluded.range_supported,
			updated_at = excluded.updated_at`,
		h.ID, h.UpstreamID, h.Status, h.LatencyMS, apiLat, h.MediaTTFBMS,
		h.PlaybackSuccessCount, h.PlaybackFailureCount,
		h.LastCheckAt, h.LastSuccessAt,
		h.LastErrorCode, h.LastErrorMessage, h.ConsecutiveFailures, h.MovieCount, h.SeriesCount, boolToInt(h.RangeSupported), now,
	)
	return err
}

// RecordUpstreamAPILatency records an observed Emby API response latency (separate from media TTFB)
// and updates real connectivity status without erasing media streaming telemetry.
func (s *Store) RecordUpstreamAPILatency(ctx context.Context, upstreamID string, latencyMS int, ok bool, errCode, errMsg string) {
	if upstreamID == "" {
		return
	}
	now := time.Now().UTC()
	if ok {
		if latencyMS < 1 {
			latencyMS = 1
		}
		_, _ = s.writer.ExecContext(ctx, `
			INSERT INTO upstream_health (
				id, upstream_id, status, latency_ms, api_latency_ms, last_check_at, last_success_at,
				last_error_code, last_error_message, consecutive_failures, updated_at
			) VALUES (?, ?, 'online', ?, ?, ?, ?, '', '', 0, ?)
			ON CONFLICT(upstream_id) DO UPDATE SET
				status = 'online',
				latency_ms = ?,
				api_latency_ms = CASE WHEN upstream_health.api_latency_ms > 0 THEN CAST((upstream_health.api_latency_ms * 2 + ?) / 3 AS INTEGER) ELSE ? END,
				last_check_at = ?,
				last_success_at = ?,
				last_error_code = '',
				last_error_message = '',
				consecutive_failures = 0,
				updated_at = ?`,
			NewID(), upstreamID, latencyMS, latencyMS, now, now, now,
			latencyMS, latencyMS, latencyMS, now, now, now,
		)
		return
	}
	_, _ = s.writer.ExecContext(ctx, `
		INSERT INTO upstream_health (
			id, upstream_id, status, last_check_at, last_error_code, last_error_message, consecutive_failures, updated_at
		) VALUES (?, ?, 'degraded', ?, ?, ?, 1, ?)
		ON CONFLICT(upstream_id) DO UPDATE SET
			consecutive_failures = upstream_health.consecutive_failures + 1,
			status = CASE WHEN upstream_health.consecutive_failures + 1 >= 3 THEN 'offline' ELSE 'degraded' END,
			last_check_at = ?,
			last_error_code = ?,
			last_error_message = ?,
			updated_at = ?`,
		NewID(), upstreamID, now, errCode, errMsg, now,
		now, errCode, errMsg, now,
	)
}

// RecordUpstreamMediaTelemetry records media streaming TTFB and playback success/failure counts
// independently from Emby control-plane API latency.
func (s *Store) RecordUpstreamMediaTelemetry(ctx context.Context, upstreamID string, ttfbMS int, playbackOK bool) {
	if upstreamID == "" {
		return
	}
	now := time.Now().UTC()
	succInc := 0
	failInc := 0
	if playbackOK {
		succInc = 1
	} else {
		failInc = 1
	}
	_, _ = s.writer.ExecContext(ctx, `
		INSERT INTO upstream_health (
			id, upstream_id, status, media_ttfb_ms, playback_success_count, playback_failure_count, updated_at
		) VALUES (?, ?, 'online', ?, ?, ?, ?)
		ON CONFLICT(upstream_id) DO UPDATE SET
			media_ttfb_ms = CASE
				WHEN ? > 0 AND upstream_health.media_ttfb_ms > 0 THEN CAST((upstream_health.media_ttfb_ms * 2 + ?) / 3 AS INTEGER)
				WHEN ? > 0 THEN ?
				ELSE upstream_health.media_ttfb_ms
			END,
			playback_success_count = upstream_health.playback_success_count + ?,
			playback_failure_count = upstream_health.playback_failure_count + ?,
			updated_at = ?`,
		NewID(), upstreamID, ttfbMS, succInc, failInc, now,
		ttfbMS, ttfbMS, ttfbMS, ttfbMS, succInc, failInc, now,
	)
}

func (s *Store) GetUpstreamHealth(ctx context.Context, upstreamID string) (*UpstreamHealth, error) {
	var h UpstreamHealth
	var lastCheck, lastSuccess sql.NullTime
	var rangeSup int
	err := s.reader.QueryRowContext(ctx, `
		SELECT id, upstream_id, status, latency_ms, api_latency_ms, media_ttfb_ms,
			playback_success_count, playback_failure_count,
			last_check_at, last_success_at,
			last_error_code, last_error_message, consecutive_failures, movie_count, series_count, range_supported, updated_at
		FROM upstream_health WHERE upstream_id = ?`, upstreamID).Scan(
		&h.ID, &h.UpstreamID, &h.Status, &h.LatencyMS, &h.APILatencyMS, &h.MediaTTFBMS,
		&h.PlaybackSuccessCount, &h.PlaybackFailureCount,
		&lastCheck, &lastSuccess,
		&h.LastErrorCode, &h.LastErrorMessage, &h.ConsecutiveFailures, &h.MovieCount, &h.SeriesCount, &rangeSup, &h.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return &UpstreamHealth{UpstreamID: upstreamID, Status: "unknown"}, nil
		}
		return nil, err
	}
	if lastCheck.Valid {
		t := lastCheck.Time
		h.LastCheckAt = &t
	}
	if lastSuccess.Valid {
		t := lastSuccess.Time
		h.LastSuccessAt = &t
	}
	h.RangeSupported = rangeSup != 0
	return &h, nil
}

func (s *Store) CreateUpstreamAccount(ctx context.Context, acc *UpstreamAccount, cred *UpstreamCredential) error {
	now := time.Now().UTC()
	if acc.ID == "" {
		acc.ID = NewID()
	}
	if acc.AuthMode == "" {
		acc.AuthMode = "user_binding"
	}
	if acc.Status == "" {
		acc.Status = "active"
	}
	if acc.MaxPlaybackSessions <= 0 {
		acc.MaxPlaybackSessions = 2
	}
	if acc.MaxDevices <= 0 {
		acc.MaxDevices = 5
	}
	if acc.MaxOnlineDevices <= 0 {
		acc.MaxOnlineDevices = 3
	}
	acc.CreatedAt = now
	acc.UpdatedAt = now

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(ctx, `
		INSERT INTO upstream_accounts (
			id, upstream_id, label, auth_mode, owner_user_id, upstream_user_id, upstream_username,
			enabled, max_playback_sessions, max_devices, max_online_devices, bandwidth_limit_bps, traffic_limit_bytes,
			status, last_auth_at, last_error, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		acc.ID, acc.UpstreamID, acc.Label, acc.AuthMode, acc.OwnerUserID, acc.UpstreamUserID, acc.UpstreamUsername,
		boolToInt(acc.Enabled), acc.MaxPlaybackSessions, acc.MaxDevices, acc.MaxOnlineDevices, acc.BandwidthLimitBPS, acc.TrafficLimitBytes,
		acc.Status, acc.LastAuthAt, acc.LastError, now, now,
	)
	if err != nil {
		return err
	}

	if cred != nil {
		if cred.ID == "" {
			cred.ID = NewID()
		}
		cred.UpstreamAccountID = acc.ID
		if cred.KeyVersion <= 0 {
			cred.KeyVersion = 1
		}
		cred.UpdatedAt = now
		_, err = tx.ExecContext(ctx, `
			INSERT INTO upstream_credentials (id, upstream_account_id, encrypted_password, encrypted_access_token, key_version, token_expires_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			cred.ID, cred.UpstreamAccountID, cred.EncryptedPassword, cred.EncryptedAccessToken, cred.KeyVersion, cred.TokenExpiresAt, now,
		)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) UpdateUpstreamAccountAuth(ctx context.Context, accountID, upstreamUserID, status, lastError, encToken string) error {
	_, err := s.UpdateUpstreamAccountAuthIfCredMatches(ctx, accountID, "", false, upstreamUserID, status, lastError, encToken)
	return err
}

// UpdateUpstreamAccountAuthIfCredMatches updates upstream account auth metadata and optionally
// encrypted_access_token. When checkCred is true, the write is aborted (returning updated=false, nil)
// if upstream_credentials.encrypted_password has changed concurrently (credential rotation CAS).
func (s *Store) UpdateUpstreamAccountAuthIfCredMatches(
	ctx context.Context,
	accountID, expectedEncPassword string,
	checkCred bool,
	upstreamUserID, status, lastError, encToken string,
) (bool, error) {
	now := time.Now().UTC()
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	if checkCred {
		var curEncPw string
		err = tx.QueryRowContext(ctx, `
			SELECT COALESCE(encrypted_password, '') FROM upstream_credentials WHERE upstream_account_id = ?`,
			accountID).Scan(&curEncPw)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			return false, err
		}
		if curEncPw != expectedEncPassword {
			return false, nil
		}
	}

	_, err = tx.ExecContext(ctx, `
		UPDATE upstream_accounts
		SET upstream_user_id = CASE WHEN ? != '' THEN ? ELSE upstream_user_id END,
			status = ?, last_auth_at = ?, last_error = ?, updated_at = ?
		WHERE id = ?`, upstreamUserID, upstreamUserID, status, now, lastError, now, accountID)
	if err != nil {
		return false, err
	}
	if encToken != "" {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO upstream_credentials (id, upstream_account_id, encrypted_access_token, key_version, updated_at)
			VALUES (?, ?, ?, 1, ?)
			ON CONFLICT(upstream_account_id) DO UPDATE SET
				encrypted_access_token = excluded.encrypted_access_token,
				updated_at = excluded.updated_at`, NewID(), accountID, encToken, now)
		if err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Store) UpdateUpstreamAccountCredentials(ctx context.Context, accountID, encPassword, encToken string) error {
	now := time.Now().UTC()
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(ctx, `
		INSERT INTO upstream_credentials (id, upstream_account_id, encrypted_password, encrypted_access_token, key_version, updated_at)
		VALUES (?, ?, ?, ?, 1, ?)
		ON CONFLICT(upstream_account_id) DO UPDATE SET
			encrypted_password = CASE WHEN excluded.encrypted_password != '' THEN excluded.encrypted_password ELSE upstream_credentials.encrypted_password END,
			encrypted_access_token = CASE WHEN excluded.encrypted_access_token != '' THEN excluded.encrypted_access_token ELSE upstream_credentials.encrypted_access_token END,
			updated_at = excluded.updated_at`,
		NewID(), accountID, encPassword, encToken, now,
	)
	if err != nil {
		return err
	}
	if encPassword != "" || encToken != "" {
		_, err = tx.ExecContext(ctx, `
			UPDATE device_authorizations SET encrypted_access_token = '', updated_at = ? WHERE upstream_account_id = ?`,
			now, accountID,
		)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) GetUpstreamAccountWithCred(ctx context.Context, accountID string) (*UpstreamAccount, *UpstreamCredential, error) {
	var acc UpstreamAccount
	var ownerID sql.NullString
	var enabled int
	var lastAuth sql.NullTime
	var cred UpstreamCredential
	var credID, encPw, encTok sql.NullString
	var keyVer sql.NullInt64
	var tokExp, credUpd sql.NullTime

	err := s.reader.QueryRowContext(ctx, `
		SELECT
			a.id, a.upstream_id, a.label, a.auth_mode, a.owner_user_id, a.upstream_user_id, a.upstream_username,
			a.enabled, a.max_playback_sessions, a.max_devices, a.max_online_devices, a.bandwidth_limit_bps, a.traffic_limit_bytes,
			a.status, a.last_auth_at, a.last_error, a.created_at, a.updated_at,
			c.id, c.encrypted_password, c.encrypted_access_token, c.key_version, c.token_expires_at, c.updated_at
		FROM upstream_accounts a
		LEFT JOIN upstream_credentials c ON c.upstream_account_id = a.id
		WHERE a.id = ?`, accountID).Scan(
		&acc.ID, &acc.UpstreamID, &acc.Label, &acc.AuthMode, &ownerID, &acc.UpstreamUserID, &acc.UpstreamUsername,
		&enabled, &acc.MaxPlaybackSessions, &acc.MaxDevices, &acc.MaxOnlineDevices, &acc.BandwidthLimitBPS, &acc.TrafficLimitBytes,
		&acc.Status, &lastAuth, &acc.LastError, &acc.CreatedAt, &acc.UpdatedAt,
		&credID, &encPw, &encTok, &keyVer, &tokExp, &credUpd,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, ErrNotFound
		}
		return nil, nil, err
	}
	acc.Enabled = enabled != 0
	if ownerID.Valid {
		v := ownerID.String
		acc.OwnerUserID = &v
	}
	if lastAuth.Valid {
		t := lastAuth.Time
		acc.LastAuthAt = &t
	}
	cred.ID = credID.String
	cred.UpstreamAccountID = acc.ID
	cred.EncryptedPassword = encPw.String
	cred.EncryptedAccessToken = encTok.String
	cred.KeyVersion = int(keyVer.Int64)
	if tokExp.Valid {
		t := tokExp.Time
		cred.TokenExpiresAt = &t
	}
	if credUpd.Valid {
		cred.UpdatedAt = credUpd.Time
	}
	return &acc, &cred, nil
}

func (s *Store) ListUpstreamAccounts(ctx context.Context, upstreamID string) ([]UpstreamAccount, error) {
	query := `
		SELECT id, upstream_id, label, auth_mode, owner_user_id, upstream_user_id, upstream_username,
			enabled, max_playback_sessions, max_devices, max_online_devices, bandwidth_limit_bps, traffic_limit_bytes,
			status, last_auth_at, last_error, created_at, updated_at
		FROM upstream_accounts`
	args := []any{}
	if upstreamID != "" {
		query += ` WHERE upstream_id = ?`
		args = append(args, upstreamID)
	}
	query += ` ORDER BY created_at ASC`
	rows, err := s.reader.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]UpstreamAccount, 0)
	for rows.Next() {
		var acc UpstreamAccount
		var ownerID sql.NullString
		var enabled int
		var lastAuth sql.NullTime
		if err := rows.Scan(
			&acc.ID, &acc.UpstreamID, &acc.Label, &acc.AuthMode, &ownerID, &acc.UpstreamUserID, &acc.UpstreamUsername,
			&enabled, &acc.MaxPlaybackSessions, &acc.MaxDevices, &acc.MaxOnlineDevices, &acc.BandwidthLimitBPS, &acc.TrafficLimitBytes,
			&acc.Status, &lastAuth, &acc.LastError, &acc.CreatedAt, &acc.UpdatedAt,
		); err != nil {
			return nil, err
		}
		acc.Enabled = enabled != 0
		if ownerID.Valid {
			v := ownerID.String
			acc.OwnerUserID = &v
		}
		if lastAuth.Valid {
			t := lastAuth.Time
			acc.LastAuthAt = &t
		}
		out = append(out, acc)
	}
	return out, rows.Err()
}

func (s *Store) UpsertUserPermission(ctx context.Context, p *UserPermission) error {
	now := time.Now().UTC()
	if p.ID == "" {
		p.ID = NewID()
	}
	if p.AccessMode == "" {
		p.AccessMode = "user_binding"
	}
	if p.AllowedLibrariesJSON == "" {
		p.AllowedLibrariesJSON = "[]"
	}
	p.CreatedAt = now
	p.UpdatedAt = now
	_, err := s.writer.ExecContext(ctx, `
		INSERT INTO user_permissions (
			id, user_id, upstream_id, upstream_account_id, access_mode, allowed_libraries_json,
			can_playback, can_download, enabled, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(user_id, upstream_id) DO UPDATE SET
			upstream_account_id = excluded.upstream_account_id,
			access_mode = excluded.access_mode,
			allowed_libraries_json = excluded.allowed_libraries_json,
			can_playback = excluded.can_playback,
			can_download = excluded.can_download,
			enabled = excluded.enabled,
			updated_at = excluded.updated_at`,
		p.ID, p.UserID, p.UpstreamID, p.UpstreamAccountID, p.AccessMode, p.AllowedLibrariesJSON,
		boolToInt(p.CanPlayback), boolToInt(p.CanDownload), boolToInt(p.Enabled), now, now,
	)
	return err
}

func (s *Store) DeleteUserPermission(ctx context.Context, userID, upstreamID string) error {
	_, err := s.writer.ExecContext(ctx, `DELETE FROM user_permissions WHERE user_id = ? AND upstream_id = ?`, userID, upstreamID)
	return err
}

func (s *Store) ListAuthorizedUpstreamsForUser(ctx context.Context, userID string) ([]AuthorizedUpstream, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT
			p.id, p.user_id, p.upstream_id, p.upstream_account_id, p.access_mode, p.allowed_libraries_json,
			p.can_playback, p.can_download, p.enabled, p.created_at, p.updated_at,
			u.id, u.name, u.base_url, u.enabled, u.priority,
			u.primary_catalog, u.search_enabled, u.playback_enabled,
			u.client_ip_mode, u.forward_real_ip, u.ip_forward_status,
			u.ip_forward_verified_at, u.last_observed_ip, u.allow_private_cidrs_json, u.custom_headers_json,
			u.outbound_proxy_url, u.client_identity_json, u.connect_timeout_ms, u.request_timeout_ms, u.rate_limit_rps,
			u.max_playback_sessions, u.max_devices, u.max_online_devices, u.bandwidth_limit_bps, u.traffic_limit_bytes,
			u.library_scope_json, u.allow_auto_schedule, u.allow_full_sync,
			u.transport_mode, u.allow_direct_redirect, u.allow_token_redirect, u.direct_redirect_status, u.direct_cdn_detected,
			u.direct_ip_bound, u.direct_requires_auth_header, u.direct_range_supported,
			u.direct_last_checked_at, u.direct_check_expires_at, u.direct_last_result,
			u.direct_fail_reason, u.proxy_fallback_reason, u.last_success_transport_mode,
			u.server_id, u.server_version, u.created_at, u.updated_at,
			a.id, a.upstream_id, a.label, a.auth_mode, a.owner_user_id, a.upstream_user_id, a.upstream_username,
			a.enabled, a.max_playback_sessions, a.max_devices, a.max_online_devices, a.bandwidth_limit_bps, a.traffic_limit_bytes,
			a.status, a.last_auth_at, a.last_error, a.created_at, a.updated_at,
			COALESCE(c.id, ''), COALESCE(c.encrypted_password, ''), COALESCE(c.encrypted_access_token, ''), COALESCE(c.key_version, 1),
			COALESCE(h.status, 'unknown'), COALESCE(h.latency_ms, 0), COALESCE(h.api_latency_ms, 0),
			COALESCE(h.media_ttfb_ms, 0), COALESCE(h.playback_success_count, 0), COALESCE(h.playback_failure_count, 0),
			COALESCE(h.consecutive_failures, 0), COALESCE(h.range_supported, 0)
		FROM user_permissions p
		JOIN upstreams u ON u.id = p.upstream_id
		JOIN upstream_accounts a ON a.id = p.upstream_account_id
		LEFT JOIN upstream_credentials c ON c.upstream_account_id = a.id
		LEFT JOIN upstream_health h ON h.upstream_id = u.id
		WHERE p.user_id = ? AND p.enabled = 1 AND u.enabled = 1 AND a.enabled = 1
		ORDER BY u.primary_catalog DESC, u.priority ASC, u.name ASC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]AuthorizedUpstream, 0)
	for rows.Next() {
		var item AuthorizedUpstream
		var pPlay, pDown, pEn int
		var uEn, uPrimary, uSearch, uPlay, uFwd, uAuto, uFull int
		var uAllowDir, uAllowTok, uCDN, uIPBound, uReqAuth, uRange int
		var uVer, uChkAt, uExpAt sql.NullTime
		var aOwner sql.NullString
		var aEn int
		var aLastAuth sql.NullTime
		var hRange int
		if err := rows.Scan(
			&item.Permission.ID, &item.Permission.UserID, &item.Permission.UpstreamID, &item.Permission.UpstreamAccountID,
			&item.Permission.AccessMode, &item.Permission.AllowedLibrariesJSON, &pPlay, &pDown, &pEn,
			&item.Permission.CreatedAt, &item.Permission.UpdatedAt,
			&item.Upstream.ID, &item.Upstream.Name, &item.Upstream.BaseURL, &uEn, &item.Upstream.Priority,
			&uPrimary, &uSearch, &uPlay,
			&item.Upstream.ClientIPMode, &uFwd, &item.Upstream.IPForwardStatus, &uVer, &item.Upstream.LastObservedIP,
			&item.Upstream.AllowPrivateCIDRsJSON, &item.Upstream.CustomHeadersJSON, &item.Upstream.OutboundProxyURL,
			&item.Upstream.ClientIdentityJSON, &item.Upstream.ConnectTimeoutMS, &item.Upstream.RequestTimeoutMS,
			&item.Upstream.RateLimitRPS, &item.Upstream.MaxPlaybackSessions, &item.Upstream.MaxDevices,
			&item.Upstream.MaxOnlineDevices, &item.Upstream.BandwidthLimitBPS, &item.Upstream.TrafficLimitBytes,
			&item.Upstream.LibraryScopeJSON, &uAuto, &uFull,
			&item.Upstream.TransportMode, &uAllowDir, &uAllowTok, &item.Upstream.DirectRedirectStatus, &uCDN,
			&uIPBound, &uReqAuth, &uRange,
			&uChkAt, &uExpAt, &item.Upstream.DirectLastResult,
			&item.Upstream.DirectFailReason, &item.Upstream.ProxyFallbackReason, &item.Upstream.LastSuccessTransportMode,
			&item.Upstream.ServerID, &item.Upstream.ServerVersion,
			&item.Upstream.CreatedAt, &item.Upstream.UpdatedAt,
			&item.Account.ID, &item.Account.UpstreamID, &item.Account.Label, &item.Account.AuthMode, &aOwner,
			&item.Account.UpstreamUserID, &item.Account.UpstreamUsername, &aEn, &item.Account.MaxPlaybackSessions,
			&item.Account.MaxDevices, &item.Account.MaxOnlineDevices, &item.Account.BandwidthLimitBPS,
			&item.Account.TrafficLimitBytes, &item.Account.Status, &aLastAuth, &item.Account.LastError,
			&item.Account.CreatedAt, &item.Account.UpdatedAt,
			&item.Credential.ID, &item.Credential.EncryptedPassword, &item.Credential.EncryptedAccessToken, &item.Credential.KeyVersion,
			&item.Health.Status, &item.Health.LatencyMS, &item.Health.APILatencyMS,
			&item.Health.MediaTTFBMS, &item.Health.PlaybackSuccessCount, &item.Health.PlaybackFailureCount,
			&item.Health.ConsecutiveFailures, &hRange,
		); err != nil {
			return nil, err
		}
		item.Permission.CanPlayback = pPlay != 0
		item.Permission.CanDownload = pDown != 0
		item.Permission.Enabled = pEn != 0
		item.Upstream.Enabled = uEn != 0
		item.Upstream.PrimaryCatalog = uPrimary != 0
		item.Upstream.SearchEnabled = uSearch != 0
		item.Upstream.PlaybackEnabled = uPlay != 0
		item.Upstream.ForwardRealIP = uFwd != 0
		item.Upstream.AllowAutoSchedule = uAuto != 0
		item.Upstream.AllowFullSync = uFull != 0
		item.Upstream.AllowDirectRedirect = uAllowDir != 0
		item.Upstream.AllowTokenRedirect = uAllowTok != 0
		item.Upstream.DirectCDNDetected = uCDN != 0
		item.Upstream.DirectIPBound = uIPBound != 0
		item.Upstream.DirectRequiresAuthHeader = uReqAuth != 0
		item.Upstream.DirectRangeSupported = uRange != 0
		if uVer.Valid {
			t := uVer.Time
			item.Upstream.IPForwardVerifiedAt = &t
		}
		if uChkAt.Valid {
			t := uChkAt.Time
			item.Upstream.DirectLastCheckedAt = &t
		}
		if uExpAt.Valid {
			t := uExpAt.Time
			item.Upstream.DirectCheckExpiresAt = &t
		}
		item.Account.Enabled = aEn != 0
		if aOwner.Valid {
			v := aOwner.String
			item.Account.OwnerUserID = &v
		}
		if aLastAuth.Valid {
			t := aLastAuth.Time
			item.Account.LastAuthAt = &t
		}
		item.Credential.UpstreamAccountID = item.Account.ID
		item.Health.UpstreamID = item.Upstream.ID
		item.Health.RangeSupported = hRange != 0
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *Store) ListUserPermissions(ctx context.Context, userID string) ([]UserPermission, error) {
	query := `
		SELECT id, user_id, upstream_id, upstream_account_id, access_mode, allowed_libraries_json,
			can_playback, can_download, enabled, created_at, updated_at
		FROM user_permissions`
	args := []any{}
	if userID != "" {
		query += ` WHERE user_id = ?`
		args = append(args, userID)
	}
	query += ` ORDER BY created_at ASC`
	rows, err := s.reader.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]UserPermission, 0)
	for rows.Next() {
		var p UserPermission
		var play, down, en int
		if err := rows.Scan(&p.ID, &p.UserID, &p.UpstreamID, &p.UpstreamAccountID, &p.AccessMode, &p.AllowedLibrariesJSON,
			&play, &down, &en, &p.CreatedAt, &p.UpdatedAt); err != nil {
			return nil, err
		}
		p.CanPlayback = play != 0
		p.CanDownload = down != 0
		p.Enabled = en != 0
		out = append(out, p)
	}
	return out, rows.Err()
}
