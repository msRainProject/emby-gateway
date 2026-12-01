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
	OIDC      OIDCConfig      `yaml:"oidc"`
	Transport TransportConfig `yaml:"transport"`
	Search    SearchConfig    `yaml:"search"`
	Scheduler SchedulerConfig `yaml:"scheduler"`
	UserState UserStateConfig `yaml:"user_state"`
	Logging   LoggingConfig   `yaml:"logging"`
	Metrics   MetricsConfig   `yaml:"metrics"`
	Cache     CacheConfig     `yaml:"cache"`
}

type OIDCConfig struct {
	Enabled         bool          `yaml:"enabled"`
	ProviderName    string        `yaml:"provider_name"`
	Issuer          string        `yaml:"issuer"`
	ClientID        string        `yaml:"client_id"`
	ClientSecret    string        `yaml:"client_secret"`
	TokenAuthMethod string        `yaml:"token_auth_method"` // client_secret_basic | client_secret_post | none
	Scopes          string        `yaml:"scopes"`
	RedirectURI     string        `yaml:"redirect_uri"`
	HTTPTimeout     time.Duration `yaml:"http_timeout"`
	StateTTL        time.Duration `yaml:"state_ttl"`
	ExchangeTTL     time.Duration `yaml:"exchange_ttl"`
}

type UserStateConfig struct {
	MinResumeSeconds       int  `yaml:"min_resume_seconds"`
	PlayedThresholdPercent int  `yaml:"played_threshold_percent"`
	UpstreamStateSync      bool `yaml:"upstream_state_sync"`
}

type SchedulerConfig struct {
	Mode    string           `yaml:"mode"` // balanced | quality_first | speed_first | primary_first
	Weights SchedulerWeights `yaml:"weights"`
}

type SchedulerWeights struct {
	Quality       float64 `yaml:"quality"`
	Compatibility float64 `yaml:"compatibility"`
	Latency       float64 `yaml:"latency"`
	Stability     float64 `yaml:"stability"`
	Bandwidth     float64 `yaml:"bandwidth"`
}

type SearchConfig struct {
	Mode                  string `yaml:"mode"` // federated
	MaxConcurrency        int    `yaml:"max_concurrency"`
	UpstreamTimeoutMS     int    `yaml:"upstream_timeout_ms"`
	GracePeriodMS         int    `yaml:"grace_period_ms"`
	TotalTimeoutMS        int    `yaml:"total_timeout_ms"`
	CacheTTLSeconds       int    `yaml:"cache_ttl_seconds"`
	MaxResultsPerUpstream int    `yaml:"max_results_per_upstream"`
	BackgroundCompletion  bool   `yaml:"background_completion"`
	Deduplication         bool   `yaml:"deduplication"`
	FullLibraryScan       bool   `yaml:"full_library_scan"`
}

