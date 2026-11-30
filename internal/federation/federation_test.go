package federation

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"relay/internal/account"
	"relay/internal/cache"
	"relay/internal/clientip"
	"relay/internal/config"
	"relay/internal/device"
	"relay/internal/metadata"
	"relay/internal/proxy"
	"relay/internal/quota"
	"relay/internal/scheduler"
	"relay/internal/session"
	"relay/internal/storage"
	"relay/internal/transport"
	"relay/internal/upstream"
	"relay/migrations"
)

type testEnv struct {
	store    *storage.Store
	accounts *account.Service
	devices  *device.Manager
	upClient *upstream.Client
	mapper   *metadata.Mapper
	sessMgr  *session.Manager
	cache    *cache.Cache
	svc      *Service
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()

	dbPath := filepath.Join(t.TempDir(), "relay-test.db")
	store, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if err := store.Migrate(context.Background(), migrations.FS); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	masterKey := make([]byte, 32)
	if _, err := rand.Read(masterKey); err != nil {
		t.Fatalf("generate master key: %v", err)
	}
	cipher, err := account.NewCipher(masterKey)
	if err != nil {
		t.Fatalf("new cipher: %v", err)
	}

	accSvc := account.NewService(store, cipher)
	devMgr := device.NewManager(store)
	upClient := upstream.NewClient(slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(upClient.Close)
	mapper := metadata.NewMapper(store)
	qm := quota.NewManager(store, nil, 3*time.Minute)
	sessMgr := session.NewManager(store, qm)
	cacheStore := cache.New(30*time.Second, 512)

	svc := NewService(
		store,
		accSvc,
		devMgr,
		upClient,
		mapper,
		sessMgr,
		cacheStore,
		"relay-server-001",
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)

	return &testEnv{
		store:    store,
		accounts: accSvc,
		devices:  devMgr,
		upClient: upClient,
		mapper:   mapper,
		sessMgr:  sessMgr,
		cache:    cacheStore,
		svc:      svc,
	}
}

func (e *testEnv) createUserAndDevice(t *testing.T, username, clientDevID string) (*storage.User, *storage.Device) {
	t.Helper()
	ctx := context.Background()
	u := &storage.User{
		Username:              username,
		DisplayName:           username,
		PasswordHash:          "hashed-pw",
		Role:                  "user",
		Enabled:               true,
		MaxConcurrentSessions: 5,
		MaxDevices:            5,
	}
	if err := e.store.CreateUser(ctx, u); err != nil {
		t.Fatalf("create user %s: %v", username, err)
	}
	dev, err := e.devices.RegisterOrUpdate(ctx, u.ID, device.ClientContext{
		ClientDeviceID: clientDevID,
		DeviceName:     "Living Room Apple TV",
		ClientName:     "Infuse",
		ClientVersion:  "8.0",
		RealIP:         "203.0.113.10",
		InboundIP:      "10.0.0.2",
	})
	if err != nil {
		t.Fatalf("register device: %v", err)
	}
	return u, dev
}

func (e *testEnv) createAuthorizedUpstream(
	t *testing.T,
	user *storage.User,
	name, baseURL string,
	priority int,
	upUsername, plainPassword, plainToken, upUserID string,
) (*storage.Upstream, *storage.UpstreamAccount) {
	t.Helper()
	ctx := context.Background()

	up := &storage.Upstream{
		Name:                  name,
		BaseURL:               baseURL,
		Enabled:               true,
		Priority:              priority,
		AllowPrivateCIDRsJSON: `["127.0.0.1/32","::1/128"]`,
		MaxPlaybackSessions:   5,
	}
	if err := e.store.CreateUpstream(ctx, up); err != nil {
		t.Fatalf("create upstream %s: %v", name, err)
	}
	ownerID := user.ID
	acc := &storage.UpstreamAccount{
		UpstreamID:          up.ID,
		Label:               name + "-acct",
		AuthMode:            "user_binding",
		OwnerUserID:         &ownerID,
		UpstreamUserID:      upUserID,
		UpstreamUsername:    upUsername,
		Enabled:             true,
		MaxPlaybackSessions: 5,
		Status:              "active",
	}
	if err := e.accounts.CreateAccount(ctx, acc, plainPassword, plainToken); err != nil {
		t.Fatalf("create account: %v", err)
	}
	if err := e.store.UpsertUserPermission(ctx, &storage.UserPermission{
		UserID:            user.ID,
		UpstreamID:        up.ID,
		UpstreamAccountID: acc.ID,
		AccessMode:        "user_binding",
		CanPlayback:       true,
		Enabled:           true,
	}); err != nil {
		t.Fatalf("upsert user permission: %v", err)
	}
	return up, acc
}

func TestLazyLoginTokenEncryptionAndCaching(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	var authCalls atomic.Int32
	var viewsCalls atomic.Int32
	var seenAuthHeader string
	var mu sync.Mutex

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/emby/Users/AuthenticateByName":
			authCalls.Add(1)
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["Username"] != "emby_alice" || body["Pw"] != "secret-pw" {
				http.Error(w, `{"Message":"Invalid credentials"}`, http.StatusUnauthorized)
				return
			}
			mu.Lock()
			seenAuthHeader = r.Header.Get("X-Emby-Authorization")
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "fresh-upstream-token-123",
				"ServerId":    "upstream-srv-1",
				"User": map[string]any{
					"Id":   "up-uid-alice",
					"Name": "emby_alice",
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Users/up-uid-alice/Views":
			viewsCalls.Add(1)
			if r.Header.Get("X-Emby-Token") != "fresh-upstream-token-123" {
				http.Error(w, `{"Message":"Invalid token"}`, http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items": []map[string]any{
					{
						"Id":       "up-lib-movies",
						"Name":     "Movies",
						"Type":     "CollectionFolder",
						"Path":     "/mnt/upstream/secret/movies",
						"ServerId": "upstream-srv-1",
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	alice, dev := env.createUserAndDevice(t, "alice", "apple-tv-1")
	_, acc := env.createAuthorizedUpstream(t, alice, "EmbyPrimary", ts.URL, 10, "emby_alice", "secret-pw", "", "")

	ipInfo := clientip.Info{ClientRealIP: "203.0.113.10", RelayInboundIP: "10.0.0.2"}

	// First call triggers lazy AuthenticateByName + GetUserViews.
	views, err := env.svc.GetViews(ctx, alice.ID, dev, ipInfo)
	if err != nil {
		t.Fatalf("GetViews failed: %v", err)
	}
	if authCalls.Load() != 1 {
		t.Fatalf("expected 1 lazy login call, got %d", authCalls.Load())
	}
	if viewsCalls.Load() != 1 {
		t.Fatalf("expected 1 upstream views call, got %d", viewsCalls.Load())
	}

	// Verify deterministic per-(user, device, upstream_account) DeviceId was sent.
	wantDevID := device.DeterministicUpstreamDeviceID(alice.ID, dev.ClientDeviceID, acc.ID)
	mu.Lock()
	authHdr := seenAuthHeader
	mu.Unlock()
	if !strings.Contains(authHdr, `DeviceId="`+wantDevID+`"`) {
		t.Fatalf("expected deterministic DeviceId %q in X-Emby-Authorization, got %q", wantDevID, authHdr)
	}

	// Verify token was encrypted at rest in SQLite (never plaintext!) and upstream_user_id persisted.
	storedAcc, storedCred, err := env.store.GetUpstreamAccountWithCred(ctx, acc.ID)
	if err != nil {
		t.Fatalf("get account with cred: %v", err)
	}
	if storedAcc.UpstreamUserID != "up-uid-alice" {
		t.Fatalf("expected upstream_user_id up-uid-alice, got %q", storedAcc.UpstreamUserID)
	}
	if storedAcc.Status != "active" {
		t.Fatalf("expected account status active, got %q", storedAcc.Status)
	}
	if !strings.HasPrefix(storedCred.EncryptedAccessToken, "v1:") {
		t.Fatalf("expected encrypted access token with v1: prefix, got %q", storedCred.EncryptedAccessToken)
	}
	if strings.Contains(storedCred.EncryptedAccessToken, "fresh-upstream-token-123") {
		t.Fatalf("plaintext access token leaked into storage")
	}
	decrypted, err := env.accounts.DecryptCredentials(*storedCred)
	if err != nil {
		t.Fatalf("decrypt credentials: %v", err)
	}
	if decrypted.AccessToken != "fresh-upstream-token-123" {
		t.Fatalf("expected decrypted token fresh-upstream-token-123, got %q", decrypted.AccessToken)
	}

	// Verify device authorization marked authorized.
	devAuths, err := env.store.ListDeviceAuthorizations(ctx, dev.ID)
	if err != nil || len(devAuths) != 1 {
		t.Fatalf("expected 1 device authorization, got %d (err=%v)", len(devAuths), err)
	}
	if devAuths[0].Status != device.StatusAuthorized {
		t.Fatalf("expected device authorization status authorized, got %q", devAuths[0].Status)
	}

	// Verify virtual ID rewriting, ServerId rewriting, and Path stripping.
	items := views["Items"].([]any)
	lib := items[0].(map[string]any)
	vid := lib["Id"].(string)
	if vid == "" || vid == "up-lib-movies" {
		t.Fatalf("expected rewritten virtual ID, got %q", vid)
	}
	if lib["ServerId"] != "relay-server-001" {
		t.Fatalf("expected rewritten ServerId relay-server-001, got %v", lib["ServerId"])
	}
	if _, hasPath := lib["Path"]; hasPath {
		t.Fatalf("expected upstream Path to be stripped")
	}

	// Second call hits 30s user-scoped cache without hitting upstream again.
	views2, err := env.svc.GetViews(ctx, alice.ID, dev, ipInfo)
	if err != nil {
		t.Fatalf("second GetViews failed: %v", err)
	}
	if viewsCalls.Load() != 1 {
		t.Fatalf("expected cached GetViews (1 upstream call), got %d", viewsCalls.Load())
	}
	// Mutating views2 must not affect cached copy (deep clone protection).
	views2["Items"].([]any)[0].(map[string]any)["Name"] = "Mutated"
	views3, err := env.svc.GetViews(ctx, alice.ID, dev, ipInfo)
	if err != nil {
		t.Fatalf("third GetViews failed: %v", err)
	}
	if views3["Items"].([]any)[0].(map[string]any)["Name"] != "Movies" {
		t.Fatalf("expected immutable cached value 'Movies', got %v", views3["Items"].([]any)[0].(map[string]any)["Name"])
	}
}

func TestLazyLoginEmptyPassword(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	var authCalls atomic.Int32
	var gotPw string
	var mu sync.Mutex

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/emby/Users/AuthenticateByName":
			authCalls.Add(1)
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			gotPw = body["Pw"]
			mu.Unlock()
			if body["Username"] != "taul" {
				http.Error(w, `{"Message":"Invalid credentials"}`, http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "empty-pw-token",
				"User":        map[string]any{"Id": "up-uid-taul", "Name": "taul"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Users/up-uid-taul/Views":
			if r.Header.Get("X-Emby-Token") != "empty-pw-token" {
				http.Error(w, `{"Message":"Invalid token"}`, http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 0,
				"Items":            []any{},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	alice, dev := env.createUserAndDevice(t, "alice-nya", "nya-dev-1")
	_, acc := env.createAuthorizedUpstream(t, alice, "NyaEmptyPw", ts.URL, 10, "taul", "", "", "")
	ipInfo := clientip.Info{ClientRealIP: "203.0.113.10", RelayInboundIP: "10.0.0.2"}

	if _, err := env.svc.GetViews(ctx, alice.ID, dev, ipInfo); err != nil {
		t.Fatalf("GetViews with empty password: %v", err)
	}
	if authCalls.Load() != 1 {
		t.Fatalf("expected 1 lazy login, got %d", authCalls.Load())
	}
	mu.Lock()
	pw := gotPw
	mu.Unlock()
	if pw != "" {
		t.Fatalf("AuthenticateByName Pw = %q, want empty", pw)
	}
	storedAcc, _, err := env.store.GetUpstreamAccountWithCred(ctx, acc.ID)
	if err != nil {
		t.Fatalf("get account: %v", err)
	}
	if storedAcc.UpstreamUserID != "up-uid-taul" || storedAcc.Status != "active" {
		t.Fatalf("account after empty-password login: %+v", storedAcc)
	}
}

func TestTokenExpiredSingleRetryAndDeviceAuthErrors(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	var loginCalls atomic.Int32
	var viewsCalls atomic.Int32
	mode := "expired_once"
	var mu sync.Mutex

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		curMode := mode
		mu.Unlock()

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/emby/Users/AuthenticateByName":
			loginCalls.Add(1)
			switch curMode {
			case "device_unauth_login":
				w.Header().Set("X-Emby-Device-Unauthorized", "true")
				http.Error(w, `{"Message":"Device requires authorization"}`, http.StatusForbidden)
			case "auth_failed_login":
				http.Error(w, `{"Message":"Wrong password"}`, http.StatusUnauthorized)
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"AccessToken": "rotated-token-456",
					"User":        map[string]any{"Id": "up-uid-1", "Name": "alice"},
				})
			}
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Users/up-uid-1/Views":
			viewsCalls.Add(1)
			if curMode == "device_unauth_api" {
				http.Error(w, `{"Message":"Device not authorized on server"}`, http.StatusForbidden)
				return
			}
			if r.Header.Get("X-Emby-Token") == "stale-token" {
				http.Error(w, `{"Message":"Access token expired"}`, http.StatusUnauthorized)
				return
			}
			if r.Header.Get("X-Emby-Token") != "rotated-token-456" {
				http.Error(w, `{"Message":"Unauthorized"}`, http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 0,
				"Items":            []any{},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	alice, dev := env.createUserAndDevice(t, "alice", "dev-retry")
	up, acc := env.createAuthorizedUpstream(t, alice, "EmbyRetry", ts.URL, 10, "alice", "pw-ok", "stale-token", "up-uid-1")
	devAuth, err := env.devices.EnsureUpstreamIdentity(ctx, dev, up, acc)
	if err != nil {
		t.Fatalf("EnsureUpstreamIdentity: %v", err)
	}
	encStale, err := env.accounts.EncryptToken("stale-token")
	if err != nil {
		t.Fatalf("EncryptToken: %v", err)
	}
	if err := env.store.UpdateDeviceAuthorizationToken(ctx, devAuth.ID, encStale); err != nil {
		t.Fatalf("UpdateDeviceAuthorizationToken: %v", err)
	}
	ipInfo := clientip.Info{ClientRealIP: "198.51.100.5", RelayInboundIP: "10.0.0.1"}

	// 1. Expired token -> automatic single re-login -> retry succeeds + pending device becomes authorized.
	if _, err := env.svc.GetViews(ctx, alice.ID, dev, ipInfo); err != nil {
		t.Fatalf("expected automatic retry on expired token to succeed, got: %v", err)
	}
	if loginCalls.Load() != 1 || viewsCalls.Load() != 2 {
		t.Fatalf("expected 1 login and 2 views calls, got login=%d views=%d", loginCalls.Load(), viewsCalls.Load())
	}
	updatedDevAuth, err := env.devices.EnsureUpstreamIdentity(ctx, dev, up, acc)
	if err != nil {
		t.Fatalf("EnsureUpstreamIdentity after reauth: %v", err)
	}
	rotTok, err := env.accounts.DecryptToken(updatedDevAuth.EncryptedAccessToken)
	if err != nil || rotTok != "rotated-token-456" {
		t.Fatalf("expected rotated per-device encrypted token, got %q (err=%v)", rotTok, err)
	}

	// 2. CategoryDeviceUnauthorized on API call -> marks device unauthorized and records upstream_health error.
	env.cache.InvalidateUser(alice.ID)
	mu.Lock()
	mode = "device_unauth_api"
	mu.Unlock()
	_, err = env.svc.GetViews(ctx, alice.ID, dev, ipInfo)
	if upstream.CategoryOf(err) != upstream.CategoryDeviceUnauthorized {
		t.Fatalf("expected CategoryDeviceUnauthorized, got %v", err)
	}
	devAuths, _ := env.store.ListDeviceAuthorizations(ctx, dev.ID)
	if len(devAuths) != 1 || devAuths[0].Status != device.StatusUnauthorized {
		t.Fatalf("expected device auth status unauthorized, got %+v", devAuths)
	}
	health, _ := env.store.GetUpstreamHealth(ctx, up.ID)
	if health.LastErrorCode != string(upstream.CategoryDeviceUnauthorized) || health.Status != "degraded" {
		t.Fatalf("expected degraded health with device_unauthorized, got %+v", health)
	}

	// 3. Revoked device is immediately blocked before hitting upstream.
	if _, err := env.devices.RecordAuthOutcome(ctx, dev, up, acc, device.StatusRevoked, "revoked by admin"); err != nil {
		t.Fatalf("record revoked: %v", err)
	}
	beforeViews := viewsCalls.Load()
	_, err = env.svc.GetViews(ctx, alice.ID, dev, ipInfo)
	if !errors.Is(err, device.ErrDeviceUnauthorized) {
		t.Fatalf("expected ErrDeviceUnauthorized for revoked device, got %v", err)
	}
	if viewsCalls.Load() != beforeViews {
		t.Fatalf("revoked device must not trigger upstream requests")
	}

	// 4. Auth failed during lazy login updates account status to auth_failed.
	bob, devBob := env.createUserAndDevice(t, "bob", "dev-bob")
	upBob, accBob := env.createAuthorizedUpstream(t, bob, "EmbyAuthFail", ts.URL, 10, "bob", "bad-pw", "", "")
	if err := env.store.SetPrimaryCatalog(ctx, upBob.ID); err != nil {
		t.Fatalf("set primary catalog for bob test: %v", err)
	}
	mu.Lock()
	mode = "auth_failed_login"
	mu.Unlock()
	_, err = env.svc.GetViews(ctx, bob.ID, devBob, ipInfo)
	if upstream.CategoryOf(err) != upstream.CategoryAuthFailed {
		t.Fatalf("expected CategoryAuthFailed, got %v", err)
	}
	storedBobAcc, _, err := env.store.GetUpstreamAccountWithCred(ctx, accBob.ID)
	if err != nil || storedBobAcc.Status != "auth_failed" {
		t.Fatalf("expected account status auth_failed, got %q (err=%v)", storedBobAcc.Status, err)
	}

	// 5. Device unauthorized during lazy login marks device unauthorized & updates upstream_health.
	carol, devCarol := env.createUserAndDevice(t, "carol", "dev-carol")
	upCarol, _ := env.createAuthorizedUpstream(t, carol, "EmbyDevUnauthLogin", ts.URL, 10, "carol", "pw-ok", "", "")
	if err := env.store.SetPrimaryCatalog(ctx, upCarol.ID); err != nil {
		t.Fatalf("set primary catalog for carol test: %v", err)
	}
	mu.Lock()
	mode = "device_unauth_login"
	mu.Unlock()
	_, err = env.svc.GetViews(ctx, carol.ID, devCarol, ipInfo)
	if upstream.CategoryOf(err) != upstream.CategoryDeviceUnauthorized {
		t.Fatalf("expected CategoryDeviceUnauthorized during lazy login, got %v", err)
	}
	carolAuths, _ := env.store.ListDeviceAuthorizations(ctx, devCarol.ID)
	if len(carolAuths) != 1 || carolAuths[0].Status != device.StatusUnauthorized {
		t.Fatalf("expected carol device unauthorized, got %+v", carolAuths)
	}
	carolHealth, _ := env.store.GetUpstreamHealth(ctx, upCarol.ID)
	if carolHealth.LastErrorCode != string(upstream.CategoryDeviceUnauthorized) || carolHealth.Status != "degraded" {
		t.Fatalf("expected degraded health after device_unauthorized login, got %+v", carolHealth)
	}
}

func TestVirtualIDRewritingQueryTranslationAndUserDataOverlay(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	var mu sync.Mutex
	seenQueries := make(map[string]url.Values)
	var favoriteCalls []string
	var playedCalls []string

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		seenQueries[r.Method+" "+r.URL.Path] = r.URL.Query()
		mu.Unlock()

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Users/up-u1/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items": []map[string]any{
					{"Id": "up-lib-1", "Name": "Movies", "Type": "CollectionFolder"},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Users/up-u1/Items":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 2,
				"Items": []map[string]any{
					{
						"Id":       "up-movie-1",
						"ParentId": "up-lib-1",
						"Name":     "Inception",
						"Type":     "Movie",
						"Path":     "/media/Inception.mkv",
						"UserData": map[string]any{"IsFavorite": false, "Played": false, "PlaybackPositionTicks": 0},
					},
					{
						"Id":       "up-series-1",
						"ParentId": "up-lib-1",
						"Name":     "Severance",
						"Type":     "Series",
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Users/up-u1/Items/up-movie-1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":       "up-movie-1",
				"ParentId": "up-lib-1",
				"Name":     "Inception",
				"Type":     "Movie",
				"Path":     "/media/Inception.mkv",
				"UserData": map[string]any{"IsFavorite": false, "Played": false, "PlaybackPositionTicks": 0},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Users/up-u1/Items/Latest":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"Id": "up-movie-1", "ParentId": "up-lib-1", "Name": "Inception", "Type": "Movie"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Users/up-u1/Items/Resume":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items": []map[string]any{
					{"Id": "up-movie-1", "ParentId": "up-lib-1", "Name": "Inception", "Type": "Movie"},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Shows/NextUp":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items": []map[string]any{
					{"Id": "up-ep-1", "SeriesId": "up-series-1", "SeasonId": "up-season-1", "Name": "Good News About Hell", "Type": "Episode"},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Shows/up-series-1/Seasons":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items": []map[string]any{
					{"Id": "up-season-1", "SeriesId": "up-series-1", "Name": "Season 1", "Type": "Season"},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Shows/up-series-1/Episodes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items": []map[string]any{
					{
						"Id":       "up-ep-1",
						"SeriesId": "up-series-1",
						"SeasonId": "up-season-1",
						"Name":     "Good News About Hell",
						"Type":     "Episode",
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Search/Hints":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"SearchHints": []map[string]any{
					{"ItemId": "up-movie-1", "Id": "up-movie-1", "Name": "Inception", "Type": "Movie"},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/emby/Users/up-u1/FavoriteItems/up-movie-1":
			mu.Lock()
			favoriteCalls = append(favoriteCalls, "POST")
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"IsFavorite": true})
		case r.Method == http.MethodPost && r.URL.Path == "/emby/Users/up-u1/PlayedItems/up-movie-1":
			mu.Lock()
			playedCalls = append(playedCalls, "POST")
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"Played": true, "PlayCount": 1})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	alice, dev := env.createUserAndDevice(t, "alice", "web-client-1")
	env.createAuthorizedUpstream(t, alice, "EmbyMain", ts.URL, 10, "alice", "", "tok-u1", "up-u1")
	ipInfo := clientip.Info{ClientRealIP: "203.0.113.55", RelayInboundIP: "10.0.0.1"}

	// 1. GetViews creates virtual ID for library.
	views, err := env.svc.GetViews(ctx, alice.ID, dev, ipInfo)
	if err != nil {
		t.Fatalf("GetViews: %v", err)
	}
	libVID := views["Items"].([]any)[0].(map[string]any)["Id"].(string)

	// 2. GetItems with virtual ParentId + local api_key & UserId (must be stripped!).
	itemsRes, err := env.svc.GetItems(ctx, alice.ID, dev, ipInfo, true, url.Values{
		"ParentId":  {libVID},
		"api_key":   {"local-relay-secret"},
		"UserId":    {alice.ID},
		"Recursive": {"true"},
	})
	if err != nil {
		t.Fatalf("GetItems: %v", err)
	}
	mu.Lock()
	qItems := seenQueries["GET /emby/Users/up-u1/Items"]
	mu.Unlock()
	if qItems.Get("ParentId") != "up-lib-1" {
		t.Fatalf("expected ParentId translated to up-lib-1, got %q", qItems.Get("ParentId"))
	}
	if qItems.Get("api_key") != "" || qItems.Get("UserId") != "" {
		t.Fatalf("expected local api_key and UserId stripped, got %v", qItems)
	}

	items := itemsRes["Items"].([]any)
	movieVID := items[0].(map[string]any)["Id"].(string)
	seriesVID := items[1].(map[string]any)["Id"].(string)

	// 3. GetItems with virtual Ids list translates back to upstream IDs.
	if _, err := env.svc.GetItems(ctx, alice.ID, dev, ipInfo, true, url.Values{
		"Ids": {movieVID + "," + seriesVID},
	}); err != nil {
		t.Fatalf("GetItems(Ids): %v", err)
	}
	mu.Lock()
	qIDs := seenQueries["GET /emby/Users/up-u1/Items"]
	mu.Unlock()
	if qIDs.Get("Ids") != "up-movie-1,up-series-1" {
		t.Fatalf("expected Ids translated to up-movie-1,up-series-1, got %q", qIDs.Get("Ids"))
	}

	// 4. SetFavorite & SetPlayed + overlay onto GetItem (strictly local SQLite authority).
	if _, err := env.svc.SetFavorite(ctx, alice.ID, dev, ipInfo, movieVID, true); err != nil {
		t.Fatalf("SetFavorite: %v", err)
	}
	if _, err := env.svc.SetPlayed(ctx, alice.ID, dev, ipInfo, movieVID, true); err != nil {
		t.Fatalf("SetPlayed: %v", err)
	}

	itemDTO, err := env.svc.GetItem(ctx, alice.ID, dev, ipInfo, movieVID, nil)
	if err != nil {
		t.Fatalf("GetItem: %v", err)
	}
	if itemDTO["Id"] != movieVID {
		t.Fatalf("expected virtual ID %s, got %v", movieVID, itemDTO["Id"])
	}
	ud := itemDTO["UserData"].(map[string]any)
	if ud["IsFavorite"] != true || ud["Played"] != true || ud["PlaybackPositionTicks"] != int64(0) {
		t.Fatalf("expected local UserData overlay (Played clears position), got %+v", ud)
	}

	// Mark resumable progress locally (unplayed, >= 30s) and verify GetItem reflects it.
	if err := env.store.UpsertPlaybackHistory(ctx, alice.ID, movieVID, 600_000_000, false, false); err != nil {
		t.Fatalf("UpsertPlaybackHistory resumable: %v", err)
	}
	itemResumable, err := env.svc.GetItem(ctx, alice.ID, dev, ipInfo, movieVID, nil)
	if err != nil {
		t.Fatalf("GetItem resumable: %v", err)
	}
	udRes := itemResumable["UserData"].(map[string]any)
	if udRes["IsFavorite"] != true || udRes["Played"] != false || udRes["PlaybackPositionTicks"] != int64(600_000_000) {
		t.Fatalf("expected resumable local UserData overlay, got %+v", udRes)
	}

	// 5. GetLatest translates ParentId.
	latest, err := env.svc.GetLatest(ctx, alice.ID, dev, ipInfo, url.Values{"ParentId": {libVID}})
	if err != nil {
		t.Fatalf("GetLatest: %v", err)
	}
	if len(latest) != 1 || latest[0]["Id"] != movieVID {
		t.Fatalf("expected rewritten latest item %s, got %+v", movieVID, latest)
	}
	mu.Lock()
	qLatest := seenQueries["GET /emby/Users/up-u1/Items/Latest"]
	mu.Unlock()
	if qLatest.Get("ParentId") != "up-lib-1" {
		t.Fatalf("expected GetLatest ParentId translated to up-lib-1, got %q", qLatest.Get("ParentId"))
	}

	// 6. GetSeasons & GetEpisodes translate SeriesId + SeasonId.
	seasonsRes, err := env.svc.GetSeasons(ctx, alice.ID, dev, ipInfo, seriesVID, nil)
	if err != nil {
		t.Fatalf("GetSeasons: %v", err)
	}
	seasonVID := seasonsRes["Items"].([]any)[0].(map[string]any)["Id"].(string)

	epRes, err := env.svc.GetEpisodes(ctx, alice.ID, dev, ipInfo, seriesVID, url.Values{"SeasonId": {seasonVID}})
	if err != nil {
		t.Fatalf("GetEpisodes: %v", err)
	}
	mu.Lock()
	qEp := seenQueries["GET /emby/Shows/up-series-1/Episodes"]
	mu.Unlock()
	if qEp.Get("SeasonId") != "up-season-1" {
		t.Fatalf("expected SeasonId translated to up-season-1, got %q", qEp.Get("SeasonId"))
	}
	ep := epRes["Items"].([]any)[0].(map[string]any)
	if ep["SeriesId"] != seriesVID || ep["SeasonId"] != seasonVID {
		t.Fatalf("expected rewritten episode hierarchy, got %+v", ep)
	}
	ep1VID := ep["Id"].(string)

	// 7. GetSearchHints rewrites ItemId and Id to virtual ID.
	hintsRes, err := env.svc.GetSearchHints(ctx, alice.ID, dev, ipInfo, url.Values{"SearchTerm": {"Inception"}})
	if err != nil {
		t.Fatalf("GetSearchHints: %v", err)
	}
	hint := hintsRes["SearchHints"].([]any)[0].(map[string]any)
	if hint["ItemId"] != movieVID || hint["Id"] != movieVID {
		t.Fatalf("expected search hint rewritten to %s, got %+v", movieVID, hint)
	}

	// 8. Local GetResume & GetNextUp compute from Relay SQLite (never inheriting upstream Resume/NextUp).
	resumeRes, err := env.svc.GetResume(ctx, alice.ID, dev, ipInfo, url.Values{"ParentId": {libVID}})
	if err != nil {
		t.Fatalf("GetResume: %v", err)
	}
	resumeItems := resumeRes["Items"].([]any)
	if len(resumeItems) != 1 || resumeItems[0].(map[string]any)["Id"] != movieVID {
		t.Fatalf("expected local resume item ID %s, got %+v", movieVID, resumeItems)
	}
	// Record in-progress watch on ep1 and verify SeriesId-scoped NextUp returns ep1 with local state.
	if err := env.store.UpsertPlaybackHistory(ctx, alice.ID, ep1VID, 400_000_000, false, false); err != nil {
		t.Fatalf("UpsertPlaybackHistory ep1: %v", err)
	}
	nextUpRes, err := env.svc.GetNextUp(ctx, alice.ID, dev, ipInfo, url.Values{"SeriesId": {seriesVID}})
	if err != nil {
		t.Fatalf("GetNextUp: %v", err)
	}
	mu.Lock()
	_, upstreamNextUpCalled := seenQueries["GET /emby/Shows/NextUp"]
	mu.Unlock()
	if upstreamNextUpCalled {
		t.Fatalf("expected upstream /Shows/NextUp NOT to be called under Local User State")
	}
	nextUpItems := nextUpRes["Items"].([]any)
	if len(nextUpItems) != 1 {
		t.Fatalf("expected 1 local NextUp item for watched series, got %+v", nextUpItems)
	}
	nextUpItem := nextUpItems[0].(map[string]any)
	if nextUpItem["Id"] != ep1VID || nextUpItem["SeriesId"] != seriesVID || nextUpItem["SeasonId"] != seasonVID {
		t.Fatalf("expected rewritten local NextUp hierarchy, got %+v", nextUpItem)
	}
}

func TestResolvePlaybackBoundSessionQuotaAndEvents(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	var mu sync.Mutex
	var lastPBQuery url.Values
	var lastPBBody map[string]any
	var reportedEvents []map[string]any
	var reportedPaths []string

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/PlaybackInfo"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			lastPBQuery = r.URL.Query()
			lastPBBody = body
			mu.Unlock()

			_ = json.NewEncoder(w).Encode(map[string]any{
				"PlaySessionId": "up-play-sess-999",
				"MediaSources": []map[string]any{
					{
						"Id":                  "up-ms-4k",
						"Name":                "Dune 4K",
						"Container":           "mkv",
						"Bitrate":             45000000,
						"Size":                40000000000,
						"RunTimeTicks":        93000000000,
						"Path":                "/secret/storage/dune.mkv",
						"DirectStreamUrl":     "http://internal-upstream/Videos/up-movie-42/stream.mkv?api_key=UPSTREAM_SECRET",
						"TranscodingUrl":      "/Videos/up-movie-42/master.m3u8?api_key=UPSTREAM_SECRET",
						"OpenToken":           "upstream-open-token",
						"RequiredHttpHeaders": map[string]string{"X-Secret": "1"},
						"MediaStreams": []map[string]any{
							{"Type": "Video", "Index": 0, "Codec": "hevc", "Width": 3840, "Height": 2160},
							{
								"Type":        "Subtitle",
								"Index":       2,
								"Codec":       "srt",
								"IsExternal":  true,
								"Path":        "/secret/storage/dune.en.srt",
								"DeliveryUrl": "/Videos/up-movie-42/up-ms-4k/Subtitles/2/0/Stream.srt?api_key=UPSTREAM_SECRET",
							},
						},
					},
					{
						"Id":        "up-ms-1080p",
						"Name":      "Dune 1080p",
						"Container": "",
						"Bitrate":   12000000,
					},
				},
			})
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/emby/Sessions/Playing"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			reportedPaths = append(reportedPaths, r.URL.Path)
			reportedEvents = append(reportedEvents, body)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	alice, dev := env.createUserAndDevice(t, "alice", "infuse-pro-1")
	up, acc := env.createAuthorizedUpstream(t, alice, "Emby4K", ts.URL, 10, "alice", "", "up-tok-4k", "up-u-4k")

	// Set tight account concurrency quota = 1 and trusted_forward verified to test both IP honesty & quota enforcement.
	up.ClientIPMode = clientip.ModeTrustedForward
	up.ForwardRealIP = true
	up.IPForwardStatus = clientip.VerifyVerified
	if err := env.store.UpdateUpstream(ctx, up); err != nil {
		t.Fatalf("update upstream: %v", err)
	}
	if _, err := env.store.Writer().ExecContext(ctx, `UPDATE upstream_accounts SET max_playback_sessions = 1 WHERE id = ?`, acc.ID); err != nil {
		t.Fatalf("update account quota: %v", err)
	}

	vid, err := env.store.ResolveOrCreateVirtualItem(ctx, up.ID, "up-movie-42", "", &storage.VirtualItem{
		ItemType:     "Movie",
		Title:        "Dune",
		RuntimeTicks: 93000000000,
	})
	if err != nil {
		t.Fatalf("create virtual item: %v", err)
	}
	vid2, err := env.store.ResolveOrCreateVirtualItem(ctx, up.ID, "up-movie-99", "", &storage.VirtualItem{
		ItemType:     "Movie",
		Title:        "Dune Other",
		RuntimeTicks: 1000,
	})
	if err != nil {
		t.Fatalf("create virtual item 2: %v", err)
	}

	ipInfo := clientip.Info{
		ClientRealIP:   "203.0.113.88",
		RelayInboundIP: "10.0.0.5",
		Proto:          "https",
	}

	res, err := env.svc.ResolvePlayback(ctx, alice.ID, dev, ipInfo, vid, url.Values{"UserId": {alice.ID}}, []byte(`{"UserId":"`+alice.ID+`","MaxStreamingBitrate":50000000}`), "/emby")
	if err != nil {
		t.Fatalf("ResolvePlayback failed: %v", err)
	}
	if res.Session == nil || res.Session.ID == "" {
		t.Fatalf("expected bound session")
	}

	// Verify upstream received upstream UserId and no local UserId in body.
	mu.Lock()
	pbQ := lastPBQuery
	pbB := lastPBBody
	mu.Unlock()
	if pbQ.Get("UserId") != "up-u-4k" {
		t.Fatalf("expected upstream UserId up-u-4k, got %q", pbQ.Get("UserId"))
	}
	if _, hasLocalUID := pbB["UserId"]; hasLocalUID {
		t.Fatalf("expected local UserId removed from request body, got %+v", pbB)
	}

	// Verify bound session fields (per-session ip_forward_status starts honestly unverified).
	sess := res.Session
	if sess.VirtualItemID != vid || sess.UpstreamItemID != "up-movie-42" ||
		sess.UpstreamMediaSourceID != "up-ms-4k" || sess.UpstreamPlaySessionID != "up-play-sess-999" ||
		sess.StreamContainer != "mkv" || sess.ItemTitle != "Dune" ||
		sess.ClientRealIP != "203.0.113.88" || sess.RelayInboundIP != "10.0.0.5" ||
		sess.ForwardedClientIP != "203.0.113.88" || sess.IPForwardStatus != clientip.VerifyUnverified ||
		sess.RouteReason == "" {
		t.Fatalf("unexpected bound session fields: %+v", sess)
	}

	// Verify response rewriting and secret stripping.
	if res.Response["PlaySessionId"] != sess.ID {
		t.Fatalf("expected rewritten PlaySessionId %q, got %v", sess.ID, res.Response["PlaySessionId"])
	}
	sources := res.Response["MediaSources"].([]any)
	ms0 := sources[0].(map[string]any)
	ms1 := sources[1].(map[string]any)

	wantURL0 := "/emby/Videos/" + vid + "/stream.mkv?Static=true&MediaSourceId=" + sess.VirtualMediaSourceID + "&PlaySessionId=" + sess.ID
	if ms0["DirectStreamUrl"] != wantURL0 {
		t.Fatalf("unexpected DirectStreamUrl[0]:\ngot:  %v\nwant: %s", ms0["DirectStreamUrl"], wantURL0)
	}
	// Alternate unbound source omits PlaySessionId so selecting it binds a fresh session cleanly.
	wantURL1 := "/emby/Videos/" + vid + "/stream?Static=true&MediaSourceId=" + ms1["Id"].(string)
	if ms1["DirectStreamUrl"] != wantURL1 {
		t.Fatalf("expected containerless alternate DirectStreamUrl[1] %s, got %v", wantURL1, ms1["DirectStreamUrl"])
	}
	for _, secretKey := range []string{"Path", "TranscodingUrl", "OpenToken", "RequiredHttpHeaders"} {
		if _, exists := ms0[secretKey]; exists {
			t.Fatalf("expected secret field %q stripped from MediaSource", secretKey)
		}
	}
	if got := env.sessMgr.UpstreamStreamHeaders(sess.ID).Get("X-Secret"); got != "1" {
		t.Fatalf("RequiredHttpHeaders X-Secret not captured in memory, got %q", got)
	}
	subStream := ms0["MediaStreams"].([]any)[1].(map[string]any)
	subURL := subStream["DeliveryUrl"].(string)
	if strings.Contains(subURL, "UPSTREAM_SECRET") || strings.Contains(subURL, "up-movie-42") {
		t.Fatalf("upstream secret/ID leaked in subtitle DeliveryUrl: %q", subURL)
	}
	if !strings.HasPrefix(subURL, "/emby/Videos/"+vid+"/"+sess.VirtualMediaSourceID+"/Subtitles/2/Stream.srt") {
		t.Fatalf("unexpected rewritten subtitle DeliveryUrl: %q", subURL)
	}
	if _, hasPath := subStream["Path"]; hasPath {
		t.Fatalf("expected subtitle Path stripped")
	}

	// Same item re-POST reuses the live session instead of 429 or minting a new PlaySessionId.
	resSame, err := env.svc.ResolvePlayback(ctx, alice.ID, dev, ipInfo, vid, nil, nil, "/emby")
	if err != nil {
		t.Fatalf("same-item ResolvePlayback should reuse session, got %v", err)
	}
	if resSame == nil || resSame.Session == nil || resSame.Session.ID != sess.ID {
		t.Fatalf("expected reused session %q, got %+v", sess.ID, resSame)
	}

	// A different item still hits account quota=1.
	res2, err := env.svc.ResolvePlayback(ctx, alice.ID, dev, ipInfo, vid2, nil, nil, "/emby")
	if !errors.Is(err, scheduler.ErrNoEligibleSource) {
		t.Fatalf("expected scheduler.ErrNoEligibleSource, got %v", err)
	}
	if res2 == nil || len(res2.Decision.Evaluations) != 1 || res2.Decision.Evaluations[0].Eligible {
		t.Fatalf("expected explainable exclusion decision, got %+v", res2)
	}

	// Verify BuildSessionCallContext succeeds even when dev is nil (resolves from sess.DeviceID).
	sessCC, err := env.svc.BuildSessionCallContext(ctx, sess, nil, ipInfo)
	if err != nil {
		t.Fatalf("BuildSessionCallContext(dev=nil) failed: %v", err)
	}
	if sessCC.DeviceAuth == nil || sessCC.DeviceAuth.DeviceID != dev.ID {
		t.Fatalf("expected resolved device auth for %s, got %+v", dev.ID, sessCC.DeviceAuth)
	}

	// Verify ForwardPlaybackEvent keeps /Progress strictly local (no upstream sync when upstream_state_sync=false),
	// and sends protocol-only /Stopped release with translated upstream IDs and PositionTicks=0.
	err = env.svc.ForwardPlaybackEvent(ctx, sess, dev, ipInfo, "/Progress", map[string]any{
		"ItemId":        vid,
		"MediaSourceId": sess.VirtualMediaSourceID,
		"PlaySessionId": sess.ID,
		"PositionTicks": int64(5000000),
		"IsPaused":      false,
	})
	if err != nil {
		t.Fatalf("ForwardPlaybackEvent(/Progress) failed: %v", err)
	}
	mu.Lock()
	if len(reportedPaths) != 0 {
		t.Fatalf("expected /Progress NOT forwarded to upstream by default, got %v", reportedPaths)
	}
	mu.Unlock()

	err = env.svc.ForwardPlaybackEvent(ctx, sess, dev, ipInfo, "/Stopped", map[string]any{
		"ItemId":        vid,
		"MediaSourceId": sess.VirtualMediaSourceID,
		"PlaySessionId": sess.ID,
		"PositionTicks": int64(5000000),
	})
	if err != nil {
		t.Fatalf("ForwardPlaybackEvent(/Stopped) failed: %v", err)
	}
	mu.Lock()
	if len(reportedPaths) != 1 || reportedPaths[0] != "/emby/Sessions/Playing/Stopped" {
		t.Fatalf("unexpected reported paths: %v", reportedPaths)
	}
	ev := reportedEvents[0]
	mu.Unlock()
	if ev["ItemId"] != "up-movie-42" || ev["MediaSourceId"] != "up-ms-4k" || ev["PlaySessionId"] != "up-play-sess-999" {
		t.Fatalf("expected upstream IDs in forwarded stop release event, got %+v", ev)
	}
	if pos, ok := ev["PositionTicks"].(float64); !ok || pos != 0 {
		t.Fatalf("expected PositionTicks=0 in protocol-only stop release, got %+v", ev["PositionTicks"])
	}

	// Verify stopping the first session frees quota and requesting the 2nd virtual MediaSourceId
	// translates it to upstream MediaSourceId and binds the new session to the 2nd source.
	if _, err := env.sessMgr.Stop(ctx, sess.ID, alice.ID, 5000000); err != nil {
		t.Fatalf("stop first session: %v", err)
	}
	secondVirtualMSID := ms1["Id"].(string)
	res3, err := env.svc.ResolvePlayback(ctx, alice.ID, dev, ipInfo, vid,
		url.Values{"MediaSourceId": {secondVirtualMSID}},
		[]byte(`{"MediaSourceId":"`+secondVirtualMSID+`"}`),
		"/emby",
	)
	if err != nil {
		t.Fatalf("ResolvePlayback for 2nd media source failed: %v", err)
	}
	if res3.Session.VirtualMediaSourceID != secondVirtualMSID || res3.Session.UpstreamMediaSourceID != "up-ms-1080p" {
		t.Fatalf("expected session bound to 2nd media source (%s -> up-ms-1080p), got %+v", secondVirtualMSID, res3.Session)
	}
	mu.Lock()
	pbQ3 := lastPBQuery
	pbB3 := lastPBBody
	mu.Unlock()
	if pbQ3.Get("MediaSourceId") != "up-ms-1080p" || pbB3["MediaSourceId"] != "up-ms-1080p" {
		t.Fatalf("expected MediaSourceId translated to up-ms-1080p in query & body, got query=%v body=%v", pbQ3, pbB3)
	}

	// Verify revoking user's upstream permission blocks BuildSessionCallContext.
	if err := env.store.DeleteUserPermission(ctx, alice.ID, up.ID); err != nil {
		t.Fatalf("delete permission: %v", err)
	}
	if _, err := env.svc.BuildSessionCallContext(ctx, sess, dev, ipInfo); !errors.Is(err, ErrNoAuthorizedUpstream) {
		t.Fatalf("expected ErrNoAuthorizedUpstream after permission removal, got %v", err)
	}
}

func TestStrictUserIsolation(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users/up-alice/Items/up-secret-1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":   "up-secret-1",
				"Name": "Alice Private Movie",
				"Type": "Movie",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	alice, devAlice := env.createUserAndDevice(t, "alice", "alice-iphone")
	bob, devBob := env.createUserAndDevice(t, "bob", "bob-iphone")

	up1, _ := env.createAuthorizedUpstream(t, alice, "AliceUpstream", ts.URL, 10, "alice", "", "alice-secret-tok", "up-alice")
	// Bob has NO authorization to AliceUpstream (he gets his own separate upstream).
	env.createAuthorizedUpstream(t, bob, "BobUpstream", ts.URL, 10, "bob", "", "bob-tok", "up-bob")

	// Seed a virtual item and media source belonging exclusively to AliceUpstream.
	vid, err := env.store.ResolveOrCreateVirtualItem(ctx, up1.ID, "up-secret-1", "", &storage.VirtualItem{
		ItemType: "Movie",
		Title:    "Alice Private Movie",
	})
	if err != nil {
		t.Fatalf("create virtual item: %v", err)
	}
	msRec, err := env.store.UpsertMediaSource(ctx, &storage.MediaSourceRecord{
		VirtualItemID:         vid,
		UpstreamID:            up1.ID,
		UpstreamItemID:        "up-secret-1",
		UpstreamMediaSourceID: "up-ms-secret-1",
		Container:             "mkv",
	})
	if err != nil {
		t.Fatalf("upsert media source: %v", err)
	}

	ipInfo := clientip.Info{ClientRealIP: "198.51.100.77", RelayInboundIP: "10.0.0.1"}

	// Alice can access item, item call context, and media source call context.
	if _, err := env.svc.GetItem(ctx, alice.ID, devAlice, ipInfo, vid, nil); err != nil {
		t.Fatalf("alice GetItem should succeed: %v", err)
	}
	ccItem, upItemID, err := env.svc.ResolveItemCallContext(ctx, alice.ID, devAlice, ipInfo, vid)
	if err != nil || upItemID != "up-secret-1" || ccItem.AccessToken != "alice-secret-tok" {
		t.Fatalf("alice ResolveItemCallContext unexpected result: upItemID=%q err=%v", upItemID, err)
	}
	ccMS, gotMS, err := env.svc.ResolveMediaSourceCallContext(ctx, alice.ID, devAlice, ipInfo, vid, msRec.ID)
	if err != nil || gotMS.UpstreamMediaSourceID != "up-ms-secret-1" || ccMS.AccessToken != "alice-secret-tok" {
		t.Fatalf("alice ResolveMediaSourceCallContext unexpected result: ms=%+v err=%v", gotMS, err)
	}

	// Bob MUST receive metadata.ErrItemUnauthorized on EVERY access path for Alice's virtual item/source.
	if _, err := env.svc.GetItem(ctx, bob.ID, devBob, ipInfo, vid, nil); !errors.Is(err, metadata.ErrItemUnauthorized) {
		t.Fatalf("bob GetItem must fail with ErrItemUnauthorized, got %v", err)
	}
	if _, err := env.svc.GetItems(ctx, bob.ID, devBob, ipInfo, true, url.Values{"ParentId": {vid}}); !errors.Is(err, metadata.ErrItemUnauthorized) {
		t.Fatalf("bob GetItems(ParentId=vid) must fail with ErrItemUnauthorized, got %v", err)
	}
	if _, err := env.svc.GetItems(ctx, bob.ID, devBob, ipInfo, true, url.Values{"Ids": {vid}}); !errors.Is(err, metadata.ErrItemUnauthorized) {
		t.Fatalf("bob GetItems(Ids=vid) must fail with ErrItemUnauthorized, got %v", err)
	}
	if _, err := env.svc.GetSeasons(ctx, bob.ID, devBob, ipInfo, vid, nil); !errors.Is(err, metadata.ErrItemUnauthorized) {
		t.Fatalf("bob GetSeasons must fail with ErrItemUnauthorized, got %v", err)
	}
	if _, err := env.svc.GetEpisodes(ctx, bob.ID, devBob, ipInfo, vid, nil); !errors.Is(err, metadata.ErrItemUnauthorized) {
		t.Fatalf("bob GetEpisodes must fail with ErrItemUnauthorized, got %v", err)
	}
	if _, err := env.svc.ResolvePlayback(ctx, bob.ID, devBob, ipInfo, vid, nil, nil, "/emby"); !errors.Is(err, metadata.ErrItemUnauthorized) {
		t.Fatalf("bob ResolvePlayback must fail with ErrItemUnauthorized, got %v", err)
	}
	if _, err := env.svc.SetFavorite(ctx, bob.ID, devBob, ipInfo, vid, true); !errors.Is(err, metadata.ErrItemUnauthorized) {
		t.Fatalf("bob SetFavorite must fail with ErrItemUnauthorized, got %v", err)
	}
	if _, err := env.svc.SetPlayed(ctx, bob.ID, devBob, ipInfo, vid, true); !errors.Is(err, metadata.ErrItemUnauthorized) {
		t.Fatalf("bob SetPlayed must fail with ErrItemUnauthorized, got %v", err)
	}
	if _, _, err := env.svc.ResolveItemCallContext(ctx, bob.ID, devBob, ipInfo, vid); !errors.Is(err, metadata.ErrItemUnauthorized) {
		t.Fatalf("bob ResolveItemCallContext must fail with ErrItemUnauthorized, got %v", err)
	}
	if _, _, err := env.svc.ResolveMediaSourceCallContext(ctx, bob.ID, devBob, ipInfo, vid, msRec.ID); !errors.Is(err, metadata.ErrItemUnauthorized) {
		t.Fatalf("bob ResolveMediaSourceCallContext must fail with ErrItemUnauthorized, got %v", err)
	}

	// User with zero upstreams gets ErrNoAuthorizedUpstream on PrimaryUpstreamForUser.
	charlie, _ := env.createUserAndDevice(t, "charlie", "charlie-dev")
	if _, err := env.svc.PrimaryUpstreamForUser(ctx, charlie.ID); !errors.Is(err, ErrNoAuthorizedUpstream) {
		t.Fatalf("charlie PrimaryUpstreamForUser must fail with ErrNoAuthorizedUpstream, got %v", err)
	}
}

func TestMultiUpstreamConcurrentAggregationAndPartialFailure(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	var (
		failA       atomic.Bool
		failB       atomic.Bool
		itemsHitsA  atomic.Int32
		itemsHitsB  atomic.Int32
		latestHitsB atomic.Int32
		mu          sync.Mutex
		lastParentA string
	)
	failB.Store(true)

	tsA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failA.Load() {
			http.Error(w, "upstream A bad gateway", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users/up-a/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items": []map[string]any{
					{"Id": "lib-a", "Name": "Movies", "Type": "CollectionFolder"},
				},
			})
		case "/emby/Users/up-a/Items":
			itemsHitsA.Add(1)
			mu.Lock()
			lastParentA = r.URL.Query().Get("ParentId")
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 2,
				"Items": []map[string]any{
					{"Id": "mov-a-1", "ParentId": "lib-a", "Name": "Alpha One", "Type": "Movie"},
					{"Id": "mov-a-2", "ParentId": "lib-a", "Name": "Alpha Two", "Type": "Movie"},
				},
			})
		case "/emby/Users/up-a/Items/Latest":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"Id": "mov-a-1", "ParentId": "lib-a", "Name": "Alpha One", "Type": "Movie", "DateCreated": "2026-01-01T10:00:00Z"},
			})
		case "/emby/Users/up-a/Items/Resume":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items": []map[string]any{
					{"Id": "mov-a-1", "Name": "Alpha One", "Type": "Movie", "UserData": map[string]any{"LastPlayedDate": "2026-02-01T08:00:00Z"}},
				},
			})
		case "/emby/Shows/NextUp":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items": []map[string]any{
					{"Id": "ep-a-1", "Name": "Alpha Ep 1", "Type": "Episode"},
				},
			})
		case "/emby/Search/Hints":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"SearchHints": []map[string]any{
					{"ItemId": "mov-a-1", "Id": "mov-a-1", "Name": "Alpha One", "Type": "Movie"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer tsA.Close()

	tsB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failB.Load() {
			http.Error(w, "upstream B bad gateway", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users/up-b/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items": []map[string]any{
					{"Id": "lib-b", "Name": "TV Shows", "Type": "CollectionFolder"},
				},
			})
		case "/emby/Users/up-b/Items":
			itemsHitsB.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 2,
				"Items": []map[string]any{
					{"Id": "mov-b-1", "ParentId": "lib-b", "Name": "Beta One", "Type": "Movie"},
					{"Id": "mov-b-2", "ParentId": "lib-b", "Name": "Beta Two", "Type": "Movie"},
				},
			})
		case "/emby/Users/up-b/Items/Latest":
			latestHitsB.Add(1)
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"Id": "mov-b-1", "ParentId": "lib-b", "Name": "Beta One", "Type": "Movie", "DateCreated": "2026-03-01T10:00:00Z"},
			})
		case "/emby/Users/up-b/Items/Resume":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items": []map[string]any{
					{"Id": "mov-b-1", "Name": "Beta One", "Type": "Movie", "UserData": map[string]any{"LastPlayedDate": "2026-03-02T08:00:00Z"}},
				},
			})
		case "/emby/Shows/NextUp":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items": []map[string]any{
					{"Id": "ep-b-1", "Name": "Beta Ep 1", "Type": "Episode"},
				},
			})
		case "/emby/Search/Hints":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"SearchHints": []map[string]any{
					{"ItemId": "mov-b-1", "Id": "mov-b-1", "Name": "Beta One", "Type": "Movie"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer tsB.Close()

	alice, dev := env.createUserAndDevice(t, "alice-multi", "senplayer-1")
	// Create UpB (priority 20) and UpA (priority 10), then designate UpA as the single Primary Catalog.
	env.createAuthorizedUpstream(t, alice, "UpB", tsB.URL, 20, "alice_b", "", "tok-b", "up-b")
	upA, _ := env.createAuthorizedUpstream(t, alice, "UpA", tsA.URL, 10, "alice_a", "", "tok-a", "up-a")
	if err := env.store.SetPrimaryCatalog(ctx, upA.ID); err != nil {
		t.Fatalf("SetPrimaryCatalog(UpA): %v", err)
	}
	ipInfo := clientip.Info{ClientRealIP: "203.0.113.20", RelayInboundIP: "10.0.0.1"}

	// 1. Single Catalog browsing uses ONLY UpA (even while UpB returns 502) and never calls UpB.
	viewsPartial, err := env.svc.GetViews(ctx, alice.ID, dev, ipInfo)
	if err != nil {
		t.Fatalf("GetViews with Primary Catalog UpA online should succeed, got err: %v", err)
	}
	partialItems := viewsPartial["Items"].([]any)
	if len(partialItems) != 1 {
		t.Fatalf("expected 1 primary catalog view, got %d (%+v)", len(partialItems), partialItems)
	}
	if name := partialItems[0].(map[string]any)["Name"]; name != "Movies" {
		t.Fatalf("expected primary catalog view 'Movies', got %v", name)
	}
	viewAVID := partialItems[0].(map[string]any)["Id"].(string)

	// Other catalog endpoints route strictly to Primary Catalog UpA and ignore UpB's 502.
	if latestPartial, err := env.svc.GetLatest(ctx, alice.ID, dev, ipInfo, nil); err != nil || len(latestPartial) != 1 {
		t.Fatalf("GetLatest primary catalog: len=%d err=%v", len(latestPartial), err)
	}
	// Resume and NextUp are strictly local SQLite per user (never inheriting upstream UpA state).
	if resumePartial, err := env.svc.GetResume(ctx, alice.ID, dev, ipInfo, nil); err != nil || len(resumePartial["Items"].([]any)) != 0 {
		t.Fatalf("GetResume clean local user: res=%+v err=%v", resumePartial, err)
	}
	if nextUpPartial, err := env.svc.GetNextUp(ctx, alice.ID, dev, ipInfo, nil); err != nil || len(nextUpPartial["Items"].([]any)) != 0 {
		t.Fatalf("GetNextUp clean local user: res=%+v err=%v", nextUpPartial, err)
	}
	// Search queries BOTH upstreams concurrently and tolerates UpB's 502 partial failure.
	if hintsPartial, err := env.svc.GetSearchHints(ctx, alice.ID, dev, ipInfo, url.Values{"SearchTerm": {"One"}}); err != nil || len(hintsPartial["SearchHints"].([]any)) != 1 {
		t.Fatalf("GetSearchHints partial failure: res=%+v err=%v", hintsPartial, err)
	}

	// 2. Even with both upstreams online, GetViews still returns ONLY Primary Catalog UpA's views.
	failB.Store(false)
	env.cache.InvalidateUser(alice.ID)
	viewsBoth, err := env.svc.GetViews(ctx, alice.ID, dev, ipInfo)
	if err != nil {
		t.Fatalf("GetViews with both upstreams online failed: %v", err)
	}
	bothItems := viewsBoth["Items"].([]any)
	if len(bothItems) != 1 || bothItems[0].(map[string]any)["Name"] != "Movies" || bothItems[0].(map[string]any)["Id"] != viewAVID {
		t.Fatalf("expected strictly UpA's single primary view with stable ID %q, got %+v", viewAVID, bothItems)
	}

	// 3. Clicking into Primary Catalog view routes GetItems strictly to UpA (zero UpB hits).
	beforeA, beforeB := itemsHitsA.Load(), itemsHitsB.Load()
	itemsA, err := env.svc.GetItems(ctx, alice.ID, dev, ipInfo, true, url.Values{"ParentId": {viewAVID}})
	if err != nil {
		t.Fatalf("GetItems(viewA) failed: %v", err)
	}
	if itemsHitsA.Load() != beforeA+1 || itemsHitsB.Load() != beforeB {
		t.Fatalf("expected GetItems(viewA) to route ONLY to UpA (hitsA=%d hitsB=%d)", itemsHitsA.Load()-beforeA, itemsHitsB.Load()-beforeB)
	}
	mu.Lock()
	gotParentA := lastParentA
	mu.Unlock()
	if gotParentA != "lib-a" {
		t.Fatalf("expected translated ParentId=lib-a on UpA, got %q", gotParentA)
	}
	if len(itemsA["Items"].([]any)) != 2 || itemsA["Items"].([]any)[0].(map[string]any)["Name"] != "Alpha One" {
		t.Fatalf("unexpected UpA items: %+v", itemsA)
	}

	// 4. Normal unpinned GetLatest/GetResume/GetNextUp still query ONLY Primary Catalog UpA (zero UpB hits).
	beforeLatestB := latestHitsB.Load()
	latestPrimary, err := env.svc.GetLatest(ctx, alice.ID, dev, ipInfo, nil)
	if err != nil || len(latestPrimary) != 1 || latestPrimary[0]["Name"] != "Alpha One" {
		t.Fatalf("expected Primary Catalog latest [Alpha One], got %+v (err=%v)", latestPrimary, err)
	}
	if latestHitsB.Load() != beforeLatestB {
		t.Fatalf("GetLatest must not hit secondary upstream UpB, got %d extra hits", latestHitsB.Load()-beforeLatestB)
	}

	// 5. Federated Search (both /Search/Hints and /Items?SearchTerm=...) merges BOTH UpA and UpB!
	hintsBoth, err := env.svc.GetSearchHints(ctx, alice.ID, dev, ipInfo, url.Values{"SearchTerm": {"One"}})
	if err != nil || len(hintsBoth["SearchHints"].([]any)) != 2 {
		t.Fatalf("expected 2 merged search hints across UpA+UpB, got %+v (err=%v)", hintsBoth, err)
	}
	searchItems, err := env.svc.GetItems(ctx, alice.ID, dev, ipInfo, true, url.Values{"SearchTerm": {"One"}, "Recursive": {"true"}})
	if err != nil || len(searchItems["Items"].([]any)) < 2 {
		t.Fatalf("expected federated GetItems?SearchTerm=One across UpA+UpB, got %+v (err=%v)", searchItems, err)
	}

	// 6. Primary Catalog UpA failing causes GetViews to return an error (no silent fallback to UpB),
	//    while federated Search STILL succeeds against online UpB!
	env.cache.InvalidateUser(alice.ID)
	failA.Store(true)
	if _, err := env.svc.GetViews(ctx, alice.ID, dev, ipInfo); err == nil {
		t.Fatalf("expected GetViews to return error when Primary Catalog UpA fails")
	}
	hintsSurvivingB, err := env.svc.GetSearchHints(ctx, alice.ID, dev, ipInfo, url.Values{"SearchTerm": {"Beta"}})
	if err != nil || len(hintsSurvivingB["SearchHints"].([]any)) != 1 {
		t.Fatalf("expected federated search to still succeed via UpB when Primary Catalog is down, got %+v (err=%v)", hintsSurvivingB, err)
	}
}

func TestSessionBoundUpstreamDirectStreamURLAndProxyFallback(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	var (
		directHits   atomic.Int32
		fallbackHits atomic.Int32
		return404    atomic.Bool
	)
	const rawUpstreamDirectURL = "/videos/up-mov-7/original.mkv?MediaSourceId=up-ms-7&PlaySessionId=up-ps-7&api_key=UP_MEM_ONLY_SECRET"

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emby/Items/up-mov-7/PlaybackInfo":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"PlaySessionId": "up-ps-7",
				"MediaSources": []map[string]any{
					{
						"Id":              "up-ms-7",
						"Name":            "Test 4K",
						"Container":       "mkv",
						"Bitrate":         20000000,
						"DirectStreamUrl": rawUpstreamDirectURL,
					},
				},
			})
		case "/emby/videos/up-mov-7/original.mkv":
			directHits.Add(1)
			if return404.Load() {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "video/x-matroska")
			w.Header().Set("Content-Range", "bytes 0-9/100")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("DIRECTBODY"))
		case "/emby/Videos/up-mov-7/stream.mkv":
			fallbackHits.Add(1)
			w.Header().Set("Content-Type", "video/x-matroska")
			w.Header().Set("Content-Range", "bytes 0-9/100")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("FALLBACKOK"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	alice, dev := env.createUserAndDevice(t, "alice-stream", "infuse-stream")
	up, _ := env.createAuthorizedUpstream(t, alice, "ProEmby", ts.URL, 10, "alice", "", "tok-7", "up-u7")
	vid, err := env.store.ResolveOrCreateVirtualItem(ctx, up.ID, "up-mov-7", "", &storage.VirtualItem{
		ItemType: "Movie",
		Title:    "Direct Stream Movie",
	})
	if err != nil {
		t.Fatalf("ResolveOrCreateVirtualItem: %v", err)
	}

	ipInfo := clientip.Info{ClientRealIP: "198.51.100.12", RelayInboundIP: "10.0.0.1"}
	res, err := env.svc.ResolvePlayback(ctx, alice.ID, dev, ipInfo, vid, nil, nil, "/emby")
	if err != nil {
		t.Fatalf("ResolvePlayback: %v", err)
	}
	sess := res.Session

	// 1. Verify raw DirectStreamUrl is captured in memory ONLY and never leaked downstream.
	if got := env.sessMgr.UpstreamStreamURL(sess.ID); got != rawUpstreamDirectURL {
		t.Fatalf("UpstreamStreamURL = %q, want %q", got, rawUpstreamDirectURL)
	}
	ms0 := res.Response["MediaSources"].([]any)[0].(map[string]any)
	if strings.Contains(ms0["DirectStreamUrl"].(string), "UP_MEM_ONLY_SECRET") {
		t.Fatalf("downstream DirectStreamUrl leaked upstream secret: %v", ms0["DirectStreamUrl"])
	}

	// 2. proxy.Streamer tries bound UpstreamStreamURL first!
	streamer := proxy.NewStreamer(env.upClient, env.sessMgr, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	cc, err := env.svc.BuildSessionCallContext(ctx, sess, dev, ipInfo)
	if err != nil {
		t.Fatalf("BuildSessionCallContext: %v", err)
	}

	req1 := httptest.NewRequest(http.MethodGet, "/emby/Videos/"+vid+"/stream.mkv", nil)
	req1.Header.Set("Range", "bytes=0-9")
	rec1 := httptest.NewRecorder()
	streamer.ServeVideoStream(rec1, req1, sess, cc, "mkv")
	if rec1.Code != http.StatusPartialContent || rec1.Body.String() != "DIRECTBODY" {
		t.Fatalf("bound stream expected 206 DIRECTBODY, got %d %q", rec1.Code, rec1.Body.String())
	}
	if directHits.Load() != 1 || fallbackHits.Load() != 0 {
		t.Fatalf("expected directHits=1 fallbackHits=0, got %d / %d", directHits.Load(), fallbackHits.Load())
	}

	// 3. When bound DirectStreamUrl returns 404, proxy falls back cleanly to /Videos/{id}/stream.mkv!
	return404.Store(true)
	req2 := httptest.NewRequest(http.MethodGet, "/emby/Videos/"+vid+"/stream.mkv", nil)
	req2.Header.Set("Range", "bytes=0-9")
	rec2 := httptest.NewRecorder()
	streamer.ServeVideoStream(rec2, req2, sess, cc, "mkv")
	if rec2.Code != http.StatusPartialContent || rec2.Body.String() != "FALLBACKOK" {
		t.Fatalf("fallback stream expected 206 FALLBACKOK, got %d %q", rec2.Code, rec2.Body.String())
	}
	if directHits.Load() != 2 || fallbackHits.Load() != 1 {
		t.Fatalf("expected directHits=2 fallbackHits=1, got %d / %d", directHits.Load(), fallbackHits.Load())
	}

	// 4. Stop clears in-memory UpstreamStreamURL automatically.
	if _, err := env.sessMgr.Stop(ctx, sess.ID, alice.ID, 1000); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if got := env.sessMgr.UpstreamStreamURL(sess.ID); got != "" {
		t.Fatalf("expected UpstreamStreamURL cleared on Stop, got %q", got)
	}

	// 5. Terminate also clears in-memory UpstreamStreamURL automatically.
	res2, err := env.svc.ResolvePlayback(ctx, alice.ID, dev, ipInfo, vid, nil, nil, "/emby")
	if err != nil {
		t.Fatalf("ResolvePlayback #2: %v", err)
	}
	if env.sessMgr.UpstreamStreamURL(res2.Session.ID) == "" {
		t.Fatalf("expected UpstreamStreamURL set on second session")
	}
	if err := env.sessMgr.Terminate(ctx, res2.Session.ID); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	if got := env.sessMgr.UpstreamStreamURL(res2.Session.ID); got != "" {
		t.Fatalf("expected UpstreamStreamURL cleared on Terminate, got %q", got)
	}
}

func TestBindableUpstreamDirectURL(t *testing.T) {
	t.Parallel()
	if got := bindableUpstreamDirectURL("/play/video/abc?api_key=secret"); got != "" {
		t.Fatalf("CDN /play/video must not be bound, got %q", got)
	}
	if got := bindableUpstreamDirectURL("http://emby.example.com/play/video/abc"); got != "" {
		t.Fatalf("absolute /play/video must not be bound, got %q", got)
	}
	want := "/videos/item/original.mkv?MediaSourceId=ms"
	if got := bindableUpstreamDirectURL(want); got != want {
		t.Fatalf("standard DirectStreamUrl = %q, want %q", got, want)
	}
	if got := bindableUpstreamDirectURL("  "); got != "" {
		t.Fatalf("blank = %q, want empty", got)
	}
}

func TestDiagnosticsEmby49DeviceProfileGetFallbackAndStageTags(t *testing.T) {
	ctx := context.Background()
	c := upstream.NewClient(slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer c.Close()

	// 1. POST PlaybackInfo sends Emby 4.9 DeviceProfile; if POST returns 403, GET PlaybackInfo fallback succeeds.
	var (
		mu             sync.Mutex
		sawPostPayload map[string]any
		sawGetFallback bool
	)
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emby/System/Info/Public":
			_ = json.NewEncoder(w).Encode(upstream.PublicInfo{ServerName: "Emby49", Version: "4.9.0.0", ID: "srv-49"})
		case "/emby/System/Info":
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "srv-49"})
		case "/emby/Users/u49/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{{"Id": "v1"}}})
		case "/emby/Users/u49/Items":
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{{"Id": "item-49"}}})
		case "/emby/Items/item-49/PlaybackInfo":
			if r.Method == http.MethodPost {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				sawPostPayload = body
				mu.Unlock()
				http.Error(w, "POST blocked by reverse proxy", http.StatusForbidden)
				return
			}
			if r.Method == http.MethodGet && r.URL.Query().Get("UserId") == "u49" {
				mu.Lock()
				sawGetFallback = true
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"PlaySessionId": "ps-49",
					"MediaSources": []map[string]any{
						{"Id": "ms-49", "Container": "mkv", "DirectStreamUrl": "/videos/item-49/original.mkv"},
					},
				})
				return
			}
			http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
		case "/emby/videos/item-49/original.mkv":
			w.Header().Set("Content-Range", "bytes 0-1023/4096")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(make([]byte, 1024))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv1.Close()

	rep1 := c.RunDiagnostics(ctx, upstream.CallContext{
		Upstream:    storage.Upstream{BaseURL: srv1.URL, AllowPrivateCIDRsJSON: `["127.0.0.1/32"]`},
		Account:     storage.UpstreamAccount{UpstreamUserID: "u49"},
		AccessToken: "tok-49",
	})
	if !rep1.Range.OK {
		t.Fatalf("expected GET PlaybackInfo fallback to succeed, got %+v", rep1.Range)
	}
	mu.Lock()
	postPayload := sawPostPayload
	gotFallback := sawGetFallback
	mu.Unlock()
	if !gotFallback {
		t.Fatalf("expected GET PlaybackInfo fallback after POST 403")
	}
	dp, ok := postPayload["DeviceProfile"].(map[string]any)
	if !ok || dp == nil {
		t.Fatalf("expected DeviceProfile in POST PlaybackInfo payload, got %+v", postPayload)
	}
	if int64Val(postPayload["MaxStreamingBitrate"]) != 140000000 || int64Val(dp["MaxStreamingBitrate"]) != 140000000 {
		t.Fatalf("expected MaxStreamingBitrate=140000000, got %+v", postPayload)
	}

	// 2. Failure at PlaybackInfo stage is tagged [PlaybackInfo].
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emby/System/Info/Public":
			_ = json.NewEncoder(w).Encode(upstream.PublicInfo{ServerName: "EmbyPB", Version: "4.9.0", ID: "srv-pb"})
		case "/emby/System/Info":
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "srv-pb"})
		case "/emby/Users/upb/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{{"Id": "v1"}}})
		case "/emby/Users/upb/Items":
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{{"Id": "item-pb"}}})
		case "/emby/Items/item-pb/PlaybackInfo":
			http.Error(w, "Maximum concurrent stream limit reached", http.StatusForbidden)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv2.Close()

	rep2 := c.RunDiagnostics(ctx, upstream.CallContext{
		Upstream:    storage.Upstream{BaseURL: srv2.URL, AllowPrivateCIDRsJSON: `["127.0.0.1/32"]`},
		Account:     storage.UpstreamAccount{UpstreamUserID: "upb"},
		AccessToken: "tok-pb",
	})
	if rep2.Range.OK || !strings.HasPrefix(rep2.Range.Message, "[PlaybackInfo] ") {
		t.Fatalf("expected [PlaybackInfo] tagged Range failure, got %+v", rep2.Range)
	}

	// 3. Failure at Stream stage is tagged [Stream].
	srv3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emby/System/Info/Public":
			_ = json.NewEncoder(w).Encode(upstream.PublicInfo{ServerName: "EmbySt", Version: "4.9.0", ID: "srv-st"})
		case "/emby/System/Info":
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "srv-st"})
		case "/emby/Users/ust/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{{"Id": "v1"}}})
		case "/emby/Users/ust/Items":
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{{"Id": "item-st"}}})
		case "/emby/Items/item-st/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"PlaySessionId": "ps-st",
				"MediaSources": []map[string]any{
					{"Id": "ms-st", "Container": "mkv", "DirectStreamUrl": "/videos/item-st/original.mkv"},
				},
			})
		case "/emby/videos/item-st/original.mkv":
			http.Error(w, "Forbidden IP policy", http.StatusForbidden)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv3.Close()

	rep3 := c.RunDiagnostics(ctx, upstream.CallContext{
		Upstream:    storage.Upstream{BaseURL: srv3.URL, AllowPrivateCIDRsJSON: `["127.0.0.1/32"]`},
		Account:     storage.UpstreamAccount{UpstreamUserID: "ust"},
		AccessToken: "tok-st",
	})
	if rep3.Range.OK || !strings.HasPrefix(rep3.Range.Message, "[Stream] ") {
		t.Fatalf("expected [Stream] tagged Range failure, got %+v", rep3.Range)
	}
}

