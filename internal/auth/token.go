package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
)

const (
	opaqueTokenBytes = 32
	csrfDomainPrefix = "relay-csrf-v1:"
)

// GenerateToken generates a 32-byte cryptographically random opaque token encoded
// as 64 lowercase hex characters along with its SHA-256 hex digest for storage.
func GenerateToken() (raw string, hash string, err error) {
	buf := make([]byte, opaqueTokenBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", "", fmt.Errorf("generate random token: %w", err)
	}
	raw = hex.EncodeToString(buf)
	return raw, HashToken(raw), nil
}

// HashToken returns the lowercase hex-encoded SHA-256 digest of a raw opaque token.
func HashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// CSRFToken deterministically derives a CSRF token from a raw session token.
func CSRFToken(rawToken string) string {
	sum := sha256.Sum256([]byte(csrfDomainPrefix + rawToken))
	return hex.EncodeToString(sum[:])
}

// VerifyCSRF validates a provided CSRF token against rawToken in constant time.
func VerifyCSRF(rawToken, provided string) bool {
	if rawToken == "" || provided == "" {
		return false
	}
	expected := CSRFToken(rawToken)
	return subtle.ConstantTimeCompare([]byte(expected), []byte(provided)) == 1
}
