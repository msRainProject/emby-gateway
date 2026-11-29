package config

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	Version           = "0.1.0-phase1"
	MasterKeyBytesLen = 32
)

type Config struct {
	Server    ServerConfig    `yaml:"server"`
	Storage   StorageConfig   `yaml:"storage"`
	Security  SecurityConfig  `yaml:"security"`
	Transport TransportConfig `yaml:"transport"`
	Logging   LoggingConfig   `yaml:"logging"`
	Metrics   MetricsConfig   `yaml:"metrics"`
	Cache     CacheConfig     `yaml:"cache"`
}

type TransportConfig struct {
	DefaultMode     string        `yaml:"default_mode"` // auto | redirect | proxy
	MaxRedirectHops int           `yaml:"max_redirect_hops"`
	ProbeMaxBytes   int64         `yaml:"probe_max_bytes"`
	ProbeTimeout    time.Duration `yaml:"probe_timeout"`
	CheckCacheTTL   time.Duration `yaml:"check_cache_ttl"`
	DisabledClients []string      `yaml:"disabled_clients"`
}

type ServerConfig struct {
	ListenAddr        string        `yaml:"listen_addr"`
	PublicURL         string        `yaml:"public_url"`
	ServerName        string        `yaml:"server_name"`
	ReadHeaderTimeout time.Duration `yaml:"read_header_timeout"`
	IdleTimeout       time.Duration `yaml:"idle_timeout"`
	ShutdownTimeout   time.Duration `yaml:"shutdown_timeout"`
}

type StorageConfig struct {
	DBPath string `yaml:"db_path"`
}

type SecurityConfig struct {
	MasterKeyFile        string        `yaml:"master_key_file"`
	TrustedProxies       []string      `yaml:"trusted_proxies"`
	MaskLogIPs           bool          `yaml:"mask_log_ips"`
	LoginRateLimitPerMin int           `yaml:"login_rate_limit_per_min"`
	SessionIdleTimeout   time.Duration `yaml:"session_idle_timeout"`
	WebTokenTTL          time.Duration `yaml:"web_token_ttl"`
	EmbyTokenTTL         time.Duration `yaml:"emby_token_ttl"`
}

type LoggingConfig struct {
	Level  string `yaml:"level"`
	Format string `yaml:"format"`
}

type MetricsConfig struct {
	FlushInterval time.Duration `yaml:"flush_interval"`
}

type CacheConfig struct {
	DefaultTTL time.Duration `yaml:"default_ttl"`
	MaxEntries int           `yaml:"max_entries"`
}

func Default() *Config {
	return &Config{
		Server: ServerConfig{
			ListenAddr:        "127.0.0.1:8096",
			PublicURL:         "http://127.0.0.1:8096",
			ServerName:        "Relay Gateway",
			ReadHeaderTimeout: 15 * time.Second,
			IdleTimeout:       120 * time.Second,
			ShutdownTimeout:   20 * time.Second,
		},
		Storage: StorageConfig{
			DBPath: "./data/relay.db",
		},
		Security: SecurityConfig{
			MasterKeyFile:        "./data/master.key",
			TrustedProxies:       []string{"127.0.0.1/32", "::1/128"},
			MaskLogIPs:           true,
			LoginRateLimitPerMin: 15,
			SessionIdleTimeout:   3 * time.Minute,
			WebTokenTTL:          72 * time.Hour,
			EmbyTokenTTL:         720 * time.Hour,
		},
		Transport: TransportConfig{
			DefaultMode:     "auto",
			MaxRedirectHops: 6,
			ProbeMaxBytes:   1 << 20, // 1 MiB cap per transport probe
			ProbeTimeout:    12 * time.Second,
			CheckCacheTTL:   24 * time.Hour,
			DisabledClients: []string{},
		},
		Logging: LoggingConfig{
			Level:  "info",
			Format: "text",
		},
		Metrics: MetricsConfig{
			FlushInterval: 15 * time.Second,
		},
		Cache: CacheConfig{
			DefaultTTL: 60 * time.Second,
			MaxEntries: 4096,
		},
	}
}

