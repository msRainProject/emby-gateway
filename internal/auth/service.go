package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"relay/internal/config"
	"relay/internal/storage"
)

const (
	defaultWebTokenTTL  = 72 * time.Hour
	defaultEmbyTokenTTL = 720 * time.Hour
	tokenTouchInterval  = time.Minute
	tokenTouchMaxKeys   = 4096
)

var (
	dummyHashOnce sync.Once
	dummyHashVal  string
	dummyHashErr  error
)

func getDummyHash() (string, error) {
	dummyHashOnce.Do(func() {
		seed := make([]byte, 32)
		if _, err := rand.Read(seed); err != nil {
			dummyHashErr = fmt.Errorf("generate dummy hash seed: %w", err)
			return
		}
		dummyHashVal, dummyHashErr = HashPassword(hex.EncodeToString(seed))
	})
	return dummyHashVal, dummyHashErr
}

// Service manages first-run admin bootstrap, local authentication, rate limiting,
// and opaque session token lifecycle.
type Service struct {
	store       *storage.Store
	secCfg      config.SecurityConfig
	rateLimiter *RateLimiter
	dummyHash   string

	setupMu    sync.RWMutex
	setupToken string

	touchMu        sync.Mutex
	lastTouched    map[string]time.Time
	lastTouchPrune time.Time
}

// NewService initializes an auth Service. If no admin user exists in storage,
// a cryptographically random 32-byte hex one-time setup token is generated in memory.
func NewService(store *storage.Store, secCfg config.SecurityConfig) (*Service, error) {
	if store == nil {
		return nil, errors.New("storage store must not be nil")
	}

	if secCfg.LoginRateLimitPerMin <= 0 {
		secCfg.LoginRateLimitPerMin = defaultRateLimitPerMin
	}
	if secCfg.WebTokenTTL <= 0 {
		secCfg.WebTokenTTL = defaultWebTokenTTL
	}
	if secCfg.EmbyTokenTTL <= 0 {
		secCfg.EmbyTokenTTL = defaultEmbyTokenTTL
	}

	dummyHash, err := getDummyHash()
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	adminCount, err := store.CountAdmins(ctx)
	if err != nil {
		return nil, fmt.Errorf("count admin users: %w", err)
	}

	var setupToken string
	if adminCount == 0 {
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err != nil {
			return nil, fmt.Errorf("generate one-time setup token: %w", err)
		}
		setupToken = hex.EncodeToString(buf)
	}

	return &Service{
		store:          store,
		secCfg:         secCfg,
		rateLimiter:    NewRateLimiter(secCfg.LoginRateLimitPerMin),
		dummyHash:      dummyHash,
		setupToken:     setupToken,
		lastTouched:    make(map[string]time.Time),
		lastTouchPrune: time.Now().UTC(),
	}, nil
}

// SetupRequired reports whether an initial administrator account still needs to be created.
func (s *Service) SetupRequired(ctx context.Context) (bool, error) {
	count, err := s.store.CountAdmins(ctx)
	if err != nil {
		return false, err
	}
	if count > 0 {
		s.setupMu.Lock()
		s.setupToken = ""
		s.setupMu.Unlock()
		return false, nil
	}
	return true, nil
}

// SetupToken returns the in-memory one-time setup token while initial setup is pending,
// or an empty string once setup has been completed.
func (s *Service) SetupToken() string {
	s.setupMu.RLock()
	defer s.setupMu.RUnlock()
	return s.setupToken
}

