package device

import (
	"context"
	"encoding/hex"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"relay/internal/storage"
	"relay/migrations"
)

func openTestStore(t *testing.T) *storage.Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "relay-device-test.db")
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

func createTestUser(t *testing.T, store *storage.Store, username string) *storage.User {
	t.Helper()
	u := &storage.User{
		Username:     username,
		DisplayName:  username,
		PasswordHash: "argon2id-test-hash",
		Role:         "user",
		Enabled:      true,
		MaxDevices:   10,
	}
	if err := store.CreateUser(context.Background(), u); err != nil {
		t.Fatalf("CreateUser(%s): %v", username, err)
	}
	return u
}

func createTestUpstreamAndAccount(t *testing.T, store *storage.Store, name, clientIdentityJSON, authMode string, ownerUserID *string) (*storage.Upstream, *storage.UpstreamAccount) {
	t.Helper()
	up := &storage.Upstream{
		Name:               name,
		BaseURL:            "https://emby.example.com",
		Enabled:            true,
		ClientIdentityJSON: clientIdentityJSON,
	}
	if err := store.CreateUpstream(context.Background(), up); err != nil {
		t.Fatalf("CreateUpstream(%s): %v", name, err)
	}
	acc := &storage.UpstreamAccount{
		UpstreamID:       up.ID,
		Label:            name + "-account",
		AuthMode:         authMode,
		OwnerUserID:      ownerUserID,
		UpstreamUsername: "upstream-user",
		Enabled:          true,
	}
	if err := store.CreateUpstreamAccount(context.Background(), acc, nil); err != nil {
		t.Fatalf("CreateUpstreamAccount(%s): %v", name, err)
	}
	return up, acc
}

func TestDeterministicUpstreamDeviceID(t *testing.T) {
	id1 := DeterministicUpstreamDeviceID("user-a", "client-dev-1", "acc-1")
	id1Repeat := DeterministicUpstreamDeviceID("user-a", "client-dev-1", "acc-1")
	idDiffUser := DeterministicUpstreamDeviceID("user-b", "client-dev-1", "acc-1")
	idDiffDev := DeterministicUpstreamDeviceID("user-a", "client-dev-2", "acc-1")
	idDiffAcc := DeterministicUpstreamDeviceID("user-a", "client-dev-1", "acc-2")

	if !strings.HasPrefix(id1, "relay-") {
		t.Fatalf("expected relay- prefix, got %q", id1)
	}
	hexPart := strings.TrimPrefix(id1, "relay-")
	if len(hexPart) != 24 {
		t.Fatalf("expected 24 hex chars after prefix, got %d (%q)", len(hexPart), hexPart)
	}
	if _, err := hex.DecodeString(hexPart); err != nil {
		t.Fatalf("expected valid hex suffix, got %q: %v", hexPart, err)
	}
	if id1 != id1Repeat {
		t.Fatalf("expected deterministic output, got %q != %q", id1, id1Repeat)
	}
	if id1 == idDiffUser {
		t.Fatalf("different users must not share upstream_device_id: %q", id1)
	}
	if id1 == idDiffDev {
		t.Fatalf("different devices of same user must not share upstream_device_id: %q", id1)
	}
	if id1 == idDiffAcc {
		t.Fatalf("different upstream accounts must not share upstream_device_id: %q", id1)
	}

	// Boundary-shift collision resistance.
	if DeterministicUpstreamDeviceID("ab", "c", "acc") == DeterministicUpstreamDeviceID("a", "bc", "acc") {
		t.Fatalf("boundary shift collision detected")
	}
	if DeterministicUpstreamDeviceID("u:1", "d", "a") == DeterministicUpstreamDeviceID("u", "1:d", "a") {
		t.Fatalf("delimiter collision detected")
	}
}

