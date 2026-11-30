package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("conflict")
)

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func (s *Store) CountAdmins(ctx context.Context) (int, error) {
	var n int
	err := s.reader.QueryRowContext(ctx, `SELECT COUNT(1) FROM users WHERE role = 'admin'`).Scan(&n)
	return n, err
}

func (s *Store) CreateInitialAdmin(ctx context.Context, u *User) error {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var adminCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM users WHERE role = 'admin'`).Scan(&adminCount); err != nil {
		return err
	}
	if adminCount > 0 {
		return ErrConflict
	}

	now := time.Now().UTC()
	if u.ID == "" {
		u.ID = NewID()
	}
	u.Role = "admin"
	u.Enabled = true
	if u.AuthMode == "" {
		u.AuthMode = "user_binding"
	}
	if u.DisplayName == "" {
		u.DisplayName = u.Username
	}
	if u.MaxConcurrentSessions <= 0 {
		u.MaxConcurrentSessions = 5
	}
	if u.MaxDevices <= 0 {
		u.MaxDevices = 10
	}
	u.CreatedAt = now
	u.UpdatedAt = now

	_, err = tx.ExecContext(ctx, `
		INSERT INTO users (
			id, username, display_name, password_hash, role, auth_mode, enabled, expires_at,
			max_concurrent_sessions, max_devices, bandwidth_limit_bps, traffic_limit_bytes, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		u.ID, u.Username, u.DisplayName, u.PasswordHash, u.Role, u.AuthMode, boolToInt(u.Enabled), u.ExpiresAt,
		u.MaxConcurrentSessions, u.MaxDevices, u.BandwidthLimitBPS, u.TrafficLimitBytes, now, now,
	)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) CreateUser(ctx context.Context, u *User) error {
	now := time.Now().UTC()
	if u.ID == "" {
		u.ID = NewID()
	}
	if u.DisplayName == "" {
		u.DisplayName = u.Username
	}
	if u.Role == "" {
		u.Role = "user"
	}
	if u.AuthMode == "" {
		u.AuthMode = "user_binding"
	}
	if u.MaxConcurrentSessions <= 0 {
		u.MaxConcurrentSessions = 2
	}
	if u.MaxDevices <= 0 {
		u.MaxDevices = 5
	}
	u.CreatedAt = now
	u.UpdatedAt = now
	_, err := s.writer.ExecContext(ctx, `
		INSERT INTO users (
			id, username, display_name, password_hash, role, auth_mode, enabled, expires_at,
			max_concurrent_sessions, max_devices, bandwidth_limit_bps, traffic_limit_bytes, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		u.ID, u.Username, u.DisplayName, u.PasswordHash, u.Role, u.AuthMode, boolToInt(u.Enabled), u.ExpiresAt,
		u.MaxConcurrentSessions, u.MaxDevices, u.BandwidthLimitBPS, u.TrafficLimitBytes, now, now,
	)
	return err
}

func (s *Store) UpdateUser(ctx context.Context, u *User) error {
	u.UpdatedAt = time.Now().UTC()
	res, err := s.writer.ExecContext(ctx, `
		UPDATE users SET
			display_name = ?, role = ?, auth_mode = ?, enabled = ?, expires_at = ?,
			max_concurrent_sessions = ?, max_devices = ?, bandwidth_limit_bps = ?, traffic_limit_bytes = ?, updated_at = ?
		WHERE id = ?`,
		u.DisplayName, u.Role, u.AuthMode, boolToInt(u.Enabled), u.ExpiresAt,
		u.MaxConcurrentSessions, u.MaxDevices, u.BandwidthLimitBPS, u.TrafficLimitBytes, u.UpdatedAt, u.ID,
	)
	if err != nil {
		return err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) UpdateUserPassword(ctx context.Context, userID, passwordHash string) error {
	res, err := s.writer.ExecContext(ctx, `UPDATE users SET password_hash = ?, updated_at = ? WHERE id = ?`,
		passwordHash, time.Now().UTC(), userID)
	if err != nil {
		return err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

func scanUser(row interface{ Scan(dest ...any) error }) (*User, error) {
	var u User
	var enabled int
	var expires sql.NullTime
	err := row.Scan(
		&u.ID, &u.Username, &u.DisplayName, &u.PasswordHash, &u.Role, &u.AuthMode, &enabled, &expires,
		&u.MaxConcurrentSessions, &u.MaxDevices, &u.BandwidthLimitBPS, &u.TrafficLimitBytes, &u.CreatedAt, &u.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	u.Enabled = enabled != 0
	if expires.Valid {
		t := expires.Time
		u.ExpiresAt = &t
	}
	return &u, nil
}

func (s *Store) GetUserByUsername(ctx context.Context, username string) (*User, error) {
	row := s.reader.QueryRowContext(ctx, `
		SELECT id, username, display_name, password_hash, role, auth_mode, enabled, expires_at,
			max_concurrent_sessions, max_devices, bandwidth_limit_bps, traffic_limit_bytes, created_at, updated_at
		FROM users WHERE username = ?`, username)
	return scanUser(row)
}

func (s *Store) GetUserByID(ctx context.Context, id string) (*User, error) {
	row := s.reader.QueryRowContext(ctx, `
		SELECT id, username, display_name, password_hash, role, auth_mode, enabled, expires_at,
			max_concurrent_sessions, max_devices, bandwidth_limit_bps, traffic_limit_bytes, created_at, updated_at
		FROM users WHERE id = ?`, id)
	return scanUser(row)
}

func (s *Store) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT id, username, display_name, password_hash, role, auth_mode, enabled, expires_at,
			max_concurrent_sessions, max_devices, bandwidth_limit_bps, traffic_limit_bytes, created_at, updated_at
		FROM users ORDER BY created_at ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]User, 0)
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *u)
	}
	return out, rows.Err()
}

func (s *Store) CreateUserToken(ctx context.Context, t *UserToken) error {
	if t.ID == "" {
		t.ID = NewID()
	}
	now := time.Now().UTC()
	t.CreatedAt = now
	_, err := s.writer.ExecContext(ctx, `
		INSERT INTO user_tokens (id, user_id, device_id, token_hash, token_type, label, oidc_session_key, last_used_at, expires_at, revoked_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.UserID, t.DeviceID, t.TokenHash, t.TokenType, t.Label, t.OIDCSessionKey, now, t.ExpiresAt, t.RevokedAt, now,
	)
	return err
}

func (s *Store) LookupActiveToken(ctx context.Context, tokenHash string) (*UserToken, *User, error) {
	row := s.reader.QueryRowContext(ctx, `
		SELECT
			t.id, t.user_id, t.device_id, t.token_hash, t.token_type, t.label, t.oidc_session_key, t.last_used_at, t.expires_at, t.revoked_at, t.created_at,
			u.id, u.username, u.display_name, u.password_hash, u.role, u.auth_mode, u.enabled, u.expires_at,
			u.max_concurrent_sessions, u.max_devices, u.bandwidth_limit_bps, u.traffic_limit_bytes, u.created_at, u.updated_at
		FROM user_tokens t
		JOIN users u ON u.id = t.user_id
		WHERE t.token_hash = ? AND t.revoked_at IS NULL`, tokenHash)

	var tok UserToken
	var devID sql.NullString
	var lastUsed, tokExp, tokRev sql.NullTime
	var u User
	var enabled int
	var userExp sql.NullTime
	err := row.Scan(
		&tok.ID, &tok.UserID, &devID, &tok.TokenHash, &tok.TokenType, &tok.Label, &tok.OIDCSessionKey, &lastUsed, &tokExp, &tokRev, &tok.CreatedAt,
		&u.ID, &u.Username, &u.DisplayName, &u.PasswordHash, &u.Role, &u.AuthMode, &enabled, &userExp,
		&u.MaxConcurrentSessions, &u.MaxDevices, &u.BandwidthLimitBPS, &u.TrafficLimitBytes, &u.CreatedAt, &u.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, ErrNotFound
		}
		return nil, nil, err
	}
	if devID.Valid {
		v := devID.String
		tok.DeviceID = &v
	}
	if lastUsed.Valid {
		t := lastUsed.Time
		tok.LastUsedAt = &t
	}
	if tokExp.Valid {
		t := tokExp.Time
		tok.ExpiresAt = &t
	}
	if tokRev.Valid {
		t := tokRev.Time
		tok.RevokedAt = &t
	}
	u.Enabled = enabled != 0
	if userExp.Valid {
		t := userExp.Time
		u.ExpiresAt = &t
	}
	return &tok, &u, nil
}

