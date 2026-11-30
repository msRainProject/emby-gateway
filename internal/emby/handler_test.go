package emby

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"relay/internal/account"
	"relay/internal/auth"
	"relay/internal/cache"
	"relay/internal/clientip"
	"relay/internal/config"
	"relay/internal/device"
	"relay/internal/federation"
	"relay/internal/metadata"
	"relay/internal/metrics"
	"relay/internal/proxy"
	"relay/internal/quota"
	"relay/internal/scheduler"
	"relay/internal/session"
	"relay/internal/storage"
	"relay/internal/upstream"
	"relay/migrations"
)

type testEnv struct {
	store     *storage.Store
	authSvc   *auth.Service
	acctSvc   *account.Service
	devMgr    *device.Manager
	quotaMgr  *quota.Manager
	sessMgr   *session.Manager
	fedSvc    *federation.Service
	upClient  *upstream.Client
	streamer  *proxy.Streamer
	handler   *Handler
	router    chi.Router
	adminUser *storage.User
	aliceUser *storage.User
	bobUser   *storage.User
}

func newTestEnv(t *testing.T, serverName, publicURL string) *testEnv {
	t.Helper()

	dbPath := filepath.Join(t.TempDir(), "relay-emby-test.db")
	store, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if err := store.Migrate(context.Background(), migrations.FS); err != nil {
		t.Fatalf("store.Migrate: %v", err)
	}

	secCfg := config.Default().Security
	secCfg.LoginRateLimitPerMin = 50
	authSvc, err := auth.NewService(store, secCfg)
	if err != nil {
		t.Fatalf("auth.NewService: %v", err)
	}

	masterKey := make([]byte, 32)
	if _, err := rand.Read(masterKey); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	cipher, err := account.NewCipher(masterKey)
	if err != nil {
		t.Fatalf("account.NewCipher: %v", err)
	}
	acctSvc := account.NewService(store, cipher)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	devMgr := device.NewManager(store)
	collector := metrics.NewCollector(store, 0)
	quotaMgr := quota.NewManager(store, collector, 3*time.Minute)
	sessMgr := session.NewManager(store, quotaMgr)
	upClient := upstream.NewClient(logger)
	t.Cleanup(func() { upClient.Close() })

	mapper := metadata.NewMapper(store)
	cacheStore := cache.New(30*time.Second, 256)
	fedSvc := federation.NewService(store, acctSvc, devMgr, upClient, mapper, sessMgr, cacheStore, "relay-srv-001", logger)
	streamer := proxy.NewStreamer(upClient, sessMgr, collector, logger)

	h := NewHandler(Deps{
		Store:         store,
		Auth:          authSvc,
		Devices:       devMgr,
		Sessions:      sessMgr,
		Federation:    fedSvc,
		Proxy:         streamer,
		ServerID:      "relay-srv-001",
		GetServerName: func() string { return serverName },
		GetPublicURL:  func() string { return publicURL },
		MaskLogIPs:    func() bool { return true },
		Logger:        logger,
	})

	ipRes, err := clientip.NewResolver([]string{"127.0.0.1/32"})
	if err != nil {
		t.Fatalf("clientip.NewResolver: %v", err)
	}

	r := chi.NewRouter()
	r.Use(ipRes.Middleware)
	r.Use(PathNormalizerMiddleware)
	h.RegisterRoutes(r)
	r.NotFound(h.ServeNotImplemented)

	ctx := context.Background()
	adminUser, err := authSvc.CreateAdminCLI(ctx, "admin", "Admin User", "AdminPass123!")
	if err != nil {
		t.Fatalf("CreateAdminCLI: %v", err)
	}

	aliceHash, err := auth.HashPassword("AlicePass123!")
	if err != nil {
		t.Fatalf("HashPassword alice: %v", err)
	}
	aliceUser := &storage.User{
		Username:              "alice",
		DisplayName:           "Alice",
		PasswordHash:          aliceHash,
		Role:                  "user",
		AuthMode:              "user_binding",
		Enabled:               true,
		MaxConcurrentSessions: 1,
		MaxDevices:            5,
	}
	if err := store.CreateUser(ctx, aliceUser); err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}

	bobHash, err := auth.HashPassword("BobPass123!")
	if err != nil {
		t.Fatalf("HashPassword bob: %v", err)
	}
	bobUser := &storage.User{
		Username:              "bob",
		DisplayName:           "Bob",
		PasswordHash:          bobHash,
		Role:                  "user",
		AuthMode:              "user_binding",
		Enabled:               true,
		MaxConcurrentSessions: 2,
		MaxDevices:            5,
	}
	if err := store.CreateUser(ctx, bobUser); err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}

	return &testEnv{
		store:     store,
		authSvc:   authSvc,
		acctSvc:   acctSvc,
		devMgr:    devMgr,
		quotaMgr:  quotaMgr,
		sessMgr:   sessMgr,
		fedSvc:    fedSvc,
		upClient:  upClient,
		streamer:  streamer,
		handler:   h,
		router:    r,
		adminUser: adminUser,
		aliceUser: aliceUser,
		bobUser:   bobUser,
	}
}

func (e *testEnv) loginEmby(t *testing.T, path, username, password, deviceID, clientName, deviceName string) (string, map[string]any) {
	t.Helper()
	payload, _ := json.Marshal(map[string]string{
		"Username": username,
		"Pw":       password,
	})
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(payload))
	req.RemoteAddr = "203.0.113.42:54321"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Emby-Authorization", `MediaBrowser Client="`+clientName+`", Device="`+deviceName+`", DeviceId="`+deviceID+`", Version="7.8.0"`)

	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("login %s failed: status=%d body=%s", username, rec.Code, rec.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode login response: %v", err)
	}
	tok, _ := resp["AccessToken"].(string)
	if tok == "" {
		t.Fatalf("expected non-empty AccessToken in %+v", resp)
	}
	return tok, resp
}

