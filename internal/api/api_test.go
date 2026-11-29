package api_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"relay/internal/account"
	"relay/internal/api"
	"relay/internal/auth"
	"relay/internal/clientip"
	"relay/internal/config"
	"relay/internal/device"
	"relay/internal/metrics"
	"relay/internal/quota"
	"relay/internal/session"
	"relay/internal/storage"
	"relay/internal/transport"
	"relay/internal/upstream"
	"relay/migrations"
)

type testEnv struct {
	t        *testing.T
	cfg      *config.Config
	store    *storage.Store
	authSvc  *auth.Service
	acctSvc  *account.Service
	devMgr   *device.Manager
	quotaMgr *quota.Manager
	sessMgr  *session.Manager
	upClient *upstream.Client
	transport *transport.Manager
	resolver *clientip.Resolver
	metrics  *metrics.Collector
	handler  *api.Handler
	router   http.Handler
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()

	dbPath := filepath.Join(t.TempDir(), "relay-test.db")
	store, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if err := store.Migrate(context.Background(), migrations.FS); err != nil {
		t.Fatalf("store.Migrate: %v", err)
	}

	cfg := config.Default()
	cfg.Server.ServerName = "Relay Test Gateway"
	cfg.Server.PublicURL = "https://relay.test.local"
	cfg.Security.TrustedProxies = []string{"127.0.0.1/32", "::1/128"}
	cfg.Security.MaskLogIPs = true

	authSvc, err := auth.NewService(store, cfg.Security)
	if err != nil {
		t.Fatalf("auth.NewService: %v", err)
	}

	masterKey := bytes.Repeat([]byte{0x42}, 32)
	cipher, err := account.NewCipher(masterKey)
	if err != nil {
		t.Fatalf("account.NewCipher: %v", err)
	}
	acctSvc := account.NewService(store, cipher)

	devMgr := device.NewManager(store)
	collector := metrics.NewCollector(store, 10*time.Second)
	quotaMgr := quota.NewManager(store, collector, 3*time.Minute)
	sessMgr := session.NewManager(store, quotaMgr)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	upClient := upstream.NewClient(logger)
	t.Cleanup(upClient.Close)

	resolver, err := clientip.NewResolver(cfg.Security.TrustedProxies)
	if err != nil {
		t.Fatalf("clientip.NewResolver: %v", err)
	}

	transportMgr := transport.NewManager(store, upClient, cfg.Transport, nil, logger)

	h := api.NewHandler(api.Deps{
		Config:         cfg,
		Store:          store,
		Auth:           authSvc,
		Accounts:       acctSvc,
		Devices:        devMgr,
		Quota:          quotaMgr,
		Sessions:       sessMgr,
		UpstreamClient: upClient,
		Transport:      transportMgr,
		IPResolver:     resolver,
		Metrics:        collector,
		StartedAt:      time.Now().UTC().Add(-42 * time.Second),
		Logger:         logger,
	})

	r := chi.NewRouter()
	r.Use(resolver.Middleware)
	h.RegisterRoutes(r)

	return &testEnv{
		t:         t,
		cfg:       cfg,
		store:     store,
		authSvc:   authSvc,
		acctSvc:   acctSvc,
		devMgr:    devMgr,
		quotaMgr:  quotaMgr,
		sessMgr:   sessMgr,
		upClient:  upClient,
		transport: transportMgr,
		resolver: resolver,
		metrics:  collector,
		handler:  h,
		router:   r,
	}
}

func (e *testEnv) doJSON(method, path string, body any, token string, extraHeaders map[string]string) *httptest.ResponseRecorder {
	e.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			e.t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	req.RemoteAddr = "127.0.0.1:54321"
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	return rec
}

func decodeBody(t *testing.T, rec *httptest.ResponseRecorder, dst any) {
	t.Helper()
	if err := json.Unmarshal(rec.Body.Bytes(), dst); err != nil {
		t.Fatalf("decode response body (status=%d, body=%q): %v", rec.Code, rec.Body.String(), err)
	}
}

