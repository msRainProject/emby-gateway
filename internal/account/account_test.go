package account

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"relay/internal/storage"
	"relay/migrations"
)

func openTestStore(t *testing.T) *storage.Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "relay-account-test.db")
	store, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Migrate(context.Background(), migrations.FS); err != nil {
		t.Fatalf("store.Migrate: %v", err)
	}
	return store
}

func newTestCipher(t *testing.T) *Cipher {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	c, err := NewCipher(key)
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	return c
}

func createTestUpstream(t *testing.T, store *storage.Store, name string) *storage.Upstream {
	t.Helper()
	up := &storage.Upstream{
		Name:    name,
		BaseURL: "https://emby.example.com",
		Enabled: true,
	}
	if err := store.CreateUpstream(context.Background(), up); err != nil {
		t.Fatalf("CreateUpstream: %v", err)
	}
	return up
}

func TestCipherRoundtripAndUniqueNonces(t *testing.T) {
	for _, badLen := range []int{0, 16, 31, 33} {
		if _, err := NewCipher(make([]byte, badLen)); err == nil {
			t.Fatalf("expected error for key length %d", badLen)
		}
	}

	c := newTestCipher(t)

	// Empty plaintext stays empty.
	emptyEnc, err := c.Encrypt("")
	if err != nil || emptyEnc != "" {
		t.Fatalf("Encrypt empty = (%q, %v), want (\"\", nil)", emptyEnc, err)
	}
	emptyDec, err := c.Decrypt("")
	if err != nil || emptyDec != "" {
		t.Fatalf("Decrypt empty = (%q, %v), want (\"\", nil)", emptyDec, err)
	}

	secret := "p@ssw0rd-with-unicode-密码-and-spaces "
	ct1, err := c.Encrypt(secret)
	if err != nil {
		t.Fatalf("Encrypt #1: %v", err)
	}
	ct2, err := c.Encrypt(secret)
	if err != nil {
		t.Fatalf("Encrypt #2: %v", err)
	}

	if !strings.HasPrefix(ct1, "v1:") || !strings.HasPrefix(ct2, "v1:") {
		t.Fatalf("expected v1: prefix, got %q and %q", ct1, ct2)
	}
	if ct1 == ct2 {
		t.Fatalf("expected unique nonces for identical plaintext, got identical ciphertext %q", ct1)
	}
	if strings.Contains(ct1, secret) || strings.Contains(ct2, secret) {
		t.Fatalf("ciphertext must not contain plaintext")
	}

	p1, err := c.Decrypt(ct1)
	if err != nil || p1 != secret {
		t.Fatalf("Decrypt #1 = (%q, %v), want %q", p1, err, secret)
	}
	p2, err := c.Decrypt(ct2)
	if err != nil || p2 != secret {
		t.Fatalf("Decrypt #2 = (%q, %v), want %q", p2, err, secret)
	}
}

func TestCipherTamperAndWrongKeyRejection(t *testing.T) {
	c1 := newTestCipher(t)
	c2 := newTestCipher(t)

	ct, err := c1.Encrypt("top-secret-token-value")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}

	// Wrong key must fail.
	if _, err := c2.Decrypt(ct); err == nil {
		t.Fatalf("expected decrypt with wrong key to fail")
	}

	// Flip a byte in the ciphertext payload.
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(ct, "v1:"))
	if err != nil {
		t.Fatalf("DecodeString: %v", err)
	}
	tamperedRaw := append([]byte(nil), raw...)
	tamperedRaw[len(tamperedRaw)-1] ^= 0x01
	tampered := "v1:" + base64.StdEncoding.EncodeToString(tamperedRaw)
	if _, err := c1.Decrypt(tampered); err == nil {
		t.Fatalf("expected tampered ciphertext to be rejected")
	}

	// Flip a byte in the nonce.
	tamperedNonce := append([]byte(nil), raw...)
	tamperedNonce[0] ^= 0x80
	if _, err := c1.Decrypt("v1:" + base64.StdEncoding.EncodeToString(tamperedNonce)); err == nil {
		t.Fatalf("expected tampered nonce to be rejected")
	}

	// Malformed formats must fail.
	for _, bad := range []string{
		"plaintext-without-prefix",
		"v2:abcd",
		"v1:%%%not-base64%%%",
		"v1:" + base64.StdEncoding.EncodeToString([]byte("short")),
	} {
		if _, err := c1.Decrypt(bad); err == nil {
			t.Fatalf("expected Decrypt(%q) to fail", bad)
		}
	}
}

