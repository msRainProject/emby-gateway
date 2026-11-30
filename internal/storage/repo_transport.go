package storage

import (
	"context"
	"database/sql"
	"strings"
	"time"
)

// SaveUpstreamTransportCheck persists a sanitized transport diagnostic record and updates
// the upstream's cached direct-redirect capability columns transactionally.
func (s *Store) SaveUpstreamTransportCheck(ctx context.Context, chk *UpstreamTransportCheck) error {
	now := time.Now().UTC()
	if chk.ID == "" {
		chk.ID = NewID()
	}
	if chk.CheckedAt.IsZero() {
		chk.CheckedAt = now
	}
	if chk.Status == "" {
		chk.Status = "unknown"
	}
	if chk.RecommendedMode == "" {
		chk.RecommendedMode = "proxy"
	}
	if chk.DetailsJSON == "" {
		chk.DetailsJSON = "{}"
	}

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(ctx, `
		INSERT INTO upstream_transport_checks (
			id, upstream_id, status, tested_item_id, tested_item_title,
			initial_status_code, redirect_hops, has_cdn_redirect, safe_redirect_url,
			requires_auth_header, contains_long_term_cred, ip_bound_suspected,
			range_supported, range_status_code, recommended_mode,
			failure_reason, fallback_reason, details_json, checked_at, expires_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		chk.ID, chk.UpstreamID, chk.Status, chk.TestedItemID, chk.TestedItemTitle,
		chk.InitialStatusCode, chk.RedirectHops, boolToInt(chk.HasCDNRedirect), boolToInt(chk.SafeRedirectURL),
		boolToInt(chk.RequiresAuthHeader), boolToInt(chk.ContainsLongTermCred), boolToInt(chk.IPBoundSuspected),
		boolToInt(chk.RangeSupported), chk.RangeStatusCode, chk.RecommendedMode,
		chk.FailureReason, chk.FallbackReason, chk.DetailsJSON, chk.CheckedAt, chk.ExpiresAt,
	)
	if err != nil {
		return err
	}

	lastResult := chk.Status
	if chk.RecommendedMode != "" {
		lastResult = chk.Status + " (recommended: " + chk.RecommendedMode + ")"
	}

	var lastSuccess, prevStatus string
	_ = tx.QueryRowContext(ctx, `
		SELECT COALESCE(last_success_transport_mode, ''), COALESCE(direct_redirect_status, '')
		FROM upstreams WHERE id = ?`, chk.UpstreamID).Scan(&lastSuccess, &prevStatus)
	status := chk.Status
	keepLastSuccess := (status == "unknown" || status == "failed") &&
		(lastSuccess == "cdn_redirect" || lastSuccess == "direct")
	if keepLastSuccess && (prevStatus == "supported" || prevStatus == "conditional") {
		status = prevStatus
	} else if keepLastSuccess {
		status = "conditional"
	}

	_, err = tx.ExecContext(ctx, `
		UPDATE upstreams SET
			direct_redirect_status = ?,
			direct_cdn_detected = CASE WHEN ? != 0 THEN 1 ELSE direct_cdn_detected END,
			direct_ip_bound = ?,
			direct_requires_auth_header = ?,
			direct_range_supported = CASE WHEN ? != 0 THEN 1 ELSE direct_range_supported END,
			direct_last_checked_at = ?,
			direct_check_expires_at = ?,
			direct_last_result = ?,
			direct_fail_reason = ?,
			proxy_fallback_reason = CASE WHEN ? = 0 THEN proxy_fallback_reason ELSE ? END,
			updated_at = ?
		WHERE id = ?`,
		status,
		boolToInt(chk.HasCDNRedirect),
		boolToInt(chk.IPBoundSuspected),
		boolToInt(chk.RequiresAuthHeader),
		boolToInt(chk.RangeSupported),
		chk.CheckedAt,
		chk.ExpiresAt,
		lastResult,
		chk.FailureReason,
		boolToInt(!keepLastSuccess), chk.FallbackReason,
		now,
		chk.UpstreamID,
	)
	if err != nil {
		return err
	}

	// Keep the most recent 20 check records per upstream to prevent unbounded table growth.
	_, _ = tx.ExecContext(ctx, `
		DELETE FROM upstream_transport_checks
		WHERE upstream_id = ? AND id NOT IN (
			SELECT id FROM upstream_transport_checks
			WHERE upstream_id = ?
			ORDER BY checked_at DESC
			LIMIT 20
		)`, chk.UpstreamID, chk.UpstreamID)

	return tx.Commit()
}

// ListUpstreamTransportChecks returns recent sanitized transport check records for an upstream.
func (s *Store) ListUpstreamTransportChecks(ctx context.Context, upstreamID string, limit int) ([]UpstreamTransportCheck, error) {
	if limit <= 0 {
		limit = 10
	}
	if limit > 50 {
		limit = 50
	}
	rows, err := s.reader.QueryContext(ctx, `
		SELECT
			id, upstream_id, status, tested_item_id, tested_item_title,
			initial_status_code, redirect_hops, has_cdn_redirect, safe_redirect_url,
			requires_auth_header, contains_long_term_cred, ip_bound_suspected,
			range_supported, range_status_code, recommended_mode,
			failure_reason, fallback_reason, details_json, checked_at, expires_at
		FROM upstream_transport_checks
		WHERE upstream_id = ?
		ORDER BY checked_at DESC
		LIMIT ?`, upstreamID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]UpstreamTransportCheck, 0)
	for rows.Next() {
		var c UpstreamTransportCheck
		var cdn, safe, reqAuth, cred, ipb, rng int
		var exp sql.NullTime
		if err := rows.Scan(
			&c.ID, &c.UpstreamID, &c.Status, &c.TestedItemID, &c.TestedItemTitle,
			&c.InitialStatusCode, &c.RedirectHops, &cdn, &safe,
			&reqAuth, &cred, &ipb,
			&rng, &c.RangeStatusCode, &c.RecommendedMode,
			&c.FailureReason, &c.FallbackReason, &c.DetailsJSON, &c.CheckedAt, &exp,
		); err != nil {
			return nil, err
		}
		c.HasCDNRedirect = cdn != 0
		c.SafeRedirectURL = safe != 0
		c.RequiresAuthHeader = reqAuth != 0
		c.ContainsLongTermCred = cred != 0
		c.IPBoundSuspected = ipb != 0
		c.RangeSupported = rng != 0
		if exp.Valid {
			t := exp.Time
			c.ExpiresAt = &t
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// UpdateUpstreamLastSuccessTransport records the most recent successful playback transport mode
// (direct | cdn_redirect | proxy) and optional fallback reason on an upstream.
func (s *Store) UpdateUpstreamLastSuccessTransport(ctx context.Context, upstreamID, mode, fallbackReason string) error {
	if upstreamID == "" || mode == "" {
		return nil
	}
	now := time.Now().UTC()
	_, err := s.writer.ExecContext(ctx, `
		UPDATE upstreams
		SET last_success_transport_mode = ?,
			proxy_fallback_reason = CASE WHEN ? != '' THEN ? ELSE proxy_fallback_reason END,
			updated_at = ?
		WHERE id = ?`,
		mode, fallbackReason, fallbackReason, now, upstreamID,
	)
	return err
}

// LatestUpstreamPlaybackItem returns the most recently used upstream item id/title for probes.
func (s *Store) LatestUpstreamPlaybackItem(ctx context.Context, upstreamID string) (itemID, title string) {
	if s == nil || strings.TrimSpace(upstreamID) == "" {
		return "", ""
	}
	_ = s.reader.QueryRowContext(ctx, `
		SELECT upstream_item_id, COALESCE(item_title, '')
		FROM playback_sessions
		WHERE upstream_id = ? AND TRIM(upstream_item_id) != ''
		ORDER BY last_heartbeat_at DESC
		LIMIT 1`, strings.TrimSpace(upstreamID)).Scan(&itemID, &title)
	return strings.TrimSpace(itemID), strings.TrimSpace(title)
}

// UpdateSessionTransport updates a playback session's observed transport mode, transport reason,
// fallback reason, optional outbound IP, and transitions reserved -> active while refreshing heartbeat.
func (s *Store) UpdateSessionTransport(ctx context.Context, sessionID, mode, transportReason, fallbackReason, relayOutboundIP string) error {
	if sessionID == "" {
		return nil
	}
	now := time.Now().UTC()
	res, err := s.writer.ExecContext(ctx, `
		UPDATE playback_sessions
		SET transport_mode = CASE WHEN ? != '' THEN ? ELSE transport_mode END,
			transport_reason = CASE WHEN ? != '' THEN ? ELSE transport_reason END,
			fallback_reason = ?,
			relay_outbound_ip = CASE WHEN ? != '' THEN ? ELSE relay_outbound_ip END,
			state = CASE WHEN state = 'reserved' THEN 'active' ELSE state END,
			last_heartbeat_at = ?
		WHERE id = ? AND state IN ('reserved', 'active', 'paused')`,
		mode, mode,
		transportReason, transportReason,
		fallbackReason,
		relayOutboundIP, relayOutboundIP,
		now, sessionID,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}
