package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"relay/internal/config"
	"relay/internal/storage"
	"relay/migrations"
)

func openTestStore(t *testing.T) *storage.Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "relay-auth-test.db")
	store, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("open test store: %v", err)
	}
	t.Cleanup(func() {
		_ = store.Close()
	})
	if err := store.Migrate(context.Background(), migrations.FS); err != nil {
		t.Fatalf("migrate test store: %v", err)
	}
	return store
}

func defaultTestSecConfig() config.SecurityConfig {
	return config.SecurityConfig{
		LoginRateLimitPerMin: 5,
		WebTokenTTL:          2 * time.Hour,
		EmbyTokenTTL:         24 * time.Hour,
	}
}

func TestArgon2idHashAndVerify(t *testing.T) {
	password := "correct-horse-battery-staple"
	hash1, err := HashPassword(password)
	if err != nil {
		t.Fatalf("HashPassword failed: %v", err)
	}
	hash2, err := HashPassword(password)
	if err != nil {
		t.Fatalf("HashPassword second call failed: %v", err)
	}

	phcPattern := regexp.MustCompile(`^\$argon2id\$v=19\$m=65536,t=3,p=2\$[A-Za-z0-9+/]+\$[A-Za-z0-9+/]+$`)
	if !phcPattern.MatchString(hash1) {
		t.Fatalf("unexpected PHC format: %q", hash1)
	}
	if hash1 == hash2 {
		t.Fatalf("expected unique random salt per hash, got identical hashes")
	}

	ok, err := VerifyPassword(password, hash1)
	if err != nil || !ok {
		t.Fatalf("VerifyPassword(correct) = (%v, %v), want (true, nil)", ok, err)
	}

	ok, err = VerifyPassword("wrong-password", hash1)
	if err != nil || ok {
		t.Fatalf("VerifyPassword(wrong) = (%v, %v), want (false, nil)", ok, err)
	}

	malformed := []string{
		"",
		"not-a-hash",
		"$bcrypt$v=19$m=65536,t=3,p=2$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"$argon2id$v=18$m=65536,t=3,p=2$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"$argon2id$v=19$m=0,t=3,p=2$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"$argon2id$v=19$m=65536,t=0,p=2$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"$argon2id$v=19$m=65536,t=3,p=0$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"$argon2id$v=19$m=999999999,t=3,p=2$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"$argon2id$v=19$m=65536,t=3,p=2$!!!invalid!!!$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
	}
	for _, enc := range malformed {
		ok, err := VerifyPassword(password, enc)
		if err == nil || ok {
			t.Fatalf("VerifyPassword(%q) = (%v, %v), want (false, non-nil error)", enc, ok, err)
		}
	}
}