func (s *Store) TouchUserToken(ctx context.Context, tokenID string) error {
	_, err := s.writer.ExecContext(ctx, `UPDATE user_tokens SET last_used_at = ? WHERE id = ?`, time.Now().UTC(), tokenID)
	return err
}

func (s *Store) RevokeTokenByHash(ctx context.Context, tokenHash string) error {
	_, err := s.writer.ExecContext(ctx, `UPDATE user_tokens SET revoked_at = ? WHERE token_hash = ? AND revoked_at IS NULL`, time.Now().UTC(), tokenHash)
	return err
}

func (s *Store) RevokeUserTokens(ctx context.Context, userID string) (int64, error) {
	res, err := s.writer.ExecContext(ctx, `UPDATE user_tokens SET revoked_at = ? WHERE user_id = ? AND revoked_at IS NULL`, time.Now().UTC(), userID)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *Store) UpsertDevice(ctx context.Context, d *Device) (*Device, error) {
	now := time.Now().UTC()
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var existing Device
	var blocked int
	err = tx.QueryRowContext(ctx, `
		SELECT id, user_id, client_device_id, device_name, client_name, client_version, user_agent,
			capabilities_json, first_seen_at, last_seen_at, last_real_ip, last_inbound_ip, is_blocked, created_at, updated_at
		FROM devices WHERE user_id = ? AND client_device_id = ?`, d.UserID, d.ClientDeviceID).Scan(
		&existing.ID, &existing.UserID, &existing.ClientDeviceID, &existing.DeviceName, &existing.ClientName,
		&existing.ClientVersion, &existing.UserAgent, &existing.CapabilitiesJSON, &existing.FirstSeenAt,
		&existing.LastSeenAt, &existing.LastRealIP, &existing.LastInboundIP, &blocked, &existing.CreatedAt, &existing.UpdatedAt,
	)
	if err == nil {
		existing.IsBlocked = blocked != 0
		if d.DeviceName != "" {
			existing.DeviceName = d.DeviceName
		}
		if d.ClientName != "" {
			existing.ClientName = d.ClientName
		}
		if d.ClientVersion != "" {
			existing.ClientVersion = d.ClientVersion
		}
		if d.UserAgent != "" {
			existing.UserAgent = d.UserAgent
		}
		if d.LastRealIP != "" {
			existing.LastRealIP = d.LastRealIP
		}
		if d.LastInboundIP != "" {
			existing.LastInboundIP = d.LastInboundIP
		}
		existing.LastSeenAt = now
		existing.UpdatedAt = now
		_, err = tx.ExecContext(ctx, `
			UPDATE devices SET device_name = ?, client_name = ?, client_version = ?, user_agent = ?,
				last_seen_at = ?, last_real_ip = ?, last_inbound_ip = ?, updated_at = ?
			WHERE id = ?`,
			existing.DeviceName, existing.ClientName, existing.ClientVersion, existing.UserAgent,
			now, existing.LastRealIP, existing.LastInboundIP, now, existing.ID,
		)
		if err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return &existing, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	// Enforce user's max_devices limit on brand-new device registration.
	var maxDevices, currentDevices int
	if err := tx.QueryRowContext(ctx, `SELECT max_devices FROM users WHERE id = ?`, d.UserID).Scan(&maxDevices); err != nil {
		return nil, fmt.Errorf("lookup user device quota: %w", err)
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM devices WHERE user_id = ?`, d.UserID).Scan(&currentDevices); err != nil {
		return nil, err
	}
	if maxDevices > 0 && currentDevices >= maxDevices {
		return nil, fmt.Errorf("device limit exceeded (%d/%d): %w", currentDevices, maxDevices, ErrConflict)
	}

	if d.ID == "" {
		d.ID = NewID()
	}
	if d.CapabilitiesJSON == "" {
		d.CapabilitiesJSON = "{}"
	}
	d.FirstSeenAt = now
	d.LastSeenAt = now
	d.CreatedAt = now
	d.UpdatedAt = now

	_, err = tx.ExecContext(ctx, `
		INSERT INTO devices (
			id, user_id, client_device_id, device_name, client_name, client_version, user_agent,
			capabilities_json, first_seen_at, last_seen_at, last_real_ip, last_inbound_ip, is_blocked, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?)`,
		d.ID, d.UserID, d.ClientDeviceID, d.DeviceName, d.ClientName, d.ClientVersion, d.UserAgent,
		d.CapabilitiesJSON, now, now, d.LastRealIP, d.LastInboundIP, now, now,
	)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return d, nil
}

func (s *Store) UpdateDeviceCapabilities(ctx context.Context, deviceID, capabilitiesJSON string) error {
	_, err := s.writer.ExecContext(ctx, `UPDATE devices SET capabilities_json = ?, last_seen_at = ?, updated_at = ? WHERE id = ?`,
		capabilitiesJSON, time.Now().UTC(), time.Now().UTC(), deviceID)
	return err
}

func (s *Store) GetDeviceByID(ctx context.Context, id string) (*Device, error) {
	var d Device
	var blocked int
	err := s.reader.QueryRowContext(ctx, `
		SELECT d.id, d.user_id, u.username, d.client_device_id, d.device_name, d.client_name, d.client_version,
			d.user_agent, d.capabilities_json, d.first_seen_at, d.last_seen_at, d.last_real_ip, d.last_inbound_ip,
			d.is_blocked, d.created_at, d.updated_at
		FROM devices d
		JOIN users u ON u.id = d.user_id
		WHERE d.id = ?`, id).Scan(
		&d.ID, &d.UserID, &d.Username, &d.ClientDeviceID, &d.DeviceName, &d.ClientName, &d.ClientVersion,
		&d.UserAgent, &d.CapabilitiesJSON, &d.FirstSeenAt, &d.LastSeenAt, &d.LastRealIP, &d.LastInboundIP,
		&blocked, &d.CreatedAt, &d.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	d.IsBlocked = blocked != 0
	return &d, nil
}

func (s *Store) ListDevices(ctx context.Context, userID string) ([]Device, error) {
	query := `
		SELECT d.id, d.user_id, u.username, d.client_device_id, d.device_name, d.client_name, d.client_version,
			d.user_agent, d.capabilities_json, d.first_seen_at, d.last_seen_at, d.last_real_ip, d.last_inbound_ip,
			d.is_blocked, d.created_at, d.updated_at
		FROM devices d
		JOIN users u ON u.id = d.user_id`
	args := []any{}
	if userID != "" {
		query += ` WHERE d.user_id = ?`
		args = append(args, userID)
	}
	query += ` ORDER BY d.last_seen_at DESC`

	rows, err := s.reader.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Device, 0)
	for rows.Next() {
		var d Device
		var blocked int
		if err := rows.Scan(
			&d.ID, &d.UserID, &d.Username, &d.ClientDeviceID, &d.DeviceName, &d.ClientName, &d.ClientVersion,
			&d.UserAgent, &d.CapabilitiesJSON, &d.FirstSeenAt, &d.LastSeenAt, &d.LastRealIP, &d.LastInboundIP,
			&blocked, &d.CreatedAt, &d.UpdatedAt,
		); err != nil {
			return nil, err
		}
		d.IsBlocked = blocked != 0
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) SetDeviceBlocked(ctx context.Context, deviceID string, blocked bool) error {
	res, err := s.writer.ExecContext(ctx, `UPDATE devices SET is_blocked = ?, updated_at = ? WHERE id = ?`,
		boolToInt(blocked), time.Now().UTC(), deviceID)
	if err != nil {
		return err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) UpsertDeviceAuthorization(ctx context.Context, da *DeviceAuthorization) (*DeviceAuthorization, error) {
	now := time.Now().UTC()
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var existing DeviceAuthorization
	var lastVerified sql.NullTime
	err = tx.QueryRowContext(ctx, `
		SELECT id, device_id, upstream_id, upstream_account_id, upstream_device_id,
			upstream_client_name, upstream_device_name, upstream_client_version,
			encrypted_access_token, status, last_verified_at, last_error, created_at, updated_at
		FROM device_authorizations
		WHERE device_id = ? AND upstream_account_id = ?`, da.DeviceID, da.UpstreamAccountID).Scan(
		&existing.ID, &existing.DeviceID, &existing.UpstreamID, &existing.UpstreamAccountID, &existing.UpstreamDeviceID,
		&existing.UpstreamClientName, &existing.UpstreamDeviceName, &existing.UpstreamClientVersion,
		&existing.EncryptedAccessToken, &existing.Status, &lastVerified, &existing.LastError, &existing.CreatedAt, &existing.UpdatedAt,
	)
	if err == nil {
		if lastVerified.Valid {
			t := lastVerified.Time
			existing.LastVerifiedAt = &t
		}
		if da.Status != "" {
			existing.Status = da.Status
		}
		if da.LastVerifiedAt != nil {
			existing.LastVerifiedAt = da.LastVerifiedAt
		}
		if existing.Status == "revoked" || existing.Status == "unauthorized" {
			existing.EncryptedAccessToken = ""
		} else if da.EncryptedAccessToken != "" {
			existing.EncryptedAccessToken = da.EncryptedAccessToken
		}
		existing.LastError = da.LastError
		existing.UpdatedAt = now
		_, err = tx.ExecContext(ctx, `
			UPDATE device_authorizations
			SET encrypted_access_token = ?, status = ?, last_verified_at = ?, last_error = ?, updated_at = ?
			WHERE id = ?`, existing.EncryptedAccessToken, existing.Status, existing.LastVerifiedAt, existing.LastError, now, existing.ID)
		if err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return &existing, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	if da.ID == "" {
		da.ID = NewID()
	}
	if da.Status == "" {
		da.Status = "pending"
	}
	da.CreatedAt = now
	da.UpdatedAt = now
	_, err = tx.ExecContext(ctx, `
		INSERT INTO device_authorizations (
			id, device_id, upstream_id, upstream_account_id, upstream_device_id,
			upstream_client_name, upstream_device_name, upstream_client_version,
			encrypted_access_token, status, last_verified_at, last_error, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		da.ID, da.DeviceID, da.UpstreamID, da.UpstreamAccountID, da.UpstreamDeviceID,
		da.UpstreamClientName, da.UpstreamDeviceName, da.UpstreamClientVersion,
		da.EncryptedAccessToken, da.Status, da.LastVerifiedAt, da.LastError, now, now,
	)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return da, nil
}

func (s *Store) UpdateDeviceAuthorizationToken(ctx context.Context, deviceAuthID, encryptedToken string) error {
	_, err := s.writer.ExecContext(ctx, `
		UPDATE device_authorizations SET encrypted_access_token = ?, updated_at = ? WHERE id = ?`,
		encryptedToken, time.Now().UTC(), deviceAuthID,
	)
	return err
}

// UpdateDeviceAuthorizationTokenIfCredMatches atomically persists encryptedToken onto deviceAuthID
// only if upstream_credentials.encrypted_password still matches expectedEncPassword (preventing
// stale in-flight logins from repopulating a rotated credential).
func (s *Store) UpdateDeviceAuthorizationTokenIfCredMatches(
	ctx context.Context,
	deviceAuthID, upstreamAccountID, expectedEncPassword, encryptedToken string,
) (bool, error) {
	now := time.Now().UTC()
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	var curEncPw string
	err = tx.QueryRowContext(ctx, `
		SELECT COALESCE(encrypted_password, '') FROM upstream_credentials WHERE upstream_account_id = ?`,
		upstreamAccountID).Scan(&curEncPw)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if curEncPw != expectedEncPassword {
		return false, nil
	}

	_, err = tx.ExecContext(ctx, `
		UPDATE device_authorizations SET encrypted_access_token = ?, updated_at = ? WHERE id = ?`,
		encryptedToken, now, deviceAuthID,
	)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// CompareAndClearDeviceAuthorizationToken atomically clears deviceAuthID's stored encrypted token
// ONLY if it still equals expectedEncToken. If a concurrent refresh already replaced the token,
// cleared is false and currentEncToken contains the newly published encrypted token.
func (s *Store) CompareAndClearDeviceAuthorizationToken(
	ctx context.Context,
	deviceAuthID, expectedEncToken string,
) (cleared bool, currentEncToken string, err error) {
	now := time.Now().UTC()
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return false, "", err
	}
	defer func() { _ = tx.Rollback() }()

	err = tx.QueryRowContext(ctx, `
		SELECT encrypted_access_token FROM device_authorizations WHERE id = ?`,
		deviceAuthID).Scan(&currentEncToken)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, "", nil
		}
		return false, "", err
	}
	if currentEncToken != "" && currentEncToken != expectedEncToken {
		return false, currentEncToken, nil
	}
	if currentEncToken == "" {
		return true, "", nil
	}

	_, err = tx.ExecContext(ctx, `
		UPDATE device_authorizations SET encrypted_access_token = '', updated_at = ? WHERE id = ?`,
		now, deviceAuthID,
	)
	if err != nil {
		return false, "", err
	}
	if err := tx.Commit(); err != nil {
		return false, "", err
	}
	return true, "", nil
}