func TestRegisterOrUpdateSanitizationDefaultsAndBlocked(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	mgr := NewManager(store)
	alice := createTestUser(t, store, "alice")

	// Empty inputs receive safe defaults and a stable fallback ClientDeviceID.
	devEmpty, err := mgr.RegisterOrUpdate(ctx, alice.ID, ClientContext{
		RealIP:    "203.0.113.10",
		InboundIP: "127.0.0.1",
	})
	if err != nil {
		t.Fatalf("RegisterOrUpdate(empty): %v", err)
	}
	if devEmpty.DeviceName != "Unknown Device" {
		t.Fatalf("DeviceName = %q, want Unknown Device", devEmpty.DeviceName)
	}
	if devEmpty.ClientName != "Emby Client" {
		t.Fatalf("ClientName = %q, want Emby Client", devEmpty.ClientName)
	}
	if !strings.HasPrefix(devEmpty.ClientDeviceID, "fallback-") {
		t.Fatalf("expected fallback ClientDeviceID, got %q", devEmpty.ClientDeviceID)
	}

	// Control characters are stripped and reconnecting preserves existing names when omitted.
	devNamed, err := mgr.RegisterOrUpdate(ctx, alice.ID, ClientContext{
		ClientDeviceID: "infuse-atv-01",
		DeviceName:     "Living Room\r\nApple TV\x00",
		ClientName:     "Infuse\tPro",
		ClientVersion:  "7.8.2\n",
		UserAgent:      "Infuse/7.8.2\r\n",
		RealIP:         "198.51.100.5",
		InboundIP:      "10.0.0.2",
	})
	if err != nil {
		t.Fatalf("RegisterOrUpdate(named): %v", err)
	}
	if devNamed.DeviceName != "Living RoomApple TV" {
		t.Fatalf("sanitized DeviceName = %q", devNamed.DeviceName)
	}
	if devNamed.ClientName != "InfusePro" {
		t.Fatalf("sanitized ClientName = %q", devNamed.ClientName)
	}
	if devNamed.ClientVersion != "7.8.2" {
		t.Fatalf("sanitized ClientVersion = %q", devNamed.ClientVersion)
	}

	// Follow-up request omitting DeviceName/ClientName preserves previously registered names.
	devReconnected, err := mgr.RegisterOrUpdate(ctx, alice.ID, ClientContext{
		ClientDeviceID: "infuse-atv-01",
		RealIP:         "198.51.100.99",
		InboundIP:      "10.0.0.3",
	})
	if err != nil {
		t.Fatalf("RegisterOrUpdate(reconnect): %v", err)
	}
	if devReconnected.ID != devNamed.ID {
		t.Fatalf("reconnect created new device row: %q != %q", devReconnected.ID, devNamed.ID)
	}
	if devReconnected.DeviceName != "Living RoomApple TV" || devReconnected.ClientName != "InfusePro" {
		t.Fatalf("reconnect clobbered device/client names: (%q, %q)", devReconnected.DeviceName, devReconnected.ClientName)
	}
	if devReconnected.LastRealIP != "198.51.100.99" {
		t.Fatalf("LastRealIP = %q, want 198.51.100.99", devReconnected.LastRealIP)
	}

	// Blocking a device rejects both RegisterOrUpdate and EnsureUpstreamIdentity.
	if err := store.SetDeviceBlocked(ctx, devNamed.ID, true); err != nil {
		t.Fatalf("SetDeviceBlocked: %v", err)
	}
	if _, err := mgr.RegisterOrUpdate(ctx, alice.ID, ClientContext{
		ClientDeviceID: "infuse-atv-01",
		DeviceName:     "Spoofed Rename",
		ClientName:     "Infuse",
	}); !errors.Is(err, ErrDeviceBlocked) {
		t.Fatalf("blocked RegisterOrUpdate err = %v, want ErrDeviceBlocked", err)
	}

	// Verify blocked device was not allowed to overwrite its stored DeviceName.
	reloaded, err := store.GetDeviceByID(ctx, devNamed.ID)
	if err != nil {
		t.Fatalf("GetDeviceByID: %v", err)
	}
	if reloaded.DeviceName != "Living RoomApple TV" || !reloaded.IsBlocked {
		t.Fatalf("blocked device unexpectedly mutated: %+v", reloaded)
	}

	up, acc := createTestUpstreamAndAccount(t, store, "up-block", "{}", "authorized_shared", nil)
	if _, err := mgr.EnsureUpstreamIdentity(ctx, reloaded, up, acc); !errors.Is(err, ErrDeviceBlocked) {
		t.Fatalf("blocked EnsureUpstreamIdentity err = %v, want ErrDeviceBlocked", err)
	}
	// Even a stale in-memory Device snapshot (IsBlocked=false) is rejected once blocked in DB.
	if _, err := mgr.EnsureUpstreamIdentity(ctx, devNamed, up, acc); !errors.Is(err, ErrDeviceBlocked) {
		t.Fatalf("stale snapshot blocked EnsureUpstreamIdentity err = %v, want ErrDeviceBlocked", err)
	}
}