func (e *testEnv) bootstrapAdmin() (adminID, adminToken, adminCSRF string) {
	e.t.Helper()
	setupTok := e.authSvc.SetupToken()
	if setupTok == "" {
		e.t.Fatal("expected non-empty initial setup token")
	}
	rec := e.doJSON(http.MethodPost, "/api/v1/setup/admin", map[string]any{
		"setup_token":  setupTok,
		"username":     "rootadmin",
		"display_name": "Root Admin",
		"password":     "AdminStrongPass!2026",
	}, "", nil)
	if rec.Code != http.StatusCreated {
		e.t.Fatalf("bootstrap admin status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
		Token     string `json:"token"`
		CSRFToken string `json:"csrf_token"`
	}
	decodeBody(e.t, rec, &resp)
	return resp.User.ID, resp.Token, resp.CSRFToken
}

func TestSetupLoginMeLogoutAndCSRF(t *testing.T) {
	env := newTestEnv(t)

	// 1. Setup status before bootstrap.
	rec := env.doJSON(http.MethodGet, "/api/v1/setup/status", nil, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /setup/status = %d, want 200", rec.Code)
	}
	var statusResp struct {
		SetupRequired bool   `json:"setup_required"`
		ServerName    string `json:"server_name"`
		Version       string `json:"version"`
	}
	decodeBody(t, rec, &statusResp)
	if !statusResp.SetupRequired || statusResp.ServerName != "Relay Test Gateway" || statusResp.Version != config.Version {
		t.Fatalf("unexpected setup status: %+v", statusResp)
	}

	// 2. Invalid setup token -> 403.
	wrongTok := "0000000000000000000000000000000000000000000000000000000000000000"
	rec = env.doJSON(http.MethodPost, "/api/v1/setup/admin", map[string]any{
		"setup_token": wrongTok,
		"username":    "admin",
		"password":    "AdminStrongPass!2026",
	}, "", nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("invalid setup token status = %d, want 403", rec.Code)
	}

	// 3. Weak admin password -> 400.
	rec = env.doJSON(http.MethodPost, "/api/v1/setup/admin", map[string]any{
		"setup_token": env.authSvc.SetupToken(),
		"username":    "admin",
		"password":    "short123",
	}, "", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("weak admin password status = %d, want 400", rec.Code)
	}

	// 4. Valid bootstrap -> 201 + token + csrf_token, no password_hash exposed.
	setupToken := env.authSvc.SetupToken()
	rec = env.doJSON(http.MethodPost, "/api/v1/setup/admin", map[string]any{
		"setup_token":  setupToken,
		"username":     "admin",
		"display_name": "Gateway Admin",
		"password":     "AdminStrongPass!2026",
	}, "", map[string]string{"X-Forwarded-For": "203.0.113.77"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("setup/admin = %d, want 201: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "password_hash") || strings.Contains(rec.Body.String(), "argon2id") {
		t.Fatalf("setup/admin response leaked password hash: %s", rec.Body.String())
	}

	var setupResp struct {
		User struct {
			ID       string `json:"id"`
			Username string `json:"username"`
			Role     string `json:"role"`
		} `json:"user"`
		Token     string `json:"token"`
		CSRFToken string `json:"csrf_token"`
	}
	decodeBody(t, rec, &setupResp)
	if setupResp.User.Role != "admin" || setupResp.Token == "" || setupResp.CSRFToken == "" {
		t.Fatalf("unexpected setup response: %+v", setupResp)
	}

	// 5. Re-running setup -> 409 Conflict.
	rec = env.doJSON(http.MethodPost, "/api/v1/setup/admin", map[string]any{
		"setup_token": setupToken,
		"username":    "admin2",
		"password":    "AdminStrongPass!2026",
	}, "", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("repeat setup/admin = %d, want 409", rec.Code)
	}

	// 6. Setup status now reports setup_required=false.
	rec = env.doJSON(http.MethodGet, "/api/v1/setup/status", nil, "", nil)
	decodeBody(t, rec, &statusResp)
	if statusResp.SetupRequired {
		t.Fatalf("expected setup_required=false after bootstrap")
	}

	// 7. Login with invalid credentials -> 401.
	rec = env.doJSON(http.MethodPost, "/api/v1/auth/login", map[string]any{
		"username": "admin",
		"password": "WrongPassword999",
	}, "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad login = %d, want 401", rec.Code)
	}

	// 8. Login with valid credentials -> 200.
	rec = env.doJSON(http.MethodPost, "/api/v1/auth/login", map[string]any{
		"username": "admin",
		"password": "AdminStrongPass!2026",
	}, "", map[string]string{"X-Forwarded-For": "203.0.113.88"})
	if rec.Code != http.StatusOK {
		t.Fatalf("valid login = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var loginResp struct {
		User struct {
			ID       string `json:"id"`
			Username string `json:"username"`
		} `json:"user"`
		Token     string `json:"token"`
		CSRFToken string `json:"csrf_token"`
	}
	decodeBody(t, rec, &loginResp)
	if loginResp.Token == "" || !auth.VerifyCSRF(loginResp.Token, loginResp.CSRFToken) {
		t.Fatalf("invalid token/csrf pair from login")
	}

	// 9. GET /auth/me without token -> 401; with valid token -> 200.
	if rec := env.doJSON(http.MethodGet, "/api/v1/auth/me", nil, "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthed /auth/me = %d, want 401", rec.Code)
	}
	rec = env.doJSON(http.MethodGet, "/api/v1/auth/me", nil, loginResp.Token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("authed /auth/me = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var meResp struct {
		User struct {
			Username string `json:"username"`
		} `json:"user"`
		PublicURL    string `json:"public_url"`
		EmbyEndpoint string `json:"emby_endpoint"`
		ServerName   string `json:"server_name"`
		Version      string `json:"version"`
	}
	decodeBody(t, rec, &meResp)
	if meResp.User.Username != "admin" || meResp.PublicURL != "https://relay.test.local" || meResp.EmbyEndpoint != "https://relay.test.local" {
		t.Fatalf("unexpected /auth/me response: %+v", meResp)
	}

	// 10. Emby-typed token must NOT be accepted on web /api/v1 endpoints.
	embyTok, _, err := env.authSvc.IssueToken(context.Background(), loginResp.User.ID, nil, "emby", "infuse")
	if err != nil {
		t.Fatalf("IssueToken emby: %v", err)
	}
	if rec := env.doJSON(http.MethodGet, "/api/v1/auth/me", nil, embyTok, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("emby token on /auth/me = %d, want 401", rec.Code)
	}

	// 11. Mismatched X-CSRF-Token on mutating request -> 403.
	rec = env.doJSON(http.MethodPost, "/api/v1/auth/logout", nil, loginResp.Token, map[string]string{
		"X-CSRF-Token": "forged-csrf-token",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("bad CSRF on logout = %d, want 403", rec.Code)
	}

	// 12. Valid logout -> 204, token is immediately revoked.
	rec = env.doJSON(http.MethodPost, "/api/v1/auth/logout", nil, loginResp.Token, map[string]string{
		"X-CSRF-Token": loginResp.CSRFToken,
	})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("logout = %d, want 204", rec.Code)
	}
	if rec := env.doJSON(http.MethodGet, "/api/v1/auth/me", nil, loginResp.Token, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("/auth/me after logout = %d, want 401", rec.Code)
	}

	// 13. Audit logs must mask IPs (203.0.113.0) and never contain secrets/tokens.
	logsRec := env.doJSON(http.MethodGet, "/api/v1/logs?category=auth&limit=20", nil, setupResp.Token, nil)
	if logsRec.Code != http.StatusOK {
		t.Fatalf("GET /logs = %d, want 200: %s", logsRec.Code, logsRec.Body.String())
	}
	logsRaw := logsRec.Body.String()
	if strings.Contains(logsRaw, setupToken) || strings.Contains(logsRaw, "AdminStrongPass!2026") || strings.Contains(logsRaw, loginResp.Token) {
		t.Fatalf("audit logs leaked secret material: %s", logsRaw)
	}
	if strings.Contains(logsRaw, "203.0.113.88") || !strings.Contains(logsRaw, "203.0.113.0") {
		t.Fatalf("expected masked IP 203.0.113.0 in audit logs, got: %s", logsRaw)
	}

	// 14. Oversized JSON payload (> 1 MiB) rejected with 413.
	bigBody := bytes.NewReader([]byte(`{"username":"` + strings.Repeat("a", 1<<20+64) + `","password":"x"}`))
	bigReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bigBody)
	bigReq.Header.Set("Content-Type", "application/json")
	bigRec := httptest.NewRecorder()
	env.router.ServeHTTP(bigRec, bigReq)
	if bigRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status = %d, want 413", bigRec.Code)
	}
}

func TestAdminVsRegularUserRBACAndSessionIsolation(t *testing.T) {
	env := newTestEnv(t)
	adminID, adminToken, _ := env.bootstrapAdmin()

	// Create two regular users: alice and bob.
	createUser := func(username, password string) string {
		rec := env.doJSON(http.MethodPost, "/api/v1/users", map[string]any{
			"username":                username,
			"display_name":            strings.ToUpper(username),
			"password":                password,
			"role":                    "user",
			"auth_mode":               "user_binding",
			"enabled":                 true,
			"max_concurrent_sessions": 3,
			"max_devices":             5,
		}, adminToken, nil)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create user %s = %d: %s", username, rec.Code, rec.Body.String())
		}
		var out struct {
			User storage.User `json:"user"`
		}
		decodeBody(t, rec, &out)
		return out.User.ID
	}

	// Weak user password rejected with 400.
	if rec := env.doJSON(http.MethodPost, "/api/v1/users", map[string]any{
		"username": "weakuser",
		"password": "123",
		"role":     "user",
	}, adminToken, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("weak user password = %d, want 400", rec.Code)
	}

	aliceID := createUser("alice", "AlicePass!2026")
	bobID := createUser("bob", "BobPass!2026")

	// Login as alice.
	loginRec := env.doJSON(http.MethodPost, "/api/v1/auth/login", map[string]any{
		"username": "alice",
		"password": "AlicePass!2026",
	}, "", nil)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("alice login = %d: %s", loginRec.Code, loginRec.Body.String())
	}
	var aliceAuth struct {
		Token string `json:"token"`
	}
	decodeBody(t, loginRec, &aliceAuth)

	// Regular user MUST receive 403 on every admin route (including SSE).
	adminChecks := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/overview"},
		{http.MethodGet, "/api/v1/events?token=" + aliceAuth.Token},
		{http.MethodGet, "/api/v1/upstreams"},
		{http.MethodPost, "/api/v1/upstreams"},
		{http.MethodGet, "/api/v1/users"},
		{http.MethodPost, "/api/v1/users"},
		{http.MethodGet, "/api/v1/devices"},
		{http.MethodGet, "/api/v1/sessions"},
		{http.MethodGet, "/api/v1/logs"},
		{http.MethodGet, "/api/v1/settings"},
		{http.MethodPut, "/api/v1/settings"},
	}
	for _, tc := range adminChecks {
		rec := env.doJSON(tc.method, tc.path, nil, aliceAuth.Token, nil)
		if rec.Code != http.StatusForbidden {
			t.Errorf("regular user %s %s = %d, want 403 (body=%s)", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// Create upstream + account + bind alice and bob.
	upRec := env.doJSON(http.MethodPost, "/api/v1/upstreams", map[string]any{
		"name":     "Main Emby",
		"base_url": "https://emby.example.com",
		"account": map[string]any{
			"label":                 "Shared Authorized Pool",
			"auth_mode":             "authorized_shared",
			"upstream_username":     "pool_user",
			"password":              "SuperSecretUpstreamPw!",
			"max_playback_sessions": 5,
			"max_devices":           10,
			"enabled":               true,
		},
	}, adminToken, nil)
	if upRec.Code != http.StatusCreated {
		t.Fatalf("create upstream = %d: %s", upRec.Code, upRec.Body.String())
	}
	var upCreated struct {
		Upstream struct {
			ID string `json:"id"`
		} `json:"upstream"`
		Accounts []struct {
			ID string `json:"id"`
		} `json:"accounts"`
	}
	decodeBody(t, upRec, &upCreated)
	upstreamID := upCreated.Upstream.ID
	accountID := upCreated.Accounts[0].ID

	// Bind alice to upstream.
	permRec := env.doJSON(http.MethodPut, "/api/v1/users/"+aliceID+"/permissions", map[string]any{
		"upstream_id":         upstreamID,
		"upstream_account_id": accountID,
		"access_mode":         "authorized_shared",
		"can_playback":        true,
		"enabled":             true,
	}, adminToken, nil)
	if permRec.Code != http.StatusOK {
		t.Fatalf("bind alice permission = %d: %s", permRec.Code, permRec.Body.String())
	}

	// Seed devices, virtual item, media source, and active playback sessions for both alice and bob.
	ctx := context.Background()
	aliceDev, err := env.devMgr.RegisterOrUpdate(ctx, aliceID, device.ClientContext{
		ClientDeviceID: "alice-appletv",
		DeviceName:     "Alice Apple TV",
		ClientName:     "Infuse",
		ClientVersion:  "8.0",
	})
	if err != nil {
		t.Fatalf("register alice device: %v", err)
	}
	bobDev, err := env.devMgr.RegisterOrUpdate(ctx, bobID, device.ClientContext{
		ClientDeviceID: "bob-ipad",
		DeviceName:     "Bob iPad",
		ClientName:     "VidHub",
		ClientVersion:  "2.1",
	})
	if err != nil {
		t.Fatalf("register bob device: %v", err)
	}

	vid, err := env.store.ResolveOrCreateVirtualItem(ctx, upstreamID, "item-1", "lib-1", &storage.VirtualItem{
		ItemType:     "Movie",
		Title:        "Interstellar",
		RuntimeTicks: 100_000_000_000,
	})
	if err != nil {
		t.Fatalf("ResolveOrCreateVirtualItem: %v", err)
	}
	ms, err := env.store.UpsertMediaSource(ctx, &storage.MediaSourceRecord{
		VirtualItemID:         vid,
		UpstreamID:            upstreamID,
		UpstreamItemID:        "item-1",
		UpstreamMediaSourceID: "src-1",
		Container:             "mkv",
	})
	if err != nil {
		t.Fatalf("UpsertMediaSource: %v", err)
	}

	aliceSess, err := env.sessMgr.CreateBoundSession(ctx, &storage.PlaybackSession{
		UserID:                aliceID,
		DeviceID:              aliceDev.ID,
		VirtualItemID:         vid,
		VirtualMediaSourceID:  ms.ID,
		UpstreamID:            upstreamID,
		UpstreamAccountID:     accountID,
		UpstreamItemID:        "item-1",
		UpstreamMediaSourceID: "src-1",
		ItemTitle:             "Interstellar",
		State:                 "active",
	})
	if err != nil {
		t.Fatalf("create alice session: %v", err)
	}
	bobSess, err := env.sessMgr.CreateBoundSession(ctx, &storage.PlaybackSession{
		UserID:                bobID,
		DeviceID:              bobDev.ID,
		VirtualItemID:         vid,
		VirtualMediaSourceID:  ms.ID,
		UpstreamID:            upstreamID,
		UpstreamAccountID:     accountID,
		UpstreamItemID:        "item-1",
		UpstreamMediaSourceID: "src-1",
		ItemTitle:             "Interstellar",
		State:                 "active",
	})
	if err != nil {
		t.Fatalf("create bob session: %v", err)
	}

	env.metrics.IncHTTPConn(aliceSess.ID)
	env.metrics.IncHTTPConn(aliceSess.ID)
	defer func() {
		env.metrics.DecHTTPConn(aliceSess.ID)
		env.metrics.DecHTTPConn(aliceSess.ID)
	}()

	// Alice's account summary MUST ONLY contain alice's device, session, and authorized upstream (no upstream base URL!).
	sumRec := env.doJSON(http.MethodGet, "/api/v1/account/summary", nil, aliceAuth.Token, nil)
	if sumRec.Code != http.StatusOK {
		t.Fatalf("GET /account/summary = %d: %s", sumRec.Code, sumRec.Body.String())
	}
	if strings.Contains(sumRec.Body.String(), "emby.example.com") || strings.Contains(sumRec.Body.String(), "SuperSecretUpstreamPw!") {
		t.Fatalf("account summary leaked upstream URL or secret: %s", sumRec.Body.String())
	}
	var sumResp struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
		AuthorizedUpstreams []struct {
			UpstreamID string `json:"upstream_id"`
			Name       string `json:"name"`
		} `json:"authorized_upstreams"`
		Devices        []storage.Device `json:"devices"`
		ActiveSessions []struct {
			ID              string `json:"id"`
			HTTPConnections int64  `json:"http_connections"`
		} `json:"active_sessions"`
	}
	decodeBody(t, sumRec, &sumResp)
	if sumResp.User.ID != aliceID {
		t.Fatalf("summary user id = %q, want %q", sumResp.User.ID, aliceID)
	}
	if len(sumResp.AuthorizedUpstreams) != 1 || sumResp.AuthorizedUpstreams[0].UpstreamID != upstreamID {
		t.Fatalf("unexpected authorized upstreams: %+v", sumResp.AuthorizedUpstreams)
	}
	if len(sumResp.Devices) != 1 || sumResp.Devices[0].ID != aliceDev.ID {
		t.Fatalf("alice summary should only show alice's device, got: %+v", sumResp.Devices)
	}
	if len(sumResp.ActiveSessions) != 1 || sumResp.ActiveSessions[0].ID != aliceSess.ID || sumResp.ActiveSessions[0].HTTPConnections != 2 {
		t.Fatalf("alice summary should only show alice's session with 2 http_connections, got: %+v", sumResp.ActiveSessions)
	}

	// Alice MUST NOT be able to terminate bob's session -> 403 Forbidden.
	termBobRec := env.doJSON(http.MethodPost, "/api/v1/account/sessions/"+bobSess.ID+"/terminate", nil, aliceAuth.Token, nil)
	if termBobRec.Code != http.StatusForbidden {
		t.Fatalf("alice terminating bob's session = %d, want 403 (body=%s)", termBobRec.Code, termBobRec.Body.String())
	}
	stillActiveBob, err := env.store.GetPlaybackSession(ctx, bobSess.ID)
	if err != nil || stillActiveBob.State != "active" {
		t.Fatalf("bob's session should still be active, got state=%q err=%v", stillActiveBob.State, err)
	}

	// Alice terminating nonexistent session -> 404 Not Found.
	if rec := env.doJSON(http.MethodPost, "/api/v1/account/sessions/does-not-exist/terminate", nil, aliceAuth.Token, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("terminate unknown session = %d, want 404", rec.Code)
	}

	// Alice CAN terminate her own session -> 204.
	if rec := env.doJSON(http.MethodPost, "/api/v1/account/sessions/"+aliceSess.ID+"/terminate", nil, aliceAuth.Token, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("alice terminate own session = %d, want 204", rec.Code)
	}

	// Admin lists active sessions: only bob's session remains, quota_scope == "local_tracked".
	sessRec := env.doJSON(http.MethodGet, "/api/v1/sessions?active=true", nil, adminToken, nil)
	if sessRec.Code != http.StatusOK {
		t.Fatalf("GET /sessions = %d: %s", sessRec.Code, sessRec.Body.String())
	}
	var sessList struct {
		QuotaScope string `json:"quota_scope"`
		Items      []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	decodeBody(t, sessRec, &sessList)
	if sessList.QuotaScope != quota.ScopeLocalTracked || len(sessList.Items) != 1 || sessList.Items[0].ID != bobSess.ID {
		t.Fatalf("unexpected active session list: %+v", sessList)
	}

	// Admin terminates bob's session -> 204.
	if rec := env.doJSON(http.MethodPost, "/api/v1/sessions/"+bobSess.ID+"/terminate", nil, adminToken, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("admin terminate session = %d, want 204", rec.Code)
	}

	// Admin lists devices and blocks alice's device.
	devRec := env.doJSON(http.MethodGet, "/api/v1/devices", nil, adminToken, nil)
	if devRec.Code != http.StatusOK {
		t.Fatalf("GET /devices = %d", devRec.Code)
	}
	blockRec := env.doJSON(http.MethodPut, "/api/v1/devices/"+aliceDev.ID+"/block", map[string]any{"blocked": true}, adminToken, nil)
	if blockRec.Code != http.StatusOK {
		t.Fatalf("PUT /devices/block = %d: %s", blockRec.Code, blockRec.Body.String())
	}
	updatedDev, err := env.store.GetDeviceByID(ctx, aliceDev.ID)
	if err != nil || !updatedDev.IsBlocked {
		t.Fatalf("expected alice device blocked, got %+v err=%v", updatedDev, err)
	}

	// Admin updates alice's password (which automatically revokes alice's existing tokens).
	updUserRec := env.doJSON(http.MethodPut, "/api/v1/users/"+aliceID, map[string]any{
		"display_name":            "Alice Updated",
		"password":                "NewAlicePass!2026",
		"role":                    "user",
		"auth_mode":               "user_binding",
		"enabled":                 true,
		"max_concurrent_sessions": 4,
		"max_devices":             6,
	}, adminToken, nil)
	if updUserRec.Code != http.StatusOK {
		t.Fatalf("PUT /users/{id} = %d: %s", updUserRec.Code, updUserRec.Body.String())
	}

	// Old alice token is already invalid right after password change!
	if rec := env.doJSON(http.MethodGet, "/api/v1/account/summary", nil, aliceAuth.Token, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("alice token after password reset status = %d, want 401", rec.Code)
	}
	// New password works and issues a new token, which can then be revoked via /revoke-tokens.
	newLoginRec := env.doJSON(http.MethodPost, "/api/v1/auth/login", map[string]any{
		"username": "alice",
		"password": "NewAlicePass!2026",
	}, "", nil)
	if newLoginRec.Code != http.StatusOK {
		t.Fatalf("alice login with updated password = %d, want 200", newLoginRec.Code)
	}
	var newAliceAuth struct {
		Token string `json:"token"`
	}
	decodeBody(t, newLoginRec, &newAliceAuth)

	revokeRec := env.doJSON(http.MethodPost, "/api/v1/users/"+aliceID+"/revoke-tokens", nil, adminToken, nil)
	if revokeRec.Code != http.StatusOK {
		t.Fatalf("POST /users/{id}/revoke-tokens = %d", revokeRec.Code)
	}
	var revokeOut struct {
		Revoked int64 `json:"revoked"`
	}
	decodeBody(t, revokeRec, &revokeOut)
	if revokeOut.Revoked < 1 {
		t.Fatalf("expected >= 1 revoked token, got %d", revokeOut.Revoked)
	}
	if rec := env.doJSON(http.MethodGet, "/api/v1/account/summary", nil, newAliceAuth.Token, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("alice revoked token status = %d, want 401", rec.Code)
	}

	// Admin cannot demote the last admin or disable own account.
	if rec := env.doJSON(http.MethodPut, "/api/v1/users/"+adminID, map[string]any{
		"role": "user",
	}, adminToken, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("demote last admin = %d, want 400", rec.Code)
	}
	if rec := env.doJSON(http.MethodPut, "/api/v1/users/"+adminID, map[string]any{
		"enabled": false,
	}, adminToken, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("disable own admin account = %d, want 400", rec.Code)
	}

	// Admin deletes alice's upstream permission -> 204.
	if rec := env.doJSON(http.MethodDelete, "/api/v1/users/"+aliceID+"/permissions/"+upstreamID, nil, adminToken, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE /users/{id}/permissions/{upstreamId} = %d, want 204", rec.Code)
	}
	permsAfter, err := env.store.ListUserPermissions(ctx, aliceID)
	if err != nil || len(permsAfter) != 0 {
		t.Fatalf("expected 0 permissions after delete, got %d err=%v", len(permsAfter), err)
	}
}

func TestUpstreamCRUDCrossBindingGuardAndDiagnostics(t *testing.T) {
	env := newTestEnv(t)
	_, adminToken, _ := env.bootstrapAdmin()

	const upstreamSecretPassword = "UpstreamPassword!Secret99"
	const upstreamIssuedToken = "emby-live-token-xyz-987654"

	// Mock upstream Emby server supporting all 5 diagnostic steps + IP echo header.
	mockEmby := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if realIP := r.Header.Get("X-Real-IP"); realIP != "" {
			w.Header().Set("X-Relay-Observed-Client-IP", realIP)
		}
		switch r.URL.Path {
		case "/emby/System/Info/Public":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ServerName":"Mock Emby","Version":"4.8.10.0","Id":"emby-srv-01"}`))
		case "/emby/Users/AuthenticateByName":
			var body struct {
				Username string `json:"Username"`
				Pw       string `json:"Pw"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Username != "embyuser" || body.Pw != upstreamSecretPassword {
				http.Error(w, "invalid credentials", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"AccessToken":%q,"ServerId":"emby-srv-01","User":{"Id":"emby-u-7","Name":"embyuser"}}`, upstreamIssuedToken)
		case "/emby/Users/emby-u-7/Views":
			if r.Header.Get("X-Emby-Token") != upstreamIssuedToken {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Items":[{"Id":"lib-movies","Name":"Movies"}]}`))
		case "/emby/Users/emby-u-7/Items":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Items":[{"Id":"movie-42","Name":"Test Movie"}]}`))
		case "/emby/Videos/movie-42/stream":
			if r.Header.Get("Range") != "bytes=0-1023" {
				http.Error(w, "missing range", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Range", "bytes 0-1023/4096")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(bytes.Repeat([]byte("M"), 1024))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockEmby.Close()

	// 1. Reject invalid URL, invalid CIDR, and invalid client_ip_mode.
	if rec := env.doJSON(http.MethodPost, "/api/v1/upstreams", map[string]any{
		"name":     "Bad URL",
		"base_url": "ftp://invalid.example.com",
	}, adminToken, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad URL status = %d, want 400", rec.Code)
	}
	if rec := env.doJSON(http.MethodPost, "/api/v1/upstreams", map[string]any{
		"name":                "Bad CIDR",
		"base_url":            "https://valid.example.com",
		"allow_private_cidrs": []string{"not-a-cidr"},
	}, adminToken, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad CIDR status = %d, want 400", rec.Code)
	}
	if rec := env.doJSON(http.MethodPost, "/api/v1/upstreams", map[string]any{
		"name":           "Bad Mode",
		"base_url":       "https://valid.example.com",
		"client_ip_mode": "spoof_tcp",
	}, adminToken, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad mode status = %d, want 400", rec.Code)
	}

	// 2. Create upstream WITHOUT private CIDR allowlist -> SSRFGuard must block loopback test!
	createRec := env.doJSON(http.MethodPost, "/api/v1/upstreams", map[string]any{
		"name":           "Local Mock Emby",
		"base_url":       mockEmby.URL,
		"enabled":        true,
		"priority":       10,
		"client_ip_mode": "standard",
		"account": map[string]any{
			"label":             "Primary",
			"auth_mode":         "user_binding",
			"upstream_username": "embyuser",
			"password":          upstreamSecretPassword,
			"enabled":           true,
		},
	}, adminToken, nil)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create upstream = %d: %s", createRec.Code, createRec.Body.String())
	}
	if strings.Contains(createRec.Body.String(), upstreamSecretPassword) {
		t.Fatalf("create upstream response leaked plaintext password!")
	}
	var up1 struct {
		Upstream struct {
			ID              string `json:"id"`
			IPForwardStatus string `json:"ip_forward_status"`
		} `json:"upstream"`
		Accounts []struct {
			ID          string `json:"id"`
			HasPassword bool   `json:"has_password"`
			HasToken    bool   `json:"has_token"`
		} `json:"accounts"`
	}
	decodeBody(t, createRec, &up1)
	if !up1.Accounts[0].HasPassword || up1.Accounts[0].HasToken {
		t.Fatalf("unexpected account credential flags: %+v", up1.Accounts[0])
	}

	// Test without CIDR allowlist -> blocked by SSRF guard -> connection.ok == false, health offline.
	ssrfTestRec := env.doJSON(http.MethodPost, "/api/v1/upstreams/"+up1.Upstream.ID+"/test", nil, adminToken, nil)
	if ssrfTestRec.Code != http.StatusOK {
		t.Fatalf("SSRF test status = %d: %s", ssrfTestRec.Code, ssrfTestRec.Body.String())
	}
	var ssrfReport upstream.DiagnosticReport
	decodeBody(t, ssrfTestRec, &ssrfReport)
	if ssrfReport.Connection.OK || ssrfReport.ErrorCategory != string(upstream.CategoryNetwork) {
		t.Fatalf("expected SSRF-blocked network_error, got %+v", ssrfReport)
	}

	// 3. Update upstream to allow 127.0.0.1/32 and enable trusted_forward -> ip_forward_status resets to unverified.
	updRec := env.doJSON(http.MethodPut, "/api/v1/upstreams/"+up1.Upstream.ID, map[string]any{
		"name":                "Local Mock Emby",
		"base_url":            mockEmby.URL,
		"enabled":             true,
		"priority":            5,
		"client_ip_mode":      "trusted_forward",
		"forward_real_ip":     true,
		"allow_private_cidrs": []string{"127.0.0.1/32"},
	}, adminToken, nil)
	if updRec.Code != http.StatusOK {
		t.Fatalf("update upstream = %d: %s", updRec.Code, updRec.Body.String())
	}
	var updatedUp1 struct {
		Upstream struct {
			IPForwardStatus   string   `json:"ip_forward_status"`
			AllowPrivateCIDRs []string `json:"allow_private_cidrs"`
		} `json:"upstream"`
	}
	decodeBody(t, updRec, &updatedUp1)
	if updatedUp1.Upstream.IPForwardStatus != clientip.VerifyUnverified {
		t.Fatalf("ip_forward_status after switching to trusted_forward = %q, want unverified", updatedUp1.Upstream.IPForwardStatus)
	}
	if len(updatedUp1.Upstream.AllowPrivateCIDRs) != 1 || updatedUp1.Upstream.AllowPrivateCIDRs[0] != "127.0.0.1/32" {
		t.Fatalf("unexpected allow_private_cidrs: %+v", updatedUp1.Upstream.AllowPrivateCIDRs)
	}

	// 4. Run live diagnostics from trusted proxy with X-Forwarded-For: 198.51.100.24.
	diagRec := env.doJSON(http.MethodPost, "/api/v1/upstreams/"+up1.Upstream.ID+"/test", nil, adminToken, map[string]string{
		"X-Forwarded-For": "198.51.100.24",
	})
	if diagRec.Code != http.StatusOK {
		t.Fatalf("diagnostics test = %d: %s", diagRec.Code, diagRec.Body.String())
	}
	// CRITICAL: Response must NEVER leak the upstream plaintext access token.
	if strings.Contains(diagRec.Body.String(), upstreamIssuedToken) {
		t.Fatalf("diagnostics response leaked upstream access token: %s", diagRec.Body.String())
	}
	var diagReport upstream.DiagnosticReport
	decodeBody(t, diagRec, &diagReport)
	if !diagReport.Connection.OK || !diagReport.Auth.OK || !diagReport.API.OK || !diagReport.Range.OK {
		t.Fatalf("expected all 4 probe steps OK, got: %+v", diagReport)
	}
	if diagReport.IPForward.VerificationStatus != clientip.VerifyVerified || diagReport.IPForward.UpstreamObservedIP != "198.51.100.24" {
		t.Fatalf("expected verified IP forwarding for 198.51.100.24, got: %+v", diagReport.IPForward)
	}

	// Verify persisted health, server_id/version, ip_forward_status, and encrypted access token!
	persistedUp, err := env.store.GetUpstreamByID(context.Background(), up1.Upstream.ID)
	if err != nil {
		t.Fatalf("GetUpstreamByID: %v", err)
	}
	if persistedUp.ServerID != "emby-srv-01" || persistedUp.ServerVersion != "4.8.10.0" ||
		persistedUp.IPForwardStatus != clientip.VerifyVerified || persistedUp.LastObservedIP != "198.51.100.24" {
		t.Fatalf("unexpected persisted upstream metadata: %+v", persistedUp)
	}

	persistedHealth, err := env.store.GetUpstreamHealth(context.Background(), up1.Upstream.ID)
	if err != nil {
		t.Fatalf("GetUpstreamHealth: %v", err)
	}
	if persistedHealth.Status != "online" || !persistedHealth.RangeSupported {
		t.Fatalf("unexpected persisted health: %+v", persistedHealth)
	}

	_, rawCred, err := env.store.GetUpstreamAccountWithCred(context.Background(), up1.Accounts[0].ID)
	if err != nil {
		t.Fatalf("GetUpstreamAccountWithCred: %v", err)
	}
	if rawCred.EncryptedAccessToken == "" || strings.Contains(rawCred.EncryptedAccessToken, upstreamIssuedToken) {
		t.Fatalf("expected AES-256-GCM encrypted token, got %q", rawCred.EncryptedAccessToken)
	}
	_, decrypted, err := env.acctSvc.GetAccountCredentials(context.Background(), up1.Accounts[0].ID)
	if err != nil || decrypted.AccessToken != upstreamIssuedToken {
		t.Fatalf("decrypted token mismatch: got %q err=%v", decrypted.AccessToken, err)
	}

	// Verify GET /upstreams shows has_password=true, has_token=true, and ZERO plaintext secrets.
	listUpRec := env.doJSON(http.MethodGet, "/api/v1/upstreams", nil, adminToken, nil)
	if listUpRec.Code != http.StatusOK {
		t.Fatalf("GET /upstreams = %d", listUpRec.Code)
	}
	if strings.Contains(listUpRec.Body.String(), upstreamSecretPassword) || strings.Contains(listUpRec.Body.String(), upstreamIssuedToken) {
		t.Fatalf("GET /upstreams leaked plaintext credentials")
	}

	// Update existing account metadata + rotate password via POST /upstreams/{id}/accounts.
	updAccRec := env.doJSON(http.MethodPost, "/api/v1/upstreams/"+up1.Upstream.ID+"/accounts", map[string]any{
		"id":                    up1.Accounts[0].ID,
		"label":                 "Primary Rotated",
		"auth_mode":             "user_binding",
		"upstream_username":     "embyuser",
		"password":              "RotatedUpstreamPass!2026",
		"max_playback_sessions": 4,
		"max_devices":           8,
		"enabled":               true,
	}, adminToken, nil)
	if updAccRec.Code != http.StatusOK {
		t.Fatalf("update upstream account = %d: %s", updAccRec.Code, updAccRec.Body.String())
	}
	if strings.Contains(updAccRec.Body.String(), "RotatedUpstreamPass!2026") {
		t.Fatalf("update account response leaked plaintext password")
	}
	rotAcc, rotCreds, err := env.acctSvc.GetAccountCredentials(context.Background(), up1.Accounts[0].ID)
	if err != nil || rotAcc.Label != "Primary Rotated" || rotCreds.Password != "RotatedUpstreamPass!2026" || rotCreds.AccessToken != upstreamIssuedToken {
		t.Fatalf("expected rotated password with preserved token, got acc=%+v err=%v", rotAcc, err)
	}

	// 5. Switching back to standard mode resets ip_forward_status to not_applicable.
	stdRec := env.doJSON(http.MethodPut, "/api/v1/upstreams/"+up1.Upstream.ID, map[string]any{
		"name":           "Local Mock Emby",
		"base_url":       mockEmby.URL,
		"enabled":        true,
		"priority":       5,
		"client_ip_mode": "standard",
	}, adminToken, nil)
	if stdRec.Code != http.StatusOK {
		t.Fatalf("switch to standard = %d: %s", stdRec.Code, stdRec.Body.String())
	}
	var stdUp struct {
		Upstream struct {
			IPForwardStatus string `json:"ip_forward_status"`
		} `json:"upstream"`
	}
	decodeBody(t, stdRec, &stdUp)
	if stdUp.Upstream.IPForwardStatus != clientip.VerifyNotApplicable {
		t.Fatalf("ip_forward_status after switch to standard = %q, want not_applicable", stdUp.Upstream.IPForwardStatus)
	}

	// 6. Cross-upstream account misbinding guard on PUT /users/{id}/permissions.
	up2Rec := env.doJSON(http.MethodPost, "/api/v1/upstreams", map[string]any{
		"name":     "Second Emby",
		"base_url": "https://emby2.example.com",
		"account": map[string]any{
			"label":             "Second Primary",
			"auth_mode":         "user_binding",
			"upstream_username": "user2",
			"password":          "SecondPass!2026",
			"enabled":           true,
		},
	}, adminToken, nil)
	if up2Rec.Code != http.StatusCreated {
		t.Fatalf("create second upstream = %d: %s", up2Rec.Code, up2Rec.Body.String())
	}
	var up2 struct {
		Upstream struct {
			ID string `json:"id"`
		} `json:"upstream"`
		Accounts []struct {
			ID string `json:"id"`
		} `json:"accounts"`
	}
	decodeBody(t, up2Rec, &up2)

	uRec := env.doJSON(http.MethodPost, "/api/v1/users", map[string]any{
		"username": "charlie",
		"password": "CharliePass!2026",
		"role":     "user",
	}, adminToken, nil)
	var charlie struct {
		User storage.User `json:"user"`
	}
	decodeBody(t, uRec, &charlie)

	// Trying to bind up1 with up2's account MUST fail with 400!
	misbindRec := env.doJSON(http.MethodPut, "/api/v1/users/"+charlie.User.ID+"/permissions", map[string]any{
		"upstream_id":         up1.Upstream.ID,
		"upstream_account_id": up2.Accounts[0].ID,
		"access_mode":         "user_binding",
		"can_playback":        true,
		"enabled":             true,
	}, adminToken, nil)
	if misbindRec.Code != http.StatusBadRequest {
		t.Fatalf("cross-upstream misbinding status = %d, want 400 (body=%s)", misbindRec.Code, misbindRec.Body.String())
	}

	// Delete second upstream -> 204, second delete -> 404.
	if rec := env.doJSON(http.MethodDelete, "/api/v1/upstreams/"+up2.Upstream.ID, nil, adminToken, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE /upstreams/{id} = %d, want 204", rec.Code)
	}
	if rec := env.doJSON(http.MethodDelete, "/api/v1/upstreams/"+up2.Upstream.ID, nil, adminToken, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("repeat DELETE /upstreams/{id} = %d, want 404", rec.Code)
	}
}

func TestSettingsPersistenceLiveIPResolverAndSSE(t *testing.T) {
	env := newTestEnv(t)
	_, adminToken, _ := env.bootstrapAdmin()

	// 1. Invalid CIDR in PUT /settings -> 400.
	if rec := env.doJSON(http.MethodPut, "/api/v1/settings", map[string]any{
		"server_name":     "Updated Relay",
		"public_url":      "https://media.example.com",
		"trusted_proxies": []string{"invalid-cidr"},
		"mask_log_ips":    false,
	}, adminToken, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid settings CIDR = %d, want 400", rec.Code)
	}

	// 2. Valid PUT /settings updates DB, memory, and live IPResolver.
	putRec := env.doJSON(http.MethodPut, "/api/v1/settings", map[string]any{
		"server_name":     "Relay Prod",
		"public_url":      "https://media.example.com/",
		"trusted_proxies": []string{"10.20.0.0/16", "127.0.0.1/32"},
		"mask_log_ips":    false,
	}, adminToken, nil)
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT /settings = %d: %s", putRec.Code, putRec.Body.String())
	}

	var gotSettings api.SystemSettings
	decodeBody(t, putRec, &gotSettings)
	if gotSettings.ServerName != "Relay Prod" || gotSettings.PublicURL != "https://media.example.com" ||
		gotSettings.MaskLogIPs || len(gotSettings.TrustedProxies) != 2 {
		t.Fatalf("unexpected settings response: %+v", gotSettings)
	}

	liveProxies := env.resolver.TrustedProxies()
	if len(liveProxies) != 2 || liveProxies[0] != "10.20.0.0/16" {
		t.Fatalf("expected live IPResolver trusted proxies updated, got %+v", liveProxies)
	}

	// 3. Simulate restart: create a new Handler & IPResolver backed by the same SQLite Store.
	freshResolver, err := clientip.NewResolver([]string{"127.0.0.1/32"})
	if err != nil {
		t.Fatalf("fresh resolver: %v", err)
	}
	restarted := api.NewHandler(api.Deps{
		Config:     config.Default(),
		Store:      env.store,
		IPResolver: freshResolver,
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	persisted := restarted.CurrentSettings()
	if persisted.ServerName != "Relay Prod" || persisted.PublicURL != "https://media.example.com" || persisted.MaskLogIPs {
		t.Fatalf("persisted settings not reloaded on restart: %+v", persisted)
	}
	if len(freshResolver.TrustedProxies()) != 2 || freshResolver.TrustedProxies()[0] != "10.20.0.0/16" {
		t.Fatalf("fresh IPResolver did not load persisted trusted_proxies: %+v", freshResolver.TrustedProxies())
	}

	// 4. Overview endpoint works and reports quota_scope="local_tracked".
	ovRec := env.doJSON(http.MethodGet, "/api/v1/overview", nil, adminToken, nil)
	if ovRec.Code != http.StatusOK {
		t.Fatalf("GET /overview = %d: %s", ovRec.Code, ovRec.Body.String())
	}
	var ov struct {
		ServerName string `json:"server_name"`
		QuotaScope string `json:"quota_scope"`
	}
	decodeBody(t, ovRec, &ov)
	if ov.ServerName != "Relay Prod" || ov.QuotaScope != quota.ScopeLocalTracked {
		t.Fatalf("unexpected overview response: %+v", ov)
	}

	// 5. SSE /api/v1/events with ?token= query param sends immediate initial event: stats,
	// streams subsequent metrics ticks, and exits cleanly on cancel.
	metricsCtx, metricsCancel := context.WithCancel(context.Background())
	defer metricsCancel()
	env.metrics.Start(metricsCtx)

	ts := httptest.NewServer(env.router)
	defer ts.Close()

	sseCtx, sseCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer sseCancel()

	// Passing long-lived web Bearer token in ?token= must be rejected.
	legacyReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/api/v1/events?token="+adminToken, nil)
	legacyResp, err := http.DefaultClient.Do(legacyReq)
	if err != nil {
		t.Fatalf("legacy SSE req: %v", err)
	}
	_ = legacyResp.Body.Close()
	if legacyResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("SSE ?token= status = %d, want 401", legacyResp.StatusCode)
	}

	// Obtain short-lived single-use SSE ticket via Bearer-authenticated POST /api/v1/events/ticket.
	ticketRec := env.doJSON(http.MethodPost, "/api/v1/events/ticket", nil, adminToken, nil)
	if ticketRec.Code != http.StatusOK {
		t.Fatalf("POST /events/ticket = %d: %s", ticketRec.Code, ticketRec.Body.String())
	}
	var ticketOut struct {
		Ticket string `json:"ticket"`
	}
	decodeBody(t, ticketRec, &ticketOut)
	if ticketOut.Ticket == "" {
		t.Fatalf("expected non-empty SSE ticket")
	}

	sseReq, err := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/api/v1/events?ticket="+ticketOut.Ticket, nil)
	if err != nil {
		t.Fatalf("new SSE req: %v", err)
	}
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("SSE request failed: %v", err)
	}
	defer sseResp.Body.Close()

	// Replaying the same single-use ticket must fail 401.
	replayReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/api/v1/events?ticket="+ticketOut.Ticket, nil)
	replayResp, err := http.DefaultClient.Do(replayReq)
	if err != nil {
		t.Fatalf("replay SSE req: %v", err)
	}
	_ = replayResp.Body.Close()
	if replayResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("replayed SSE ticket status = %d, want 401", replayResp.StatusCode)
	}

	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status = %d, want 200", sseResp.StatusCode)
	}
	if ct := sseResp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("SSE Content-Type = %q, want text/event-stream", ct)
	}
	if xab := sseResp.Header.Get("X-Accel-Buffering"); xab != "no" {
		t.Fatalf("SSE X-Accel-Buffering = %q, want no", xab)
	}

	scanner := bufio.NewScanner(sseResp.Body)
	readSSEFrame := func() (string, string) {
		var evName, evData string
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "event:") {
				evName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			} else if strings.HasPrefix(line, "data:") {
				evData = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			} else if line == "" && evName != "" {
				return evName, evData
			}
		}
		return evName, evData
	}

	eventLine, dataLine := readSSEFrame()
	if eventLine != "stats" {
		t.Fatalf("expected initial SSE event 'stats', got %q", eventLine)
	}
	var statsEv struct {
		ActiveSessions        int    `json:"active_sessions"`
		ActiveHTTPConnections int64  `json:"active_http_connections"`
		Timestamp             string `json:"timestamp"`
	}
	if err := json.Unmarshal([]byte(dataLine), &statsEv); err != nil || statsEv.Timestamp == "" {
		t.Fatalf("invalid SSE stats JSON %q: %v", dataLine, err)
	}

	// Increment HTTP connection and wait for the next live streamed SSE stats frame.
	env.metrics.IncHTTPConn("live-sse-sess")
	defer env.metrics.DecHTTPConn("live-sse-sess")

	eventLine2, dataLine2 := readSSEFrame()
	if eventLine2 != "stats" {
		t.Fatalf("expected streamed SSE event 'stats', got %q", eventLine2)
	}
	var statsEv2 struct {
		ActiveHTTPConnections int64 `json:"active_http_connections"`
	}
	if err := json.Unmarshal([]byte(dataLine2), &statsEv2); err != nil || statsEv2.ActiveHTTPConnections != 1 {
		t.Fatalf("expected streamed SSE active_http_connections=1, got %q err=%v", dataLine2, err)
	}
	sseCancel()
	metricsCancel()
}