func TestServiceCreateAccountEncryptsAtRest(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	cipher := newTestCipher(t)
	svc := NewService(store, cipher)

	up := createTestUpstream(t, store, "upstream-alpha")
	acc := &storage.UpstreamAccount{
		UpstreamID:       up.ID,
		Label:            "Alice Upstream Account",
		AuthMode:         "user_binding",
		UpstreamUsername: "alice_emby",
		Enabled:          true,
	}

	const (
		plainPass  = "Sup3rS3cretPassword!"
		plainToken = "emby_access_token_9876543210"
	)
	if err := svc.CreateAccount(ctx, acc, plainPass, plainToken); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	if acc.ID == "" {
		t.Fatalf("expected account ID to be assigned")
	}

	// Inspect SQLite directly to prove no plaintext is stored at rest.
	var storedPw, storedTok string
	err := store.Reader().QueryRowContext(ctx,
		`SELECT encrypted_password, encrypted_access_token FROM upstream_credentials WHERE upstream_account_id = ?`,
		acc.ID,
	).Scan(&storedPw, &storedTok)
	if err != nil {
		t.Fatalf("query raw upstream_credentials: %v", err)
	}
	if !strings.HasPrefix(storedPw, "v1:") || storedPw == plainPass || strings.Contains(storedPw, plainPass) {
		t.Fatalf("password in sqlite is not properly encrypted: %q", storedPw)
	}
	if !strings.HasPrefix(storedTok, "v1:") || storedTok == plainToken || strings.Contains(storedTok, plainToken) {
		t.Fatalf("access token in sqlite is not properly encrypted: %q", storedTok)
	}

	gotAcc, creds, err := svc.GetAccountCredentials(ctx, acc.ID)
	if err != nil {
		t.Fatalf("GetAccountCredentials: %v", err)
	}
	if gotAcc.ID != acc.ID || gotAcc.UpstreamUsername != "alice_emby" {
		t.Fatalf("unexpected account returned: %+v", gotAcc)
	}
	if creds.Password != plainPass || creds.AccessToken != plainToken {
		t.Fatalf("decrypted creds mismatch: got (%q, %q)", creds.Password, creds.AccessToken)
	}

	// DecryptedCredentials must never leak via JSON marshaling.
	marshaled, err := json.Marshal(creds)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if string(marshaled) != "{}" {
		t.Fatalf("DecryptedCredentials leaked into JSON: %s", string(marshaled))
	}

	hasPw, hasTok, err := svc.CredentialFlags(ctx, acc.ID)
	if err != nil {
		t.Fatalf("CredentialFlags: %v", err)
	}
	if !hasPw || !hasTok {
		t.Fatalf("CredentialFlags = (%v, %v), want (true, true)", hasPw, hasTok)
	}
}

