package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

var ErrQuotaExceeded = errors.New("playback quota exceeded")

// ReservePlaybackSession atomically checks user, upstream, and upstream_account concurrency limits
// inside an IMMEDIATE SQLite transaction and inserts a reserved/active playback session.
// A live session for the same (user, device, virtual item) is stopped first so Emby clients that
// re-POST PlaybackInfo (SenPlayer) replace the prior reservation instead of burning quota.
func (s *Store) ReservePlaybackSession(ctx context.Context, sess *PlaybackSession) ([]string, error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().UTC()
	var replaced []string
	if sess.UserID != "" && sess.DeviceID != "" && sess.VirtualItemID != "" {
		rows, qErr := tx.QueryContext(ctx, `
			SELECT id FROM playback_sessions
			WHERE user_id = ? AND device_id = ? AND virtual_item_id = ?
			  AND state IN ('reserved', 'active', 'paused')`,
			sess.UserID, sess.DeviceID, sess.VirtualItemID)
		if qErr != nil {
			return nil, qErr
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return nil, err
			}
			replaced = append(replaced, id)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
		if len(replaced) > 0 {
			if _, err := tx.ExecContext(ctx, `
				UPDATE playback_sessions
				SET state = 'stopped', ended_at = COALESCE(ended_at, ?)
				WHERE user_id = ? AND device_id = ? AND virtual_item_id = ?
				  AND state IN ('reserved', 'active', 'paused')`,
				now, sess.UserID, sess.DeviceID, sess.VirtualItemID); err != nil {
				return nil, err
			}
		}
	}

	// Re-check all concurrency quotas atomically against active/reserved/paused sessions.
	var userLimit, userActive int
	if err := tx.QueryRowContext(ctx, `SELECT max_concurrent_sessions FROM users WHERE id = ?`, sess.UserID).Scan(&userLimit); err != nil {
		return nil, fmt.Errorf("lookup user quota: %w", err)
	}
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(1) FROM playback_sessions
		WHERE user_id = ? AND state IN ('reserved', 'active', 'paused')`, sess.UserID).Scan(&userActive); err != nil {
		return nil, err
	}
	if userLimit > 0 && userActive >= userLimit {
		return nil, fmt.Errorf("user concurrency limit reached (%d/%d): %w", userActive, userLimit, ErrQuotaExceeded)
	}

	var upLimit, upActive int
	if err := tx.QueryRowContext(ctx, `SELECT max_playback_sessions FROM upstreams WHERE id = ?`, sess.UpstreamID).Scan(&upLimit); err != nil {
		return nil, fmt.Errorf("lookup upstream quota: %w", err)
	}
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(1) FROM playback_sessions
		WHERE upstream_id = ? AND state IN ('reserved', 'active', 'paused')`, sess.UpstreamID).Scan(&upActive); err != nil {
		return nil, err
	}
	if upLimit > 0 && upActive >= upLimit {
		return nil, fmt.Errorf("upstream concurrency limit reached (%d/%d): %w", upActive, upLimit, ErrQuotaExceeded)
	}

	var accLimit, accActive int
	if err := tx.QueryRowContext(ctx, `SELECT max_playback_sessions FROM upstream_accounts WHERE id = ?`, sess.UpstreamAccountID).Scan(&accLimit); err != nil {
		return nil, fmt.Errorf("lookup account quota: %w", err)
	}
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(1) FROM playback_sessions
		WHERE upstream_account_id = ? AND state IN ('reserved', 'active', 'paused')`, sess.UpstreamAccountID).Scan(&accActive); err != nil {
		return nil, err
	}
	if accLimit > 0 && accActive >= accLimit {
		return nil, fmt.Errorf("upstream account concurrency limit reached (%d/%d): %w", accActive, accLimit, ErrQuotaExceeded)
	}

	if sess.ID == "" {
		sess.ID = NewID()
	}
	if sess.State == "" {
		sess.State = "reserved"
	}
	if sess.PlayMethod == "" {
		sess.PlayMethod = "DirectStream"
	}
	if sess.TransportMode == "" {
		sess.TransportMode = "proxy"
	}
	sess.StartedAt = now
	sess.LastHeartbeatAt = now

	_, err = tx.ExecContext(ctx, `
		INSERT INTO playback_sessions (
			id, user_id, device_id, virtual_item_id, virtual_media_source_id,
			upstream_id, upstream_account_id, upstream_item_id, upstream_media_source_id,
			upstream_play_session_id, stream_container, item_title, state, play_method,
			position_ticks, runtime_ticks, bitrate, client_real_ip, relay_inbound_ip,
			relay_outbound_ip, forwarded_client_ip, ip_forward_status, route_reason,
			transport_mode, transport_reason, fallback_reason,
			bytes_sent, started_at, last_heartbeat_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sess.ID, sess.UserID, sess.DeviceID, sess.VirtualItemID, sess.VirtualMediaSourceID,
		sess.UpstreamID, sess.UpstreamAccountID, sess.UpstreamItemID, sess.UpstreamMediaSourceID,
		sess.UpstreamPlaySessionID, sess.StreamContainer, sess.ItemTitle, sess.State, sess.PlayMethod,
		sess.PositionTicks, sess.RuntimeTicks, sess.Bitrate, sess.ClientRealIP, sess.RelayInboundIP,
		sess.RelayOutboundIP, sess.ForwardedClientIP, sess.IPForwardStatus, sess.RouteReason,
		sess.TransportMode, sess.TransportReason, sess.FallbackReason,
		sess.BytesSent, now, now,
	)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return replaced, nil
}

