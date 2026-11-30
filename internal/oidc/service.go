package oidc

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"relay/internal/account"
	"relay/internal/auth"
	"relay/internal/storage"
)

const (
	PurposeLogin    = "login"
	PurposeBindInit = "bind_init"
	PurposeBind     = "bind"

	bindInitTTL     = 60 * time.Second
	tokenByteLength = 32
)

// RuntimeConfig represents the active OIDC Relying Party configuration (hot-reloadable via Settings).
type RuntimeConfig struct {
	Enabled         bool
	ProviderName    string
	Issuer          string
	ClientID        string
	ClientSecret    string
	TokenAuthMethod string
	Scopes          string
	RedirectURI     string // optional override; empty derives from public URL / request origin
	HTTPTimeout     time.Duration
	StateTTL        time.Duration
	ExchangeTTL     time.Duration
}

// Options summarizes public, non-sensitive OIDC availability for the login screen.
type Options struct {
	Enabled      bool   `json:"enabled"`
	ProviderName string `json:"provider_name,omitempty"`
	Issuer       string `json:"issuer,omitempty"`
}

// Service implements explicit 1:1 OIDC login, step-up account linking, unlinking, and Back-Channel Logout.
type Service struct {
	store      *storage.Store
	cipher     *account.Cipher
	authSvc    *auth.Service
	httpClient *http.Client // optional override for tests
	now        func() time.Time

	mu       sync.RWMutex
	cfg      RuntimeConfig
	provider *ProviderClient
}

// NewService constructs a Relay OIDC Relying Party Service.
func NewService(store *storage.Store, cipher *account.Cipher, authSvc *auth.Service, cfg RuntimeConfig) *Service {
	svc := &Service{
		store:   store,
		cipher:  cipher,
		authSvc: authSvc,
		now:     func() time.Time { return time.Now().UTC() },
	}
	_ = svc.UpdateConfig(cfg)
	return svc
}

// SetHTTPClientForTesting injects a custom HTTP client (e.g. httptest.Server client) and rebuilds the provider.
func (s *Service) SetHTTPClientForTesting(client *http.Client) {
	s.mu.Lock()
	s.httpClient = client
	cfg := s.cfg
	s.mu.Unlock()
	_ = s.UpdateConfig(cfg)
}

// SetNowForTesting overrides the service clock for deterministic unit tests.
func (s *Service) SetNowForTesting(nowFn func() time.Time) {
	s.mu.Lock()
	if nowFn == nil {
		s.now = func() time.Time { return time.Now().UTC() }
	} else {
		s.now = nowFn
	}
	cfg := s.cfg
	s.mu.Unlock()
	_ = s.UpdateConfig(cfg)
}

// UpdateConfig atomically validates and swaps the live OIDC configuration, flushing Discovery/JWKS caches.
func (s *Service) UpdateConfig(cfg RuntimeConfig) error {
	norm := normalizeRuntimeConfig(cfg)

	var provider *ProviderClient
	if norm.Issuer != "" {
		s.mu.RLock()
		httpClient := s.httpClient
		nowFn := s.now
		s.mu.RUnlock()

		p, err := NewProviderClient(ProviderConfig{
			Issuer:          norm.Issuer,
			ClientID:        norm.ClientID,
			ClientSecret:    norm.ClientSecret,
			TokenAuthMethod: norm.TokenAuthMethod,
			HTTPTimeout:     norm.HTTPTimeout,
			HTTPClient:      httpClient,
			Now:             nowFn,
		})
		if err != nil {
			if norm.Enabled {
				return err
			}
		} else {
			provider = p
		}
	}

	s.mu.Lock()
	s.cfg = norm
	s.provider = provider
	s.mu.Unlock()
	return nil
}

func normalizeRuntimeConfig(cfg RuntimeConfig) RuntimeConfig {
	out := cfg
	out.ProviderName = strings.TrimSpace(out.ProviderName)
	if out.ProviderName == "" {
		out.ProviderName = "Identity"
	}
	if normIssuer, err := NormalizeIssuer(out.Issuer); err == nil {
		out.Issuer = normIssuer
	} else {
		out.Issuer = strings.TrimRight(strings.TrimSpace(out.Issuer), "/")
	}
	out.ClientID = strings.TrimSpace(out.ClientID)
	out.ClientSecret = strings.TrimSpace(out.ClientSecret)
	if m, err := ValidateTokenAuthMethod(out.TokenAuthMethod); err == nil {
		out.TokenAuthMethod = m
	} else {
		out.TokenAuthMethod = "client_secret_basic"
	}
	if sc, err := NormalizeScopes(out.Scopes); err == nil {
		out.Scopes = sc
	} else {
		out.Scopes = "openid profile email"
	}
	out.RedirectURI = strings.TrimSpace(out.RedirectURI)
	if out.HTTPTimeout <= 0 || out.HTTPTimeout > time.Minute {
		out.HTTPTimeout = 10 * time.Second
	}
	if out.StateTTL <= 0 || out.StateTTL > 15*time.Minute {
		out.StateTTL = 5 * time.Minute
	}
	if out.ExchangeTTL <= 0 || out.ExchangeTTL > 5*time.Minute {
		out.ExchangeTTL = time.Minute
	}
	return out
}

