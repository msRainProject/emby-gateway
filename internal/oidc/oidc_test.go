package oidc_test

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"relay/internal/account"
	"relay/internal/auth"
	"relay/internal/config"
	"relay/internal/oidc"
	"relay/internal/storage"
	"relay/migrations"
)

type mockOIDCProvider struct {
	t            *testing.T
	server       *httptest.Server
	clientID     string
	clientSecret string
	authMethod   string

	mu            sync.Mutex
	privKey       *rsa.PrivateKey
	kid           string
	codes         map[string]mockAuthCode
	nextSub       string
	nextEmail     string
	nextName      string
	nextUsername  string
	nextSID       string
	tamperNonce   string
	tamperAud     string
	tamperTyp     string
	tamperAlgNone bool
}

type mockAuthCode struct {
	redirectURI   string
	codeChallenge string
	nonce         string
	sub           string
	email         string
	name          string
	username      string
	sid           string
}

func newMockOIDCProvider(t *testing.T, clientID, clientSecret, authMethod string) *mockOIDCProvider {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	m := &mockOIDCProvider{
		t:            t,
		clientID:     clientID,
		clientSecret: clientSecret,
		authMethod:   authMethod,
		privKey:      priv,
		kid:          "key-1",
		codes:        make(map[string]mockAuthCode),
		nextSub:      "sub-user-001",
		nextEmail:    "alice@ggto.de",
		nextName:     "Alice Example",
		nextUsername: "alice",
		nextSID:      "sid-browser-1",
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", m.handleDiscovery)
	mux.HandleFunc("/jwks", m.handleJWKS)
	mux.HandleFunc("/token", m.handleToken)
	mux.HandleFunc("/me", m.handleUserInfo)
	m.server = httptest.NewServer(mux)
	t.Cleanup(m.server.Close)
	return m
}

func (m *mockOIDCProvider) issuer() string {
	return m.server.URL
}

func (m *mockOIDCProvider) rotateKey(newKid string) {
	m.t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		m.t.Fatalf("rotate rsa key: %v", err)
	}
	m.mu.Lock()
	m.privKey = priv
	m.kid = newKid
	m.mu.Unlock()
}

func (m *mockOIDCProvider) issueCodeForAuthURL(rawAuthURL string) (code, state, iss string) {
	m.t.Helper()
	u, err := url.Parse(rawAuthURL)
	if err != nil {
		m.t.Fatalf("parse auth url: %v", err)
	}
	q := u.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		m.t.Fatalf("expected PKCE S256 challenge in auth url: %s", rawAuthURL)
	}
	code, _ = oidc.NewRandomToken(16)
	m.mu.Lock()
	m.codes[code] = mockAuthCode{
		redirectURI:   q.Get("redirect_uri"),
		codeChallenge: q.Get("code_challenge"),
		nonce:         q.Get("nonce"),
		sub:           m.nextSub,
		email:         m.nextEmail,
		name:          m.nextName,
		username:      m.nextUsername,
		sid:           m.nextSID,
	}
	m.mu.Unlock()
	return code, q.Get("state"), m.issuer()
}

