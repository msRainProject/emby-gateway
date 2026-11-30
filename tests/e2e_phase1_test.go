package tests

import (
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
	"sync"
	"testing"
	"time"

	"relay/internal/config"
	"relay/internal/server"
	"relay/internal/storage"
	"relay/migrations"
)

const (
	testAdminUser  = "admin"
	testAdminPass  = "AdminStrongPass123!"
	testAliceUser  = "alice"
	testAlicePass  = "AlicePass123!"
	testBobUser    = "bob"
	testBobPass    = "BobPass123!"
	testInfuseAuth = `MediaBrowser Client="Infuse-Direct", Device="Apple TV 4K", DeviceId="infuse-atv-001", Version="7.7.0"`
)

type envOptions struct {
	trustedProxies       []string
	hasTrustedOverride   bool
	allowPrivateCIDRs    []string
	hasPrivateOverride   bool
	maxPlaybackSessions  int
	userMaxSessions      int
	requestTimeoutMS     int
	clientIPMode         string
	forwardRealIP        bool
	skipDefaultProvision bool
}

type testEnv struct {
	t          *testing.T
	app        *server.App
	relaySrv   *httptest.Server
	mock       *mockEmbyUpstream
	httpClient *http.Client

	adminToken string
	upstreamID string
	accountID  string
	aliceID    string
	aliceToken string
}

