package device

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"relay/internal/storage"
)

const (
	defaultDeviceName    = "Unknown Device"
	defaultClientName    = "Emby Client"
	defaultClientVersion = "1.0.0"

	maxIDLen        = 256
	maxNameLen      = 128
	maxPrefixLen    = 64
	maxVersionLen   = 64
	maxUserAgentLen = 512
	maxIPLen        = 128
	maxErrorLen     = 1024

	StatusPending      = "pending"
	StatusAuthorized   = "authorized"
	StatusUnauthorized = "unauthorized"
	StatusRevoked      = "revoked"
)

var (
	ErrDeviceBlocked      = errors.New("device is blocked")
	ErrDeviceUnauthorized = errors.New("device is not authorized on upstream")
)

// ClientContext captures client-reported device identity and network context from an inbound Emby request.
type ClientContext struct {
	ClientDeviceID string
	DeviceName     string
	ClientName     string
	ClientVersion  string
	UserAgent      string
	RealIP         string
	InboundIP      string
}

type clientIdentityConfig struct {
	ClientNamePrefix           string `json:"client_name_prefix"`
	AllowDeviceNamePassthrough *bool  `json:"allow_device_name_passthrough"`
}

// Manager manages local user devices and deterministic per-(user, device, upstream_account)
// upstream device identities without collapsing downstream devices or sharing identities across users.
type Manager struct {
	store *storage.Store
}

func NewManager(store *storage.Store) *Manager {
	return &Manager{store: store}
}

// RegisterOrUpdate registers or refreshes a local user's client device in the devices table.
// Missing DeviceName/ClientName/ClientDeviceID values are sanitized with safe defaults,
// and blocked devices are rejected with ErrDeviceBlocked.
func (m *Manager) RegisterOrUpdate(ctx context.Context, userID string, cc ClientContext) (*storage.Device, error) {
	if m == nil || m.store == nil {
		return nil, errors.New("device manager store is not configured")
	}
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, errors.New("user id is required")
	}

	rawDeviceName := sanitizeText(cc.DeviceName, maxNameLen)
	rawClientName := sanitizeText(cc.ClientName, maxNameLen)
	clientVersion := sanitizeText(cc.ClientVersion, maxVersionLen)
	userAgent := sanitizeText(cc.UserAgent, maxUserAgentLen)
	realIP := sanitizeText(cc.RealIP, maxIPLen)
	inboundIP := sanitizeText(cc.InboundIP, maxIPLen)

	clientDeviceID := sanitizeText(cc.ClientDeviceID, maxIDLen)
	if clientDeviceID == "" {
		fallbackClient := rawClientName
		if fallbackClient == "" {
			fallbackClient = defaultClientName
		}
		fallbackDevice := rawDeviceName
		if fallbackDevice == "" {
			fallbackDevice = defaultDeviceName
		}
		clientDeviceID = fallbackClientDeviceID(fallbackClient, fallbackDevice, userAgent)
	}

	existing, err := m.findExistingDevice(ctx, userID, clientDeviceID)
	if err != nil {
		return nil, err
	}
	if existing != nil && existing.IsBlocked {
		return nil, ErrDeviceBlocked
	}

	deviceName := rawDeviceName
	clientName := rawClientName
	if existing == nil {
		if deviceName == "" {
			deviceName = defaultDeviceName
		}
		if clientName == "" {
			clientName = defaultClientName
		}
	} else {
		// Preserve previously known names when a follow-up request omits them.
		if deviceName == "" && existing.DeviceName == "" {
			deviceName = defaultDeviceName
		}
		if clientName == "" && existing.ClientName == "" {
			clientName = defaultClientName
		}
	}

	dev, err := m.store.UpsertDevice(ctx, &storage.Device{
		UserID:         userID,
		ClientDeviceID: clientDeviceID,
		DeviceName:     deviceName,
		ClientName:     clientName,
		ClientVersion:  clientVersion,
		UserAgent:      userAgent,
		LastRealIP:     realIP,
		LastInboundIP:  inboundIP,
	})
	if err != nil {
		return nil, err
	}
	if dev.IsBlocked {
		return nil, ErrDeviceBlocked
	}
	return dev, nil
}

