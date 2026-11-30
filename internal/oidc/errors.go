package oidc

import "errors"

var (
	ErrDisabled             = errors.New("oidc login is not enabled")
	ErrNotConfigured        = errors.New("oidc provider configuration is incomplete")
	ErrInvalidConfig        = errors.New("invalid oidc configuration")
	ErrProviderUnavailable  = errors.New("oidc provider is unavailable")
	ErrProviderRejected     = errors.New("oidc provider rejected the request")
	ErrInvalidIDToken       = errors.New("invalid oidc id_token")
	ErrInvalidLogoutToken   = errors.New("invalid oidc logout_token")
	ErrTransactionNotFound  = errors.New("oidc transaction not found or already consumed")
	ErrTransactionExpired   = errors.New("oidc transaction expired")
	ErrExchangeNotFound     = errors.New("oidc exchange code not found or already consumed")
	ErrExchangeExpired      = errors.New("oidc exchange code expired")
	ErrBrowserMismatch      = errors.New("oidc browser binding verification failed")
	ErrInvalidChallenge     = errors.New("invalid client PKCE challenge")
	ErrInvalidReturnTo      = errors.New("invalid return_to path")
	ErrInvalidCredentials   = errors.New("invalid current password")
	ErrRateLimited          = errors.New("too many password verification attempts")
	ErrAccountDisabled      = errors.New("user account is disabled")
	ErrAccountExpired       = errors.New("user account has expired")
	ErrIdentityUnbound      = errors.New("oidc identity is not bound to any local user")
	ErrIdentityAlreadyBound = errors.New("oidc identity is already linked to another user")
	ErrUserAlreadyBound     = errors.New("user already has a linked oidc identity")
	ErrIdentityNotFound     = errors.New("linked oidc identity not found")
)

// FailureReason maps domain errors to concise machine-readable reason codes safe for redirect query strings.
func FailureReason(err error) string {
	switch {
	case errors.Is(err, ErrDisabled):
		return "oidc_disabled"
	case errors.Is(err, ErrNotConfigured):
		return "not_configured"
	case errors.Is(err, ErrIdentityUnbound):
		return "unbound"
	case errors.Is(err, ErrIdentityAlreadyBound):
		return "identity_in_use"
	case errors.Is(err, ErrUserAlreadyBound):
		return "user_already_bound"
	case errors.Is(err, ErrAccountDisabled):
		return "account_disabled"
	case errors.Is(err, ErrAccountExpired):
		return "account_expired"
	case errors.Is(err, ErrInvalidCredentials):
		return "invalid_password"
	case errors.Is(err, ErrRateLimited):
		return "rate_limited"
	case errors.Is(err, ErrBrowserMismatch):
		return "browser_mismatch"
	case errors.Is(err, ErrTransactionExpired), errors.Is(err, ErrExchangeExpired):
		return "expired"
	case errors.Is(err, ErrTransactionNotFound), errors.Is(err, ErrExchangeNotFound):
		return "invalid_state"
	case errors.Is(err, ErrProviderRejected):
		return "provider_rejected"
	case errors.Is(err, ErrInvalidIDToken):
		return "invalid_id_token"
	case errors.Is(err, ErrProviderUnavailable):
		return "provider_unavailable"
	case errors.Is(err, ErrInvalidReturnTo):
		return "invalid_return_to"
	case errors.Is(err, ErrInvalidChallenge):
		return "invalid_challenge"
	case errors.Is(err, ErrIdentityNotFound):
		return "not_found"
	default:
		return "oidc_failed"
	}
}