func TestPerDeviceUpstreamTokensIsolated(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	var (
		mu             sync.Mutex
		tokenByDevice  = make(map[string]string)
		loginCount     int
		pbBodyUserIDs  []string
		viewsAuthPairs [][2]string
	)

	extractDevID := func(authHdr string) string {
		const marker = `DeviceId="`
		i := strings.Index(authHdr, marker)
		if i < 0 {
			return ""
		}
		rest := authHdr[i+len(marker):]
		if j := strings.IndexByte(rest, '"'); j >= 0 {
			return rest[:j]
		}
		return ""
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		devID := extractDevID(r.Header.Get("X-Emby-Authorization"))

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/emby/Users/AuthenticateByName":
			mu.Lock()
			loginCount++
			tok := fmt.Sprintf("tok-for-%s-%d", devID, loginCount)
			tokenByDevice[devID] = tok
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": tok,
				"User":        map[string]any{"Id": "up-uid-1", "Name": "alice"},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/emby/Users/up-uid-1/Views":
			tok := r.Header.Get("X-Emby-Token")
			mu.Lock()
			want := tokenByDevice[devID]
			viewsAuthPairs = append(viewsAuthPairs, [2]string{devID, tok})
			mu.Unlock()
			if want == "" || tok != want {
				http.Error(w, "DeviceId/Token mismatch", http.StatusForbidden)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items": []any{
					map[string]any{"Id": "up-lib-1", "Name": "Movies", "Type": "CollectionFolder"},
				},
			})

		case r.Method == http.MethodPost && r.URL.Path == "/emby/Items/up-movie-1/PlaybackInfo":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			if uid := r.URL.Query().Get("UserId"); uid != "" {
				pbBodyUserIDs = append(pbBodyUserIDs, uid)
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"PlaySessionId": "up-ps-1",
				"MediaSources": []any{
					map[string]any{"Id": "up-ms-1", "Container": "mkv", "DirectStreamUrl": "/videos/up-movie-1/original.mkv"},
				},
			})

		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	alice, dev1 := env.createUserAndDevice(t, "alice", "iphone-senplayer")
	dev2, err := env.devices.RegisterOrUpdate(ctx, alice.ID, device.ClientContext{
		ClientDeviceID: "atv-infuse",
		DeviceName:     "Apple TV",
		ClientName:     "Infuse",
		ClientVersion:  "8.0",
	})
	if err != nil {
		t.Fatalf("register dev2: %v", err)
	}

	// Pre-seed a diagnostic-style account token (bound to relay-gateway-default) PLUS password.
	up, acc := env.createAuthorizedUpstream(t, alice, "StrictEmby48", ts.URL, 10, "alice", "secret-pw", "diag-token-wrong-device", "up-uid-1")
	ipInfo := clientip.Info{ClientRealIP: "198.51.100.10", RelayInboundIP: "10.0.0.1"}

	// Device 1 must NOT reuse diag-token-wrong-device; it must authenticate under its own DeviceId.
	if _, err := env.svc.GetViews(ctx, alice.ID, dev1, ipInfo); err != nil {
		t.Fatalf("dev1 GetViews failed: %v", err)
	}
	env.cache.InvalidateUser(alice.ID)

	// Device 2 must ALSO authenticate under its own DeviceId and get its own independent encrypted token.
	if _, err := env.svc.GetViews(ctx, alice.ID, dev2, ipInfo); err != nil {
		t.Fatalf("dev2 GetViews failed: %v", err)
	}
	env.cache.InvalidateUser(alice.ID)

	// Device 1 calling again must reuse its own cached per-device token (no 3rd login, no mismatch with dev2).
	if _, err := env.svc.GetViews(ctx, alice.ID, dev1, ipInfo); err != nil {
		t.Fatalf("dev1 second GetViews failed: %v", err)
	}

	mu.Lock()
	gotLogins := loginCount
	mu.Unlock()
	if gotLogins != 2 {
		t.Fatalf("expected strictly 2 logins (one per device), got %d", gotLogins)
	}

	// Verify both device_authorizations rows hold distinct encrypted tokens.
	da1, err := env.devices.EnsureUpstreamIdentity(ctx, dev1, up, acc)
	if err != nil {
		t.Fatalf("EnsureUpstreamIdentity dev1: %v", err)
	}
	da2, err := env.devices.EnsureUpstreamIdentity(ctx, dev2, up, acc)
	if err != nil {
		t.Fatalf("EnsureUpstreamIdentity dev2: %v", err)
	}
	if !strings.HasPrefix(da1.EncryptedAccessToken, "v1:") || !strings.HasPrefix(da2.EncryptedAccessToken, "v1:") {
		t.Fatalf("expected encrypted per-device tokens, got da1=%q da2=%q", da1.EncryptedAccessToken, da2.EncryptedAccessToken)
	}
	t1, _ := env.accounts.DecryptToken(da1.EncryptedAccessToken)
	t2, _ := env.accounts.DecryptToken(da2.EncryptedAccessToken)
	if t1 == "" || t2 == "" || t1 == t2 {
		t.Fatalf("expected distinct decrypted per-device tokens, got t1=%q t2=%q", t1, t2)
	}

	// Verify ResolvePlayback rewrites body UserId to upstreamUserID instead of stripping it.
	vid, err := env.store.ResolveOrCreateVirtualItem(ctx, up.ID, "up-movie-1", "", &storage.VirtualItem{ItemType: "Movie", Title: "Test"})
	if err != nil {
		t.Fatalf("ResolveOrCreateVirtualItem: %v", err)
	}
	if _, err := env.svc.ResolvePlayback(ctx, alice.ID, dev1, ipInfo, vid, nil, []byte(`{"UserId":"`+alice.ID+`","IsPlayback":true}`), "/emby"); err != nil {
		t.Fatalf("ResolvePlayback: %v", err)
	}
	mu.Lock()
	gotBodyUIDs := append([]string(nil), pbBodyUserIDs...)
	mu.Unlock()
	if len(gotBodyUIDs) != 1 || gotBodyUIDs[0] != "up-uid-1" {
		t.Fatalf("expected PlaybackInfo body UserId rewritten to up-uid-1, got %v", gotBodyUIDs)
	}
}