func TestSPAHandlerSecurityHeadersAndRouting(t *testing.T) {
	env := newTestEnv(t)
	spa := env.handler.SPAHandler()

	// SPA routes should serve index.html with security headers.
	for _, p := range []string{"/", "/admin", "/admin/upstreams", "/account", "/account/devices"} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		rec := httptest.NewRecorder()
		spa.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Errorf("SPA GET %s = %d, want 200", p, rec.Code)
			continue
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
			t.Errorf("SPA GET %s Content-Type = %q, want text/html", p, ct)
		}
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" ||
			rec.Header().Get("X-Frame-Options") != "DENY" ||
			rec.Header().Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("SPA GET %s missing security headers: %+v", p, rec.Header())
		}
	}

	// Static asset /_app/version.json should be served directly.
	req := httptest.NewRequest(http.MethodGet, "/_app/version.json", nil)
	rec := httptest.NewRecorder()
	spa.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("SPA GET /_app/version.json = %d, want 200", rec.Code)
	}

	// Dotfiles (.gitkeep) and unknown non-SPA routes must return 404.
	for _, p := range []string{"/.gitkeep", "/_app/missing-chunk.js", "/not-a-spa-route"} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		rec := httptest.NewRecorder()
		spa.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("SPA GET %s = %d, want 404", p, rec.Code)
		}
	}

	// Non-GET/HEAD rejected with 405.
	req = httptest.NewRequest(http.MethodPost, "/admin", nil)
	rec = httptest.NewRecorder()
	spa.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("SPA POST /admin = %d, want 405", rec.Code)
	}
}

