-- Migration 0001: Initial Relay schema (SQLite WAL)
-- Covers all 23 core domain tables required across Phases 1-5.

CREATE TABLE IF NOT EXISTS users (
    id TEXT PRIMARY KEY,
    username TEXT NOT NULL UNIQUE COLLATE NOCASE,
    display_name TEXT NOT NULL,
    password_hash TEXT NOT NULL,
    role TEXT NOT NULL DEFAULT 'user' CHECK (role IN ('admin', 'user')),
    auth_mode TEXT NOT NULL DEFAULT 'user_binding' CHECK (auth_mode IN ('personal', 'user_binding', 'authorized_shared')),
    enabled INTEGER NOT NULL DEFAULT 1,
    expires_at DATETIME,
    max_concurrent_sessions INTEGER NOT NULL DEFAULT 2,
    max_devices INTEGER NOT NULL DEFAULT 5,
    bandwidth_limit_bps INTEGER NOT NULL DEFAULT 0,
    traffic_limit_bytes INTEGER NOT NULL DEFAULT 0,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS devices (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    client_device_id TEXT NOT NULL,
    device_name TEXT NOT NULL,
    client_name TEXT NOT NULL,
    client_version TEXT NOT NULL DEFAULT '',
    user_agent TEXT NOT NULL DEFAULT '',
    capabilities_json TEXT NOT NULL DEFAULT '{}',
    first_seen_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    last_seen_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    last_real_ip TEXT NOT NULL DEFAULT '',
    last_inbound_ip TEXT NOT NULL DEFAULT '',
    is_blocked INTEGER NOT NULL DEFAULT 0,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(user_id, client_device_id)
);
CREATE INDEX IF NOT EXISTS idx_devices_user_last_seen ON devices(user_id, last_seen_at DESC);

CREATE TABLE IF NOT EXISTS user_tokens (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    device_id TEXT REFERENCES devices(id) ON DELETE SET NULL,
    token_hash TEXT NOT NULL UNIQUE,
    token_type TEXT NOT NULL DEFAULT 'emby' CHECK (token_type IN ('emby', 'web')),
    label TEXT NOT NULL DEFAULT '',
    last_used_at DATETIME,
    expires_at DATETIME,
    revoked_at DATETIME,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_user_tokens_user_active ON user_tokens(user_id, revoked_at);

CREATE TABLE IF NOT EXISTS upstreams (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL UNIQUE,
    base_url TEXT NOT NULL,
    enabled INTEGER NOT NULL DEFAULT 1,
    priority INTEGER NOT NULL DEFAULT 100,
    client_ip_mode TEXT NOT NULL DEFAULT 'standard' CHECK (client_ip_mode IN ('standard', 'trusted_forward')),
    forward_real_ip INTEGER NOT NULL DEFAULT 0,
    ip_forward_status TEXT NOT NULL DEFAULT 'not_applicable' CHECK (ip_forward_status IN ('not_applicable', 'unverified', 'verified', 'rejected')),
    ip_forward_verified_at DATETIME,
    last_observed_ip TEXT NOT NULL DEFAULT '',
    allow_private_cidrs_json TEXT NOT NULL DEFAULT '[]',
    custom_headers_json TEXT NOT NULL DEFAULT '{}',
    outbound_proxy_url TEXT NOT NULL DEFAULT '',
    client_identity_json TEXT NOT NULL DEFAULT '{}',
    connect_timeout_ms INTEGER NOT NULL DEFAULT 10000,
    request_timeout_ms INTEGER NOT NULL DEFAULT 30000,
    rate_limit_rps REAL NOT NULL DEFAULT 20,
    max_playback_sessions INTEGER NOT NULL DEFAULT 10,
    max_devices INTEGER NOT NULL DEFAULT 20,
    max_online_devices INTEGER NOT NULL DEFAULT 10,
    bandwidth_limit_bps INTEGER NOT NULL DEFAULT 0,
    traffic_limit_bytes INTEGER NOT NULL DEFAULT 0,
    library_scope_json TEXT NOT NULL DEFAULT '[]',
    allow_auto_schedule INTEGER NOT NULL DEFAULT 1,
    allow_full_sync INTEGER NOT NULL DEFAULT 0,
    server_id TEXT NOT NULL DEFAULT '',
    server_version TEXT NOT NULL DEFAULT '',
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_upstreams_enabled_priority ON upstreams(enabled, priority ASC);

CREATE TABLE IF NOT EXISTS upstream_endpoints (
    id TEXT PRIMARY KEY,
    upstream_id TEXT NOT NULL REFERENCES upstreams(id) ON DELETE CASCADE,
    url TEXT NOT NULL,
    is_primary INTEGER NOT NULL DEFAULT 0,
    priority INTEGER NOT NULL DEFAULT 100,
    enabled INTEGER NOT NULL DEFAULT 1,
    last_latency_ms INTEGER NOT NULL DEFAULT 0,
    last_status TEXT NOT NULL DEFAULT 'unknown',
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(upstream_id, url)
);

CREATE TABLE IF NOT EXISTS upstream_accounts (
    id TEXT PRIMARY KEY,
    upstream_id TEXT NOT NULL REFERENCES upstreams(id) ON DELETE CASCADE,
    label TEXT NOT NULL,
    auth_mode TEXT NOT NULL DEFAULT 'user_binding' CHECK (auth_mode IN ('personal', 'user_binding', 'authorized_shared')),
    owner_user_id TEXT REFERENCES users(id) ON DELETE SET NULL,
    upstream_user_id TEXT NOT NULL DEFAULT '',
    upstream_username TEXT NOT NULL DEFAULT '',
    enabled INTEGER NOT NULL DEFAULT 1,
    max_playback_sessions INTEGER NOT NULL DEFAULT 2,
    max_devices INTEGER NOT NULL DEFAULT 5,
    max_online_devices INTEGER NOT NULL DEFAULT 3,
    bandwidth_limit_bps INTEGER NOT NULL DEFAULT 0,
    traffic_limit_bytes INTEGER NOT NULL DEFAULT 0,
    status TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'auth_failed', 'token_expired', 'disabled')),
    last_auth_at DATETIME,
    last_error TEXT NOT NULL DEFAULT '',
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_upstream_accounts_upstream ON upstream_accounts(upstream_id, enabled);
CREATE INDEX IF NOT EXISTS idx_upstream_accounts_owner ON upstream_accounts(owner_user_id);

CREATE TABLE IF NOT EXISTS upstream_credentials (
    id TEXT PRIMARY KEY,
    upstream_account_id TEXT NOT NULL UNIQUE REFERENCES upstream_accounts(id) ON DELETE CASCADE,
    encrypted_password TEXT NOT NULL DEFAULT '',
    encrypted_access_token TEXT NOT NULL DEFAULT '',
    key_version INTEGER NOT NULL DEFAULT 1,
    token_expires_at DATETIME,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS upstream_health (
    id TEXT PRIMARY KEY,
    upstream_id TEXT NOT NULL UNIQUE REFERENCES upstreams(id) ON DELETE CASCADE,
    status TEXT NOT NULL DEFAULT 'unknown' CHECK (status IN ('unknown', 'online', 'degraded', 'offline')),
    latency_ms INTEGER NOT NULL DEFAULT 0,
    last_check_at DATETIME,
    last_success_at DATETIME,
    last_error_code TEXT NOT NULL DEFAULT '',
    last_error_message TEXT NOT NULL DEFAULT '',
    consecutive_failures INTEGER NOT NULL DEFAULT 0,
    movie_count INTEGER NOT NULL DEFAULT 0,
    series_count INTEGER NOT NULL DEFAULT 0,
    range_supported INTEGER NOT NULL DEFAULT 0,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS upstream_policies (
    id TEXT PRIMARY KEY,
    upstream_id TEXT NOT NULL UNIQUE REFERENCES upstreams(id) ON DELETE CASCADE,
    allow_direct_redirect INTEGER NOT NULL DEFAULT 0,
    allow_hls_rewrite INTEGER NOT NULL DEFAULT 0,
    retry_max_attempts INTEGER NOT NULL DEFAULT 2,
    circuit_breaker_threshold INTEGER NOT NULL DEFAULT 5,
    circuit_breaker_cooldown_sec INTEGER NOT NULL DEFAULT 30,
    cache_ttl_sec INTEGER NOT NULL DEFAULT 60,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS user_permissions (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    upstream_id TEXT NOT NULL REFERENCES upstreams(id) ON DELETE CASCADE,
    upstream_account_id TEXT NOT NULL REFERENCES upstream_accounts(id) ON DELETE CASCADE,
    access_mode TEXT NOT NULL DEFAULT 'user_binding' CHECK (access_mode IN ('personal', 'user_binding', 'authorized_shared')),
    allowed_libraries_json TEXT NOT NULL DEFAULT '[]',
    can_playback INTEGER NOT NULL DEFAULT 1,
    can_download INTEGER NOT NULL DEFAULT 0,
    enabled INTEGER NOT NULL DEFAULT 1,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(user_id, upstream_id)
);
CREATE INDEX IF NOT EXISTS idx_user_permissions_user ON user_permissions(user_id, enabled);

CREATE TABLE IF NOT EXISTS device_authorizations (
    id TEXT PRIMARY KEY,
    device_id TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    upstream_id TEXT NOT NULL REFERENCES upstreams(id) ON DELETE CASCADE,
    upstream_account_id TEXT NOT NULL REFERENCES upstream_accounts(id) ON DELETE CASCADE,
    upstream_device_id TEXT NOT NULL,
    upstream_client_name TEXT NOT NULL,
    upstream_device_name TEXT NOT NULL,
    upstream_client_version TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'authorized', 'unauthorized', 'revoked')),
    last_verified_at DATETIME,
    last_error TEXT NOT NULL DEFAULT '',
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(device_id, upstream_account_id)
);
CREATE INDEX IF NOT EXISTS idx_device_auth_account ON device_authorizations(upstream_account_id, status);

CREATE TABLE IF NOT EXISTS virtual_items (
    id TEXT PRIMARY KEY,
    item_type TEXT NOT NULL,
    title TEXT NOT NULL,
    original_title TEXT NOT NULL DEFAULT '',
    production_year INTEGER NOT NULL DEFAULT 0,
    runtime_ticks INTEGER NOT NULL DEFAULT 0,
    tmdb_id TEXT NOT NULL DEFAULT '',
    imdb_id TEXT NOT NULL DEFAULT '',
    tvdb_id TEXT NOT NULL DEFAULT '',
    parent_virtual_id TEXT NOT NULL DEFAULT '',
    series_virtual_id TEXT NOT NULL DEFAULT '',
    season_virtual_id TEXT NOT NULL DEFAULT '',
    season_number INTEGER NOT NULL DEFAULT 0,
    episode_number INTEGER NOT NULL DEFAULT 0,
    metadata_json TEXT NOT NULL DEFAULT '{}',
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_virtual_items_tmdb ON virtual_items(tmdb_id) WHERE tmdb_id != '';
CREATE INDEX IF NOT EXISTS idx_virtual_items_imdb ON virtual_items(imdb_id) WHERE imdb_id != '';
CREATE INDEX IF NOT EXISTS idx_virtual_items_tvdb ON virtual_items(tvdb_id) WHERE tvdb_id != '';
CREATE INDEX IF NOT EXISTS idx_virtual_items_series ON virtual_items(series_virtual_id, season_number, episode_number);

CREATE TABLE IF NOT EXISTS item_mappings (
    id TEXT PRIMARY KEY,
    virtual_item_id TEXT NOT NULL REFERENCES virtual_items(id) ON DELETE CASCADE,
    upstream_id TEXT NOT NULL REFERENCES upstreams(id) ON DELETE CASCADE,
    upstream_item_id TEXT NOT NULL,
    upstream_library_id TEXT NOT NULL DEFAULT '',
    item_type TEXT NOT NULL DEFAULT '',
    match_confidence REAL NOT NULL DEFAULT 1.0,
    match_method TEXT NOT NULL DEFAULT 'direct',
    manual_override INTEGER NOT NULL DEFAULT 0,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(upstream_id, upstream_item_id)
);
CREATE INDEX IF NOT EXISTS idx_item_mappings_virtual ON item_mappings(virtual_item_id);

CREATE TABLE IF NOT EXISTS media_sources (
    id TEXT PRIMARY KEY,
    virtual_item_id TEXT NOT NULL REFERENCES virtual_items(id) ON DELETE CASCADE,
    upstream_id TEXT NOT NULL REFERENCES upstreams(id) ON DELETE CASCADE,
    upstream_item_id TEXT NOT NULL,
    upstream_media_source_id TEXT NOT NULL,
    container TEXT NOT NULL DEFAULT '',
    protocol TEXT NOT NULL DEFAULT 'Http',
    bitrate INTEGER NOT NULL DEFAULT 0,
    size_bytes INTEGER NOT NULL DEFAULT 0,
    width INTEGER NOT NULL DEFAULT 0,
    height INTEGER NOT NULL DEFAULT 0,
    video_codec TEXT NOT NULL DEFAULT '',
    hdr_format TEXT NOT NULL DEFAULT '',
    audio_codec TEXT NOT NULL DEFAULT '',
    subtitle_count INTEGER NOT NULL DEFAULT 0,
    edition_tag TEXT NOT NULL DEFAULT '',
    raw_source_json TEXT NOT NULL DEFAULT '{}',
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(upstream_id, upstream_item_id, upstream_media_source_id)
);
CREATE INDEX IF NOT EXISTS idx_media_sources_virtual ON media_sources(virtual_item_id);

CREATE TABLE IF NOT EXISTS metadata_cache (
    cache_key TEXT PRIMARY KEY,
    user_scope_id TEXT NOT NULL,
    upstream_id TEXT NOT NULL DEFAULT '',
    payload_json TEXT NOT NULL,
    expires_at DATETIME NOT NULL,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_metadata_cache_expires ON metadata_cache(expires_at);
CREATE INDEX IF NOT EXISTS idx_metadata_cache_user ON metadata_cache(user_scope_id);

CREATE TABLE IF NOT EXISTS playback_sessions (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    device_id TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    virtual_item_id TEXT NOT NULL REFERENCES virtual_items(id) ON DELETE CASCADE,
    virtual_media_source_id TEXT NOT NULL REFERENCES media_sources(id) ON DELETE CASCADE,
    upstream_id TEXT NOT NULL REFERENCES upstreams(id) ON DELETE CASCADE,
    upstream_account_id TEXT NOT NULL REFERENCES upstream_accounts(id) ON DELETE CASCADE,
    upstream_item_id TEXT NOT NULL,
    upstream_media_source_id TEXT NOT NULL,
    upstream_play_session_id TEXT NOT NULL DEFAULT '',
    stream_container TEXT NOT NULL DEFAULT '',
    item_title TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL DEFAULT 'reserved' CHECK (state IN ('reserved', 'active', 'paused', 'stopped', 'expired', 'terminated', 'interrupted')),
    play_method TEXT NOT NULL DEFAULT 'DirectStream',
    position_ticks INTEGER NOT NULL DEFAULT 0,
    runtime_ticks INTEGER NOT NULL DEFAULT 0,
    bitrate INTEGER NOT NULL DEFAULT 0,
    client_real_ip TEXT NOT NULL DEFAULT '',
    relay_inbound_ip TEXT NOT NULL DEFAULT '',
    relay_outbound_ip TEXT NOT NULL DEFAULT '',
    forwarded_client_ip TEXT NOT NULL DEFAULT '',
    ip_forward_status TEXT NOT NULL DEFAULT 'not_applicable',
    route_reason TEXT NOT NULL DEFAULT '',
    bytes_sent INTEGER NOT NULL DEFAULT 0,
    started_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    last_heartbeat_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    ended_at DATETIME
);
CREATE INDEX IF NOT EXISTS idx_playback_sessions_active ON playback_sessions(state, last_heartbeat_at);
CREATE INDEX IF NOT EXISTS idx_playback_sessions_user ON playback_sessions(user_id, state);
CREATE INDEX IF NOT EXISTS idx_playback_sessions_upstream ON playback_sessions(upstream_id, state);
CREATE INDEX IF NOT EXISTS idx_playback_sessions_account ON playback_sessions(upstream_account_id, state);

CREATE TABLE IF NOT EXISTS playback_history (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    virtual_item_id TEXT NOT NULL REFERENCES virtual_items(id) ON DELETE CASCADE,
    position_ticks INTEGER NOT NULL DEFAULT 0,
    played INTEGER NOT NULL DEFAULT 0,
    play_count INTEGER NOT NULL DEFAULT 0,
    last_played_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(user_id, virtual_item_id)
);

CREATE TABLE IF NOT EXISTS favorites (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    virtual_item_id TEXT NOT NULL REFERENCES virtual_items(id) ON DELETE CASCADE,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(user_id, virtual_item_id)
);

CREATE TABLE IF NOT EXISTS quota_policies (
    id TEXT PRIMARY KEY,
    scope_type TEXT NOT NULL CHECK (scope_type IN ('global', 'user', 'upstream', 'upstream_account')),
    scope_id TEXT NOT NULL,
    max_playback_sessions INTEGER NOT NULL DEFAULT 0,
    max_devices INTEGER NOT NULL DEFAULT 0,
    max_online_devices INTEGER NOT NULL DEFAULT 0,
    bandwidth_limit_bps INTEGER NOT NULL DEFAULT 0,
    daily_traffic_limit_bytes INTEGER NOT NULL DEFAULT 0,
    monthly_traffic_limit_bytes INTEGER NOT NULL DEFAULT 0,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(scope_type, scope_id)
);

CREATE TABLE IF NOT EXISTS traffic_records (
    id TEXT PRIMARY KEY,
    bucket_start DATETIME NOT NULL,
    user_id TEXT NOT NULL DEFAULT '',
    upstream_id TEXT NOT NULL DEFAULT '',
    upstream_account_id TEXT NOT NULL DEFAULT '',
    bytes_in INTEGER NOT NULL DEFAULT 0,
    bytes_out INTEGER NOT NULL DEFAULT 0,
    requests_count INTEGER NOT NULL DEFAULT 0,
    peak_bps INTEGER NOT NULL DEFAULT 0,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(bucket_start, user_id, upstream_id, upstream_account_id)
);
CREATE INDEX IF NOT EXISTS idx_traffic_records_bucket ON traffic_records(bucket_start DESC);

CREATE TABLE IF NOT EXISTS routing_policies (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL UNIQUE,
    mode TEXT NOT NULL DEFAULT 'auto' CHECK (mode IN ('auto', 'select', 'fallback', 'quality', 'latency', 'bandwidth')),
    selected_upstream_id TEXT NOT NULL DEFAULT '',
    weights_json TEXT NOT NULL DEFAULT '{}',
    group_order_json TEXT NOT NULL DEFAULT '[]',
    is_default INTEGER NOT NULL DEFAULT 0,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS system_settings (
    key TEXT PRIMARY KEY,
    value_json TEXT NOT NULL,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS audit_logs (
    id TEXT PRIMARY KEY,
    category TEXT NOT NULL CHECK (category IN ('system', 'upstream_api', 'auth', 'playback', 'routing', 'network_error', 'quota_error')),
    level TEXT NOT NULL DEFAULT 'info' CHECK (level IN ('info', 'warn', 'error')),
    actor_user_id TEXT NOT NULL DEFAULT '',
    upstream_id TEXT NOT NULL DEFAULT '',
    client_ip_masked TEXT NOT NULL DEFAULT '',
    action TEXT NOT NULL,
    message TEXT NOT NULL,
    details_json TEXT NOT NULL DEFAULT '{}',
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_audit_logs_created ON audit_logs(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_audit_logs_category ON audit_logs(category, created_at DESC);