func Load(path string) (*Config, error) {
	cfg := Default()
	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("read config %q: %w", path, err)
			}
		} else if err := yaml.Unmarshal(raw, cfg); err != nil {
			return nil, fmt.Errorf("parse config %q: %w", path, err)
		}
	}
	applyEnv(cfg)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func applyEnv(cfg *Config) {
	if v := strings.TrimSpace(os.Getenv("RELAY_LISTEN_ADDR")); v != "" {
		cfg.Server.ListenAddr = v
	}
	if v := strings.TrimSpace(os.Getenv("RELAY_PUBLIC_URL")); v != "" {
		cfg.Server.PublicURL = v
	}
	if v := strings.TrimSpace(os.Getenv("RELAY_SERVER_NAME")); v != "" {
		cfg.Server.ServerName = v
	}
	if v := strings.TrimSpace(os.Getenv("RELAY_DB_PATH")); v != "" {
		cfg.Storage.DBPath = v
	}
	if v := strings.TrimSpace(os.Getenv("RELAY_MASTER_KEY_FILE")); v != "" {
		cfg.Security.MasterKeyFile = v
	}
	if v := strings.TrimSpace(os.Getenv("RELAY_TRUSTED_PROXIES")); v != "" {
		parts := strings.Split(v, ",")
		proxies := make([]string, 0, len(parts))
		for _, p := range parts {
			if trimmed := strings.TrimSpace(p); trimmed != "" {
				proxies = append(proxies, trimmed)
			}
		}
		cfg.Security.TrustedProxies = proxies
	}
	if v := strings.TrimSpace(os.Getenv("RELAY_LOG_LEVEL")); v != "" {
		cfg.Logging.Level = v
	}
	if v := strings.TrimSpace(os.Getenv("RELAY_LOG_FORMAT")); v != "" {
		cfg.Logging.Format = v
	}
	if v := strings.TrimSpace(os.Getenv("RELAY_TRANSPORT_DEFAULT_MODE")); v != "" {
		cfg.Transport.DefaultMode = strings.ToLower(v)
	}
}

func (c *Config) Validate() error {
	if strings.TrimSpace(c.Server.ListenAddr) == "" {
		return errors.New("server.listen_addr must not be empty")
	}
	if strings.TrimSpace(c.Storage.DBPath) == "" {
		return errors.New("storage.db_path must not be empty")
	}
	mode := strings.ToLower(strings.TrimSpace(c.Transport.DefaultMode))
	if mode == "" {
		mode = "auto"
	}
	switch mode {
	case "auto", "redirect", "proxy":
		c.Transport.DefaultMode = mode
	default:
		return fmt.Errorf("transport.default_mode %q must be one of auto, redirect, proxy", c.Transport.DefaultMode)
	}
	if c.Transport.MaxRedirectHops <= 0 {
		c.Transport.MaxRedirectHops = 6
	}
	if c.Transport.MaxRedirectHops > 10 {
		c.Transport.MaxRedirectHops = 10
	}
	if c.Transport.ProbeMaxBytes <= 0 {
		c.Transport.ProbeMaxBytes = 1 << 20
	}
	if c.Transport.ProbeMaxBytes > 4<<20 {
		c.Transport.ProbeMaxBytes = 4 << 20
	}
	if c.Transport.ProbeTimeout <= 0 {
		c.Transport.ProbeTimeout = 12 * time.Second
	}
	if c.Transport.CheckCacheTTL <= 0 {
		c.Transport.CheckCacheTTL = 24 * time.Hour
	}
	if c.Server.ReadHeaderTimeout <= 0 {
		c.Server.ReadHeaderTimeout = 15 * time.Second
	}
	if c.Server.IdleTimeout <= 0 {
		c.Server.IdleTimeout = 120 * time.Second
	}
	if c.Server.ShutdownTimeout <= 0 {
		c.Server.ShutdownTimeout = 20 * time.Second
	}
	if c.Security.LoginRateLimitPerMin <= 0 {
		c.Security.LoginRateLimitPerMin = 15
	}
	if c.Security.SessionIdleTimeout <= 0 {
		c.Security.SessionIdleTimeout = 3 * time.Minute
	}
	if c.Security.WebTokenTTL <= 0 {
		c.Security.WebTokenTTL = 72 * time.Hour
	}
	if c.Security.EmbyTokenTTL <= 0 {
		c.Security.EmbyTokenTTL = 720 * time.Hour
	}
	if c.Metrics.FlushInterval <= 0 {
		c.Metrics.FlushInterval = 15 * time.Second
	}
	if c.Cache.DefaultTTL <= 0 {
		c.Cache.DefaultTTL = 60 * time.Second
	}
	if c.Cache.MaxEntries <= 0 {
		c.Cache.MaxEntries = 4096
	}
	c.Server.PublicURL = strings.TrimRight(strings.TrimSpace(c.Server.PublicURL), "/")
	return nil
}