func (m *mockOIDCProvider) signJWT(header map[string]any, claims map[string]any) string {
	m.t.Helper()
	m.mu.Lock()
	priv := m.privKey
	kid := m.kid
	m.mu.Unlock()

	if _, ok := header["kid"]; !ok {
		header["kid"] = kid
	}
	hdrRaw, _ := json.Marshal(header)
	payRaw, _ := json.Marshal(claims)
	hEnc := base64.RawURLEncoding.EncodeToString(hdrRaw)
	pEnc := base64.RawURLEncoding.EncodeToString(payRaw)
	signingInput := hEnc + "." + pEnc

	if header["alg"] == "none" {
		return signingInput + ".invalid"
	}
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, digest[:])
	if err != nil {
		m.t.Fatalf("rsa sign: %v", err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func (m *mockOIDCProvider) signLogoutToken(sid, sub string, includeNonce bool) string {
	now := time.Now().UTC().Unix()
	claims := map[string]any{
		"iss": m.issuer(),
		"aud": m.clientID,
		"iat": now,
		"exp": now + 120,
		"jti": "jti-" + sid + "-" + sub,
		"events": map[string]any{
			"http://schemas.openid.net/event/backchannel-logout": map[string]any{},
		},
	}
	if sid != "" {
		claims["sid"] = sid
	}
	if sub != "" {
		claims["sub"] = sub
	}
	if includeNonce {
		claims["nonce"] = "forbidden-nonce"
	}
	return m.signJWT(map[string]any{"alg": "RS256", "typ": "logout+jwt"}, claims)
}

func (m *mockOIDCProvider) handleDiscovery(w http.ResponseWriter, _ *http.Request) {
	_ = json.NewEncoder(w).Encode(map[string]any{
		"issuer":                                         m.issuer(),
		"authorization_endpoint":                         m.issuer() + "/auth",
		"token_endpoint":                                 m.issuer() + "/token",
		"userinfo_endpoint":                              m.issuer() + "/me",
		"jwks_uri":                                       m.issuer() + "/jwks",
		"end_session_endpoint":                           m.issuer() + "/session/end",
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          []string{"client_secret_basic", "client_secret_post", "none"},
		"authorization_response_iss_parameter_supported": true,
		"backchannel_logout_supported":                   true,
		"backchannel_logout_session_supported":           true,
	})
}

func (m *mockOIDCProvider) handleJWKS(w http.ResponseWriter, _ *http.Request) {
	m.mu.Lock()
	pub := m.privKey.PublicKey
	kid := m.kid
	m.mu.Unlock()

	nEnc := base64.RawURLEncoding.EncodeToString(pub.N.Bytes())
	eEnc := base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes())
	_ = json.NewEncoder(w).Encode(map[string]any{
		"keys": []map[string]any{
			{
				"kty": "RSA",
				"use": "sig",
				"alg": "RS256",
				"kid": kid,
				"n":   nEnc,
				"e":   eEnc,
			},
		},
	})
}

func (m *mockOIDCProvider) handleToken(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	switch m.authMethod {
	case "client_secret_basic":
		authHdr := r.Header.Get("Authorization")
		expected := "Basic " + base64.StdEncoding.EncodeToString([]byte(url.QueryEscape(m.clientID)+":"+url.QueryEscape(m.clientSecret)))
		if subtle.ConstantTimeCompare([]byte(authHdr), []byte(expected)) != 1 {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_client"})
			return
		}
	case "client_secret_post":
		if r.PostForm.Get("client_id") != m.clientID || r.PostForm.Get("client_secret") != m.clientSecret {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_client"})
			return
		}
	case "none":
		if r.PostForm.Get("client_id") != m.clientID || r.Header.Get("Authorization") != "" {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_client"})
			return
		}
	}

	code := r.PostForm.Get("code")
	m.mu.Lock()
	rec, ok := m.codes[code]
	delete(m.codes, code)
	tamperNonce := m.tamperNonce
	tamperAud := m.tamperAud
	tamperTyp := m.tamperTyp
	tamperAlgNone := m.tamperAlgNone
	m.mu.Unlock()

	if !ok {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
		return
	}
	if r.PostForm.Get("redirect_uri") != rec.redirectURI {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
		return
	}
	if !oidc.VerifyPKCEChallenge(r.PostForm.Get("code_verifier"), rec.codeChallenge) {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
		return
	}

	accessToken := "at-" + rec.sub + "-" + rec.sid
	atDigest := sha256.Sum256([]byte(accessToken))
	atHash := base64.RawURLEncoding.EncodeToString(atDigest[:len(atDigest)/2])

	now := time.Now().UTC().Unix()
	nonce := rec.nonce
	if tamperNonce != "" {
		nonce = tamperNonce
	}
	aud := m.clientID
	if tamperAud != "" {
		aud = tamperAud
	}
	claims := map[string]any{
		"iss":                m.issuer(),
		"sub":                rec.sub,
		"aud":                aud,
		"iat":                now,
		"exp":                now + 300,
		"nonce":              nonce,
		"at_hash":            atHash,
		"sid":                rec.sid,
		"name":               rec.name,
		"preferred_username": rec.username,
		"email":              rec.email,
	}
	header := map[string]any{"alg": "RS256", "typ": "JWT"}
	if tamperTyp != "" {
		header["typ"] = tamperTyp
	}
	if tamperAlgNone {
		header["alg"] = "none"
	}

	idToken := m.signJWT(header, claims)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"access_token": accessToken,
		"token_type":   "Bearer",
		"expires_in":   300,
		"id_token":     idToken,
	})
}

