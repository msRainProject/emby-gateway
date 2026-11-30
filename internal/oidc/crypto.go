package oidc

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"
)

const (
	// CallbackPath is the canonical Relay HTTP path registered with the OIDC Provider.
	CallbackPath = "/api/v1/auth/oidc/callback"
	// BackchannelLogoutPath is the canonical Relay HTTP path for OIDC Back-Channel Logout 1.0 notifications.
	BackchannelLogoutPath = "/api/v1/auth/oidc/backchannel-logout"
)

// NewRandomToken generates a cryptographically random URL-safe unpadded base64 string.
func NewRandomToken(numBytes int) (string, error) {
	if numBytes <= 0 {
		numBytes = 32
	}
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("read randomness: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// HashSHA256Hex returns the lowercase hex SHA-256 digest of value.
func HashSHA256Hex(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// IssuerSubjectHash returns an unambiguous, collision-free SHA-256 hex digest of (issuer, subject).
func IssuerSubjectHash(issuer, subject string) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%d:%s|%d:%s", len(issuer), issuer, len(subject), subject)
	return hex.EncodeToString(h.Sum(nil))
}

// SessionKey derives a fixed-length opaque lookup key for (issuer, sid) back-channel logout correlation.
func SessionKey(issuer, sid string) string {
	if strings.TrimSpace(issuer) == "" || strings.TrimSpace(sid) == "" {
		return ""
	}
	return HashSHA256Hex(issuer + "\x00" + sid)
}

// PKCES256Challenge computes the RFC 7636 S256 code_challenge for verifier.
func PKCES256Challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// VerifyPKCEChallenge compares verifier against challenge in constant time.
func VerifyPKCEChallenge(verifier, challenge string) bool {
	if verifier == "" || challenge == "" {
		return false
	}
	computed := PKCES256Challenge(verifier)
	return subtle.ConstantTimeCompare([]byte(computed), []byte(challenge)) == 1
}

// ValidateClientChallenge ensures challenge (when non-empty) is an unpadded base64url SHA-256 digest.
func ValidateClientChallenge(challenge string) error {
	if challenge == "" {
		return nil
	}
	decoded, err := base64.RawURLEncoding.DecodeString(challenge)
	if err != nil || len(decoded) != sha256.Size {
		return ErrInvalidChallenge
	}
	return nil
}

// IsLoopbackHost reports whether host refers to local loopback (localhost, 127.0.0.1, or ::1).
func IsLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	h = strings.TrimPrefix(h, "[")
	h = strings.TrimSuffix(h, "]")
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

// NormalizeIssuer validates and normalizes an OIDC Issuer URL.
// HTTPS is required for all non-loopback hosts; credentials, queries, and fragments are forbidden.
func NormalizeIssuer(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: issuer is required", ErrInvalidConfig)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme == "" || parsed.Hostname() == "" {
		return "", fmt.Errorf("%w: issuer must be an absolute URL", ErrInvalidConfig)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "https" && !(scheme == "http" && IsLoopbackHost(parsed.Hostname())) {
		return "", fmt.Errorf("%w: issuer must use https (http is only allowed for localhost/loopback)", ErrInvalidConfig)
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("%w: issuer must not include credentials, query, or fragment", ErrInvalidConfig)
	}
	parsed.Scheme = scheme
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	return strings.TrimRight(parsed.String(), "/"), nil
}

// ValidateRedirectURI validates an explicit OIDC redirect URI override.
// When non-empty, its path must match CallbackPath and non-loopback hosts must use HTTPS.
func ValidateRedirectURI(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme == "" || parsed.Hostname() == "" {
		return "", fmt.Errorf("%w: redirect_uri must be an absolute URL", ErrInvalidConfig)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "https" && !(scheme == "http" && IsLoopbackHost(parsed.Hostname())) {
		return "", fmt.Errorf("%w: redirect_uri must use https outside localhost/loopback", ErrInvalidConfig)
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("%w: redirect_uri must not include credentials, query, or fragment", ErrInvalidConfig)
	}
	if parsed.Path != CallbackPath {
		return "", fmt.Errorf("%w: redirect_uri path must be %s", ErrInvalidConfig, CallbackPath)
	}
	parsed.Scheme = scheme
	return parsed.String(), nil
}

// ValidateTokenAuthMethod checks and normalizes token_auth_method.
func ValidateTokenAuthMethod(raw string) (string, error) {
	m := strings.ToLower(strings.TrimSpace(raw))
	if m == "" {
		return "client_secret_basic", nil
	}
	switch m {
	case "client_secret_basic", "client_secret_post", "none":
		return m, nil
	default:
		return "", fmt.Errorf("%w: token_auth_method must be client_secret_basic, client_secret_post, or none", ErrInvalidConfig)
	}
}

// NormalizeScopes validates and normalizes an OIDC scope string, ensuring "openid" is included.
func NormalizeScopes(raw string) (string, error) {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) == 0 {
		return "openid profile email", nil
	}
	seen := make(map[string]struct{}, len(fields))
	out := make([]string, 0, len(fields))
	hasOpenID := false
	for _, f := range fields {
		if f == "openid" {
			hasOpenID = true
		}
		if _, dup := seen[f]; dup {
			continue
		}
		seen[f] = struct{}{}
		out = append(out, f)
	}
	if !hasOpenID {
		return "", fmt.Errorf("%w: scopes must include openid", ErrInvalidConfig)
	}
	return strings.Join(out, " "), nil
}

// SanitizeReturnTo enforces same-origin relative SPA paths to prevent open redirects.
func SanitizeReturnTo(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if len(trimmed) > 256 || !strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "//") ||
		strings.ContainsAny(trimmed, "\\\r\n") {
		return "", ErrInvalidReturnTo
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.IsAbs() || parsed.Host != "" {
		return "", ErrInvalidReturnTo
	}
	if parsed.Path != "/" && !strings.HasPrefix(parsed.Path, "/admin") && !strings.HasPrefix(parsed.Path, "/account") {
		return "", ErrInvalidReturnTo
	}
	return trimmed, nil
}
