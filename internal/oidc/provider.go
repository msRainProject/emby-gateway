package oidc

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"relay/internal/upstream"
)

const (
	maxOIDCResponseBytes   = 1 << 20 // 1 MiB
	discoveryCacheTTL      = 10 * time.Minute
	jwksCacheTTL           = 15 * time.Minute
	jwksRefreshCooldown    = 30 * time.Second
	idTokenClockSkew       = 30 * time.Second
	maxIssuedAtFuture      = 5 * time.Minute
	backchannelLogoutEvent = "http://schemas.openid.net/event/backchannel-logout"
)

// ProviderConfig configures an OIDC Relying Party HTTP client for one Issuer.
type ProviderConfig struct {
	Issuer          string
	ClientID        string
	ClientSecret    string
	TokenAuthMethod string // client_secret_basic | client_secret_post | none
	HTTPTimeout     time.Duration
	HTTPClient      *http.Client // optional override for isolated unit/integration tests
	Now             func() time.Time
}

// DiscoveryDocument holds standard OpenID Connect Discovery 1.0 metadata.
type DiscoveryDocument struct {
	Issuer                                  string   `json:"issuer"`
	AuthorizationEndpoint                   string   `json:"authorization_endpoint"`
	TokenEndpoint                           string   `json:"token_endpoint"`
	UserinfoEndpoint                        string   `json:"userinfo_endpoint"`
	JWKSURI                                 string   `json:"jwks_uri"`
	EndSessionEndpoint                      string   `json:"end_session_endpoint"`
	TokenEndpointAuthMethodsSupported       []string `json:"token_endpoint_auth_methods_supported"`
	CodeChallengeMethodsSupported           []string `json:"code_challenge_methods_supported"`
	AuthorizationResponseIssParamSupported  bool     `json:"authorization_response_iss_parameter_supported"`
	BackchannelLogoutSupported              bool     `json:"backchannel_logout_supported"`
	BackchannelLogoutSessionSupported       bool     `json:"backchannel_logout_session_supported"`
}

// IDTokenClaims holds verified identity claims from an OIDC ID Token (plus optional display-only UserInfo).
type IDTokenClaims struct {
	Issuer            string
	Subject           string
	DisplayName       string
	PreferredUsername string
	Email             string
	SessionID         string
}

// LogoutTokenClaims holds verified claims from an OIDC Back-Channel Logout 1.0 token.
type LogoutTokenClaims struct {
	Issuer    string
	Subject   string
	SessionID string
	JTI       string
}

// ProbeReport summarizes live OIDC Discovery & JWKS diagnostic verification.
type ProbeReport struct {
	OK                          bool     `json:"ok"`
	Issuer                      string   `json:"issuer"`
	AuthorizationEndpoint       string   `json:"authorization_endpoint,omitempty"`
	TokenEndpoint               string   `json:"token_endpoint,omitempty"`
	UserinfoEndpoint            string   `json:"userinfo_endpoint,omitempty"`
	JWKSURI                     string   `json:"jwks_uri,omitempty"`
	PKCES256Supported           bool     `json:"pkce_s256_supported"`
	BackchannelLogoutSupported  bool     `json:"backchannel_logout_supported"`
	TokenAuthMethodsSupported   []string `json:"token_auth_methods_supported,omitempty"`
	ConfiguredAuthMethodMatched bool     `json:"configured_auth_method_matched"`
	JWKSKeyCount                int      `json:"jwks_key_count"`
	LatencyMS                   int64    `json:"latency_ms"`
	Error                       string   `json:"error,omitempty"`
}

