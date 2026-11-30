package storage

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

var (
	ErrOIDCIdentityConflict = errors.New("oidc identity already linked to another user")
	ErrOIDCUserAlreadyBound = errors.New("user already linked to an oidc identity")
)

func scanOIDCIdentity(row interface{ Scan(dest ...any) error }) (*UserOIDCIdentity, error) {
	var rec UserOIDCIdentity
	var lastUsed sql.NullTime
	err := row.Scan(
		&rec.ID,
		&rec.UserID,
		&rec.Issuer,
		&rec.Subject,
		&rec.IssuerSubjectHash,
		&rec.DisplayName,
		&rec.PreferredUsername,
		&rec.DisplayEmail,
		&lastUsed,
		&rec.CreatedAt,
		&rec.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if lastUsed.Valid {
		t := lastUsed.Time
		rec.LastUsedAt = &t
	}
	return &rec, nil
}

// BindOIDCIdentity creates a strict 1:1 explicit binding between a Relay local user
// and a verified external OIDC (issuer, subject) pair.
func (s *Store) BindOIDCIdentity(ctx context.Context, rec *UserOIDCIdentity) error {
	now := time.Now().UTC()
	if rec.ID == "" {
		rec.ID = NewID()
	}
	rec.CreatedAt = now
	rec.UpdatedAt = now

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var existingID string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM user_oidc_identities WHERE user_id = ?`, rec.UserID).Scan(&existingID); err == nil {
		return ErrOIDCUserAlreadyBound
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	var existingUserID string
	if err := tx.QueryRowContext(ctx, `SELECT user_id FROM user_oidc_identities WHERE issuer_subject_hash = ?`, rec.IssuerSubjectHash).Scan(&existingUserID); err == nil {
		return ErrOIDCIdentityConflict
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO user_oidc_identities (
			id, user_id, issuer, subject, issuer_subject_hash,
			display_name, preferred_username, display_email,
			last_used_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.ID,
		rec.UserID,
		rec.Issuer,
		rec.Subject,
		rec.IssuerSubjectHash,
		rec.DisplayName,
		rec.PreferredUsername,
		rec.DisplayEmail,
		rec.LastUsedAt,
		now,
		now,
	)
	if err != nil {
		if isSQLiteUniqueErr(err) {
			if strings.Contains(err.Error(), "user_id") {
				return ErrOIDCUserAlreadyBound
			}
			return ErrOIDCIdentityConflict
		}
		return err
	}
	return tx.Commit()
}

func (s *Store) GetOIDCIdentityByUserID(ctx context.Context, userID string) (*UserOIDCIdentity, error) {
	row := s.reader.QueryRowContext(ctx, `
		SELECT id, user_id, issuer, subject, issuer_subject_hash,
			display_name, preferred_username, display_email,
			last_used_at, created_at, updated_at
		FROM user_oidc_identities
		WHERE user_id = ?`, userID)
	return scanOIDCIdentity(row)
}

func (s *Store) FindOIDCIdentityBySubjectHash(ctx context.Context, issuerSubjectHash string) (*UserOIDCIdentity, error) {
	row := s.reader.QueryRowContext(ctx, `
		SELECT id, user_id, issuer, subject, issuer_subject_hash,
			display_name, preferred_username, display_email,
			last_used_at, created_at, updated_at
		FROM user_oidc_identities
		WHERE issuer_subject_hash = ?`, issuerSubjectHash)
	return scanOIDCIdentity(row)
}

func (s *Store) ListAllOIDCIdentities(ctx context.Context) ([]UserOIDCIdentity, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT id, user_id, issuer, subject, issuer_subject_hash,
			display_name, preferred_username, display_email,
			last_used_at, created_at, updated_at
		FROM user_oidc_identities
		ORDER BY created_at ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]UserOIDCIdentity, 0)
	for rows.Next() {
		rec, err := scanOIDCIdentity(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *rec)
	}
	return out, rows.Err()
}

// TouchOIDCIdentityLastUsed refreshes display profile metadata (display-only, never used for matching/roles)
// and records the last successful OIDC login timestamp.
func (s *Store) TouchOIDCIdentityLastUsed(ctx context.Context, identityID, displayName, preferredUsername, displayEmail string, at time.Time) error {
	now := at.UTC()
	_, err := s.writer.ExecContext(ctx, `
		UPDATE user_oidc_identities
		SET last_used_at = ?,
			display_name = CASE WHEN ? != '' THEN ? ELSE display_name END,
			preferred_username = CASE WHEN ? != '' THEN ? ELSE preferred_username END,
			display_email = CASE WHEN ? != '' THEN ? ELSE display_email END,
			updated_at = ?
		WHERE id = ?`,
		now,
		displayName, displayName,
		preferredUsername, preferredUsername,
		displayEmail, displayEmail,
		now,
		identityID,
	)
	return err
}

func (s *Store) DeleteOIDCIdentityForUser(ctx context.Context, userID, identityID string) (*UserOIDCIdentity, error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	query := `
		SELECT id, user_id, issuer, subject, issuer_subject_hash,
			display_name, preferred_username, display_email,
			last_used_at, created_at, updated_at
		FROM user_oidc_identities
		WHERE user_id = ?`
	args := []any{userID}
	if strings.TrimSpace(identityID) != "" {
		query += ` AND id = ?`
		args = append(args, identityID)
	}
	rec, err := scanOIDCIdentity(tx.QueryRowContext(ctx, query, args...))
	if err != nil {
		return nil, err
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM user_oidc_identities WHERE id = ?`, rec.ID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return rec, nil
}

// SaveOIDCTransaction persists a short-lived OIDC authorization/bind transaction and prunes expired rows.
func (s *Store) SaveOIDCTransaction(ctx context.Context, txRec OIDCAuthTransaction) error {
	now := time.Now().UTC()
	if txRec.CreatedAt.IsZero() {
		txRec.CreatedAt = now
	}
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	_, _ = tx.ExecContext(ctx, `DELETE FROM oidc_auth_transactions WHERE expires_at <= ?`, now)
	_, err = tx.ExecContext(ctx, `
		INSERT INTO oidc_auth_transactions (
			state_hash, purpose, browser_binding_hash, client_challenge, nonce_hash,
			pkce_verifier_enc, user_id, redirect_uri, return_to, expires_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		txRec.StateHash,
		txRec.Purpose,
		txRec.BrowserBindingHash,
		txRec.ClientChallenge,
		txRec.NonceHash,
		txRec.PKCEVerifierEnc,
		txRec.UserID,
		txRec.RedirectURI,
		txRec.ReturnTo,
		txRec.ExpiresAt.UTC(),
		txRec.CreatedAt.UTC(),
	)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// TakeOIDCTransaction atomically fetches and deletes an OIDC transaction by state_hash.
// Returns ErrNotFound if absent; caller must verify ExpiresAt against current time.
func (s *Store) TakeOIDCTransaction(ctx context.Context, stateHash string) (*OIDCAuthTransaction, error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var rec OIDCAuthTransaction
	err = tx.QueryRowContext(ctx, `
		SELECT state_hash, purpose, browser_binding_hash, client_challenge, nonce_hash,
			pkce_verifier_enc, user_id, redirect_uri, return_to, expires_at, created_at
		FROM oidc_auth_transactions
		WHERE state_hash = ?`, stateHash).Scan(
		&rec.StateHash,
		&rec.Purpose,
		&rec.BrowserBindingHash,
		&rec.ClientChallenge,
		&rec.NonceHash,
		&rec.PKCEVerifierEnc,
		&rec.UserID,
		&rec.RedirectURI,
		&rec.ReturnTo,
		&rec.ExpiresAt,
		&rec.CreatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM oidc_auth_transactions WHERE state_hash = ?`, stateHash); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &rec, nil
}

// SaveOIDCExchangeCode persists a one-time short-lived SPA exchange code and prunes expired codes.
func (s *Store) SaveOIDCExchangeCode(ctx context.Context, rec OIDCExchangeCode) error {
	now := time.Now().UTC()
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = now
	}
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	_, _ = tx.ExecContext(ctx, `DELETE FROM oidc_exchange_codes WHERE expires_at <= ?`, now)
	_, err = tx.ExecContext(ctx, `
		INSERT INTO oidc_exchange_codes (
			code_hash, purpose, browser_binding_hash, client_challenge,
			user_id, issuer, subject, display_name, preferred_username, display_email,
			oidc_session_key, return_to, expires_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.CodeHash,
		rec.Purpose,
		rec.BrowserBindingHash,
		rec.ClientChallenge,
		rec.UserID,
		rec.Issuer,
		rec.Subject,
		rec.DisplayName,
		rec.PreferredUsername,
		rec.DisplayEmail,
		rec.OIDCSessionKey,
		rec.ReturnTo,
		rec.ExpiresAt.UTC(),
		rec.CreatedAt.UTC(),
	)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// TakeOIDCExchangeCode atomically fetches and deletes a one-time exchange code by code_hash.
func (s *Store) TakeOIDCExchangeCode(ctx context.Context, codeHash string) (*OIDCExchangeCode, error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var rec OIDCExchangeCode
	err = tx.QueryRowContext(ctx, `
		SELECT code_hash, purpose, browser_binding_hash, client_challenge,
			user_id, issuer, subject, display_name, preferred_username, display_email,
			oidc_session_key, return_to, expires_at, created_at
		FROM oidc_exchange_codes
		WHERE code_hash = ?`, codeHash).Scan(
		&rec.CodeHash,
		&rec.Purpose,
		&rec.BrowserBindingHash,
		&rec.ClientChallenge,
		&rec.UserID,
		&rec.Issuer,
		&rec.Subject,
		&rec.DisplayName,
		&rec.PreferredUsername,
		&rec.DisplayEmail,
		&rec.OIDCSessionKey,
		&rec.ReturnTo,
		&rec.ExpiresAt,
		&rec.CreatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM oidc_exchange_codes WHERE code_hash = ?`, codeHash); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &rec, nil
}