func TestUpstreamIdentityIsolationAndStability(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	mgr := NewManager(store)

	alice := createTestUser(t, store, "alice")
	bob := createTestUser(t, store, "bob")

	up, sharedAcc := createTestUpstreamAndAccount(t, store, "shared-up", "{}", "authorized_shared", nil)

	const sharedClientDeviceID = "same-infuse-device-uuid"

	// Two different users with the EXACT SAME ClientDeviceID.
	aliceDev1, err := mgr.RegisterOrUpdate(ctx, alice.ID, ClientContext{
		ClientDeviceID: sharedClientDeviceID,
		DeviceName:     "Apple TV",
		ClientName:     "Infuse",
		ClientVersion:  "7.8",
	})
	if err != nil {
		t.Fatalf("RegisterOrUpdate(alice dev1): %v", err)
	}
	bobDev1, err := mgr.RegisterOrUpdate(ctx, bob.ID, ClientContext{
		ClientDeviceID: sharedClientDeviceID,
		DeviceName:     "Apple TV",
		ClientName:     "Infuse",
		ClientVersion:  "7.8",
	})
	if err != nil {
		t.Fatalf("RegisterOrUpdate(bob dev1): %v", err)
	}
	if aliceDev1.ID == bobDev1.ID {
		t.Fatalf("different users must get separate device rows")
	}

	aliceAuth1, err := mgr.EnsureUpstreamIdentity(ctx, aliceDev1, up, sharedAcc)
	if err != nil {
		t.Fatalf("EnsureUpstreamIdentity(alice dev1): %v", err)
	}
	bobAuth1, err := mgr.EnsureUpstreamIdentity(ctx, bobDev1, up, sharedAcc)
	if err != nil {
		t.Fatalf("EnsureUpstreamIdentity(bob dev1): %v", err)
	}
	if aliceAuth1.UpstreamDeviceID == bobAuth1.UpstreamDeviceID {
		t.Fatalf("different users with identical ClientDeviceID got same upstream_device_id: %q", aliceAuth1.UpstreamDeviceID)
	}

	// Same user with two different devices must get distinct upstream_device_ids (no collapsing).
	aliceDev2, err := mgr.RegisterOrUpdate(ctx, alice.ID, ClientContext{
		ClientDeviceID: "alice-iphone-uuid",
		DeviceName:     "Alice iPhone",
		ClientName:     "SenPlayer",
		ClientVersion:  "4.2",
	})
	if err != nil {
		t.Fatalf("RegisterOrUpdate(alice dev2): %v", err)
	}
	aliceAuth2, err := mgr.EnsureUpstreamIdentity(ctx, aliceDev2, up, sharedAcc)
	if err != nil {
		t.Fatalf("EnsureUpstreamIdentity(alice dev2): %v", err)
	}
	if aliceAuth1.UpstreamDeviceID == aliceAuth2.UpstreamDeviceID {
		t.Fatalf("two devices of same user collapsed into identical upstream_device_id: %q", aliceAuth1.UpstreamDeviceID)
	}

	// Same device reconnecting gets the EXACT SAME stable upstream_device_id.
	aliceDev1Again, err := mgr.RegisterOrUpdate(ctx, alice.ID, ClientContext{
		ClientDeviceID: sharedClientDeviceID,
		DeviceName:     "Apple TV",
		ClientName:     "Infuse",
		ClientVersion:  "7.8.1",
	})
	if err != nil {
		t.Fatalf("RegisterOrUpdate(alice dev1 reconnect): %v", err)
	}
	aliceAuth1Again, err := mgr.EnsureUpstreamIdentity(ctx, aliceDev1Again, up, sharedAcc)
	if err != nil {
		t.Fatalf("EnsureUpstreamIdentity(alice dev1 reconnect): %v", err)
	}
	if aliceAuth1Again.ID != aliceAuth1.ID || aliceAuth1Again.UpstreamDeviceID != aliceAuth1.UpstreamDeviceID {
		t.Fatalf("reconnecting device did not retain stable upstream_device_id: got (%q, %q), want (%q, %q)",
			aliceAuth1Again.ID, aliceAuth1Again.UpstreamDeviceID, aliceAuth1.ID, aliceAuth1.UpstreamDeviceID)
	}

	// Personal upstream account owned by Alice rejects Bob's device.
	alicePersonalUp, alicePersonalAcc := createTestUpstreamAndAccount(t, store, "alice-personal", "{}", "personal", &alice.ID)
	if _, err := mgr.EnsureUpstreamIdentity(ctx, bobDev1, alicePersonalUp, alicePersonalAcc); !errors.Is(err, ErrDeviceUnauthorized) {
		t.Fatalf("cross-user personal account err = %v, want ErrDeviceUnauthorized", err)
	}
	if auth, err := mgr.EnsureUpstreamIdentity(ctx, aliceDev1, alicePersonalUp, alicePersonalAcc); err != nil {
		t.Fatalf("owner EnsureUpstreamIdentity on personal account failed: %v", err)
	} else if auth.UpstreamDeviceID == aliceAuth1.UpstreamDeviceID {
		t.Fatalf("same device across two different upstream accounts should get distinct upstream_device_id")
	}
}