// SetupInitialAdmin validates the one-time setup token in constant time, validates
// username and admin password strength, creates the initial admin user, consumes the
// setup token, and issues a web session token.
func (s *Service) SetupInitialAdmin(ctx context.Context, setupToken, username, displayName, password string) (*storage.User, string, error) {
	s.setupMu.RLock()
	expected := s.setupToken
	s.setupMu.RUnlock()

	if expected == "" {
		return nil, "", ErrSetupAlreadyDone
	}
	if subtle.ConstantTimeCompare([]byte(expected), []byte(setupToken)) != 1 {
		return nil, "", ErrInvalidSetupToken
	}

	cleanUsername, err := validateUsername(username)
	if err != nil {
		return nil, "", err
	}
	cleanDisplay := strings.TrimSpace(displayName)
	if cleanDisplay == "" {
		cleanDisplay = cleanUsername
	}
	if err := ValidatePasswordStrength(password, true); err != nil {
		return nil, "", err
	}

	pwHash, err := HashPassword(password)
	if err != nil {
		return nil, "", fmt.Errorf("hash password: %w", err)
	}

	user := &storage.User{
		Username:     cleanUsername,
		DisplayName:  cleanDisplay,
		PasswordHash: pwHash,
		Role:         "admin",
		Enabled:      true,
	}

	s.setupMu.Lock()
	if s.setupToken == "" {
		s.setupMu.Unlock()
		return nil, "", ErrSetupAlreadyDone
	}
	if subtle.ConstantTimeCompare([]byte(s.setupToken), []byte(setupToken)) != 1 {
		s.setupMu.Unlock()
		return nil, "", ErrInvalidSetupToken
	}
	if err := s.store.CreateInitialAdmin(ctx, user); err != nil {
		if errors.Is(err, storage.ErrConflict) {
			s.setupToken = ""
			s.setupMu.Unlock()
			return nil, "", ErrSetupAlreadyDone
		}
		s.setupMu.Unlock()
		return nil, "", fmt.Errorf("create initial admin: %w", err)
	}
	s.setupToken = ""
	s.setupMu.Unlock()

	rawToken, _, err := s.IssueToken(ctx, user.ID, nil, "web", "initial-setup")
	if err != nil {
		return user, "", fmt.Errorf("issue initial admin web token: %w", err)
	}
	return user, rawToken, nil
}

// CreateAdminCLI creates an administrator account for the `relay setup-admin` CLI command.
// It uses atomic CreateInitialAdmin when no admin exists, or falls back to CreateUser
// when an admin already exists and CLI creation is explicitly invoked, clearing any setup token.
func (s *Service) CreateAdminCLI(ctx context.Context, username, displayName, password string) (*storage.User, error) {
	cleanUsername, err := validateUsername(username)
	if err != nil {
		return nil, err
	}
	cleanDisplay := strings.TrimSpace(displayName)
	if cleanDisplay == "" {
		cleanDisplay = cleanUsername
	}
	if err := ValidatePasswordStrength(password, true); err != nil {
		return nil, err
	}

	pwHash, err := HashPassword(password)
	if err != nil {
		return nil, fmt.Errorf("hash password: %w", err)
	}

	user := &storage.User{
		Username:              cleanUsername,
		DisplayName:           cleanDisplay,
		PasswordHash:          pwHash,
		Role:                  "admin",
		AuthMode:              "user_binding",
		Enabled:               true,
		MaxConcurrentSessions: 5,
		MaxDevices:            10,
	}

	if err := s.store.CreateInitialAdmin(ctx, user); err != nil {
		if !errors.Is(err, storage.ErrConflict) {
			return nil, fmt.Errorf("create admin: %w", err)
		}
		if err := s.store.CreateUser(ctx, user); err != nil {
			return nil, fmt.Errorf("create admin user: %w", err)
		}
	}

	s.setupMu.Lock()
	s.setupToken = ""
	s.setupMu.Unlock()

	return user, nil
}

// Authenticate verifies local user credentials with rate limiting and constant-work
// dummy Argon2id verification on missing users to prevent username enumeration.
func (s *Service) Authenticate(ctx context.Context, username, password, rateKey string) (*storage.User, error) {
	cleanUsername := strings.TrimSpace(username)
	cleanIP := strings.TrimSpace(rateKey)
	if cleanIP != "" {
		aggKey := "ip:" + cleanIP
		if !s.rateLimiter.Allow(aggKey) {
			return nil, ErrRateLimited
		}
	}
	pairKey := "pair:" + cleanIP + ":" + strings.ToLower(cleanUsername)
	if !s.rateLimiter.Allow(pairKey) {
		return nil, ErrRateLimited
	}

	if cleanUsername == "" {
		_, _ = VerifyPassword(password, s.dummyHash)
		return nil, ErrInvalidCredentials
	}

	user, err := s.store.GetUserByUsername(ctx, cleanUsername)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			_, _ = VerifyPassword(password, s.dummyHash)
			return nil, ErrInvalidCredentials
		}
		return nil, fmt.Errorf("lookup user: %w", err)
	}

	matched, err := VerifyPassword(password, user.PasswordHash)
	if err != nil || !matched {
		return nil, ErrInvalidCredentials
	}

	if !user.Enabled {
		return nil, ErrUserDisabled
	}
	if user.ExpiresAt != nil && !user.ExpiresAt.After(time.Now().UTC()) {
		return nil, ErrUserExpired
	}

	// Only reset the targeted (ip, username) bucket on success; never reset the
	// aggregate per-IP throttle so a low-privilege login cannot clear brute-force counters.
	s.rateLimiter.Reset(pairKey)
	return user, nil
}