func TestServiceUpdateCredentialsPartialAndEncrypted(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	svc := NewService(store, newTestCipher(t))

	up := createTestUpstream(t, store, "upstream-beta")
	acc := &storage.UpstreamAccount{
		UpstreamID:       up.ID,
		Label:            "Password Only Account",
		UpstreamUsername: "bob_emby",
		Enabled:          true,
	}
	if err := svc.CreateAccount(ctx, acc, "initial-pass", ""); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	hasPw, hasTok, err := svc.CredentialFlags(ctx, acc.ID)
	if err != nil {
		t.Fatalf("CredentialFlags: %v", err)
	}
	if !hasPw || hasTok {
		t.Fatalf("CredentialFlags = (%v, %v), want (true, false)", hasPw, hasTok)
	}

	// Update only token; password must be preserved.
	if err := svc.UpdateCredentials(ctx, acc.ID, "", "token-v1"); err != nil {
		t.Fatalf("UpdateCredentials(token): %v", err)
	}
	_, creds, err := svc.GetAccountCredentials(ctx, acc.ID)
	if err != nil {
		t.Fatalf("GetAccountCredentials: %v", err)
	}
	if creds.Password != "initial-pass" || creds.AccessToken != "token-v1" {
		t.Fatalf("after token update got (%q, %q), want (initial-pass, token-v1)", creds.Password, creds.AccessToken)
	}

	var firstEncPw string
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT encrypted_password FROM upstream_credentials WHERE upstream_account_id = ?`, acc.ID,
	).Scan(&firstEncPw); err != nil {
		t.Fatalf("read first encrypted_password: %v", err)
	}

	// Rotate password only; token must be preserved and ciphertext must change.
	if err := svc.UpdateCredentials(ctx, acc.ID, "rotated-pass", ""); err != nil {
		t.Fatalf("UpdateCredentials(password): %v", err)
	}
	var rotatedEncPw, encTok string
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT encrypted_password, encrypted_access_token FROM upstream_credentials WHERE upstream_account_id = ?`, acc.ID,
	).Scan(&rotatedEncPw, &encTok); err != nil {
		t.Fatalf("read rotated credentials: %v", err)
	}
	if rotatedEncPw == firstEncPw || strings.Contains(rotatedEncPw, "rotated-pass") || !strings.HasPrefix(rotatedEncPw, "v1:") {
		t.Fatalf("rotated password was not re-encrypted properly: %q", rotatedEncPw)
	}
	if strings.Contains(encTok, "token-v1") || !strings.HasPrefix(encTok, "v1:") {
		t.Fatalf("token in sqlite is not encrypted: %q", encTok)
	}

	_, creds, err = svc.GetAccountCredentials(ctx, acc.ID)
	if err != nil {
		t.Fatalf("GetAccountCredentials after rotate: %v", err)
	}
	if creds.Password != "rotated-pass" || creds.AccessToken != "token-v1" {
		t.Fatalf("after password rotate got (%q, %q), want (rotated-pass, token-v1)", creds.Password, creds.AccessToken)
	}
}