func TestValidatePasswordStrength(t *testing.T) {
	cases := []struct {
		name     string
		password string
		isAdmin  bool
		wantErr  bool
	}{
		{"regular too short", "1234567", false, true},
		{"regular exact min", "12345678", false, false},
		{"regular blank", "        ", false, true},
		{"regular utf8 rune count too short", "密码密码密码", false, true},
		{"admin too short", "123456789", true, true},
		{"admin exact min", "1234567890", true, false},
		{"admin blank", "          ", true, true},
		{"admin utf8 rune count exact", "密码密码密码密码密码", true, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidatePasswordStrength(tc.password, tc.isAdmin)
			if tc.wantErr {
				if !errors.Is(err, ErrWeakPassword) {
					t.Fatalf("expected ErrWeakPassword, got %v", err)
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestTokensAndCSRF(t *testing.T) {
	raw1, hash1, err := GenerateToken()
	if err != nil {
		t.Fatalf("GenerateToken failed: %v", err)
	}
	raw2, _, err := GenerateToken()
	if err != nil {
		t.Fatalf("GenerateToken second call failed: %v", err)
	}

	if len(raw1) != 64 {
		t.Fatalf("raw token len = %d, want 64", len(raw1))
	}
	if _, err := hex.DecodeString(raw1); err != nil {
		t.Fatalf("raw token not valid hex: %v", err)
	}
	if raw1 == raw2 {
		t.Fatalf("expected distinct random tokens")
	}
	if hash1 != HashToken(raw1) {
		t.Fatalf("hash mismatch: got %q want %q", hash1, HashToken(raw1))
	}
	if len(hash1) != 64 {
		t.Fatalf("token hash len = %d, want 64", len(hash1))
	}

	expectedCSRF := sha256.Sum256([]byte("relay-csrf-v1:" + raw1))
	csrf := CSRFToken(raw1)
	if csrf != hex.EncodeToString(expectedCSRF[:]) {
		t.Fatalf("CSRFToken mismatch: got %q want %q", csrf, hex.EncodeToString(expectedCSRF[:]))
	}
	if !VerifyCSRF(raw1, csrf) {
		t.Fatalf("VerifyCSRF expected true for valid CSRF token")
	}
	if VerifyCSRF(raw1, csrf+"0") {
		t.Fatalf("VerifyCSRF expected false for tampered CSRF token")
	}
	if VerifyCSRF(raw2, csrf) {
		t.Fatalf("VerifyCSRF expected false for mismatched raw token")
	}
	if VerifyCSRF("", CSRFToken("")) || VerifyCSRF(raw1, "") {
		t.Fatalf("VerifyCSRF expected false for empty inputs")
	}
}

func TestRateLimiterWindowResetPruneAndConcurrency(t *testing.T) {
	rl := NewRateLimiter(3)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	rl.nowFunc = func() time.Time { return now }
	rl.lastPrune = now

	for i := 0; i < 3; i++ {
		if !rl.Allow("10.0.0.1") {
			t.Fatalf("attempt %d should be allowed", i+1)
		}
	}
	if rl.Allow("10.0.0.1") {
		t.Fatalf("4th attempt within window should be rejected")
	}
	// Separate key remains unaffected.
	if !rl.Allow("10.0.0.2") {
		t.Fatalf("distinct key should be allowed")
	}

	// Reset clears key quota immediately.
	rl.Reset("10.0.0.1")
	if !rl.Allow("10.0.0.1") {
		t.Fatalf("key should be allowed immediately after Reset")
	}

	// Advance time past the 1-minute window: stale entries expire and get pruned.
	now = now.Add(61 * time.Second)
	if !rl.Allow("10.0.0.3") {
		t.Fatalf("new key after window advance should be allowed")
	}
	rl.mu.Lock()
	if _, exists := rl.entries["10.0.0.2"]; exists {
		rl.mu.Unlock()
		t.Fatalf("expected stale key 10.0.0.2 to be pruned")
	}
	rl.mu.Unlock()

	// Exercise concurrency under -race.
	conc := NewRateLimiter(50)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				_ = conc.Allow("shared-ip")
				if i%10 == 0 {
					conc.Reset("ephemeral-ip")
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestSetupInitialAdminOneTimeConsumptionAndReplayPrevention(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)

	svc, err := NewService(store, defaultTestSecConfig())
	if err != nil {
		t.Fatalf("NewService failed: %v", err)
	}

	required, err := svc.SetupRequired(ctx)
	if err != nil || !required {
		t.Fatalf("SetupRequired = (%v, %v), want (true, nil)", required, err)
	}
	setupTok := svc.SetupToken()
	if len(setupTok) != 64 {
		t.Fatalf("expected 64-char hex setup token, got len %d", len(setupTok))
	}

	// Invalid setup token must fail and must NOT consume the valid token.
	if _, _, err := svc.SetupInitialAdmin(ctx, strings.Repeat("0", 64), "admin", "Admin", "StrongPass123!"); !errors.Is(err, ErrInvalidSetupToken) {
		t.Fatalf("expected ErrInvalidSetupToken, got %v", err)
	}
	if svc.SetupToken() != setupTok {
		t.Fatalf("invalid setup attempt must not clear setup token")
	}

	// Weak admin password must fail and must NOT consume the token.
	if _, _, err := svc.SetupInitialAdmin(ctx, setupTok, "admin", "Admin", "short9999"); !errors.Is(err, ErrWeakPassword) {
		t.Fatalf("expected ErrWeakPassword, got %v", err)
	}
	// Invalid username must fail and must NOT consume the token.
	if _, _, err := svc.SetupInitialAdmin(ctx, setupTok, "a", "Admin", "StrongPass123!"); err == nil {
		t.Fatalf("expected error for 1-char username")
	}
	if _, _, err := svc.SetupInitialAdmin(ctx, setupTok, "ad min", "Admin", "StrongPass123!"); err == nil {
		t.Fatalf("expected error for whitespace in username")
	}

	// Valid setup consumes token and returns a valid web session token.
	admin, rawToken, err := svc.SetupInitialAdmin(ctx, setupTok, "  rootadmin  ", "Root Admin", "SuperSecureAdmin#2026")
	if err != nil {
		t.Fatalf("SetupInitialAdmin failed: %v", err)
	}
	if admin.Username != "rootadmin" || admin.Role != "admin" || !admin.Enabled {
		t.Fatalf("unexpected admin user: %+v", admin)
	}
	if rawToken == "" {
		t.Fatalf("expected non-empty web token after initial setup")
	}
	if svc.SetupToken() != "" {
		t.Fatalf("expected setup token to be cleared after consumption, got %q", svc.SetupToken())
	}

	required, err = svc.SetupRequired(ctx)
	if err != nil || required {
		t.Fatalf("SetupRequired after setup = (%v, %v), want (false, nil)", required, err)
	}

	// Replay with previously valid token must fail with ErrSetupAlreadyDone.
	if _, _, err := svc.SetupInitialAdmin(ctx, setupTok, "otheradmin", "Other", "SuperSecureAdmin#2026"); !errors.Is(err, ErrSetupAlreadyDone) {
		t.Fatalf("replay expected ErrSetupAlreadyDone, got %v", err)
	}

	// Issued web token must validate.
	tok, user, err := svc.ValidateToken(ctx, rawToken)
	if err != nil {
		t.Fatalf("ValidateToken on initial setup token failed: %v", err)
	}
	if tok.TokenType != "web" || user.ID != admin.ID {
		t.Fatalf("unexpected validated token/user: tok=%+v user=%+v", tok, user)
	}

	// New service instance on same DB sees setup is already complete.
	svc2, err := NewService(store, defaultTestSecConfig())
	if err != nil {
		t.Fatalf("second NewService failed: %v", err)
	}
	if svc2.SetupToken() != "" {
		t.Fatalf("expected empty setup token when admin already exists")
	}
}

func TestSetupInitialAdminConcurrentRace(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)

	svc, err := NewService(store, defaultTestSecConfig())
	if err != nil {
		t.Fatalf("NewService failed: %v", err)
	}
	setupTok := svc.SetupToken()

	const workers = 4
	results := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, _, err := svc.SetupInitialAdmin(ctx, setupTok, "admin"+string(rune('a'+idx)), "Admin", "ConcurrentAdminPass123!")
			results <- err
		}(i)
	}
	wg.Wait()
	close(results)

	var successes, alreadyDone int
	for err := range results {
		switch {
		case err == nil:
			successes++
		case errors.Is(err, ErrSetupAlreadyDone):
			alreadyDone++
		default:
			t.Fatalf("unexpected concurrent setup error: %v", err)
		}
	}
	if successes != 1 || alreadyDone != workers-1 {
		t.Fatalf("got %d successes and %d ErrSetupAlreadyDone, want 1 and %d", successes, alreadyDone, workers-1)
	}
}

func TestCreateAdminCLI(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)

	svc, err := NewService(store, defaultTestSecConfig())
	if err != nil {
		t.Fatalf("NewService failed: %v", err)
	}
	if svc.SetupToken() == "" {
		t.Fatalf("expected non-empty setup token before CLI admin creation")
	}

	if _, err := svc.CreateAdminCLI(ctx, "cliadmin", "CLI Admin", "short"); !errors.Is(err, ErrWeakPassword) {
		t.Fatalf("expected ErrWeakPassword, got %v", err)
	}

	admin1, err := svc.CreateAdminCLI(ctx, "cliadmin", "", "StrongCLIPass123!")
	if err != nil {
		t.Fatalf("CreateAdminCLI initial admin failed: %v", err)
	}
	if admin1.Role != "admin" || admin1.DisplayName != "cliadmin" {
		t.Fatalf("unexpected cli admin: %+v", admin1)
	}
	if svc.SetupToken() != "" {
		t.Fatalf("expected CreateAdminCLI to clear setup token")
	}

	// Explicit second admin creation via CLI succeeds with a distinct username.
	admin2, err := svc.CreateAdminCLI(ctx, "recoveryadmin", "Recovery", "RecoveryCLIPass123!")
	if err != nil {
		t.Fatalf("CreateAdminCLI second admin failed: %v", err)
	}
	if admin2.Role != "admin" || admin2.ID == admin1.ID {
		t.Fatalf("unexpected second cli admin: %+v", admin2)
	}
}

func TestAuthenticateRateLimitAndUserStates(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)

	secCfg := defaultTestSecConfig()
	secCfg.LoginRateLimitPerMin = 3
	svc, err := NewService(store, secCfg)
	if err != nil {
		t.Fatalf("NewService failed: %v", err)
	}

	admin, err := svc.CreateAdminCLI(ctx, "alice", "Alice", "AliceSecretPassword99")
	if err != nil {
		t.Fatalf("CreateAdminCLI failed: %v", err)
	}

	// Valid login succeeds (also verify case-insensitive username match).
	authed, err := svc.Authenticate(ctx, "ALICE", "AliceSecretPassword99", "ip:1.2.3.4")
	if err != nil || authed.ID != admin.ID {
		t.Fatalf("Authenticate valid = (%+v, %v), want user %s", authed, err, admin.ID)
	}

	// Missing user exercises dummy Argon2id verification and returns ErrInvalidCredentials.
	if _, err := svc.Authenticate(ctx, "nonexistent", "any-password", "ip:9.9.9.9"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("missing user expected ErrInvalidCredentials, got %v", err)
	}

	// Rate limit enforcement after 3 failed attempts.
	for i := 0; i < 3; i++ {
		if _, err := svc.Authenticate(ctx, "alice", "wrong-password", "ip:5.5.5.5"); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("attempt %d expected ErrInvalidCredentials, got %v", i+1, err)
		}
	}
	if _, err := svc.Authenticate(ctx, "alice", "AliceSecretPassword99", "ip:5.5.5.5"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("4th attempt expected ErrRateLimited, got %v", err)
	}

	// Disabled user rejection (wrong password still returns ErrInvalidCredentials to avoid enumeration).
	disabledHash, err := HashPassword("UserPass1234")
	if err != nil {
		t.Fatalf("HashPassword failed: %v", err)
	}
	disabledUser := &storage.User{
		Username:     "bob",
		DisplayName:  "Bob",
		PasswordHash: disabledHash,
		Role:         "user",
		Enabled:      false,
	}
	if err := store.CreateUser(ctx, disabledUser); err != nil {
		t.Fatalf("CreateUser(disabled) failed: %v", err)
	}
	if _, err := svc.Authenticate(ctx, "bob", "wrong", "ip:disabled-wrong"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("disabled user wrong password expected ErrInvalidCredentials, got %v", err)
	}
	if _, err := svc.Authenticate(ctx, "bob", "UserPass1234", "ip:disabled-right"); !errors.Is(err, ErrUserDisabled) {
		t.Fatalf("disabled user right password expected ErrUserDisabled, got %v", err)
	}

	// Expired user rejection.
	past := time.Now().UTC().Add(-1 * time.Hour)
	expiredUser := &storage.User{
		Username:     "charlie",
		DisplayName:  "Charlie",
		PasswordHash: disabledHash,
		Role:         "user",
		Enabled:      true,
		ExpiresAt:    &past,
	}
	if err := store.CreateUser(ctx, expiredUser); err != nil {
		t.Fatalf("CreateUser(expired) failed: %v", err)
	}
	if _, err := svc.Authenticate(ctx, "charlie", "wrong", "ip:expired-wrong"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("expired user wrong password expected ErrInvalidCredentials, got %v", err)
	}
	if _, err := svc.Authenticate(ctx, "charlie", "UserPass1234", "ip:expired-right"); !errors.Is(err, ErrUserExpired) {
		t.Fatalf("expired user right password expected ErrUserExpired, got %v", err)
	}

	// Future expiry user succeeds.
	future := time.Now().UTC().Add(24 * time.Hour)
	activeUser := &storage.User{
		Username:     "dana",
		DisplayName:  "Dana",
		PasswordHash: disabledHash,
		Role:         "user",
		Enabled:      true,
		ExpiresAt:    &future,
	}
	if err := store.CreateUser(ctx, activeUser); err != nil {
		t.Fatalf("CreateUser(active) failed: %v", err)
	}
	if got, err := svc.Authenticate(ctx, "dana", "UserPass1234", "ip:dana"); err != nil || got.ID != activeUser.ID {
		t.Fatalf("active future-expiry user login failed: user=%+v err=%v", got, err)
	}
}