func (s *Service) snapshot() (RuntimeConfig, *ProviderClient, func() time.Time) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg, s.provider, s.now
}

func isReady(cfg RuntimeConfig, p *ProviderClient) bool {
	if !cfg.Enabled || p == nil || cfg.Issuer == "" || cfg.ClientID == "" {
		return false
	}
	if cfg.TokenAuthMethod != "none" && cfg.ClientSecret == "" {
		return false
	}
	return true
}

// Options returns public OIDC capability metadata for the login page.
func (s *Service) Options() Options {
	cfg, p, _ := s.snapshot()
	if !isReady(cfg, p) {
		return Options{Enabled: false}
	}
	return Options{
		Enabled:      true,
		ProviderName: cfg.ProviderName,
		Issuer:       cfg.Issuer,
	}
}

// BindingCookieMaxAge returns the TTL (seconds) for the browser-binding cookie.
func (s *Service) BindingCookieMaxAge() int {
	cfg, _, _ := s.snapshot()
	return int((cfg.StateTTL + cfg.ExchangeTTL).Seconds())
}

// Probe tests Discovery and JWKS reachability using draftCfg (falling back to stored fields when blank).
func (s *Service) Probe(ctx context.Context, draft RuntimeConfig) ProbeReport {
	cur, _, nowFn := s.snapshot()
	merged := cur
	if strings.TrimSpace(draft.Issuer) != "" {
		merged.Issuer = strings.TrimSpace(draft.Issuer)
	}
	if strings.TrimSpace(draft.ClientID) != "" {
		merged.ClientID = strings.TrimSpace(draft.ClientID)
	}
	if strings.TrimSpace(draft.ClientSecret) != "" {
		merged.ClientSecret = strings.TrimSpace(draft.ClientSecret)
	}
	if strings.TrimSpace(draft.TokenAuthMethod) != "" {
		merged.TokenAuthMethod = strings.TrimSpace(draft.TokenAuthMethod)
	}
	s.mu.RLock()
	httpClient := s.httpClient
	s.mu.RUnlock()

	p, err := NewProviderClient(ProviderConfig{
		Issuer:          merged.Issuer,
		ClientID:        merged.ClientID,
		ClientSecret:    merged.ClientSecret,
		TokenAuthMethod: merged.TokenAuthMethod,
		HTTPTimeout:     merged.HTTPTimeout,
		HTTPClient:      httpClient,
		Now:             nowFn,
	})
	if err != nil {
		return ProbeReport{
			OK:     false,
			Issuer: merged.Issuer,
			Error:  err.Error(),
		}
	}
	return p.Probe(ctx)
}

// BeginLoginInput contains parameters to start an OIDC authorization_code + PKCE login.
type BeginLoginInput struct {
	RedirectURI     string
	ReturnTo        string
	ClientChallenge string
	BrowserBinding  string
}

// BeginAuthResult holds the provider authorization URL and browser binding token.
type BeginAuthResult struct {
	AuthorizationURL string
	BrowserBinding   string
	ReturnTo         string
	UserID           string
	Issuer           string
}

// BeginLogin starts an OIDC login transaction and returns the IdP authorization URL.
func (s *Service) BeginLogin(ctx context.Context, input BeginLoginInput) (BeginAuthResult, error) {
	cfg, p, nowFn := s.snapshot()
	if !cfg.Enabled {
		return BeginAuthResult{}, ErrDisabled
	}
	if !isReady(cfg, p) {
		return BeginAuthResult{}, ErrNotConfigured
	}
	returnTo, err := SanitizeReturnTo(input.ReturnTo)
	if err != nil {
		return BeginAuthResult{}, err
	}
	if err := ValidateClientChallenge(input.ClientChallenge); err != nil {
		return BeginAuthResult{}, err
	}
	redir, err := resolveEffectiveRedirectURI(cfg.RedirectURI, input.RedirectURI)
	if err != nil {
		return BeginAuthResult{}, err
	}
	return s.beginAuthorize(ctx, cfg, p, nowFn, PurposeLogin, input.BrowserBinding, input.ClientChallenge, "", redir, returnTo)
}