func TestPublicSystemInfoPingAndUsersPublic(t *testing.T) {
	env := newTestEnv(t, "Relay Home", "https://relay.example.com")

	for _, p := range []string{"/System/Info/Public", "/emby/System/Info/Public", "/emby/system/info/public"} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", p, rec.Code, rec.Body.String())
		}
		var info map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &info); err != nil {
			t.Fatalf("decode %s: %v", p, err)
		}
		if info["Id"] != "relay-srv-001" {
			t.Errorf("%s Id=%v, want relay-srv-001", p, info["Id"])
		}
		if info["ServerName"] != "Relay Home" {
			t.Errorf("%s ServerName=%v, want Relay Home", p, info["ServerName"])
		}
		if info["ProductName"] != relayProductName {
			t.Errorf("%s ProductName=%v, want %s", p, info["ProductName"], relayProductName)
		}
		if info["LocalAddress"] != "https://relay.example.com" || info["WanAddress"] != "https://relay.example.com" {
			t.Errorf("%s addresses=%v / %v", p, info["LocalAddress"], info["WanAddress"])
		}
	}

	// Ping GET & POST on both / and /emby
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/System/Ping"},
		{http.MethodPost, "/emby/System/Ping"},
		{http.MethodGet, "/emby/system/ping"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s status=%d", tc.method, tc.path, rec.Code)
		}
		if !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain") {
			t.Errorf("%s %s Content-Type=%q, want text/plain", tc.method, tc.path, rec.Header().Get("Content-Type"))
		}
		if rec.Body.String() != "Emby Server" {
			t.Errorf("%s %s body=%q, want %q", tc.method, tc.path, rec.Body.String(), "Emby Server")
		}
	}

	// GET /Users/Public returns empty JSON array (no user enumeration)
	for _, p := range []string{"/Users/Public", "/emby/Users/Public"} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d", p, rec.Code)
		}
		var arr []any
		if err := json.Unmarshal(rec.Body.Bytes(), &arr); err != nil {
			t.Fatalf("decode %s: %v", p, err)
		}
		if len(arr) != 0 {
			t.Fatalf("GET %s returned %d users, want 0", p, len(arr))
		}
	}
}