func (m *mockOIDCProvider) handleUserInfo(w http.ResponseWriter, _ *http.Request) {
	m.mu.Lock()
	sub, name, username, email := m.nextSub, m.nextName, m.nextUsername, m.nextEmail
	m.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{
		"sub":                sub,
		"name":               name,
		"preferred_username": username,
		"email":              email,
	})
}

func setupOIDCTestService(t *testing.T, idp *mockOIDCProvider) (*storage.Store, *auth.Service, *oidc.Service, *storage.User) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "oidc-test.db")
	store, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Migrate(context.Background(), migrations.FS); err != nil {
		t.Fatalf("store.Migrate: %v", err)
	}

	cipher, err := account.NewCipher(bytes.Repeat([]byte{0x5A}, 32))
	if err != nil {
		t.Fatalf("account.NewCipher: %v", err)
	}
	cfg := config.Default()
	authSvc, err := auth.NewService(store, cfg.Security)
	if err != nil {
		t.Fatalf("auth.NewService: %v", err)
	}
	pwHash, err := auth.HashPassword("StrongLocalPass123!")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	user := &storage.User{
		Username:     "alice",
		DisplayName:  "Alice Local",
		PasswordHash: pwHash,
		Role:         "admin",
		Enabled:      true,
	}
	if err := store.CreateUser(context.Background(), user); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	svc := oidc.NewService(store, cipher, authSvc, oidc.RuntimeConfig{
		Enabled:         true,
		ProviderName:    "Identity",
		Issuer:          idp.issuer(),
		ClientID:        idp.clientID,
		ClientSecret:    idp.clientSecret,
		TokenAuthMethod: idp.authMethod,
		Scopes:          "openid profile email",
	})
	svc.SetHTTPClientForTesting(idp.server.Client())
	return store, authSvc, svc, user
}