type jwk struct {
	Kty string `json:"kty"`
	Use string `json:"use"`
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

type jwksDocument struct {
	Keys []jwk `json:"keys"`
}

// ProviderClient handles SSRF-guarded OIDC Discovery, JWKS caching, code exchange,
// ID Token verification, and Back-Channel Logout Token verification.
type ProviderClient struct {
	cfg           ProviderConfig
	issuerHost    string
	allowLoopback bool
	httpClient    *http.Client
	now           func() time.Time

	mu                  sync.Mutex
	jwksFetchMu         sync.Mutex
	discovery           *DiscoveryDocument
	discoveryLoadedAt   time.Time
	keys                []jwk
	jwksLoadedAt        time.Time
	jwksForcedRefreshAt time.Time
}

// NewProviderClient constructs an SSRF-protected ProviderClient with redirects disabled.
func NewProviderClient(cfg ProviderConfig) (*ProviderClient, error) {
	normIssuer, err := NormalizeIssuer(cfg.Issuer)
	if err != nil {
		return nil, err
	}
	cfg.Issuer = normIssuer

	authMethod, err := ValidateTokenAuthMethod(cfg.TokenAuthMethod)
	if err != nil {
		return nil, err
	}
	cfg.TokenAuthMethod = authMethod

	timeout := cfg.HTTPTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}

	parsedIssuer, _ := url.Parse(cfg.Issuer)
	allowLoopback := parsedIssuer != nil && strings.EqualFold(parsedIssuer.Scheme, "http") && IsLoopbackHost(parsedIssuer.Hostname())

	var client *http.Client
	if cfg.HTTPClient != nil {
		cloned := *cfg.HTTPClient
		if cloned.Timeout == 0 {
			cloned.Timeout = timeout
		}
		if cloned.CheckRedirect == nil {
			cloned.CheckRedirect = func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			}
		}
		client = &cloned
	} else {
		var allowedCIDRs []string
		if allowLoopback {
			allowedCIDRs = []string{"127.0.0.1/32", "::1/128"}
		}
		guard, err := upstream.NewSSRFGuard(allowedCIDRs)
		if err != nil {
			return nil, fmt.Errorf("init oidc ssrf guard: %w", err)
		}
		tr := &http.Transport{
			DialContext:           guard.DialContext(timeout),
			TLSHandshakeTimeout:   timeout,
			ResponseHeaderTimeout: timeout,
			IdleConnTimeout:       60 * time.Second,
			MaxIdleConns:          16,
			MaxIdleConnsPerHost:   8,
			ForceAttemptHTTP2:     true,
		}
		client = &http.Client{
			Transport: tr,
			Timeout:   timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}

	issuerHost := ""
	if parsedIssuer != nil {
		issuerHost = strings.ToLower(parsedIssuer.Host)
	}

	return &ProviderClient{
		cfg:           cfg,
		issuerHost:    issuerHost,
		allowLoopback: allowLoopback,
		httpClient:    client,
		now:           now,
	}, nil
}

// Discovery fetches and caches OIDC Discovery metadata from the configured Issuer.
func (p *ProviderClient) Discovery(ctx context.Context) (DiscoveryDocument, error) {
	p.mu.Lock()
	if p.discovery != nil && p.now().Sub(p.discoveryLoadedAt) < discoveryCacheTTL {
		doc := *p.discovery
		p.mu.Unlock()
		return doc, nil
	}
	p.mu.Unlock()

	doc, err := p.fetchDiscovery(ctx)
	if err != nil {
		return DiscoveryDocument{}, err
	}

	p.mu.Lock()
	p.discovery = &doc
	p.discoveryLoadedAt = p.now()
	p.mu.Unlock()
	return doc, nil
}