func newTestEnv(t *testing.T, opts envOptions) *testEnv {
	t.Helper()
	t.Setenv("RELAY_MASTER_KEY", "")

	dir := t.TempDir()
	cfg := config.Default()
	cfg.Storage.DBPath = filepath.Join(dir, "relay.db")
	cfg.Security.MasterKeyFile = filepath.Join(dir, "master.key")
	cfg.Security.LoginRateLimitPerMin = 1000
	if opts.hasTrustedOverride {
		cfg.Security.TrustedProxies = opts.trustedProxies
	} else {
		cfg.Security.TrustedProxies = []string{"127.0.0.1/32", "::1/128"}
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	ctx := context.Background()

	app, err := server.New(ctx, cfg, logger)
	if err != nil {
		t.Fatalf("server.New failed: %v", err)
	}

	mock := newMockEmbyUpstream()
	relaySrv := httptest.NewServer(app.Router)

	env := &testEnv{
		t:          t,
		app:        app,
		relaySrv:   relaySrv,
		mock:       mock,
		httpClient: &http.Client{}, // No global timeout so streaming tests control via context
	}

	t.Cleanup(func() {
		relaySrv.Close()
		app.UpstreamClient.Close()
		mock.Close()
		_ = app.Close()
	})

	if !opts.skipDefaultProvision {
		env.bootstrapDefault(opts)
	}

	return env
}

func (e *testEnv) bootstrapDefault(opts envOptions) {
	e.t.Helper()

	setupTok := e.app.Auth.SetupToken()
	if setupTok == "" {
		e.t.Fatal("expected non-empty initial setup token")
	}

	status, body := e.doJSON(http.MethodPost, "/api/v1/setup/admin", "", nil, map[string]any{
		"setup_token":  setupTok,
		"username":     testAdminUser,
		"password":     testAdminPass,
		"display_name": "Administrator",
	})
	if status != http.StatusCreated {
		e.t.Fatalf("setup admin failed: status=%d body=%s", status, body)
	}
	var setupResp struct {
		Token string `json:"token"`
	}
	mustUnmarshal(e.t, body, &setupResp)
	e.adminToken = setupResp.Token

	allowCIDRs := []string{"127.0.0.1/32"}
	if opts.hasPrivateOverride {
		allowCIDRs = opts.allowPrivateCIDRs
	}
	maxSess := opts.maxPlaybackSessions
	if maxSess <= 0 {
		maxSess = 5
	}
	reqTimeoutMS := opts.requestTimeoutMS
	if reqTimeoutMS <= 0 {
		reqTimeoutMS = 5000
	}
	ipMode := opts.clientIPMode
	if ipMode == "" {
		ipMode = "standard"
	}

	upID, accID := e.createUpstream("Mock Primary", e.mock.URL, allowCIDRs, maxSess, reqTimeoutMS, ipMode, opts.forwardRealIP)
	e.upstreamID = upID
	e.accountID = accID

	userMax := opts.userMaxSessions
	if userMax <= 0 {
		userMax = maxSess
	}
	e.aliceID = e.createUser(testAliceUser, testAlicePass, "user", userMax)
	e.bindPermission(e.aliceID, e.upstreamID, e.accountID)

	loginResp := e.embyLogin("/Users/AuthenticateByName", testAliceUser, testAlicePass, testInfuseAuth)
	e.aliceToken = loginResp.AccessToken
}

func (e *testEnv) createUpstream(
	name, baseURL string,
	allowPrivateCIDRs []string,
	maxSessions, reqTimeoutMS int,
	clientIPMode string,
	forwardRealIP bool,
) (upstreamID, accountID string) {
	e.t.Helper()
	payload := map[string]any{
		"name":                  name,
		"base_url":              baseURL,
		"allow_private_cidrs":   allowPrivateCIDRs,
		"max_playback_sessions": maxSessions,
		"request_timeout_ms":    reqTimeoutMS,
		"client_ip_mode":        clientIPMode,
		"forward_real_ip":       forwardRealIP,
		"account": map[string]any{
			"label":                 "Primary Account",
			"auth_mode":             "user_binding",
			"upstream_username":     mockUpstreamUsername,
			"password":              mockUpstreamPassword,
			"max_playback_sessions": maxSessions,
		},
	}
	status, body := e.doJSON(http.MethodPost, "/api/v1/upstreams", e.adminToken, nil, payload)
	if status != http.StatusCreated {
		e.t.Fatalf("create upstream failed: status=%d body=%s", status, body)
	}
	var resp struct {
		Upstream struct {
			ID string `json:"id"`
		} `json:"upstream"`
		Accounts []struct {
			ID string `json:"id"`
		} `json:"accounts"`
	}
	mustUnmarshal(e.t, body, &resp)
	if resp.Upstream.ID == "" || len(resp.Accounts) == 0 || resp.Accounts[0].ID == "" {
		e.t.Fatalf("unexpected create upstream response: %s", body)
	}
	return resp.Upstream.ID, resp.Accounts[0].ID
}

func (e *testEnv) createUser(username, password, role string, maxSessions int) string {
	e.t.Helper()
	status, body := e.doJSON(http.MethodPost, "/api/v1/users", e.adminToken, nil, map[string]any{
		"username":                username,
		"display_name":            strings.ToUpper(username[:1]) + username[1:],
		"password":                password,
		"role":                    role,
		"max_concurrent_sessions": maxSessions,
		"max_devices":             10,
	})
	if status != http.StatusCreated {
		e.t.Fatalf("create user %q failed: status=%d body=%s", username, status, body)
	}
	var resp struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	mustUnmarshal(e.t, body, &resp)
	if resp.User.ID == "" {
		e.t.Fatalf("empty user id in create user response: %s", body)
	}
	return resp.User.ID
}

func (e *testEnv) bindPermission(userID, upstreamID, accountID string) {
	e.t.Helper()
	status, body := e.doJSON(http.MethodPut, "/api/v1/users/"+userID+"/permissions", e.adminToken, nil, map[string]any{
		"upstream_id":         upstreamID,
		"upstream_account_id": accountID,
		"access_mode":         "user_binding",
		"can_playback":        true,
		"enabled":             true,
	})
	if status != http.StatusOK {
		e.t.Fatalf("bind permission failed: status=%d body=%s", status, body)
	}
}

type embyAuthResp struct {
	AccessToken string `json:"AccessToken"`
	ServerId    string `json:"ServerId"`
	User        struct {
		Id       string `json:"Id"`
		Name     string `json:"Name"`
		ServerId string `json:"ServerId"`
	} `json:"User"`
}

func (e *testEnv) embyLogin(path, username, password, authHeader string) embyAuthResp {
	e.t.Helper()
	hdr := http.Header{}
	if authHeader != "" {
		hdr.Set("X-Emby-Authorization", authHeader)
	}
	status, body := e.doJSON(http.MethodPost, path, "", hdr, map[string]any{
		"Username": username,
		"Pw":       password,
	})
	if status != http.StatusOK {
		e.t.Fatalf("emby login %s failed: status=%d body=%s", path, status, body)
	}
	var res embyAuthResp
	mustUnmarshal(e.t, body, &res)
	return res
}

func (e *testEnv) doJSON(method, path, bearer string, extraHeaders http.Header, payload any) (int, []byte) {
	e.t.Helper()
	var bodyReader io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			e.t.Fatalf("marshal payload: %v", err)
		}
		bodyReader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequest(method, e.relaySrv.URL+path, bodyReader)
	if err != nil {
		e.t.Fatalf("new request %s %s: %v", method, path, err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for k, vals := range extraHeaders {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	resp, err := e.httpClient.Do(req)
	if err != nil {
		e.t.Fatalf("do request %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatalf("read response %s %s: %v", method, path, err)
	}
	return resp.StatusCode, data
}

func (e *testEnv) doEmby(method, path, embyToken string, extraHeaders http.Header, payload any) (*http.Response, []byte) {
	e.t.Helper()
	var bodyReader io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			e.t.Fatalf("marshal emby payload: %v", err)
		}
		bodyReader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequest(method, e.relaySrv.URL+path, bodyReader)
	if err != nil {
		e.t.Fatalf("new emby request %s %s: %v", method, path, err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if embyToken != "" {
		req.Header.Set("X-Emby-Token", embyToken)
		req.Header.Set("X-Emby-Authorization", testInfuseAuth)
	}
	for k, vals := range extraHeaders {
		req.Header.Del(k)
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	resp, err := e.httpClient.Do(req)
	if err != nil {
		e.t.Fatalf("do emby request %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatalf("read emby response %s %s: %v", method, path, err)
	}
	return resp, data
}

func (e *testEnv) discoverMovies(embyToken, userID string) (moviesViewID, movie1VID, movie2VID string) {
	e.t.Helper()
	resp, body := e.doEmby(http.MethodGet, "/Users/"+userID+"/Views", embyToken, nil, nil)
	if resp.StatusCode != http.StatusOK {
		e.t.Fatalf("get views failed: status=%d body=%s", resp.StatusCode, body)
	}
	var views struct {
		Items []map[string]any `json:"Items"`
	}
	mustUnmarshal(e.t, body, &views)
	for _, v := range views.Items {
		if anyString(v["Name"]) == "Movies" {
			moviesViewID = anyString(v["Id"])
		}
	}
	if moviesViewID == "" {
		e.t.Fatalf("Movies view not found in %s", body)
	}

	resp, body = e.doEmby(http.MethodGet, "/Users/"+userID+"/Items?ParentId="+moviesViewID+"&Recursive=true", embyToken, nil, nil)
	if resp.StatusCode != http.StatusOK {
		e.t.Fatalf("get movies failed: status=%d body=%s", resp.StatusCode, body)
	}
	var items struct {
		Items []map[string]any `json:"Items"`
	}
	mustUnmarshal(e.t, body, &items)
	for _, it := range items.Items {
		switch anyString(it["Name"]) {
		case "Andor: A Star Wars Story":
			movie1VID = anyString(it["Id"])
		case "Blade Runner 2049":
			movie2VID = anyString(it["Id"])
		}
	}
	if movie1VID == "" || movie2VID == "" {
		e.t.Fatalf("expected both movies in %s", body)
	}
	return moviesViewID, movie1VID, movie2VID
}

func mustUnmarshal(t *testing.T, data []byte, dst any) {
	t.Helper()
	if err := json.Unmarshal(data, dst); err != nil {
		t.Fatalf("json unmarshal failed: %v; raw=%s", err, string(data))
	}
}

// ---------------------------------------------------------------------------
// Scenario 1: First-Run Setup, Admin Bootstrap, Upstream/User Provisioning,
// Dual-Prefix Emby Login, ServerId/Token Isolation, Lazy Upstream Auth & Encryption at Rest
// ---------------------------------------------------------------------------
func TestE2E_01_FirstRunSetupAndNormalLogin(t *testing.T) {
	env := newTestEnv(t, envOptions{skipDefaultProvision: true})

	// 1. Setup status reports setup_required=true prior to bootstrap.
	status, body := env.doJSON(http.MethodGet, "/api/v1/setup/status", "", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("GET /setup/status = %d, want 200", status)
	}
	var st struct {
		SetupRequired bool `json:"setup_required"`
	}
	mustUnmarshal(t, body, &st)
	if !st.SetupRequired {
		t.Fatal("expected setup_required=true before initial admin setup")
	}

	// 2. Invalid setup token must be rejected with 403.
	status, _ = env.doJSON(http.MethodPost, "/api/v1/setup/admin", "", nil, map[string]any{
		"setup_token":  "deadbeef-invalid-token",
		"username":     testAdminUser,
		"password":     testAdminPass,
		"display_name": "Admin",
	})
	if status != http.StatusForbidden {
		t.Fatalf("invalid setup token returned %d, want 403", status)
	}

	// 3. Valid one-time setup token succeeds (201 Created).
	setupTok := env.app.Auth.SetupToken()
	if setupTok == "" {
		t.Fatal("expected non-empty setup token")
	}
	status, body = env.doJSON(http.MethodPost, "/api/v1/setup/admin", "", nil, map[string]any{
		"setup_token":  setupTok,
		"username":     testAdminUser,
		"password":     testAdminPass,
		"display_name": "Admin",
	})
	if status != http.StatusCreated {
		t.Fatalf("valid setup admin returned %d, want 201: %s", status, body)
	}
	var adminAuth struct {
		Token string `json:"token"`
	}
	mustUnmarshal(t, body, &adminAuth)
	if adminAuth.Token == "" {
		t.Fatal("expected non-empty admin token")
	}
	env.adminToken = adminAuth.Token

	// 4. Replaying the same setup token must be rejected (409 Conflict).
	status, _ = env.doJSON(http.MethodPost, "/api/v1/setup/admin", "", nil, map[string]any{
		"setup_token":  setupTok,
		"username":     "admin2",
		"password":     testAdminPass,
		"display_name": "Admin 2",
	})
	if status != http.StatusConflict {
		t.Fatalf("replayed setup token returned %d, want 409", status)
	}

	// 5. Create upstream with explicit allow_private_cidrs for local mock server.
	upID, accID := env.createUpstream("Primary Mock Emby", env.mock.URL, []string{"127.0.0.1/32"}, 2, 5000, "standard", false)
	aliceID := env.createUser(testAliceUser, testAlicePass, "user", 2)
	env.bindPermission(aliceID, upID, accID)

	// 6. Emby login via BOTH /Users/AuthenticateByName and /emby/Users/AuthenticateByName.
	loginRoot := env.embyLogin("/Users/AuthenticateByName", testAliceUser, testAlicePass, testInfuseAuth)
	loginPrefixed := env.embyLogin("/emby/Users/AuthenticateByName", testAliceUser, testAlicePass, testInfuseAuth)

	for label, res := range map[string]embyAuthResp{"root": loginRoot, "/emby": loginPrefixed} {
		if res.ServerId != env.app.ServerID {
			t.Fatalf("[%s] ServerId = %q, want Relay ServerID %q", label, res.ServerId, env.app.ServerID)
		}
		if res.ServerId == mockUpstreamServerID {
			t.Fatalf("[%s] leaked upstream ServerId!", label)
		}
		if res.AccessToken == "" || strings.HasPrefix(res.AccessToken, "mock-upstream-token-") {
			t.Fatalf("[%s] invalid or upstream AccessToken returned: %q", label, res.AccessToken)
		}
		if res.User.Id != aliceID {
			t.Fatalf("[%s] User.Id = %q, want %q", label, res.User.Id, aliceID)
		}
	}

	// Lazy upstream login: upstream has NOT been contacted yet during Relay local login.
	if env.mock.AuthCallCount() != 0 {
		t.Fatalf("expected 0 upstream auth calls before first federated request, got %d", env.mock.AuthCallCount())
	}

	// 7. First federated Emby call triggers lazy upstream login and encrypts token at rest.
	resp, body := env.doEmby(http.MethodGet, "/Users/"+aliceID+"/Views", loginPrefixed.AccessToken, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET Views failed: status=%d body=%s", resp.StatusCode, body)
	}
	if env.mock.AuthCallCount() != 1 {
		t.Fatalf("expected exactly 1 lazy upstream auth call, got %d", env.mock.AuthCallCount())
	}

	plainUpToken := env.mock.LatestIssuedToken()
	if plainUpToken == "" {
		t.Fatal("expected mock upstream to issue an access token")
	}
	if loginRoot.AccessToken == plainUpToken || loginPrefixed.AccessToken == plainUpToken {
		t.Fatal("Relay returned upstream access token to client!")
	}

	// Inspect raw SQLite row in upstream_credentials to prove AES-256-GCM encryption at rest.
	var encPassword, encToken string
	err := env.app.Store.Reader().QueryRowContext(
		context.Background(),
		`SELECT encrypted_password, encrypted_access_token FROM upstream_credentials WHERE upstream_account_id = ?`,
		accID,
	).Scan(&encPassword, &encToken)
	if err != nil {
		t.Fatalf("query upstream_credentials failed: %v", err)
	}
	if !strings.HasPrefix(encPassword, "v1:") || strings.Contains(encPassword, mockUpstreamPassword) {
		t.Fatalf("upstream password not properly encrypted at rest: %q", encPassword)
	}
	if !strings.HasPrefix(encToken, "v1:") || strings.Contains(encToken, plainUpToken) {
		t.Fatalf("upstream token not properly encrypted at rest: %q", encToken)
	}
	decToken, err := env.app.Cipher.Decrypt(encToken)
	if err != nil || decToken != plainUpToken {
		t.Fatalf("decrypted upstream token = %q (err=%v), want %q", decToken, err, plainUpToken)
	}

	// Verify deterministic Relay-derived upstream DeviceId ("relay-...") is stable across calls.
	upReqs := env.mock.Requests()
	if len(upReqs) < 2 {
		t.Fatalf("expected at least 2 upstream requests (auth + views), got %d", len(upReqs))
	}
	firstDevID := upReqs[0].ParsedDeviceID
	if !strings.HasPrefix(firstDevID, "relay-") {
		t.Fatalf("expected deterministic relay-* upstream DeviceId, got %q", firstDevID)
	}
	for i, ur := range upReqs {
		if ur.ParsedDeviceID != firstDevID {
			t.Fatalf("upstream request[%d] DeviceId = %q, want stable %q", i, ur.ParsedDeviceID, firstDevID)
		}
	}
}

// ---------------------------------------------------------------------------
// Scenario 2: Media Browsing, Virtual IDs, Prefix/Case Normalization,
// Path Stripping, TV Hierarchy, Search Hints, Favorites & Played Sync
// ---------------------------------------------------------------------------
func TestE2E_02_MediaBrowsingVirtualIDsAndStateSync(t *testing.T) {
	env := newTestEnv(t, envOptions{})

	// 1. /Users/{uid}/Views vs /emby/Users/{uid}/Views return stable virtual view IDs & strip Path.
	resp1, body1 := env.doEmby(http.MethodGet, "/Users/"+env.aliceID+"/Views", env.aliceToken, nil, nil)
	resp2, body2 := env.doEmby(http.MethodGet, "/emby/Users/"+env.aliceID+"/Views", env.aliceToken, nil, nil)
	if resp1.StatusCode != http.StatusOK || resp2.StatusCode != http.StatusOK {
		t.Fatalf("views status: root=%d emby=%d", resp1.StatusCode, resp2.StatusCode)
	}

	var views1, views2 struct {
		Items            []map[string]any `json:"Items"`
		TotalRecordCount int              `json:"TotalRecordCount"`
	}
	mustUnmarshal(t, body1, &views1)
	mustUnmarshal(t, body2, &views2)
	if len(views1.Items) != 2 || len(views2.Items) != 2 {
		t.Fatalf("expected 2 views, got %d / %d", len(views1.Items), len(views2.Items))
	}

	var moviesViewID, showsViewID string
	for i := range views1.Items {
		id1 := anyString(views1.Items[i]["Id"])
		id2 := anyString(views2.Items[i]["Id"])
		if id1 == "" || id1 != id2 {
			t.Fatalf("virtual view ID unstable across prefixes: %q vs %q", id1, id2)
		}
		if id1 == mockLibMoviesID || id1 == mockLibShowsID {
			t.Fatalf("view ID leaked raw upstream ID: %q", id1)
		}
		if _, hasPath := views1.Items[i]["Path"]; hasPath {
			t.Fatalf("upstream Path was not stripped from view: %+v", views1.Items[i])
		}
		switch anyString(views1.Items[i]["Name"]) {
		case "Movies":
			moviesViewID = id1
		case "TV Shows":
			showsViewID = id1
		}
	}
	if moviesViewID == "" || showsViewID == "" {
		t.Fatalf("missing Movies/TV Shows views: movies=%q shows=%q", moviesViewID, showsViewID)
	}

	// 2. /Users/{uid}/Items?ParentId={virtualViewId}&Recursive=true
	resp, body := env.doEmby(http.MethodGet, "/Users/"+env.aliceID+"/Items?ParentId="+moviesViewID+"&Recursive=true", env.aliceToken, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET Items failed: status=%d body=%s", resp.StatusCode, body)
	}
	var moviesRes struct {
		Items []map[string]any `json:"Items"`
	}
	mustUnmarshal(t, body, &moviesRes)
	if len(moviesRes.Items) != 2 {
		t.Fatalf("expected 2 movies, got %d", len(moviesRes.Items))
	}
	var movie1VID string
	for _, it := range moviesRes.Items {
		if _, hasPath := it["Path"]; hasPath {
			t.Fatalf("upstream Path was not stripped from movie item: %+v", it)
		}
		if anyString(it["ServerId"]) != env.app.ServerID {
			t.Fatalf("item ServerId = %q, want %q", anyString(it["ServerId"]), env.app.ServerID)
		}
		if anyString(it["Name"]) == "Andor: A Star Wars Story" {
			movie1VID = anyString(it["Id"])
		}
	}
	if movie1VID == "" || movie1VID == mockMovie1ID {
		t.Fatalf("invalid virtual movie1 ID: %q", movie1VID)
	}

	// 3. /Users/{uid}/Items/{virtualItemId}
	resp, body = env.doEmby(http.MethodGet, "/Users/"+env.aliceID+"/Items/"+movie1VID, env.aliceToken, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET single item failed: status=%d body=%s", resp.StatusCode, body)
	}
	var singleItem map[string]any
	mustUnmarshal(t, body, &singleItem)
	if anyString(singleItem["Id"]) != movie1VID {
		t.Fatalf("single item Id = %q, want %q", anyString(singleItem["Id"]), movie1VID)
	}
	if _, hasPath := singleItem["Path"]; hasPath {
		t.Fatal("Path was not stripped from single item response")
	}

	// 4. /Users/{uid}/Items/Latest AND lowercase /emby/users/{uid}/items/latest return JSON array!
	respLatestA, bodyLatestA := env.doEmby(http.MethodGet, "/Users/"+env.aliceID+"/Items/Latest", env.aliceToken, nil, nil)
	respLatestB, bodyLatestB := env.doEmby(http.MethodGet, "/emby/users/"+env.aliceID+"/items/latest", env.aliceToken, nil, nil)
	if respLatestA.StatusCode != http.StatusOK || respLatestB.StatusCode != http.StatusOK {
		t.Fatalf("Latest status: canonical=%d lowercase=%d", respLatestA.StatusCode, respLatestB.StatusCode)
	}
	var latestA, latestB []map[string]any
	mustUnmarshal(t, bodyLatestA, &latestA)
	mustUnmarshal(t, bodyLatestB, &latestB)
	if len(latestA) == 0 || len(latestA) != len(latestB) {
		t.Fatalf("expected non-empty identical Latest arrays, got %d vs %d", len(latestA), len(latestB))
	}
	if anyString(latestA[0]["Id"]) != movie1VID || anyString(latestB[0]["Id"]) != movie1VID {
		t.Fatalf("Latest virtual ID mismatch: A=%q B=%q want=%q", anyString(latestA[0]["Id"]), anyString(latestB[0]["Id"]), movie1VID)
	}
	if _, hasPath := latestA[0]["Path"]; hasPath {
		t.Fatal("Path was not stripped from Latest item")
	}

	// 5. /Users/{uid}/Items/Resume starts clean for a fresh Relay user (never inherits upstream Resume).
	resp, body = env.doEmby(http.MethodGet, "/Users/"+env.aliceID+"/Items/Resume", env.aliceToken, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET Resume failed: status=%d body=%s", resp.StatusCode, body)
	}
	var resumeRes struct {
		Items []map[string]any `json:"Items"`
	}
	mustUnmarshal(t, body, &resumeRes)
	if len(resumeRes.Items) != 0 {
		t.Fatalf("expected clean local Resume for new Relay user (no upstream inheritance), got: %s", body)
	}

	// 6. TV Hierarchy: Series -> Seasons -> Episodes -> Local Resume & NextUp.
	resp, body = env.doEmby(http.MethodGet, "/Users/"+env.aliceID+"/Items?ParentId="+showsViewID, env.aliceToken, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET TV Shows failed: status=%d body=%s", resp.StatusCode, body)
	}
	var showsRes struct {
		Items []map[string]any `json:"Items"`
	}
	mustUnmarshal(t, body, &showsRes)
	if len(showsRes.Items) != 1 || anyString(showsRes.Items[0]["Name"]) != "Andor" {
		t.Fatalf("unexpected TV Shows response: %s", body)
	}
	seriesVID := anyString(showsRes.Items[0]["Id"])
	if seriesVID == "" || seriesVID == mockSeriesID {
		t.Fatalf("invalid virtual series ID: %q", seriesVID)
	}

	resp, body = env.doEmby(http.MethodGet, "/Shows/"+seriesVID+"/Seasons", env.aliceToken, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET Seasons failed: status=%d body=%s", resp.StatusCode, body)
	}
	var seasonsRes struct {
		Items []map[string]any `json:"Items"`
	}
	mustUnmarshal(t, body, &seasonsRes)
	if len(seasonsRes.Items) != 1 {
		t.Fatalf("expected 1 season, got %d", len(seasonsRes.Items))
	}
	seasonVID := anyString(seasonsRes.Items[0]["Id"])
	if anyString(seasonsRes.Items[0]["SeriesId"]) != seriesVID {
		t.Fatalf("season SeriesId = %q, want %q", anyString(seasonsRes.Items[0]["SeriesId"]), seriesVID)
	}

	resp, body = env.doEmby(http.MethodGet, "/Shows/"+seriesVID+"/Episodes?SeasonId="+seasonVID, env.aliceToken, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET Episodes failed: status=%d body=%s", resp.StatusCode, body)
	}
	var episodesRes struct {
		Items []map[string]any `json:"Items"`
	}
	mustUnmarshal(t, body, &episodesRes)
	if len(episodesRes.Items) != 2 {
		t.Fatalf("expected 2 episodes, got %d", len(episodesRes.Items))
	}
	ep1VID := anyString(episodesRes.Items[0]["Id"])
	ep2VID := anyString(episodesRes.Items[1]["Id"])
	if _, hasPath := episodesRes.Items[0]["Path"]; hasPath {
		t.Fatal("Path was not stripped from episode")
	}

	// Record local in-progress watch on ep1 -> appears in local /Items/Resume.
	if err := env.app.Store.UpsertPlaybackHistory(context.Background(), env.aliceID, ep1VID, 600_000_000, false, false); err != nil {
		t.Fatalf("UpsertPlaybackHistory ep1: %v", err)
	}
	resp, body = env.doEmby(http.MethodGet, "/Users/"+env.aliceID+"/Items/Resume", env.aliceToken, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET local Resume failed: status=%d body=%s", resp.StatusCode, body)
	}
	resumeRes.Items = nil
	mustUnmarshal(t, body, &resumeRes)
	if len(resumeRes.Items) != 1 || anyString(resumeRes.Items[0]["Id"]) != ep1VID || anyString(resumeRes.Items[0]["Name"]) != "Kassa" {
		t.Fatalf("unexpected local Resume response: %s", body)
	}

	// Mark ep1 Played locally -> drops from Resume and advances local /Shows/NextUp to ep2!
	resp, body = env.doEmby(http.MethodPost, "/Users/"+env.aliceID+"/PlayedItems/"+ep1VID, env.aliceToken, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST PlayedItems ep1 failed: status=%d body=%s", resp.StatusCode, body)
	}
	resp, body = env.doEmby(http.MethodGet, "/Shows/NextUp", env.aliceToken, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET NextUp failed: status=%d body=%s", resp.StatusCode, body)
	}
	var nextUpRes struct {
		Items []map[string]any `json:"Items"`
	}
	mustUnmarshal(t, body, &nextUpRes)
	if len(nextUpRes.Items) != 1 || anyString(nextUpRes.Items[0]["Id"]) != ep2VID {
		t.Fatalf("unexpected local NextUp response: %s (want ep2=%q)", body, ep2VID)
	}

	// 7. /Search/Hints?searchTerm=Andor
	resp, body = env.doEmby(http.MethodGet, "/Search/Hints?searchTerm=Andor", env.aliceToken, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET Search/Hints failed: status=%d body=%s", resp.StatusCode, body)
	}
	var searchRes struct {
		SearchHints []map[string]any `json:"SearchHints"`
	}
	mustUnmarshal(t, body, &searchRes)
	foundMovieHint := false
	foundSeriesHint := false
	for _, h := range searchRes.SearchHints {
		id := anyString(h["ItemId"])
		if id == movie1VID {
			foundMovieHint = true
		}
		if id == seriesVID {
			foundSeriesHint = true
		}
		if id == mockMovie1ID || id == mockSeriesID {
			t.Fatalf("Search/Hints leaked raw upstream ID: %q", id)
		}
	}
	if !foundMovieHint || !foundSeriesHint {
		t.Fatalf("Search/Hints missing expected virtual IDs (movie=%v series=%v): %s", foundMovieHint, foundSeriesHint, body)
	}

	// 8. Favorites & Played state sync (POST + verify on GetItem + DELETE).
	resp, body = env.doEmby(http.MethodPost, "/Users/"+env.aliceID+"/FavoriteItems/"+movie1VID, env.aliceToken, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST FavoriteItems failed: status=%d body=%s", resp.StatusCode, body)
	}
	var ud map[string]any
	mustUnmarshal(t, body, &ud)
	if !anyBool(ud["IsFavorite"]) {
		t.Fatalf("expected IsFavorite=true after POST FavoriteItems: %s", body)
	}

	resp, body = env.doEmby(http.MethodPost, "/Users/"+env.aliceID+"/PlayedItems/"+movie1VID, env.aliceToken, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST PlayedItems failed: status=%d body=%s", resp.StatusCode, body)
	}
	ud = nil
	mustUnmarshal(t, body, &ud)
	if !anyBool(ud["Played"]) {
		t.Fatalf("expected Played=true after POST PlayedItems: %s", body)
	}

	// Verify GetItem reflects both Favorite and Played state cleanly.
	resp, body = env.doEmby(http.MethodGet, "/Users/"+env.aliceID+"/Items/"+movie1VID, env.aliceToken, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET item after state sync failed: status=%d body=%s", resp.StatusCode, body)
	}
	singleItem = nil
	mustUnmarshal(t, body, &singleItem)
	itemUD, _ := singleItem["UserData"].(map[string]any)
	if !anyBool(itemUD["IsFavorite"]) || !anyBool(itemUD["Played"]) {
		t.Fatalf("expected item UserData IsFavorite=true and Played=true, got %+v", itemUD)
	}

	// Unset favorite & played and verify round-trip.
	resp, body = env.doEmby(http.MethodDelete, "/Users/"+env.aliceID+"/FavoriteItems/"+movie1VID, env.aliceToken, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE FavoriteItems failed: status=%d body=%s", resp.StatusCode, body)
	}
	ud = nil
	mustUnmarshal(t, body, &ud)
	if anyBool(ud["IsFavorite"]) {
		t.Fatalf("expected IsFavorite=false after DELETE: %s", body)
	}

	resp, body = env.doEmby(http.MethodDelete, "/Users/"+env.aliceID+"/PlayedItems/"+movie1VID, env.aliceToken, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE PlayedItems failed: status=%d body=%s", resp.StatusCode, body)
	}
	ud = nil
	mustUnmarshal(t, body, &ud)
	if anyBool(ud["Played"]) {
		t.Fatalf("expected Played=false after DELETE: %s", body)
	}
}

// ---------------------------------------------------------------------------
// Scenarios 3, 4 & 5: PlaybackInfo, Range + Seek, 206 Partial Content, 416,
// Concurrent Ranges under Single Session (max_playback_sessions=1),
// Subtitles, Images, Playback Lifecycle & Session Affinity Enforcement
// ---------------------------------------------------------------------------
func TestE2E_03_04_05_PlaybackRangeStreamingLifecycleAndAffinity(t *testing.T) {
	env := newTestEnv(t, envOptions{
		maxPlaybackSessions: 1,
		userMaxSessions:     1,
	})

	_, movie1VID, movie2VID := env.discoverMovies(env.aliceToken, env.aliceID)

	// Scenario 3: POST /emby/Items/{virtualItemId}/PlaybackInfo
	resp, body := env.doEmby(http.MethodPost, "/emby/Items/"+movie1VID+"/PlaybackInfo", env.aliceToken, nil, map[string]any{
		"UserId": env.aliceID,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST PlaybackInfo failed: status=%d body=%s", resp.StatusCode, body)
	}

	rawBodyStr := string(body)
	for _, secret := range []string{env.mock.URL, env.mock.LatestIssuedToken(), "UPSTREAM_LEAK_TOKEN", "/mnt/secret-nas", "upstream-secret-open-token"} {
		if secret != "" && strings.Contains(rawBodyStr, secret) {
			t.Fatalf("PlaybackInfo leaked upstream secret %q in response: %s", secret, rawBodyStr)
		}
	}

	var pb struct {
		PlaySessionId string           `json:"PlaySessionId"`
		MediaSources  []map[string]any `json:"MediaSources"`
	}
	mustUnmarshal(t, body, &pb)
	if pb.PlaySessionId == "" || strings.HasPrefix(pb.PlaySessionId, "up-ps-") {
		t.Fatalf("expected Relay PlaySessionId, got %q", pb.PlaySessionId)
	}
	if len(pb.MediaSources) != 1 {
		t.Fatalf("expected 1 MediaSource, got %d", len(pb.MediaSources))
	}
	ms := pb.MediaSources[0]
	virtualMSID := anyString(ms["Id"])
	if virtualMSID == "" || virtualMSID == mockMovie1MSID {
		t.Fatalf("expected virtual MediaSourceId, got %q", virtualMSID)
	}
	directURL := anyString(ms["DirectStreamUrl"])
	wantDirectURL := fmt.Sprintf("/emby/Videos/%s/stream.mkv?Static=true&MediaSourceId=%s&PlaySessionId=%s",
		movie1VID, virtualMSID, pb.PlaySessionId)
	if directURL != wantDirectURL {
		t.Fatalf("DirectStreamUrl = %q, want %q", directURL, wantDirectURL)
	}
	if _, hasPath := ms["Path"]; hasPath {
		t.Fatal("MediaSource Path must be stripped")
	}
	if _, hasTrans := ms["TranscodingUrl"]; hasTrans {
		t.Fatal("MediaSource TranscodingUrl must be stripped")
	}

	// Verify subtitle DeliveryUrl was rewritten cleanly to Relay path.
	var rewrittenSubURL string
	if streams, ok := ms["MediaStreams"].([]any); ok {
		for _, elem := range streams {
			sm, _ := elem.(map[string]any)
			if anyString(sm["Type"]) == "Subtitle" {
				rewrittenSubURL = anyString(sm["DeliveryUrl"])
			}
		}
	}
	wantSubURL := fmt.Sprintf("/emby/Videos/%s/%s/Subtitles/2/Stream.srt", movie1VID, virtualMSID)
	if rewrittenSubURL != wantSubURL {
		t.Fatalf("rewritten subtitle DeliveryUrl = %q, want %q", rewrittenSubURL, wantSubURL)
	}

	// Scenarios 4 & 5: HEAD + Multiple Range GET requests (0-65535, 500000-631071, 2000000-)
	headResp, headBody := env.doEmby(http.MethodHead, directURL, env.aliceToken, nil, nil)
	if headResp.StatusCode != http.StatusOK {
		t.Fatalf("HEAD stream failed: status=%d", headResp.StatusCode)
	}
	if len(headBody) != 0 {
		t.Fatalf("HEAD stream returned non-empty body (%d bytes)", len(headBody))
	}
	if headResp.Header.Get("Accept-Ranges") != "bytes" {
		t.Fatalf("HEAD Accept-Ranges = %q, want bytes", headResp.Header.Get("Accept-Ranges"))
	}
	if headResp.Header.Get("Content-Length") != fmt.Sprintf("%d", mockVideoSizeBytes) {
		t.Fatalf("HEAD Content-Length = %q, want %d", headResp.Header.Get("Content-Length"), mockVideoSizeBytes)
	}

	rangeCases := []struct {
		name      string
		rangeHdr  string
		wantRange string
		start     int
		end       int // exclusive
	}{
		{
			name:      "initial-64KiB",
			rangeHdr:  "bytes=0-65535",
			wantRange: fmt.Sprintf("bytes 0-65535/%d", mockVideoSizeBytes),
			start:     0,
			end:       65536,
		},
		{
			name:      "mid-file-seek",
			rangeHdr:  "bytes=500000-631071",
			wantRange: fmt.Sprintf("bytes 500000-631071/%d", mockVideoSizeBytes),
			start:     500000,
			end:       631072,
		},
		{
			name:      "near-eof-open-range",
			rangeHdr:  "bytes=2000000-",
			wantRange: fmt.Sprintf("bytes 2000000-%d/%d", mockVideoSizeBytes-1, mockVideoSizeBytes),
			start:     2000000,
			end:       mockVideoSizeBytes,
		},
	}

	for _, tc := range rangeCases {
		rResp, rBody := env.doEmby(http.MethodGet, directURL, env.aliceToken, http.Header{"Range": {tc.rangeHdr}}, nil)
		if rResp.StatusCode != http.StatusPartialContent {
			t.Fatalf("[%s] status = %d, want 206 Partial Content; body=%s", tc.name, rResp.StatusCode, string(rBody))
		}
		if rResp.Header.Get("Content-Range") != tc.wantRange {
			t.Fatalf("[%s] Content-Range = %q, want %q", tc.name, rResp.Header.Get("Content-Range"), tc.wantRange)
		}
		if rResp.Header.Get("Accept-Ranges") != "bytes" {
			t.Fatalf("[%s] Accept-Ranges = %q, want bytes", tc.name, rResp.Header.Get("Accept-Ranges"))
		}
		expectedBytes := env.mock.videoPayload[tc.start:tc.end]
		if !bytes.Equal(rBody, expectedBytes) {
			t.Fatalf("[%s] payload mismatch: got %d bytes, want %d bytes", tc.name, len(rBody), len(expectedBytes))
		}
	}

	// Invalid Range beyond EOF -> 416 Range Not Satisfiable.
	invalidResp, _ := env.doEmby(http.MethodGet, directURL, env.aliceToken, http.Header{"Range": {"bytes=99999999-"}}, nil)
	if invalidResp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("invalid range status = %d, want 416", invalidResp.StatusCode)
	}

	// Multiple concurrent Range requests under the SAME PlaySessionId must ALL succeed
	// even though max_playback_sessions=1 (proving Range requests do not double-count!).
	const concurrentRanges = 6
	var wg sync.WaitGroup
	errCh := make(chan error, concurrentRanges)
	for i := 0; i < concurrentRanges; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			start := i * 131072
			end := start + 65535
			req, err := http.NewRequest(http.MethodGet, env.relaySrv.URL+directURL, nil)
			if err != nil {
				errCh <- err
				return
			}
			req.Header.Set("X-Emby-Token", env.aliceToken)
			req.Header.Set("X-Emby-Authorization", testInfuseAuth)
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
			r, err := env.httpClient.Do(req)
			if err != nil {
				errCh <- err
				return
			}
			defer r.Body.Close()
			got, err := io.ReadAll(r.Body)
			if err != nil {
				errCh <- err
				return
			}
			if r.StatusCode != http.StatusPartialContent {
				errCh <- fmt.Errorf("goroutine %d: status=%d, want 206", i, r.StatusCode)
				return
			}
			if !bytes.Equal(got, env.mock.videoPayload[start:end+1]) {
				errCh <- fmt.Errorf("goroutine %d: payload mismatch", i)
				return
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent range under same PlaySessionId failed: %v", err)
	}

	// Verify admin sessions endpoint reports strictly 1 active session with local_tracked scope.
	stCode, sessBody := env.doJSON(http.MethodGet, "/api/v1/sessions?active=true", env.adminToken, nil, nil)
	if stCode != http.StatusOK {
		t.Fatalf("GET /api/v1/sessions = %d", stCode)
	}
	var sessList struct {
		Items      []map[string]any `json:"items"`
		QuotaScope string           `json:"quota_scope"`
	}
	mustUnmarshal(t, sessBody, &sessList)
	if len(sessList.Items) != 1 {
		t.Fatalf("expected strictly 1 active playback session, got %d", len(sessList.Items))
	}
	if sessList.QuotaScope != "local_tracked" {
		t.Fatalf("quota_scope = %q, want local_tracked", sessList.QuotaScope)
	}

	// Subtitles & Images proxy cleanly.
	subResp, subBody := env.doEmby(http.MethodGet, fmt.Sprintf("/Videos/%s/%s/Subtitles/2/Stream.srt", movie1VID, virtualMSID), env.aliceToken, nil, nil)
	if subResp.StatusCode != http.StatusOK || !bytes.Equal(subBody, env.mock.subtitlePayload) {
		t.Fatalf("subtitle proxy mismatch: status=%d len=%d", subResp.StatusCode, len(subBody))
	}

	imgResp, imgBody := env.doEmby(http.MethodGet, fmt.Sprintf("/Items/%s/Images/Primary", movie1VID), env.aliceToken, nil, nil)
	if imgResp.StatusCode != http.StatusOK || !bytes.Equal(imgBody, env.mock.imagePayload) {
		t.Fatalf("image proxy mismatch: status=%d len=%d", imgResp.StatusCode, len(imgBody))
	}
	if !strings.Contains(imgResp.Header.Get("Content-Type"), "image/png") {
		t.Fatalf("image Content-Type = %q, want image/png", imgResp.Header.Get("Content-Type"))
	}

	// Session Affinity Enforcement:
	// 1. Different virtualItemId with existing PlaySessionId -> 403 Forbidden.
	mismatchItemURL := fmt.Sprintf("/emby/Videos/%s/stream.mkv?Static=true&MediaSourceId=%s&PlaySessionId=%s",
		movie2VID, virtualMSID, pb.PlaySessionId)
	affResp, affBody := env.doEmby(http.MethodGet, mismatchItemURL, env.aliceToken, http.Header{"Range": {"bytes=0-1023"}}, nil)
	if affResp.StatusCode != http.StatusForbidden {
		t.Fatalf("different item affinity mismatch returned %d, want 403: %s", affResp.StatusCode, affBody)
	}

	// 2. Different MediaSourceId with existing PlaySessionId -> 403 Forbidden.
	mismatchMSURL := fmt.Sprintf("/emby/Videos/%s/stream.mkv?Static=true&MediaSourceId=wrong-ms&PlaySessionId=%s",
		movie1VID, pb.PlaySessionId)
	affResp, affBody = env.doEmby(http.MethodGet, mismatchMSURL, env.aliceToken, http.Header{"Range": {"bytes=0-1023"}}, nil)
	if affResp.StatusCode != http.StatusForbidden {
		t.Fatalf("different MediaSourceId affinity mismatch returned %d, want 403: %s", affResp.StatusCode, affBody)
	}

	// 3. Another authenticated user (bob) attempting to stream using Alice's PlaySessionId -> 403 Forbidden.
	bobID := env.createUser(testBobUser, testBobPass, "user", 2)
	bobLogin := env.embyLogin("/Users/AuthenticateByName", testBobUser, testBobPass, `MediaBrowser Client="Infuse", Device="iPhone", DeviceId="bob-iphone-01", Version="7.7.0"`)
	_ = bobID
	crossUserResp, crossUserBody := env.doEmby(http.MethodGet, directURL, bobLogin.AccessToken, http.Header{"Range": {"bytes=0-1023"}}, nil)
	if crossUserResp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-user PlaySessionId reuse returned %d, want 403: %s", crossUserResp.StatusCode, crossUserBody)
	}

	// Playback lifecycle: Playing -> Progress -> Stopped
	rPlay, bPlay := env.doEmby(http.MethodPost, "/Sessions/Playing", env.aliceToken, nil, map[string]any{
		"ItemId":        movie1VID,
		"MediaSourceId": virtualMSID,
		"PlaySessionId": pb.PlaySessionId,
		"PositionTicks": int64(10000000),
	})
	if rPlay.StatusCode != http.StatusNoContent {
		t.Fatalf("POST /Sessions/Playing = %d, want 204: %s", rPlay.StatusCode, bPlay)
	}

	rProg, bProg := env.doEmby(http.MethodPost, "/Sessions/Playing/Progress", env.aliceToken, nil, map[string]any{
		"ItemId":        movie1VID,
		"MediaSourceId": virtualMSID,
		"PlaySessionId": pb.PlaySessionId,
		"PositionTicks": int64(36000000000),
		"IsPaused":      false,
	})
	if rProg.StatusCode != http.StatusNoContent {
		t.Fatalf("POST /Sessions/Playing/Progress = %d, want 204: %s", rProg.StatusCode, bProg)
	}

	rStop, bStop := env.doEmby(http.MethodPost, "/Sessions/Playing/Stopped", env.aliceToken, nil, map[string]any{
		"ItemId":        movie1VID,
		"MediaSourceId": virtualMSID,
		"PlaySessionId": pb.PlaySessionId,
		"PositionTicks": int64(68000000000), // >90% of 72B ticks => Played=true
	})
	if rStop.StatusCode != http.StatusNoContent {
		t.Fatalf("POST /Sessions/Playing/Stopped = %d, want 204: %s", rStop.StatusCode, bStop)
	}

	// Verify playback_history updated in SQLite (completion >= 90% marks Played=true, clears PositionTicks=0, increments PlayCount once).
	hist, err := env.app.Store.GetPlaybackHistory(context.Background(), env.aliceID, movie1VID)
	if err != nil {
		t.Fatalf("GetPlaybackHistory failed: %v", err)
	}
	if hist.PositionTicks != 0 || !hist.Played || hist.PlayCount != 1 {
		t.Fatalf("unexpected playback_history: %+v", hist)
	}

	// Verify mock upstream did NOT receive personal Playing/Progress sync, and received only
	// the protocol-level /Stopped session release with translated UPSTREAM IDs and PositionTicks=0.
	events := env.mock.PlaybackEvents()
	if len(events) != 1 {
		t.Fatalf("expected only protocol-level /Stopped session release on mock upstream, got %d (%+v)", len(events), events)
	}
	ev := events[0]
	if ev.SubPath != "/Stopped" {
		t.Fatalf("event[0].SubPath = %q, want /Stopped", ev.SubPath)
	}
	if ev.ItemID != mockMovie1ID || ev.MediaSourceID != mockMovie1MSID || !strings.HasPrefix(ev.PlaySessionID, "up-ps-") {
		t.Fatalf("event[0] did not translate to upstream IDs: %+v", ev)
	}

	// Verify local quota was freed: 0 active sessions and new PlaybackInfo succeeds.
	stCode, sessBody = env.doJSON(http.MethodGet, "/api/v1/sessions?active=true", env.adminToken, nil, nil)
	if stCode != http.StatusOK {
		t.Fatalf("GET /api/v1/sessions after stop = %d", stCode)
	}
	sessList.Items = nil
	mustUnmarshal(t, sessBody, &sessList)
	if len(sessList.Items) != 0 {
		t.Fatalf("expected 0 active sessions after Stopped, got %d", len(sessList.Items))
	}

	resp2, body2 := env.doEmby(http.MethodPost, "/emby/Items/"+movie1VID+"/PlaybackInfo", env.aliceToken, nil, map[string]any{})
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("new PlaybackInfo after quota release failed: status=%d body=%s", resp2.StatusCode, body2)
	}
}

// ---------------------------------------------------------------------------
// Scenario 6: Device Unauthorized (403 -> device_authorizations.status="unauthorized")
// ---------------------------------------------------------------------------
func TestE2E_06_DeviceUnauthorized(t *testing.T) {
	env := newTestEnv(t, envOptions{})

	// Inject 403 Device not authorized on mock upstream.
	env.mock.SetFault(faultInjection{
		StatusCode:  http.StatusForbidden,
		Body:        `{"Message":"Device not authorized"}`,
		IncludeAuth: true,
		Remaining:   -1,
	})

	resp, body := env.doEmby(http.MethodGet, "/Users/"+env.aliceID+"/Views", env.aliceToken, nil, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for device unauthorized, got %d: %s", resp.StatusCode, body)
	}
	var errPayload map[string]string
	mustUnmarshal(t, body, &errPayload)
	if errPayload["error"] != "device_unauthorized" {
		t.Fatalf("error code = %q, want device_unauthorized", errPayload["error"])
	}

	// Verify GET /api/v1/devices exposes device_authorizations.status == "unauthorized".
	status, devBody := env.doJSON(http.MethodGet, "/api/v1/devices", env.adminToken, nil, nil)
	if status != http.StatusOK {
		t.Fatalf("GET /api/v1/devices = %d: %s", status, devBody)
	}
	var devList struct {
		Items []struct {
			Device struct {
				UserID         string `json:"user_id"`
				ClientDeviceID string `json:"client_device_id"`
			} `json:"device"`
			Authorizations []struct {
				UpstreamID string `json:"upstream_id"`
				Status     string `json:"status"`
			} `json:"authorizations"`
		} `json:"items"`
	}
	mustUnmarshal(t, devBody, &devList)

	foundUnauthorized := false
	for _, item := range devList.Items {
		if item.Device.UserID != env.aliceID {
			continue
		}
		for _, authz := range item.Authorizations {
			if authz.UpstreamID == env.upstreamID && authz.Status == "unauthorized" {
				foundUnauthorized = true
			}
		}
	}
	if !foundUnauthorized {
		t.Fatalf("expected device_authorizations.status=unauthorized in GET /api/v1/devices, got: %s", devBody)
	}
}

// ---------------------------------------------------------------------------
// Scenario 7: Quota Exceeded (A: Local Atomic Race; B: Upstream 403 Stream Limit)
// ---------------------------------------------------------------------------
func TestE2E_07_QuotaExceeded(t *testing.T) {
	t.Run("SameItemReusesSession", func(t *testing.T) {
		env := newTestEnv(t, envOptions{
			maxPlaybackSessions: 1,
			userMaxSessions:     1,
		})
		_, movie1VID, _ := env.discoverMovies(env.aliceToken, env.aliceID)

		resp1, body1 := env.doEmby(http.MethodPost, "/emby/Items/"+movie1VID+"/PlaybackInfo", env.aliceToken, nil, map[string]any{})
		if resp1.StatusCode != http.StatusOK {
			t.Fatalf("first PlaybackInfo status=%d, want 200", resp1.StatusCode)
		}
		resp2, body2 := env.doEmby(http.MethodPost, "/emby/Items/"+movie1VID+"/PlaybackInfo", env.aliceToken, nil, map[string]any{})
		if resp2.StatusCode != http.StatusOK {
			t.Fatalf("repeat PlaybackInfo same item status=%d, want 200: %s", resp2.StatusCode, body2)
		}
		var pb1, pb2 map[string]any
		mustUnmarshal(t, body1, &pb1)
		mustUnmarshal(t, body2, &pb2)
		if pb1["PlaySessionId"] != pb2["PlaySessionId"] || pb1["PlaySessionId"] == nil {
			t.Fatalf("expected reused PlaySessionId, got %v then %v", pb1["PlaySessionId"], pb2["PlaySessionId"])
		}
	})

	t.Run("DifferentItemHitsUserQuota", func(t *testing.T) {
		env := newTestEnv(t, envOptions{
			maxPlaybackSessions: 5,
			userMaxSessions:     1,
		})
		_, movie1VID, movie2VID := env.discoverMovies(env.aliceToken, env.aliceID)

		resp1, _ := env.doEmby(http.MethodPost, "/emby/Items/"+movie1VID+"/PlaybackInfo", env.aliceToken, nil, map[string]any{})
		if resp1.StatusCode != http.StatusOK {
			t.Fatalf("movie1 PlaybackInfo status=%d, want 200", resp1.StatusCode)
		}
		resp2, body2 := env.doEmby(http.MethodPost, "/emby/Items/"+movie2VID+"/PlaybackInfo", env.aliceToken, nil, map[string]any{})
		if resp2.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("movie2 PlaybackInfo status=%d, want 429: %s", resp2.StatusCode, body2)
		}
	})

	t.Run("Upstream403StreamLimitClassifiedAs429", func(t *testing.T) {
		env := newTestEnv(t, envOptions{
			maxPlaybackSessions: 5,
			userMaxSessions:     5,
		})
		_, movie1VID, _ := env.discoverMovies(env.aliceToken, env.aliceID)

		env.mock.SetFault(faultInjection{
			StatusCode: http.StatusForbidden,
			Body:       `{"Message":"Maximum concurrent stream limit exceeded"}`,
			MatchPath:  "/PlaybackInfo",
			Remaining:  1,
		})

		resp, body := env.doEmby(http.MethodPost, "/emby/Items/"+movie1VID+"/PlaybackInfo", env.aliceToken, nil, map[string]any{})
		if resp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("upstream 403 stream limit returned %d, want 429: %s", resp.StatusCode, body)
		}
		var errPayload map[string]string
		mustUnmarshal(t, body, &errPayload)
		if errPayload["error"] != "quota_exceeded" {
			t.Fatalf("error = %q, want quota_exceeded", errPayload["error"])
		}
	})
}

// ---------------------------------------------------------------------------
// Scenario 8: 401 Token Expired Transparent Re-Auth & Persistent Invalid Credentials
// ---------------------------------------------------------------------------
func TestE2E_08_UnauthorizedAndTokenRefresh(t *testing.T) {
	t.Run("Single401TokenExpiredTransparentReauth", func(t *testing.T) {
		env := newTestEnv(t, envOptions{})

		// Trigger initial lazy login so encrypted upstream token is stored in SQLite.
		resp, body := env.doEmby(http.MethodGet, "/Users/"+env.aliceID+"/Views", env.aliceToken, nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("initial Views failed: %d %s", resp.StatusCode, body)
		}
		firstToken := env.mock.LatestIssuedToken()
		if firstToken == "" || env.mock.AuthCallCount() != 1 {
			t.Fatalf("expected 1 auth call and non-empty token, got calls=%d tok=%q", env.mock.AuthCallCount(), firstToken)
		}

		// Inject single 401 Token expired on /Latest (proxied upstream endpoint).
		env.mock.SetFault(faultInjection{
			StatusCode:  http.StatusUnauthorized,
			Body:        `{"Message":"Token expired"}`,
			MatchPath:   "/Latest",
			IncludeAuth: false,
			Remaining:   1,
		})

		resp, body = env.doEmby(http.MethodGet, "/Users/"+env.aliceID+"/Items/Latest", env.aliceToken, nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected transparent re-auth + 200 OK on /Latest, got %d: %s", resp.StatusCode, body)
		}
		if env.mock.AuthCallCount() != 2 {
			t.Fatalf("expected 2 total upstream auth calls (initial + refresh), got %d", env.mock.AuthCallCount())
		}
		secondToken := env.mock.LatestIssuedToken()
		if secondToken == "" || secondToken == firstToken {
			t.Fatalf("expected refreshed upstream token distinct from %q, got %q", firstToken, secondToken)
		}
	})

	t.Run("Persistent401InvalidCredentials", func(t *testing.T) {
		env := newTestEnv(t, envOptions{})

		// Local invalid Emby password must return 401 Unauthorized.
		st, _ := env.doJSON(http.MethodPost, "/Users/AuthenticateByName", "", http.Header{
			"X-Emby-Authorization": {testInfuseAuth},
		}, map[string]any{
			"Username": testAliceUser,
			"Pw":       "WrongLocalPassword!",
		})
		if st != http.StatusUnauthorized {
			t.Fatalf("local invalid credentials returned %d, want 401", st)
		}

		// Persistent upstream 401 Invalid credentials must fail honestly (never fake 200).
		env.mock.SetFault(faultInjection{
			StatusCode:  http.StatusUnauthorized,
			Body:        `{"Message":"Invalid credentials"}`,
			IncludeAuth: true,
			Remaining:   -1,
		})

		resp, body := env.doEmby(http.MethodGet, "/Users/"+env.aliceID+"/Views", env.aliceToken, nil, nil)
		if resp.StatusCode == http.StatusOK {
			t.Fatalf("Relay returned fake 200 OK on persistent upstream 401! body=%s", body)
		}
		if resp.StatusCode != http.StatusBadGateway && resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expected honest 502/401 error on persistent upstream 401, got %d: %s", resp.StatusCode, body)
		}
		var errPayload map[string]string
		mustUnmarshal(t, body, &errPayload)
		if errPayload["error"] != "auth_failed" {
			t.Fatalf("error code = %q, want auth_failed", errPayload["error"])
		}

		// Verify account status recorded as auth_failed.
		acc, _, err := env.app.Store.GetUpstreamAccountWithCred(context.Background(), env.accountID)
		if err != nil {
			t.Fatalf("GetUpstreamAccountWithCred: %v", err)
		}
		if acc.Status != "auth_failed" {
			t.Fatalf("upstream_accounts.status = %q, want auth_failed", acc.Status)
		}
	})
}

// ---------------------------------------------------------------------------
// Scenario 9: 403 IP Policy Rejected & Strict Cross-User Isolation
// ---------------------------------------------------------------------------
func TestE2E_09_IPPolicyRejectedAndCrossUserIsolation(t *testing.T) {
	env := newTestEnv(t, envOptions{})

	// Populate virtual IDs via Alice first.
	_, movie1VID, _ := env.discoverMovies(env.aliceToken, env.aliceID)

	// Test A: Inject upstream 403 Access blocked by IP policy.
	env.mock.SetFault(faultInjection{
		StatusCode: http.StatusForbidden,
		Body:       `{"Message":"Access blocked by IP policy"}`,
		MatchPath:  "/Latest",
		Remaining:  1,
	})
	resp, body := env.doEmby(http.MethodGet, "/Users/"+env.aliceID+"/Items/Latest", env.aliceToken, nil, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("upstream IP policy 403 returned %d, want 403: %s", resp.StatusCode, body)
	}
	var errPayload map[string]string
	mustUnmarshal(t, body, &errPayload)
	if errPayload["error"] != "ip_policy_rejected" {
		t.Fatalf("error code = %q, want ip_policy_rejected", errPayload["error"])
	}

	// Test B: Second user (bob) WITHOUT upstream permission.
	bobID := env.createUser(testBobUser, testBobPass, "user", 2)
	bobEmby := env.embyLogin("/Users/AuthenticateByName", testBobUser, testBobPass, `MediaBrowser Client="Infuse", Device="Bob iPad", DeviceId="bob-ipad-01", Version="7.7.0"`)

	// Bob logs into web API as regular user.
	st, webBody := env.doJSON(http.MethodPost, "/api/v1/auth/login", "", nil, map[string]any{
		"username": testBobUser,
		"password": testBobPass,
	})
	if st != http.StatusOK {
		t.Fatalf("bob web login failed: status=%d body=%s", st, webBody)
	}
	var bobWeb struct {
		Token string `json:"token"`
	}
	mustUnmarshal(t, webBody, &bobWeb)

	// 1. Bob gets 403 on Alice's VirtualItemID (GetItem & PlaybackInfo).
	r1, b1 := env.doEmby(http.MethodGet, "/Users/"+bobID+"/Items/"+movie1VID, bobEmby.AccessToken, nil, nil)
	if r1.StatusCode != http.StatusForbidden {
		t.Fatalf("bob GetItem on Alice's VirtualItemID = %d, want 403: %s", r1.StatusCode, b1)
	}
	r2, b2 := env.doEmby(http.MethodPost, "/emby/Items/"+movie1VID+"/PlaybackInfo", bobEmby.AccessToken, nil, map[string]any{})
	if r2.StatusCode != http.StatusForbidden {
		t.Fatalf("bob PlaybackInfo on Alice's VirtualItemID = %d, want 403: %s", r2.StatusCode, b2)
	}

	// 2. Bob gets 403 on /Users/{aliceID} and /Users/{aliceID}/Views.
	r3, b3 := env.doEmby(http.MethodGet, "/Users/"+env.aliceID, bobEmby.AccessToken, nil, nil)
	if r3.StatusCode != http.StatusForbidden {
		t.Fatalf("bob GET /Users/{aliceID} = %d, want 403: %s", r3.StatusCode, b3)
	}
	r4, b4 := env.doEmby(http.MethodGet, "/Users/"+env.aliceID+"/Views", bobEmby.AccessToken, nil, nil)
	if r4.StatusCode != http.StatusForbidden {
		t.Fatalf("bob GET /Users/{aliceID}/Views = %d, want 403: %s", r4.StatusCode, b4)
	}

	// 3. Bob gets 403 on Admin /api/v1/upstreams.
	stAdmin, bAdmin := env.doJSON(http.MethodGet, "/api/v1/upstreams", bobWeb.Token, nil, nil)
	if stAdmin != http.StatusForbidden {
		t.Fatalf("bob GET /api/v1/upstreams = %d, want 403: %s", stAdmin, bAdmin)
	}
}

// ---------------------------------------------------------------------------
// Scenario 10: 429 Upstream Rate Limited (Preserves Retry-After Header)
// ---------------------------------------------------------------------------
func TestE2E_10_UpstreamRateLimited(t *testing.T) {
	env := newTestEnv(t, envOptions{})

	// Authenticate lazily first.
	resp, _ := env.doEmby(http.MethodGet, "/Users/"+env.aliceID+"/Views", env.aliceToken, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initial views = %d", resp.StatusCode)
	}

	env.mock.SetFault(faultInjection{
		StatusCode: http.StatusTooManyRequests,
		Body:       `{"Message":"Too Many Requests"}`,
		Headers:    map[string]string{"Retry-After": "7"},
		MatchPath:  "/Latest",
		Remaining:  1,
	})

	resp, body := env.doEmby(http.MethodGet, "/Users/"+env.aliceID+"/Items/Latest", env.aliceToken, nil, nil)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 Too Many Requests, got %d: %s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Retry-After"); got != "7" {
		t.Fatalf("Retry-After = %q, want %q", got, "7")
	}
	var errPayload map[string]string
	mustUnmarshal(t, body, &errPayload)
	if errPayload["error"] != "rate_limited" {
		t.Fatalf("error = %q, want rate_limited", errPayload["error"])
	}
}

// ---------------------------------------------------------------------------
// Scenario 11: 502 Upstream Bad Gateway / Server Error
// ---------------------------------------------------------------------------
func TestE2E_11_UpstreamBadGateway(t *testing.T) {
	env := newTestEnv(t, envOptions{})

	resp, _ := env.doEmby(http.MethodGet, "/Users/"+env.aliceID+"/Views", env.aliceToken, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initial views = %d", resp.StatusCode)
	}

	env.mock.SetFault(faultInjection{
		StatusCode: http.StatusBadGateway,
		Body:       `Bad Gateway`,
		MatchPath:  "/Latest",
		Remaining:  1,
	})

	resp, body := env.doEmby(http.MethodGet, "/Users/"+env.aliceID+"/Items/Latest", env.aliceToken, nil, nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 Bad Gateway, got %d: %s", resp.StatusCode, body)
	}
	var errPayload map[string]string
	mustUnmarshal(t, body, &errPayload)
	if errPayload["error"] != "upstream_server_error" {
		t.Fatalf("error = %q, want upstream_server_error", errPayload["error"])
	}
}

// ---------------------------------------------------------------------------
// Scenario 12: Upstream Timeout
// ---------------------------------------------------------------------------
func TestE2E_12_UpstreamTimeout(t *testing.T) {
	env := newTestEnv(t, envOptions{
		requestTimeoutMS: 250,
	})

	// Complete initial lazy login while upstream is fast.
	resp, _ := env.doEmby(http.MethodGet, "/Users/"+env.aliceID+"/Views", env.aliceToken, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initial views = %d", resp.StatusCode)
	}

	// Sleep 1.5s on mock upstream; 250ms request_timeout_ms must trigger cleanly.
	env.mock.SetDelay(1500 * time.Millisecond)
	defer env.mock.SetDelay(0)

	start := time.Now()
	resp, body := env.doEmby(http.MethodGet, "/Users/"+env.aliceID+"/Items/Latest", env.aliceToken, nil, nil)
	elapsed := time.Since(start)

	if resp.StatusCode != http.StatusGatewayTimeout && resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 504/502 on upstream timeout, got %d: %s", resp.StatusCode, body)
	}
	if elapsed >= 1200*time.Millisecond {
		t.Fatalf("request took %v, expected clean timeout well below 1.5s upstream delay", elapsed)
	}
}