// RevokeWebTokensByOIDCSession revokes only web tokens associated with the given OIDC back-channel session key.
// Emby client tokens and password-issued web sessions are untouched.
func (s *Store) RevokeWebTokensByOIDCSession(ctx context.Context, sessionKey string) (int64, error) {
	if strings.TrimSpace(sessionKey) == "" {
		return 0, nil
	}
	res, err := s.writer.ExecContext(ctx, `
		UPDATE user_tokens
		SET revoked_at = ?
		WHERE token_type = 'web' AND oidc_session_key = ? AND revoked_at IS NULL`,
		time.Now().UTC(), sessionKey,
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// RevokeUserOIDCWebTokens revokes all web tokens issued through OIDC for userID,
// leaving Emby client tokens and password-issued web sessions intact.
func (s *Store) RevokeUserOIDCWebTokens(ctx context.Context, userID string) (int64, error) {
	if strings.TrimSpace(userID) == "" {
		return 0, nil
	}
	res, err := s.writer.ExecContext(ctx, `
		UPDATE user_tokens
		SET revoked_at = ?
		WHERE user_id = ? AND token_type = 'web'
		  AND (oidc_session_key != '' OR label = 'oidc-web-login')
		  AND revoked_at IS NULL`,
		time.Now().UTC(), userID,
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func isSQLiteUniqueErr(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "unique constraint failed") || strings.Contains(lower, "constraint failed")
}