// IssueToken creates and persists a new opaque token for userID.
// Expiration uses WebTokenTTL for "web" tokens and EmbyTokenTTL for "emby" tokens.
func (s *Service) IssueToken(ctx context.Context, userID string, deviceID *string, tokenType, label string) (string, *storage.UserToken, error) {
	return s.issueTokenWithSession(ctx, userID, deviceID, tokenType, label, "")
}

// IssueWebTokenWithOIDCSession creates and persists a web opaque token bound to an OIDC
// back-channel logout session key.
func (s *Service) IssueWebTokenWithOIDCSession(ctx context.Context, userID, label, oidcSessionKey string) (string, *storage.UserToken, error) {
	return s.issueTokenWithSession(ctx, userID, nil, "web", label, strings.TrimSpace(oidcSessionKey))
}

func (s *Service) issueTokenWithSession(ctx context.Context, userID string, deviceID *string, tokenType, label, oidcSessionKey string) (string, *storage.UserToken, error) {
	cleanUserID := strings.TrimSpace(userID)
	if cleanUserID == "" {
		return "", nil, errors.New("user id must not be empty")
	}

	var ttl time.Duration
	switch tokenType {
	case "web":
		ttl = s.secCfg.WebTokenTTL
	case "emby":
		ttl = s.secCfg.EmbyTokenTTL
	default:
		return "", nil, fmt.Errorf("unsupported token type %q", tokenType)
	}

	raw, hash, err := GenerateToken()
	if err != nil {
		return "", nil, err
	}

	now := time.Now().UTC()
	expiresAt := now.Add(ttl)

	var devIDCopy *string
	if deviceID != nil && strings.TrimSpace(*deviceID) != "" {
		v := strings.TrimSpace(*deviceID)
		devIDCopy = &v
	}

	tok := &storage.UserToken{
		UserID:         cleanUserID,
		DeviceID:       devIDCopy,
		TokenHash:      hash,
		TokenType:      tokenType,
		Label:          strings.TrimSpace(label),
		OIDCSessionKey: oidcSessionKey,
		LastUsedAt:     &now,
		ExpiresAt:      &expiresAt,
	}

	if err := s.store.CreateUserToken(ctx, tok); err != nil {
		return "", nil, fmt.Errorf("create user token: %w", err)
	}
	return raw, tok, nil
}

// VerifyUserPassword verifies an authenticated user's current local password with rate limiting
// for step-up actions (such as OIDC account linking and self-service password rotation).
func (s *Service) VerifyUserPassword(ctx context.Context, userID, password, rateKey string) (*storage.User, error) {
	cleanUserID := strings.TrimSpace(userID)
	cleanIP := strings.TrimSpace(rateKey)
	if cleanIP != "" {
		if !s.rateLimiter.Allow("stepup-ip:" + cleanIP) {
			return nil, ErrRateLimited
		}
	}
	pairKey := "stepup:" + cleanIP + ":" + cleanUserID
	if !s.rateLimiter.Allow(pairKey) {
		return nil, ErrRateLimited
	}

	user, err := s.store.GetUserByID(ctx, cleanUserID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			_, _ = VerifyPassword(password, s.dummyHash)
			return nil, ErrInvalidCredentials
		}
		return nil, fmt.Errorf("lookup user: %w", err)
	}

	matched, err := VerifyPassword(password, user.PasswordHash)
	if err != nil || !matched {
		return nil, ErrInvalidCredentials
	}
	if !user.Enabled {
		return nil, ErrUserDisabled
	}
	if user.ExpiresAt != nil && !user.ExpiresAt.After(time.Now().UTC()) {
		return nil, ErrUserExpired
	}

	s.rateLimiter.Reset(pairKey)
	return user, nil
}