// PrepareBindInput carries the authenticated user, current local password for step-up confirmation, and browser PKCE challenge.
type PrepareBindInput struct {
	UserID          string
	CurrentPassword string
	ClientChallenge string
	ReturnTo        string
	RateKey         string
}

// PrepareBindResult returns a short-lived single-use ticket path to trigger the top-level bind redirect.
type PrepareBindResult struct {
	AuthorizePath string `json:"authorize_url"`
	ExpiresIn     int    `json:"expires_in"`
}

// PrepareBind verifies the user's current local password, ensures the user has no linked OIDC identity yet,
// and stores a short-lived single-use bind_init ticket bound to client_challenge.
func (s *Service) PrepareBind(ctx context.Context, input PrepareBindInput) (PrepareBindResult, error) {
	cfg, p, nowFn := s.snapshot()
	if !cfg.Enabled {
		return PrepareBindResult{}, ErrDisabled
	}
	if !isReady(cfg, p) {
		return PrepareBindResult{}, ErrNotConfigured
	}
	returnTo, err := SanitizeReturnTo(input.ReturnTo)
	if err != nil {
		return PrepareBindResult{}, err
	}
	if strings.TrimSpace(input.ClientChallenge) == "" {
		return PrepareBindResult{}, ErrInvalidChallenge
	}
	if err := ValidateClientChallenge(input.ClientChallenge); err != nil {
		return PrepareBindResult{}, err
	}
	if strings.TrimSpace(input.CurrentPassword) == "" {
		return PrepareBindResult{}, ErrInvalidCredentials
	}

	user, err := s.authSvc.VerifyUserPassword(ctx, input.UserID, input.CurrentPassword, input.RateKey)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrRateLimited):
			return PrepareBindResult{}, ErrRateLimited
		case errors.Is(err, auth.ErrInvalidCredentials):
			return PrepareBindResult{}, ErrInvalidCredentials
		case errors.Is(err, auth.ErrUserDisabled):
			return PrepareBindResult{}, ErrAccountDisabled
		case errors.Is(err, auth.ErrUserExpired):
			return PrepareBindResult{}, ErrAccountExpired
		default:
			return PrepareBindResult{}, err
		}
	}

	if _, err := s.store.GetOIDCIdentityByUserID(ctx, user.ID); err == nil {
		return PrepareBindResult{}, ErrUserAlreadyBound
	} else if !errors.Is(err, storage.ErrNotFound) {
		return PrepareBindResult{}, err
	}

	ticket, err := NewRandomToken(tokenByteLength)
	if err != nil {
		return PrepareBindResult{}, err
	}
	now := nowFn()
	if err := s.store.SaveOIDCTransaction(ctx, storage.OIDCAuthTransaction{
		StateHash:       HashSHA256Hex(ticket),
		Purpose:         PurposeBindInit,
		ClientChallenge: input.ClientChallenge,
		UserID:          user.ID,
		ReturnTo:        returnTo,
		ExpiresAt:       now.Add(bindInitTTL),
		CreatedAt:       now,
	}); err != nil {
		return PrepareBindResult{}, err
	}

	return PrepareBindResult{
		AuthorizePath: "/api/v1/auth/oidc/bind/authorize?ticket=" + url.QueryEscape(ticket),
		ExpiresIn:     int(bindInitTTL.Seconds()),
	}, nil
}

// BeginBindFromTicket consumes a single-use bind_init ticket and starts the OIDC authorization transaction.
func (s *Service) BeginBindFromTicket(ctx context.Context, ticket, redirectURI, browserBinding string) (BeginAuthResult, error) {
	cfg, p, nowFn := s.snapshot()
	if !cfg.Enabled {
		return BeginAuthResult{}, ErrDisabled
	}
	if !isReady(cfg, p) {
		return BeginAuthResult{}, ErrNotConfigured
	}
	if strings.TrimSpace(ticket) == "" {
		return BeginAuthResult{}, ErrTransactionNotFound
	}
	txRec, err := s.store.TakeOIDCTransaction(ctx, HashSHA256Hex(ticket))
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return BeginAuthResult{}, ErrTransactionNotFound
		}
		return BeginAuthResult{}, err
	}
	now := nowFn()
	if !txRec.ExpiresAt.After(now) {
		return BeginAuthResult{}, ErrTransactionExpired
	}
	if txRec.Purpose != PurposeBindInit || txRec.UserID == "" {
		return BeginAuthResult{}, ErrTransactionNotFound
	}

	user, err := s.store.GetUserByID(ctx, txRec.UserID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return BeginAuthResult{}, ErrAccountDisabled
		}
		return BeginAuthResult{}, err
	}
	if err := checkUserActive(user, now); err != nil {
		return BeginAuthResult{}, err
	}

	redir, err := resolveEffectiveRedirectURI(cfg.RedirectURI, redirectURI)
	if err != nil {
		return BeginAuthResult{}, err
	}
	return s.beginAuthorize(ctx, cfg, p, nowFn, PurposeBind, browserBinding, txRec.ClientChallenge, user.ID, redir, txRec.ReturnTo)
}