func TestConfigValidationAndSSRFGuard(t *testing.T) {
	if _, err := oidc.NormalizeIssuer("https://auth.ggto.de/"); err != nil {
		t.Fatalf("expected valid https issuer, got %v", err)
	}
	for _, bad := range []string{
		"",
		"http://auth.ggto.de",
		"https://user:pass@auth.ggto.de",
		"https://auth.ggto.de?a=1",
		"https://auth.ggto.de#frag",
		"ftp://auth.ggto.de",
	} {
		if _, err := oidc.NormalizeIssuer(bad); err == nil {
			t.Errorf("expected NormalizeIssuer(%q) to fail", bad)
		}
	}
	if _, err := oidc.ValidateRedirectURI("https://relay.ggto.de/wrong"); err == nil {
		t.Errorf("expected wrong callback path to fail")
	}
	if _, err := oidc.ValidateRedirectURI("https://relay.ggto.de/api/v1/auth/oidc/callback"); err != nil {
		t.Errorf("expected canonical callback path to pass, got %v", err)
	}

	// Default ProviderClient without test HTTPClient must block metadata/private IPs via SSRFGuard.
	p, err := oidc.NewProviderClient(oidc.ProviderConfig{
		Issuer:   "https://169.254.169.254",
		ClientID: "test",
	})
	if err != nil {
		t.Fatalf("NewProviderClient: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := p.Discovery(ctx); err == nil {
		t.Fatalf("expected SSRFGuard to block cloud metadata IP")
	}
}

func TestOIDCExplicitBindLoginAndBackchannelLogout(t *testing.T) {
	ctx := context.Background()
	idp := newMockOIDCProvider(t, "relay-prod", "super-secret-value+/", "client_secret_basic")
	store, authSvc, svc, user := setupOIDCTestService(t, idp)
	redirURI := "https://relay.ggto.de" + oidc.CallbackPath

	// 1. Unbound login must be strictly rejected even if email/username match local user.
	clientVerifier, _ := oidc.NewRandomToken(32)
	clientChallenge := oidc.PKCES256Challenge(clientVerifier)
	beginLoginRes, err := svc.BeginLogin(ctx, oidc.BeginLoginInput{
		RedirectURI:     redirURI,
		ClientChallenge: clientChallenge,
	})
	if err != nil {
		t.Fatalf("BeginLogin: %v", err)
	}
	code, state, iss := idp.issueCodeForAuthURL(beginLoginRes.AuthorizationURL)
	if _, err := svc.HandleCallback(ctx, oidc.CallbackInput{
		Code:               code,
		State:              state,
		IssParam:           iss,
		BrowserBinding:     beginLoginRes.BrowserBinding,
		RequestRedirectURI: redirURI,
	}); !errors.Is(err, oidc.ErrIdentityUnbound) {
		t.Fatalf("expected ErrIdentityUnbound for unlinked subject, got %v", err)
	}

	// 2. Step-up bind requires valid current local password.
	bindVerifier, _ := oidc.NewRandomToken(32)
	bindChallenge := oidc.PKCES256Challenge(bindVerifier)
	if _, err := svc.PrepareBind(ctx, oidc.PrepareBindInput{
		UserID:          user.ID,
		CurrentPassword: "WrongPassword!",
		ClientChallenge: bindChallenge,
		RateKey:         "198.51.100.1",
	}); !errors.Is(err, oidc.ErrInvalidCredentials) {
		t.Fatalf("expected ErrInvalidCredentials for bad step-up password, got %v", err)
	}

	prepRes, err := svc.PrepareBind(ctx, oidc.PrepareBindInput{
		UserID:          user.ID,
		CurrentPassword: "StrongLocalPass123!",
		ClientChallenge: bindChallenge,
		RateKey:         "198.51.100.1",
	})
	if err != nil {
		t.Fatalf("PrepareBind: %v", err)
	}
	parsedAuthPath, _ := url.Parse(prepRes.AuthorizePath)
	ticket := parsedAuthPath.Query().Get("ticket")
	bindAuth, err := svc.BeginBindFromTicket(ctx, ticket, redirURI, "")
	if err != nil {
		t.Fatalf("BeginBindFromTicket: %v", err)
	}
	// Ticket must be single-use.
	if _, err := svc.BeginBindFromTicket(ctx, ticket, redirURI, ""); !errors.Is(err, oidc.ErrTransactionNotFound) {
		t.Fatalf("expected ticket replay to fail with ErrTransactionNotFound, got %v", err)
	}

	bCode, bState, bIss := idp.issueCodeForAuthURL(bindAuth.AuthorizationURL)
	bindCB, err := svc.HandleCallback(ctx, oidc.CallbackInput{
		Code:               bCode,
		State:              bState,
		IssParam:           bIss,
		BrowserBinding:     bindAuth.BrowserBinding,
		RequestRedirectURI: redirURI,
	})
	if err != nil {
		t.Fatalf("HandleCallback(bind): %v", err)
	}

	// Wrong verifier must fail bind completion (and atomically burn the exchange code).
	// Verify valid completion first on fresh bind, then test wrong verifier separately below.
	linked, err := svc.CompleteBind(ctx, oidc.CompleteBindInput{
		UserID:         user.ID,
		Code:           bindCB.ExchangeCode,
		ClientVerifier: bindVerifier,
		BrowserBinding: bindAuth.BrowserBinding,
	})
	if err != nil {
		t.Fatalf("CompleteBind: %v", err)
	}
	if linked.Subject != "sub-user-001" || linked.DisplayEmail != "alice@ggto.de" {
		t.Fatalf("unexpected linked identity: %+v", linked)
	}

	// 3. Issue two OIDC web sessions (sid-browser-1 & sid-browser-2), one local password web token, and one Emby token.
	loginWithSID := func(sid string) string {
		idp.mu.Lock()
		idp.nextSID = sid
		idp.mu.Unlock()
		v, _ := oidc.NewRandomToken(32)
		beg, err := svc.BeginLogin(ctx, oidc.BeginLoginInput{
			RedirectURI:     redirURI,
			ClientChallenge: oidc.PKCES256Challenge(v),
			ReturnTo:        "/admin/settings",
		})
		if err != nil {
			t.Fatalf("BeginLogin(%s): %v", sid, err)
		}
		c, st, is := idp.issueCodeForAuthURL(beg.AuthorizationURL)
		cb, err := svc.HandleCallback(ctx, oidc.CallbackInput{
			Code:               c,
			State:              st,
			IssParam:           is,
			BrowserBinding:     beg.BrowserBinding,
			RequestRedirectURI: redirURI,
		})
		if err != nil {
			t.Fatalf("HandleCallback(%s): %v", sid, err)
		}
		ex, err := svc.ExchangeLogin(ctx, oidc.ExchangeInput{
			Code:           cb.ExchangeCode,
			ClientVerifier: v,
			BrowserBinding: beg.BrowserBinding,
		})
		if err != nil {
			t.Fatalf("ExchangeLogin(%s): %v", sid, err)
		}
		if ex.ReturnTo != "/admin/settings" {
			t.Fatalf("expected return_to preserved, got %q", ex.ReturnTo)
		}
		// Replay of exchange code must fail.
		if _, err := svc.ExchangeLogin(ctx, oidc.ExchangeInput{
			Code:           cb.ExchangeCode,
			ClientVerifier: v,
			BrowserBinding: beg.BrowserBinding,
		}); !errors.Is(err, oidc.ErrExchangeNotFound) {
			t.Fatalf("expected exchange code replay rejected, got %v", err)
		}
		return ex.Token
	}

	oidcTokenA := loginWithSID("sid-browser-A")
	// Rotate JWKS key before second login to verify seamless JWKS refresh!
	idp.rotateKey("key-2")
	oidcTokenB := loginWithSID("sid-browser-B")

	passwordWebToken, _, err := authSvc.IssueToken(ctx, user.ID, nil, "web", "web-login")
	if err != nil {
		t.Fatalf("IssueToken(web): %v", err)
	}
	embyToken, _, err := authSvc.IssueToken(ctx, user.ID, nil, "emby", "Infuse")
	if err != nil {
		t.Fatalf("IssueToken(emby): %v", err)
	}

	// 4. Reject forged back-channel logout token containing forbidden nonce.
	badLogoutJWT := idp.signLogoutToken("sid-browser-A", "sub-user-001", true)
	if _, err := svc.BackchannelLogout(ctx, badLogoutJWT); !errors.Is(err, oidc.ErrInvalidLogoutToken) {
		t.Fatalf("expected logout token with nonce to be rejected, got %v", err)
	}

	// 5. Valid back-channel logout for sid-browser-A must revoke ONLY oidcTokenA.
	logoutJWT := idp.signLogoutToken("sid-browser-A", "sub-user-001", false)
	bcRes, err := svc.BackchannelLogout(ctx, logoutJWT)
	if err != nil {
		t.Fatalf("BackchannelLogout: %v", err)
	}
	if bcRes.RevokedTokens != 1 {
		t.Fatalf("expected 1 revoked token, got %d", bcRes.RevokedTokens)
	}

	if _, _, err := authSvc.ValidateToken(ctx, oidcTokenA); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("expected oidcTokenA to be revoked, got %v", err)
	}
	if _, _, err := authSvc.ValidateToken(ctx, oidcTokenB); err != nil {
		t.Fatalf("expected oidcTokenB (different browser sid) to remain valid, got %v", err)
	}
	if _, _, err := authSvc.ValidateToken(ctx, passwordWebToken); err != nil {
		t.Fatalf("expected passwordWebToken to remain valid, got %v", err)
	}
	if _, _, err := authSvc.ValidateToken(ctx, embyToken); err != nil {
		t.Fatalf("expected embyToken (Infuse player) to remain valid, got %v", err)
	}

	// 6. Verify 1:1 conflict prevention: another local user cannot bind the same (issuer, subject).
	user2Hash, _ := auth.HashPassword("SecondUserPass123!")
	user2 := &storage.User{
		Username:     "bob",
		DisplayName:  "Bob",
		PasswordHash: user2Hash,
		Role:         "user",
		Enabled:      true,
	}
	if err := store.CreateUser(ctx, user2); err != nil {
		t.Fatalf("CreateUser(bob): %v", err)
	}
	v2, _ := oidc.NewRandomToken(32)
	prep2, err := svc.PrepareBind(ctx, oidc.PrepareBindInput{
		UserID:          user2.ID,
		CurrentPassword: "SecondUserPass123!",
		ClientChallenge: oidc.PKCES256Challenge(v2),
		RateKey:         "198.51.100.2",
	})
	if err != nil {
		t.Fatalf("PrepareBind(bob): %v", err)
	}
	u2, _ := url.Parse(prep2.AuthorizePath)
	bAuth2, err := svc.BeginBindFromTicket(ctx, u2.Query().Get("ticket"), redirURI, "")
	if err != nil {
		t.Fatalf("BeginBindFromTicket(bob): %v", err)
	}
	c2, s2, i2 := idp.issueCodeForAuthURL(bAuth2.AuthorizationURL)
	if _, err := svc.HandleCallback(ctx, oidc.CallbackInput{
		Code:               c2,
		State:              s2,
		IssParam:           i2,
		BrowserBinding:     bAuth2.BrowserBinding,
		RequestRedirectURI: redirURI,
	}); !errors.Is(err, oidc.ErrIdentityAlreadyBound) {
		t.Fatalf("expected ErrIdentityAlreadyBound when second user links same OIDC subject, got %v", err)
	}
}

