package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

func (s *Store) GetSetting(ctx context.Context, key string) (string, error) {
	var val string
	err := s.reader.QueryRowContext(ctx, `SELECT value_json FROM system_settings WHERE key = ?`, key).Scan(&val)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrNotFound
		}
		return "", err
	}
	return val, nil
}

func (s *Store) SetSetting(ctx context.Context, key, valueJSON string) error {
	now := time.Now().UTC()
	_, err := s.writer.ExecContext(ctx, `
		INSERT INTO system_settings (key, value_json, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at`,
		key, valueJSON, now)
	return err
}

// SetSettingsBatch persists multiple system_settings keys atomically in a single transaction.
func (s *Store) SetSettingsBatch(ctx context.Context, pairs map[string]string) error {
	if len(pairs) == 0 {
		return nil
	}
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().UTC()
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO system_settings (key, value_json, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for key, valueJSON := range pairs {
		if _, err := stmt.ExecContext(ctx, key, valueJSON, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) InsertAuditLog(ctx context.Context, l *AuditLog) error {
	if l.ID == "" {
		l.ID = NewID()
	}
	if l.Level == "" {
		l.Level = "info"
	}
	if l.DetailsJSON == "" {
		l.DetailsJSON = "{}"
	}
	now := time.Now().UTC()
	l.CreatedAt = now
	_, err := s.writer.ExecContext(ctx, `
		INSERT INTO audit_logs (id, category, level, actor_user_id, upstream_id, client_ip_masked, action, message, details_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		l.ID, l.Category, l.Level, l.ActorUserID, l.UpstreamID, l.ClientIPMasked, l.Action, l.Message, l.DetailsJSON, now,
	)
	return err
}

func (s *Store) ListAuditLogs(ctx context.Context, category string, limit int) ([]AuditLog, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	query := `
		SELECT id, category, level, actor_user_id, upstream_id, client_ip_masked, action, message, details_json, created_at
		FROM audit_logs`
	args := []any{}
	if category != "" {
		query += ` WHERE category = ?`
		args = append(args, category)
	}
	query += ` ORDER BY created_at DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.reader.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AuditLog, 0)
	for rows.Next() {
		var l AuditLog
		if err := rows.Scan(
			&l.ID, &l.Category, &l.Level, &l.ActorUserID, &l.UpstreamID,
			&l.ClientIPMasked, &l.Action, &l.Message, &l.DetailsJSON, &l.CreatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func (s *Store) UpsertTrafficBatch(ctx context.Context, records []TrafficRecord) error {
	if len(records) == 0 {
		return nil
	}
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO traffic_records (id, bucket_start, user_id, upstream_id, upstream_account_id, bytes_in, bytes_out, requests_count, peak_bps, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(bucket_start, user_id, upstream_id, upstream_account_id) DO UPDATE SET
			bytes_in = traffic_records.bytes_in + excluded.bytes_in,
			bytes_out = traffic_records.bytes_out + excluded.bytes_out,
			requests_count = traffic_records.requests_count + excluded.requests_count,
			peak_bps = MAX(traffic_records.peak_bps, excluded.peak_bps)`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	now := time.Now().UTC()
	for _, r := range records {
		id := r.ID
		if id == "" {
			id = NewID()
		}
		if _, err := stmt.ExecContext(ctx, id, r.BucketStart.UTC(), r.UserID, r.UpstreamID, r.UpstreamAccountID,
			r.BytesIn, r.BytesOut, r.RequestsCount, r.PeakBPS, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type TrafficTotals struct {
	TodayBytesIn  int64 `json:"today_bytes_in"`
	TodayBytesOut int64 `json:"today_bytes_out"`
	MonthBytesIn  int64 `json:"month_bytes_in"`
	MonthBytesOut int64 `json:"month_bytes_out"`
}

func (s *Store) GetTrafficTotals(ctx context.Context, now time.Time) (TrafficTotals, error) {
	var t TrafficTotals
	dayStart := time.Date(now.UTC().Year(), now.UTC().Month(), now.UTC().Day(), 0, 0, 0, 0, time.UTC)
	monthStart := time.Date(now.UTC().Year(), now.UTC().Month(), 1, 0, 0, 0, 0, time.UTC)

	if err := s.reader.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(bytes_in), 0), COALESCE(SUM(bytes_out), 0)
		FROM traffic_records WHERE bucket_start >= ?`, dayStart).Scan(&t.TodayBytesIn, &t.TodayBytesOut); err != nil {
		return t, err
	}
	if err := s.reader.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(bytes_in), 0), COALESCE(SUM(bytes_out), 0)
		FROM traffic_records WHERE bucket_start >= ?`, monthStart).Scan(&t.MonthBytesIn, &t.MonthBytesOut); err != nil {
		return t, err
	}
	return t, nil
}