func TestTokenIssueValidateRevokeAndRejections(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)

	secCfg := config.SecurityConfig{
		LoginRateLimitPerMin: 10,
		WebTokenTTL:          3 * time.Hour,
		EmbyTokenTTL:         48 * time.Hour,
	}
	svc, err := NewService(store, secCfg)
	if err != nil {
		t.Fatalf("NewService failed: %v", err)
	}

	admin, err := svc.CreateAdminCLI(ctx, "tokenadmin", "Token Admin", "TokenAdminPassword123!")
	if err != nil {
		t.Fatalf("CreateAdminCLI failed: %v", err)
	}

	// Unsupported token type rejected.
	if _, _, err := svc.IssueToken(ctx, admin.ID, nil, "invalid", "bad"); err == nil {
		t.Fatalf("expected error for unsupported token type")
	}

	// Issue web token & verify TTL.
	beforeWeb := time.Now().UTC()
	webRaw, webTok, err := svc.IssueToken(ctx, admin.ID, nil, "web", "browser")
	if err != nil {
		t.Fatalf("IssueToken(web) failed: %v", err)
	}
	if webTok.ExpiresAt == nil {
		t.Fatalf("expected non-nil ExpiresAt on web token")
	}
	webTTL := webTok.ExpiresAt.Sub(beforeWeb)
	if webTTL < 2*time.Hour+59*time.Minute || webTTL > 3*time.Hour+1*time.Minute {
		t.Fatalf("unexpected web token TTL: %v", webTTL)
	}

	// Issue emby token & verify TTL.
	beforeEmby := time.Now().UTC()
	embyRaw, embyTok, err := svc.IssueToken(ctx, admin.ID, nil, "emby", "infuse")
	if err != nil {
		t.Fatalf("IssueToken(emby) failed: %v", err)
	}
	if embyTok.ExpiresAt == nil {
		t.Fatalf("expected non-nil ExpiresAt on emby token")
	}
	embyTTL := embyTok.ExpiresAt.Sub(beforeEmby)
	if embyTTL < 47*time.Hour+59*time.Minute || embyTTL > 48*time.Hour+1*time.Minute {
		t.Fatalf("unexpected emby token TTL: %v", embyTTL)
	}

	// Validate active token.
	gotTok, gotUser, err := svc.ValidateToken(ctx, webRaw)
	if err != nil {
		t.Fatalf("ValidateToken(web) failed: %v", err)
	}
	if gotTok.ID != webTok.ID || gotUser.ID != admin.ID {
		t.Fatalf("ValidateToken returned unexpected tok=%+v user=%+v", gotTok, gotUser)
	}

	// Empty or unknown token rejected with ErrInvalidToken.
	if _, _, err := svc.ValidateToken(ctx, ""); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("empty token expected ErrInvalidToken, got %v", err)
	}
	if _, _, err := svc.ValidateToken(ctx, strings.Repeat("a", 64)); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("unknown token expected ErrInvalidToken, got %v", err)
	}

	// Verify last_used_at touch when token was last used > 1 minute ago.
	staleTime := time.Now().UTC().Add(-5 * time.Minute)
	if _, err := store.Writer().ExecContext(ctx, `UPDATE user_tokens SET last_used_at = ? WHERE id = ?`, staleTime, webTok.ID); err != nil {
		t.Fatalf("backdate last_used_at failed: %v", err)
	}
	touchedTok, _, err := svc.ValidateToken(ctx, webRaw)
	if err != nil {
		t.Fatalf("ValidateToken after stale last_used_at failed: %v", err)
	}
	if touchedTok.LastUsedAt == nil || !touchedTok.LastUsedAt.After(staleTime.Add(4*time.Minute)) {
		t.Fatalf("expected last_used_at to be updated, got %v (stale was %v)", touchedTok.LastUsedAt, staleTime)
	}

	// Revoke token and verify immediate rejection.
	if err := svc.RevokeToken(ctx, webRaw); err != nil {
		t.Fatalf("RevokeToken failed: %v", err)
	}
	// Second revoke is idempotent.
	if err := svc.RevokeToken(ctx, webRaw); err != nil {
		t.Fatalf("idempotent RevokeToken failed: %v", err)
	}
	if _, _, err := svc.ValidateToken(ctx, webRaw); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("revoked token expected ErrInvalidToken, got %v", err)
	}

	// Expired token rejection.
	expiredAt := time.Now().UTC().Add(-1 * time.Minute)
	if _, err := store.Writer().ExecContext(ctx, `UPDATE user_tokens SET expires_at = ? WHERE id = ?`, expiredAt, embyTok.ID); err != nil {
		t.Fatalf("expire emby token failed: %v", err)
	}
	if _, _, err := svc.ValidateToken(ctx, embyRaw); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("expired token expected ErrInvalidToken, got %v", err)
	}

	// Disabled user token rejection.
	activeRaw, _, err := svc.IssueToken(ctx, admin.ID, nil, "web", "browser-2")
	if err != nil {
		t.Fatalf("IssueToken(web-2) failed: %v", err)
	}
	admin.Enabled = false
	if err := store.UpdateUser(ctx, admin); err != nil {
		t.Fatalf("disable user failed: %v", err)
	}
	if _, _, err := svc.ValidateToken(ctx, activeRaw); !errors.Is(err, ErrUserDisabled) {
		t.Fatalf("disabled user token expected ErrUserDisabled, got %v", err)
	}

	// Re-enable but expire user -> ErrUserExpired.
	past := time.Now().UTC().Add(-10 * time.Minute)
	admin.Enabled = true
	admin.ExpiresAt = &past
	if err := store.UpdateUser(ctx, admin); err != nil {
		t.Fatalf("expire user failed: %v", err)
	}
	if _, _, err := svc.ValidateToken(ctx, activeRaw); !errors.Is(err, ErrUserExpired) {
		t.Fatalf("expired user token expected ErrUserExpired, got %v", err)
	}
}