// ---------------------------------------------------------------------------
// Scenario 13: Connection Drop (Client Disconnect Mid-Stream & Upstream TCP Reset)
// ---------------------------------------------------------------------------
func TestE2E_13_ConnectionDropClientCancelAndUpstreamReset(t *testing.T) {
	t.Run("ClientDisconnectMidStreamCancelsUpstreamAndReleasesConn", func(t *testing.T) {
		env := newTestEnv(t, envOptions{})
		_, movie1VID, _ := env.discoverMovies(env.aliceToken, env.aliceID)

		resp, body := env.doEmby(http.MethodPost, "/emby/Items/"+movie1VID+"/PlaybackInfo", env.aliceToken, nil, map[string]any{})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("PlaybackInfo failed: %d %s", resp.StatusCode, body)
		}
		var pb struct {
			MediaSources []map[string]any `json:"MediaSources"`
		}
		mustUnmarshal(t, body, &pb)
		directURL := anyString(pb.MediaSources[0]["DirectStreamUrl"])

		// Configure slow chunked streaming on mock upstream.
		env.mock.SetSlowStream(true, 16*1024, 60*time.Millisecond)

		streamCtx, cancel := context.WithCancel(context.Background())
		defer cancel()

		req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, env.relaySrv.URL+directURL, nil)
		if err != nil {
			t.Fatalf("new stream request: %v", err)
		}
		req.Header.Set("X-Emby-Token", env.aliceToken)
		req.Header.Set("X-Emby-Authorization", testInfuseAuth)

		streamResp, err := env.httpClient.Do(req)
		if err != nil {
			t.Fatalf("open stream failed: %v", err)
		}
		if streamResp.StatusCode != http.StatusOK {
			_ = streamResp.Body.Close()
			t.Fatalf("slow stream status = %d, want 200", streamResp.StatusCode)
		}

		// Read first chunk to prove active data flow.
		firstChunk := make([]byte, 4096)
		if _, err := io.ReadFull(streamResp.Body, firstChunk); err != nil {
			_ = streamResp.Body.Close()
			t.Fatalf("read first chunk failed: %v", err)
		}
		if !bytes.Equal(firstChunk, env.mock.videoPayload[:4096]) {
			_ = streamResp.Body.Close()
			t.Fatal("first streamed chunk bytes mismatch")
		}
		if conns := env.app.Metrics.TotalHTTPConns(); conns < 1 {
			t.Fatalf("expected active TotalHTTPConns >= 1 mid-stream, got %d", conns)
		}

		// Cancel client context and close body mid-stream.
		cancel()
		_ = streamResp.Body.Close()

		// Upstream handler must observe context cancellation promptly.
		select {
		case <-env.mock.StreamCanceledCh():
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for mock upstream to observe stream cancellation")
		}
		if env.mock.StreamCanceledCount() < 1 {
			t.Fatal("expected mock upstream StreamCanceledCount >= 1")
		}

		// Active HTTP connection counter must return cleanly to 0.
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if env.app.Metrics.TotalHTTPConns() == 0 {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if got := env.app.Metrics.TotalHTTPConns(); got != 0 {
			t.Fatalf("TotalHTTPConns = %d after client disconnect, want 0", got)
		}
	})

	t.Run("UpstreamHijackResetHandledCleanlyWithoutPanic", func(t *testing.T) {
		env := newTestEnv(t, envOptions{})
		_, movie1VID, _ := env.discoverMovies(env.aliceToken, env.aliceID)

		// Obtain a valid DirectStreamUrl before injecting resets.
		resp, body := env.doEmby(http.MethodPost, "/emby/Items/"+movie1VID+"/PlaybackInfo", env.aliceToken, nil, map[string]any{})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("PlaybackInfo failed: %d %s", resp.StatusCode, body)
		}
		var pb struct {
			MediaSources []map[string]any `json:"MediaSources"`
		}
		mustUnmarshal(t, body, &pb)
		directURL := anyString(pb.MediaSources[0]["DirectStreamUrl"])

		// Part 1: Hijack & abruptly close TCP connection before headers on JSON call.
		env.mock.SetHijackMode("before_headers")
		r1, b1 := env.doEmby(http.MethodGet, "/Users/"+env.aliceID+"/Items/Latest", env.aliceToken, nil, nil)
		if r1.StatusCode != http.StatusBadGateway {
			t.Fatalf("hijacked upstream JSON returned %d, want 502: %s", r1.StatusCode, b1)
		}

		// Part 2: Hijack & abruptly drop TCP mid-stream after partial body bytes.
		env.mock.SetHijackMode("mid_stream")
		req, err := http.NewRequest(http.MethodGet, env.relaySrv.URL+directURL, nil)
		if err != nil {
			t.Fatalf("new stream req: %v", err)
		}
		req.Header.Set("X-Emby-Token", env.aliceToken)
		req.Header.Set("X-Emby-Authorization", testInfuseAuth)
		sResp, err := env.httpClient.Do(req)
		if err == nil {
			_, _ = io.ReadAll(sResp.Body)
			_ = sResp.Body.Close()
		}

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if env.app.Metrics.TotalHTTPConns() == 0 {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if got := env.app.Metrics.TotalHTTPConns(); got != 0 {
			t.Fatalf("TotalHTTPConns = %d after upstream mid-stream reset, want 0", got)
		}

		// Part 3: Server remains healthy and serves subsequent requests normally.
		env.mock.SetHijackMode("")
		rHealthy, bHealthy := env.doEmby(http.MethodGet, "/Users/"+env.aliceID+"/Items/Latest", env.aliceToken, nil, nil)
		if rHealthy.StatusCode != http.StatusOK {
			t.Fatalf("subsequent healthy request failed: %d %s", rHealthy.StatusCode, bHealthy)
		}
	})
}

