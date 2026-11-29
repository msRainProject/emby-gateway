package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

var (
	ErrInvalidCredentials = errors.New("invalid credentials")
	ErrUserDisabled       = errors.New("user disabled")
	ErrUserExpired        = errors.New("user expired")
	ErrRateLimited        = errors.New("too many authentication attempts")
	ErrInvalidSetupToken  = errors.New("invalid setup token")
	ErrSetupAlreadyDone   = errors.New("initial setup already completed")
	ErrWeakPassword       = errors.New("password does not meet minimum strength requirements")
	ErrInvalidToken       = errors.New("invalid or expired token")
)

const (
	argon2Memory  uint32 = 64 * 1024 // 65536 KiB (64 MiB)
	argon2Time    uint32 = 3
	argon2Threads uint8  = 2
	argon2SaltLen        = 16
	argon2KeyLen  uint32 = 32

	argon2MaxMemory  uint64 = 1024 * 1024 // 1 GiB upper sanity bound
	argon2MaxTime    uint64 = 100
	argon2MaxThreads uint64 = 255

	minAdminPasswordLen = 10
	minUserPasswordLen  = 8
)

// HashPassword hashes password with Argon2id and returns a PHC-formatted string:
// $argon2id$v=19$m=65536,t=3,p=2$<b64salt>$<b64hash>
func HashPassword(password string) (string, error) {
	salt := make([]byte, argon2SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate argon2id salt: %w", err)
	}
	hash := argon2.IDKey([]byte(password), salt, argon2Time, argon2Memory, argon2Threads, argon2KeyLen)
	b64Salt := base64.RawStdEncoding.EncodeToString(salt)
	b64Hash := base64.RawStdEncoding.EncodeToString(hash)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, argon2Memory, argon2Time, argon2Threads, b64Salt, b64Hash), nil
}

// VerifyPassword verifies a plaintext password against a PHC-formatted Argon2id hash
// using constant-time comparison.
func VerifyPassword(password, encoded string) (bool, error) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" {
		return false, errors.New("invalid argon2id hash format")
	}
	if parts[1] != "argon2id" {
		return false, fmt.Errorf("unsupported password hash algorithm %q", parts[1])
	}

	if !strings.HasPrefix(parts[2], "v=") {
		return false, errors.New("missing argon2id version")
	}
	version, err := strconv.Atoi(strings.TrimPrefix(parts[2], "v="))
	if err != nil || version != argon2.Version {
		return false, fmt.Errorf("unsupported argon2id version %q", parts[2])
	}

	memory, timeCost, threads, err := parseArgon2Params(parts[3])
	if err != nil {
		return false, err
	}

	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(salt) < 8 {
		return false, errors.New("invalid argon2id salt")
	}
	expectedHash, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(expectedHash) < 16 {
		return false, errors.New("invalid argon2id digest")
	}

	derived := argon2.IDKey([]byte(password), salt, timeCost, memory, threads, uint32(len(expectedHash)))
	return subtle.ConstantTimeCompare(derived, expectedHash) == 1, nil
}

func parseArgon2Params(raw string) (memory uint32, timeCost uint32, threads uint8, err error) {
	fields := strings.Split(raw, ",")
	if len(fields) != 3 {
		return 0, 0, 0, errors.New("invalid argon2id parameter list")
	}

	var (
		hasM, hasT, hasP bool
		mVal, tVal, pVal uint64
	)
	for _, field := range fields {
		k, v, ok := strings.Cut(field, "=")
		if !ok {
			return 0, 0, 0, errors.New("malformed argon2id parameter")
		}
		parsed, parseErr := strconv.ParseUint(v, 10, 64)
		if parseErr != nil {
			return 0, 0, 0, fmt.Errorf("invalid argon2id parameter %q", k)
		}
		switch k {
		case "m":
			if hasM {
				return 0, 0, 0, errors.New("duplicate argon2id memory parameter")
			}
			mVal, hasM = parsed, true
		case "t":
			if hasT {
				return 0, 0, 0, errors.New("duplicate argon2id time parameter")
			}
			tVal, hasT = parsed, true
		case "p":
			if hasP {
				return 0, 0, 0, errors.New("duplicate argon2id threads parameter")
			}
			pVal, hasP = parsed, true
		default:
			return 0, 0, 0, fmt.Errorf("unknown argon2id parameter %q", k)
		}
	}

	if !hasM || !hasT || !hasP {
		return 0, 0, 0, errors.New("incomplete argon2id parameters")
	}
	if mVal < 8 || mVal > argon2MaxMemory {
		return 0, 0, 0, errors.New("argon2id memory parameter out of bounds")
	}
	if tVal < 1 || tVal > argon2MaxTime {
		return 0, 0, 0, errors.New("argon2id time parameter out of bounds")
	}
	if pVal < 1 || pVal > argon2MaxThreads {
		return 0, 0, 0, errors.New("argon2id threads parameter out of bounds")
	}

	return uint32(mVal), uint32(tVal), uint8(pVal), nil
}

// ValidatePasswordStrength enforces Relay minimum password lengths
// (>= 10 characters for admins, >= 8 characters for regular users).
func ValidatePasswordStrength(password string, isAdmin bool) error {
	minLen := minUserPasswordLen
	role := "user"
	if isAdmin {
		minLen = minAdminPasswordLen
		role = "admin"
	}
	if strings.TrimSpace(password) == "" {
		return fmt.Errorf("%w: %s password must not be blank", ErrWeakPassword, role)
	}
	if utf8.RuneCountInString(password) < minLen {
		return fmt.Errorf("%w: %s password must be at least %d characters", ErrWeakPassword, role, minLen)
	}
	return nil
}