// EnsureUpstreamIdentity resolves or creates the deterministic upstream device authorization
// row for (dev, up, acc). If a row already exists (including with status "revoked"), it is
// returned intact so callers can enforce authorization policy.
func (m *Manager) EnsureUpstreamIdentity(ctx context.Context, dev *storage.Device, up *storage.Upstream, acc *storage.UpstreamAccount) (*storage.DeviceAuthorization, error) {
	if err := m.validateIdentityInputs(dev, up, acc); err != nil {
		return nil, err
	}
	if dev.IsBlocked {
		return nil, ErrDeviceBlocked
	}
	if storedDev, err := m.store.GetDeviceByID(ctx, dev.ID); err == nil && storedDev.IsBlocked {
		return nil, ErrDeviceBlocked
	}
	if acc.OwnerUserID != nil && strings.TrimSpace(*acc.OwnerUserID) != "" &&
		acc.AuthMode != "authorized_shared" && strings.TrimSpace(*acc.OwnerUserID) != dev.UserID {
		return nil, fmt.Errorf("upstream account belongs to another user: %w", ErrDeviceUnauthorized)
	}

	existing, err := m.findExistingAuthorization(ctx, dev.ID, acc.ID)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		return existing, nil
	}

	da := buildDeviceAuthorization(dev, up, acc)
	// Leave Status empty so concurrent upserts default new rows to "pending"
	// without overwriting a concurrently recorded "authorized" or "revoked" status.
	da.Status = ""
	return m.store.UpsertDeviceAuthorization(ctx, da)
}

// RecordAuthOutcome updates the upstream device authorization status ("pending",
// "authorized", "unauthorized", or "revoked") along with verification timestamp and error details.
func (m *Manager) RecordAuthOutcome(ctx context.Context, dev *storage.Device, up *storage.Upstream, acc *storage.UpstreamAccount, status, lastError string) (*storage.DeviceAuthorization, error) {
	if err := m.validateIdentityInputs(dev, up, acc); err != nil {
		return nil, err
	}
	status = strings.TrimSpace(status)
	switch status {
	case StatusPending, StatusAuthorized, StatusUnauthorized, StatusRevoked:
	default:
		return nil, fmt.Errorf("invalid device authorization status %q", status)
	}

	now := time.Now().UTC()
	da := buildDeviceAuthorization(dev, up, acc)
	da.Status = status
	da.LastVerifiedAt = &now
	da.LastError = sanitizeText(lastError, maxErrorLen)
	return m.store.UpsertDeviceAuthorization(ctx, da)
}

// DeterministicUpstreamDeviceID derives a stable, per-(user, clientDevice, upstreamAccount)
// upstream device identifier using SHA-256 with length-prefixed framing ("relay-" + hex[:24]).
func DeterministicUpstreamDeviceID(userID, clientDeviceID, upstreamAccountID string) string {
	h := sha256.New()
	_, _ = h.Write([]byte("relay-upstream-device-v1|"))
	writeLenPrefixed(h, strings.TrimSpace(userID))
	writeLenPrefixed(h, strings.TrimSpace(clientDeviceID))
	writeLenPrefixed(h, strings.TrimSpace(upstreamAccountID))
	sum := hex.EncodeToString(h.Sum(nil))
	return "relay-" + sum[:24]
}

func (m *Manager) validateIdentityInputs(dev *storage.Device, up *storage.Upstream, acc *storage.UpstreamAccount) error {
	if m == nil || m.store == nil {
		return errors.New("device manager store is not configured")
	}
	if dev == nil {
		return errors.New("device is required")
	}
	if up == nil {
		return errors.New("upstream is required")
	}
	if acc == nil {
		return errors.New("upstream account is required")
	}
	if strings.TrimSpace(dev.ID) == "" {
		return errors.New("device id is required")
	}
	if strings.TrimSpace(dev.UserID) == "" {
		return errors.New("device user id is required")
	}
	if strings.TrimSpace(dev.ClientDeviceID) == "" {
		return errors.New("device client_device_id is required")
	}
	if strings.TrimSpace(up.ID) == "" {
		return errors.New("upstream id is required")
	}
	if strings.TrimSpace(acc.ID) == "" {
		return errors.New("upstream account id is required")
	}
	if acc.UpstreamID != "" && acc.UpstreamID != up.ID {
		return errors.New("upstream account does not belong to upstream")
	}
	return nil
}

func (m *Manager) findExistingDevice(ctx context.Context, userID, clientDeviceID string) (*storage.Device, error) {
	devices, err := m.store.ListDevices(ctx, userID)
	if err != nil {
		return nil, err
	}
	for i := range devices {
		if devices[i].ClientDeviceID == clientDeviceID {
			d := devices[i]
			return &d, nil
		}
	}
	return nil, nil
}

