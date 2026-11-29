-- Relay — Migration 0004: Transport Manager (Authorized Direct/CDN Redirect + Smart Auto + Proxy Fallback)
-- Strictly additive & non-destructive: preserves all existing upstreams, users, accounts, devices,
-- virtual libraries, item mappings, favorites, playback history, and settings.

ALTER TABLE upstreams ADD COLUMN transport_mode TEXT NOT NULL DEFAULT 'inherit';
ALTER TABLE upstreams ADD COLUMN allow_direct_redirect INTEGER NOT NULL DEFAULT 1;
ALTER TABLE upstreams ADD COLUMN direct_redirect_status TEXT NOT NULL DEFAULT 'unknown';
ALTER TABLE upstreams ADD COLUMN direct_cdn_detected INTEGER NOT NULL DEFAULT 0;
ALTER TABLE upstreams ADD COLUMN direct_ip_bound INTEGER NOT NULL DEFAULT 0;
ALTER TABLE upstreams ADD COLUMN direct_requires_auth_header INTEGER NOT NULL DEFAULT 0;
ALTER TABLE upstreams ADD COLUMN direct_range_supported INTEGER NOT NULL DEFAULT 0;
ALTER TABLE upstreams ADD COLUMN direct_last_checked_at DATETIME;
ALTER TABLE upstreams ADD COLUMN direct_check_expires_at DATETIME;
ALTER TABLE upstreams ADD COLUMN direct_last_result TEXT NOT NULL DEFAULT '';
ALTER TABLE upstreams ADD COLUMN direct_fail_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE upstreams ADD COLUMN proxy_fallback_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE upstreams ADD COLUMN last_success_transport_mode TEXT NOT NULL DEFAULT '';

ALTER TABLE playback_sessions ADD COLUMN transport_mode TEXT NOT NULL DEFAULT 'proxy';
ALTER TABLE playback_sessions ADD COLUMN transport_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE playback_sessions ADD COLUMN fallback_reason TEXT NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS upstream_transport_checks (
    id TEXT PRIMARY KEY,
    upstream_id TEXT NOT NULL REFERENCES upstreams(id) ON DELETE CASCADE,
    status TEXT NOT NULL DEFAULT 'unknown' CHECK (status IN ('supported', 'unsupported', 'conditional', 'unknown', 'failed')),
    tested_item_id TEXT NOT NULL DEFAULT '',
    tested_item_title TEXT NOT NULL DEFAULT '',
    initial_status_code INTEGER NOT NULL DEFAULT 0,
    redirect_hops INTEGER NOT NULL DEFAULT 0,
    has_cdn_redirect INTEGER NOT NULL DEFAULT 0,
    safe_redirect_url INTEGER NOT NULL DEFAULT 0,
    requires_auth_header INTEGER NOT NULL DEFAULT 0,
    contains_long_term_cred INTEGER NOT NULL DEFAULT 0,
    ip_bound_suspected INTEGER NOT NULL DEFAULT 0,
    range_supported INTEGER NOT NULL DEFAULT 0,
    range_status_code INTEGER NOT NULL DEFAULT 0,
    recommended_mode TEXT NOT NULL DEFAULT 'proxy',
    failure_reason TEXT NOT NULL DEFAULT '',
    fallback_reason TEXT NOT NULL DEFAULT '',
    details_json TEXT NOT NULL DEFAULT '{}',
    checked_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    expires_at DATETIME
);

CREATE INDEX IF NOT EXISTS idx_upstream_transport_checks_up_checked
    ON upstream_transport_checks(upstream_id, checked_at DESC);