func TestAuthenticateUsersIsolationCapabilitiesLogoutAnd501(t *testing.T) {
	env := newTestEnv(t, "Relay Gateway", "http://relay.local:8096")

	// 1. AuthenticateByName using "Password" field (instead of "Pw") and wrong password rejection
	badBody, _ := json.Marshal(map[string]string{"Username": "alice", "Password": "wrong-password"})
	badReq := httptest.NewRequest(http.MethodPost, "/emby/Users/AuthenticateByName", bytes.NewReader(badBody))
	badReq.RemoteAddr = "198.51.100.77:1234"
	badRec := httptest.NewRecorder()
	env.router.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password status=%d, want 401", badRec.Code)
	}

	// Valid login via Pw field
	aliceTok, authResp := env.loginEmby(t, "/emby/Users/AuthenticateByName", "alice", "AlicePass123!", "apple-tv-1", "Infuse-Direct", "Living Room Apple TV")
	if authResp["ServerId"] != "relay-srv-001" {
		t.Fatalf("ServerId=%v, want relay-srv-001", authResp["ServerId"])
	}
	userObj, ok := authResp["User"].(map[string]any)
	if !ok || userObj["Id"] != env.aliceUser.ID || userObj["Name"] != "Alice" {
		t.Fatalf("unexpected User DTO: %+v", authResp["User"])
	}
	sessObj, ok := authResp["SessionInfo"].(map[string]any)
	if !ok || sessObj["DeviceId"] != "apple-tv-1" || sessObj["Client"] != "Infuse-Direct" {
		t.Fatalf("unexpected SessionInfo DTO: %+v", authResp["SessionInfo"])
	}

	// Verify audit logs mask IP and NEVER log raw password or raw token
	logs, err := env.store.ListAuditLogs(context.Background(), "auth", 20)
	if err != nil {
		t.Fatalf("ListAuditLogs: %v", err)
	}
	if len(logs) < 2 {
		t.Fatalf("expected at least 2 auth audit logs, got %d", len(logs))
	}
	for _, l := range logs {
		if strings.Contains(l.Message, "AlicePass123!") || strings.Contains(l.DetailsJSON, "AlicePass123!") {
			t.Fatalf("audit log leaked password: %+v", l)
		}
		if strings.Contains(l.Message, aliceTok) || strings.Contains(l.DetailsJSON, aliceTok) {
			t.Fatalf("audit log leaked token: %+v", l)
		}
		if l.Action == "emby.auth.login" && l.ClientIPMasked != "203.0.113.0" {
			t.Errorf("expected masked IP 203.0.113.0, got %q", l.ClientIPMasked)
		}
	}

	// 2. GET /Users/Me with token
	meReq := httptest.NewRequest(http.MethodGet, "/Users/Me", nil)
	meReq.Header.Set("X-Emby-Token", aliceTok)
	meRec := httptest.NewRecorder()
	env.router.ServeHTTP(meRec, meReq)
	if meRec.Code != http.StatusOK {
		t.Fatalf("GET /Users/Me status=%d body=%s", meRec.Code, meRec.Body.String())
	}
	var meDTO map[string]any
	if err := json.Unmarshal(meRec.Body.Bytes(), &meDTO); err != nil {
		t.Fatalf("decode /Users/Me: %v", err)
	}
	if meDTO["Id"] != env.aliceUser.ID {
		t.Fatalf("GET /Users/Me Id=%v, want %s", meDTO["Id"], env.aliceUser.ID)
	}

	// 3. GET /System/Info authenticated returns Relay info; web token is rejected on Emby routes
	sysReq := httptest.NewRequest(http.MethodGet, "/emby/System/Info", nil)
	sysReq.Header.Set("X-Emby-Token", aliceTok)
	sysRec := httptest.NewRecorder()
	env.router.ServeHTTP(sysRec, sysReq)
	if sysRec.Code != http.StatusOK {
		t.Fatalf("GET /System/Info status=%d body=%s", sysRec.Code, sysRec.Body.String())
	}
	webTok, _, err := env.authSvc.IssueToken(context.Background(), env.aliceUser.ID, nil, "web", "portal")
	if err != nil {
		t.Fatalf("IssueToken web: %v", err)
	}
	webReq := httptest.NewRequest(http.MethodGet, "/Users/Me", nil)
	webReq.Header.Set("X-Emby-Token", webTok)
	webRec := httptest.NewRecorder()
	env.router.ServeHTTP(webRec, webReq)
	if webRec.Code != http.StatusUnauthorized {
		t.Fatalf("web token on Emby endpoint status=%d, want 401", webRec.Code)
	}

	// 4. Cross-user isolation: Alice cannot access Bob's /Users/{bobId} -> 403
	crossReq := httptest.NewRequest(http.MethodGet, "/Users/"+env.bobUser.ID, nil)
	crossReq.Header.Set("X-Emby-Token", aliceTok)
	crossRec := httptest.NewRecorder()
	env.router.ServeHTTP(crossRec, crossReq)
	if crossRec.Code != http.StatusForbidden {
		t.Fatalf("cross-user GET /Users/{bobId} status=%d, want 403", crossRec.Code)
	}

	// Admin CAN read /Users/{bobId}, but still CANNOT access Bob's /Users/{bobId}/Views
	adminTok, _ := env.loginEmby(t, "/Users/AuthenticateByName", "admin", "AdminPass123!", "admin-mac", "Emby Web", "MacBook")
	adminProfileReq := httptest.NewRequest(http.MethodGet, "/Users/"+env.bobUser.ID, nil)
	adminProfileReq.Header.Set("X-Emby-Token", adminTok)
	adminProfileRec := httptest.NewRecorder()
	env.router.ServeHTTP(adminProfileRec, adminProfileReq)
	if adminProfileRec.Code != http.StatusOK {
		t.Fatalf("admin GET /Users/{bobId} status=%d, want 200", adminProfileRec.Code)
	}
	adminViewsReq := httptest.NewRequest(http.MethodGet, "/Users/"+env.bobUser.ID+"/Views", nil)
	adminViewsReq.Header.Set("X-Emby-Token", adminTok)
	adminViewsRec := httptest.NewRecorder()
	env.router.ServeHTTP(adminViewsRec, adminViewsReq)
	if adminViewsRec.Code != http.StatusForbidden {
		t.Fatalf("cross-user GET /Users/{bobId}/Views status=%d, want 403", adminViewsRec.Code)
	}

	// 5. POST /Sessions/Capabilities/Full persists JSON on device and returns 204
	capsPayload := `{"PlayableMediaTypes":["Video"],"SupportsMediaControl":false}`
	capsReq := httptest.NewRequest(http.MethodPost, "/emby/Sessions/Capabilities/Full", strings.NewReader(capsPayload))
	capsReq.Header.Set("Content-Type", "application/json")
	capsReq.Header.Set("X-Emby-Token", aliceTok)
	capsRec := httptest.NewRecorder()
	env.router.ServeHTTP(capsRec, capsReq)
	if capsRec.Code != http.StatusNoContent {
		t.Fatalf("POST /Sessions/Capabilities/Full status=%d body=%s", capsRec.Code, capsRec.Body.String())
	}
	devs, err := env.store.ListDevices(context.Background(), env.aliceUser.ID)
	if err != nil || len(devs) != 1 {
		t.Fatalf("ListDevices alice: len=%d err=%v", len(devs), err)
	}
	if devs[0].CapabilitiesJSON != capsPayload {
		t.Errorf("CapabilitiesJSON=%q, want %q", devs[0].CapabilitiesJSON, capsPayload)
	}

	// Invalid JSON on Capabilities/Full -> 400
	badCapsReq := httptest.NewRequest(http.MethodPost, "/Sessions/Capabilities/Full", strings.NewReader("{bad json"))
	badCapsReq.Header.Set("X-Emby-Token", aliceTok)
	badCapsRec := httptest.NewRecorder()
	env.router.ServeHTTP(badCapsRec, badCapsReq)
	if badCapsRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid capabilities JSON status=%d, want 400", badCapsRec.Code)
	}

	// 6. Blocked device rejection (including attempting to bypass via a different DeviceId header)
	if err := env.store.SetDeviceBlocked(context.Background(), devs[0].ID, true); err != nil {
		t.Fatalf("SetDeviceBlocked: %v", err)
	}
	blockedReq := httptest.NewRequest(http.MethodGet, "/Users/Me", nil)
	blockedReq.Header.Set("X-Emby-Authorization", `MediaBrowser Client="Infuse", Device="Other", DeviceId="spoofed-dev-id", Version="1.0", Token="`+aliceTok+`"`)
	blockedRec := httptest.NewRecorder()
	env.router.ServeHTTP(blockedRec, blockedReq)
	if blockedRec.Code != http.StatusForbidden {
		t.Fatalf("blocked device with spoofed DeviceId status=%d, want 403", blockedRec.Code)
	}
	// Unblock so we can test Logout
	if err := env.store.SetDeviceBlocked(context.Background(), devs[0].ID, false); err != nil {
		t.Fatalf("unblock device: %v", err)
	}

	// 7. POST /Sessions/Logout revokes token -> 204, subsequent request -> 401
	logoutReq := httptest.NewRequest(http.MethodPost, "/emby/Sessions/Logout", nil)
	logoutReq.Header.Set("X-Emby-Token", aliceTok)
	logoutRec := httptest.NewRecorder()
	env.router.ServeHTTP(logoutRec, logoutReq)
	if logoutRec.Code != http.StatusNoContent {
		t.Fatalf("POST /Sessions/Logout status=%d, want 204", logoutRec.Code)
	}

	afterLogoutReq := httptest.NewRequest(http.MethodGet, "/Users/Me", nil)
	afterLogoutReq.Header.Set("X-Emby-Token", aliceTok)
	afterLogoutRec := httptest.NewRecorder()
	env.router.ServeHTTP(afterLogoutRec, afterLogoutReq)
	if afterLogoutRec.Code != http.StatusUnauthorized {
		t.Fatalf("GET /Users/Me after logout status=%d, want 401", afterLogoutRec.Code)
	}

	// 8. Honest 501 Not Implemented for unimplemented Emby endpoints & HLS
	for _, p := range []string{"/emby/LiveTv/Channels", "/SyncPlay/List"} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotImplemented {
			t.Fatalf("GET %s status=%d, want 501", p, rec.Code)
		}
		var errResp map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
			t.Fatalf("decode 501 body: %v", err)
		}
		if errResp["error"] != "not_implemented" {
			t.Errorf("GET %s error=%v, want not_implemented", p, errResp["error"])
		}
	}

	hlsReq := httptest.NewRequest(http.MethodGet, "/emby/Videos/item-1/master.m3u8", nil)
	hlsReq.Header.Set("X-Emby-Token", adminTok)
	hlsRec := httptest.NewRecorder()
	env.router.ServeHTTP(hlsRec, hlsReq)
	if hlsRec.Code != http.StatusNotImplemented {
		t.Fatalf("GET master.m3u8 status=%d, want 501", hlsRec.Code)
	}
}

