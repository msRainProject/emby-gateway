-- Migration 0007: Relay Local User State (authoritative per-user watch history,
-- resume tracking, cross-source playback metadata, and query indexes).
-- Strictly non-destructive: preserves 100% of existing playback_history and favorites rows.

ALTER TABLE playback_history ADD COLUMN runtime_ticks INTEGER NOT NULL DEFAULT 0;
ALTER TABLE playback_history ADD COLUMN last_upstream_id TEXT NOT NULL DEFAULT '';
ALTER TABLE playback_history ADD COLUMN last_media_source_id TEXT NOT NULL DEFAULT '';
ALTER TABLE playback_history ADD COLUMN last_session_id TEXT NOT NULL DEFAULT '';
ALTER TABLE playback_history ADD COLUMN last_device_id TEXT NOT NULL DEFAULT '';
ALTER TABLE playback_history ADD COLUMN last_edition_tag TEXT NOT NULL DEFAULT '';
ALTER TABLE playback_history ADD COLUMN last_event_at DATETIME;
ALTER TABLE playback_history ADD COLUMN play_counted_session_id TEXT NOT NULL DEFAULT '';

-- Backfill runtime_ticks for pre-existing playback_history rows from virtual_items.
UPDATE playback_history
SET runtime_ticks = COALESCE(
    (SELECT vi.runtime_ticks FROM virtual_items vi WHERE vi.id = playback_history.virtual_item_id),
    0
)
WHERE runtime_ticks = 0
  AND EXISTS (
    SELECT 1 FROM virtual_items vi
    WHERE vi.id = playback_history.virtual_item_id AND vi.runtime_ticks > 0
  );

-- Composite indexes for per-user Resume, NextUp, Favorites, Played, and container progress queries.
CREATE INDEX IF NOT EXISTS idx_playback_history_user_last_played ON playback_history(user_id, last_played_at DESC);
CREATE INDEX IF NOT EXISTS idx_playback_history_user_played ON playback_history(user_id, played, position_ticks);
CREATE INDEX IF NOT EXISTS idx_playback_history_user_item ON playback_history(user_id, virtual_item_id);
CREATE INDEX IF NOT EXISTS idx_favorites_user_created ON favorites(user_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_favorites_user_item ON favorites(user_id, virtual_item_id);
CREATE INDEX IF NOT EXISTS idx_virtual_items_series_season_ep ON virtual_items(series_virtual_id, season_number, episode_number);
CREATE INDEX IF NOT EXISTS idx_virtual_items_season_ep ON virtual_items(season_virtual_id, episode_number);