func TestVirtualLibrariesAdminAPI(t *testing.T) {
	env := newTestEnv(t)
	_, adminToken, _ := env.bootstrapAdmin()

	// Create a regular non-admin user to verify 403 enforcement.
	uRec := env.doJSON(http.MethodPost, "/api/v1/users", map[string]any{
		"username":                "viewer",
		"display_name":            "Viewer",
		"password":                "ViewerPass123!",
		"role":                    "user",
		"auth_mode":               "user_binding",
		"enabled":                 true,
		"max_concurrent_sessions": 2,
		"max_devices":             5,
	}, adminToken, nil)
	if uRec.Code != http.StatusCreated {
		t.Fatalf("create viewer user = %d: %s", uRec.Code, uRec.Body.String())
	}
	loginRec := env.doJSON(http.MethodPost, "/api/v1/auth/login", map[string]any{
		"username": "viewer",
		"password": "ViewerPass123!",
	}, "", nil)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("viewer login = %d: %s", loginRec.Code, loginRec.Body.String())
	}
	var viewerAuth struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(loginRec.Body.Bytes(), &viewerAuth)

	// Non-admin must receive 403 Forbidden.
	forbidRec := env.doJSON(http.MethodGet, "/api/v1/libraries", nil, viewerAuth.Token, nil)
	if forbidRec.Code != http.StatusForbidden {
		t.Fatalf("non-admin GET /api/v1/libraries = %d, want 403", forbidRec.Code)
	}

	// 1. Default seeded virtual libraries are returned.
	listRec := env.doJSON(http.MethodGet, "/api/v1/libraries", nil, adminToken, nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/libraries = %d: %s", listRec.Code, listRec.Body.String())
	}
	var ov struct {
		VirtualLibraries []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
			Slug string `json:"slug"`
		} `json:"virtual_libraries"`
		UnmappedLibraries []map[string]any `json:"unmapped_libraries"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &ov); err != nil {
		t.Fatalf("decode overview: %v", err)
	}
	if len(ov.VirtualLibraries) != 5 {
		t.Fatalf("expected 5 default virtual libraries, got %d", len(ov.VirtualLibraries))
	}

	// 2. Create custom virtual library + update + reorder.
	createRec := env.doJSON(http.MethodPost, "/api/v1/libraries", map[string]any{
		"name":             "4K Remux",
		"collection_type":  "movies",
		"media_category":   "custom",
		"icon":             "clapperboard",
		"enabled":          true,
		"hidden":           false,
		"allowed_user_ids": []string{},
	}, adminToken, nil)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/libraries = %d: %s", createRec.Code, createRec.Body.String())
	}
	var created struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	_ = json.Unmarshal(createRec.Body.Bytes(), &created)
	if created.ID == "" || created.Name != "4K Remux" {
		t.Fatalf("unexpected created virtual library: %s", createRec.Body.String())
	}

	updRec := env.doJSON(http.MethodPut, "/api/v1/libraries/"+created.ID, map[string]any{
		"name":   "4K Remux HDR",
		"hidden": true,
	}, adminToken, nil)
	if updRec.Code != http.StatusOK {
		t.Fatalf("PUT /api/v1/libraries/{id} = %d: %s", updRec.Code, updRec.Body.String())
	}

	reorderedIDs := []string{created.ID}
	for _, vl := range ov.VirtualLibraries {
		reorderedIDs = append(reorderedIDs, vl.ID)
	}
	reorderRec := env.doJSON(http.MethodPut, "/api/v1/libraries/reorder", map[string]any{
		"ordered_ids": reorderedIDs,
	}, adminToken, nil)
	if reorderRec.Code != http.StatusOK {
		t.Fatalf("PUT /api/v1/libraries/reorder = %d: %s", reorderRec.Code, reorderRec.Body.String())
	}

	// 3. Discover upstream libraries + batch map/ignore/unmap + upstream library details + sync.
	mockUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users/up-u1/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 2,
				"Items": []map[string]any{
					{"Id": "up-l1", "Name": "4K Movies", "CollectionType": "movies", "Type": "CollectionFolder"},
					{"Id": "up-l2", "Name": "未分类合集", "CollectionType": "mixed", "Type": "CollectionFolder"},
				},
			})
		case "/emby/Users/up-u1/Items":
			_ = json.NewEncoder(w).Encode(map[string]any{"TotalRecordCount": 0, "Items": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockUp.Close()

	upRec := env.doJSON(http.MethodPost, "/api/v1/upstreams", map[string]any{
		"name":                "TestEmby",
		"base_url":            mockUp.URL,
		"enabled":             true,
		"priority":            10,
		"allow_private_cidrs": []string{"127.0.0.1/32"},
		"initial_account": map[string]any{
			"label":            "default",
			"auth_mode":        "user_binding",
			"upstream_username": "u",
			"access_token":     "tok-1",
			"upstream_user_id": "up-u1",
			"enabled":          true,
		},
	}, adminToken, nil)
	if upRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/upstreams = %d: %s", upRec.Code, upRec.Body.String())
	}
	var upResp struct {
		Upstream struct {
			ID string `json:"id"`
		} `json:"upstream"`
	}
	_ = json.Unmarshal(upRec.Body.Bytes(), &upResp)

	discRec := env.doJSON(http.MethodPost, "/api/v1/upstreams/"+upResp.Upstream.ID+"/libraries/discover", nil, adminToken, nil)
	if discRec.Code != http.StatusOK {
		t.Fatalf("POST discover = %d: %s", discRec.Code, discRec.Body.String())
	}

	// Map up-l2 to custom virtual library and ignore up-l1 via batch API.
	mapRec := env.doJSON(http.MethodPut, "/api/v1/libraries/mappings", map[string]any{
		"mappings": []map[string]any{
			{"upstream_id": upResp.Upstream.ID, "upstream_library_id": "up-l2", "status": "mapped", "virtual_library_id": created.ID},
			{"upstream_id": upResp.Upstream.ID, "upstream_library_id": "up-l1", "status": "ignored"},
		},
	}, adminToken, nil)
	if mapRec.Code != http.StatusOK {
		t.Fatalf("PUT /api/v1/libraries/mappings = %d: %s", mapRec.Code, mapRec.Body.String())
	}

	upLibsRec := env.doJSON(http.MethodGet, "/api/v1/upstreams/"+upResp.Upstream.ID+"/libraries", nil, adminToken, nil)
	if upLibsRec.Code != http.StatusOK {
		t.Fatalf("GET upstream libraries = %d: %s", upLibsRec.Code, upLibsRec.Body.String())
	}
	if !strings.Contains(upLibsRec.Body.String(), created.ID) || !strings.Contains(upLibsRec.Body.String(), `"ignored"`) {
		t.Fatalf("expected mapped & ignored statuses in upstream libraries response: %s", upLibsRec.Body.String())
	}

	syncRec := env.doJSON(http.MethodPost, "/api/v1/libraries/"+created.ID+"/sync", map[string]any{"mode": "full"}, adminToken, nil)
	if syncRec.Code != http.StatusAccepted {
		t.Fatalf("POST sync = %d, want 202: %s", syncRec.Code, syncRec.Body.String())
	}

	// 4. Delete custom virtual library -> succeeds and returns up-l2 to unmapped.
	delRec := env.doJSON(http.MethodDelete, "/api/v1/libraries/"+created.ID, nil, adminToken, nil)
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE /api/v1/libraries/{id} = %d: %s", delRec.Code, delRec.Body.String())
	}
}

func TestAggregatedMediaAdminAPIAndPosterProxy(t *testing.T) {
	env := newTestEnv(t)
	adminID, adminToken, _ := env.bootstrapAdmin()
	ctx := context.Background()

	// Create 2 mock upstreams both holding Interstellar (TMDB: 157336), plus a real PNG poster header.
	fakePNG := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 0}
	makeMock := func(itemID, msID, rangeType string, width, height int, bitrate int64) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/emby/Users/up-u1/Items/" + itemID:
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Id":   itemID,
					"Name": "星际穿越",
					"Type": "Movie",
					"MediaSources": []map[string]any{
						{
							"Id":        msID,
							"Name":      "Interstellar.mkv",
							"Container": "mkv",
							"Bitrate":   bitrate,
							"MediaStreams": []map[string]any{
								{
									"Type":           "Video",
									"Codec":          "hevc",
									"Width":          width,
									"Height":         height,
									"VideoRange":     "HDR",
									"VideoRangeType": rangeType,
								},
							},
						},
					},
				})
			case "/emby/Items/" + itemID + "/Images/Primary":
				w.Header().Set("Content-Type", "image/png")
				_, _ = w.Write(fakePNG)
			default:
				http.NotFound(w, r)
			}
		}))
	}

	s1 := makeMock("m-uhd", "ms-uhd", "DOVI", 3840, 1600, 48000000)
	defer s1.Close()
	s2 := makeMock("m-pro", "ms-pro", "HDR10", 3840, 2160, 28000000)
	defer s2.Close()

	createUp := func(name, baseURL string, prio, maxSess int) string {
		rec := env.doJSON(http.MethodPost, "/api/v1/upstreams", map[string]any{
			"name":                  name,
			"base_url":              baseURL,
			"enabled":               true,
			"priority":              prio,
			"max_playback_sessions": maxSess,
			"allow_private_cidrs":   []string{"127.0.0.1/32"},
			"initial_account": map[string]any{
				"label":                 "default",
				"auth_mode":             "authorized_shared",
				"upstream_username":     "u",
				"access_token":          "tok",
				"upstream_user_id":      "up-u1",
				"enabled":               true,
				"max_playback_sessions": maxSess,
			},
		}, adminToken, nil)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create upstream %s: %d %s", name, rec.Code, rec.Body.String())
		}
		var out struct {
			Upstream struct {
				ID string `json:"id"`
			} `json:"upstream"`
		}
		decodeBody(t, rec, &out)
		_ = env.store.UpsertUpstreamHealth(ctx, &storage.UpstreamHealth{UpstreamID: out.Upstream.ID, Status: "online", LatencyMS: 40})
		return out.Upstream.ID
	}

	up1ID := createUp("UHD", s1.URL, 10, 1)
	up2ID := createUp("proemby", s2.URL, 20, 3)

	vi := &storage.VirtualItem{
		ItemType:       "Movie",
		MediaType:      "Video",
		Title:          "星际穿越",
		OriginalTitle:  "Interstellar",
		ProductionYear: 2014,
		TMDBID:         "157336",
		IMDbID:         "tt0816692",
	}
	vid1, err := env.store.ResolveOrCreateVirtualItem(ctx, up1ID, "m-uhd", "lib-1", vi)
	if err != nil {
		t.Fatalf("resolve up1: %v", err)
	}
	vid2, err := env.store.ResolveOrCreateVirtualItem(ctx, up2ID, "m-pro", "lib-2", vi)
	if err != nil {
		t.Fatalf("resolve up2: %v", err)
	}
	if vid1 != vid2 {
		t.Fatalf("expected deduplicated virtual id, got %s vs %s", vid1, vid2)
	}

	// Occupy UHD's single quota slot so UHD becomes quota_full and proemby becomes auto_primary.
	accs1, _ := env.store.ListUpstreamAccounts(ctx, up1ID)
	dev, _ := env.devMgr.RegisterOrUpdate(ctx, adminID, device.ClientContext{ClientDeviceID: "d-agg", DeviceName: "ATV", ClientName: "Infuse"})
	busyVID, err := env.store.EnsureVirtualItemMapping(ctx, up1ID, "busy-movie", "Movie", "Busy Movie")
	if err != nil {
		t.Fatalf("create busy item: %v", err)
	}
	busyMS, err := env.store.UpsertMediaSource(ctx, &storage.MediaSourceRecord{
		VirtualItemID:         busyVID,
		UpstreamID:            up1ID,
		UpstreamItemID:        "busy-movie",
		UpstreamMediaSourceID: "busy-ms",
		Container:             "mkv",
	})
	if err != nil {
		t.Fatalf("create busy ms: %v", err)
	}
	sess, err := env.sessMgr.CreateBoundSession(ctx, &storage.PlaybackSession{
		UserID:                adminID,
		DeviceID:              dev.ID,
		VirtualItemID:         busyVID,
		VirtualMediaSourceID:  busyMS.ID,
		UpstreamID:            up1ID,
		UpstreamAccountID:     accs1[0].ID,
		UpstreamItemID:        "busy-movie",
		UpstreamMediaSourceID: "busy-ms",
		PlayMethod:            "DirectStream",
		ItemTitle:             "Busy",
	})
	if err != nil {
		t.Fatalf("occupy quota: %v", err)
	}
	defer func() { _, _ = env.sessMgr.Stop(ctx, sess.ID, adminID, 0) }()

	// 1. List aggregated media -> finds Interstellar with 2 upstreams, proemby=auto_primary, UHD=quota_full.
	listRec := env.doJSON(http.MethodGet, "/api/v1/libraries/media?q=157336&multi_only=true", nil, adminToken, nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/libraries/media = %d: %s", listRec.Code, listRec.Body.String())
	}
	var listResp struct {
		QuotaScope       string `json:"quota_scope"`
		MultiSourceTotal int    `json:"multi_source_total"`
		Items            []struct {
			ID            string `json:"id"`
			UpstreamCount int    `json:"upstream_count"`
			Sources       []struct {
				UpstreamName string `json:"upstream_name"`
				Status       string `json:"status"`
				Probed       bool   `json:"probed"`
			} `json:"sources"`
		} `json:"items"`
	}
	decodeBody(t, listRec, &listResp)
	if listResp.QuotaScope != "local_tracked" || listResp.MultiSourceTotal != 1 || len(listResp.Items) != 1 {
		t.Fatalf("unexpected aggregated media list: %+v", listResp)
	}
	if len(listResp.Items[0].Sources) != 2 || listResp.Items[0].Sources[0].UpstreamName != "proemby" || listResp.Items[0].Sources[0].Status != "auto_primary" ||
		listResp.Items[0].Sources[1].UpstreamName != "UHD" || listResp.Items[0].Sources[1].Status != "quota_full" {
		t.Fatalf("unexpected source ordering/statuses: %+v", listResp.Items[0].Sources)
	}

	// 2. Probe media sources -> populates 4K HDR10 and 4K Dolby Vision from mock upstreams.
	probeRec := env.doJSON(http.MethodPost, "/api/v1/libraries/media/"+vid1+"/probe", nil, adminToken, nil)
	if probeRec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/libraries/media/{id}/probe = %d: %s", probeRec.Code, probeRec.Body.String())
	}
	bodyStr := probeRec.Body.String()
	if !strings.Contains(bodyStr, "4K HDR10") || !strings.Contains(bodyStr, "4K Dolby Vision") {
		t.Fatalf("expected probed HDR10 and Dolby Vision quality labels, got: %s", bodyStr)
	}

	// 3. Fetch poster via Admin API -> returns image/png bytes.
	posterRec := env.doJSON(http.MethodGet, "/api/v1/libraries/media/"+vid1+"/poster?maxWidth=300", nil, adminToken, nil)
	if posterRec.Code != http.StatusOK || posterRec.Header().Get("Content-Type") != "image/png" || posterRec.Body.Len() != len(fakePNG) {
		t.Fatalf("unexpected poster response: code=%d ct=%q len=%d", posterRec.Code, posterRec.Header().Get("Content-Type"), posterRec.Body.Len())
	}
}

func TestTransportAdminEndpointsAndSettings(t *testing.T) {
	env := newTestEnv(t)
	env.transport.SetAllowPrivateRedirectTargetsForTest(true)

	_, adminToken, _ := env.bootstrapAdmin()

	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/x-matroska")
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Range", "bytes 0-15/100")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("0123456789abcdef"))
	}))
	defer cdnSrv.Close()

	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/emby")
		switch {
		case path == "/System/Info":
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "emby-t1", "ServerName": "MockEmby"})
		case strings.HasSuffix(path, "/Items"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{{"Id": "mov-1", "Name": "Dune"}},
			})
		case strings.Contains(path, "/PlaybackInfo"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"PlaySessionId": "up-ps-1",
				"MediaSources": []map[string]any{{
					"Id":              "ms-1",
					"Container":       "mkv",
					"DirectStreamUrl": "/Videos/mov-1/stream.mkv?Static=true",
				}},
			})
		case path == "/Videos/mov-1/stream.mkv":
			w.Header().Set("Location", cdnSrv.URL+"/cdn/dune.mkv?sign=temp_sig_ok&expires=1999999999")
			w.WriteHeader(http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer embySrv.Close()

	// 1. Update global transport settings & verify round-trip.
	putSet := env.doJSON(http.MethodPut, "/api/v1/settings", map[string]any{
		"transport_default_mode":     "auto",
		"transport_disabled_clients": []string{"OldTV", "BrokenClient"},
	}, adminToken, nil)
	if putSet.Code != http.StatusOK {
		t.Fatalf("PUT /api/v1/settings = %d: %s", putSet.Code, putSet.Body.String())
	}
	getSet := env.doJSON(http.MethodGet, "/api/v1/settings", nil, adminToken, nil)
	if getSet.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/settings = %d: %s", getSet.Code, getSet.Body.String())
	}
	var settingsResp struct {
		TransportDefaultMode     string   `json:"transport_default_mode"`
		TransportDisabledClients []string `json:"transport_disabled_clients"`
	}
	decodeBody(t, getSet, &settingsResp)
	if settingsResp.TransportDefaultMode != "auto" || len(settingsResp.TransportDisabledClients) != 2 {
		t.Fatalf("unexpected transport settings: %+v", settingsResp)
	}

	// 2. Create upstream with transport config + account, then trigger probe & inspect history.
	createUp := env.doJSON(http.MethodPost, "/api/v1/upstreams", map[string]any{
		"name":                  "cdn-emby",
		"base_url":              embySrv.URL,
		"enabled":               true,
		"allow_private_cidrs":   []string{"127.0.0.0/8", "::1/128"},
		"transport_mode":        "auto",
		"allow_direct_redirect": true,
	}, adminToken, nil)
	if createUp.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/upstreams = %d: %s", createUp.Code, createUp.Body.String())
	}
	var upResp struct {
		Upstream struct {
			ID                  string `json:"id"`
			TransportMode       string `json:"transport_mode"`
			AllowDirectRedirect bool   `json:"allow_direct_redirect"`
		} `json:"upstream"`
	}
	decodeBody(t, createUp, &upResp)
	if upResp.Upstream.ID == "" || upResp.Upstream.TransportMode != "auto" || !upResp.Upstream.AllowDirectRedirect {
		t.Fatalf("unexpected created upstream transport fields: %+v", upResp)
	}
	upID := upResp.Upstream.ID

	// Attach an enabled upstream account with encrypted token.
	addAcc := env.doJSON(http.MethodPost, "/api/v1/upstreams/"+upID+"/accounts", map[string]any{
		"label":             "probe-acct",
		"auth_mode":         "authorized_shared",
		"upstream_user_id":  "u-1",
		"upstream_username": "tester",
		"access_token":      "secret-upstream-token",
		"enabled":           true,
	}, adminToken, nil)
	if addAcc.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/upstreams/{id}/accounts = %d: %s", addAcc.Code, addAcc.Body.String())
	}

	// Trigger POST /api/v1/upstreams/{id}/transport/test
	probeRec := env.doJSON(http.MethodPost, "/api/v1/upstreams/"+upID+"/transport/test", map[string]any{}, adminToken, nil)
	if probeRec.Code != http.StatusOK {
		t.Fatalf("POST /transport/test = %d: %s", probeRec.Code, probeRec.Body.String())
	}
	if strings.Contains(probeRec.Body.String(), "temp_sig_ok") || strings.Contains(probeRec.Body.String(), "secret-upstream-token") {
		t.Fatalf("transport probe response leaked secret or signed URL value: %s", probeRec.Body.String())
	}
	var probeResp struct {
		Report struct {
			Status               string `json:"status"`
			HasCDNRedirect       bool   `json:"has_cdn_redirect"`
			SafeRedirectURL      bool   `json:"safe_redirect_url"`
			RangeSupported       bool   `json:"range_supported"`
			ServerRedirectReady  bool   `json:"server_redirect_ready"`
			ClientDirectVerified bool   `json:"client_direct_verified"`
		} `json:"report"`
	}
	decodeBody(t, probeRec, &probeResp)
	if probeResp.Report.Status != "supported" || !probeResp.Report.HasCDNRedirect || !probeResp.Report.RangeSupported || !probeResp.Report.ServerRedirectReady || probeResp.Report.ClientDirectVerified {
		t.Fatalf("unexpected transport probe report: %+v", probeResp.Report)
	}

	// List persisted checks via GET /api/v1/upstreams/{id}/transport/checks
	checksRec := env.doJSON(http.MethodGet, "/api/v1/upstreams/"+upID+"/transport/checks", nil, adminToken, nil)
	if checksRec.Code != http.StatusOK {
		t.Fatalf("GET /transport/checks = %d: %s", checksRec.Code, checksRec.Body.String())
	}
	var checksResp struct {
		Items []struct {
			Status string `json:"status"`
		} `json:"items"`
	}
	decodeBody(t, checksRec, &checksResp)
	if len(checksResp.Items) != 1 || checksResp.Items[0].Status != "supported" {
		t.Fatalf("unexpected transport checks list: %+v", checksResp)
	}
}