func (s *Service) beginAuthorize(
	ctx context.Context,
	cfg RuntimeConfig,
	p *ProviderClient,
	nowFn func() time.Time,
	purpose, browserBinding, clientChallenge, userID, redirectURI, returnTo string,
) (BeginAuthResult, error) {
	doc, err := p.Discovery(ctx)
	if err != nil {
		return BeginAuthResult{}, err
	}
	state, err := NewRandomToken(tokenByteLength)
	if err != nil {
		return BeginAuthResult{}, err
	}
	nonce, err := NewRandomToken(tokenByteLength)
	if err != nil {
		return BeginAuthResult{}, err
	}
	pkceVerifier, err := NewRandomToken(tokenByteLength)
	if err != nil {
		return BeginAuthResult{}, err
	}
	if browserBinding == "" {
		browserBinding, err = NewRandomToken(tokenByteLength)
		if err != nil {
			return BeginAuthResult{}, err
		}
	}
	verifierEnc, err := s.cipher.Encrypt(pkceVerifier)
	if err != nil {
		return BeginAuthResult{}, fmt.Errorf("encrypt pkce verifier: %w", err)
	}

	now := nowFn()
	if err := s.store.SaveOIDCTransaction(ctx, storage.OIDCAuthTransaction{
		StateHash:          HashSHA256Hex(state),
		Purpose:            purpose,
		BrowserBindingHash: HashSHA256Hex(browserBinding),
		ClientChallenge:    clientChallenge,
		NonceHash:          HashSHA256Hex(nonce),
		PKCEVerifierEnc:    verifierEnc,
		UserID:             userID,
		RedirectURI:        redirectURI,
		ReturnTo:           returnTo,
		ExpiresAt:          now.Add(cfg.StateTTL),
		CreatedAt:          now,
	}); err != nil {
		return BeginAuthResult{}, err
	}

	authURL, err := url.Parse(doc.AuthorizationEndpoint)
	if err != nil {
		return BeginAuthResult{}, fmt.Errorf("%w: parse authorization_endpoint: %w", ErrProviderUnavailable, err)
	}
	q := authURL.Query()
	q.Set("response_type", "code")
	q.Set("client_id", cfg.ClientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("scope", cfg.Scopes)
	q.Set("state", state)
	q.Set("nonce", nonce)
	q.Set("code_challenge", PKCES256Challenge(pkceVerifier))
	q.Set("code_challenge_method", "S256")
	authURL.RawQuery = q.Encode()

	return BeginAuthResult{
		AuthorizationURL: authURL.String(),
		BrowserBinding:   browserBinding,
		ReturnTo:         returnTo,
		UserID:           userID,
		Issuer:           cfg.Issuer,
	}, nil
}

// CallbackInput holds query parameters, browser binding cookie, and derived redirect URI at callback time.
type CallbackInput struct {
	Code                     string
	State                    string
	IssParam                 string
	ProviderError            string
	ProviderErrorDescription string
	BrowserBinding           string
	RequestRedirectURI       string
}

// CallbackResult describes a successful OIDC callback ready for SPA exchange or bind completion.
type CallbackResult struct {
	Purpose      string
	ExchangeCode string
	ReturnTo     string
	UserID       string
	Issuer       string
	Subject      string
}

// CallbackError wraps a callback failure together with transaction metadata for accurate redirection and audit logging.
type CallbackError struct {
	Err     error
	Purpose string
	UserID  string
	Issuer  string
	Subject string
}

func (e CallbackError) Error() string { return e.Err.Error() }
func (e CallbackError) Unwrap() error { return e.Err }

// HandleCallback validates state, browser binding cookie, issuer, authorization code, PKCE, and ID Token,
// issuing a short-lived one-time exchange code for SPA login or bind completion.
func (s *Service) HandleCallback(ctx context.Context, input CallbackInput) (CallbackResult, error) {
	cfg, p, nowFn := s.snapshot()
	if !cfg.Enabled {
		return CallbackResult{}, CallbackError{Err: ErrDisabled, Purpose: PurposeLogin, Issuer: cfg.Issuer}
	}
	if !isReady(cfg, p) {
		return CallbackResult{}, CallbackError{Err: ErrNotConfigured, Purpose: PurposeLogin, Issuer: cfg.Issuer}
	}
	if strings.TrimSpace(input.State) == "" {
		return CallbackResult{}, CallbackError{Err: ErrTransactionNotFound, Purpose: PurposeLogin, Issuer: cfg.Issuer}
	}

	txRec, err := s.store.TakeOIDCTransaction(ctx, HashSHA256Hex(input.State))
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return CallbackResult{}, CallbackError{Err: ErrTransactionNotFound, Purpose: PurposeLogin, Issuer: cfg.Issuer}
		}
		return CallbackResult{}, CallbackError{Err: err, Purpose: PurposeLogin, Issuer: cfg.Issuer}
	}
	if txRec.Purpose != PurposeLogin && txRec.Purpose != PurposeBind {
		return CallbackResult{}, CallbackError{Err: ErrTransactionNotFound, Purpose: PurposeLogin, Issuer: cfg.Issuer}
	}
	wrapErr := func(cause error, subject string) error {
		return CallbackError{
			Err:     cause,
			Purpose: txRec.Purpose,
			UserID:  txRec.UserID,
			Issuer:  cfg.Issuer,
			Subject: subject,
		}
	}

	now := nowFn()
	if !txRec.ExpiresAt.After(now) {
		return CallbackResult{}, wrapErr(ErrTransactionExpired, "")
	}
	if input.BrowserBinding == "" ||
		subtle.ConstantTimeCompare([]byte(HashSHA256Hex(input.BrowserBinding)), []byte(txRec.BrowserBindingHash)) != 1 {
		return CallbackResult{}, wrapErr(ErrBrowserMismatch, "")
	}
	if input.ProviderError != "" {
		return CallbackResult{}, wrapErr(fmt.Errorf("%w: %s", ErrProviderRejected, input.ProviderError), "")
	}

	expectedRedir, err := resolveEffectiveRedirectURI(cfg.RedirectURI, input.RequestRedirectURI)
	if err != nil || expectedRedir != txRec.RedirectURI {
		return CallbackResult{}, wrapErr(ErrTransactionNotFound, "")
	}

	doc, err := p.Discovery(ctx)
	if err != nil {
		return CallbackResult{}, wrapErr(err, "")
	}
	// RFC 9207 Mix-Up defense: verify iss query param whenever supplied or advertised by Discovery.
	if input.IssParam != "" || doc.AuthorizationResponseIssParamSupported {
		if strings.TrimRight(strings.TrimSpace(input.IssParam), "/") != cfg.Issuer {
			return CallbackResult{}, wrapErr(ErrProviderRejected, "")
		}
	}
	if strings.TrimSpace(input.Code) == "" {
		return CallbackResult{}, wrapErr(ErrProviderRejected, "")
	}

	pkceVerifier, err := s.cipher.Decrypt(txRec.PKCEVerifierEnc)
	if err != nil || pkceVerifier == "" {
		return CallbackResult{}, wrapErr(ErrTransactionNotFound, "")
	}

	claims, err := p.ExchangeCode(ctx, input.Code, txRec.RedirectURI, pkceVerifier, txRec.NonceHash)
	if err != nil {
		return CallbackResult{}, wrapErr(err, "")
	}

	if txRec.Purpose == PurposeBind {
		return s.completeBindCallback(ctx, cfg, now, txRec, claims, wrapErr)
	}
	return s.completeLoginCallback(ctx, cfg, now, txRec, claims, wrapErr)
}