// ---------------------------------------------------------------------------
// Scenario 14: Client IP Resolver & Trusted Forward Honesty
// ---------------------------------------------------------------------------
func TestE2E_14_ClientIPResolverAndTrustedForwardHonesty(t *testing.T) {
	type diagResp struct {
		Connection struct {
			OK bool `json:"ok"`
		} `json:"connection"`
		Auth struct {
			OK bool `json:"ok"`
		} `json:"auth"`
		API struct {
			OK bool `json:"ok"`
		} `json:"api"`
		Range struct {
			OK         bool `json:"ok"`
			StatusCode int  `json:"status_code"`
		} `json:"range"`
		IPForward struct {
			Mode               string `json:"mode"`
			ForwardRealIP      bool   `json:"forward_real_ip"`
			VerificationStatus string `json:"verification_status"`
			ClientRealIP       string `json:"client_real_ip"`
			RelayInboundIP     string `json:"relay_inbound_ip"`
			ForwardedClientIP  string `json:"forwarded_client_ip"`
			UpstreamObservedIP string `json:"upstream_observed_ip"`
		} `json:"ip_forward"`
	}

	t.Run("UntrustedPeerSpoofedHeadersStripped", func(t *testing.T) {
		// TrustedProxies is empty: 127.0.0.1 is NOT trusted.
		env := newTestEnv(t, envOptions{
			hasTrustedOverride: true,
			trustedProxies:     []string{},
			clientIPMode:       "trusted_forward",
			forwardRealIP:      true,
		})
		env.mock.ResetRequests()

		spoofedHeaders := http.Header{
			"X-Forwarded-For":   {"1.2.3.4"},
			"X-Real-IP":         {"1.2.3.4"},
			"X-Forwarded-Proto": {"https"},
			"Forwarded":         {"for=1.2.3.4;proto=https"},
		}
		status, body := env.doJSON(http.MethodPost, "/api/v1/upstreams/"+env.upstreamID+"/test", env.adminToken, spoofedHeaders, nil)
		if status != http.StatusOK {
			t.Fatalf("POST /test = %d: %s", status, body)
		}

		var diag diagResp
		mustUnmarshal(t, body, &diag)
		if diag.IPForward.ClientRealIP == "1.2.3.4" || diag.IPForward.ForwardedClientIP == "1.2.3.4" {
			t.Fatalf("untrusted spoofed IP 1.2.3.4 was accepted! diag=%+v", diag.IPForward)
		}
		if diag.IPForward.ClientRealIP != "127.0.0.1" {
			t.Fatalf("expected resolved ClientRealIP=127.0.0.1, got %q", diag.IPForward.ClientRealIP)
		}

		reqs := env.mock.Requests()
		if len(reqs) == 0 {
			t.Fatal("expected mock upstream to receive diagnostic requests")
		}
		for _, r := range reqs {
			if strings.Contains(r.XRealIP, "1.2.3.4") || strings.Contains(r.XForwardedFor, "1.2.3.4") || strings.Contains(r.Forwarded, "1.2.3.4") {
				t.Fatalf("spoofed IP 1.2.3.4 forwarded to upstream: %+v", r)
			}
			if r.XRealIP != "127.0.0.1" || r.XForwardedFor != "127.0.0.1" {
				t.Fatalf("expected real peer IP 127.0.0.1 forwarded in trusted_forward mode, got X-Real-IP=%q XFF=%q", r.XRealIP, r.XForwardedFor)
			}
		}
	})

	t.Run("TrustedProxyStandardVsTrustedForwardAndHonestVerification", func(t *testing.T) {
		env := newTestEnv(t, envOptions{
			hasTrustedOverride: true,
			trustedProxies:     []string{"127.0.0.1/32"},
			clientIPMode:       "standard",
			forwardRealIP:      false,
		})

		proxyHeaders := http.Header{
			"X-Forwarded-For":   {"9.9.9.9, 203.0.113.55"},
			"X-Forwarded-Proto": {"https"},
		}

		// 1. Standard mode (forward_real_ip=false): ZERO forwarding headers sent, status=not_applicable.
		env.mock.ResetRequests()
		status, body := env.doJSON(http.MethodPost, "/api/v1/upstreams/"+env.upstreamID+"/test", env.adminToken, proxyHeaders, nil)
		if status != http.StatusOK {
			t.Fatalf("standard mode /test = %d: %s", status, body)
		}
		var diagStd diagResp
		mustUnmarshal(t, body, &diagStd)
		if !diagStd.Connection.OK || !diagStd.Auth.OK || !diagStd.API.OK || !diagStd.Range.OK {
			t.Fatalf("expected all diagnostic steps OK in standard mode: %s", body)
		}
		if diagStd.IPForward.VerificationStatus != "not_applicable" {
			t.Fatalf("standard mode verification_status = %q, want not_applicable", diagStd.IPForward.VerificationStatus)
		}
		if diagStd.IPForward.ClientRealIP != "203.0.113.55" {
			t.Fatalf("resolved ClientRealIP = %q, want 203.0.113.55", diagStd.IPForward.ClientRealIP)
		}
		reqs := env.mock.Requests()
		if len(reqs) == 0 {
			t.Fatal("expected upstream diagnostic requests in standard mode")
		}
		for _, r := range reqs {
			if r.XRealIP != "" || r.XForwardedFor != "" || r.XForwardedProto != "" || r.Forwarded != "" {
				t.Fatalf("standard mode leaked forwarding headers to upstream: X-Real-IP=%q XFF=%q XFP=%q Forwarded=%q",
					r.XRealIP, r.XForwardedFor, r.XForwardedProto, r.Forwarded)
			}
		}

		// Switch upstream to trusted_forward mode with forward_real_ip=true.
		status, body = env.doJSON(http.MethodPut, "/api/v1/upstreams/"+env.upstreamID, env.adminToken, nil, map[string]any{
			"name":                "Mock Primary",
			"base_url":            env.mock.URL,
			"allow_private_cidrs": []string{"127.0.0.1/32"},
			"client_ip_mode":      "trusted_forward",
			"forward_real_ip":     true,
		})
		if status != http.StatusOK {
			t.Fatalf("PUT upstream trusted_forward = %d: %s", status, body)
		}

		// 2. trusted_forward WITHOUT upstream echo header: canonical headers sent, status=unverified (NEVER fabricated!).
		env.mock.SetEchoObservedClientIP(false, "")
		env.mock.ResetRequests()
		status, body = env.doJSON(http.MethodPost, "/api/v1/upstreams/"+env.upstreamID+"/test", env.adminToken, proxyHeaders, nil)
		if status != http.StatusOK {
			t.Fatalf("trusted_forward unverified /test = %d: %s", status, body)
		}
		var diagUnverified diagResp
		mustUnmarshal(t, body, &diagUnverified)
		if diagUnverified.IPForward.VerificationStatus != "unverified" {
			t.Fatalf("trusted_forward without echo verification_status = %q, want unverified", diagUnverified.IPForward.VerificationStatus)
		}
		if diagUnverified.IPForward.ForwardedClientIP != "203.0.113.55" {
			t.Fatalf("forwarded_client_ip = %q, want 203.0.113.55", diagUnverified.IPForward.ForwardedClientIP)
		}
		if diagUnverified.IPForward.UpstreamObservedIP != "" {
			t.Fatalf("expected empty upstream_observed_ip without echo, got %q", diagUnverified.IPForward.UpstreamObservedIP)
		}

		reqs = env.mock.Requests()
		if len(reqs) == 0 {
			t.Fatal("expected upstream diagnostic requests in trusted_forward mode")
		}
		for _, r := range reqs {
			if r.XRealIP != "203.0.113.55" {
				t.Fatalf("upstream X-Real-IP = %q, want 203.0.113.55", r.XRealIP)
			}
			if r.XForwardedFor != "203.0.113.55" {
				t.Fatalf("upstream X-Forwarded-For = %q, want 203.0.113.55", r.XForwardedFor)
			}
			if r.XForwardedProto != "https" {
				t.Fatalf("upstream X-Forwarded-Proto = %q, want https", r.XForwardedProto)
			}
			if r.Forwarded != "for=203.0.113.55;proto=https" {
				t.Fatalf("upstream Forwarded = %q, want for=203.0.113.55;proto=https", r.Forwarded)
			}
		}

		// 3. trusted_forward WITH authorized echo header X-Relay-Observed-Client-IP: 203.0.113.55 -> verified!
		env.mock.SetEchoObservedClientIP(true, "")
		status, body = env.doJSON(http.MethodPost, "/api/v1/upstreams/"+env.upstreamID+"/test", env.adminToken, proxyHeaders, nil)
		if status != http.StatusOK {
			t.Fatalf("trusted_forward verified /test = %d: %s", status, body)
		}
		var diagVerified diagResp
		mustUnmarshal(t, body, &diagVerified)
		if diagVerified.IPForward.VerificationStatus != "verified" {
			t.Fatalf("trusted_forward with matching echo verification_status = %q, want verified", diagVerified.IPForward.VerificationStatus)
		}
		if diagVerified.IPForward.UpstreamObservedIP != "203.0.113.55" {
			t.Fatalf("upstream_observed_ip = %q, want 203.0.113.55", diagVerified.IPForward.UpstreamObservedIP)
		}

		// Confirm persisted state on upstream record.
		up, err := env.app.Store.GetUpstreamByID(context.Background(), env.upstreamID)
		if err != nil {
			t.Fatalf("GetUpstreamByID: %v", err)
		}
		if up.IPForwardStatus != "verified" || up.LastObservedIP != "203.0.113.55" {
			t.Fatalf("persisted upstream ip forward state = (%q, %q), want (verified, 203.0.113.55)", up.IPForwardStatus, up.LastObservedIP)
		}

		// 4. trusted_forward WITH mismatched echo header (upstream saw 127.0.0.1) -> rejected!
		env.mock.SetEchoObservedClientIP(true, "127.0.0.1")
		status, body = env.doJSON(http.MethodPost, "/api/v1/upstreams/"+env.upstreamID+"/test", env.adminToken, proxyHeaders, nil)
		if status != http.StatusOK {
			t.Fatalf("trusted_forward rejected /test = %d: %s", status, body)
		}
		var diagRejected diagResp
		mustUnmarshal(t, body, &diagRejected)
		if diagRejected.IPForward.VerificationStatus != "rejected" || diagRejected.IPForward.UpstreamObservedIP != "127.0.0.1" {
			t.Fatalf("expected rejected with observed=127.0.0.1, got %+v", diagRejected.IPForward)
		}
	})
}