// Probe performs an uncached live Discovery + JWKS verification against the configured Issuer.
func (p *ProviderClient) Probe(ctx context.Context) ProbeReport {
	start := p.now()
	report := ProbeReport{
		Issuer: p.cfg.Issuer,
	}

	doc, err := p.fetchDiscovery(ctx)
	if err != nil {
		report.LatencyMS = p.now().Sub(start).Milliseconds()
		report.Error = err.Error()
		return report
	}

	report.AuthorizationEndpoint = doc.AuthorizationEndpoint
	report.TokenEndpoint = doc.TokenEndpoint
	report.UserinfoEndpoint = doc.UserinfoEndpoint
	report.JWKSURI = doc.JWKSURI
	report.PKCES256Supported = len(doc.CodeChallengeMethodsSupported) == 0 || containsString(doc.CodeChallengeMethodsSupported, "S256")
	report.BackchannelLogoutSupported = doc.BackchannelLogoutSupported
	report.TokenAuthMethodsSupported = append([]string(nil), doc.TokenEndpointAuthMethodsSupported...)
	report.ConfiguredAuthMethodMatched = len(doc.TokenEndpointAuthMethodsSupported) == 0 || containsString(doc.TokenEndpointAuthMethodsSupported, p.cfg.TokenAuthMethod)

	var jwks jwksDocument
	if err := p.getJSON(ctx, doc.JWKSURI, &jwks); err != nil {
		report.LatencyMS = p.now().Sub(start).Milliseconds()
		report.Error = fmt.Sprintf("fetch JWKS failed: %v", err)
		return report
	}
	validKeys := 0
	for _, k := range jwks.Keys {
		if k.Use == "" || k.Use == "sig" {
			validKeys++
		}
	}
	report.JWKSKeyCount = validKeys
	report.LatencyMS = p.now().Sub(start).Milliseconds()
	if validKeys == 0 {
		report.Error = "JWKS contains no signing keys"
		return report
	}
	if !report.PKCES256Supported {
		report.Error = "provider does not advertise PKCE S256 support"
		return report
	}
	if !report.ConfiguredAuthMethodMatched {
		report.Error = fmt.Sprintf("provider does not advertise configured token_auth_method %q", p.cfg.TokenAuthMethod)
		return report
	}
	report.OK = true
	return report
}

func (p *ProviderClient) fetchDiscovery(ctx context.Context) (DiscoveryDocument, error) {
	discoveryURL := strings.TrimRight(p.cfg.Issuer, "/") + "/.well-known/openid-configuration"
	var doc DiscoveryDocument
	if err := p.getJSON(ctx, discoveryURL, &doc); err != nil {
		return DiscoveryDocument{}, fmt.Errorf("%w: fetch discovery: %w", ErrProviderUnavailable, err)
	}
	if strings.TrimRight(strings.TrimSpace(doc.Issuer), "/") != p.cfg.Issuer {
		return DiscoveryDocument{}, fmt.Errorf("%w: discovery issuer mismatch", ErrProviderUnavailable)
	}

	requiredEndpoints := []struct {
		name  string
		value string
	}{
		{"authorization_endpoint", doc.AuthorizationEndpoint},
		{"token_endpoint", doc.TokenEndpoint},
		{"jwks_uri", doc.JWKSURI},
	}
	for _, ep := range requiredEndpoints {
		if err := p.validateEndpointURL(ep.value); err != nil {
			return DiscoveryDocument{}, fmt.Errorf("%w: invalid %s: %w", ErrProviderUnavailable, ep.name, err)
		}
	}
	if strings.TrimSpace(doc.UserinfoEndpoint) != "" {
		if err := p.validateEndpointURL(doc.UserinfoEndpoint); err != nil {
			doc.UserinfoEndpoint = ""
		}
	}
	if len(doc.CodeChallengeMethodsSupported) > 0 && !containsString(doc.CodeChallengeMethodsSupported, "S256") {
		return DiscoveryDocument{}, fmt.Errorf("%w: provider does not advertise PKCE S256", ErrProviderUnavailable)
	}
	if len(doc.TokenEndpointAuthMethodsSupported) > 0 && !containsString(doc.TokenEndpointAuthMethodsSupported, p.cfg.TokenAuthMethod) {
		return DiscoveryDocument{}, fmt.Errorf("%w: provider does not advertise %s", ErrProviderUnavailable, p.cfg.TokenAuthMethod)
	}
	return doc, nil
}