func (s *Service) completeBindCallback(
	ctx context.Context,
	cfg RuntimeConfig,
	now time.Time,
	txRec *storage.OIDCAuthTransaction,
	claims IDTokenClaims,
	wrapErr func(error, string) error,
) (CallbackResult, error) {
	user, err := s.store.GetUserByID(ctx, txRec.UserID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return CallbackResult{}, wrapErr(ErrAccountDisabled, claims.Subject)
		}
		return CallbackResult{}, wrapErr(err, claims.Subject)
	}
	if err := checkUserActive(user, now); err != nil {
		return CallbackResult{}, wrapErr(err, claims.Subject)
	}

	// Pre-check conflict early for clearer UX (CompleteBind enforces atomically as well).
	if existing, err := s.store.FindOIDCIdentityBySubjectHash(ctx, IssuerSubjectHash(claims.Issuer, claims.Subject)); err == nil {
		if existing.UserID != user.ID {
			return CallbackResult{}, wrapErr(ErrIdentityAlreadyBound, claims.Subject)
		}
		return CallbackResult{}, wrapErr(ErrUserAlreadyBound, claims.Subject)
	} else if !errors.Is(err, storage.ErrNotFound) {
		return CallbackResult{}, wrapErr(err, claims.Subject)
	}

	bindCode, err := NewRandomToken(tokenByteLength)
	if err != nil {
		return CallbackResult{}, wrapErr(err, claims.Subject)
	}
	if err := s.store.SaveOIDCExchangeCode(ctx, storage.OIDCExchangeCode{
		CodeHash:           HashSHA256Hex(bindCode),
		Purpose:            PurposeBind,
		BrowserBindingHash: txRec.BrowserBindingHash,
		ClientChallenge:    txRec.ClientChallenge,
		UserID:             user.ID,
		Issuer:             claims.Issuer,
		Subject:            claims.Subject,
		DisplayName:        claims.DisplayName,
		PreferredUsername:  claims.PreferredUsername,
		DisplayEmail:       claims.Email,
		ReturnTo:           txRec.ReturnTo,
		ExpiresAt:          now.Add(cfg.ExchangeTTL),
		CreatedAt:          now,
	}); err != nil {
		return CallbackResult{}, wrapErr(err, claims.Subject)
	}

	return CallbackResult{
		Purpose:      PurposeBind,
		ExchangeCode: bindCode,
		ReturnTo:     txRec.ReturnTo,
		UserID:       user.ID,
		Issuer:       claims.Issuer,
		Subject:      claims.Subject,
	}, nil
}