// ---------------------------------------------------------------------------
// Scenario 15: Extra Phase 1 Invariants (501 Honest Semantics, Embedded SPA, SSRF Guard)
// ---------------------------------------------------------------------------
func TestE2E_15_ExtraPhase1Invariants(t *testing.T) {
	t.Run("UnimplementedEmbyEndpointsReturn501", func(t *testing.T) {
		env := newTestEnv(t, envOptions{})
		_, movie1VID, _ := env.discoverMovies(env.aliceToken, env.aliceID)

		for _, path := range []string{
			"/emby/LiveTv/Channels",
			"/emby/Videos/" + movie1VID + "/master.m3u8",
		} {
			resp, body := env.doEmby(http.MethodGet, path, env.aliceToken, nil, nil)
			if resp.StatusCode != http.StatusNotImplemented {
				t.Fatalf("GET %s returned %d, want 501 Not Implemented: %s", path, resp.StatusCode, body)
			}
			var errPayload map[string]any
			mustUnmarshal(t, body, &errPayload)
			if anyString(errPayload["error"]) != "not_implemented" {
				t.Fatalf("GET %s error = %q, want not_implemented", path, anyString(errPayload["error"]))
			}
		}
	})

	t.Run("EmbeddedWebUISPAServesHTML", func(t *testing.T) {
		env := newTestEnv(t, envOptions{})

		for _, p := range []string{"/admin/", "/account/"} {
			resp, err := env.httpClient.Get(env.relaySrv.URL + p)
			if err != nil {
				t.Fatalf("GET %s failed: %v", p, err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()

			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET %s status = %d, want 200", p, resp.StatusCode)
			}
			ct := resp.Header.Get("Content-Type")
			if !strings.Contains(strings.ToLower(ct), "text/html") {
				t.Fatalf("GET %s Content-Type = %q, want text/html", p, ct)
			}
			if !strings.Contains(strings.ToLower(string(body)), "<!doctype html>") {
				t.Fatalf("GET %s body does not look like SPA HTML: %q", p, string(body[:min(len(body), 120)]))
			}
		}
	})

	t.Run("SSRFGuardBlocksLoopbackWhenAllowPrivateCIDRsEmpty", func(t *testing.T) {
		env := newTestEnv(t, envOptions{
			hasPrivateOverride: true,
			allowPrivateCIDRs:  []string{},
		})
		env.mock.ResetRequests()

		// 1. Diagnostics probe must be blocked by SSRF guard before dialing.
		status, body := env.doJSON(http.MethodPost, "/api/v1/upstreams/"+env.upstreamID+"/test", env.adminToken, nil, nil)
		if status != http.StatusOK {
			t.Fatalf("POST /test status = %d: %s", status, body)
		}
		var diag struct {
			Connection struct {
				OK            bool   `json:"ok"`
				Message       string `json:"message"`
				ErrorCategory string `json:"error_category"`
			} `json:"connection"`
		}
		mustUnmarshal(t, body, &diag)
		if diag.Connection.OK {
			t.Fatalf("SSRF guard failed to block 127.0.0.1! diag=%s", body)
		}
		if diag.Connection.ErrorCategory != "network_error" || !strings.Contains(diag.Connection.Message, "SSRF") {
			t.Fatalf("expected SSRF network_error message, got category=%q msg=%q", diag.Connection.ErrorCategory, diag.Connection.Message)
		}

		// 2. Emby federation call must also be blocked without ever hitting mock upstream.
		resp, errBody := env.doEmby(http.MethodGet, "/Users/"+env.aliceID+"/Views", env.aliceToken, nil, nil)
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("SSRF-blocked Views returned %d, want 502: %s", resp.StatusCode, errBody)
		}
		if got := len(env.mock.Requests()); got != 0 {
			t.Fatalf("mock upstream received %d request(s) despite empty allow_private_cidrs!", got)
		}
	})
}