func TestSharedAccountIsolationCredentialRotationCASAndDelayed401(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	var (
		mu              sync.Mutex
		loginGate       = make(chan struct{})
		loginStarted    = make(chan struct{})
		gateEnabled     bool
		loginCalls      int
		currentValidTok string
	)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/emby/Users/AuthenticateByName":
			mu.Lock()
			loginCalls++
			callNum := loginCalls
			shouldGate := gateEnabled
			mu.Unlock()
			if shouldGate {
				close(loginStarted)
				<-loginGate
			}
			tok := fmt.Sprintf("fresh-tok-%d", callNum)
			mu.Lock()
			currentValidTok = tok
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": tok,
				"User":        map[string]any{"Id": "up-shared-uid", "Name": "shared"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Users/up-shared-uid/Views":
			tok := r.Header.Get("X-Emby-Token")
			mu.Lock()
			valid := currentValidTok
			mu.Unlock()
			if tok != valid {
				http.Error(w, "token expired", http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items":            []any{map[string]any{"Id": "lib-1", "Name": "Movies", "Type": "CollectionFolder"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	alice, dev1 := env.createUserAndDevice(t, "alice-shared", "dev-a1")

	up := &storage.Upstream{
		Name:                  "SharedUp",
		BaseURL:               ts.URL,
		Enabled:               true,
		Priority:              10,
		ClientIPMode:          clientip.ModeStandard,
		AllowPrivateCIDRsJSON: `["127.0.0.1/32"]`,
		MaxPlaybackSessions:   5,
	}
	if err := env.store.CreateUpstream(ctx, up); err != nil {
		t.Fatalf("CreateUpstream: %v", err)
	}
	acc := &storage.UpstreamAccount{
		UpstreamID:          up.ID,
		Label:               "shared-acc",
		AuthMode:            "authorized_shared",
		UpstreamUserID:      "up-shared-uid",
		UpstreamUsername:    "shared-user",
		Enabled:             true,
		MaxPlaybackSessions: 5,
		Status:              "active",
	}
	if err := env.accounts.CreateAccount(ctx, acc, "pw-v1", "account-admin-tok"); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	if err := env.store.UpsertUserPermission(ctx, &storage.UserPermission{
		UserID:            alice.ID,
		UpstreamID:        up.ID,
		UpstreamAccountID: acc.ID,
		AccessMode:        "authorized_shared",
		CanPlayback:       true,
		Enabled:           true,
	}); err != nil {
		t.Fatalf("UpsertUserPermission: %v", err)
	}

	ipInfo := clientip.Info{ClientRealIP: "198.51.100.11", RelayInboundIP: "10.0.0.1"}

	// 1. Device login on authorized_shared account MUST NOT overwrite upstream_credentials.encrypted_access_token.
	if _, err := env.svc.GetViews(ctx, alice.ID, dev1, ipInfo); err != nil {
		t.Fatalf("GetViews #1 failed: %v", err)
	}
	_, decCreds, err := env.accounts.GetAccountCredentials(ctx, acc.ID)
	if err != nil {
		t.Fatalf("GetAccountCredentials: %v", err)
	}
	if decCreds.AccessToken != "account-admin-tok" {
		t.Fatalf("authorized_shared device login clobbered account token: got %q, want 'account-admin-tok'", decCreds.AccessToken)
	}

	// 2. CompareAndClearDeviceAuthorizationToken: a delayed 401 with old token T0 must NOT wipe
	// a concurrently refreshed token T1, and must return cleared=false with currentEncToken=T1.
	da, err := env.devices.EnsureUpstreamIdentity(ctx, dev1, up, acc)
	if err != nil {
		t.Fatalf("EnsureUpstreamIdentity: %v", err)
	}
	encT0 := da.EncryptedAccessToken
	encT1, err := env.accounts.EncryptToken("fresh-tok-concurrent")
	if err != nil {
		t.Fatalf("EncryptToken: %v", err)
	}
	if err := env.store.UpdateDeviceAuthorizationToken(ctx, da.ID, encT1); err != nil {
		t.Fatalf("UpdateDeviceAuthorizationToken: %v", err)
	}
	cleared, curTok, err := env.store.CompareAndClearDeviceAuthorizationToken(ctx, da.ID, encT0)
	if err != nil {
		t.Fatalf("CompareAndClearDeviceAuthorizationToken: %v", err)
	}
	if cleared || curTok != encT1 {
		t.Fatalf("expected stale token T0 clear to preserve T1: cleared=%v curTokMatches=%v", cleared, curTok == encT1)
	}

	// 3. Credential rotation CAS: rotate password while an in-flight login with old password is pending.
	// The stale login must fail CAS and must NOT repopulate device_authorizations.encrypted_access_token.
	if err := env.store.UpdateDeviceAuthorizationToken(ctx, da.ID, ""); err != nil {
		t.Fatalf("clear dev token: %v", err)
	}
	env.cache.InvalidateUser(alice.ID)

	mu.Lock()
	gateEnabled = true
	mu.Unlock()

	errCh := make(chan error, 1)
	go func() {
		_, callErr := env.svc.GetViews(ctx, alice.ID, dev1, ipInfo)
		errCh <- callErr
	}()

	<-loginStarted
	// Rotate password atomically (which also clears all device tokens for acc.ID).
	if err := env.accounts.UpdateCredentials(ctx, acc.ID, "pw-v2-rotated", ""); err != nil {
		t.Fatalf("UpdateCredentials: %v", err)
	}
	close(loginGate)

	if err := <-errCh; err == nil {
		t.Fatalf("expected stale in-flight login after credential rotation to fail CAS, got nil")
	}
	daAfter, err := env.devices.EnsureUpstreamIdentity(ctx, dev1, up, acc)
	if err != nil {
		t.Fatalf("EnsureUpstreamIdentity after rotation: %v", err)
	}
	if daAfter.EncryptedAccessToken != "" {
		t.Fatalf("stale in-flight login leaked old token onto rotated credential: %q", daAfter.EncryptedAccessToken)
	}
}

func TestVirtualLibraryFederationTenUpstreamsDeduplicationPaginationAndFailover(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	ipInfo := clientip.Info{ClientRealIP: "203.0.113.88", RelayInboundIP: "10.0.0.1"}

	alice, devAlice := env.createUserAndDevice(t, "alice-fed", "infuse-alice")
	bob, devBob := env.createUserAndDevice(t, "bob-fed", "senplayer-bob")

	var failUp1Playback atomic.Bool
	servers := make([]*httptest.Server, 0, 10)
	upstreams := make([]*storage.Upstream, 0, 10)

	// Launch 10 upstream Emby servers, EACH exposing 5 upstream libraries (50 raw upstream libraries total!).
	// Servers 0..4 all carry the EXACT SAME movie "Dune: Part Two" (TMDB 693134) plus 1 unique movie each.
	// Servers 0 & 1 also carry the EXACT SAME TV Series "Severance" (TVDB 371980) with Season 1 + overlapping/unique episodes.
	for i := 0; i < 10; i++ {
		idx := i
		libMovie := fmt.Sprintf("u%d-lib-movies", idx)
		libTV := fmt.Sprintf("u%d-lib-tv", idx)
		libAnime := fmt.Sprintf("u%d-lib-anime", idx)
		libDoc := fmt.Sprintf("u%d-lib-doc", idx)
		libVar := fmt.Sprintf("u%d-lib-var", idx)

		movieItems := []map[string]any{
			{
				"Id":             fmt.Sprintf("u%d-uniq-movie", idx),
				"ParentId":       libMovie,
				"Name":           fmt.Sprintf("Movie %02d Exclusive", idx),
				"SortName":       fmt.Sprintf("Movie %02d Exclusive", idx),
				"Type":           "Movie",
				"ProductionYear": 2010 + idx,
				"DateCreated":    fmt.Sprintf("2026-01-%02dT12:00:00Z", idx+1),
				"ProviderIds":    map[string]any{"Tmdb": fmt.Sprintf("9000%02d", idx)},
				"ImageTags":      map[string]any{"Primary": fmt.Sprintf("tag-u%d-uniq", idx)},
			},
		}
		if idx < 5 {
			title := "Dune: Part Two"
			if idx%2 == 1 {
				title = "沙丘2"
			}
			movieItems = append(movieItems, map[string]any{
				"Id":             fmt.Sprintf("u%d-dune2", idx),
				"ParentId":       libMovie,
				"Name":           title,
				"OriginalTitle":  "Dune: Part Two",
				"SortName":       "Dune Part Two",
				"Type":           "Movie",
				"ProductionYear": 2024,
				"DateCreated":    "2026-02-01T12:00:00Z",
				"ProviderIds":    map[string]any{"Tmdb": "693134"},
				"ImageTags":      map[string]any{"Primary": fmt.Sprintf("tag-dune-%d", idx)},
			})
		}

		tvItems := []map[string]any{}
		if idx < 2 {
			tvItems = append(tvItems, map[string]any{
				"Id":             fmt.Sprintf("u%d-series-sev", idx),
				"ParentId":       libTV,
				"Name":           "Severance",
				"Type":           "Series",
				"ProductionYear": 2022,
				"ProviderIds":    map[string]any{"Tvdb": "371980"},
			})
		}

		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == fmt.Sprintf("/emby/Users/up-u%d/Views", idx):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"TotalRecordCount": 5,
					"Items": []map[string]any{
						{"Id": libMovie, "Name": fmt.Sprintf("4K 电影 %d", idx), "CollectionType": "movies", "Type": "CollectionFolder"},
						{"Id": libTV, "Name": fmt.Sprintf("美剧 %d", idx), "CollectionType": "tvshows", "Type": "CollectionFolder"},
						{"Id": libAnime, "Name": fmt.Sprintf("日本动漫 %d", idx), "CollectionType": "tvshows", "Type": "CollectionFolder"},
						{"Id": libDoc, "Name": fmt.Sprintf("BBC 纪录片 %d", idx), "CollectionType": "movies", "Type": "CollectionFolder"},
						{"Id": libVar, "Name": fmt.Sprintf("热门综艺 %d", idx), "CollectionType": "tvshows", "Type": "CollectionFolder"},
					},
				})
			case r.URL.Path == fmt.Sprintf("/emby/Users/up-u%d/Items", idx):
				pid := r.URL.Query().Get("ParentId")
				st := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("SearchTerm")))
				switch {
				case st != "":
					matched := make([]map[string]any, 0)
					for _, it := range append(append([]map[string]any{}, movieItems...), tvItems...) {
						if strings.Contains(strings.ToLower(fmt.Sprint(it["Name"])), st) ||
							strings.Contains(strings.ToLower(fmt.Sprint(it["OriginalTitle"])), st) {
							matched = append(matched, it)
						}
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"TotalRecordCount": len(matched), "Items": matched})
				case pid == libMovie:
					_ = json.NewEncoder(w).Encode(map[string]any{"TotalRecordCount": len(movieItems), "Items": movieItems})
				case pid == libTV:
					_ = json.NewEncoder(w).Encode(map[string]any{"TotalRecordCount": len(tvItems), "Items": tvItems})
				default:
					_ = json.NewEncoder(w).Encode(map[string]any{"TotalRecordCount": 0, "Items": []any{}})
				}
			case r.URL.Path == fmt.Sprintf("/emby/Shows/u%d-series-sev/Seasons", idx):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"TotalRecordCount": 1,
					"Items": []map[string]any{
						{"Id": fmt.Sprintf("u%d-s1", idx), "SeriesId": fmt.Sprintf("u%d-series-sev", idx), "Name": "Season 1", "Type": "Season", "IndexNumber": 1},
					},
				})
			case r.URL.Path == fmt.Sprintf("/emby/Shows/u%d-series-sev/Episodes", idx):
				eps := []map[string]any{
					{
						"Id": fmt.Sprintf("u%d-s1e1", idx), "SeriesId": fmt.Sprintf("u%d-series-sev", idx),
						"SeasonId": fmt.Sprintf("u%d-s1", idx), "Name": "Good News About Hell",
						"Type": "Episode", "ParentIndexNumber": 1, "IndexNumber": 1,
					},
				}
				if idx == 1 {
					eps = append(eps, map[string]any{
						"Id": "u1-s1e2", "SeriesId": "u1-series-sev",
						"SeasonId": "u1-s1", "Name": "Half Loop",
						"Type": "Episode", "ParentIndexNumber": 1, "IndexNumber": 2,
					})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"TotalRecordCount": len(eps), "Items": eps})
			case r.URL.Path == "/emby/Search/Hints":
				hints := []map[string]any{}
				if idx < 5 {
					hints = append(hints, map[string]any{
						"ItemId": fmt.Sprintf("u%d-dune2", idx), "Id": fmt.Sprintf("u%d-dune2", idx),
						"Name": "Dune: Part Two", "ProductionYear": 2024, "Type": "Movie",
					})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"TotalRecordCount": len(hints), "SearchHints": hints})
			case r.URL.Path == fmt.Sprintf("/emby/Users/up-u%d/Items/u%d-dune2", idx, idx):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Id":   fmt.Sprintf("u%d-dune2", idx),
					"Name": "Dune: Part Two",
					"Type": "Movie",
					"MediaSources": []map[string]any{
						{
							"Id":        fmt.Sprintf("up-ms-%d", idx),
							"Name":      fmt.Sprintf("Up%d 4K REMUX", idx),
							"Container": "mkv",
							"Bitrate":   20_000_000 + int64(idx)*1_000_000,
						},
					},
				})
			case r.URL.Path == fmt.Sprintf("/emby/Items/u%d-dune2/PlaybackInfo", idx):
				if idx == 0 && failUp1Playback.Load() {
					w.WriteHeader(http.StatusBadGateway)
					_, _ = w.Write([]byte(`{"error":"upstream_down"}`))
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"PlaySessionId": fmt.Sprintf("up-ps-%d", idx),
					"MediaSources": []map[string]any{
						{
							"Id":        fmt.Sprintf("up-ms-%d", idx),
							"Name":      fmt.Sprintf("Up%d 4K REMUX", idx),
							"Container": "mkv",
							"Bitrate":   20_000_000 + int64(idx)*1_000_000,
						},
					},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		servers = append(servers, ts)
		t.Cleanup(ts.Close)

		up, _ := env.createAuthorizedUpstream(t, alice, fmt.Sprintf("Emby%02d", idx), ts.URL, 10+idx*10, fmt.Sprintf("alice%d", idx), "", fmt.Sprintf("tok-%d", idx), fmt.Sprintf("up-u%d", idx))
		upstreams = append(upstreams, up)
		// Only authorize Bob for Upstream 0 (with Bob's own upstream account for strict user isolation)!
		if idx == 0 {
			bobAcc := &storage.UpstreamAccount{
				UpstreamID:          up.ID,
				Label:               "bob-acc-0",
				AuthMode:            "user_binding",
				OwnerUserID:         &bob.ID,
				UpstreamUsername:    "bob0",
				UpstreamUserID:      "up-u0",
				Enabled:             true,
				MaxPlaybackSessions: 5,
				MaxDevices:          5,
				Status:              "active",
			}
			if err := env.accounts.CreateAccount(ctx, bobAcc, "", "tok-0"); err != nil {
				t.Fatalf("create bob account on up0: %v", err)
			}
			if err := env.store.UpsertUserPermission(ctx, &storage.UserPermission{
				UserID:            bob.ID,
				UpstreamID:        up.ID,
				UpstreamAccountID: bobAcc.ID,
				AccessMode:        "user_binding",
				CanPlayback:       true,
				Enabled:           true,
			}); err != nil {
				t.Fatalf("bind bob to up0: %v", err)
			}
		}
	}

	// 1. 10 upstreams × 5 libraries = 50 raw libraries -> Single Catalog returns ONLY Primary Catalog (Emby00)'s 5 real libraries!
	views, err := env.svc.GetViews(ctx, alice.ID, devAlice, ipInfo)
	if err != nil {
		t.Fatalf("GetViews with 10 upstreams: %v", err)
	}
	viewItems := views["Items"].([]any)
	if len(viewItems) != 5 {
		t.Fatalf("expected strictly Primary Catalog Emby00's 5 real libraries (NOT 50 raw libraries), got %d: %+v", len(viewItems), viewItems)
	}
	libIDByName := map[string]string{}
	for _, elem := range viewItems {
		m := elem.(map[string]any)
		name := m["Name"].(string)
		if strings.HasPrefix(name, "[") {
			t.Fatalf("raw upstream prefix leaked into view name: %q", name)
		}
		libIDByName[name] = m["Id"].(string)
	}
	moviesLibID := libIDByName["4K 电影 0"]
	tvLibID := libIDByName["美剧 0"]
	if moviesLibID == "" || tvLibID == "" {
		t.Fatalf("expected Primary Catalog real libraries present, got %+v", libIDByName)
	}

	// 2. Normal catalog browsing returns Primary Catalog Emby00's movies cleanly.
	primaryMoviesRes, err := env.svc.GetItems(ctx, alice.ID, devAlice, ipInfo, true, url.Values{
		"ParentId":  {moviesLibID},
		"Recursive": {"true"},
	})
	if err != nil {
		t.Fatalf("GetItems(primary movies): %v", err)
	}
	if total := intVal(primaryMoviesRes["TotalRecordCount"]); total != 2 {
		t.Fatalf("expected Primary Catalog Emby00 to return its 2 movies, got %d", total)
	}
	var duneVID string
	for _, elem := range primaryMoviesRes["Items"].([]any) {
		m := elem.(map[string]any)
		if m["Name"] == "Dune: Part Two" || m["Name"] == "沙丘2" {
			duneVID = m["Id"].(string)
		}
	}
	if duneVID == "" {
		t.Fatalf("expected Dune: Part Two in primary movies, got %+v", primaryMoviesRes)
	}

	// 3. Realtime federated search across ALL 10 upstreams deduplicates Dune: Part Two (on 5 upstreams) into 1 item!
	searchItemsRes, err := env.svc.GetItems(ctx, alice.ID, devAlice, ipInfo, true, url.Values{
		"SearchTerm": {"Dune"},
		"Recursive":  {"true"},
	})
	if err != nil {
		t.Fatalf("federated GetItems?SearchTerm=Dune: %v", err)
	}
	searchList := searchItemsRes["Items"].([]any)
	if len(searchList) != 1 || searchList[0].(map[string]any)["Id"] != duneVID {
		t.Fatalf("expected 1 deduplicated Dune item matching duneVID=%q across 5 upstreams, got %+v", duneVID, searchList)
	}

	// 4. TV hierarchy from Primary Catalog: 1 Series -> 1 Season -> Episodes!
	tvRes, err := env.svc.GetItems(ctx, alice.ID, devAlice, ipInfo, true, url.Values{"ParentId": {tvLibID}})
	if err != nil {
		t.Fatalf("GetItems(primary TV): %v", err)
	}
	tvList := tvRes["Items"].([]any)
	if len(tvList) != 1 {
		t.Fatalf("expected 1 Series from primary TV library, got %d (%+v)", len(tvList), tvList)
	}
	seriesVID := tvList[0].(map[string]any)["Id"].(string)

	seasonsRes, err := env.svc.GetSeasons(ctx, alice.ID, devAlice, ipInfo, seriesVID, nil)
	if err != nil {
		t.Fatalf("GetSeasons: %v", err)
	}
	seasonsList := seasonsRes["Items"].([]any)
	if len(seasonsList) != 1 {
		t.Fatalf("expected 1 Season from primary series, got %d (%+v)", len(seasonsList), seasonsList)
	}
	season1VID := seasonsList[0].(map[string]any)["Id"].(string)

	epsRes, err := env.svc.GetEpisodes(ctx, alice.ID, devAlice, ipInfo, seriesVID, url.Values{"SeasonId": {season1VID}})
	if err != nil {
		t.Fatalf("GetEpisodes: %v", err)
	}
	epsList := epsRes["Items"].([]any)
	if len(epsList) != 1 || intVal(epsList[0].(map[string]any)["IndexNumber"]) != 1 {
		t.Fatalf("expected 1 episode from Primary Catalog Emby00, got %+v", epsList)
	}

	// 5. Search Hints deduplication across 5 upstreams -> strictly 1 SearchHint!
	searchRes, err := env.svc.GetSearchHints(ctx, alice.ID, devAlice, ipInfo, url.Values{"SearchTerm": {"Dune"}})
	if err != nil {
		t.Fatalf("GetSearchHints: %v", err)
	}
	hints := searchRes["SearchHints"].([]any)
	if len(hints) != 1 || hints[0].(map[string]any)["ItemId"] != duneVID {
		t.Fatalf("expected 1 deduplicated SearchHint matching duneVID=%q, got %+v", duneVID, hints)
	}

	// 6. Playback failover + multi-upstream MediaSource aggregation!
	// First resolve with Upstream 0 failing -> must seamlessly fail over to another eligible upstream holding Dune!
	failUp1Playback.Store(true)
	pbFailover, err := env.svc.ResolvePlayback(ctx, alice.ID, devAlice, ipInfo, duneVID, nil, nil, "")
	if err != nil {
		t.Fatalf("ResolvePlayback failover failed: %v", err)
	}
	if pbFailover.Session.UpstreamID == upstreams[0].ID {
		t.Fatalf("expected failover away from failing Emby00 (%s), still got Emby00", upstreams[0].ID)
	}
	_, _ = env.sessMgr.Stop(ctx, pbFailover.Session.ID, alice.ID, 0)

	// Bring Upstream 0 back online -> Smart Auto resolves cleanly AND aggregates MediaSources from multiple upstreams!
	failUp1Playback.Store(false)
	pbPrimary, err := env.svc.ResolvePlayback(ctx, alice.ID, devAlice, ipInfo, duneVID, nil, nil, "")
	if err != nil {
		t.Fatalf("ResolvePlayback primary failed: %v", err)
	}
	msList := pbPrimary.Response["MediaSources"].([]any)
	if len(msList) < 2 {
		t.Fatalf("expected aggregated MediaSources from multiple upstreams (>=2), got %d (%+v)", len(msList), msList)
	}
	_, _ = env.sessMgr.Stop(ctx, pbPrimary.Session.ID, alice.ID, 0)

	// 7. Strict Per-User Upstream Isolation:
	// Bob (authorized only for Emby00) sees Emby00's movies via GetViews/GetItems and does NOT get Up1..9 exclusive movies via search!
	bobMovies, err := env.svc.GetItems(ctx, bob.ID, devBob, ipInfo, true, url.Values{"ParentId": {moviesLibID}})
	if err != nil {
		t.Fatalf("bob GetItems(Movies): %v", err)
	}
	if got := intVal(bobMovies["TotalRecordCount"]); got != 2 {
		t.Fatalf("Bob is only authorized for Up0 (2 movies), got %d: %+v", got, bobMovies)
	}
	bobSearch, err := env.svc.GetItems(ctx, bob.ID, devBob, ipInfo, true, url.Values{"SearchTerm": {"Movie 05"}, "Recursive": {"true"}})
	if err != nil {
		t.Fatalf("bob search: %v", err)
	}
	if got := len(bobSearch["Items"].([]any)); got != 0 {
		t.Fatalf("Bob must NOT see unauthorized Up5 exclusive movie via search, got %+v", bobSearch)
	}
}