func (s *Service) completeLoginCallback(
	ctx context.Context,
	cfg RuntimeConfig,
	now time.Time,
	txRec *storage.OIDCAuthTransaction,
	claims IDTokenClaims,
	wrapErr func(error, string) error,
) (CallbackResult, error) {
	// Strict 1:1 explicit binding lookup — never auto-create users or merge by email/username.
	identity, err := s.store.FindOIDCIdentityBySubjectHash(ctx, IssuerSubjectHash(claims.Issuer, claims.Subject))
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return CallbackResult{}, wrapErr(ErrIdentityUnbound, claims.Subject)
		}
		return CallbackResult{}, wrapErr(err, claims.Subject)
	}

	user, err := s.store.GetUserByID(ctx, identity.UserID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return CallbackResult{}, wrapErr(ErrAccountDisabled, claims.Subject)
		}
		return CallbackResult{}, wrapErr(err, claims.Subject)
	}
	if err := checkUserActive(user, now); err != nil {
		return CallbackResult{}, CallbackError{
			Err:     err,
			Purpose: PurposeLogin,
			UserID:  user.ID,
			Issuer:  claims.Issuer,
			Subject: claims.Subject,
		}
	}

	exchangeCode, err := NewRandomToken(tokenByteLength)
	if err != nil {
		return CallbackResult{}, wrapErr(err, claims.Subject)
	}
	if err := s.store.SaveOIDCExchangeCode(ctx, storage.OIDCExchangeCode{
		CodeHash:           HashSHA256Hex(exchangeCode),
		Purpose:            PurposeLogin,
		BrowserBindingHash: txRec.BrowserBindingHash,
		ClientChallenge:    txRec.ClientChallenge,
		UserID:             user.ID,
		Issuer:             claims.Issuer,
		Subject:            claims.Subject,
		DisplayName:        claims.DisplayName,
		PreferredUsername:  claims.PreferredUsername,
		DisplayEmail:       claims.Email,
		OIDCSessionKey:     SessionKey(claims.Issuer, claims.SessionID),
		ReturnTo:           txRec.ReturnTo,
		ExpiresAt:          now.Add(cfg.ExchangeTTL),
		CreatedAt:          now,
	}); err != nil {
		return CallbackResult{}, wrapErr(err, claims.Subject)
	}

	return CallbackResult{
		Purpose:      PurposeLogin,
		ExchangeCode: exchangeCode,
		ReturnTo:     txRec.ReturnTo,
		UserID:       user.ID,
		Issuer:       claims.Issuer,
		Subject:      claims.Subject,
	}, nil
}

// ExchangeInput holds the one-time exchange code and browser proof presented by the SPA.
type ExchangeInput struct {
	Code           string
	ClientVerifier string
	BrowserBinding string
}

// ExchangeResult contains the newly minted Relay web session token and user.
type ExchangeResult struct {
	User     *storage.User
	Token    string
	Issuer   string
	Subject  string
	ReturnTo string
}