func scanSession(row interface{ Scan(dest ...any) error }) (*PlaybackSession, error) {
	var ps PlaybackSession
	var ended sql.NullTime
	err := row.Scan(
		&ps.ID, &ps.UserID, &ps.Username, &ps.DeviceID, &ps.DeviceName, &ps.ClientName,
		&ps.VirtualItemID, &ps.VirtualMediaSourceID, &ps.UpstreamID, &ps.UpstreamName,
		&ps.UpstreamAccountID, &ps.UpstreamItemID, &ps.UpstreamMediaSourceID, &ps.UpstreamPlaySessionID,
		&ps.StreamContainer, &ps.ItemTitle, &ps.State, &ps.PlayMethod, &ps.PositionTicks, &ps.RuntimeTicks,
		&ps.Bitrate, &ps.ClientRealIP, &ps.RelayInboundIP, &ps.RelayOutboundIP, &ps.ForwardedClientIP,
		&ps.IPForwardStatus, &ps.RouteReason, &ps.TransportMode, &ps.TransportReason, &ps.FallbackReason,
		&ps.BytesSent, &ps.StartedAt, &ps.LastHeartbeatAt, &ended,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if ended.Valid {
		t := ended.Time
		ps.EndedAt = &t
	}
	return &ps, nil
}

const sessionSelectSQL = `
	SELECT
		s.id, s.user_id, u.username, s.device_id, d.device_name, d.client_name,
		s.virtual_item_id, s.virtual_media_source_id, s.upstream_id, up.name,
		s.upstream_account_id, s.upstream_item_id, s.upstream_media_source_id, s.upstream_play_session_id,
		s.stream_container, s.item_title, s.state, s.play_method, s.position_ticks, s.runtime_ticks,
		s.bitrate, s.client_real_ip, s.relay_inbound_ip, s.relay_outbound_ip, s.forwarded_client_ip,
		s.ip_forward_status, s.route_reason, s.transport_mode, s.transport_reason, s.fallback_reason,
		s.bytes_sent, s.started_at, s.last_heartbeat_at, s.ended_at
	FROM playback_sessions s
	JOIN users u ON u.id = s.user_id
	JOIN devices d ON d.id = s.device_id
	JOIN upstreams up ON up.id = s.upstream_id`

func (s *Store) GetPlaybackSession(ctx context.Context, id string) (*PlaybackSession, error) {
	row := s.reader.QueryRowContext(ctx, sessionSelectSQL+` WHERE s.id = ?`, id)
	return scanSession(row)
}

func (s *Store) ListPlaybackSessions(ctx context.Context, activeOnly bool, userID string, limit int) ([]PlaybackSession, error) {
	query := sessionSelectSQL + ` WHERE 1=1`
	args := []any{}
	if activeOnly {
		query += ` AND s.state IN ('reserved', 'active', 'paused')`
	}
	if userID != "" {
		query += ` AND s.user_id = ?`
		args = append(args, userID)
	}
	query += ` ORDER BY s.last_heartbeat_at DESC`
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.reader.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]PlaybackSession, 0)
	for rows.Next() {
		ps, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *ps)
	}
	return out, rows.Err()
}