func TestMultiUpstreamLiveMediaSourceAggregationAndQuotaOrdering(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	ipInfo := clientip.Info{ClientRealIP: "198.51.100.77"}
	alice, devAlice := env.createUserAndDevice(t, "alice-ms", "dev-ms-1")

	type spec struct {
		name           string
		priority       int
		maxSessions    int
		width, height  int
		codec          string
		videoRangeType string
		bitrate        int64
	}
	specs := []spec{
		{name: "UHD", priority: 10, maxSessions: 1, width: 3840, height: 1600, codec: "hevc", videoRangeType: "DOVI", bitrate: 48000000},
		{name: "proemby", priority: 20, maxSessions: 3, width: 3840, height: 2160, codec: "hevc", videoRangeType: "HDR10", bitrate: 28000000},
		{name: "nyamedia", priority: 30, maxSessions: 3, width: 1920, height: 1080, codec: "h264", videoRangeType: "SDR", bitrate: 12000000},
	}

	var upstreams []*storage.Upstream
	var accounts []*storage.UpstreamAccount
	for i, sp := range specs {
		idx := i
		sSpec := sp
		upUID := fmt.Sprintf("u-%d", idx)
		libID := fmt.Sprintf("lib-%d", idx)
		itemID := fmt.Sprintf("interstellar-%d", idx)
		msID := fmt.Sprintf("ms-%d", idx)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/emby/Users/" + upUID + "/Views":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"TotalRecordCount": 1,
					"Items": []map[string]any{
						{"Id": libID, "Name": "Movies", "CollectionType": "movies", "Type": "CollectionFolder", "IsFolder": true},
					},
				})
			case "/emby/Users/" + upUID + "/Items":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"TotalRecordCount": 1,
					"Items": []map[string]any{
						{
							"Id":             itemID,
							"Name":           "星际穿越",
							"OriginalTitle":  "Interstellar",
							"Type":           "Movie",
							"MediaType":      "Video",
							"ProductionYear": 2014,
							"ProviderIds":    map[string]any{"Tmdb": "157336", "Imdb": "tt0816692"},
							"ParentId":       libID,
						},
					},
				})
			case "/emby/Users/" + upUID + "/Items/" + itemID:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Id":             itemID,
					"Name":           "星际穿越",
					"OriginalTitle":  "Interstellar",
					"Type":           "Movie",
					"MediaType":      "Video",
					"ProductionYear": 2014,
					"ProviderIds":    map[string]any{"Tmdb": "157336", "Imdb": "tt0816692"},
					"ParentId":       libID,
					"MediaSources": []map[string]any{
						{
							"Id":        msID,
							"Name":      "Interstellar.mkv",
							"Container": "mkv",
							"Bitrate":   sSpec.bitrate,
							"MediaStreams": []map[string]any{
								{
									"Type":           "Video",
									"Codec":          sSpec.codec,
									"Width":          sSpec.width,
									"Height":         sSpec.height,
									"VideoRange":     "HDR",
									"VideoRangeType": sSpec.videoRangeType,
								},
							},
						},
					},
				})
			case "/emby/Items/" + itemID + "/PlaybackInfo":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"PlaySessionId": fmt.Sprintf("up-ps-%d", idx),
					"MediaSources": []map[string]any{
						{
							"Id":              msID,
							"Name":            "Interstellar.mkv",
							"Container":       "mkv",
							"Bitrate":         sSpec.bitrate,
							"DirectStreamUrl": fmt.Sprintf("/Videos/%s/stream.mkv?Static=true&MediaSourceId=%s", itemID, msID),
							"MediaStreams": []map[string]any{
								{
									"Type":           "Video",
									"Codec":          sSpec.codec,
									"Width":          sSpec.width,
									"Height":         sSpec.height,
									"VideoRange":     "HDR",
									"VideoRangeType": sSpec.videoRangeType,
								},
							},
						},
					},
				})
			default:
				t.Logf("unexpected mock request: %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)

		up := &storage.Upstream{
			Name:                  sSpec.name,
			BaseURL:               srv.URL,
			Enabled:               true,
			Priority:              sSpec.priority,
			MaxPlaybackSessions:   sSpec.maxSessions,
			AllowPrivateCIDRsJSON: `["127.0.0.1/32"]`,
		}
		if err := env.store.CreateUpstream(ctx, up); err != nil {
			t.Fatalf("create upstream %s: %v", sSpec.name, err)
		}
		_ = env.store.UpsertUpstreamHealth(ctx, &storage.UpstreamHealth{UpstreamID: up.ID, Status: "online", LatencyMS: 30 + idx*10})
		ownerID := alice.ID
		acc := &storage.UpstreamAccount{
			UpstreamID:          up.ID,
			Label:               "acc",
			AuthMode:            "user_binding",
			OwnerUserID:         &ownerID,
			UpstreamUsername:    "u",
			UpstreamUserID:      upUID,
			Status:              "active",
			Enabled:             true,
			MaxPlaybackSessions: sSpec.maxSessions,
		}
		if err := env.accounts.CreateAccount(ctx, acc, "", "tok"); err != nil {
			t.Fatalf("create account: %v", err)
		}
		if err := env.store.UpsertUserPermission(ctx, &storage.UserPermission{
			UserID:            alice.ID,
			UpstreamID:        up.ID,
			UpstreamAccountID: acc.ID,
			AccessMode:        "user_binding",
			CanPlayback:       true,
			Enabled:           true,
		}); err != nil {
			t.Fatalf("upsert perm: %v", err)
		}
		upstreams = append(upstreams, up)
		accounts = append(accounts, acc)
	}

	// Discover views & browse Movies -> must deduplicate into 1 VirtualItemID across all 3 upstreams.
	views, err := env.svc.GetViews(ctx, alice.ID, devAlice, ipInfo)
	if err != nil {
		t.Fatalf("GetViews: %v", err)
	}
	var moviesVLibID string
	for _, elem := range views["Items"].([]any) {
		m := elem.(map[string]any)
		if m["CollectionType"] == "movies" {
			moviesVLibID = stringVal(m["Id"])
		}
	}
	itemsRes, err := env.svc.GetItems(ctx, alice.ID, devAlice, ipInfo, true, url.Values{"ParentId": {moviesVLibID}})
	if err != nil {
		t.Fatalf("GetItems: %v", err)
	}
	items := itemsRes["Items"].([]any)
	if len(items) != 1 {
		t.Fatalf("expected 1 deduplicated Interstellar item, got %d", len(items))
	}
	interstellarVID := stringVal(items[0].(map[string]any)["Id"])

	// Occupy UHD's only playback slot (1/1 -> Quota Full) using a valid FK item & media source.
	busyVID, err := env.store.EnsureVirtualItemMapping(ctx, upstreams[0].ID, "busy-movie", "Movie", "Busy Movie")
	if err != nil {
		t.Fatalf("create busy item: %v", err)
	}
	busyMS, err := env.store.UpsertMediaSource(ctx, &storage.MediaSourceRecord{
		VirtualItemID:         busyVID,
		UpstreamID:            upstreams[0].ID,
		UpstreamItemID:        "busy-movie",
		UpstreamMediaSourceID: "busy-ms",
		Container:             "mkv",
	})
	if err != nil {
		t.Fatalf("create busy ms: %v", err)
	}
	occupier, err := env.sessMgr.CreateBoundSession(ctx, &storage.PlaybackSession{
		UserID:                alice.ID,
		DeviceID:              devAlice.ID,
		VirtualItemID:         busyVID,
		VirtualMediaSourceID:  busyMS.ID,
		UpstreamID:            upstreams[0].ID,
		UpstreamAccountID:     accounts[0].ID,
		UpstreamItemID:        "busy-movie",
		UpstreamMediaSourceID: "busy-ms",
		PlayMethod:            "DirectStream",
		ItemTitle:             "Occupier",
	})
	if err != nil {
		t.Fatalf("occupy UHD quota: %v", err)
	}
	defer func() { _, _ = env.sessMgr.Stop(ctx, occupier.ID, alice.ID, 0) }()

	// Calling GetItem WITHOUT prior probing must concurrently probe all 3 upstreams and return all 3 sources
	// ordered: proemby (4K HDR10, auto primary) -> nyamedia (1080P, standby) -> UHD (4K Dolby Vision [Quota Full]).
	detail, err := env.svc.GetItem(ctx, alice.ID, devAlice, ipInfo, interstellarVID, nil)
	if err != nil {
		t.Fatalf("GetItem: %v", err)
	}
	detailSources, _ := detail["MediaSources"].([]any)
	if len(detailSources) != 3 {
		t.Fatalf("expected 3 aggregated MediaSources from GetItem, got %d: %+v", len(detailSources), detailSources)
	}
	n0 := stringVal(detailSources[0].(map[string]any)["Name"])
	n1 := stringVal(detailSources[1].(map[string]any)["Name"])
	n2 := stringVal(detailSources[2].(map[string]any)["Name"])
	if !strings.Contains(n0, "proemby") || !strings.Contains(n0, "4K HDR10") {
		t.Fatalf("expected MediaSources[0] to be proemby 4K HDR10, got %q", n0)
	}
	if !strings.Contains(n1, "nyamedia") || !strings.Contains(n1, "1080P") {
		t.Fatalf("expected MediaSources[1] to be nyamedia 1080P, got %q", n1)
	}
	if !strings.Contains(n2, "UHD") || !strings.Contains(n2, "4K Dolby Vision") || !strings.Contains(n2, "Quota Full") {
		t.Fatalf("expected MediaSources[2] to be UHD 4K Dolby Vision [Quota Full], got %q", n2)
	}

	// ResolvePlayback must automatically skip quota-full UHD, select proemby, and return all 3 sources.
	pb, err := env.svc.ResolvePlayback(ctx, alice.ID, devAlice, ipInfo, interstellarVID, nil, nil, "/emby")
	if err != nil {
		t.Fatalf("ResolvePlayback: %v", err)
	}
	defer func() { _, _ = env.sessMgr.Stop(ctx, pb.Session.ID, alice.ID, 0) }()
	if pb.Session.UpstreamID != upstreams[1].ID {
		t.Fatalf("expected scheduler to select proemby (%s), got %s", upstreams[1].ID, pb.Session.UpstreamID)
	}
	pbSources, _ := pb.Response["MediaSources"].([]any)
	if len(pbSources) != 3 {
		t.Fatalf("expected 3 aggregated MediaSources in PlaybackInfo, got %d: %+v", len(pbSources), pbSources)
	}
}