// ChangePassword verifies currentPassword, validates newPassword strength, rotates the stored
// Argon2id hash, revokes existing sessions, and issues a fresh web token for the caller so the
// active portal session remains signed in.
func (s *Service) ChangePassword(ctx context.Context, userID, currentPassword, newPassword, rateKey string) (*storage.User, string, int64, error) {
	user, err := s.VerifyUserPassword(ctx, userID, currentPassword, rateKey)
	if err != nil {
		return nil, "", 0, err
	}
	if err := ValidatePasswordStrength(newPassword, user.Role == "admin"); err != nil {
		return nil, "", 0, err
	}
	newHash, err := HashPassword(newPassword)
	if err != nil {
		return nil, "", 0, fmt.Errorf("hash password: %w", err)
	}
	if err := s.store.UpdateUserPassword(ctx, user.ID, newHash); err != nil {
		return nil, "", 0, fmt.Errorf("update user password: %w", err)
	}
	revoked, err := s.store.RevokeUserTokens(ctx, user.ID)
	if err != nil {
		return nil, "", 0, fmt.Errorf("revoke user tokens: %w", err)
	}
	rawToken, _, err := s.IssueToken(ctx, user.ID, nil, "web", "self-password-rotation")
	if err != nil {
		return nil, "", revoked, fmt.Errorf("issue replacement web token: %w", err)
	}
	user.PasswordHash = newHash
	return user, rawToken, revoked, nil
}

// ValidateToken verifies an opaque token against active persisted tokens, checking
// token revocation/expiration and user enabled/expiration status. It throttles
// last_used_at updates to at most once per minute per token without failing reads.
func (s *Service) ValidateToken(ctx context.Context, rawToken string) (*storage.UserToken, *storage.User, error) {
	if rawToken == "" {
		return nil, nil, ErrInvalidToken
	}

	tok, user, err := s.store.LookupActiveToken(ctx, HashToken(rawToken))
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, nil, ErrInvalidToken
		}
		return nil, nil, fmt.Errorf("lookup active token: %w", err)
	}

	now := time.Now().UTC()
	if tok.RevokedAt != nil {
		return nil, nil, ErrInvalidToken
	}
	if tok.ExpiresAt != nil && !tok.ExpiresAt.After(now) {
		return nil, nil, ErrInvalidToken
	}
	if !user.Enabled {
		return nil, nil, ErrUserDisabled
	}
	if user.ExpiresAt != nil && !user.ExpiresAt.After(now) {
		return nil, nil, ErrUserExpired
	}

	if s.shouldTouchToken(tok.ID, tok.LastUsedAt, now) {
		touchCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		if touchErr := s.store.TouchUserToken(touchCtx, tok.ID); touchErr == nil {
			t := now
			tok.LastUsedAt = &t
		}
		cancel()
	}

	return tok, user, nil
}

// RevokeToken marks the matching opaque token as revoked.
func (s *Service) RevokeToken(ctx context.Context, rawToken string) error {
	if rawToken == "" {
		return nil
	}
	return s.store.RevokeTokenByHash(ctx, HashToken(rawToken))
}

func (s *Service) shouldTouchToken(tokenID string, lastUsed *time.Time, now time.Time) bool {
	if lastUsed != nil && now.Sub(*lastUsed) < tokenTouchInterval {
		return false
	}

	s.touchMu.Lock()
	defer s.touchMu.Unlock()

	if prev, ok := s.lastTouched[tokenID]; ok && now.Sub(prev) < tokenTouchInterval {
		return false
	}
	if len(s.lastTouched) >= tokenTouchMaxKeys || now.Sub(s.lastTouchPrune) >= 5*time.Minute {
		cutoff := now.Add(-tokenTouchInterval)
		for id, ts := range s.lastTouched {
			if ts.Before(cutoff) {
				delete(s.lastTouched, id)
			}
		}
		s.lastTouchPrune = now
	}
	s.lastTouched[tokenID] = now
	return true
}

func validateUsername(raw string) (string, error) {
	u := strings.TrimSpace(raw)
	if utf8.RuneCountInString(u) < 2 {
		return "", errors.New("username must be at least 2 characters")
	}
	for _, r := range u {
		if unicode.IsSpace(r) {
			return "", errors.New("username must not contain whitespace")
		}
	}
	return u, nil
}