func (m *Manager) findExistingAuthorization(ctx context.Context, deviceID, upstreamAccountID string) (*storage.DeviceAuthorization, error) {
	auths, err := m.store.ListDeviceAuthorizations(ctx, deviceID)
	if err != nil {
		return nil, err
	}
	for i := range auths {
		if auths[i].UpstreamAccountID == upstreamAccountID {
			a := auths[i]
			return &a, nil
		}
	}
	return nil, nil
}

func buildDeviceAuthorization(dev *storage.Device, up *storage.Upstream, acc *storage.UpstreamAccount) *storage.DeviceAuthorization {
	upstreamDeviceID := DeterministicUpstreamDeviceID(dev.UserID, dev.ClientDeviceID, acc.ID)
	cfg := parseClientIdentityConfig(up.ClientIdentityJSON)

	baseClient := sanitizeText(dev.ClientName, maxNameLen)
	if baseClient == "" {
		baseClient = defaultClientName
	}
	upstreamClientName := applyClientNamePrefix(cfg.ClientNamePrefix, baseClient)

	allowPassthrough := true
	if cfg.AllowDeviceNamePassthrough != nil {
		allowPassthrough = *cfg.AllowDeviceNamePassthrough
	}

	var upstreamDeviceName string
	if allowPassthrough {
		upstreamDeviceName = sanitizeText(dev.DeviceName, maxNameLen)
		if upstreamDeviceName == "" {
			upstreamDeviceName = defaultDeviceName
		}
	} else {
		suffix := strings.TrimPrefix(upstreamDeviceID, "relay-")
		if len(suffix) > 8 {
			suffix = suffix[:8]
		}
		upstreamDeviceName = "Relay Device " + suffix
	}

	upstreamClientVersion := sanitizeText(dev.ClientVersion, maxVersionLen)
	if upstreamClientVersion == "" {
		upstreamClientVersion = defaultClientVersion
	}

	return &storage.DeviceAuthorization{
		DeviceID:              dev.ID,
		UpstreamID:            up.ID,
		UpstreamAccountID:     acc.ID,
		UpstreamDeviceID:      upstreamDeviceID,
		UpstreamClientName:    upstreamClientName,
		UpstreamDeviceName:    upstreamDeviceName,
		UpstreamClientVersion: upstreamClientVersion,
	}
}

func parseClientIdentityConfig(raw string) clientIdentityConfig {
	var cfg clientIdentityConfig
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" {
		return cfg
	}
	if err := json.Unmarshal([]byte(trimmed), &cfg); err != nil {
		return clientIdentityConfig{}
	}
	return cfg
}

func applyClientNamePrefix(rawPrefix, clientName string) string {
	// Strip control chars without losing an intentional trailing space separator.
	var b strings.Builder
	for _, r := range rawPrefix {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	cleaned := strings.TrimLeftFunc(b.String(), unicode.IsSpace)
	lastRune, _ := utf8.DecodeLastRuneInString(cleaned)
	hasTrailingSpace := len(cleaned) > 0 && unicode.IsSpace(lastRune)
	prefix := strings.TrimSpace(cleaned)
	if prefix == "" {
		return clientName
	}
	prefix = truncateUTF8(prefix, maxPrefixLen)
	var combined string
	switch {
	case hasTrailingSpace:
		combined = prefix + " " + clientName
	case strings.HasSuffix(prefix, "/"), strings.HasSuffix(prefix, "-"), strings.HasSuffix(prefix, "_"):
		combined = prefix + clientName
	default:
		combined = prefix + " " + clientName
	}
	return truncateUTF8(combined, maxNameLen)
}

func fallbackClientDeviceID(clientName, deviceName, userAgent string) string {
	h := sha256.New()
	_, _ = h.Write([]byte("relay-client-device-fallback-v1|"))
	writeLenPrefixed(h, clientName)
	writeLenPrefixed(h, deviceName)
	writeLenPrefixed(h, userAgent)
	return "fallback-" + hex.EncodeToString(h.Sum(nil))[:16]
}

func writeLenPrefixed(h hash.Hash, v string) {
	_, _ = fmt.Fprintf(h, "%d:%s|", len(v), v)
}

func sanitizeText(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	cleaned := strings.TrimSpace(b.String())
	if maxLen > 0 {
		return truncateUTF8(cleaned, maxLen)
	}
	return cleaned
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		rl := utf8.RuneLen(r)
		if b.Len()+rl > maxBytes {
			break
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}