// ExchangeLogin consumes a one-time login exchange code and issues a Relay web session token
// linked to the upstream OIDC session key for selective Back-Channel Logout.
func (s *Service) ExchangeLogin(ctx context.Context, input ExchangeInput) (ExchangeResult, error) {
	cfg, p, nowFn := s.snapshot()
	if !cfg.Enabled {
		return ExchangeResult{}, ErrDisabled
	}
	if !isReady(cfg, p) {
		return ExchangeResult{}, ErrNotConfigured
	}
	if strings.TrimSpace(input.Code) == "" {
		return ExchangeResult{}, ErrExchangeNotFound
	}

	ex, err := s.store.TakeOIDCExchangeCode(ctx, HashSHA256Hex(input.Code))
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return ExchangeResult{}, ErrExchangeNotFound
		}
		return ExchangeResult{}, err
	}
	now := nowFn()
	if !ex.ExpiresAt.After(now) {
		return ExchangeResult{}, ErrExchangeExpired
	}
	if ex.Purpose != PurposeLogin {
		return ExchangeResult{}, ErrExchangeNotFound
	}
	if input.BrowserBinding == "" ||
		subtle.ConstantTimeCompare([]byte(HashSHA256Hex(input.BrowserBinding)), []byte(ex.BrowserBindingHash)) != 1 {
		return ExchangeResult{}, ErrBrowserMismatch
	}
	if ex.ClientChallenge != "" && !VerifyPKCEChallenge(input.ClientVerifier, ex.ClientChallenge) {
		return ExchangeResult{}, ErrBrowserMismatch
	}

	identity, err := s.store.FindOIDCIdentityBySubjectHash(ctx, IssuerSubjectHash(ex.Issuer, ex.Subject))
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return ExchangeResult{}, ErrIdentityUnbound
		}
		return ExchangeResult{}, err
	}
	if identity.UserID != ex.UserID {
		return ExchangeResult{}, ErrIdentityUnbound
	}

	user, err := s.store.GetUserByID(ctx, identity.UserID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return ExchangeResult{}, ErrAccountDisabled
		}
		return ExchangeResult{}, err
	}
	if err := checkUserActive(user, now); err != nil {
		return ExchangeResult{}, err
	}

	_ = s.store.TouchOIDCIdentityLastUsed(ctx, identity.ID, ex.DisplayName, ex.PreferredUsername, ex.DisplayEmail, now)

	rawToken, _, err := s.authSvc.IssueWebTokenWithOIDCSession(ctx, user.ID, "oidc-web-login", ex.OIDCSessionKey)
	if err != nil {
		return ExchangeResult{}, fmt.Errorf("issue oidc web token: %w", err)
	}

	return ExchangeResult{
		User:     user,
		Token:    rawToken,
		Issuer:   ex.Issuer,
		Subject:  ex.Subject,
		ReturnTo: ex.ReturnTo,
	}, nil
}

// CompleteBindInput holds the authenticated user's single-use bind exchange code and browser proof.
type CompleteBindInput struct {
	UserID         string
	Code           string
	ClientVerifier string
	BrowserBinding string
}

// CompleteBind verifies the initiating user, browser cookie, and tab PKCE verifier before persisting the 1:1 link.
func (s *Service) CompleteBind(ctx context.Context, input CompleteBindInput) (*storage.UserOIDCIdentity, error) {
	cfg, p, nowFn := s.snapshot()
	if !cfg.Enabled {
		return nil, ErrDisabled
	}
	if !isReady(cfg, p) {
		return nil, ErrNotConfigured
	}
	if strings.TrimSpace(input.Code) == "" {
		return nil, ErrExchangeNotFound
	}

	ex, err := s.store.TakeOIDCExchangeCode(ctx, HashSHA256Hex(input.Code))
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, ErrExchangeNotFound
		}
		return nil, err
	}
	now := nowFn()
	if !ex.ExpiresAt.After(now) {
		return nil, ErrExchangeExpired
	}
	if ex.Purpose != PurposeBind {
		return nil, ErrExchangeNotFound
	}
	if ex.UserID != input.UserID {
		return nil, ErrBrowserMismatch
	}
	if ex.ClientChallenge == "" || !VerifyPKCEChallenge(input.ClientVerifier, ex.ClientChallenge) {
		return nil, ErrBrowserMismatch
	}
	if input.BrowserBinding == "" ||
		subtle.ConstantTimeCompare([]byte(HashSHA256Hex(input.BrowserBinding)), []byte(ex.BrowserBindingHash)) != 1 {
		return nil, ErrBrowserMismatch
	}

	user, err := s.store.GetUserByID(ctx, input.UserID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, ErrAccountDisabled
		}
		return nil, err
	}
	if err := checkUserActive(user, now); err != nil {
		return nil, err
	}

	rec := &storage.UserOIDCIdentity{
		UserID:            user.ID,
		Issuer:            ex.Issuer,
		Subject:           ex.Subject,
		IssuerSubjectHash: IssuerSubjectHash(ex.Issuer, ex.Subject),
		DisplayName:       ex.DisplayName,
		PreferredUsername: ex.PreferredUsername,
		DisplayEmail:      ex.DisplayEmail,
	}
	if err := s.store.BindOIDCIdentity(ctx, rec); err != nil {
		if errors.Is(err, storage.ErrOIDCUserAlreadyBound) {
			return nil, ErrUserAlreadyBound
		}
		if errors.Is(err, storage.ErrOIDCIdentityConflict) {
			return nil, ErrIdentityAlreadyBound
		}
		return nil, err
	}
	return rec, nil
}