func (s *Store) ClearDeviceAuthorizationTokensForAccount(ctx context.Context, upstreamAccountID string) error {
	_, err := s.writer.ExecContext(ctx, `
		UPDATE device_authorizations SET encrypted_access_token = '', updated_at = ? WHERE upstream_account_id = ?`,
		time.Now().UTC(), upstreamAccountID,
	)
	return err
}

func (s *Store) ListDeviceAuthorizations(ctx context.Context, deviceID string) ([]DeviceAuthorization, error) {
	query := `
		SELECT id, device_id, upstream_id, upstream_account_id, upstream_device_id,
			upstream_client_name, upstream_device_name, upstream_client_version,
			encrypted_access_token, status, last_verified_at, last_error, created_at, updated_at
		FROM device_authorizations`
	args := []any{}
	if deviceID != "" {
		query += ` WHERE device_id = ?`
		args = append(args, deviceID)
	}
	query += ` ORDER BY updated_at DESC`

	rows, err := s.reader.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]DeviceAuthorization, 0)
	for rows.Next() {
		var da DeviceAuthorization
		var lastVerified sql.NullTime
		if err := rows.Scan(
			&da.ID, &da.DeviceID, &da.UpstreamID, &da.UpstreamAccountID, &da.UpstreamDeviceID,
			&da.UpstreamClientName, &da.UpstreamDeviceName, &da.UpstreamClientVersion,
			&da.EncryptedAccessToken, &da.Status, &lastVerified, &da.LastError, &da.CreatedAt, &da.UpdatedAt,
		); err != nil {
			return nil, err
		}
		if lastVerified.Valid {
			t := lastVerified.Time
			da.LastVerifiedAt = &t
		}
		out = append(out, da)
	}
	return out, rows.Err()
}