func (s *Store) UpdateSessionHeartbeat(ctx context.Context, sessionID, state string, positionTicks int64, addBytes int64) (bool, error) {
	if addBytes < 0 {
		addBytes = 0
	}
	now := time.Now().UTC()
	res, err := s.writer.ExecContext(ctx, `
		UPDATE playback_sessions
		SET state = CASE WHEN state IN ('reserved', 'active', 'paused') AND ? != '' THEN ? ELSE state END,
			position_ticks = CASE WHEN ? >= 0 THEN ? ELSE position_ticks END,
			bytes_sent = bytes_sent + ?,
			last_heartbeat_at = ?
		WHERE id = ? AND state IN ('reserved', 'active', 'paused')`,
		state, state, positionTicks, positionTicks, addBytes, now, sessionID,
	)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

func (s *Store) AddSessionBytes(ctx context.Context, sessionID string, addBytes int64) error {
	if sessionID == "" || addBytes <= 0 {
		return nil
	}
	_, err := s.writer.ExecContext(ctx, `
		UPDATE playback_sessions
		SET bytes_sent = bytes_sent + ?
		WHERE id = ?`,
		addBytes, sessionID,
	)
	return err
}

func (s *Store) EndPlaybackSession(ctx context.Context, sessionID, finalState string, positionTicks int64) (bool, error) {
	now := time.Now().UTC()
	res, err := s.writer.ExecContext(ctx, `
		UPDATE playback_sessions
		SET state = ?,
			position_ticks = CASE WHEN ? >= 0 THEN ? ELSE position_ticks END,
			ended_at = COALESCE(ended_at, ?),
			last_heartbeat_at = ?
		WHERE id = ? AND state IN ('reserved', 'active', 'paused')`,
		finalState, positionTicks, positionTicks, now, now, sessionID,
	)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if affected == 0 {
		// Check if session exists at all
		var exists int
		if qErr := s.reader.QueryRowContext(ctx, `SELECT COUNT(1) FROM playback_sessions WHERE id = ?`, sessionID).Scan(&exists); qErr != nil {
			return false, qErr
		}
		if exists == 0 {
			return false, ErrNotFound
		}
		return false, nil
	}
	return true, nil
}

func (s *Store) CleanupStaleSessionsOnBoot(ctx context.Context) (int64, error) {
	now := time.Now().UTC()
	res, err := s.writer.ExecContext(ctx, `
		UPDATE playback_sessions
		SET state = 'interrupted', ended_at = ?
		WHERE state IN ('reserved', 'active', 'paused')`, now)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *Store) ExpireIdleSessions(ctx context.Context, cutoff time.Time, excludeIDs []string) (int64, error) {
	return s.ExpireIdleSessionsWithReservedCutoff(ctx, cutoff, cutoff, excludeIDs)
}

// ExpireIdleSessionsWithReservedCutoff expires live playback sessions past activeCutoff,
// while expiring unstarted reserved sessions (state='reserved' AND bytes_sent=0) faster
// using reservedCutoff so failed stream opens do not wedge quota slots for minutes.
func (s *Store) ExpireIdleSessionsWithReservedCutoff(ctx context.Context, activeCutoff, reservedCutoff time.Time, excludeIDs []string) (int64, error) {
	now := time.Now().UTC()
	query := `
		UPDATE playback_sessions
		SET state = 'expired', ended_at = ?
		WHERE (
			(state IN ('reserved', 'active', 'paused') AND last_heartbeat_at < ?)
			OR (state = 'reserved' AND bytes_sent = 0 AND last_heartbeat_at < ?)
		)`
	args := make([]any, 0, 3+len(excludeIDs))
	args = append(args, now, activeCutoff, reservedCutoff)

	if len(excludeIDs) > 0 {
		seen := make(map[string]struct{}, len(excludeIDs))
		placeholders := make([]string, 0, len(excludeIDs))
		for _, id := range excludeIDs {
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			placeholders = append(placeholders, "?")
			args = append(args, id)
		}
		if len(placeholders) > 0 {
			query += ` AND id NOT IN (` + strings.Join(placeholders, ",") + `)`
		}
	}

	res, err := s.writer.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

type QuotaSnapshot struct {
	RegisteredDevices     int `json:"registered_devices"`
	OnlineDevices         int `json:"online_devices"`
	ActivePlaybackSession int `json:"active_playback_sessions"`
}

func (s *Store) GetQuotaCounts(ctx context.Context, onlineSince time.Time) (QuotaSnapshot, error) {
	var q QuotaSnapshot
	if err := s.reader.QueryRowContext(ctx, `SELECT COUNT(1) FROM devices`).Scan(&q.RegisteredDevices); err != nil {
		return q, err
	}
	if err := s.reader.QueryRowContext(ctx, `SELECT COUNT(1) FROM devices WHERE last_seen_at >= ?`, onlineSince).Scan(&q.OnlineDevices); err != nil {
		return q, err
	}
	if err := s.reader.QueryRowContext(ctx, `SELECT COUNT(1) FROM playback_sessions WHERE state IN ('reserved', 'active', 'paused')`).Scan(&q.ActivePlaybackSession); err != nil {
		return q, err
	}
	return q, nil
}