func (p *ProviderClient) validateEndpointURL(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || parsed.Fragment != "" {
		return errors.New("malformed endpoint URL")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if p.allowLoopback {
		if scheme != "http" && scheme != "https" {
			return errors.New("unsupported endpoint scheme")
		}
		// Prevent a loopback dev issuer from pointing discovery endpoints at arbitrary local ports/hosts.
		if !strings.EqualFold(parsed.Host, p.issuerHost) {
			return errors.New("loopback issuer endpoint must share issuer origin")
		}
		return nil
	}
	if scheme != "https" {
		return errors.New("endpoint must use https")
	}
	return nil
}

// ExchangeCode exchanges an authorization code at the token endpoint with PKCE verifier,
// verifies the ID Token JWS signature and claims, and optionally enriches display-only profile fields via UserInfo.
func (p *ProviderClient) ExchangeCode(ctx context.Context, code, redirectURI, codeVerifier, expectedNonceHash string) (IDTokenClaims, error) {
	doc, err := p.Discovery(ctx)
	if err != nil {
		return IDTokenClaims{}, err
	}

	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"code_verifier": {codeVerifier},
	}
	switch p.cfg.TokenAuthMethod {
	case "client_secret_post":
		form.Set("client_id", p.cfg.ClientID)
		form.Set("client_secret", p.cfg.ClientSecret)
	case "none":
		form.Set("client_id", p.cfg.ClientID)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, doc.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return IDTokenClaims{}, fmt.Errorf("%w: build token request: %w", ErrProviderUnavailable, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if p.cfg.TokenAuthMethod == "client_secret_basic" {
		basicCreds := url.QueryEscape(p.cfg.ClientID) + ":" + url.QueryEscape(p.cfg.ClientSecret)
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(basicCreds)))
	}

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return IDTokenClaims{}, fmt.Errorf("%w: token request failed: %w", ErrProviderUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := readBoundedBody(resp.Body)
	if err != nil {
		return IDTokenClaims{}, fmt.Errorf("%w: read token response: %w", ErrProviderUnavailable, err)
	}
	if resp.StatusCode != http.StatusOK {
		return IDTokenClaims{}, fmt.Errorf("%w: token endpoint returned status %d", ErrProviderRejected, resp.StatusCode)
	}

	var tokenResp struct {
		AccessToken string `json:"access_token"`
		IDToken     string `json:"id_token"`
		Error       string `json:"error"`
	}
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		return IDTokenClaims{}, fmt.Errorf("%w: decode token response: %w", ErrProviderUnavailable, err)
	}
	if tokenResp.Error != "" {
		return IDTokenClaims{}, fmt.Errorf("%w: token error %s", ErrProviderRejected, tokenResp.Error)
	}
	if strings.TrimSpace(tokenResp.IDToken) == "" {
		return IDTokenClaims{}, fmt.Errorf("%w: missing id_token", ErrInvalidIDToken)
	}

	claims, err := p.VerifyIDToken(ctx, tokenResp.IDToken, expectedNonceHash, tokenResp.AccessToken)
	if err != nil {
		return IDTokenClaims{}, err
	}

	// Best-effort UserInfo enrichment for display-only profile fields (never used for linking or roles).
	if tokenResp.AccessToken != "" && doc.UserinfoEndpoint != "" &&
		(claims.DisplayName == "" || claims.PreferredUsername == "" || claims.Email == "") {
		if ui, uiErr := p.fetchUserInfo(ctx, doc.UserinfoEndpoint, tokenResp.AccessToken); uiErr == nil {
			uiSub, _ := ui["sub"].(string)
			if uiSub == "" || uiSub == claims.Subject {
				if claims.DisplayName == "" {
					claims.DisplayName = cleanDisplayClaim(ui["name"], 120)
				}
				if claims.PreferredUsername == "" {
					claims.PreferredUsername = cleanDisplayClaim(ui["preferred_username"], 120)
				}
				if claims.Email == "" {
					claims.Email = cleanDisplayClaim(ui["email"], 320)
				}
			}
		}
	}

	return claims, nil
}

func (p *ProviderClient) fetchUserInfo(ctx context.Context, endpoint, accessToken string) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("userinfo status %d", resp.StatusCode)
	}
	body, err := readBoundedBody(resp.Body)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// VerifyIDToken verifies JWS signature via JWKS and validates all mandatory OIDC ID Token claims.
func (p *ProviderClient) VerifyIDToken(ctx context.Context, rawJWT, expectedNonceHash, accessToken string) (IDTokenClaims, error) {
	alg, claims, err := p.verifySignedClaims(ctx, rawJWT, false)
	if err != nil {
		return IDTokenClaims{}, err
	}
	return validateIDTokenClaims(claims, alg, p.cfg.Issuer, p.cfg.ClientID, expectedNonceHash, accessToken, p.now())
}

