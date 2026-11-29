-- Migration 0003: Virtual Library Federation, Upstream Library Mapping,
-- Cross-Upstream Deduplication & Lightweight SQLite Metadata Index.
-- Strictly non-destructive: preserves all existing users, upstreams, devices,
-- virtual_items, item_mappings, media_sources, favorites, and playback_history.

CREATE TABLE IF NOT EXISTS virtual_libraries (
    id TEXT PRIMARY KEY,
    slug TEXT NOT NULL UNIQUE,
    name TEXT NOT NULL,
    collection_type TEXT NOT NULL DEFAULT 'mixed' CHECK (collection_type IN ('movies', 'tvshows', 'mixed', 'music', 'boxsets', 'homevideos')),
    media_category TEXT NOT NULL DEFAULT 'mixed' CHECK (media_category IN ('movies', 'tvshows', 'anime', 'documentary', 'variety', 'mixed', 'custom')),
    icon TEXT NOT NULL DEFAULT 'film',
    sort_order INTEGER NOT NULL DEFAULT 0,
    enabled INTEGER NOT NULL DEFAULT 1,
    hidden INTEGER NOT NULL DEFAULT 0,
    is_system INTEGER NOT NULL DEFAULT 0,
    allowed_user_ids_json TEXT NOT NULL DEFAULT '[]',
    image_tags_json TEXT NOT NULL DEFAULT '{}',
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_virtual_libraries_order ON virtual_libraries(enabled, hidden, sort_order ASC);

-- Seed default virtual libraries idempotently using deterministic 32-hex IDs.
-- Administrators may rename, edit, reorder, hide, disable, or delete any of them.
INSERT OR IGNORE INTO virtual_libraries (id, slug, name, collection_type, media_category, icon, sort_order, enabled, hidden, is_system)
VALUES
    ('f1000000000000000000000000000001', 'movies',      'Movies',      'movies',  'movies',      'film',         10, 1, 0, 1),
    ('f1000000000000000000000000000002', 'tvshows',     'TV Shows',    'tvshows', 'tvshows',     'tv',           20, 1, 0, 1),
    ('f1000000000000000000000000000003', 'anime',       'Anime',       'mixed',   'anime',       'sparkles',     30, 1, 0, 1),
    ('f1000000000000000000000000000004', 'documentary', 'Documentary', 'mixed',   'documentary', 'clapperboard', 40, 1, 0, 1),
    ('f1000000000000000000000000000005', 'variety',     'Variety',     'tvshows', 'variety',     'mic',          50, 1, 0, 1);

CREATE TABLE IF NOT EXISTS upstream_libraries (
    id TEXT PRIMARY KEY,
    upstream_id TEXT NOT NULL REFERENCES upstreams(id) ON DELETE CASCADE,
    upstream_library_id TEXT NOT NULL,
    name TEXT NOT NULL,
    collection_type TEXT NOT NULL DEFAULT '',
    item_type TEXT NOT NULL DEFAULT 'CollectionFolder',
    suggested_virtual_library_id TEXT NOT NULL DEFAULT '',
    suggestion_confidence REAL NOT NULL DEFAULT 0.0,
    suggestion_reason TEXT NOT NULL DEFAULT '',
    item_count_reported INTEGER NOT NULL DEFAULT 0,
    last_seen_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(upstream_id, upstream_library_id)
);
CREATE INDEX IF NOT EXISTS idx_upstream_libraries_upstream ON upstream_libraries(upstream_id);

CREATE TABLE IF NOT EXISTS library_mappings (
    id TEXT PRIMARY KEY,
    upstream_id TEXT NOT NULL REFERENCES upstreams(id) ON DELETE CASCADE,
    upstream_library_id TEXT NOT NULL,
    virtual_library_id TEXT REFERENCES virtual_libraries(id) ON DELETE CASCADE,
    status TEXT NOT NULL DEFAULT 'mapped' CHECK (status IN ('mapped', 'ignored', 'unmapped')),
    mapping_source TEXT NOT NULL DEFAULT 'auto' CHECK (mapping_source IN ('auto', 'manual')),
    confidence REAL NOT NULL DEFAULT 1.0,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(upstream_id, upstream_library_id)
);
CREATE INDEX IF NOT EXISTS idx_library_mappings_vlib ON library_mappings(virtual_library_id, status);
CREATE INDEX IF NOT EXISTS idx_library_mappings_upstream ON library_mappings(upstream_id, status);

CREATE TABLE IF NOT EXISTS library_sync_state (
    id TEXT PRIMARY KEY,
    upstream_id TEXT NOT NULL REFERENCES upstreams(id) ON DELETE CASCADE,
    upstream_library_id TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'on_demand' CHECK (status IN ('idle', 'on_demand', 'syncing', 'completed', 'partial', 'failed')),
    sync_mode TEXT NOT NULL DEFAULT 'on_demand' CHECK (sync_mode IN ('on_demand', 'indexed')),
    indexed_items INTEGER NOT NULL DEFAULT 0,
    total_upstream_items INTEGER NOT NULL DEFAULT 0,
    progress_percent REAL NOT NULL DEFAULT 0.0,
    last_sync_started_at DATETIME,
    last_sync_completed_at DATETIME,
    last_incremental_at DATETIME,
    last_error TEXT NOT NULL DEFAULT '',
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(upstream_id, upstream_library_id)
);
CREATE INDEX IF NOT EXISTS idx_library_sync_state_status ON library_sync_state(status);

-- Non-destructive metadata index columns on virtual_items.
ALTER TABLE virtual_items ADD COLUMN media_type TEXT NOT NULL DEFAULT '';
ALTER TABLE virtual_items ADD COLUMN sort_name TEXT NOT NULL DEFAULT '';
ALTER TABLE virtual_items ADD COLUMN date_created TEXT NOT NULL DEFAULT '';
ALTER TABLE virtual_items ADD COLUMN premiere_date TEXT NOT NULL DEFAULT '';
ALTER TABLE virtual_items ADD COLUMN image_tags_json TEXT NOT NULL DEFAULT '{}';
ALTER TABLE virtual_items ADD COLUMN community_rating REAL NOT NULL DEFAULT 0.0;
ALTER TABLE virtual_items ADD COLUMN edition_tag TEXT NOT NULL DEFAULT '';
ALTER TABLE virtual_items ADD COLUMN overview TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_virtual_items_type_sort ON virtual_items(item_type, sort_name);
CREATE INDEX IF NOT EXISTS idx_virtual_items_date_created ON virtual_items(date_created DESC);
CREATE INDEX IF NOT EXISTS idx_virtual_items_premiere ON virtual_items(premiere_date DESC);
CREATE INDEX IF NOT EXISTS idx_virtual_items_title_year ON virtual_items(item_type, title, production_year);

-- Non-destructive index metadata columns on item_mappings.
ALTER TABLE item_mappings ADD COLUMN date_created TEXT NOT NULL DEFAULT '';
ALTER TABLE item_mappings ADD COLUMN premiere_date TEXT NOT NULL DEFAULT '';
ALTER TABLE item_mappings ADD COLUMN sort_name TEXT NOT NULL DEFAULT '';
ALTER TABLE item_mappings ADD COLUMN image_tags_json TEXT NOT NULL DEFAULT '{}';
ALTER TABLE item_mappings ADD COLUMN last_synced_at DATETIME;

CREATE INDEX IF NOT EXISTS idx_item_mappings_up_lib ON item_mappings(upstream_id, upstream_library_id, item_type);
CREATE INDEX IF NOT EXISTS idx_item_mappings_virtual_up ON item_mappings(virtual_item_id, upstream_id);