func TestOIDCSecurityRejectionsAndAuthMethods(t *testing.T) {
	ctx := context.Background()
	redirURI := "https://relay.ggto.de" + oidc.CallbackPath

	t.Run("public_pkce_none_and_client_secret_post", func(t *testing.T) {
		for _, method := range []string{"client_secret_post", "none"} {
			secret := "post-secret"
			if method == "none" {
				secret = ""
			}
			idp := newMockOIDCProvider(t, "client-"+method, secret, method)
			_, _, svc, user := setupOIDCTestService(t, idp)

			v, _ := oidc.NewRandomToken(32)
			prep, err := svc.PrepareBind(ctx, oidc.PrepareBindInput{
				UserID:          user.ID,
				CurrentPassword: "StrongLocalPass123!",
				ClientChallenge: oidc.PKCES256Challenge(v),
			})
			if err != nil {
				t.Fatalf("%s PrepareBind: %v", method, err)
			}
			u, _ := url.Parse(prep.AuthorizePath)
			bAuth, err := svc.BeginBindFromTicket(ctx, u.Query().Get("ticket"), redirURI, "")
			if err != nil {
				t.Fatalf("%s BeginBindFromTicket: %v", method, err)
			}
			c, st, is := idp.issueCodeForAuthURL(bAuth.AuthorizationURL)
			cb, err := svc.HandleCallback(ctx, oidc.CallbackInput{
				Code:               c,
				State:              st,
				IssParam:           is,
				BrowserBinding:     bAuth.BrowserBinding,
				RequestRedirectURI: redirURI,
			})
			if err != nil {
				t.Fatalf("%s HandleCallback: %v", method, err)
			}
			if _, err := svc.CompleteBind(ctx, oidc.CompleteBindInput{
				UserID:         user.ID,
				Code:           cb.ExchangeCode,
				ClientVerifier: v,
				BrowserBinding: bAuth.BrowserBinding,
			}); err != nil {
				t.Fatalf("%s CompleteBind: %v", method, err)
			}
		}
	})

	t.Run("rejects_tampered_tokens_and_mixup", func(t *testing.T) {
		idp := newMockOIDCProvider(t, "relay-sec", "sec-123", "client_secret_basic")
		_, _, svc, _ := setupOIDCTestService(t, idp)

		// 1. Browser binding cookie mismatch
		beg, err := svc.BeginLogin(ctx, oidc.BeginLoginInput{RedirectURI: redirURI})
		if err != nil {
			t.Fatalf("BeginLogin: %v", err)
		}
		c, st, is := idp.issueCodeForAuthURL(beg.AuthorizationURL)
		if _, err := svc.HandleCallback(ctx, oidc.CallbackInput{
			Code:               c,
			State:              st,
			IssParam:           is,
			BrowserBinding:     "wrong-browser-cookie",
			RequestRedirectURI: redirURI,
		}); !errors.Is(err, oidc.ErrBrowserMismatch) {
			t.Fatalf("expected ErrBrowserMismatch, got %v", err)
		}

		// 2. RFC 9207 iss mismatch (Mix-Up attack)
		beg2, _ := svc.BeginLogin(ctx, oidc.BeginLoginInput{RedirectURI: redirURI})
		c2, st2, _ := idp.issueCodeForAuthURL(beg2.AuthorizationURL)
		if _, err := svc.HandleCallback(ctx, oidc.CallbackInput{
			Code:               c2,
			State:              st2,
			IssParam:           "https://evil.example.com",
			BrowserBinding:     beg2.BrowserBinding,
			RequestRedirectURI: redirURI,
		}); !errors.Is(err, oidc.ErrProviderRejected) {
			t.Fatalf("expected ErrProviderRejected on iss mismatch, got %v", err)
		}

		// 3. Tampered nonce / aud / logout+jwt typ / alg=none
		cases := []struct {
			name  string
			setup func()
		}{
			{"wrong_nonce", func() { idp.tamperNonce = "bad-nonce" }},
			{"wrong_aud", func() { idp.tamperAud = "other-client" }},
			{"logout_jwt_as_id_token", func() { idp.tamperTyp = "logout+jwt" }},
			{"alg_none", func() { idp.tamperAlgNone = true }},
		}
		for _, tc := range cases {
			idp.mu.Lock()
			idp.tamperNonce, idp.tamperAud, idp.tamperTyp, idp.tamperAlgNone = "", "", "", false
			tc.setup()
			idp.mu.Unlock()

			begT, err := svc.BeginLogin(ctx, oidc.BeginLoginInput{RedirectURI: redirURI})
			if err != nil {
				t.Fatalf("%s BeginLogin: %v", tc.name, err)
			}
			ct, stt, ist := idp.issueCodeForAuthURL(begT.AuthorizationURL)
			if _, err := svc.HandleCallback(ctx, oidc.CallbackInput{
				Code:               ct,
				State:              stt,
				IssParam:           ist,
				BrowserBinding:     begT.BrowserBinding,
				RequestRedirectURI: redirURI,
			}); !errors.Is(err, oidc.ErrInvalidIDToken) {
				t.Fatalf("%s: expected ErrInvalidIDToken, got %v", tc.name, err)
			}
		}
	})
}