func TestFederationPlaybackStreamingAffinityAndLifecycle(t *testing.T) {
	env := newTestEnv(t, "Relay Stream", "http://relay.local:8096")
	ctx := context.Background()

	var (
		mu              sync.Mutex
		reportedEvents  []string
		failStopForward bool
		mediaBytes      = []byte("0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz")
	)

	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/emby")
		switch {
		case r.Method == http.MethodGet && p == "/Users/up-u1/Views":
			writeJSON(w, http.StatusOK, map[string]any{
				"Items":            []any{map[string]any{"Id": "up-lib-1", "Name": "Movies", "Type": "CollectionFolder"}},
				"TotalRecordCount": 1,
			})
		case r.Method == http.MethodGet && (p == "/Users/up-u1/Items" || p == "/Items"):
			writeJSON(w, http.StatusOK, map[string]any{
				"Items":            []any{map[string]any{"Id": "up-mov-1", "Name": "Matrix", "Type": "Movie"}},
				"TotalRecordCount": 1,
			})
		case r.Method == http.MethodGet && p == "/Users/up-u1/Items/Resume":
			writeJSON(w, http.StatusOK, map[string]any{
				"Items":            []any{map[string]any{"Id": "up-mov-1", "Name": "Matrix", "Type": "Movie"}},
				"TotalRecordCount": 1,
			})
		case r.Method == http.MethodGet && p == "/Shows/up-ser-1/Seasons":
			writeJSON(w, http.StatusOK, map[string]any{
				"Items":            []any{map[string]any{"Id": "up-sea-1", "Name": "Season 1", "Type": "Season", "SeriesId": "up-ser-1"}},
				"TotalRecordCount": 1,
			})
		case r.Method == http.MethodGet && p == "/Shows/up-ser-1/Episodes":
			writeJSON(w, http.StatusOK, map[string]any{
				"Items":            []any{map[string]any{"Id": "up-ep-1", "Name": "Pilot", "Type": "Episode", "SeriesId": "up-ser-1", "SeasonId": "up-sea-1"}},
				"TotalRecordCount": 1,
			})
		case r.Method == http.MethodGet && p == "/Shows/NextUp":
			writeJSON(w, http.StatusOK, map[string]any{
				"Items":            []any{map[string]any{"Id": "up-ep-1", "Name": "Pilot", "Type": "Episode"}},
				"TotalRecordCount": 1,
			})
		case r.Method == http.MethodGet && p == "/Search/Hints":
			writeJSON(w, http.StatusOK, map[string]any{
				"SearchHints":      []any{map[string]any{"ItemId": "up-ser-1", "Name": "Andor", "Type": "Series"}},
				"TotalRecordCount": 1,
			})
		case r.Method == http.MethodGet && p == "/Users/up-u1/Items/Latest":
			writeJSON(w, http.StatusOK, []any{
				map[string]any{"Id": "up-mov-1", "Name": "Matrix", "Type": "Movie", "RunTimeTicks": int64(1000000)},
			})
		case r.Method == http.MethodGet && p == "/Users/up-u1/Items/up-mov-1":
			writeJSON(w, http.StatusOK, map[string]any{
				"Id":           "up-mov-1",
				"Name":         "Matrix",
				"Type":         "Movie",
				"RunTimeTicks": int64(1000000),
				"Path":         "/secret/upstream/path/matrix.mkv",
			})
		case r.Method == http.MethodPost && p == "/Items/up-mov-1/PlaybackInfo":
			writeJSON(w, http.StatusOK, map[string]any{
				"PlaySessionId": "up-ps-1",
				"MediaSources": []any{
					map[string]any{
						"Id":           "up-ms-1",
						"Container":    "mkv",
						"Bitrate":      8000000,
						"Size":         len(mediaBytes),
						"RunTimeTicks": int64(1000000),
						"Path":         "/secret/upstream/matrix.mkv",
					},
				},
			})
		case (r.Method == http.MethodGet || r.Method == http.MethodHead) && (p == "/Videos/up-mov-1/stream.mkv" || p == "/Videos/up-mov-1/stream"):
			if r.URL.Query().Get("MediaSourceId") != "up-ms-1" {
				http.Error(w, "bad media source", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "video/x-matroska")
			http.ServeContent(w, r, "matrix.mkv", time.Unix(1700000000, 0), bytes.NewReader(mediaBytes))
		case r.Method == http.MethodGet && p == "/Videos/up-mov-1/up-ms-1/Subtitles/2/Stream.srt":
			w.Header().Set("Content-Type", "application/x-subrip")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("1\n00:00:00,000 --> 00:00:02,000\nHello Relay\n"))
		case r.Method == http.MethodGet && (p == "/Items/up-mov-1/Images/Primary" || p == "/Items/up-mov-1/Images/Backdrop/0"):
			w.Header().Set("Content-Type", "image/jpeg")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("JPEGDATA"))
		case r.Method == http.MethodPost && strings.HasPrefix(p, "/Sessions/Playing"):
			mu.Lock()
			reportedEvents = append(reportedEvents, p)
			shouldFail := failStopForward && p == "/Sessions/Playing/Stopped"
			mu.Unlock()
			if shouldFail {
				http.Error(w, "upstream down", http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case (r.Method == http.MethodPost || r.Method == http.MethodDelete) && p == "/Users/up-u1/FavoriteItems/up-mov-1":
			writeJSON(w, http.StatusOK, map[string]any{"IsFavorite": r.Method == http.MethodPost})
		case (r.Method == http.MethodPost || r.Method == http.MethodDelete) && p == "/Users/up-u1/PlayedItems/up-mov-1":
			writeJSON(w, http.StatusOK, map[string]any{"Played": r.Method == http.MethodPost})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(mockUpstream.Close)

	up := &storage.Upstream{
		Name:                  "Mock Emby",
		BaseURL:               mockUpstream.URL,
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
		Label:               "alice-up",
		AuthMode:            "user_binding",
		OwnerUserID:         &env.aliceUser.ID,
		UpstreamUserID:      "up-u1",
		UpstreamUsername:    "alice-up",
		Enabled:             true,
		MaxPlaybackSessions: 5,
		Status:              "active",
	}
	if err := env.acctSvc.CreateAccount(ctx, acc, "", "up-token-123"); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	if err := env.store.UpsertUserPermission(ctx, &storage.UserPermission{
		UserID:            env.aliceUser.ID,
		UpstreamID:        up.ID,
		UpstreamAccountID: acc.ID,
		AccessMode:        "user_binding",
		CanPlayback:       true,
		Enabled:           true,
	}); err != nil {
		t.Fatalf("UpsertUserPermission: %v", err)
	}

	aliceTok, _ := env.loginEmby(t, "/emby/Users/AuthenticateByName", "alice", "AlicePass123!", "alice-dev-1", "Infuse", "iPad")
	bobTok, _ := env.loginEmby(t, "/emby/Users/AuthenticateByName", "bob", "BobPass123!", "bob-dev-1", "VidHub", "iPhone")

	// 1. Latest returns JSON array directly with rewritten virtual IDs
	latestReq := httptest.NewRequest(http.MethodGet, "/emby/Users/"+env.aliceUser.ID+"/Items/Latest", nil)
	latestReq.Header.Set("X-Emby-Token", aliceTok)
	latestRec := httptest.NewRecorder()
	env.router.ServeHTTP(latestRec, latestReq)
	if latestRec.Code != http.StatusOK {
		t.Fatalf("GET Latest status=%d body=%s", latestRec.Code, latestRec.Body.String())
	}
	var latestItems []map[string]any
	if err := json.Unmarshal(latestRec.Body.Bytes(), &latestItems); err != nil {
		t.Fatalf("decode Latest array: %v", err)
	}
	if len(latestItems) != 1 {
		t.Fatalf("expected 1 latest item, got %d", len(latestItems))
	}
	virtualItemID, _ := latestItems[0]["Id"].(string)
	if virtualItemID == "" || virtualItemID == "up-mov-1" {
		t.Fatalf("expected rewritten virtual ID, got %q", virtualItemID)
	}

	// 1b. Exercise Views, UserViews, Items, Item, Resume, Search/Hints, Shows Seasons/Episodes/NextUp
	for _, p := range []string{
		"/emby/Users/" + env.aliceUser.ID + "/Views",
		"/UserViews",
		"/emby/Users/" + env.aliceUser.ID + "/Items",
		"/Items",
		"/emby/Users/" + env.aliceUser.ID + "/Items/" + virtualItemID,
		"/Items/" + virtualItemID,
		"/emby/Users/" + env.aliceUser.ID + "/Items/Resume",
		"/emby/Shows/NextUp",
	} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		req.Header.Set("X-Emby-Token", aliceTok)
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", p, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "/secret/upstream/") {
			t.Fatalf("GET %s leaked upstream filesystem path: %s", p, rec.Body.String())
		}
	}

	// Search/Hints discovers up-ser-1 -> virtualSeriesID, then exercise Seasons & Episodes
	searchReq := httptest.NewRequest(http.MethodGet, "/emby/Search/Hints?searchTerm=Andor", nil)
	searchReq.Header.Set("X-Emby-Token", aliceTok)
	searchRec := httptest.NewRecorder()
	env.router.ServeHTTP(searchRec, searchReq)
	if searchRec.Code != http.StatusOK {
		t.Fatalf("GET /Search/Hints status=%d body=%s", searchRec.Code, searchRec.Body.String())
	}
	var searchResp map[string]any
	if err := json.Unmarshal(searchRec.Body.Bytes(), &searchResp); err != nil {
		t.Fatalf("decode Search/Hints: %v", err)
	}
	hints := searchResp["SearchHints"].([]any)
	virtualSeriesID := hints[0].(map[string]any)["ItemId"].(string)
	for _, p := range []string{
		"/emby/Shows/" + virtualSeriesID + "/Seasons",
		"/emby/Shows/" + virtualSeriesID + "/Episodes",
	} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		req.Header.Set("X-Emby-Token", aliceTok)
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", p, rec.Code, rec.Body.String())
		}
	}

	// 2. PlaybackInfo resolves, preserves /emby prefix in DirectStreamUrl, records routing+playback audit logs
	pbReq := httptest.NewRequest(http.MethodPost, "/emby/Items/"+virtualItemID+"/PlaybackInfo", strings.NewReader(`{}`))
	pbReq.Header.Set("X-Emby-Token", aliceTok)
	pbRec := httptest.NewRecorder()
	env.router.ServeHTTP(pbRec, pbReq)
	if pbRec.Code != http.StatusOK {
		t.Fatalf("POST PlaybackInfo status=%d body=%s", pbRec.Code, pbRec.Body.String())
	}
	var pbResp map[string]any
	if err := json.Unmarshal(pbRec.Body.Bytes(), &pbResp); err != nil {
		t.Fatalf("decode PlaybackInfo: %v", err)
	}
	playSessionID, _ := pbResp["PlaySessionId"].(string)
	mediaSources, _ := pbResp["MediaSources"].([]any)
	ms0, _ := mediaSources[0].(map[string]any)
	virtualMSID, _ := ms0["Id"].(string)
	directURL, _ := ms0["DirectStreamUrl"].(string)
	if !strings.HasPrefix(directURL, "/emby/Videos/"+virtualItemID+"/stream.mkv?") {
		t.Fatalf("unexpected DirectStreamUrl: %q", directURL)
	}

	routingLogs, _ := env.store.ListAuditLogs(ctx, "routing", 5)
	playbackLogs, _ := env.store.ListAuditLogs(ctx, "playback", 5)
	if len(routingLogs) == 0 || len(playbackLogs) == 0 {
		t.Fatalf("expected routing (%d) and playback (%d) audit logs", len(routingLogs), len(playbackLogs))
	}

	// 3. Repeat PlaybackInfo for the same item replaces the reserved session (SenPlayer double-POST).
	pbReq2 := httptest.NewRequest(http.MethodPost, "/emby/Items/"+virtualItemID+"/PlaybackInfo", strings.NewReader(`{}`))
	pbReq2.Header.Set("X-Emby-Token", aliceTok)
	pbRec2 := httptest.NewRecorder()
	env.router.ServeHTTP(pbRec2, pbReq2)
	if pbRec2.Code != http.StatusOK {
		t.Fatalf("repeat PlaybackInfo status=%d, want 200 body=%s", pbRec2.Code, pbRec2.Body.String())
	}
	var pbResp2 map[string]any
	if err := json.Unmarshal(pbRec2.Body.Bytes(), &pbResp2); err != nil {
		t.Fatalf("decode repeat PlaybackInfo: %v", err)
	}
	playSessionID, _ = pbResp2["PlaySessionId"].(string)
	mediaSources, _ = pbResp2["MediaSources"].([]any)
	ms0, _ = mediaSources[0].(map[string]any)
	virtualMSID, _ = ms0["Id"].(string)
	directURL, _ = ms0["DirectStreamUrl"].(string)
	if playSessionID == "" || !strings.HasPrefix(directURL, "/emby/Videos/"+virtualItemID+"/stream.mkv?") {
		t.Fatalf("repeat PlaybackInfo missing session/url: id=%q url=%q", playSessionID, directURL)
	}

	// 4. Video stream Range request with bound PlaySessionId -> 206 Partial Content
	streamReq := httptest.NewRequest(http.MethodGet, directURL, nil)
	streamReq.Header.Set("X-Emby-Token", aliceTok)
	streamReq.Header.Set("Range", "bytes=0-9")
	streamRec := httptest.NewRecorder()
	env.router.ServeHTTP(streamRec, streamReq)
	if streamRec.Code != http.StatusPartialContent {
		t.Fatalf("stream Range status=%d, want 206 body=%s", streamRec.Code, streamRec.Body.String())
	}
	if streamRec.Body.String() != "0123456789" {
		t.Fatalf("stream Range body=%q, want 0123456789", streamRec.Body.String())
	}

	// HEAD /Videos/{itemId}/stream (without .container) with bound PlaySessionId -> 200 and no body
	headReq := httptest.NewRequest(http.MethodHead, "/Videos/"+virtualItemID+"/stream?Static=true&PlaySessionId="+playSessionID+"&MediaSourceId="+virtualMSID, nil)
	headReq.Header.Set("X-Emby-Token", aliceTok)
	headRec := httptest.NewRecorder()
	env.router.ServeHTTP(headRec, headReq)
	if headRec.Code != http.StatusOK || headRec.Body.Len() != 0 {
		t.Fatalf("HEAD /stream status=%d bodyLen=%d", headRec.Code, headRec.Body.Len())
	}

	// Real-client stream path variants (repeated /emby/emby prefix, double slashes, Emby 4.8+ original.{ext},
	// /universal, /{mediaSourceId}/stream.{ext}) must ALL work!
	streamVariants := []string{
		"/emby" + directURL, // repeated /emby/emby/Videos/...
		"/emby//Videos/" + virtualItemID + "/stream.mkv?Static=true&PlaySessionId=" + playSessionID + "&MediaSourceId=" + virtualMSID,
		"/emby/videos/" + virtualItemID + "/original.mkv?Static=true&PlaySessionId=" + playSessionID + "&MediaSourceId=" + virtualMSID,
		"/Videos/" + virtualItemID + "/original?Static=true&PlaySessionId=" + playSessionID + "&MediaSourceId=" + virtualMSID,
		"/emby/videos/" + virtualItemID + "/universal?PlaySessionId=" + playSessionID + "&MediaSourceId=" + virtualMSID,
		"/emby/videos/" + virtualItemID + "/" + virtualMSID + "/stream.mkv?Static=true&PlaySessionId=" + playSessionID,
		"/emby/videos/" + virtualItemID + "/" + virtualMSID + "/original.mkv?Static=true&PlaySessionId=" + playSessionID,
	}
	for _, variantPath := range streamVariants {
		vReq := httptest.NewRequest(http.MethodGet, variantPath, nil)
		vReq.Header.Set("X-Emby-Token", aliceTok)
		vReq.Header.Set("Range", "bytes=0-9")
		vRec := httptest.NewRecorder()
		env.router.ServeHTTP(vRec, vReq)
		if vRec.Code != http.StatusPartialContent || vRec.Body.String() != "0123456789" {
			t.Fatalf("stream variant %s status=%d body=%q, want 206 '0123456789'", variantPath, vRec.Code, vRec.Body.String())
		}
	}

	// Download/File endpoints MUST enforce CanDownload permission (403 when CanDownload=false, 206 when granted).
	downloadPaths := []string{
		"/emby/Items/" + virtualItemID + "/Download?PlaySessionId=" + playSessionID + "&MediaSourceId=" + virtualMSID,
		"/emby/Items/" + virtualItemID + "/File?PlaySessionId=" + playSessionID + "&MediaSourceId=" + virtualMSID,
		"/emby/Items/" + virtualItemID + "/Download?MediaSourceId=" + virtualMSID,
		"/emby/Items/" + virtualItemID + "/File?MediaSourceId=" + virtualMSID,
	}
	for _, dlPath := range downloadPaths {
		dlReq := httptest.NewRequest(http.MethodGet, dlPath, nil)
		dlReq.Header.Set("X-Emby-Token", aliceTok)
		dlReq.Header.Set("Range", "bytes=0-9")
		dlRec := httptest.NewRecorder()
		env.router.ServeHTTP(dlRec, dlReq)
		if dlRec.Code != http.StatusForbidden {
			t.Fatalf("download variant %s without CanDownload status=%d body=%q, want 403", dlPath, dlRec.Code, dlRec.Body.String())
		}
	}
	if err := env.store.UpsertUserPermission(ctx, &storage.UserPermission{
		UserID:            env.aliceUser.ID,
		UpstreamID:        up.ID,
		UpstreamAccountID: acc.ID,
		AccessMode:        "user_binding",
		CanPlayback:       true,
		CanDownload:       true,
		Enabled:           true,
	}); err != nil {
		t.Fatalf("UpsertUserPermission enable CanDownload: %v", err)
	}
	for _, dlPath := range downloadPaths[:2] {
		dlReq := httptest.NewRequest(http.MethodGet, dlPath, nil)
		dlReq.Header.Set("X-Emby-Token", aliceTok)
		dlReq.Header.Set("Range", "bytes=0-9")
		dlRec := httptest.NewRecorder()
		env.router.ServeHTTP(dlRec, dlReq)
		if dlRec.Code != http.StatusPartialContent || dlRec.Body.String() != "0123456789" {
			t.Fatalf("download variant %s with CanDownload status=%d body=%q, want 206 '0123456789'", dlPath, dlRec.Code, dlRec.Body.String())
		}
	}

	// Strict session affinity: invalid PlaySessionId -> 404 (never falls back!)
	badSessReq := httptest.NewRequest(http.MethodGet, "/emby/Videos/"+virtualItemID+"/stream.mkv?Static=true&PlaySessionId=does-not-exist", nil)
	badSessReq.Header.Set("X-Emby-Token", aliceTok)
	badSessRec := httptest.NewRecorder()
	env.router.ServeHTTP(badSessRec, badSessReq)
	if badSessRec.Code != http.StatusNotFound {
		t.Fatalf("invalid PlaySessionId status=%d, want 404", badSessRec.Code)
	}

	// Cross-user PlaySessionId -> 403
	bobStreamReq := httptest.NewRequest(http.MethodGet, directURL, nil)
	bobStreamReq.Header.Set("X-Emby-Token", bobTok)
	bobStreamRec := httptest.NewRecorder()
	env.router.ServeHTTP(bobStreamRec, bobStreamReq)
	if bobStreamRec.Code != http.StatusForbidden {
		t.Fatalf("bob using alice PlaySessionId status=%d, want 403", bobStreamRec.Code)
	}

	// MediaSourceId affinity mismatch -> 403
	msMismatchReq := httptest.NewRequest(http.MethodGet, "/emby/Videos/"+virtualItemID+"/stream.mkv?Static=true&PlaySessionId="+playSessionID+"&MediaSourceId=wrong-ms", nil)
	msMismatchReq.Header.Set("X-Emby-Token", aliceTok)
	msMismatchRec := httptest.NewRecorder()
	env.router.ServeHTTP(msMismatchRec, msMismatchReq)
	if msMismatchRec.Code != http.StatusForbidden {
		t.Fatalf("MediaSourceId mismatch status=%d, want 403", msMismatchRec.Code)
	}

	// Cross-user attempt to stop Alice's playback session -> 403
	bobStopReq := httptest.NewRequest(http.MethodPost, "/emby/Sessions/Playing/Stopped", strings.NewReader(`{"PlaySessionId":"`+playSessionID+`"}`))
	bobStopReq.Header.Set("Content-Type", "application/json")
	bobStopReq.Header.Set("X-Emby-Token", bobTok)
	bobStopRec := httptest.NewRecorder()
	env.router.ServeHTTP(bobStopRec, bobStopReq)
	if bobStopRec.Code != http.StatusForbidden {
		t.Fatalf("bob stopping alice session status=%d, want 403", bobStopRec.Code)
	}

	// 5. Subtitle & Image proxying (including ?api_key= auth, 7-segment StartPositionTicks, repeated /emby, and unauthenticated rejection)
	for _, subPath := range []string{
		"/emby/Videos/" + virtualItemID + "/" + virtualMSID + "/Subtitles/2/Stream.srt",
		"/emby/emby/Videos/" + virtualItemID + "/" + virtualMSID + "/Subtitles/2/Stream.srt",
		"/emby/videos/" + virtualItemID + "/" + virtualMSID + "/subtitles/2/0/stream.srt",
	} {
		subReq := httptest.NewRequest(http.MethodGet, subPath, nil)
		subReq.Header.Set("X-Emby-Token", aliceTok)
		subRec := httptest.NewRecorder()
		env.router.ServeHTTP(subRec, subReq)
		if subRec.Code != http.StatusOK || !strings.Contains(subRec.Body.String(), "Hello Relay") {
			t.Fatalf("subtitle proxy %s status=%d body=%q", subPath, subRec.Code, subRec.Body.String())
		}
	}

	imgNoAuthReq := httptest.NewRequest(http.MethodGet, "/Items/"+virtualItemID+"/Images/Primary?tag=abc", nil)
	imgNoAuthRec := httptest.NewRecorder()
	env.router.ServeHTTP(imgNoAuthRec, imgNoAuthReq)
	if imgNoAuthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated image status=%d, want 401", imgNoAuthRec.Code)
	}

	imgReq := httptest.NewRequest(http.MethodGet, "/emby/Items/"+virtualItemID+"/Images/Backdrop/0?api_key="+aliceTok, nil)
	imgRec := httptest.NewRecorder()
	env.router.ServeHTTP(imgRec, imgReq)
	if imgRec.Code != http.StatusOK || imgRec.Body.String() != "JPEGDATA" {
		t.Fatalf("image proxy status=%d body=%q", imgRec.Code, imgRec.Body.String())
	}

	// 6. Playback lifecycle: Playing -> Progress -> Stopped (best-effort upstream failure still returns 204 and releases quota!)
	for _, tc := range []struct {
		path string
		body string
	}{
		{"/emby/Sessions/Playing", `{"PlaySessionId":"` + playSessionID + `","ItemId":"` + virtualItemID + `","PositionTicks":1000}`},
		{"/emby/Sessions/Playing/Progress", `{"PlaySessionId":"` + playSessionID + `","PositionTicks":50000,"IsPaused":true}`},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Emby-Token", aliceTok)
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("POST %s status=%d body=%s", tc.path, rec.Code, rec.Body.String())
		}
	}

	// Force upstream failure on /Stopped to verify local quota release + 204 best-effort behavior
	mu.Lock()
	failStopForward = true
	mu.Unlock()

	stopReq := httptest.NewRequest(http.MethodPost, "/emby/Sessions/Playing/Stopped", strings.NewReader(`{"PlaySessionId":"`+playSessionID+`","PositionTicks":120000}`))
	stopReq.Header.Set("Content-Type", "application/json")
	stopReq.Header.Set("X-Emby-Token", aliceTok)
	stopRec := httptest.NewRecorder()
	env.router.ServeHTTP(stopRec, stopReq)
	if stopRec.Code != http.StatusNoContent {
		t.Fatalf("POST /Sessions/Playing/Stopped status=%d, want 204", stopRec.Code)
	}

	// Reusing a stopped PlaySessionId on stream endpoint must fail with 410 Gone (never falls back!)
	staleStreamReq := httptest.NewRequest(http.MethodGet, directURL, nil)
	staleStreamReq.Header.Set("X-Emby-Token", aliceTok)
	staleStreamRec := httptest.NewRecorder()
	env.router.ServeHTTP(staleStreamRec, staleStreamReq)
	if staleStreamRec.Code != http.StatusGone {
		t.Fatalf("stream with stopped PlaySessionId status=%d, want 410", staleStreamRec.Code)
	}

	// 7. Direct stream WITHOUT PlaySessionId resolves via Federation, enforces quota, streams, and releases ephemeral session without clobbering history!
	directNoSessReq := httptest.NewRequest(http.MethodGet, "/emby/Videos/"+virtualItemID+"/stream.mkv?Static=true&MediaSourceId="+virtualMSID, nil)
	directNoSessReq.Header.Set("X-Emby-Token", aliceTok)
	directNoSessReq.Header.Set("Range", "bytes=10-15")
	directNoSessRec := httptest.NewRecorder()
	env.router.ServeHTTP(directNoSessRec, directNoSessReq)
	if directNoSessRec.Code != http.StatusPartialContent || directNoSessRec.Body.String() != "ABCDEF" {
		t.Fatalf("direct stream without PlaySessionId status=%d body=%q", directNoSessRec.Code, directNoSessRec.Body.String())
	}

	// Quota slot should be free again and prior playback history (120000) preserved
	active, err := env.store.ListPlaybackSessions(ctx, true, env.aliceUser.ID, 0)
	if err != nil {
		t.Fatalf("ListPlaybackSessions: %v", err)
	}
	if len(active) != 0 {
		t.Fatalf("expected 0 active sessions after ephemeral stream completed, got %d", len(active))
	}
	hist, err := env.store.GetPlaybackHistory(ctx, env.aliceUser.ID, virtualItemID)
	if err != nil || hist.PositionTicks != 120000 {
		t.Fatalf("expected preserved playback history position 120000, got hist=%+v err=%v", hist, err)
	}

	// 8. Favorite & Played endpoints (POST, DELETE, and POST .../Delete)
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/emby/Users/" + env.aliceUser.ID + "/FavoriteItems/" + virtualItemID},
		{http.MethodDelete, "/emby/Users/" + env.aliceUser.ID + "/FavoriteItems/" + virtualItemID},
		{http.MethodPost, "/emby/Users/" + env.aliceUser.ID + "/FavoriteItems/" + virtualItemID + "/Delete"},
		{http.MethodPost, "/emby/Users/" + env.aliceUser.ID + "/PlayedItems/" + virtualItemID},
		{http.MethodDelete, "/emby/Users/" + env.aliceUser.ID + "/PlayedItems/" + virtualItemID},
		{http.MethodPost, "/emby/Users/" + env.aliceUser.ID + "/PlayedItems/" + virtualItemID + "/Delete"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Header.Set("X-Emby-Token", aliceTok)
		rec := httptest.NewRecorder()
		env.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s status=%d body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	mu.Lock()
	gotEvents := append([]string(nil), reportedEvents...)
	mu.Unlock()
	// With default upstream_state_sync=false, Playing and Progress are kept strictly local;
	// only the minimal session-release /Sessions/Playing/Stopped signal is forwarded to upstream.
	if len(gotEvents) != 1 || gotEvents[0] != "/Sessions/Playing/Stopped" {
		t.Fatalf("expected only protocol-level /Sessions/Playing/Stopped release, got %v", gotEvents)
	}
}