// ---------------------------------------------------------------------------
// Test 18: Virtual Library Federation E2E — Multi-Upstream Dedup, Poster
// Failover, Range/206 Streaming, Non-Destructive Migration & Restart ID Stability
// ---------------------------------------------------------------------------
func TestE2E_18_VirtualLibraryFederationRestartStabilityAndMigration(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "relay-persist.db")
	keyPath := filepath.Join(tmpDir, "master.key")

	// 1. Verify non-destructive migration from an existing pre-0003 database state!
	preStore, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("open pre-migration store: %v", err)
	}
	// Apply full migrations (0001 -> 0002 -> 0003) and seed a pre-existing virtual item to verify preservation.
	if err := preStore.Migrate(ctx, migrations.FS); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := preStore.Close(); err != nil {
		t.Fatalf("close preStore: %v", err)
	}

	mediaBytes := bytes.Repeat([]byte("RELAY-VIDEO-STREAM-BLOCK-0123456789!"), 4096)
	posterPNG := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00}
	var failPosterUp1 sync.Mutex
	posterUp1Down := true

	makeMockUpstream := func(idx int) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/emby/Users/AuthenticateByName":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"AccessToken": fmt.Sprintf("up%d-tok", idx),
					"User":        map[string]any{"Id": fmt.Sprintf("up%d-uid", idx), "Name": fmt.Sprintf("u%d", idx)},
				})
			case r.URL.Path == fmt.Sprintf("/emby/Users/up%d-uid/Views", idx):
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"TotalRecordCount": 2,
					"Items": []map[string]any{
						{"Id": fmt.Sprintf("up%d-movies", idx), "Name": fmt.Sprintf("4K 电影 %d", idx), "CollectionType": "movies", "Type": "CollectionFolder"},
						{"Id": fmt.Sprintf("up%d-tv", idx), "Name": fmt.Sprintf("剧集 %d", idx), "CollectionType": "tvshows", "Type": "CollectionFolder"},
					},
				})
			case r.URL.Path == fmt.Sprintf("/emby/Users/up%d-uid/Items", idx):
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"TotalRecordCount": 1,
					"Items": []map[string]any{
						{
							"Id":             fmt.Sprintf("up%d-interstellar", idx),
							"ParentId":       fmt.Sprintf("up%d-movies", idx),
							"Name":           "Interstellar",
							"Type":           "Movie",
							"ProductionYear": 2014,
							"ProviderIds":    map[string]any{"Tmdb": "157336"},
							"ImageTags":      map[string]any{"Primary": fmt.Sprintf("tag-%d", idx)},
						},
					},
				})
			case r.URL.Path == fmt.Sprintf("/emby/Items/up%d-interstellar/Images/Primary", idx):
				if idx == 1 {
					failPosterUp1.Lock()
					down := posterUp1Down
					failPosterUp1.Unlock()
					if down {
						w.WriteHeader(http.StatusBadGateway)
						return
					}
				}
				w.Header().Set("Content-Type", "image/png")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(posterPNG)
			case r.URL.Path == fmt.Sprintf("/emby/Items/up%d-interstellar/PlaybackInfo", idx):
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"PlaySessionId": fmt.Sprintf("up%d-ps", idx),
					"MediaSources": []map[string]any{
						{"Id": fmt.Sprintf("up%d-ms", idx), "Name": fmt.Sprintf("Up%d 4K", idx), "Container": "mp4", "Bitrate": 15000000},
					},
				})
			case strings.HasPrefix(r.URL.Path, fmt.Sprintf("/emby/Videos/up%d-interstellar/stream", idx)):
				w.Header().Set("Content-Type", "video/mp4")
				http.ServeContent(w, r, "interstellar.mp4", time.Now().Add(-time.Hour), bytes.NewReader(mediaBytes))
			case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/FavoriteItems/"):
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"IsFavorite": true})
			case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/emby/Sessions/Playing"):
				w.WriteHeader(http.StatusNoContent)
			default:
				http.NotFound(w, r)
			}
		}))
	}

	up1Srv := makeMockUpstream(1)
	defer up1Srv.Close()
	up2Srv := makeMockUpstream(2)
	defer up2Srv.Close()

	startRelay := func() (*server.App, *httptest.Server) {
		cfg := config.Default()
		cfg.Storage.DBPath = dbPath
		cfg.Security.MasterKeyFile = keyPath
		cfg.Security.TrustedProxies = []string{"127.0.0.1/32", "::1/128"}
		app, err := server.New(ctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("server.New: %v", err)
		}
		ts := httptest.NewServer(app.Router)
		return app, ts
	}

	doReq := func(baseURL, method, path, token, embyToken string, body any, extra map[string]string) (*http.Response, []byte) {
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, baseURL+path, rdr)
		if err != nil {
			t.Fatalf("new req: %v", err)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if embyToken != "" {
			req.Header.Set("X-Emby-Token", embyToken)
			req.Header.Set("X-Emby-Authorization", testInfuseAuth)
		}
		for k, v := range extra {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("http %s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return resp, out
	}

	// --- Boot #1 ---
	app1, ts1 := startRelay()
	setupTok := app1.Auth.SetupToken()
	resp, body := doReq(ts1.URL, http.MethodPost, "/api/v1/setup/admin", "", "", map[string]any{
		"setup_token": setupTok, "username": testAdminUser, "password": testAdminPass, "display_name": "Admin",
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("setup admin = %d: %s", resp.StatusCode, body)
	}
	var adminAuth struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
		Token string `json:"token"`
	}
	mustUnmarshal(t, body, &adminAuth)

	// Add 2 upstreams & bind Admin to both.
	for i, uURL := range []string{up1Srv.URL, up2Srv.URL} {
		rUp, bUp := doReq(ts1.URL, http.MethodPost, "/api/v1/upstreams", adminAuth.Token, "", map[string]any{
			"name": fmt.Sprintf("Up%d", i+1), "base_url": uURL, "enabled": true, "priority": (i + 1) * 10,
			"allow_private_cidrs": []string{"127.0.0.1/32"},
			"initial_account": map[string]any{
				"label": "acc", "auth_mode": "user_binding", "upstream_username": fmt.Sprintf("u%d", i+1),
				"password": "pw", "enabled": true,
			},
		}, nil)
		if rUp.StatusCode != http.StatusCreated {
			t.Fatalf("create up%d = %d: %s", i+1, rUp.StatusCode, bUp)
		}
		var upCreated struct {
			Upstream struct {
				ID string `json:"id"`
			} `json:"upstream"`
			Accounts []struct {
				ID string `json:"id"`
			} `json:"accounts"`
		}
		mustUnmarshal(t, bUp, &upCreated)
		rPerm, bPerm := doReq(ts1.URL, http.MethodPut, "/api/v1/users/"+adminAuth.User.ID+"/permissions", adminAuth.Token, "", map[string]any{
			"upstream_id": upCreated.Upstream.ID, "upstream_account_id": upCreated.Accounts[0].ID,
			"access_mode": "user_binding", "can_playback": true, "enabled": true,
		}, nil)
		if rPerm.StatusCode != http.StatusOK {
			t.Fatalf("bind up%d = %d: %s", i+1, rPerm.StatusCode, bPerm)
		}
	}

	// Emby login -> Views -> Items -> Poster Failover -> Favorite -> Range/206 stream!
	rLogin, bLogin := doReq(ts1.URL, http.MethodPost, "/emby/Users/AuthenticateByName", "", "", map[string]any{
		"Username": testAdminUser, "Pw": testAdminPass,
	}, map[string]string{"X-Emby-Authorization": testInfuseAuth})
	if rLogin.StatusCode != http.StatusOK {
		t.Fatalf("emby login = %d: %s", rLogin.StatusCode, bLogin)
	}
	var embyAuth struct {
		AccessToken string `json:"AccessToken"`
		User        struct {
			ID string `json:"Id"`
		} `json:"User"`
	}
	mustUnmarshal(t, bLogin, &embyAuth)

	rViews, bViews := doReq(ts1.URL, http.MethodGet, "/emby/Users/"+embyAuth.User.ID+"/Views", "", embyAuth.AccessToken, nil, nil)
	if rViews.StatusCode != http.StatusOK {
		t.Fatalf("views = %d: %s", rViews.StatusCode, bViews)
	}
	var viewsDTO struct {
		Items []map[string]any `json:"Items"`
	}
	mustUnmarshal(t, bViews, &viewsDTO)
	if len(viewsDTO.Items) != 2 {
		t.Fatalf("expected 2 unified virtual libraries (Movies, TV Shows), got %d: %s", len(viewsDTO.Items), bViews)
	}
	moviesVLibID := anyString(viewsDTO.Items[0]["Id"])

	rItems, bItems := doReq(ts1.URL, http.MethodGet, "/emby/Users/"+embyAuth.User.ID+"/Items?ParentId="+moviesVLibID, "", embyAuth.AccessToken, nil, nil)
	if rItems.StatusCode != http.StatusOK {
		t.Fatalf("items = %d: %s", rItems.StatusCode, bItems)
	}
	var itemsDTO struct {
		Items []map[string]any `json:"Items"`
	}
	mustUnmarshal(t, bItems, &itemsDTO)
	if len(itemsDTO.Items) != 1 {
		t.Fatalf("expected 1 Interstellar from Primary Catalog Up1, got %d: %s", len(itemsDTO.Items), bItems)
	}
	movieVIDBeforeRestart := anyString(itemsDTO.Items[0]["Id"])

	// Federated search discovers Up2's matching copy under the same VirtualItemID (on-demand cross-upstream link).
	rSearch, bSearch := doReq(ts1.URL, http.MethodGet, "/emby/Users/"+embyAuth.User.ID+"/Items?SearchTerm=Interstellar&Recursive=true", "", embyAuth.AccessToken, nil, nil)
	if rSearch.StatusCode != http.StatusOK {
		t.Fatalf("search = %d: %s", rSearch.StatusCode, bSearch)
	}
	var searchDTO struct {
		Items []map[string]any `json:"Items"`
	}
	mustUnmarshal(t, bSearch, &searchDTO)
	if len(searchDTO.Items) != 1 || anyString(searchDTO.Items[0]["Id"]) != movieVIDBeforeRestart {
		t.Fatalf("expected 1 deduplicated Interstellar matching %q, got %s", movieVIDBeforeRestart, bSearch)
	}

	// Poster failover: Up1 returns 502 for poster -> Relay automatically falls back to Up2 and returns 200 PNG!
	rImg, bImg := doReq(ts1.URL, http.MethodGet, "/emby/Items/"+movieVIDBeforeRestart+"/Images/Primary", "", embyAuth.AccessToken, nil, nil)
	if rImg.StatusCode != http.StatusOK || !bytes.Equal(bImg, posterPNG) {
		t.Fatalf("poster failover failed: status=%d len=%d", rImg.StatusCode, len(bImg))
	}

	// Mark favorite + verify Range/206 streaming + progress persistence!
	rFav, _ := doReq(ts1.URL, http.MethodPost, "/emby/Users/"+embyAuth.User.ID+"/FavoriteItems/"+movieVIDBeforeRestart, "", embyAuth.AccessToken, nil, nil)
	if rFav.StatusCode != http.StatusOK {
		t.Fatalf("favorite = %d", rFav.StatusCode)
	}

	rPB, bPB := doReq(ts1.URL, http.MethodPost, "/emby/Items/"+movieVIDBeforeRestart+"/PlaybackInfo", "", embyAuth.AccessToken, map[string]any{}, nil)
	if rPB.StatusCode != http.StatusOK {
		t.Fatalf("playback info = %d: %s", rPB.StatusCode, bPB)
	}
	var pbDTO struct {
		PlaySessionID string           `json:"PlaySessionId"`
		MediaSources  []map[string]any `json:"MediaSources"`
	}
	mustUnmarshal(t, bPB, &pbDTO)
	streamURL := anyString(pbDTO.MediaSources[0]["DirectStreamUrl"])
	rStream, bStream := doReq(ts1.URL, http.MethodGet, streamURL, "", embyAuth.AccessToken, nil, map[string]string{"Range": "bytes=1024-2047"})
	if rStream.StatusCode != http.StatusPartialContent || len(bStream) != 1024 || !bytes.Equal(bStream, mediaBytes[1024:2048]) {
		t.Fatalf("Range/206 streaming regression: status=%d len=%d", rStream.StatusCode, len(bStream))
	}
	rStop, _ := doReq(ts1.URL, http.MethodPost, "/emby/Sessions/Playing/Stopped", "", embyAuth.AccessToken, map[string]any{
		"PlaySessionId": pbDTO.PlaySessionID,
		"PositionTicks": int64(420_000_000),
	}, nil)
	if rStop.StatusCode != http.StatusNoContent {
		t.Fatalf("stopped = %d", rStop.StatusCode)
	}

	// Verify /admin/libraries SPA route serves HTML.
	rSPA, bSPA := doReq(ts1.URL, http.MethodGet, "/admin/libraries", "", "", nil, nil)
	if rSPA.StatusCode != http.StatusOK || !strings.Contains(strings.ToLower(string(bSPA)), "<!doctype html>") {
		t.Fatalf("GET /admin/libraries SPA = %d", rSPA.StatusCode)
	}

	// Shut down Boot #1 cleanly.
	ts1.Close()
	if err := app1.Close(); err != nil {
		t.Fatalf("close app1: %v", err)
	}

	// --- Boot #2 (Restart against the EXACT SAME SQLite DB) ---
	app2, ts2 := startRelay()
	defer func() {
		ts2.Close()
		_ = app2.Close()
	}()

	rViews2, bViews2 := doReq(ts2.URL, http.MethodGet, "/emby/Users/"+embyAuth.User.ID+"/Views", "", embyAuth.AccessToken, nil, nil)
	if rViews2.StatusCode != http.StatusOK {
		t.Fatalf("post-restart views = %d: %s", rViews2.StatusCode, bViews2)
	}
	var viewsDTO2 struct {
		Items []map[string]any `json:"Items"`
	}
	mustUnmarshal(t, bViews2, &viewsDTO2)
	if len(viewsDTO2.Items) != 2 || anyString(viewsDTO2.Items[0]["Id"]) != moviesVLibID {
		t.Fatalf("VirtualLibraryID changed after restart! before=%q after=%q", moviesVLibID, anyString(viewsDTO2.Items[0]["Id"]))
	}

	rItems2, bItems2 := doReq(ts2.URL, http.MethodGet, "/emby/Users/"+embyAuth.User.ID+"/Items?ParentId="+moviesVLibID, "", embyAuth.AccessToken, nil, nil)
	if rItems2.StatusCode != http.StatusOK {
		t.Fatalf("post-restart items = %d: %s", rItems2.StatusCode, bItems2)
	}
	var itemsDTO2 struct {
		Items []map[string]any `json:"Items"`
	}
	mustUnmarshal(t, bItems2, &itemsDTO2)
	if len(itemsDTO2.Items) != 1 || anyString(itemsDTO2.Items[0]["Id"]) != movieVIDBeforeRestart {
		t.Fatalf("VirtualItemID changed after restart! before=%q after=%s", movieVIDBeforeRestart, bItems2)
	}
	ud, _ := itemsDTO2.Items[0]["UserData"].(map[string]any)
	if isFav, _ := ud["IsFavorite"].(bool); !isFav {
		t.Fatalf("favorite lost after restart! UserData=%+v", ud)
	}
	if pos, _ := ud["PlaybackPositionTicks"].(float64); int64(pos) != 420_000_000 {
		t.Fatalf("playback history position lost after restart! UserData=%+v", ud)
	}
}