func TestServiceSaveAuthResult(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	svc := NewService(store, newTestCipher(t))

	up := createTestUpstream(t, store, "upstream-gamma")
	acc := &storage.UpstreamAccount{
		UpstreamID:       up.ID,
		Label:            "Auth Result Account",
		UpstreamUsername: "carol_emby",
		Enabled:          true,
	}
	if err := svc.CreateAccount(ctx, acc, "carol-pass", ""); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	// Save successful upstream auth with a fresh access token.
	if err := svc.SaveAuthResult(ctx, acc.ID, "upstream-uid-777", "active", "", "fresh-live-token"); err != nil {
		t.Fatalf("SaveAuthResult(success): %v", err)
	}

	var storedTok string
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT encrypted_access_token FROM upstream_credentials WHERE upstream_account_id = ?`, acc.ID,
	).Scan(&storedTok); err != nil {
		t.Fatalf("query stored token: %v", err)
	}
	if !strings.HasPrefix(storedTok, "v1:") || strings.Contains(storedTok, "fresh-live-token") {
		t.Fatalf("SaveAuthResult wrote unencrypted token: %q", storedTok)
	}

	gotAcc, creds, err := svc.GetAccountCredentials(ctx, acc.ID)
	if err != nil {
		t.Fatalf("GetAccountCredentials: %v", err)
	}
	if gotAcc.UpstreamUserID != "upstream-uid-777" || gotAcc.Status != "active" || gotAcc.LastError != "" || gotAcc.LastAuthAt == nil {
		t.Fatalf("unexpected account auth metadata: %+v", gotAcc)
	}
	if creds.Password != "carol-pass" || creds.AccessToken != "fresh-live-token" {
		t.Fatalf("unexpected creds: %+v", creds)
	}

	// Save failed auth without clearing the previously stored token or upstream_user_id.
	if err := svc.SaveAuthResult(ctx, acc.ID, "", "auth_failed", "401 unauthorized", ""); err != nil {
		t.Fatalf("SaveAuthResult(failure): %v", err)
	}
	gotAcc, creds, err = svc.GetAccountCredentials(ctx, acc.ID)
	if err != nil {
		t.Fatalf("GetAccountCredentials after failure: %v", err)
	}
	if gotAcc.Status != "auth_failed" || gotAcc.LastError != "401 unauthorized" || gotAcc.UpstreamUserID != "upstream-uid-777" {
		t.Fatalf("unexpected failed account metadata: %+v", gotAcc)
	}
	if creds.Password != "carol-pass" || creds.AccessToken != "fresh-live-token" {
		t.Fatalf("expected existing credentials to remain intact after auth error, got %+v", creds)
	}
}

func TestServiceTamperWrongKeyAndErrors(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	c1 := newTestCipher(t)
	c2 := newTestCipher(t)
	svc1 := NewService(store, c1)
	svc2 := NewService(store, c2)

	up := createTestUpstream(t, store, "upstream-delta")
	acc := &storage.UpstreamAccount{
		UpstreamID:       up.ID,
		Label:            "Tamper Test",
		UpstreamUsername: "dave_emby",
		Enabled:          true,
	}
	if err := svc1.CreateAccount(ctx, acc, "pass-123", "tok-456"); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	// Wrong master key must fail decryption without returning partial credentials.
	if _, creds, err := svc2.GetAccountCredentials(ctx, acc.ID); err == nil {
		t.Fatalf("expected wrong master key to fail")
	} else if creds.Password != "" || creds.AccessToken != "" {
		t.Fatalf("must not return partial credentials on error: %+v", creds)
	}

	// Tampering with stored ciphertext in SQLite must fail decryption.
	if _, err := store.Writer().ExecContext(ctx,
		`UPDATE upstream_credentials SET encrypted_access_token = 'v1:AAAAAAAAAAAAAAAAAAAAAAAAAAAA' WHERE upstream_account_id = ?`,
		acc.ID,
	); err != nil {
		t.Fatalf("tamper sqlite row: %v", err)
	}
	if _, creds, err := svc1.GetAccountCredentials(ctx, acc.ID); err == nil {
		t.Fatalf("expected tampered db ciphertext to fail decryption")
	} else if creds.Password != "" || creds.AccessToken != "" {
		t.Fatalf("must not return partial password when token decryption fails: %+v", creds)
	}

	// Non-existent account returns storage.ErrNotFound.
	if _, _, err := svc1.GetAccountCredentials(ctx, "does-not-exist"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("GetAccountCredentials missing err = %v, want storage.ErrNotFound", err)
	}
	if _, _, err := svc1.CredentialFlags(ctx, "does-not-exist"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("CredentialFlags missing err = %v, want storage.ErrNotFound", err)
	}

	// Defensive nil checks.
	unconfigured := NewService(store, nil)
	if err := unconfigured.CreateAccount(ctx, acc, "p", "t"); err == nil {
		t.Fatalf("expected error with nil cipher")
	}
	if _, err := unconfigured.DecryptCredentials(storage.UpstreamCredential{EncryptedPassword: "v1:abc"}); err == nil {
		t.Fatalf("expected DecryptCredentials error with nil cipher")
	}
}