// VerifyLogoutToken validates a signed OIDC Back-Channel Logout 1.0 JWT.
func (p *ProviderClient) VerifyLogoutToken(ctx context.Context, rawJWT string) (LogoutTokenClaims, error) {
	_, claims, err := p.verifySignedClaims(ctx, rawJWT, true)
	if errors.Is(err, ErrInvalidIDToken) {
		return LogoutTokenClaims{}, ErrInvalidLogoutToken
	}
	if err != nil {
		return LogoutTokenClaims{}, err
	}

	iss, _ := claims["iss"].(string)
	sid, _ := claims["sid"].(string)
	sub, _ := claims["sub"].(string)
	jti, _ := claims["jti"].(string)
	exp, hasExp := claimInt64(claims, "exp")
	iat, hasIAT := claimInt64(claims, "iat")
	nbf, hasNBF := claimInt64(claims, "nbf")
	_, nbfPresent := claims["nbf"]
	_, hasNonce := claims["nonce"]
	events, _ := claims["events"].(map[string]any)
	_, hasLogoutEvent := events[backchannelLogoutEvent].(map[string]any)

	now := p.now().Unix()
	skew := int64(idTokenClockSkew / time.Second)

	if iss != p.cfg.Issuer || !validateAudience(claims["aud"], claims["azp"], p.cfg.ClientID) {
		return LogoutTokenClaims{}, ErrInvalidLogoutToken
	}
	if jti == "" || len(jti) > 255 || hasNonce || !hasLogoutEvent {
		return LogoutTokenClaims{}, ErrInvalidLogoutToken
	}
	if !hasIAT || !hasExp || iat > now+int64(maxIssuedAtFuture/time.Second) {
		return LogoutTokenClaims{}, ErrInvalidLogoutToken
	}
	if exp < now-skew || iat >= exp {
		return LogoutTokenClaims{}, ErrInvalidLogoutToken
	}
	if nbfPresent && (!hasNBF || nbf > now+skew) {
		return LogoutTokenClaims{}, ErrInvalidLogoutToken
	}
	if sid != "" && !validSessionID(sid) {
		return LogoutTokenClaims{}, ErrInvalidLogoutToken
	}
	if sub != "" && len(sub) > 255 {
		return LogoutTokenClaims{}, ErrInvalidLogoutToken
	}
	if sid == "" && sub == "" {
		return LogoutTokenClaims{}, ErrInvalidLogoutToken
	}

	return LogoutTokenClaims{
		Issuer:    iss,
		Subject:   sub,
		SessionID: sid,
		JTI:       jti,
	}, nil
}

func (p *ProviderClient) verifySignedClaims(ctx context.Context, rawJWT string, logout bool) (string, map[string]any, error) {
	parts := strings.Split(rawJWT, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", nil, ErrInvalidIDToken
	}

	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", nil, ErrInvalidIDToken
	}
	var header struct {
		Alg  string   `json:"alg"`
		Kid  string   `json:"kid"`
		Crit []string `json:"crit"`
		Type string   `json:"typ"`
	}
	if err := json.Unmarshal(headerBytes, &header); err != nil {
		return "", nil, ErrInvalidIDToken
	}
	if (logout && header.Type != "" && !strings.EqualFold(header.Type, "logout+jwt") && !strings.EqualFold(header.Type, "JWT")) ||
		(!logout && strings.EqualFold(header.Type, "logout+jwt")) {
		return "", nil, ErrInvalidIDToken
	}
	if len(header.Crit) > 0 || !isAllowedSigningAlg(header.Alg) {
		return "", nil, ErrInvalidIDToken
	}

	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return "", nil, ErrInvalidIDToken
	}

	signingInput := []byte(parts[0] + "." + parts[1])
	if err := p.verifySignatureWithJWKS(ctx, header.Alg, header.Kid, signingInput, signature); err != nil {
		return "", nil, err
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", nil, ErrInvalidIDToken
	}
	var claims map[string]any
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return "", nil, ErrInvalidIDToken
	}

	return header.Alg, claims, nil
}

