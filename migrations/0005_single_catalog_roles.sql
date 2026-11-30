-- 0005_single_catalog_roles.sql
-- Transitions Relay to Single Catalog · Multi-Source Playback:
--   * Explicit per-upstream roles: primary_catalog (at most 1 globally), search_enabled, playback_enabled
--   * Separate API latency vs media TTFB & playback stability telemetry on upstream_health
--   * Richer real media quality metadata (audio_tracks, supports_direct_play) on media_sources
-- Preserves all historical tables, item_mappings, favorites, and playback_history intact.

ALTER TABLE upstreams ADD COLUMN primary_catalog INTEGER NOT NULL DEFAULT 0;
ALTER TABLE upstreams ADD COLUMN search_enabled INTEGER NOT NULL DEFAULT 1;
ALTER TABLE upstreams ADD COLUMN playback_enabled INTEGER NOT NULL DEFAULT 1;

CREATE UNIQUE INDEX IF NOT EXISTS idx_upstreams_single_primary_catalog
    ON upstreams(primary_catalog) WHERE primary_catalog = 1;

-- Seed existing 1111 upstream (or first enabled upstream if 1111 does not exist) as the single Primary Catalog.
UPDATE upstreams
SET primary_catalog = 1
WHERE id = (
    SELECT id FROM upstreams
    WHERE enabled = 1
    ORDER BY CASE WHEN lower(trim(name)) = '1111' THEN 0 ELSE 1 END, priority ASC, created_at ASC
    LIMIT 1
)
AND NOT EXISTS (SELECT 1 FROM upstreams WHERE primary_catalog = 1);

-- Separate Emby API response latency from media connection TTFB and actual playback stability.
ALTER TABLE upstream_health ADD COLUMN api_latency_ms INTEGER NOT NULL DEFAULT 0;
ALTER TABLE upstream_health ADD COLUMN media_ttfb_ms INTEGER NOT NULL DEFAULT 0;
ALTER TABLE upstream_health ADD COLUMN playback_success_count INTEGER NOT NULL DEFAULT 0;
ALTER TABLE upstream_health ADD COLUMN playback_failure_count INTEGER NOT NULL DEFAULT 0;

UPDATE upstream_health
SET api_latency_ms = latency_ms
WHERE api_latency_ms = 0 AND latency_ms > 0;

-- Richer media quality fields extracted from real MediaSources / MediaStreams / PlaybackInfo.
ALTER TABLE media_sources ADD COLUMN audio_tracks INTEGER NOT NULL DEFAULT 0;
ALTER TABLE media_sources ADD COLUMN supports_direct_play INTEGER NOT NULL DEFAULT 1;