// LoadOrCreateMasterKey loads the 32-byte AES-256 master key from RELAY_MASTER_KEY
// or from the configured external key file (never stored inside SQLite).
// If neither exists, it generates a random 32-byte key and persists it with 0600 permissions.
func LoadOrCreateMasterKey(keyFile string) (key []byte, created bool, source string, err error) {
	if envVal := strings.TrimSpace(os.Getenv("RELAY_MASTER_KEY")); envVal != "" {
		decoded, err := decodeKeyMaterial(envVal)
		if err != nil {
			return nil, false, "env:RELAY_MASTER_KEY", fmt.Errorf("invalid RELAY_MASTER_KEY: %w", err)
		}
		return decoded, false, "env:RELAY_MASTER_KEY", nil
	}

	if strings.TrimSpace(keyFile) == "" {
		return nil, false, "", errors.New("master key file path is empty and RELAY_MASTER_KEY is unset")
	}

	fi, err := os.Stat(keyFile)
	if err == nil {
		if !fi.Mode().IsRegular() {
			return nil, false, keyFile, fmt.Errorf("master key file %q must be a regular file (mode %s)", keyFile, fi.Mode())
		}
		if fi.Mode().Perm()&0o007 != 0 {
			return nil, false, keyFile, fmt.Errorf("refusing to load insecurely permissioned master key file %q (mode %04o); run: chmod 600 %s", keyFile, fi.Mode().Perm(), keyFile)
		}
		raw, err := os.ReadFile(keyFile)
		if err != nil {
			return nil, false, keyFile, fmt.Errorf("read master key file %q: %w", keyFile, err)
		}
		decoded, err := decodeKeyMaterial(strings.TrimSpace(string(raw)))
		if err != nil {
			return nil, false, keyFile, fmt.Errorf("invalid master key file %q: %w", keyFile, err)
		}
		return decoded, false, keyFile, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, false, keyFile, fmt.Errorf("stat master key file %q: %w", keyFile, err)
	}

	if err := os.MkdirAll(filepath.Dir(keyFile), 0o700); err != nil {
		return nil, false, keyFile, fmt.Errorf("create master key directory: %w", err)
	}
	key = make([]byte, MasterKeyBytesLen)
	if _, err := rand.Read(key); err != nil {
		return nil, false, keyFile, fmt.Errorf("generate master key: %w", err)
	}
	encoded := hex.EncodeToString(key) + "\n"
	f, err := os.OpenFile(keyFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return LoadOrCreateMasterKey(keyFile)
		}
		return nil, false, keyFile, fmt.Errorf("create master key file %q: %w", keyFile, err)
	}
	if _, err := f.WriteString(encoded); err != nil {
		_ = f.Close()
		return nil, false, keyFile, fmt.Errorf("write master key file %q: %w", keyFile, err)
	}
	if err := f.Close(); err != nil {
		return nil, false, keyFile, fmt.Errorf("close master key file %q: %w", keyFile, err)
	}
	return key, true, keyFile, nil
}

func decodeKeyMaterial(s string) ([]byte, error) {
	if len(s) == MasterKeyBytesLen*2 {
		if b, err := hex.DecodeString(s); err == nil && len(b) == MasterKeyBytesLen {
			return b, nil
		}
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil && len(b) == MasterKeyBytesLen {
			return b, nil
		}
	}
	return nil, fmt.Errorf("expected 32-byte key encoded as 64 hex chars or base64")
}