func (p *ProviderClient) verifySignatureWithJWKS(ctx context.Context, alg, kid string, signingInput, signature []byte) error {
	keys, loadedAt, err := p.getJWKS(ctx, time.Time{})
	if err != nil {
		return err
	}
	if verifyAnyMatchingJWK(keys, alg, kid, signingInput, signature) {
		return nil
	}

	// Unknown or rotated signing key: coalesce a single refresh respecting cooldown.
	refreshed, newLoadedAt, refreshErr := p.getJWKS(ctx, loadedAt)
	if refreshErr != nil {
		return refreshErr
	}
	if newLoadedAt.After(loadedAt) && verifyAnyMatchingJWK(refreshed, alg, kid, signingInput, signature) {
		return nil
	}
	return ErrInvalidIDToken
}

func (p *ProviderClient) getJWKS(ctx context.Context, minLoadedAfter time.Time) ([]jwk, time.Time, error) {
	p.mu.Lock()
	if minLoadedAfter.IsZero() && len(p.keys) > 0 && p.now().Sub(p.jwksLoadedAt) < jwksCacheTTL {
		copied := append([]jwk(nil), p.keys...)
		loadedAt := p.jwksLoadedAt
		p.mu.Unlock()
		return copied, loadedAt, nil
	}
	p.mu.Unlock()

	p.jwksFetchMu.Lock()
	defer p.jwksFetchMu.Unlock()

	now := p.now()
	p.mu.Lock()
	if len(p.keys) > 0 {
		if minLoadedAfter.IsZero() && now.Sub(p.jwksLoadedAt) < jwksCacheTTL {
			copied := append([]jwk(nil), p.keys...)
			loadedAt := p.jwksLoadedAt
			p.mu.Unlock()
			return copied, loadedAt, nil
		}
		if !minLoadedAfter.IsZero() {
			if p.jwksLoadedAt.After(minLoadedAfter) {
				copied := append([]jwk(nil), p.keys...)
				loadedAt := p.jwksLoadedAt
				p.mu.Unlock()
				return copied, loadedAt, nil
			}
			if !p.jwksForcedRefreshAt.IsZero() && now.Sub(p.jwksForcedRefreshAt) < jwksRefreshCooldown {
				copied := append([]jwk(nil), p.keys...)
				loadedAt := p.jwksLoadedAt
				p.mu.Unlock()
				return copied, loadedAt, nil
			}
		}
	}
	p.mu.Unlock()

	doc, err := p.Discovery(ctx)
	if err != nil {
		return nil, time.Time{}, err
	}
	var jwks jwksDocument
	if err := p.getJSON(ctx, doc.JWKSURI, &jwks); err != nil {
		return nil, time.Time{}, fmt.Errorf("%w: fetch jwks: %w", ErrProviderUnavailable, err)
	}
	if len(jwks.Keys) == 0 {
		return nil, time.Time{}, fmt.Errorf("%w: empty jwks", ErrProviderUnavailable)
	}

	fetchedAt := p.now()
	p.mu.Lock()
	p.keys = append([]jwk(nil), jwks.Keys...)
	p.jwksLoadedAt = fetchedAt
	if !minLoadedAfter.IsZero() {
		p.jwksForcedRefreshAt = fetchedAt
	}
	copied := append([]jwk(nil), p.keys...)
	p.mu.Unlock()
	return copied, fetchedAt, nil
}

func (p *ProviderClient) getJSON(ctx context.Context, targetURL string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
	}
	body, err := readBoundedBody(resp.Body)
	if err != nil {
		return err
	}
	return json.Unmarshal(body, out)
}

func readBoundedBody(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxOIDCResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxOIDCResponseBytes {
		return nil, errors.New("response body exceeds 1 MiB")
	}
	return data, nil
}

func containsString(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}

func isAllowedSigningAlg(alg string) bool {
	switch alg {
	case "RS256", "RS384", "RS512", "ES256", "ES384", "EdDSA":
		return true
	default:
		return false
	}
}

func verifyAnyMatchingJWK(keys []jwk, alg, kid string, signingInput, signature []byte) bool {
	for _, key := range keys {
		if key.Use != "" && key.Use != "sig" {
			continue
		}
		if key.Alg != "" && key.Alg != alg {
			continue
		}
		if kid != "" && key.Kid != kid {
			continue
		}
		if verifyWithJWK(key, alg, signingInput, signature) {
			return true
		}
	}
	return false
}