func TestPlaybackInfoDoesNotAdvertiseSameOriginTokenizedURL(t *testing.T) {
	const upToken = "ORIGIN_DIRECT_TOKEN_AABBCC"
	env := newTestEnv(t)
	ctx := context.Background()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/emby")
		switch {
		case strings.Contains(path, "/PlaybackInfo"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"PlaySessionId": "up-ps-direct",
				"MediaSources": []map[string]any{
					{"Id": "up-ms-direct", "Container": "mkv", "Bitrate": 8_000_000},
				},
			})
		case strings.Contains(path, "/stream"):
			hdrTok := strings.TrimSpace(r.Header.Get("X-Emby-Token"))
			if hdrTok != "" && hdrTok != upToken {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte("Access token is invalid or expired."))
				return
			}
			if hdrTok == "" && r.URL.Query().Get("api_key") != upToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "video/x-matroska")
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Range", "bytes 0-15/100")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("ORIGIN-DIRECT-OK"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(origin.Close)

	alice, dev := env.createUserAndDevice(t, "alice-direct-inject", "sen-direct-inject")
	dev.ClientName = "SenPlayer"
	up, _ := env.createAuthorizedUpstream(t, alice, "ChilledOrigin", origin.URL, 10, "alice", "", upToken, "up-u-direct")
	up.AllowDirectRedirect = true
	up.AllowTokenRedirect = true
	up.TransportMode = transport.PolicyAuto
	if err := env.store.UpdateUpstream(ctx, up); err != nil {
		t.Fatalf("UpdateUpstream: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tm := transport.NewManager(env.store, env.upClient, config.Default().Transport, nil, logger)
	tm.SetAllowPrivateRedirectTargetsForTest(true)
	env.svc.SetTransportManager(tm)

	vid, err := env.store.ResolveOrCreateVirtualItem(ctx, up.ID, "up-mov-direct", "", &storage.VirtualItem{
		ItemType: "Movie",
		Title:    "Origin Direct Film",
	})
	if err != nil {
		t.Fatalf("ResolveOrCreateVirtualItem: %v", err)
	}

	ipInfo := clientip.Info{ClientRealIP: "198.51.100.20", RelayInboundIP: "10.0.0.1"}
	res, err := env.svc.ResolvePlayback(ctx, alice.ID, dev, ipInfo, vid, nil, nil, "/emby")
	if err != nil {
		t.Fatalf("ResolvePlayback: %v", err)
	}
	t.Cleanup(func() { _, _ = env.sessMgr.Stop(ctx, res.Session.ID, alice.ID, 0) })

	directURL, _ := res.Response["MediaSources"].([]any)[0].(map[string]any)["DirectStreamUrl"].(string)
	if !strings.HasPrefix(directURL, origin.URL) {
		t.Fatalf("expected origin DirectStreamUrl for tokenized origin-direct, got %q", directURL)
	}
	if !strings.Contains(directURL, "api_key=") {
		t.Fatalf("origin DirectStreamUrl missing api_key: %q", directURL)
	}

	streamer := proxy.NewStreamer(env.upClient, env.sessMgr, nil, logger)
	streamer.SetTransportManager(tm)
	cc, err := env.svc.BuildSessionCallContext(ctx, res.Session, dev, ipInfo)
	if err != nil {
		t.Fatalf("BuildSessionCallContext: %v", err)
	}
	cc.Upstream.AllowTokenRedirect = true
	cc.Upstream.AllowDirectRedirect = true
	cc.Upstream.TransportMode = transport.PolicyAuto
	cc.AccessToken = upToken

	hdrReq := httptest.NewRequest(http.MethodGet, "/emby/Videos/"+vid+"/stream.mkv", nil)
	hdrReq.Header.Set("Range", "bytes=0-15")
	hdrReq.Header.Set("X-Emby-Token", "RELAY_LOCAL_USER_TOKEN_XYZ")
	hdrReq.Header.Set("User-Agent", "SenPlayer/6.2.3")
	hdrRec := httptest.NewRecorder()
	streamer.ServeVideoStream(hdrRec, hdrReq, res.Session, cc, "mkv")
	if hdrRec.Code != http.StatusPartialContent || hdrRec.Body.String() != "ORIGIN-DIRECT-OK" {
		t.Fatalf("header-auth stream expected proxy 206 ORIGIN-DIRECT-OK, got %d %q", hdrRec.Code, hdrRec.Body.String())
	}
	if loc := hdrRec.Header().Get("Location"); loc != "" {
		t.Fatalf("header-auth stream must not 302 (Location=%q)", loc)
	}
}

func TestPlaybackInfoAdvertisesCrossOriginCDNURL(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/x-matroska")
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Range", "bytes 0-15/16")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("CCCCCCCCCCCCCCCC"))
	}))
	t.Cleanup(cdn.Close)

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/emby")
		switch {
		case strings.Contains(path, "/PlaybackInfo"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaSources": []map[string]any{{"Id": "ms-cdn", "Container": "mkv"}},
			})
		case strings.Contains(path, "/stream"):
			w.Header().Set("Location", cdn.URL+"/file.mkv?sign=ok&expires=1999999999")
			w.WriteHeader(http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(origin.Close)

	alice, dev := env.createUserAndDevice(t, "alice-cdn-inject", "sen-cdn-inject")
	up, _ := env.createAuthorizedUpstream(t, alice, "CDNOrigin", origin.URL, 10, "alice", "", "tok-cdn", "up-u-cdn")
	up.AllowDirectRedirect = true
	up.DirectCDNDetected = true
	up.DirectRedirectStatus = transport.StatusSupported
	up.TransportMode = transport.PolicyAuto
	if err := env.store.UpdateUpstream(ctx, up); err != nil {
		t.Fatalf("UpdateUpstream: %v", err)
	}
	cdnExp := time.Now().UTC().Add(time.Hour)
	if err := env.store.SaveUpstreamTransportCheck(ctx, &storage.UpstreamTransportCheck{
		UpstreamID:      up.ID,
		Status:          transport.StatusSupported,
		HasCDNRedirect:  true,
		SafeRedirectURL: true,
		RangeSupported:  true,
		RecommendedMode: "auto",
		ExpiresAt:       &cdnExp,
	}); err != nil {
		t.Fatalf("SaveUpstreamTransportCheck: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tm := transport.NewManager(env.store, env.upClient, config.Default().Transport, nil, logger)
	tm.SetAllowPrivateRedirectTargetsForTest(true)
	env.svc.SetTransportManager(tm)

	vid, err := env.store.ResolveOrCreateVirtualItem(ctx, up.ID, "up-mov-cdn", "", &storage.VirtualItem{ItemType: "Movie", Title: "CDN Film"})
	if err != nil {
		t.Fatalf("ResolveOrCreateVirtualItem: %v", err)
	}
	res, err := env.svc.ResolvePlayback(ctx, alice.ID, dev, clientip.Info{ClientRealIP: "198.51.100.22"}, vid, nil, nil, "/emby")
	if err != nil {
		t.Fatalf("ResolvePlayback: %v", err)
	}
	t.Cleanup(func() { _, _ = env.sessMgr.Stop(ctx, res.Session.ID, alice.ID, 0) })
	directURL, _ := res.Response["MediaSources"].([]any)[0].(map[string]any)["DirectStreamUrl"].(string)
	if !strings.HasPrefix(directURL, "/emby/Videos/"+vid+"/stream") {
		t.Fatalf("CDN DirectStreamUrl must stay on Relay so /Videos/stream can 302/proxy, got %q", directURL)
	}
	if strings.Contains(directURL, cdn.URL) {
		t.Fatalf("must not advertise CDN URL in PlaybackInfo: %q", directURL)
	}
}

func TestPlaybackInfoKeepsRelayURLWhenTokenRedirectDisabled(t *testing.T) {
	const upToken = "ORIGIN_NO_INJECT_TOKEN"
	env := newTestEnv(t)
	ctx := context.Background()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/emby")
		switch {
		case strings.Contains(path, "/PlaybackInfo"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaSources": []map[string]any{{"Id": "ms-off", "Container": "mkv"}},
			})
		case strings.Contains(path, "/stream"):
			if r.Header.Get("X-Emby-Token") != upToken && r.URL.Query().Get("api_key") != upToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "video/x-matroska")
			w.Header().Set("Content-Range", "bytes 0-3/4")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("DATA"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(origin.Close)

	alice, dev := env.createUserAndDevice(t, "alice-no-inject", "dev-no-inject")
	up, _ := env.createAuthorizedUpstream(t, alice, "NoTokenRedirect", origin.URL, 10, "alice", "", upToken, "up-u-off")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tm := transport.NewManager(env.store, env.upClient, config.Default().Transport, nil, logger)
	tm.SetAllowPrivateRedirectTargetsForTest(true)
	env.svc.SetTransportManager(tm)

	vid, err := env.store.ResolveOrCreateVirtualItem(ctx, up.ID, "up-mov-off", "", &storage.VirtualItem{ItemType: "Movie", Title: "No Inject"})
	if err != nil {
		t.Fatalf("ResolveOrCreateVirtualItem: %v", err)
	}
	res, err := env.svc.ResolvePlayback(ctx, alice.ID, dev, clientip.Info{ClientRealIP: "198.51.100.21"}, vid, nil, nil, "/emby")
	if err != nil {
		t.Fatalf("ResolvePlayback: %v", err)
	}
	t.Cleanup(func() { _, _ = env.sessMgr.Stop(ctx, res.Session.ID, alice.ID, 0) })
	directURL, _ := res.Response["MediaSources"].([]any)[0].(map[string]any)["DirectStreamUrl"].(string)
	if !strings.HasPrefix(directURL, "/emby/Videos/"+vid+"/stream") {
		t.Fatalf("without allow_token_redirect DirectStreamUrl must stay on Relay, got %q", directURL)
	}
	if strings.Contains(directURL, upToken) {
		t.Fatalf("leaked upstream token in DirectStreamUrl: %q", directURL)
	}
}