func TestClientIdentityJSONConfig(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	mgr := NewManager(store)
	alice := createTestUser(t, store, "alice")

	dev1, err := mgr.RegisterOrUpdate(ctx, alice.ID, ClientContext{
		ClientDeviceID: "dev-1",
		DeviceName:     "Alice Private iPhone",
		ClientName:     "Infuse",
		ClientVersion:  "7.8.1",
	})
	if err != nil {
		t.Fatalf("RegisterOrUpdate(dev1): %v", err)
	}
	dev2, err := mgr.RegisterOrUpdate(ctx, alice.ID, ClientContext{
		ClientDeviceID: "dev-2",
		DeviceName:     "Alice Private iPad",
		ClientName:     "Infuse",
		ClientVersion:  "",
	})
	if err != nil {
		t.Fatalf("RegisterOrUpdate(dev2): %v", err)
	}

	// Passthrough enabled + slash prefix.
	upPass, accPass := createTestUpstreamAndAccount(t, store, "up-pass",
		`{"client_name_prefix":"Relay/","allow_device_name_passthrough":true}`, "user_binding", &alice.ID)
	authPass, err := mgr.EnsureUpstreamIdentity(ctx, dev1, upPass, accPass)
	if err != nil {
		t.Fatalf("EnsureUpstreamIdentity(passthrough): %v", err)
	}
	if authPass.UpstreamClientName != "Relay/Infuse" {
		t.Fatalf("UpstreamClientName = %q, want Relay/Infuse", authPass.UpstreamClientName)
	}
	if authPass.UpstreamDeviceName != "Alice Private iPhone" {
		t.Fatalf("UpstreamDeviceName = %q, want Alice Private iPhone", authPass.UpstreamDeviceName)
	}
	if authPass.UpstreamClientVersion != "7.8.1" {
		t.Fatalf("UpstreamClientVersion = %q, want 7.8.1", authPass.UpstreamClientVersion)
	}

	// Passthrough disabled + plain prefix: raw device name hidden, yet devices stay distinct.
	upMasked, accMasked := createTestUpstreamAndAccount(t, store, "up-masked",
		`{"client_name_prefix":"Relay","allow_device_name_passthrough":false}`, "user_binding", &alice.ID)
	authMasked1, err := mgr.EnsureUpstreamIdentity(ctx, dev1, upMasked, accMasked)
	if err != nil {
		t.Fatalf("EnsureUpstreamIdentity(masked 1): %v", err)
	}
	authMasked2, err := mgr.EnsureUpstreamIdentity(ctx, dev2, upMasked, accMasked)
	if err != nil {
		t.Fatalf("EnsureUpstreamIdentity(masked 2): %v", err)
	}
	if authMasked1.UpstreamClientName != "Relay Infuse" {
		t.Fatalf("UpstreamClientName = %q, want Relay Infuse", authMasked1.UpstreamClientName)
	}
	if strings.Contains(authMasked1.UpstreamDeviceName, "Alice") || !strings.HasPrefix(authMasked1.UpstreamDeviceName, "Relay Device ") {
		t.Fatalf("masked UpstreamDeviceName leaked or wrong format: %q", authMasked1.UpstreamDeviceName)
	}
	if authMasked1.UpstreamDeviceName == authMasked2.UpstreamDeviceName {
		t.Fatalf("masked devices must stay distinct: %q", authMasked1.UpstreamDeviceName)
	}
	if authMasked1.UpstreamDeviceID == authMasked2.UpstreamDeviceID {
		t.Fatalf("masked devices must have distinct upstream_device_id: %q", authMasked1.UpstreamDeviceID)
	}
	if authMasked2.UpstreamClientVersion != "1.0.0" {
		t.Fatalf("expected default client version 1.0.0 when empty, got %q", authMasked2.UpstreamClientVersion)
	}

	// Invalid ClientIdentityJSON safely falls back to defaults.
	upBadJSON, accBadJSON := createTestUpstreamAndAccount(t, store, "up-bad-json", `{not-valid-json`, "user_binding", &alice.ID)
	authBadJSON, err := mgr.EnsureUpstreamIdentity(ctx, dev1, upBadJSON, accBadJSON)
	if err != nil {
		t.Fatalf("EnsureUpstreamIdentity(bad json): %v", err)
	}
	if authBadJSON.UpstreamClientName != "Infuse" || authBadJSON.UpstreamDeviceName != "Alice Private iPhone" {
		t.Fatalf("unexpected fallback identity on malformed json: %+v", authBadJSON)
	}
}