func verifyWithJWK(key jwk, alg string, signingInput, signature []byte) bool {
	switch alg {
	case "RS256", "RS384", "RS512":
		if key.Kty != "RSA" {
			return false
		}
		pub, err := parseRSAPublicKey(key)
		if err != nil {
			return false
		}
		hashAlg, digest := hashForAlg(alg, signingInput)
		return rsa.VerifyPKCS1v15(pub, hashAlg, digest, signature) == nil
	case "ES256", "ES384":
		if key.Kty != "EC" {
			return false
		}
		pub, coordBytes, err := parseECPublicKey(key, alg)
		if err != nil || len(signature) != 2*coordBytes {
			return false
		}
		_, digest := hashForAlg(alg, signingInput)
		r := new(big.Int).SetBytes(signature[:coordBytes])
		s := new(big.Int).SetBytes(signature[coordBytes:])
		return ecdsa.Verify(pub, digest, r, s)
	case "EdDSA":
		if key.Kty != "OKP" || key.Crv != "Ed25519" {
			return false
		}
		xBytes, err := base64.RawURLEncoding.DecodeString(key.X)
		if err != nil || len(xBytes) != ed25519.PublicKeySize {
			return false
		}
		return ed25519.Verify(ed25519.PublicKey(xBytes), signingInput, signature)
	default:
		return false
	}
}

func parseRSAPublicKey(key jwk) (*rsa.PublicKey, error) {
	nBytes, err := base64.RawURLEncoding.DecodeString(key.N)
	if err != nil || len(nBytes) == 0 {
		return nil, ErrInvalidIDToken
	}
	eBytes, err := base64.RawURLEncoding.DecodeString(key.E)
	if err != nil || len(eBytes) == 0 {
		return nil, ErrInvalidIDToken
	}
	n := new(big.Int).SetBytes(nBytes)
	e := new(big.Int).SetBytes(eBytes)
	if !e.IsInt64() || e.Int64() < 3 || n.BitLen() < 2048 {
		return nil, ErrInvalidIDToken
	}
	return &rsa.PublicKey{N: n, E: int(e.Int64())}, nil
}

func parseECPublicKey(key jwk, alg string) (*ecdsa.PublicKey, int, error) {
	var curve elliptic.Curve
	var coordBytes int
	switch alg {
	case "ES256":
		if key.Crv != "P-256" {
			return nil, 0, ErrInvalidIDToken
		}
		curve = elliptic.P256()
		coordBytes = 32
	case "ES384":
		if key.Crv != "P-384" {
			return nil, 0, ErrInvalidIDToken
		}
		curve = elliptic.P384()
		coordBytes = 48
	default:
		return nil, 0, ErrInvalidIDToken
	}
	xBytes, err := base64.RawURLEncoding.DecodeString(key.X)
	if err != nil || len(xBytes) != coordBytes {
		return nil, 0, ErrInvalidIDToken
	}
	yBytes, err := base64.RawURLEncoding.DecodeString(key.Y)
	if err != nil || len(yBytes) != coordBytes {
		return nil, 0, ErrInvalidIDToken
	}
	x := new(big.Int).SetBytes(xBytes)
	y := new(big.Int).SetBytes(yBytes)
	if !curve.IsOnCurve(x, y) {
		return nil, 0, ErrInvalidIDToken
	}
	return &ecdsa.PublicKey{Curve: curve, X: x, Y: y}, coordBytes, nil
}

func hashForAlg(alg string, input []byte) (crypto.Hash, []byte) {
	var hashAlg crypto.Hash
	var h hash.Hash
	switch alg {
	case "RS256", "ES256":
		hashAlg = crypto.SHA256
		h = sha256.New()
	case "RS384", "ES384":
		hashAlg = crypto.SHA384
		h = sha512.New384()
	case "RS512":
		hashAlg = crypto.SHA512
		h = sha512.New()
	default:
		return 0, nil
	}
	_, _ = h.Write(input)
	return hashAlg, h.Sum(nil)
}