// BackchannelLogoutResult reports how many OIDC web tokens were revoked by a back-channel logout notification.
type BackchannelLogoutResult struct {
	Issuer        string
	Subject       string
	SessionID     string
	RevokedTokens int64
}

// BackchannelLogout verifies a signed OIDC Back-Channel Logout token and revokes ONLY matching OIDC web tokens.
// Emby client tokens and password-issued web sessions remain unaffected.
func (s *Service) BackchannelLogout(ctx context.Context, rawLogoutToken string) (BackchannelLogoutResult, error) {
	cfg, p, _ := s.snapshot()
	if !cfg.Enabled {
		return BackchannelLogoutResult{}, ErrDisabled
	}
	if !isReady(cfg, p) {
		return BackchannelLogoutResult{}, ErrNotConfigured
	}

	claims, err := p.VerifyLogoutToken(ctx, rawLogoutToken)
	if err != nil {
		return BackchannelLogoutResult{}, err
	}

	res := BackchannelLogoutResult{
		Issuer:    claims.Issuer,
		Subject:   claims.Subject,
		SessionID: claims.SessionID,
	}

	if claims.SessionID != "" {
		revoked, err := s.store.RevokeWebTokensByOIDCSession(ctx, SessionKey(claims.Issuer, claims.SessionID))
		if err != nil {
			return res, err
		}
		res.RevokedTokens = revoked
		return res, nil
	}

	if claims.Subject != "" {
		ident, err := s.store.FindOIDCIdentityBySubjectHash(ctx, IssuerSubjectHash(claims.Issuer, claims.Subject))
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				// Per OIDC Back-Channel Logout 1.0, unknown/already-unlinked subject succeeds idempotently.
				return res, nil
			}
			return res, err
		}
		revoked, err := s.store.RevokeUserOIDCWebTokens(ctx, ident.UserID)
		if err != nil {
			return res, err
		}
		res.RevokedTokens = revoked
	}
	return res, nil
}

// GetUserIdentity fetches the linked OIDC identity for userID (nil if not bound).
func (s *Service) GetUserIdentity(ctx context.Context, userID string) (*storage.UserOIDCIdentity, error) {
	rec, err := s.store.GetOIDCIdentityByUserID(ctx, userID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return rec, nil
}

// UnbindUserIdentity deletes the linked OIDC identity for userID.
// When revokeOIDCSessions is true (e.g., admin-initiated unbind), all OIDC web tokens for that user are also revoked.
func (s *Service) UnbindUserIdentity(ctx context.Context, userID, identityID string, revokeOIDCSessions bool) (*storage.UserOIDCIdentity, int64, error) {
	deleted, err := s.store.DeleteOIDCIdentityForUser(ctx, userID, identityID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, 0, ErrIdentityNotFound
		}
		return nil, 0, err
	}
	var revoked int64
	if revokeOIDCSessions {
		revoked, err = s.store.RevokeUserOIDCWebTokens(ctx, userID)
		if err != nil {
			return deleted, 0, err
		}
	}
	return deleted, revoked, nil
}

func resolveEffectiveRedirectURI(configuredOverride, requestDerived string) (string, error) {
	if strings.TrimSpace(configuredOverride) != "" {
		return ValidateRedirectURI(configuredOverride)
	}
	if strings.TrimSpace(requestDerived) == "" {
		return "", fmt.Errorf("%w: unable to determine redirect_uri; configure server.public_url or oidc.redirect_uri", ErrInvalidConfig)
	}
	return ValidateRedirectURI(requestDerived)
}

func checkUserActive(u *storage.User, now time.Time) error {
	if u == nil || !u.Enabled {
		return ErrAccountDisabled
	}
	if u.ExpiresAt != nil && !u.ExpiresAt.After(now) {
		return ErrAccountExpired
	}
	return nil
}