func TestErrorClassificationAndBodyLimit(t *testing.T) {
	// 1. Scheduler ErrNoEligibleSource status mapping
	cases := []struct {
		name       string
		evals      []scheduler.Evaluation
		wantStatus int
		wantAudit  string
	}{
		{
			name:       "quota full -> 429",
			evals:      []scheduler.Evaluation{{UpstreamName: "Up1", ExcludedReason: "upstream playback quota full (2/2)"}},
			wantStatus: http.StatusTooManyRequests,
			wantAudit:  "quota_error",
		},
		{
			name:       "device unauthorized -> 403",
			evals:      []scheduler.Evaluation{{UpstreamName: "Up1", ExcludedReason: "device authorization status: unauthorized"}},
			wantStatus: http.StatusForbidden,
			wantAudit:  "playback",
		},
		{
			name:       "offline -> 503",
			evals:      []scheduler.Evaluation{{UpstreamName: "Up1", ExcludedReason: "upstream health status is offline"}},
			wantStatus: http.StatusServiceUnavailable,
			wantAudit:  "routing",
		},
	}
	for _, tc := range cases {
		status, _, auditCat, msg := classifyNoEligibleSource(scheduler.Decision{
			Mode:        scheduler.ModeAuto,
			Reason:      "all candidates excluded by hard constraints",
			Evaluations: tc.evals,
		})
		if status != tc.wantStatus || auditCat != tc.wantAudit || !strings.Contains(msg, "Up1") {
			t.Errorf("%s: got (%d, %q, %q), want (%d, %q, contains Up1)", tc.name, status, auditCat, msg, tc.wantStatus, tc.wantAudit)
		}
	}

	// 2. UpstreamError HTTP status mapping + Retry-After header
	h := NewHandler(Deps{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	ac := embyAuthContext{User: &storage.User{ID: "u1"}}
	req := httptest.NewRequest(http.MethodGet, "/Items/1/PlaybackInfo", nil)

	upCases := []struct {
		name           string
		err            *upstream.UpstreamError
		wantStatus     int
		wantRetryAfter string
	}{
		{"not found", &upstream.UpstreamError{Category: upstream.CategoryNotFound, StatusCode: 404}, http.StatusNotFound, ""},
		{"device unauth", &upstream.UpstreamError{Category: upstream.CategoryDeviceUnauthorized, StatusCode: 403}, http.StatusForbidden, ""},
		{"rate limited", &upstream.UpstreamError{Category: upstream.CategoryRateLimited, StatusCode: 429, RetryAfter: 15 * time.Second}, http.StatusTooManyRequests, "15"},
		{"gateway timeout", &upstream.UpstreamError{Category: upstream.CategoryUpstreamServer, StatusCode: 504}, http.StatusGatewayTimeout, ""},
		{"network timeout", &upstream.UpstreamError{Category: upstream.CategoryNetwork, Err: context.DeadlineExceeded}, http.StatusGatewayTimeout, ""},
		{"upstream 500", &upstream.UpstreamError{Category: upstream.CategoryUpstreamServer, StatusCode: 500}, http.StatusBadGateway, ""},
	}
	for _, tc := range upCases {
		rec := httptest.NewRecorder()
		h.writeUpstreamError(rec, req, ac, tc.err, tc.err)
		if rec.Code != tc.wantStatus {
			t.Errorf("%s: status=%d, want %d", tc.name, rec.Code, tc.wantStatus)
		}
		if tc.wantRetryAfter != "" && rec.Header().Get("Retry-After") != tc.wantRetryAfter {
			t.Errorf("%s: Retry-After=%q, want %q", tc.name, rec.Header().Get("Retry-After"), tc.wantRetryAfter)
		}
	}

	// 3. Body size limit > 1 MiB rejected with 413
	bigBody := bytes.Repeat([]byte("a"), maxRequestBodyBytes+16)
	bigReq := httptest.NewRequest(http.MethodPost, "/Items/1/PlaybackInfo", bytes.NewReader(bigBody))
	bigRec := httptest.NewRecorder()
	if _, err := readLimitedBody(bigRec, bigReq, maxRequestBodyBytes); err == nil {
		t.Fatalf("expected error for oversized body")
	}
	if bigRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status=%d, want 413", bigRec.Code)
	}
}
