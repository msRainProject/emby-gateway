package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// --- Virtual Libraries ---

func (s *Store) ListVirtualLibraries(ctx context.Context) ([]VirtualLibrary, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT id, slug, name, collection_type, media_category, icon, sort_order,
			enabled, hidden, is_system, allowed_user_ids_json, image_tags_json, created_at, updated_at
		FROM virtual_libraries
		ORDER BY sort_order ASC, name ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]VirtualLibrary, 0)
	for rows.Next() {
		var vl VirtualLibrary
		var enabled, hidden, isSystem int
		if err := rows.Scan(
			&vl.ID, &vl.Slug, &vl.Name, &vl.CollectionType, &vl.MediaCategory, &vl.Icon, &vl.SortOrder,
			&enabled, &hidden, &isSystem, &vl.AllowedUserIDsJSON, &vl.ImageTagsJSON, &vl.CreatedAt, &vl.UpdatedAt,
		); err != nil {
			return nil, err
		}
		vl.Enabled = enabled != 0
		vl.Hidden = hidden != 0
		vl.IsSystem = isSystem != 0
		out = append(out, vl)
	}
	return out, rows.Err()
}

func (s *Store) GetVirtualLibrary(ctx context.Context, id string) (*VirtualLibrary, error) {
	var vl VirtualLibrary
	var enabled, hidden, isSystem int
	err := s.reader.QueryRowContext(ctx, `
		SELECT id, slug, name, collection_type, media_category, icon, sort_order,
			enabled, hidden, is_system, allowed_user_ids_json, image_tags_json, created_at, updated_at
		FROM virtual_libraries WHERE id = ?`, id).Scan(
		&vl.ID, &vl.Slug, &vl.Name, &vl.CollectionType, &vl.MediaCategory, &vl.Icon, &vl.SortOrder,
		&enabled, &hidden, &isSystem, &vl.AllowedUserIDsJSON, &vl.ImageTagsJSON, &vl.CreatedAt, &vl.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	vl.Enabled = enabled != 0
	vl.Hidden = hidden != 0
	vl.IsSystem = isSystem != 0
	return &vl, nil
}

func (s *Store) CreateVirtualLibrary(ctx context.Context, vl *VirtualLibrary) error {
	now := time.Now().UTC()
	if vl.ID == "" {
		vl.ID = NewID()
	}
	if vl.Slug == "" {
		vl.Slug = "custom-" + vl.ID[:8]
	}
	if vl.CollectionType == "" {
		vl.CollectionType = "mixed"
	}
	if vl.MediaCategory == "" {
		vl.MediaCategory = "custom"
	}
	if vl.Icon == "" {
		vl.Icon = "folder"
	}
	if vl.AllowedUserIDsJSON == "" {
		vl.AllowedUserIDsJSON = "[]"
	}
	if vl.ImageTagsJSON == "" {
		vl.ImageTagsJSON = "{}"
	}
	vl.CreatedAt = now
	vl.UpdatedAt = now

	_, err := s.writer.ExecContext(ctx, `
		INSERT INTO virtual_libraries (
			id, slug, name, collection_type, media_category, icon, sort_order,
			enabled, hidden, is_system, allowed_user_ids_json, image_tags_json, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		vl.ID, vl.Slug, vl.Name, vl.CollectionType, vl.MediaCategory, vl.Icon, vl.SortOrder,
		boolToInt(vl.Enabled), boolToInt(vl.Hidden), boolToInt(vl.IsSystem),
		vl.AllowedUserIDsJSON, vl.ImageTagsJSON, now, now,
	)
	if isUniqueConstraintError(err) {
		return ErrConflict
	}
	return err
}

func (s *Store) UpdateVirtualLibrary(ctx context.Context, vl *VirtualLibrary) error {
	now := time.Now().UTC()
	vl.UpdatedAt = now
	if vl.AllowedUserIDsJSON == "" {
		vl.AllowedUserIDsJSON = "[]"
	}
	if vl.ImageTagsJSON == "" {
		vl.ImageTagsJSON = "{}"
	}
	res, err := s.writer.ExecContext(ctx, `
		UPDATE virtual_libraries SET
			name = ?, collection_type = ?, media_category = ?, icon = ?, sort_order = ?,
			enabled = ?, hidden = ?, allowed_user_ids_json = ?, image_tags_json = ?, updated_at = ?
		WHERE id = ?`,
		vl.Name, vl.CollectionType, vl.MediaCategory, vl.Icon, vl.SortOrder,
		boolToInt(vl.Enabled), boolToInt(vl.Hidden), vl.AllowedUserIDsJSON, vl.ImageTagsJSON, now, vl.ID,
	)
	if err != nil {
		if isUniqueConstraintError(err) {
			return ErrConflict
		}
		return err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) DeleteVirtualLibrary(ctx context.Context, id string) error {
	res, err := s.writer.ExecContext(ctx, `DELETE FROM virtual_libraries WHERE id = ?`, id)
	if err != nil {
		return err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) ReorderVirtualLibraries(ctx context.Context, orderedIDs []string) error {
	now := time.Now().UTC()
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Load all existing IDs in current sort order so unspecified rows get clean trailing sort_orders.
	rows, err := tx.QueryContext(ctx, `SELECT id FROM virtual_libraries ORDER BY sort_order ASC, name ASC, id ASC`)
	if err != nil {
		return err
	}
	var allIDs []string
	existing := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		allIDs = append(allIDs, id)
		existing[id] = true
	}
	_ = rows.Close()

	finalOrder := make([]string, 0, len(allIDs))
	seen := make(map[string]bool, len(allIDs))
	for _, raw := range orderedIDs {
		id := strings.TrimSpace(raw)
		if id != "" && existing[id] && !seen[id] {
			seen[id] = true
			finalOrder = append(finalOrder, id)
		}
	}
	for _, id := range allIDs {
		if !seen[id] {
			finalOrder = append(finalOrder, id)
		}
	}

	for i, id := range finalOrder {
		orderVal := (i + 1) * 10
		if _, err := tx.ExecContext(ctx, `UPDATE virtual_libraries SET sort_order = ?, updated_at = ? WHERE id = ?`, orderVal, now, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// --- Upstream Libraries ---

func (s *Store) UpsertUpstreamLibrary(ctx context.Context, ul *UpstreamLibrary) (*UpstreamLibrary, error) {
	now := time.Now().UTC()
	if ul.ID == "" {
		ul.ID = NewID()
	}
	if ul.ItemType == "" {
		ul.ItemType = "CollectionFolder"
	}
	ul.LastSeenAt = now
	ul.UpdatedAt = now
	if ul.CreatedAt.IsZero() {
		ul.CreatedAt = now
	}

	_, err := s.writer.ExecContext(ctx, `
		INSERT INTO upstream_libraries (
			id, upstream_id, upstream_library_id, name, collection_type, item_type,
			suggested_virtual_library_id, suggestion_confidence, suggestion_reason,
			item_count_reported, last_seen_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(upstream_id, upstream_library_id) DO UPDATE SET
			name = excluded.name,
			collection_type = CASE WHEN excluded.collection_type != '' THEN excluded.collection_type ELSE upstream_libraries.collection_type END,
			item_type = CASE WHEN excluded.item_type != '' THEN excluded.item_type ELSE upstream_libraries.item_type END,
			suggested_virtual_library_id = excluded.suggested_virtual_library_id,
			suggestion_confidence = excluded.suggestion_confidence,
			suggestion_reason = excluded.suggestion_reason,
			item_count_reported = CASE WHEN excluded.item_count_reported > 0 THEN excluded.item_count_reported ELSE upstream_libraries.item_count_reported END,
			last_seen_at = excluded.last_seen_at,
			updated_at = excluded.updated_at`,
		ul.ID, ul.UpstreamID, ul.UpstreamLibraryID, ul.Name, ul.CollectionType, ul.ItemType,
		ul.SuggestedVirtualLibraryID, ul.SuggestionConfidence, ul.SuggestionReason,
		ul.ItemCountReported, now, now, now,
	)
	if err != nil {
		return nil, err
	}
	return ul, nil
}

func (s *Store) ListUpstreamLibraries(ctx context.Context, upstreamID string) ([]UpstreamLibrary, error) {
	query := `
		SELECT ul.id, ul.upstream_id, u.name, ul.upstream_library_id, ul.name, ul.collection_type,
			ul.item_type, ul.suggested_virtual_library_id, ul.suggestion_confidence, ul.suggestion_reason,
			ul.item_count_reported, ul.last_seen_at, ul.created_at, ul.updated_at
		FROM upstream_libraries ul
		JOIN upstreams u ON u.id = ul.upstream_id`
	args := []any{}
	if upstreamID != "" {
		query += ` WHERE ul.upstream_id = ?`
		args = append(args, upstreamID)
	}
	query += ` ORDER BY u.priority ASC, u.name ASC, ul.name ASC`

	rows, err := s.reader.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]UpstreamLibrary, 0)
	for rows.Next() {
		var ul UpstreamLibrary
		if err := rows.Scan(
			&ul.ID, &ul.UpstreamID, &ul.UpstreamName, &ul.UpstreamLibraryID, &ul.Name, &ul.CollectionType,
			&ul.ItemType, &ul.SuggestedVirtualLibraryID, &ul.SuggestionConfidence, &ul.SuggestionReason,
			&ul.ItemCountReported, &ul.LastSeenAt, &ul.CreatedAt, &ul.UpdatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, ul)
	}
	return out, rows.Err()
}

func (s *Store) CountUpstreamLibrariesForUpstream(ctx context.Context, upstreamID string) (int, error) {
	var n int
	err := s.reader.QueryRowContext(ctx, `SELECT COUNT(1) FROM upstream_libraries WHERE upstream_id = ?`, upstreamID).Scan(&n)
	return n, err
}

// --- Library Mappings ---

func (s *Store) UpsertLibraryMapping(ctx context.Context, lm *LibraryMapping) error {
	now := time.Now().UTC()
	if lm.ID == "" {
		lm.ID = NewID()
	}
	if lm.Status == "" {
		lm.Status = "mapped"
	}
	if lm.MappingSource == "" {
		lm.MappingSource = "manual"
	}
	if lm.Status == "ignored" {
		lm.VirtualLibraryID = nil
	}
	lm.CreatedAt = now
	lm.UpdatedAt = now

	_, err := s.writer.ExecContext(ctx, `
		INSERT INTO library_mappings (
			id, upstream_id, upstream_library_id, virtual_library_id, status, mapping_source, confidence, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(upstream_id, upstream_library_id) DO UPDATE SET
			virtual_library_id = excluded.virtual_library_id,
			status = excluded.status,
			mapping_source = excluded.mapping_source,
			confidence = excluded.confidence,
			updated_at = excluded.updated_at`,
		lm.ID, lm.UpstreamID, lm.UpstreamLibraryID, lm.VirtualLibraryID, lm.Status, lm.MappingSource, lm.Confidence, now, now,
	)
	return err
}

// EnsureAutoLibraryMapping creates an automatic library mapping ONLY if no mapping row
// currently exists for (upstreamID, upstreamLibraryID). Never overwrites manual mappings or ignores.
func (s *Store) EnsureAutoLibraryMapping(ctx context.Context, upstreamID, upstreamLibraryID, virtualLibraryID string, confidence float64) (bool, error) {
	now := time.Now().UTC()
	res, err := s.writer.ExecContext(ctx, `
		INSERT OR IGNORE INTO library_mappings (
			id, upstream_id, upstream_library_id, virtual_library_id, status, mapping_source, confidence, created_at, updated_at
		) VALUES (?, ?, ?, ?, 'mapped', 'auto', ?, ?, ?)`,
		NewID(), upstreamID, upstreamLibraryID, virtualLibraryID, confidence, now, now,
	)
	if err != nil {
		return false, err
	}
	affected, _ := res.RowsAffected()
	return affected > 0, nil
}

func (s *Store) DeleteLibraryMapping(ctx context.Context, upstreamID, upstreamLibraryID string) error {
	_, err := s.writer.ExecContext(ctx, `DELETE FROM library_mappings WHERE upstream_id = ? AND upstream_library_id = ?`, upstreamID, upstreamLibraryID)
	return err
}

type LibraryMappingUpdate struct {
	UpstreamID        string
	UpstreamLibraryID string
	VirtualLibraryID  string
	Status            string // mapped | ignored | unmapped
	MappingSource     string
	Confidence        float64
}

func (s *Store) BatchSetLibraryMappings(ctx context.Context, updates []LibraryMappingUpdate) error {
	now := time.Now().UTC()
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	for _, u := range updates {
		upID := strings.TrimSpace(u.UpstreamID)
		libID := strings.TrimSpace(u.UpstreamLibraryID)
		if upID == "" || libID == "" {
			continue
		}
		switch u.Status {
		case "unmapped":
			// Persist an explicit manual-unmapped decision so subsequent auto-discovery respects
			// the administrator's choice instead of immediately re-auto-mapping the library.
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO library_mappings (
					id, upstream_id, upstream_library_id, virtual_library_id, status, mapping_source, confidence, created_at, updated_at
				) VALUES (?, ?, ?, NULL, 'unmapped', 'manual', 1.0, ?, ?)
				ON CONFLICT(upstream_id, upstream_library_id) DO UPDATE SET
					virtual_library_id = NULL,
					status = 'unmapped',
					mapping_source = 'manual',
					updated_at = excluded.updated_at`,
				NewID(), upID, libID, now, now,
			); err != nil {
				return err
			}
		case "ignored":
			src := u.MappingSource
			if src == "" {
				src = "manual"
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO library_mappings (
					id, upstream_id, upstream_library_id, virtual_library_id, status, mapping_source, confidence, created_at, updated_at
				) VALUES (?, ?, ?, NULL, 'ignored', ?, 1.0, ?, ?)
				ON CONFLICT(upstream_id, upstream_library_id) DO UPDATE SET
					virtual_library_id = NULL,
					status = 'ignored',
					mapping_source = excluded.mapping_source,
					updated_at = excluded.updated_at`,
				NewID(), upID, libID, src, now, now,
			); err != nil {
				return err
			}
		default: // "mapped"
			vlibID := strings.TrimSpace(u.VirtualLibraryID)
			if vlibID == "" {
				return errors.New("virtual_library_id is required for mapped status")
			}
			src := u.MappingSource
			if src == "" {
				src = "manual"
			}
			conf := u.Confidence
			if conf <= 0 {
				conf = 1.0
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO library_mappings (
					id, upstream_id, upstream_library_id, virtual_library_id, status, mapping_source, confidence, created_at, updated_at
				) VALUES (?, ?, ?, ?, 'mapped', ?, ?, ?, ?)
				ON CONFLICT(upstream_id, upstream_library_id) DO UPDATE SET
					virtual_library_id = excluded.virtual_library_id,
					status = 'mapped',
					mapping_source = excluded.mapping_source,
					confidence = excluded.confidence,
					updated_at = excluded.updated_at`,
				NewID(), upID, libID, vlibID, src, conf, now, now,
			); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func (s *Store) ListLibraryMappings(ctx context.Context, virtualLibraryID, upstreamID string) ([]LibraryMapping, error) {
	query := `
		SELECT lm.id, lm.upstream_id, u.name, lm.upstream_library_id,
			COALESCE(ul.name, lm.upstream_library_id), COALESCE(ul.collection_type, ''),
			lm.virtual_library_id, lm.status, lm.mapping_source, lm.confidence, lm.created_at, lm.updated_at
		FROM library_mappings lm
		JOIN upstreams u ON u.id = lm.upstream_id
		LEFT JOIN upstream_libraries ul ON ul.upstream_id = lm.upstream_id AND ul.upstream_library_id = lm.upstream_library_id
		WHERE 1=1`
	args := []any{}
	if virtualLibraryID != "" {
		query += ` AND lm.virtual_library_id = ?`
		args = append(args, virtualLibraryID)
	}
	if upstreamID != "" {
		query += ` AND lm.upstream_id = ?`
		args = append(args, upstreamID)
	}
	query += ` ORDER BY u.priority ASC, u.name ASC, ul.name ASC`

	rows, err := s.reader.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]LibraryMapping, 0)
	for rows.Next() {
		var lm LibraryMapping
		var vlibID sql.NullString
		if err := rows.Scan(
			&lm.ID, &lm.UpstreamID, &lm.UpstreamName, &lm.UpstreamLibraryID,
			&lm.UpstreamLibName, &lm.CollectionType,
			&vlibID, &lm.Status, &lm.MappingSource, &lm.Confidence, &lm.CreatedAt, &lm.UpdatedAt,
		); err != nil {
			return nil, err
		}
		if vlibID.Valid {
			v := vlibID.String
			lm.VirtualLibraryID = &v
		}
		out = append(out, lm)
	}
	return out, rows.Err()
}

// --- Library Sync State ---

func (s *Store) UpsertLibrarySyncState(ctx context.Context, st *LibrarySyncState) error {
	now := time.Now().UTC()
	if st.ID == "" {
		st.ID = NewID()
	}
	if st.Status == "" {
		st.Status = "on_demand"
	}
	if st.SyncMode == "" {
		st.SyncMode = "on_demand"
	}
	st.UpdatedAt = now

	_, err := s.writer.ExecContext(ctx, `
		INSERT INTO library_sync_state (
			id, upstream_id, upstream_library_id, status, sync_mode,
			indexed_items, total_upstream_items, progress_percent,
			last_sync_started_at, last_sync_completed_at, last_incremental_at, last_error, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(upstream_id, upstream_library_id) DO UPDATE SET
			status = excluded.status,
			sync_mode = excluded.sync_mode,
			indexed_items = excluded.indexed_items,
			total_upstream_items = excluded.total_upstream_items,
			progress_percent = excluded.progress_percent,
			last_sync_started_at = COALESCE(excluded.last_sync_started_at, library_sync_state.last_sync_started_at),
			last_sync_completed_at = COALESCE(excluded.last_sync_completed_at, library_sync_state.last_sync_completed_at),
			last_incremental_at = COALESCE(excluded.last_incremental_at, library_sync_state.last_incremental_at),
			last_error = excluded.last_error,
			updated_at = excluded.updated_at`,
		st.ID, st.UpstreamID, st.UpstreamLibraryID, st.Status, st.SyncMode,
		st.IndexedItems, st.TotalUpstreamItems, st.ProgressPercent,
		st.LastSyncStartedAt, st.LastSyncCompletedAt, st.LastIncrementalAt, st.LastError, now,
	)
	return err
}

func (s *Store) EnsureLibrarySyncState(ctx context.Context, upstreamID, upstreamLibraryID string) error {
	now := time.Now().UTC()
	_, err := s.writer.ExecContext(ctx, `
		INSERT OR IGNORE INTO library_sync_state (
			id, upstream_id, upstream_library_id, status, sync_mode,
			indexed_items, total_upstream_items, progress_percent, last_error, updated_at
		) VALUES (?, ?, ?, 'on_demand', 'on_demand', 0, 0, 0, '', ?)`,
		NewID(), upstreamID, upstreamLibraryID, now,
	)
	return err
}

func (s *Store) GetLibrarySyncState(ctx context.Context, upstreamID, upstreamLibraryID string) (*LibrarySyncState, error) {
	var st LibrarySyncState
	var started, completed, inc sql.NullTime
	err := s.reader.QueryRowContext(ctx, `
		SELECT id, upstream_id, upstream_library_id, status, sync_mode,
			indexed_items, total_upstream_items, progress_percent,
			last_sync_started_at, last_sync_completed_at, last_incremental_at, last_error, updated_at
		FROM library_sync_state
		WHERE upstream_id = ? AND upstream_library_id = ?`, upstreamID, upstreamLibraryID).Scan(
		&st.ID, &st.UpstreamID, &st.UpstreamLibraryID, &st.Status, &st.SyncMode,
		&st.IndexedItems, &st.TotalUpstreamItems, &st.ProgressPercent,
		&started, &completed, &inc, &st.LastError, &st.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if started.Valid {
		t := started.Time
		st.LastSyncStartedAt = &t
	}
	if completed.Valid {
		t := completed.Time
		st.LastSyncCompletedAt = &t
	}
	if inc.Valid {
		t := inc.Time
		st.LastIncrementalAt = &t
	}
	return &st, nil
}

func (s *Store) ListLibrarySyncStates(ctx context.Context) ([]LibrarySyncState, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT id, upstream_id, upstream_library_id, status, sync_mode,
			indexed_items, total_upstream_items, progress_percent,
			last_sync_started_at, last_sync_completed_at, last_incremental_at, last_error, updated_at
		FROM library_sync_state
		ORDER BY updated_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]LibrarySyncState, 0)
	for rows.Next() {
		var st LibrarySyncState
		var started, completed, inc sql.NullTime
		if err := rows.Scan(
			&st.ID, &st.UpstreamID, &st.UpstreamLibraryID, &st.Status, &st.SyncMode,
			&st.IndexedItems, &st.TotalUpstreamItems, &st.ProgressPercent,
			&started, &completed, &inc, &st.LastError, &st.UpdatedAt,
		); err != nil {
			return nil, err
		}
		if started.Valid {
			t := started.Time
			st.LastSyncStartedAt = &t
		}
		if completed.Valid {
			t := completed.Time
			st.LastSyncCompletedAt = &t
		}
		if inc.Valid {
			t := inc.Time
			st.LastIncrementalAt = &t
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// --- Virtual Library Aggregated Counts & Media Sources ---

func (s *Store) GetVirtualLibraryItemCounts(ctx context.Context) (map[string]VirtualLibraryItemCounts, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT lm.virtual_library_id,
			COUNT(im.id) AS total_mapped,
			COUNT(DISTINCT im.virtual_item_id) AS deduped_count
		FROM library_mappings lm
		JOIN item_mappings im
			ON im.upstream_id = lm.upstream_id
			AND im.upstream_library_id = lm.upstream_library_id
		WHERE lm.status = 'mapped'
			AND lm.virtual_library_id IS NOT NULL
			AND im.item_type IN ('Movie', 'Series')
		GROUP BY lm.virtual_library_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]VirtualLibraryItemCounts)
	for rows.Next() {
		var vlibID string
		var counts VirtualLibraryItemCounts
		if err := rows.Scan(&vlibID, &counts.TotalMappedItems, &counts.DedupedItems); err != nil {
			return nil, err
		}
		out[vlibID] = counts
	}
	return out, rows.Err()
}

func (s *Store) ListMediaSourcesByVirtualItemID(ctx context.Context, virtualItemID string) ([]MediaSourceRecord, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT id, virtual_item_id, upstream_id, upstream_item_id, upstream_media_source_id,
			container, protocol, bitrate, size_bytes, width, height, video_codec, hdr_format,
			audio_codec, audio_tracks, subtitle_count, supports_direct_play, edition_tag, raw_source_json, updated_at
		FROM media_sources
		WHERE virtual_item_id = ?
		ORDER BY height DESC, bitrate DESC, updated_at DESC`, virtualItemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]MediaSourceRecord, 0)
	for rows.Next() {
		var ms MediaSourceRecord
		var directPlay int
		if err := rows.Scan(
			&ms.ID, &ms.VirtualItemID, &ms.UpstreamID, &ms.UpstreamItemID, &ms.UpstreamMediaSourceID,
			&ms.Container, &ms.Protocol, &ms.Bitrate, &ms.SizeBytes, &ms.Width, &ms.Height, &ms.VideoCodec,
			&ms.HDRFormat, &ms.AudioCodec, &ms.AudioTracks, &ms.SubtitleCount, &directPlay, &ms.EditionTag, &ms.RawSourceJSON, &ms.UpdatedAt,
		); err != nil {
			return nil, err
		}
		ms.SupportsDirectPlay = directPlay != 0
		out = append(out, ms)
	}
	return out, rows.Err()
}

func (s *Store) FindRepresentativeMappingForVirtualLibrary(
	ctx context.Context,
	allowedPairs []UpstreamLibraryPair,
) (*ItemMapping, error) {
	if len(allowedPairs) == 0 {
		return nil, ErrNotFound
	}
	pairClause, pairArgs := buildPairFilter("im", allowedPairs)
	query := `
		SELECT im.id, im.virtual_item_id, im.upstream_id, im.upstream_item_id, im.upstream_library_id,
			im.item_type, im.date_created, im.premiere_date, im.sort_name, im.image_tags_json,
			im.match_confidence, im.match_method, im.manual_override, im.last_synced_at, im.created_at, im.updated_at
		FROM item_mappings im
		JOIN upstreams u ON u.id = im.upstream_id
		WHERE (` + pairClause + `) AND im.item_type IN ('Movie', 'Series')
		ORDER BY CASE WHEN im.image_tags_json != '' AND im.image_tags_json != '{}' THEN 0 ELSE 1 END,
			u.priority ASC, im.date_created DESC
		LIMIT 1`
	var m ItemMapping
	var manual int
	var lastSynced sql.NullTime
	err := s.reader.QueryRowContext(ctx, query, pairArgs...).Scan(
		&m.ID, &m.VirtualItemID, &m.UpstreamID, &m.UpstreamItemID, &m.UpstreamLibraryID,
		&m.ItemType, &m.DateCreated, &m.PremiereDate, &m.SortName, &m.ImageTagsJSON,
		&m.MatchConfidence, &m.MatchMethod, &manual, &lastSynced, &m.CreatedAt, &m.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	m.ManualOverride = manual != 0
	if lastSynced.Valid {
		t := lastSynced.Time
		m.LastSyncedAt = &t
	}
	return &m, nil
}

// QueryIndexedVirtualItems executes a single globally deduplicated, sorted, paginated query
// over locally indexed virtual_items strictly scoped to the caller's authorized (upstream_id,
// upstream_library_id) pairs.
func (s *Store) QueryIndexedVirtualItems(ctx context.Context, p IndexedQueryParams) (*IndexedQueryResult, error) {
	if len(p.AllowedPairs) == 0 {
		return &IndexedQueryResult{Items: []VirtualItem{}, TotalRecordCount: 0}, nil
	}

	var (
		whereParts []string
		args       []any
		joins      []string
	)

	pairClause, pairArgs := buildPairFilter("im", p.AllowedPairs)
	whereParts = append(whereParts, "("+pairClause+")")
	args = append(args, pairArgs...)

	if len(p.ItemTypes) > 0 {
		ph := make([]string, 0, len(p.ItemTypes))
		for _, t := range p.ItemTypes {
			ph = append(ph, "?")
			args = append(args, strings.ToLower(strings.TrimSpace(t)))
		}
		whereParts = append(whereParts, "LOWER(vi.item_type) IN ("+strings.Join(ph, ",")+")")
	}

	if len(p.ExcludeTypes) > 0 {
		ph := make([]string, 0, len(p.ExcludeTypes))
		for _, t := range p.ExcludeTypes {
			ph = append(ph, "?")
			args = append(args, strings.ToLower(strings.TrimSpace(t)))
		}
		whereParts = append(whereParts, "LOWER(vi.item_type) NOT IN ("+strings.Join(ph, ",")+")")
	}

	if p.SeriesVID != "" {
		whereParts = append(whereParts, "vi.series_virtual_id = ?")
		args = append(args, p.SeriesVID)
	}
	if p.SeasonVID != "" {
		whereParts = append(whereParts, "vi.season_virtual_id = ?")
		args = append(args, p.SeasonVID)
	}

	if len(p.VirtualIDs) > 0 {
		ph := make([]string, 0, len(p.VirtualIDs))
		for _, id := range p.VirtualIDs {
			ph = append(ph, "?")
			args = append(args, id)
		}
		whereParts = append(whereParts, "vi.id IN ("+strings.Join(ph, ",")+")")
	}

	if len(p.Years) > 0 {
		ph := make([]string, 0, len(p.Years))
		for _, y := range p.Years {
			ph = append(ph, "?")
			args = append(args, y)
		}
		whereParts = append(whereParts, "vi.production_year IN ("+strings.Join(ph, ",")+")")
	}

	if st := strings.TrimSpace(p.SearchTerm); st != "" {
		like := "%" + escapeSQLiteLike(strings.ToLower(st)) + "%"
		whereParts = append(whereParts, "(LOWER(vi.title) LIKE ? ESCAPE '\\' OR LOWER(vi.original_title) LIKE ? ESCAPE '\\' OR LOWER(vi.sort_name) LIKE ? ESCAPE '\\')")
		args = append(args, like, like, like)
	}

	if nsw := strings.TrimSpace(p.NameStartsWith); nsw != "" {
		like := escapeSQLiteLike(strings.ToLower(nsw)) + "%"
		whereParts = append(whereParts, "(LOWER(COALESCE(NULLIF(vi.sort_name, ''), vi.title)) LIKE ? ESCAPE '\\')")
		args = append(args, like)
	}

	if p.IsFavoriteOnly && p.UserID != "" {
		joins = append(joins, "JOIN favorites fav ON fav.virtual_item_id = vi.id AND fav.user_id = ?")
		// Prepend favorite join arg before WHERE args!
		args = append([]any{p.UserID}, args...)
	}

	baseFrom := "FROM virtual_items vi JOIN item_mappings im ON im.virtual_item_id = vi.id"
	if len(joins) > 0 {
		baseFrom += " " + strings.Join(joins, " ")
	}
	whereSQL := "WHERE " + strings.Join(whereParts, " AND ")

	var total int
	countSQL := "SELECT COUNT(DISTINCT vi.id) " + baseFrom + " " + whereSQL
	if err := s.reader.QueryRowContext(ctx, countSQL, args...).Scan(&total); err != nil {
		return nil, fmt.Errorf("count indexed virtual items: %w", err)
	}
	if total == 0 {
		return &IndexedQueryResult{Items: []VirtualItem{}, TotalRecordCount: 0}, nil
	}

	orderSQL := buildIndexedOrderBy(p.SortBy, p.SortDescending)
	dataSQL := `
		SELECT vi.id, vi.item_type, vi.media_type, vi.title, vi.original_title, vi.sort_name,
			vi.production_year, vi.runtime_ticks, vi.date_created, vi.premiere_date,
			vi.community_rating, vi.edition_tag, vi.overview, vi.image_tags_json,
			vi.tmdb_id, vi.imdb_id, vi.tvdb_id, vi.parent_virtual_id, vi.series_virtual_id,
			vi.season_virtual_id, vi.season_number, vi.episode_number, vi.metadata_json,
			vi.created_at, vi.updated_at
		` + baseFrom + " " + whereSQL + `
		GROUP BY vi.id
		` + orderSQL

	queryArgs := make([]any, 0, len(args)+2)
	queryArgs = append(queryArgs, args...)
	if p.Limit > 0 {
		dataSQL += " LIMIT ? OFFSET ?"
		offset := p.StartIndex
		if offset < 0 {
			offset = 0
		}
		queryArgs = append(queryArgs, p.Limit, offset)
	} else if p.StartIndex > 0 {
		dataSQL += " LIMIT -1 OFFSET ?"
		queryArgs = append(queryArgs, p.StartIndex)
	}

	rows, err := s.reader.QueryContext(ctx, dataSQL, queryArgs...)
	if err != nil {
		return nil, fmt.Errorf("query indexed virtual items: %w", err)
	}
	defer rows.Close()

	items := make([]VirtualItem, 0)
	for rows.Next() {
		var vi VirtualItem
		if err := rows.Scan(
			&vi.ID, &vi.ItemType, &vi.MediaType, &vi.Title, &vi.OriginalTitle, &vi.SortName,
			&vi.ProductionYear, &vi.RuntimeTicks, &vi.DateCreated, &vi.PremiereDate,
			&vi.CommunityRating, &vi.EditionTag, &vi.Overview, &vi.ImageTagsJSON,
			&vi.TMDBID, &vi.IMDbID, &vi.TVDBID, &vi.ParentVirtualID, &vi.SeriesVirtualID,
			&vi.SeasonVirtualID, &vi.SeasonNumber, &vi.EpisodeNumber, &vi.MetadataJSON,
			&vi.CreatedAt, &vi.UpdatedAt,
		); err != nil {
			return nil, err
		}
		items = append(items, vi)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return &IndexedQueryResult{
		Items:            items,
		TotalRecordCount: total,
	}, nil
}

func buildPairFilter(alias string, pairs []UpstreamLibraryPair) (string, []any) {
	parts := make([]string, 0, len(pairs))
	args := make([]any, 0, len(pairs)*2)
	for _, pair := range pairs {
		if pair.UpstreamLibraryID == "" {
			parts = append(parts, alias+".upstream_id = ?")
			args = append(args, pair.UpstreamID)
		} else {
			parts = append(parts, "("+alias+".upstream_id = ? AND "+alias+".upstream_library_id = ?)")
			args = append(args, pair.UpstreamID, pair.UpstreamLibraryID)
		}
	}
	return strings.Join(parts, " OR "), args
}

func buildIndexedOrderBy(sortBy string, desc bool) string {
	dir := "ASC"
	if desc {
		dir = "DESC"
	}
	// SortBy may be comma-separated (e.g. "DateCreated,SortName"). Take the primary key.
	primary := strings.ToLower(strings.TrimSpace(sortBy))
	if idx := strings.IndexByte(primary, ','); idx >= 0 {
		primary = strings.TrimSpace(primary[:idx])
	}
	switch primary {
	case "datecreated":
		return fmt.Sprintf("ORDER BY MAX(COALESCE(NULLIF(im.date_created, ''), vi.date_created)) %s, COALESCE(NULLIF(vi.sort_name, ''), vi.title) COLLATE NOCASE ASC, vi.id ASC", dir)
	case "premieredate":
		return fmt.Sprintf("ORDER BY COALESCE(NULLIF(vi.premiere_date, ''), printf('%%04d', vi.production_year)) %s, COALESCE(NULLIF(vi.sort_name, ''), vi.title) COLLATE NOCASE ASC, vi.id ASC", dir)
	case "productionyear":
		return fmt.Sprintf("ORDER BY vi.production_year %s, COALESCE(NULLIF(vi.sort_name, ''), vi.title) COLLATE NOCASE ASC, vi.id ASC", dir)
	case "communityrating":
		return fmt.Sprintf("ORDER BY vi.community_rating %s, COALESCE(NULLIF(vi.sort_name, ''), vi.title) COLLATE NOCASE ASC, vi.id ASC", dir)
	case "runtime":
		return fmt.Sprintf("ORDER BY vi.runtime_ticks %s, COALESCE(NULLIF(vi.sort_name, ''), vi.title) COLLATE NOCASE ASC, vi.id ASC", dir)
	case "parentindexnumber", "indexnumber":
		return fmt.Sprintf("ORDER BY vi.season_number %s, vi.episode_number %s, COALESCE(NULLIF(vi.sort_name, ''), vi.title) COLLATE NOCASE ASC, vi.id ASC", dir, dir)
	case "random":
		return "ORDER BY RANDOM()"
	default: // SortName, Name, IsFolderOrSortName, empty
		return fmt.Sprintf("ORDER BY COALESCE(NULLIF(vi.sort_name, ''), vi.title) COLLATE NOCASE %s, vi.id ASC", dir)
	}
}

// RecoverStaleLibrarySyncs resets any leftover status='syncing' rows from a crashed/restarted
// process into 'partial' (if items were indexed) or 'failed' so periodic/manual syncs can resume.
func (s *Store) RecoverStaleLibrarySyncs(ctx context.Context) (int64, error) {
	now := time.Now().UTC()
	res, err := s.writer.ExecContext(ctx, `
		UPDATE library_sync_state
		SET status = CASE WHEN indexed_items > 0 THEN 'partial' ELSE 'failed' END,
			last_error = CASE WHEN last_error = '' THEN 'interrupted by server restart' ELSE last_error END,
			updated_at = ?
		WHERE status = 'syncing'`, now)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// CountIndexedDedupedItemsForPairs returns the deduplicated top-level Movie/Series count strictly
// across the caller's authorized (upstream_id, upstream_library_id) pairs.
func (s *Store) CountIndexedDedupedItemsForPairs(ctx context.Context, pairs []UpstreamLibraryPair) (int, error) {
	if len(pairs) == 0 {
		return 0, nil
	}
	pairClause, args := buildPairFilter("im", pairs)
	var count int
	err := s.reader.QueryRowContext(ctx, `
		SELECT COUNT(DISTINCT vi.id)
		FROM virtual_items vi
		JOIN item_mappings im ON im.virtual_item_id = vi.id
		WHERE LOWER(vi.item_type) IN ('movie', 'series')
			AND (`+pairClause+`)`, args...).Scan(&count)
	return count, err
}

// UpstreamLibraryExists returns true if (upstreamID, upstreamLibraryID) has been discovered in upstream_libraries.
func (s *Store) UpstreamLibraryExists(ctx context.Context, upstreamID, upstreamLibraryID string) (bool, error) {
	var exists int
	err := s.reader.QueryRowContext(ctx, `
		SELECT 1 FROM upstream_libraries WHERE upstream_id = ? AND upstream_library_id = ? LIMIT 1`,
		upstreamID, upstreamLibraryID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// GetMappedVirtualLibraryID returns the mapped virtual_library_id for (upstreamID, upstreamLibraryID),
// or empty string if unmapped/ignored.
func (s *Store) GetMappedVirtualLibraryID(ctx context.Context, upstreamID, upstreamLibraryID string) string {
	if upstreamID == "" || upstreamLibraryID == "" {
		return ""
	}
	var vlibID sql.NullString
	err := s.reader.QueryRowContext(ctx, `
		SELECT virtual_library_id FROM library_mappings
		WHERE upstream_id = ? AND upstream_library_id = ? AND status = 'mapped'`,
		upstreamID, upstreamLibraryID).Scan(&vlibID)
	if err != nil || !vlibID.Valid {
		return ""
	}
	return vlibID.String
}

func escapeSQLiteLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

func isUniqueConstraintError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint failed") || strings.Contains(msg, "constraint failed: unique")
}

// ParseUserIDAllowlist decodes allowed_user_ids_json cleanly; empty means all authorized users.
func ParseUserIDAllowlist(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" || trimmed == "null" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return nil
	}
	clean := make([]string, 0, len(out))
	for _, id := range out {
		if s := strings.TrimSpace(id); s != "" {
			clean = append(clean, s)
		}
	}
	if len(clean) == 0 {
		return nil
	}
	return clean
}

// AggregatedMediaListParams configures the Admin deduplicated media & multi-source explorer query.
type AggregatedMediaListParams struct {
	Search           string
	VirtualLibraryID string
	ItemTypes        []string
	MultiSourceOnly  bool
	Limit            int
	Offset           int
}

// AggregatedMediaListRow pairs a deduplicated VirtualItem with its distinct upstream count.
type AggregatedMediaListRow struct {
	Item          VirtualItem
	UpstreamCount int
}

// AggregatedMediaListResult returns paginated deduplicated media items and exact totals.
type AggregatedMediaListResult struct {
	Rows             []AggregatedMediaListRow
	Total            int
	MultiSourceTotal int
}

// ListAggregatedVirtualItems lists deduplicated virtual_items ranked by number of mapped upstreams,
// supporting search across title/original_title/TMDB/IMDb/TVDB, virtual library filtering, and
// multi-source-only filtering.
func (s *Store) ListAggregatedVirtualItems(ctx context.Context, p AggregatedMediaListParams) (*AggregatedMediaListResult, error) {
	itemTypes := p.ItemTypes
	if len(itemTypes) == 0 {
		itemTypes = []string{"movie", "series"}
	}
	lowerTypes := make([]string, 0, len(itemTypes))
	for _, t := range itemTypes {
		if lt := strings.ToLower(strings.TrimSpace(t)); lt != "" {
			lowerTypes = append(lowerTypes, lt)
		}
	}
	if len(lowerTypes) == 0 {
		lowerTypes = []string{"movie", "series"}
	}

	limit := p.Limit
	if limit <= 0 {
		limit = 24
	}
	if limit > 100 {
		limit = 100
	}
	offset := p.Offset
	if offset < 0 {
		offset = 0
	}

	fromSQL := `FROM virtual_items vi JOIN item_mappings im ON im.virtual_item_id = vi.id`
	whereParts := make([]string, 0, 4)
	args := make([]any, 0, 8)

	if vlid := strings.TrimSpace(p.VirtualLibraryID); vlid != "" {
		whereParts = append(whereParts, `EXISTS (
			SELECT 1 FROM item_mappings im_vl
			JOIN library_mappings lm_vl
				ON lm_vl.upstream_id = im_vl.upstream_id
				AND lm_vl.upstream_library_id = im_vl.upstream_library_id
				AND lm_vl.status = 'mapped'
			WHERE im_vl.virtual_item_id = vi.id
				AND lm_vl.virtual_library_id = ?
		)`)
		args = append(args, vlid)
	}

	placeholders := make([]string, len(lowerTypes))
	for i, lt := range lowerTypes {
		placeholders[i] = "?"
		args = append(args, lt)
	}
	whereParts = append(whereParts, "LOWER(vi.item_type) IN ("+strings.Join(placeholders, ",")+")")

	if term := strings.TrimSpace(p.Search); term != "" {
		like := "%" + escapeSQLiteLike(term) + "%"
		whereParts = append(whereParts, `(vi.title LIKE ? ESCAPE '\' OR vi.original_title LIKE ? ESCAPE '\' OR vi.tmdb_id = ? OR LOWER(vi.imdb_id) = LOWER(?) OR vi.tvdb_id = ?)`)
		args = append(args, like, like, term, term, term)
	}

	whereSQL := "WHERE " + strings.Join(whereParts, " AND ")

	var totalAll, totalMulti int
	if err := s.reader.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(SUM(CASE WHEN up_cnt >= 2 THEN 1 ELSE 0 END), 0)
		FROM (
			SELECT vi.id, COUNT(DISTINCT im.upstream_id) AS up_cnt
			`+fromSQL+`
			`+whereSQL+`
			GROUP BY vi.id
		)`, args...).Scan(&totalAll, &totalMulti); err != nil {
		return nil, fmt.Errorf("count aggregated virtual items: %w", err)
	}

	havingSQL := ""
	total := totalAll
	if p.MultiSourceOnly {
		havingSQL = "HAVING COUNT(DISTINCT im.upstream_id) >= 2"
		total = totalMulti
	}

	dataArgs := make([]any, 0, len(args)+2)
	dataArgs = append(dataArgs, args...)
	dataArgs = append(dataArgs, limit, offset)

	rows, err := s.reader.QueryContext(ctx, `
		SELECT
			vi.id, vi.item_type, vi.media_type, vi.title, vi.original_title, vi.sort_name,
			vi.production_year, vi.runtime_ticks, vi.date_created, vi.premiere_date,
			vi.community_rating, vi.edition_tag, vi.overview, vi.image_tags_json,
			vi.tmdb_id, vi.imdb_id, vi.tvdb_id, vi.parent_virtual_id, vi.series_virtual_id,
			vi.season_virtual_id, vi.season_number, vi.episode_number, vi.metadata_json,
			vi.created_at, vi.updated_at,
			COUNT(DISTINCT im.upstream_id) AS up_cnt
		`+fromSQL+`
		`+whereSQL+`
		GROUP BY vi.id
		`+havingSQL+`
		ORDER BY up_cnt DESC, vi.production_year DESC, COALESCE(NULLIF(vi.sort_name, ''), vi.title) COLLATE NOCASE ASC, vi.id ASC
		LIMIT ? OFFSET ?`, dataArgs...)
	if err != nil {
		return nil, fmt.Errorf("list aggregated virtual items: %w", err)
	}
	defer rows.Close()

	outRows := make([]AggregatedMediaListRow, 0)
	for rows.Next() {
		var row AggregatedMediaListRow
		if err := rows.Scan(
			&row.Item.ID, &row.Item.ItemType, &row.Item.MediaType, &row.Item.Title, &row.Item.OriginalTitle, &row.Item.SortName,
			&row.Item.ProductionYear, &row.Item.RuntimeTicks, &row.Item.DateCreated, &row.Item.PremiereDate,
			&row.Item.CommunityRating, &row.Item.EditionTag, &row.Item.Overview, &row.Item.ImageTagsJSON,
			&row.Item.TMDBID, &row.Item.IMDbID, &row.Item.TVDBID, &row.Item.ParentVirtualID, &row.Item.SeriesVirtualID,
			&row.Item.SeasonVirtualID, &row.Item.SeasonNumber, &row.Item.EpisodeNumber, &row.Item.MetadataJSON,
			&row.Item.CreatedAt, &row.Item.UpdatedAt,
			&row.UpstreamCount,
		); err != nil {
			return nil, err
		}
		outRows = append(outRows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return &AggregatedMediaListResult{
		Rows:             outRows,
		Total:            total,
		MultiSourceTotal: totalMulti,
	}, nil
}