func validateIDTokenClaims(
	claims map[string]any,
	alg, expectedIssuer, expectedClientID, expectedNonceHash, accessToken string,
	now time.Time,
) (IDTokenClaims, error) {
	iss, _ := claims["iss"].(string)
	if iss == "" || iss != expectedIssuer {
		return IDTokenClaims{}, ErrInvalidIDToken
	}
	sub, _ := claims["sub"].(string)
	if sub == "" || len(sub) > 255 {
		return IDTokenClaims{}, ErrInvalidIDToken
	}
	if !validateAudience(claims["aud"], claims["azp"], expectedClientID) {
		return IDTokenClaims{}, ErrInvalidIDToken
	}

	exp, ok := claimInt64(claims, "exp")
	if !ok {
		return IDTokenClaims{}, ErrInvalidIDToken
	}
	if now.Unix() >= exp+int64(idTokenClockSkew.Seconds()) {
		return IDTokenClaims{}, ErrInvalidIDToken
	}
	if nbf, hasNBF := claimInt64(claims, "nbf"); hasNBF {
		if now.Unix()+int64(idTokenClockSkew.Seconds()) < nbf {
			return IDTokenClaims{}, ErrInvalidIDToken
		}
	} else if _, rawHasNBF := claims["nbf"]; rawHasNBF {
		return IDTokenClaims{}, ErrInvalidIDToken
	}
	iat, hasIAT := claimInt64(claims, "iat")
	if !hasIAT || iat > now.Unix()+int64(maxIssuedAtFuture.Seconds()) {
		return IDTokenClaims{}, ErrInvalidIDToken
	}

	nonce, _ := claims["nonce"].(string)
	if nonce == "" || expectedNonceHash == "" {
		return IDTokenClaims{}, ErrInvalidIDToken
	}
	if subtle.ConstantTimeCompare([]byte(HashSHA256Hex(nonce)), []byte(expectedNonceHash)) != 1 {
		return IDTokenClaims{}, ErrInvalidIDToken
	}

	// Verify at_hash per OIDC Core §3.1.3.6 when both at_hash and access_token are present.
	if rawATHash, exists := claims["at_hash"]; exists && accessToken != "" {
		atHash, ok := rawATHash.(string)
		if !ok || atHash == "" {
			return IDTokenClaims{}, ErrInvalidIDToken
		}
		_, digest := hashForAlg(alg, []byte(accessToken))
		if len(digest) >= 2 {
			expectedATHash := base64.RawURLEncoding.EncodeToString(digest[:len(digest)/2])
			if subtle.ConstantTimeCompare([]byte(atHash), []byte(expectedATHash)) != 1 {
				return IDTokenClaims{}, ErrInvalidIDToken
			}
		}
	}

	sid, _ := claims["sid"].(string)
	if _, supplied := claims["sid"]; supplied && !validSessionID(sid) {
		return IDTokenClaims{}, ErrInvalidIDToken
	}

	return IDTokenClaims{
		Issuer:            iss,
		Subject:           sub,
		DisplayName:       cleanDisplayClaim(claims["name"], 120),
		PreferredUsername: cleanDisplayClaim(claims["preferred_username"], 120),
		Email:             cleanDisplayClaim(claims["email"], 320),
		SessionID:         sid,
	}, nil
}

func cleanDisplayClaim(raw any, maxLen int) string {
	s, ok := raw.(string)
	if !ok {
		return ""
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" || len(trimmed) > maxLen {
		return ""
	}
	return trimmed
}

func validSessionID(sid string) bool {
	return len(sid) > 0 && len(sid) <= 255 && !strings.ContainsRune(sid, '\x00')
}

func validateAudience(rawAud, rawAzp any, expectedClientID string) bool {
	var audList []string
	switch v := rawAud.(type) {
	case string:
		if v != "" {
			audList = []string{v}
		}
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				audList = append(audList, s)
			} else {
				return false
			}
		}
	}
	if !containsString(audList, expectedClientID) {
		return false
	}
	azp, hasAzp := rawAzp.(string)
	if rawAzp != nil && !hasAzp {
		return false
	}
	if len(audList) > 1 && azp == "" {
		return false
	}
	if azp != "" && azp != expectedClientID {
		return false
	}
	return true
}

func claimInt64(claims map[string]any, key string) (int64, bool) {
	v, ok := claims[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	case json.Number:
		parsed, err := n.Int64()
		return parsed, err == nil
	default:
		return 0, false
	}
}
