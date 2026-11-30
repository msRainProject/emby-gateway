package api_test

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	"relay/internal/oidc"
	"relay/internal/quota"
	"relay/internal/session"
	"relay/internal/storage"
	"relay/internal/transport"
	"relay/internal/upstream"
	"relay/migrations"
)

func TestAPI_OIDCSettingsEncryptionBindLoginBackchannelAndPasswordRotation(t *testing.T) {
	// Spin up an in-process mock Identity Provider matching auth.ggto.de protocol semantics.
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	type codeEntry struct {
		redirectURI string
		challenge   string
		nonce       string
	}
	issuedCodes := map[string]codeEntry{}
	const (
		clientID     = "relay-client-id"
		clientSecret = "relay-super-secret-2026"
		oidcSub      = "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		oidcSID      = "oidc-sess-xyz"
	)

	var idpServer *httptest.Server
	signJWT := func(typ string, claims map[string]any) string {
		hdr, _ := json.Marshal(map[string]any{"alg": "RS256", "typ": typ, "kid": "k1"})
		pay, _ := json.Marshal(claims)
		in := base64.RawURLEncoding.EncodeToString(hdr) + "." + base64.RawURLEncoding.EncodeToString(pay)
		sum := sha256.Sum256([]byte(in))
		sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, sum[:])
		if err != nil {
			t.Fatalf("sign jwt: %v", err)
		}
		return in + "." + base64.RawURLEncoding.EncodeToString(sig)
	}

	idpMux := http.NewServeMux()
	idpMux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                         idpServer.URL,
			"authorization_endpoint":                         idpServer.URL + "/auth",
			"token_endpoint":                                 idpServer.URL + "/token",
			"userinfo_endpoint":                              idpServer.URL + "/me",
			"jwks_uri":                                       idpServer.URL + "/jwks",
			"code_challenge_methods_supported":               []string{"S256"},
			"token_endpoint_auth_methods_supported":          []string{"client_secret_basic", "client_secret_post", "none"},
			"authorization_response_iss_parameter_supported": true,
			"backchannel_logout_supported":                   true,
			"backchannel_logout_session_supported":           true,
		})
	})
	idpMux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]any{{
				"kty": "RSA",
				"use": "sig",
				"alg": "RS256",
				"kid": "k1",
				"n":   base64.RawURLEncoding.EncodeToString(priv.N.Bytes()),
				"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(priv.E)).Bytes()),
			}},
		})
	})
	idpMux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		c := r.PostForm.Get("code")
		entry, ok := issuedCodes[c]
		delete(issuedCodes, c)
		if !ok || !oidc.VerifyPKCEChallenge(r.PostForm.Get("code_verifier"), entry.challenge) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		now := time.Now().UTC().Unix()
		idTok := signJWT("JWT", map[string]any{
			"iss":                idpServer.URL,
			"sub":                oidcSub,
			"aud":                clientID,
			"iat":                now,
			"exp":                now + 300,
			"nonce":              entry.nonce,
			"sid":                oidcSID,
			"name":               "Kexi Admin",
			"preferred_username": "kexi",
			"email":              "kexi@ggto.de",
		})
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "mock-access-token",
			"id_token":     idTok,
		})
	})
	idpServer = httptest.NewServer(idpMux)
	defer idpServer.Close()

	// Build Relay API handler with Cipher + OIDC wired.
	dbPath := filepath.Join(t.TempDir(), "relay-api-oidc.db")
	store, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	defer func() { _ = store.Close() }()
	if err := store.Migrate(context.Background(), migrations.FS); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	cfg := config.Default()
	cfg.Server.PublicURL = "https://relay.ggto.de"
	authSvc, err := auth.NewService(store, cfg.Security)
	if err != nil {
		t.Fatalf("auth.NewService: %v", err)
	}
	cipher, err := account.NewCipher(bytes.Repeat([]byte{0x77}, 32))
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	oidcSvc := oidc.NewService(store, cipher, authSvc, oidc.RuntimeConfig{
		Enabled:      false,
		ProviderName: "Identity",
		Issuer:       "https://auth.ggto.de",
	})
	oidcSvc.SetHTTPClientForTesting(idpServer.Client())

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	upClient := upstream.NewClient(logger)
	defer upClient.Close()
	resolver, _ := clientip.NewResolver(cfg.Security.TrustedProxies)
	collector := metrics.NewCollector(store, 10*time.Second)
	quotaMgr := quota.NewManager(store, collector, 3*time.Minute)
	sessMgr := session.NewManager(store, quotaMgr)

	h := api.NewHandler(api.Deps{
		Config:         cfg,
		Store:          store,
		Cipher:         cipher,
		Auth:           authSvc,
		OIDC:           oidcSvc,
		Accounts:       account.NewService(store, cipher),
		Devices:        device.NewManager(store),
		Quota:          quotaMgr,
		Sessions:       sessMgr,
		UpstreamClient: upClient,
		IPResolver:     resolver,
		Metrics:        collector,
		Transport:      transport.NewManager(store, upClient, cfg.Transport, nil, logger),
		Logger:         logger,
	})
	r := chi.NewRouter()
	r.Use(resolver.Middleware)
	h.RegisterRoutes(r)

	// Setup initial admin user.
	adminUser, adminToken, err := authSvc.SetupInitialAdmin(context.Background(), authSvc.SetupToken(), "admin", "Admin", "AdminPass12345!")
	if err != nil {
		t.Fatalf("SetupInitialAdmin: %v", err)
	}

	doJSON := func(method, path, token string, body any, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, "https://relay.ggto.de"+path, &buf)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://relay.ggto.de")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
			if method != http.MethodGet {
				req.Header.Set("X-CSRF-Token", auth.CSRFToken(token))
			}
		}
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	// 1. OIDC options disabled initially.
	optRec := doJSON(http.MethodGet, "/api/v1/auth/oidc/options", "", nil)
	if optRec.Code != http.StatusOK || !strings.Contains(optRec.Body.String(), `"enabled":false`) {
		t.Fatalf("expected OIDC disabled initially, got %d %s", optRec.Code, optRec.Body.String())
	}

	// 2. Save OIDC settings via Admin API and verify secret is encrypted at rest & never leaked in GET /settings.
	putRec := doJSON(http.MethodPut, "/api/v1/settings", adminToken, map[string]any{
		"oidc_enabled":           true,
		"oidc_provider_name":     "Identity",
		"oidc_issuer":            idpServer.URL,
		"oidc_client_id":         clientID,
		"oidc_client_secret":     clientSecret,
		"oidc_token_auth_method": "client_secret_basic",
		"oidc_scopes":            "openid profile email",
	})
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT /settings failed: %d %s", putRec.Code, putRec.Body.String())
	}
	if strings.Contains(putRec.Body.String(), clientSecret) {
		t.Fatalf("client_secret leaked in PUT /settings response!")
	}
	if !strings.Contains(putRec.Body.String(), `"oidc_has_client_secret":true`) {
		t.Fatalf("expected oidc_has_client_secret=true, got %s", putRec.Body.String())
	}
	if !strings.Contains(putRec.Body.String(), `"oidc_effective_redirect_uri":"https://relay.ggto.de/api/v1/auth/oidc/callback"`) {
		t.Fatalf("expected derived redirect URI in settings response, got %s", putRec.Body.String())
	}
	rawStoredSecret, err := store.GetSetting(context.Background(), "oidc_client_secret_enc")
	if err != nil || strings.Contains(rawStoredSecret, clientSecret) || !strings.Contains(rawStoredSecret, "v1:") {
		t.Fatalf("expected AES-256-GCM ciphertext in system_settings, got %q (err=%v)", rawStoredSecret, err)
	}

	// 3. Live OIDC Discovery & JWKS diagnostic probe via Admin API.
	probeRec := doJSON(http.MethodPost, "/api/v1/settings/oidc/test", adminToken, map[string]any{})
	if probeRec.Code != http.StatusOK {
		t.Fatalf("POST /settings/oidc/test failed: %d %s", probeRec.Code, probeRec.Body.String())
	}
	var probeRep oidc.ProbeReport
	if err := json.Unmarshal(probeRec.Body.Bytes(), &probeRep); err != nil || !probeRep.OK || probeRep.JWKSKeyCount != 1 {
		t.Fatalf("expected healthy OIDC probe report, got %+v (%s)", probeRep, probeRec.Body.String())
	}

	// 4. End-to-end explicit account binding flow via HTTP API.
	bindVerifier, _ := oidc.NewRandomToken(32)
	startBindRec := doJSON(http.MethodPost, "/api/v1/account/oidc/bind/start", adminToken, map[string]any{
		"current_password": "AdminPass12345!",
		"client_challenge": oidc.PKCES256Challenge(bindVerifier),
	})
	if startBindRec.Code != http.StatusOK {
		t.Fatalf("bind/start failed: %d %s", startBindRec.Code, startBindRec.Body.String())
	}
	var startBindResp struct {
		AuthorizeURL string `json:"authorize_url"`
	}
	_ = json.Unmarshal(startBindRec.Body.Bytes(), &startBindResp)

	bindAuthReq := httptest.NewRequest(http.MethodGet, "https://relay.ggto.de"+startBindResp.AuthorizeURL, nil)
	bindAuthRec := httptest.NewRecorder()
	r.ServeHTTP(bindAuthRec, bindAuthReq)
	if bindAuthRec.Code != http.StatusFound {
		t.Fatalf("bind/authorize expected 302, got %d", bindAuthRec.Code)
	}
	bindCookies := bindAuthRec.Result().Cookies()
	if len(bindCookies) == 0 || bindCookies[0].Name != "__Host-relay_oidc_binding" || !bindCookies[0].Secure || !bindCookies[0].HttpOnly {
		t.Fatalf("expected __Host-relay_oidc_binding Secure HttpOnly cookie, got %+v", bindCookies)
	}
	idpAuthURL, _ := url.Parse(bindAuthRec.Header().Get("Location"))
	bCode, _ := oidc.NewRandomToken(16)
	issuedCodes[bCode] = codeEntry{
		redirectURI: idpAuthURL.Query().Get("redirect_uri"),
		challenge:   idpAuthURL.Query().Get("code_challenge"),
		nonce:       idpAuthURL.Query().Get("nonce"),
	}

	cbURL := "https://relay.ggto.de/api/v1/auth/oidc/callback?code=" + url.QueryEscape(bCode) +
		"&state=" + url.QueryEscape(idpAuthURL.Query().Get("state")) +
		"&iss=" + url.QueryEscape(idpServer.URL)
	cbReq := httptest.NewRequest(http.MethodGet, cbURL, nil)
	for _, c := range bindCookies {
		cbReq.AddCookie(c)
	}
	cbRec := httptest.NewRecorder()
	r.ServeHTTP(cbRec, cbReq)
	if cbRec.Code != http.StatusFound || !strings.HasPrefix(cbRec.Header().Get("Location"), "/account#oidc_bind_code=") {
		t.Fatalf("expected redirect to /account#oidc_bind_code=..., got %d %q", cbRec.Code, cbRec.Header().Get("Location"))
	}
	fragLoc, _ := url.Parse(cbRec.Header().Get("Location"))
	fragVals, _ := url.ParseQuery(fragLoc.Fragment)

	completeRec := doJSON(http.MethodPost, "/api/v1/account/oidc/bind/complete", adminToken, map[string]any{
		"code":            fragVals.Get("oidc_bind_code"),
		"client_verifier": bindVerifier,
	}, bindCookies...)
	if completeRec.Code != http.StatusOK {
		t.Fatalf("bind/complete failed: %d %s", completeRec.Code, completeRec.Body.String())
	}

	// 5. End-to-end OIDC login flow -> exchange -> /auth/me.
	loginVerifier, _ := oidc.NewRandomToken(32)
	loginStartReq := httptest.NewRequest(
		http.MethodGet,
		"https://relay.ggto.de/api/v1/auth/oidc/login?client_challenge="+url.QueryEscape(oidc.PKCES256Challenge(loginVerifier)),
		nil,
	)
	loginStartRec := httptest.NewRecorder()
	r.ServeHTTP(loginStartRec, loginStartReq)
	if loginStartRec.Code != http.StatusFound {
		t.Fatalf("oidc/login expected 302, got %d", loginStartRec.Code)
	}
	loginCookies := loginStartRec.Result().Cookies()
	loginAuthURL, _ := url.Parse(loginStartRec.Header().Get("Location"))
	lCode, _ := oidc.NewRandomToken(16)
	issuedCodes[lCode] = codeEntry{
		redirectURI: loginAuthURL.Query().Get("redirect_uri"),
		challenge:   loginAuthURL.Query().Get("code_challenge"),
		nonce:       loginAuthURL.Query().Get("nonce"),
	}

	loginCBReq := httptest.NewRequest(
		http.MethodGet,
		"https://relay.ggto.de/api/v1/auth/oidc/callback?code="+url.QueryEscape(lCode)+
			"&state="+url.QueryEscape(loginAuthURL.Query().Get("state"))+
			"&iss="+url.QueryEscape(idpServer.URL),
		nil,
	)
	for _, c := range loginCookies {
		loginCBReq.AddCookie(c)
	}
	loginCBRec := httptest.NewRecorder()
	r.ServeHTTP(loginCBRec, loginCBReq)
	if loginCBRec.Code != http.StatusFound || !strings.HasPrefix(loginCBRec.Header().Get("Location"), "/admin/oidc/callback#code=") {
		t.Fatalf("expected redirect to /admin/oidc/callback#code=..., got %d %q", loginCBRec.Code, loginCBRec.Header().Get("Location"))
	}
	loginFragLoc, _ := url.Parse(loginCBRec.Header().Get("Location"))
	loginFragVals, _ := url.ParseQuery(loginFragLoc.Fragment)

	exRec := doJSON(http.MethodPost, "/api/v1/auth/oidc/exchange", "", map[string]any{
		"code":            loginFragVals.Get("code"),
		"client_verifier": loginVerifier,
	}, loginCookies...)
	if exRec.Code != http.StatusOK {
		t.Fatalf("oidc/exchange failed: %d %s", exRec.Code, exRec.Body.String())
	}
	var exResp struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(exRec.Body.Bytes(), &exResp)
	if exResp.Token == "" {
		t.Fatalf("expected non-empty Relay web token from OIDC exchange")
	}

	if meRec := doJSON(http.MethodGet, "/api/v1/auth/me", exResp.Token, nil); meRec.Code != http.StatusOK {
		t.Fatalf("expected OIDC web token to authenticate /auth/me, got %d", meRec.Code)
	}

	// 6. Back-Channel Logout revokes ONLY the OIDC web token, leaving Emby and password tokens alive.
	embyTok, _, _ := authSvc.IssueToken(context.Background(), adminUser.ID, nil, "emby", "SenPlayer")
	now := time.Now().UTC().Unix()
	logoutToken := signJWT("logout+jwt", map[string]any{
		"iss": idpServer.URL,
		"aud": clientID,
		"iat": now,
		"exp": now + 120,
		"jti": "logout-1",
		"sid": oidcSID,
		"events": map[string]any{
			"http://schemas.openid.net/event/backchannel-logout": map[string]any{},
		},
	})
	bcForm := url.Values{"logout_token": {logoutToken}}.Encode()
	bcReq := httptest.NewRequest(http.MethodPost, "https://relay.ggto.de/api/v1/auth/oidc/backchannel-logout", strings.NewReader(bcForm))
	bcReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	bcRec := httptest.NewRecorder()
	r.ServeHTTP(bcRec, bcReq)
	if bcRec.Code != http.StatusOK {
		t.Fatalf("backchannel-logout failed: %d %s", bcRec.Code, bcRec.Body.String())
	}

	if meRec := doJSON(http.MethodGet, "/api/v1/auth/me", exResp.Token, nil); meRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected OIDC web token revoked after backchannel logout, got %d", meRec.Code)
	}
	if meRec := doJSON(http.MethodGet, "/api/v1/auth/me", adminToken, nil); meRec.Code != http.StatusOK {
		t.Fatalf("expected password-issued adminToken still valid after OIDC backchannel logout, got %d", meRec.Code)
	}
	if _, _, err := authSvc.ValidateToken(context.Background(), embyTok); err != nil {
		t.Fatalf("expected Emby token still valid after OIDC backchannel logout, got %v", err)
	}

	// 7. Admin Users API exposes oidc_identity and supports force unbind.
	usersRec := doJSON(http.MethodGet, "/api/v1/users", adminToken, nil)
	if usersRec.Code != http.StatusOK || !strings.Contains(usersRec.Body.String(), oidcSub) {
		t.Fatalf("expected GET /users to include linked oidc_identity, got %d %s", usersRec.Code, usersRec.Body.String())
	}
	unbindRec := doJSON(http.MethodDelete, "/api/v1/users/"+adminUser.ID+"/oidc", adminToken, nil)
	if unbindRec.Code != http.StatusOK {
		t.Fatalf("admin DELETE /users/{id}/oidc failed: %d %s", unbindRec.Code, unbindRec.Body.String())
	}

	// 8. Self-service password rotation keeps portal session alive with a fresh token and revokes old tokens.
	badPwRec := doJSON(http.MethodPost, "/api/v1/account/password", adminToken, map[string]any{
		"current_password": "WrongOldPassword!",
		"new_password":     "BrandNewAdminPass2026!",
	})
	if badPwRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrong current password, got %d", badPwRec.Code)
	}

	pwRec := doJSON(http.MethodPost, "/api/v1/account/password", adminToken, map[string]any{
		"current_password": "AdminPass12345!",
		"new_password":     "BrandNewAdminPass2026!",
	})
	if pwRec.Code != http.StatusOK {
		t.Fatalf("POST /account/password failed: %d %s", pwRec.Code, pwRec.Body.String())
	}
	var pwResp struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(pwRec.Body.Bytes(), &pwResp)
	if pwResp.Token == "" || pwResp.Token == adminToken {
		t.Fatalf("expected new replacement web token")
	}
	if meOld := doJSON(http.MethodGet, "/api/v1/auth/me", adminToken, nil); meOld.Code != http.StatusUnauthorized {
		t.Fatalf("expected old web token revoked after password rotation, got %d", meOld.Code)
	}
	if meNew := doJSON(http.MethodGet, "/api/v1/auth/me", pwResp.Token, nil); meNew.Code != http.StatusOK {
		t.Fatalf("expected replacement web token valid, got %d", meNew.Code)
	}
}
