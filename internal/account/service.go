package account

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"relay/internal/storage"
)

// DecryptedCredentials holds decrypted upstream credentials in memory only.
// Fields carry json:"-" tags to prevent accidental serialization into API responses or logs.
type DecryptedCredentials struct {
	Password    string `json:"-"`
	AccessToken string `json:"-"`
}

// Service manages upstream accounts and encrypted credentials at rest.
type Service struct {
	store  *storage.Store
	cipher *Cipher
}

func NewService(store *storage.Store, cipher *Cipher) *Service {
	return &Service{
		store:  store,
		cipher: cipher,
	}
}

func (s *Service) ensureReady() error {
	if s == nil || s.store == nil {
		return errors.New("account service store is not configured")
	}
	if s.cipher == nil {
		return errors.New("account service cipher is not configured")
	}
	return nil
}

// CreateAccount encrypts any supplied upstream password and access token before
// persisting the account and its credential row. Plaintext credentials are never stored.
func (s *Service) CreateAccount(ctx context.Context, acc *storage.UpstreamAccount, plainPassword, plainToken string) error {
	if err := s.ensureReady(); err != nil {
		return err
	}
	if acc == nil {
		return errors.New("upstream account is required")
	}

	encPassword, err := s.cipher.Encrypt(plainPassword)
	if err != nil {
		return fmt.Errorf("encrypt upstream password: %w", err)
	}
	encToken, err := s.cipher.Encrypt(plainToken)
	if err != nil {
		return fmt.Errorf("encrypt upstream access token: %w", err)
	}

	cred := &storage.UpstreamCredential{
		EncryptedPassword:    encPassword,
		EncryptedAccessToken: encToken,
		KeyVersion:           1,
	}
	return s.store.CreateUpstreamAccount(ctx, acc, cred)
}

// UpdateCredentials encrypts non-empty password and/or access token values and
// updates the stored credentials for accountID without wiping omitted fields.
func (s *Service) UpdateCredentials(ctx context.Context, accountID, plainPassword, plainToken string) error {
	if err := s.ensureReady(); err != nil {
		return err
	}
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return errors.New("account id is required")
	}

	encPassword, err := s.cipher.Encrypt(plainPassword)
	if err != nil {
		return fmt.Errorf("encrypt upstream password: %w", err)
	}
	encToken, err := s.cipher.Encrypt(plainToken)
	if err != nil {
		return fmt.Errorf("encrypt upstream access token: %w", err)
	}

	return s.store.UpdateUpstreamAccountCredentials(ctx, accountID, encPassword, encToken)
}

// SaveAuthResultIfCredMatches persists upstream auth status and optional encrypted access token
// only if upstream_credentials.encrypted_password still matches expectedEncPassword.
func (s *Service) SaveAuthResultIfCredMatches(
	ctx context.Context,
	accountID, expectedEncPassword, upstreamUserID, status, lastError, plainAccessToken string,
) (bool, error) {
	if err := s.ensureReady(); err != nil {
		return false, err
	}
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return false, errors.New("account id is required")
	}
	status = strings.TrimSpace(status)
	if status == "" {
		return false, errors.New("account status is required")
	}
	var encToken string
	if plainAccessToken != "" {
		var err error
		encToken, err = s.cipher.Encrypt(plainAccessToken)
		if err != nil {
			return false, fmt.Errorf("encrypt upstream access token: %w", err)
		}
	}
	return s.store.UpdateUpstreamAccountAuthIfCredMatches(ctx, accountID, expectedEncPassword, true, strings.TrimSpace(upstreamUserID), status, lastError, encToken)
}

// EncryptToken encrypts a plaintext upstream token using the external AES-256-GCM master key.
func (s *Service) EncryptToken(plain string) (string, error) {
	if s == nil || s.cipher == nil {
		return "", errors.New("account service cipher is not configured")
	}
	return s.cipher.Encrypt(plain)
}

// DecryptToken decrypts an AES-256-GCM encrypted upstream token back into memory.
func (s *Service) DecryptToken(enc string) (string, error) {
	if s == nil || s.cipher == nil {
		return "", errors.New("account service cipher is not configured")
	}
	return s.cipher.Decrypt(enc)
}

// SaveAuthResult persists upstream authentication status, resolved upstream user ID,
// last error, and (when non-empty) a newly encrypted upstream access token.
func (s *Service) SaveAuthResult(ctx context.Context, accountID, upstreamUserID, status, lastError, plainAccessToken string) error {
	if err := s.ensureReady(); err != nil {
		return err
	}
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return errors.New("account id is required")
	}
	status = strings.TrimSpace(status)
	if status == "" {
		return errors.New("account status is required")
	}

	var encToken string
	if plainAccessToken != "" {
		var err error
		encToken, err = s.cipher.Encrypt(plainAccessToken)
		if err != nil {
			return fmt.Errorf("encrypt upstream access token: %w", err)
		}
	}

	return s.store.UpdateUpstreamAccountAuth(ctx, accountID, strings.TrimSpace(upstreamUserID), status, lastError, encToken)
}

// DecryptCredentials decrypts an UpstreamCredential row into in-memory plaintext.
func (s *Service) DecryptCredentials(cred storage.UpstreamCredential) (DecryptedCredentials, error) {
	if s == nil || s.cipher == nil {
		return DecryptedCredentials{}, errors.New("account service cipher is not configured")
	}

	password, err := s.cipher.Decrypt(cred.EncryptedPassword)
	if err != nil {
		return DecryptedCredentials{}, fmt.Errorf("decrypt upstream password: %w", err)
	}
	token, err := s.cipher.Decrypt(cred.EncryptedAccessToken)
	if err != nil {
		return DecryptedCredentials{}, fmt.Errorf("decrypt upstream access token: %w", err)
	}

	return DecryptedCredentials{
		Password:    password,
		AccessToken: token,
	}, nil
}

// GetAccountCredentials loads an upstream account and decrypts its stored credentials.
func (s *Service) GetAccountCredentials(ctx context.Context, accountID string) (*storage.UpstreamAccount, DecryptedCredentials, error) {
	if err := s.ensureReady(); err != nil {
		return nil, DecryptedCredentials{}, err
	}
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return nil, DecryptedCredentials{}, errors.New("account id is required")
	}

	acc, cred, err := s.store.GetUpstreamAccountWithCred(ctx, accountID)
	if err != nil {
		return nil, DecryptedCredentials{}, err
	}
	decrypted, err := s.DecryptCredentials(*cred)
	if err != nil {
		return nil, DecryptedCredentials{}, err
	}
	return acc, decrypted, nil
}

// CredentialFlags reports whether an upstream account currently has an encrypted
// password and/or encrypted access token stored, without decrypting or returning secrets.
func (s *Service) CredentialFlags(ctx context.Context, accountID string) (hasPassword bool, hasToken bool, err error) {
	if s == nil || s.store == nil {
		return false, false, errors.New("account service store is not configured")
	}
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return false, false, errors.New("account id is required")
	}

	_, cred, err := s.store.GetUpstreamAccountWithCred(ctx, accountID)
	if err != nil {
		return false, false, err
	}
	return cred.EncryptedPassword != "", cred.EncryptedAccessToken != "", nil
}