type TransportConfig struct {
	DefaultMode     string        `yaml:"default_mode"` // auto | direct | proxy (relay); redirect is an alias of direct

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
		OIDC: OIDCConfig{
			Enabled:         false,
			ProviderName:    "Identity",
			Issuer:          "https://auth.ggto.de",
			TokenAuthMethod: "client_secret_basic",
			Scopes:          "openid profile email",
			HTTPTimeout:     10 * time.Second,
			StateTTL:        5 * time.Minute,
			ExchangeTTL:     1 * time.Minute,
		},
		Transport: TransportConfig{
			DefaultMode:     "auto",
			MaxRedirectHops: 6,
			ProbeMaxBytes:   1 << 20, // 1 MiB cap per transport probe
			ProbeTimeout:    12 * time.Second,
			CheckCacheTTL:   24 * time.Hour,
			DisabledClients: []string{},
		},
		Search: SearchConfig{
			Mode:                  "federated",
			MaxConcurrency:        8,
			UpstreamTimeoutMS:     5000,
			GracePeriodMS:         1000,
			TotalTimeoutMS:        6000,
			CacheTTLSeconds:       60,
			MaxResultsPerUpstream: 50,
			BackgroundCompletion:  true,
			Deduplication:         true,
			FullLibraryScan:       false,
		},
		Scheduler: SchedulerConfig{
			Mode: "balanced",
			Weights: SchedulerWeights{
				Quality:       30,
				Compatibility: 25,
				Latency:       15,
				Stability:     20,
				Bandwidth:     10,
			},
		},
		UserState: UserStateConfig{
			MinResumeSeconds:       30,
			PlayedThresholdPercent: 90,
			UpstreamStateSync:      false,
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
	if v := strings.TrimSpace(os.Getenv("RELAY_SEARCH_FULL_LIBRARY_SCAN")); v != "" {
		cfg.Search.FullLibraryScan = strings.EqualFold(v, "true") || v == "1"
	}
	if v := strings.TrimSpace(os.Getenv("RELAY_USER_STATE_UPSTREAM_SYNC")); v != "" {
		cfg.UserState.UpstreamStateSync = strings.EqualFold(v, "true") || v == "1"
	}
	if v := strings.TrimSpace(os.Getenv("RELAY_OIDC_ENABLED")); v != "" {
		cfg.OIDC.Enabled = strings.EqualFold(v, "true") || v == "1"
	}
	if v := strings.TrimSpace(os.Getenv("RELAY_OIDC_PROVIDER_NAME")); v != "" {
		cfg.OIDC.ProviderName = v
	}
	if v := strings.TrimSpace(os.Getenv("RELAY_OIDC_ISSUER")); v != "" {
		cfg.OIDC.Issuer = v
	}
	if v := strings.TrimSpace(os.Getenv("RELAY_OIDC_CLIENT_ID")); v != "" {
		cfg.OIDC.ClientID = v
	}
	if v := strings.TrimSpace(os.Getenv("RELAY_OIDC_CLIENT_SECRET")); v != "" {
		cfg.OIDC.ClientSecret = v
	}
	if v := strings.TrimSpace(os.Getenv("RELAY_OIDC_TOKEN_AUTH_METHOD")); v != "" {
		cfg.OIDC.TokenAuthMethod = strings.ToLower(v)
	}
	if v := strings.TrimSpace(os.Getenv("RELAY_OIDC_SCOPES")); v != "" {
		cfg.OIDC.Scopes = v
	}
	if v := strings.TrimSpace(os.Getenv("RELAY_OIDC_REDIRECT_URI")); v != "" {
		cfg.OIDC.RedirectURI = v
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
	case "auto":
		c.Transport.DefaultMode = mode
	case "direct", "redirect":
		c.Transport.DefaultMode = "direct"
	case "proxy", "relay":
		c.Transport.DefaultMode = "proxy"
	default:
		return fmt.Errorf("transport.default_mode %q must be one of auto, direct, proxy", c.Transport.DefaultMode)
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
	searchMode := strings.ToLower(strings.TrimSpace(c.Search.Mode))
	if searchMode == "" {
		searchMode = "federated"
	}
	if searchMode != "federated" {
		return fmt.Errorf("search.mode %q must be federated", c.Search.Mode)
	}
	c.Search.Mode = searchMode
	if c.Search.MaxConcurrency <= 0 {
		c.Search.MaxConcurrency = 8
	}
	if c.Search.MaxConcurrency > 32 {
		c.Search.MaxConcurrency = 32
	}
	if c.Search.UpstreamTimeoutMS <= 0 {
		c.Search.UpstreamTimeoutMS = 5000
	}
	if c.Search.UpstreamTimeoutMS < 500 {
		c.Search.UpstreamTimeoutMS = 500
	}
	if c.Search.UpstreamTimeoutMS > 30000 {
		c.Search.UpstreamTimeoutMS = 30000
	}
	if c.Search.GracePeriodMS < 0 {
		c.Search.GracePeriodMS = 0
	}
	if c.Search.GracePeriodMS > 10000 {
		c.Search.GracePeriodMS = 10000
	}
	if c.Search.TotalTimeoutMS <= 0 {
		c.Search.TotalTimeoutMS = 6000
	}
	if c.Search.TotalTimeoutMS < c.Search.UpstreamTimeoutMS {
		c.Search.TotalTimeoutMS = c.Search.UpstreamTimeoutMS
	}
	if c.Search.TotalTimeoutMS > 30000 {
		c.Search.TotalTimeoutMS = 30000
	}
	if c.Search.CacheTTLSeconds < 0 {
		c.Search.CacheTTLSeconds = 0
	}
	if c.Search.CacheTTLSeconds > 600 {
		c.Search.CacheTTLSeconds = 600
	}
	if c.Search.MaxResultsPerUpstream <= 0 {
		c.Search.MaxResultsPerUpstream = 50
	}
	if c.Search.MaxResultsPerUpstream < 10 {
		c.Search.MaxResultsPerUpstream = 10
	}
	if c.Search.MaxResultsPerUpstream > 200 {
		c.Search.MaxResultsPerUpstream = 200
	}
	schedMode := strings.ToLower(strings.TrimSpace(c.Scheduler.Mode))
	if schedMode == "" || schedMode == "auto" {
		schedMode = "balanced"
	}
	switch schedMode {
	case "balanced", "quality_first", "speed_first", "primary_first":
		c.Scheduler.Mode = schedMode
	default:
		return fmt.Errorf("scheduler.mode %q must be one of balanced, quality_first, speed_first, primary_first", c.Scheduler.Mode)
	}
	if c.Scheduler.Weights.Quality <= 0 && c.Scheduler.Weights.Compatibility <= 0 &&
		c.Scheduler.Weights.Latency <= 0 && c.Scheduler.Weights.Stability <= 0 && c.Scheduler.Weights.Bandwidth <= 0 {
		c.Scheduler.Weights = SchedulerWeights{
			Quality:       30,
			Compatibility: 25,
			Latency:       15,
			Stability:     20,
			Bandwidth:     10,
		}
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
	if c.UserState.MinResumeSeconds <= 0 {
		c.UserState.MinResumeSeconds = 30
	}
	if c.UserState.MinResumeSeconds > 3600 {
		c.UserState.MinResumeSeconds = 3600
	}
	if c.UserState.PlayedThresholdPercent <= 0 {
		c.UserState.PlayedThresholdPercent = 90
	}
	if c.UserState.PlayedThresholdPercent > 100 {
		c.UserState.PlayedThresholdPercent = 100
	}
	c.Server.PublicURL = strings.TrimRight(strings.TrimSpace(c.Server.PublicURL), "/")
	c.OIDC.ProviderName = strings.TrimSpace(c.OIDC.ProviderName)
	if c.OIDC.ProviderName == "" {
		c.OIDC.ProviderName = "Identity"
	}
	c.OIDC.Issuer = strings.TrimRight(strings.TrimSpace(c.OIDC.Issuer), "/")
	c.OIDC.ClientID = strings.TrimSpace(c.OIDC.ClientID)
	c.OIDC.ClientSecret = strings.TrimSpace(c.OIDC.ClientSecret)
	c.OIDC.RedirectURI = strings.TrimSpace(c.OIDC.RedirectURI)
	c.OIDC.Scopes = strings.TrimSpace(c.OIDC.Scopes)
	if c.OIDC.Scopes == "" {
		c.OIDC.Scopes = "openid profile email"
	}
	oidcAuthMethod := strings.ToLower(strings.TrimSpace(c.OIDC.TokenAuthMethod))
	if oidcAuthMethod == "" {
		oidcAuthMethod = "client_secret_basic"
	}
	switch oidcAuthMethod {
	case "client_secret_basic", "client_secret_post", "none":
		c.OIDC.TokenAuthMethod = oidcAuthMethod
	default:
		return fmt.Errorf("oidc.token_auth_method %q must be one of client_secret_basic, client_secret_post, none", c.OIDC.TokenAuthMethod)
	}
	if c.OIDC.HTTPTimeout <= 0 {
		c.OIDC.HTTPTimeout = 10 * time.Second
	}
	if c.OIDC.HTTPTimeout > time.Minute {
		c.OIDC.HTTPTimeout = time.Minute
	}
	if c.OIDC.StateTTL <= 0 {
		c.OIDC.StateTTL = 5 * time.Minute
	}
	if c.OIDC.StateTTL > 15*time.Minute {
		c.OIDC.StateTTL = 15 * time.Minute
	}
	if c.OIDC.ExchangeTTL <= 0 {
		c.OIDC.ExchangeTTL = time.Minute
	}
	if c.OIDC.ExchangeTTL > 5*time.Minute {
		c.OIDC.ExchangeTTL = 5 * time.Minute
	}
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