func TestRecordAuthOutcomeAndRevokedPreservation(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	mgr := NewManager(store)

	alice := createTestUser(t, store, "alice")
	up, acc := createTestUpstreamAndAccount(t, store, "up-auth", "{}", "user_binding", &alice.ID)
	dev, err := mgr.RegisterOrUpdate(ctx, alice.ID, ClientContext{
		ClientDeviceID: "alice-vidhub",
		DeviceName:     "iPad Pro",
		ClientName:     "VidHub",
		ClientVersion:  "1.5",
	})
	if err != nil {
		t.Fatalf("RegisterOrUpdate: %v", err)
	}

	initial, err := mgr.EnsureUpstreamIdentity(ctx, dev, up, acc)
	if err != nil {
		t.Fatalf("EnsureUpstreamIdentity(initial): %v", err)
	}
	if initial.Status != StatusPending {
		t.Fatalf("initial status = %q, want pending", initial.Status)
	}

	// Mark authorized.
	authed, err := mgr.RecordAuthOutcome(ctx, dev, up, acc, StatusAuthorized, "")
	if err != nil {
		t.Fatalf("RecordAuthOutcome(authorized): %v", err)
	}
	if authed.Status != StatusAuthorized || authed.LastVerifiedAt == nil || authed.LastError != "" {
		t.Fatalf("unexpected authorized outcome: %+v", authed)
	}
	if authed.UpstreamDeviceID != initial.UpstreamDeviceID {
		t.Fatalf("UpstreamDeviceID changed on RecordAuthOutcome: %q != %q", authed.UpstreamDeviceID, initial.UpstreamDeviceID)
	}

	// Mark unauthorized with error.
	unauthed, err := mgr.RecordAuthOutcome(ctx, dev, up, acc, StatusUnauthorized, "upstream device quota reached")
	if err != nil {
		t.Fatalf("RecordAuthOutcome(unauthorized): %v", err)
	}
	if unauthed.Status != StatusUnauthorized || unauthed.LastError != "upstream device quota reached" || unauthed.LastVerifiedAt == nil {
		t.Fatalf("unexpected unauthorized outcome: %+v", unauthed)
	}

	// Mark revoked and verify EnsureUpstreamIdentity returns revoked row intact.
	revoked, err := mgr.RecordAuthOutcome(ctx, dev, up, acc, StatusRevoked, "revoked on upstream")
	if err != nil {
		t.Fatalf("RecordAuthOutcome(revoked): %v", err)
	}
	if revoked.Status != StatusRevoked || revoked.LastError != "revoked on upstream" {
		t.Fatalf("unexpected revoked outcome: %+v", revoked)
	}

	checked, err := mgr.EnsureUpstreamIdentity(ctx, dev, up, acc)
	if err != nil {
		t.Fatalf("EnsureUpstreamIdentity(after revoke): %v", err)
	}
	if checked.Status != StatusRevoked || checked.LastError != "revoked on upstream" {
		t.Fatalf("EnsureUpstreamIdentity did not preserve revoked state/error: %+v", checked)
	}

	// Invalid status must be rejected.
	if _, err := mgr.RecordAuthOutcome(ctx, dev, up, acc, "unknown_status", ""); err == nil {
		t.Fatalf("expected error for invalid status")
	}
}

func TestConcurrentEnsureUpstreamIdentity(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	mgr := NewManager(store)

	alice := createTestUser(t, store, "alice")
	up, acc := createTestUpstreamAndAccount(t, store, "up-concurrent", "{}", "user_binding", &alice.ID)

	const workers = 8
	var wg sync.WaitGroup
	ids := make([]string, workers)
	errs := make([]error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			dev, err := mgr.RegisterOrUpdate(ctx, alice.ID, ClientContext{
				ClientDeviceID: "concurrent-dev-1",
				DeviceName:     "Apple TV",
				ClientName:     "Infuse",
				ClientVersion:  "7.8",
				RealIP:         "203.0.113.55",
			})
			if err != nil {
				errs[idx] = err
				return
			}
			auth, err := mgr.EnsureUpstreamIdentity(ctx, dev, up, acc)
			if err != nil {
				errs[idx] = err
				return
			}
			ids[idx] = auth.UpstreamDeviceID
		}(i)
	}
	wg.Wait()

	want := DeterministicUpstreamDeviceID(alice.ID, "concurrent-dev-1", acc.ID)
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d error: %v", i, errs[i])
		}
		if ids[i] != want {
			t.Fatalf("worker %d upstream_device_id = %q, want %q", i, ids[i], want)
		}
	}
}
