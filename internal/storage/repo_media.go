package storage

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"relay/internal/matcher"
)

func isDeduplicableMediaType(itemType string) bool {
	switch strings.ToLower(strings.TrimSpace(itemType)) {
	case "movie", "series", "season", "episode":
		return true
	default:
		return false
	}
}

// ResolveOrCreateVirtualItem atomically finds or creates a stable VirtualItemID
// for an upstream item (upstream_id, upstream_item_id). When no direct mapping exists
// yet for a Movie/Series/Season/Episode, it performs conservative cross-upstream
// deduplication via internal/matcher (TMDB/IMDb/TVDB ID, unified TV hierarchy, or
// normalized title+year+runtime) so duplicate copies across upstreams share one persistent
// VirtualItemID while low-confidence or distinct editions stay separate.
func (s *Store) ResolveOrCreateVirtualItem(ctx context.Context, upstreamID, upstreamItemID, upstreamLibraryID string, vi *VirtualItem) (string, error) {
	return s.ResolveOrCreateVirtualItemWithDedup(ctx, upstreamID, upstreamItemID, upstreamLibraryID, vi, true)
}

// ResolveOrCreateVirtualItemWithDedup behaves like ResolveOrCreateVirtualItem, allowing callers
// (such as federated search with deduplication disabled) to opt out of cross-upstream merging.
func (s *Store) ResolveOrCreateVirtualItemWithDedup(ctx context.Context, upstreamID, upstreamItemID, upstreamLibraryID string, vi *VirtualItem, allowDedup bool) (string, error) {
	now := time.Now().UTC()
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()

	var existingVirtualID string
	err = tx.QueryRowContext(ctx, `
		SELECT virtual_item_id FROM item_mappings WHERE upstream_id = ? AND upstream_item_id = ?`,
		upstreamID, upstreamItemID).Scan(&existingVirtualID)
	if err == nil {
		if vi != nil {
			updateVirtualItemTx(ctx, tx, existingVirtualID, vi, now)
		}
		updateItemMappingTx(ctx, tx, upstreamID, upstreamItemID, upstreamLibraryID, vi, now)
		if err := tx.Commit(); err != nil {
			return "", err
		}
		return existingVirtualID, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}

	// Attempt conservative cross-upstream deduplication for core media types.
	if allowDedup && vi != nil && isDeduplicableMediaType(vi.ItemType) {
		matchedVID, matchRes, matchErr := findCrossUpstreamMatchTx(ctx, tx, upstreamID, vi)
		if matchErr != nil {
			return "", matchErr
		}
		if matchedVID != "" && matchRes.Matched {
			enrichVirtualItemIfMissingTx(ctx, tx, matchedVID, vi, now)
			itemType := vi.ItemType
			dateCreated := vi.DateCreated
			premiereDate := vi.PremiereDate
			sortName := vi.SortName
			imgTags := vi.ImageTagsJSON
			if imgTags == "" {
				imgTags = "{}"
			}
			_, err = tx.ExecContext(ctx, `
				INSERT INTO item_mappings (
					id, virtual_item_id, upstream_id, upstream_item_id, upstream_library_id,
					item_type, date_created, premiere_date, sort_name, image_tags_json,
					match_confidence, match_method, manual_override, last_synced_at, created_at, updated_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?)`,
				NewID(), matchedVID, upstreamID, upstreamItemID, upstreamLibraryID,
				itemType, dateCreated, premiereDate, sortName, imgTags,
				matchRes.Confidence, matchRes.Method, now, now, now,
			)
			if err != nil {
				return "", err
			}
			if err := tx.Commit(); err != nil {
				return "", err
			}
			return matchedVID, nil
		}
	}

	vid := NewID()
	itemType := "Video"
	mediaType := ""
	title := upstreamItemID
	metaJSON := "{}"
	imgTagsJSON := "{}"
	var origTitle, sortName, dateCreated, premiereDate, editionTag, overview string
	var tmdb, imdb, tvdb, parentVID, seriesVID, seasonVID string
	var year, seasonNum, episodeNum int
	var runtime int64
	var communityRating float64
	if vi != nil {
		if vi.ItemType != "" {
			itemType = vi.ItemType
		}
		mediaType = vi.MediaType
		if vi.Title != "" {
			title = vi.Title
		}
		origTitle = vi.OriginalTitle
		sortName = vi.SortName
		year = vi.ProductionYear
		runtime = vi.RuntimeTicks
		dateCreated = vi.DateCreated
		premiereDate = vi.PremiereDate
		communityRating = vi.CommunityRating
		editionTag = vi.EditionTag
		overview = vi.Overview
		if vi.ImageTagsJSON != "" {
			imgTagsJSON = vi.ImageTagsJSON
		}
		tmdb = CleanProviderID(vi.TMDBID)
		imdb = CleanProviderID(vi.IMDbID)
		tvdb = CleanProviderID(vi.TVDBID)
		parentVID = vi.ParentVirtualID
		seriesVID = vi.SeriesVirtualID
		seasonVID = vi.SeasonVirtualID
		seasonNum = vi.SeasonNumber
		episodeNum = vi.EpisodeNumber
		if vi.MetadataJSON != "" {
			metaJSON = vi.MetadataJSON
		}
	}
	if sortName == "" {
		sortName = title
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO virtual_items (
			id, item_type, media_type, title, original_title, sort_name, production_year, runtime_ticks,
			date_created, premiere_date, community_rating, edition_tag, overview, image_tags_json,
			tmdb_id, imdb_id, tvdb_id, parent_virtual_id, series_virtual_id, season_virtual_id,
			season_number, episode_number, metadata_json, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		vid, itemType, mediaType, title, origTitle, sortName, year, runtime,
		dateCreated, premiereDate, communityRating, editionTag, overview, imgTagsJSON,
		tmdb, imdb, tvdb, parentVID, seriesVID, seasonVID,
		seasonNum, episodeNum, metaJSON, now, now,
	)
	if err != nil {
		return "", err
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO item_mappings (
			id, virtual_item_id, upstream_id, upstream_item_id, upstream_library_id,
			item_type, date_created, premiere_date, sort_name, image_tags_json,
			match_confidence, match_method, manual_override, last_synced_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1.0, 'direct', 0, ?, ?, ?)`,
		NewID(), vid, upstreamID, upstreamItemID, upstreamLibraryID,
		itemType, dateCreated, premiereDate, sortName, imgTagsJSON,
		now, now, now,
	)
	if err != nil {
		// Handle concurrent first-time insert race cleanly by re-reading the winning mapping.
		_ = tx.Rollback()
		var winnerVID string
		if lookupErr := s.reader.QueryRowContext(ctx, `
			SELECT virtual_item_id FROM item_mappings WHERE upstream_id = ? AND upstream_item_id = ?`,
			upstreamID, upstreamItemID).Scan(&winnerVID); lookupErr == nil && winnerVID != "" {
			return winnerVID, nil
		}
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return vid, nil
}

// LookupVirtualItemByUpstream returns the existing persisted VirtualItem and ItemMapping for
// (upstreamID, upstreamItemID), or ErrNotFound if not yet mapped.
func (s *Store) LookupVirtualItemByUpstream(ctx context.Context, upstreamID, upstreamItemID string) (*VirtualItem, *ItemMapping, error) {
	var (
		vi         VirtualItem
		m          ItemMapping
		manual     int
		lastSynced sql.NullTime
	)
	err := s.reader.QueryRowContext(ctx, `
		SELECT
			vi.id, vi.item_type, vi.media_type, vi.title, vi.original_title, vi.sort_name, vi.production_year, vi.runtime_ticks,
			vi.date_created, vi.premiere_date, vi.community_rating, vi.edition_tag, vi.overview, vi.image_tags_json,
			vi.tmdb_id, vi.imdb_id, vi.tvdb_id, vi.parent_virtual_id, vi.series_virtual_id, vi.season_virtual_id,
			vi.season_number, vi.episode_number, vi.metadata_json, vi.created_at, vi.updated_at,
			im.id, im.virtual_item_id, im.upstream_id, im.upstream_item_id, im.upstream_library_id,
			im.item_type, im.date_created, im.premiere_date, im.sort_name, im.image_tags_json,
			im.match_confidence, im.match_method, im.manual_override, im.last_synced_at, im.created_at, im.updated_at
		FROM item_mappings im
		JOIN virtual_items vi ON vi.id = im.virtual_item_id
		WHERE im.upstream_id = ? AND im.upstream_item_id = ?`,
		upstreamID, upstreamItemID,
	).Scan(
		&vi.ID, &vi.ItemType, &vi.MediaType, &vi.Title, &vi.OriginalTitle, &vi.SortName, &vi.ProductionYear, &vi.RuntimeTicks,
		&vi.DateCreated, &vi.PremiereDate, &vi.CommunityRating, &vi.EditionTag, &vi.Overview, &vi.ImageTagsJSON,
		&vi.TMDBID, &vi.IMDbID, &vi.TVDBID, &vi.ParentVirtualID, &vi.SeriesVirtualID, &vi.SeasonVirtualID,
		&vi.SeasonNumber, &vi.EpisodeNumber, &vi.MetadataJSON, &vi.CreatedAt, &vi.UpdatedAt,
		&m.ID, &m.VirtualItemID, &m.UpstreamID, &m.UpstreamItemID, &m.UpstreamLibraryID,
		&m.ItemType, &m.DateCreated, &m.PremiereDate, &m.SortName, &m.ImageTagsJSON,
		&m.MatchConfidence, &m.MatchMethod, &manual, &lastSynced, &m.CreatedAt, &m.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, ErrNotFound
		}
		return nil, nil, err
	}
	m.ManualOverride = manual != 0
	if lastSynced.Valid {
		t := lastSynced.Time
		m.LastSyncedAt = &t
	}
	return &vi, &m, nil
}

// AttachUpstreamToVirtualItem links (upstreamID, upstreamItemID) to an existing targetVirtualID
// if it is not already mapped elsewhere, enriching missing ProviderIds/metadata on targetVirtualID
// without changing any existing VirtualItemID. Returns the authoritative VirtualItemID.
func (s *Store) AttachUpstreamToVirtualItem(
	ctx context.Context,
	targetVirtualID, upstreamID, upstreamItemID, upstreamLibraryID string,
	vi *VirtualItem,
	matchConfidence float64,
	matchMethod string,
) (string, error) {
	if strings.TrimSpace(targetVirtualID) == "" {
		return s.ResolveOrCreateVirtualItem(ctx, upstreamID, upstreamItemID, upstreamLibraryID, vi)
	}
	now := time.Now().UTC()
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()

	var existingVID string
	err = tx.QueryRowContext(ctx, `
		SELECT virtual_item_id FROM item_mappings WHERE upstream_id = ? AND upstream_item_id = ?`,
		upstreamID, upstreamItemID).Scan(&existingVID)
	if err == nil {
		if vi != nil {
			enrichVirtualItemIfMissingTx(ctx, tx, existingVID, vi, now)
		}
		updateItemMappingTx(ctx, tx, upstreamID, upstreamItemID, upstreamLibraryID, vi, now)
		if err := tx.Commit(); err != nil {
			return "", err
		}
		return existingVID, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}

	// Verify targetVirtualID still exists and does not already hold another mapping for upstreamID.
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM virtual_items WHERE id = ?`, targetVirtualID).Scan(&exists); err != nil {
		return "", err
	}
	if exists == 0 {
		_ = tx.Rollback()
		return s.ResolveOrCreateVirtualItem(ctx, upstreamID, upstreamItemID, upstreamLibraryID, vi)
	}
	var sameUpExists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM item_mappings WHERE virtual_item_id = ? AND upstream_id = ?`, targetVirtualID, upstreamID).Scan(&sameUpExists); err != nil {
		return "", err
	}
	if sameUpExists > 0 {
		_ = tx.Rollback()
		return s.ResolveOrCreateVirtualItem(ctx, upstreamID, upstreamItemID, upstreamLibraryID, vi)
	}

	enrichVirtualItemIfMissingTx(ctx, tx, targetVirtualID, vi, now)
	var itemType, dateCreated, premiereDate, sortName string
	imgTags := "{}"
	if vi != nil {
		itemType = vi.ItemType
		dateCreated = vi.DateCreated
		premiereDate = vi.PremiereDate
		sortName = vi.SortName
		if vi.ImageTagsJSON != "" {
			imgTags = vi.ImageTagsJSON
		}
	}
	if matchConfidence <= 0 {
		matchConfidence = 0.90
	}
	if matchMethod == "" {
		matchMethod = "federated_merge"
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO item_mappings (
			id, virtual_item_id, upstream_id, upstream_item_id, upstream_library_id,
			item_type, date_created, premiere_date, sort_name, image_tags_json,
			match_confidence, match_method, manual_override, last_synced_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?)`,
		NewID(), targetVirtualID, upstreamID, upstreamItemID, upstreamLibraryID,
		itemType, dateCreated, premiereDate, sortName, imgTags,
		matchConfidence, matchMethod, now, now, now,
	)
	if err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return targetVirtualID, nil
}

func updateVirtualItemTx(ctx context.Context, tx *sql.Tx, vid string, vi *VirtualItem, now time.Time) {
	if vi == nil || vi.Title == "" {
		return
	}
	imgTags := vi.ImageTagsJSON
	if imgTags == "{}" {
		imgTags = ""
	}
	_, _ = tx.ExecContext(ctx, `
		UPDATE virtual_items SET
			item_type = CASE WHEN ? != '' THEN ? ELSE item_type END,
			media_type = CASE WHEN ? != '' THEN ? ELSE media_type END,
			title = CASE WHEN ? != '' THEN ? ELSE title END,
			original_title = CASE WHEN ? != '' THEN ? ELSE original_title END,
			sort_name = CASE WHEN ? != '' THEN ? ELSE sort_name END,
			production_year = CASE WHEN ? > 0 THEN ? ELSE production_year END,
			runtime_ticks = CASE WHEN ? > 0 THEN ? ELSE runtime_ticks END,
			date_created = CASE WHEN ? != '' AND (date_created = '' OR ? > date_created) THEN ? ELSE date_created END,
			premiere_date = CASE WHEN ? != '' THEN ? ELSE premiere_date END,
			community_rating = CASE WHEN ? > 0 THEN ? ELSE community_rating END,
			edition_tag = CASE WHEN ? != '' THEN ? ELSE edition_tag END,
			overview = CASE WHEN ? != '' THEN ? ELSE overview END,
			image_tags_json = CASE WHEN ? != '' THEN ? ELSE image_tags_json END,
			tmdb_id = CASE WHEN tmdb_id = '' AND ? != '' THEN ? ELSE tmdb_id END,
			imdb_id = CASE WHEN imdb_id = '' AND ? != '' THEN ? ELSE imdb_id END,
			tvdb_id = CASE WHEN tvdb_id = '' AND ? != '' THEN ? ELSE tvdb_id END,
			parent_virtual_id = CASE WHEN ? != '' THEN ? ELSE parent_virtual_id END,
			series_virtual_id = CASE WHEN ? != '' THEN ? ELSE series_virtual_id END,
			season_virtual_id = CASE WHEN ? != '' THEN ? ELSE season_virtual_id END,
			season_number = CASE WHEN ? > 0 THEN ? ELSE season_number END,
			episode_number = CASE WHEN ? > 0 THEN ? ELSE episode_number END,
			metadata_json = CASE WHEN ? != '' THEN ? ELSE metadata_json END,
			updated_at = ?
		WHERE id = ?`,
		vi.ItemType, vi.ItemType,
		vi.MediaType, vi.MediaType,
		vi.Title, vi.Title,
		vi.OriginalTitle, vi.OriginalTitle,
		vi.SortName, vi.SortName,
		vi.ProductionYear, vi.ProductionYear,
		vi.RuntimeTicks, vi.RuntimeTicks,
		vi.DateCreated, vi.DateCreated, vi.DateCreated,
		vi.PremiereDate, vi.PremiereDate,
		vi.CommunityRating, vi.CommunityRating,
		vi.EditionTag, vi.EditionTag,
		vi.Overview, vi.Overview,
		imgTags, imgTags,
		CleanProviderID(vi.TMDBID), CleanProviderID(vi.TMDBID),
		CleanProviderID(vi.IMDbID), CleanProviderID(vi.IMDbID),
		CleanProviderID(vi.TVDBID), CleanProviderID(vi.TVDBID),
		vi.ParentVirtualID, vi.ParentVirtualID,
		vi.SeriesVirtualID, vi.SeriesVirtualID,
		vi.SeasonVirtualID, vi.SeasonVirtualID,
		vi.SeasonNumber, vi.SeasonNumber,
		vi.EpisodeNumber, vi.EpisodeNumber,
		cleanMetaJSON(vi.MetadataJSON), cleanMetaJSON(vi.MetadataJSON),
		now, vid,
	)
}

func cleanMetaJSON(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" {
		return ""
	}
	return trimmed
}

func enrichVirtualItemIfMissingTx(ctx context.Context, tx *sql.Tx, vid string, vi *VirtualItem, now time.Time) {
	if vi == nil {
		return
	}
	imgTags := vi.ImageTagsJSON
	if imgTags == "{}" {
		imgTags = ""
	}
	metaJSON := cleanMetaJSON(vi.MetadataJSON)
	_, _ = tx.ExecContext(ctx, `
		UPDATE virtual_items SET
			media_type = CASE WHEN media_type = '' AND ? != '' THEN ? ELSE media_type END,
			original_title = CASE WHEN original_title = '' AND ? != '' THEN ? ELSE original_title END,
			sort_name = CASE WHEN sort_name = '' AND ? != '' THEN ? ELSE sort_name END,
			production_year = CASE WHEN production_year = 0 AND ? > 0 THEN ? ELSE production_year END,
			runtime_ticks = CASE WHEN runtime_ticks = 0 AND ? > 0 THEN ? ELSE runtime_ticks END,
			date_created = CASE WHEN ? != '' AND (date_created = '' OR ? > date_created) THEN ? ELSE date_created END,
			premiere_date = CASE WHEN premiere_date = '' AND ? != '' THEN ? ELSE premiere_date END,
			community_rating = CASE WHEN community_rating = 0 AND ? > 0 THEN ? ELSE community_rating END,
			overview = CASE WHEN overview = '' AND ? != '' THEN ? ELSE overview END,
			image_tags_json = CASE WHEN (image_tags_json = '' OR image_tags_json = '{}') AND ? != '' THEN ? ELSE image_tags_json END,
			tmdb_id = CASE WHEN tmdb_id = '' AND ? != '' THEN ? ELSE tmdb_id END,
			imdb_id = CASE WHEN imdb_id = '' AND ? != '' THEN ? ELSE imdb_id END,
			tvdb_id = CASE WHEN tvdb_id = '' AND ? != '' THEN ? ELSE tvdb_id END,
			metadata_json = CASE WHEN (metadata_json = '' OR metadata_json = '{}') AND ? != '' THEN ? ELSE metadata_json END,
			updated_at = ?
		WHERE id = ?`,
		vi.MediaType, vi.MediaType,
		vi.OriginalTitle, vi.OriginalTitle,
		vi.SortName, vi.SortName,
		vi.ProductionYear, vi.ProductionYear,
		vi.RuntimeTicks, vi.RuntimeTicks,
		vi.DateCreated, vi.DateCreated, vi.DateCreated,
		vi.PremiereDate, vi.PremiereDate,
		vi.CommunityRating, vi.CommunityRating,
		vi.Overview, vi.Overview,
		imgTags, imgTags,
		CleanProviderID(vi.TMDBID), CleanProviderID(vi.TMDBID),
		CleanProviderID(vi.IMDbID), CleanProviderID(vi.IMDbID),
		CleanProviderID(vi.TVDBID), CleanProviderID(vi.TVDBID),
		metaJSON, metaJSON,
		now, vid,
	)
}

func updateItemMappingTx(ctx context.Context, tx *sql.Tx, upstreamID, upstreamItemID, upstreamLibraryID string, vi *VirtualItem, now time.Time) {
	var itemType, dateCreated, premiereDate, sortName, imgTags string
	if vi != nil {
		itemType = vi.ItemType
		dateCreated = vi.DateCreated
		premiereDate = vi.PremiereDate
		sortName = vi.SortName
		if vi.ImageTagsJSON != "" && vi.ImageTagsJSON != "{}" {
			imgTags = vi.ImageTagsJSON
		}
	}
	_, _ = tx.ExecContext(ctx, `
		UPDATE item_mappings SET
			upstream_library_id = CASE WHEN ? != '' THEN ? ELSE upstream_library_id END,
			item_type = CASE WHEN ? != '' THEN ? ELSE item_type END,
			date_created = CASE WHEN ? != '' THEN ? ELSE date_created END,
			premiere_date = CASE WHEN ? != '' THEN ? ELSE premiere_date END,
			sort_name = CASE WHEN ? != '' THEN ? ELSE sort_name END,
			image_tags_json = CASE WHEN ? != '' THEN ? ELSE image_tags_json END,
			last_synced_at = ?,
			updated_at = ?
		WHERE upstream_id = ? AND upstream_item_id = ?`,
		upstreamLibraryID, upstreamLibraryID,
		itemType, itemType,
		dateCreated, dateCreated,
		premiereDate, premiereDate,
		sortName, sortName,
		imgTags, imgTags,
		now, now, upstreamID, upstreamItemID,
	)
}

func findCrossUpstreamMatchTx(ctx context.Context, tx *sql.Tx, upstreamID string, vi *VirtualItem) (string, matcher.MatchResult, error) {
	incoming := matcher.MediaSignature{
		ItemType:        vi.ItemType,
		Title:           vi.Title,
		OriginalTitle:   vi.OriginalTitle,
		ProductionYear:  vi.ProductionYear,
		RuntimeTicks:    vi.RuntimeTicks,
		TMDBID:          strings.TrimSpace(vi.TMDBID),
		IMDbID:          strings.TrimSpace(vi.IMDbID),
		TVDBID:          strings.TrimSpace(vi.TVDBID),
		SeriesVirtualID: strings.TrimSpace(vi.SeriesVirtualID),
		SeasonNumber:    vi.SeasonNumber,
		EpisodeNumber:   vi.EpisodeNumber,
		EditionTag:      strings.TrimSpace(vi.EditionTag),
	}

	itemTypeLower := strings.ToLower(strings.TrimSpace(vi.ItemType))

	evalQuery := func(conds []string, extraArgs []any, limit int) (string, matcher.MatchResult, error) {
		if len(conds) == 0 {
			return "", matcher.MatchResult{}, nil
		}
		args := make([]any, 0, 2+len(extraArgs))
		args = append(args, itemTypeLower, upstreamID)
		args = append(args, extraArgs...)

		query := `
			SELECT vi.id, vi.item_type, vi.title, vi.original_title, vi.production_year, vi.runtime_ticks,
				vi.tmdb_id, vi.imdb_id, vi.tvdb_id, vi.series_virtual_id, vi.season_number, vi.episode_number, vi.edition_tag
			FROM virtual_items vi
			WHERE LOWER(vi.item_type) = ?
				AND NOT EXISTS (
					SELECT 1 FROM item_mappings im
					WHERE im.virtual_item_id = vi.id AND im.upstream_id = ?
				)
				AND (` + strings.Join(conds, " OR ") + `)
			ORDER BY vi.created_at ASC`
		if limit > 0 {
			query += " LIMIT ?"
			args = append(args, limit)
		}

		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return "", matcher.MatchResult{}, err
		}
		defer rows.Close()

		var (
			bestID  string
			bestRes matcher.MatchResult
		)
		for rows.Next() {
			var candID string
			var cand matcher.MediaSignature
			if err := rows.Scan(
				&candID, &cand.ItemType, &cand.Title, &cand.OriginalTitle, &cand.ProductionYear, &cand.RuntimeTicks,
				&cand.TMDBID, &cand.IMDbID, &cand.TVDBID, &cand.SeriesVirtualID, &cand.SeasonNumber, &cand.EpisodeNumber, &cand.EditionTag,
			); err != nil {
				return "", matcher.MatchResult{}, err
			}
			res := matcher.Compare(incoming, cand)
			if res.Matched && res.Confidence >= 0.85 && res.Confidence > bestRes.Confidence {
				bestID = candID
				bestRes = res
			}
		}
		if err := rows.Err(); err != nil {
			return "", matcher.MatchResult{}, err
		}
		return bestID, bestRes, nil
	}

	// Phase 1: Exact Provider ID lookup (never bounded by heuristic same-year candidates).
	var idConds []string
	var idArgs []any
	if incoming.TMDBID != "" {
		idConds = append(idConds, "vi.tmdb_id = ?")
		idArgs = append(idArgs, incoming.TMDBID)
	}
	if incoming.IMDbID != "" {
		idConds = append(idConds, "LOWER(vi.imdb_id) = LOWER(?)")
		idArgs = append(idArgs, incoming.IMDbID)
	}
	if incoming.TVDBID != "" {
		idConds = append(idConds, "vi.tvdb_id = ?")
		idArgs = append(idArgs, incoming.TVDBID)
	}
	if len(idConds) > 0 {
		if matchID, matchRes, err := evalQuery(idConds, idArgs, 50); err != nil || matchID != "" {
			return matchID, matchRes, err
		}
	}

	// Phase 2: Exact unified TV hierarchy lookup (Season / Episode under same virtual Series).
	if strings.EqualFold(vi.ItemType, "Season") && incoming.SeriesVirtualID != "" {
		return evalQuery(
			[]string{"(vi.series_virtual_id = ? AND vi.season_number = ?)"},
			[]any{incoming.SeriesVirtualID, incoming.SeasonNumber},
			20,
		)
	}
	if strings.EqualFold(vi.ItemType, "Episode") && incoming.SeriesVirtualID != "" && incoming.EpisodeNumber > 0 {
		return evalQuery(
			[]string{"(vi.series_virtual_id = ? AND vi.season_number = ? AND vi.episode_number = ?)"},
			[]any{incoming.SeriesVirtualID, incoming.SeasonNumber, incoming.EpisodeNumber},
			20,
		)
	}

	// Phase 3: Heuristic Title / OriginalTitle + ProductionYear lookup for top-level Movie / Series.
	if (strings.EqualFold(vi.ItemType, "Movie") || strings.EqualFold(vi.ItemType, "Series")) && incoming.ProductionYear > 0 {
		return evalQuery(
			[]string{"vi.production_year = ?"},
			[]any{incoming.ProductionYear},
			500,
		)
	}

	return "", matcher.MatchResult{}, nil
}

// PruneStaleLibraryItemMappings removes top-level Movie/Series item_mappings in a library that
// were not seen during a complete full scan (preserving virtual_items, favorites, and playback_history).
func (s *Store) PruneStaleLibraryItemMappings(ctx context.Context, upstreamID, upstreamLibraryID string, seenAfter time.Time) (int64, error) {
	if upstreamID == "" || upstreamLibraryID == "" || seenAfter.IsZero() {
		return 0, nil
	}
	res, err := s.writer.ExecContext(ctx, `
		DELETE FROM item_mappings
		WHERE upstream_id = ? AND upstream_library_id = ?
			AND LOWER(item_type) IN ('movie', 'series')
			AND (last_synced_at IS NULL OR last_synced_at < ?)`,
		upstreamID, upstreamLibraryID, seenAfter.UTC(),
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// EnsureVirtualItemMapping returns the existing VirtualItemID for (upstreamID, upstreamItemID)
// without overwriting any already-stored VirtualItem metadata (title, item_type, provider IDs).
// If no mapping exists yet, it creates one using defaultItemType and defaultTitle.
func (s *Store) EnsureVirtualItemMapping(ctx context.Context, upstreamID, upstreamItemID, defaultItemType, defaultTitle string) (string, error) {
	var existingVirtualID string
	err := s.reader.QueryRowContext(ctx, `
		SELECT virtual_item_id FROM item_mappings WHERE upstream_id = ? AND upstream_item_id = ?`,
		upstreamID, upstreamItemID).Scan(&existingVirtualID)
	if err == nil {
		return existingVirtualID, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}

	now := time.Now().UTC()
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()

	err = tx.QueryRowContext(ctx, `
		SELECT virtual_item_id FROM item_mappings WHERE upstream_id = ? AND upstream_item_id = ?`,
		upstreamID, upstreamItemID).Scan(&existingVirtualID)
	if err == nil {
		return existingVirtualID, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}

	vid := NewID()
	itemType := defaultItemType
	if itemType == "" {
		itemType = "Folder"
	}
	title := defaultTitle
	if title == "" {
		title = upstreamItemID
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO virtual_items (
			id, item_type, media_type, title, original_title, sort_name, production_year, runtime_ticks,
			date_created, premiere_date, community_rating, edition_tag, overview, image_tags_json,
			tmdb_id, imdb_id, tvdb_id, parent_virtual_id, series_virtual_id, season_virtual_id,
			season_number, episode_number, metadata_json, created_at, updated_at
		) VALUES (?, ?, '', ?, '', ?, 0, 0, '', '', 0, '', '', '{}', '', '', '', '', '', '', 0, 0, '{}', ?, ?)`,
		vid, itemType, title, title, now, now,
	)
	if err != nil {
		return "", err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO item_mappings (
			id, virtual_item_id, upstream_id, upstream_item_id, upstream_library_id,
			item_type, date_created, premiere_date, sort_name, image_tags_json,
			match_confidence, match_method, manual_override, created_at, updated_at
		) VALUES (?, ?, ?, ?, '', ?, '', '', ?, '{}', 1.0, 'direct', 0, ?, ?)`,
		NewID(), vid, upstreamID, upstreamItemID, itemType, title, now, now,
	)
	if err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return vid, nil
}

func (s *Store) GetVirtualItem(ctx context.Context, virtualID string) (*VirtualItem, error) {
	var vi VirtualItem
	err := s.reader.QueryRowContext(ctx, `
		SELECT id, item_type, media_type, title, original_title, sort_name, production_year, runtime_ticks,
			date_created, premiere_date, community_rating, edition_tag, overview, image_tags_json,
			tmdb_id, imdb_id, tvdb_id, parent_virtual_id, series_virtual_id, season_virtual_id,
			season_number, episode_number, metadata_json, created_at, updated_at
		FROM virtual_items WHERE id = ?`, virtualID).Scan(
		&vi.ID, &vi.ItemType, &vi.MediaType, &vi.Title, &vi.OriginalTitle, &vi.SortName, &vi.ProductionYear, &vi.RuntimeTicks,
		&vi.DateCreated, &vi.PremiereDate, &vi.CommunityRating, &vi.EditionTag, &vi.Overview, &vi.ImageTagsJSON,
		&vi.TMDBID, &vi.IMDbID, &vi.TVDBID, &vi.ParentVirtualID, &vi.SeriesVirtualID, &vi.SeasonVirtualID,
		&vi.SeasonNumber, &vi.EpisodeNumber, &vi.MetadataJSON, &vi.CreatedAt, &vi.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &vi, nil
}

func (s *Store) GetItemMappingsByVirtualID(ctx context.Context, virtualID string) ([]ItemMapping, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT id, virtual_item_id, upstream_id, upstream_item_id, upstream_library_id,
			item_type, date_created, premiere_date, sort_name, image_tags_json,
			match_confidence, match_method, manual_override, last_synced_at, created_at, updated_at
		FROM item_mappings WHERE virtual_item_id = ?`, virtualID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ItemMapping, 0)
	for rows.Next() {
		var m ItemMapping
		var manual int
		var lastSynced sql.NullTime
		if err := rows.Scan(
			&m.ID, &m.VirtualItemID, &m.UpstreamID, &m.UpstreamItemID, &m.UpstreamLibraryID,
			&m.ItemType, &m.DateCreated, &m.PremiereDate, &m.SortName, &m.ImageTagsJSON,
			&m.MatchConfidence, &m.MatchMethod, &manual, &lastSynced, &m.CreatedAt, &m.UpdatedAt,
		); err != nil {
			return nil, err
		}
		m.ManualOverride = manual != 0
		if lastSynced.Valid {
			t := lastSynced.Time
			m.LastSyncedAt = &t
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) UpsertMediaSource(ctx context.Context, ms *MediaSourceRecord) (*MediaSourceRecord, error) {
	now := time.Now().UTC()
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var existingID string
	err = tx.QueryRowContext(ctx, `
		SELECT id FROM media_sources WHERE upstream_id = ? AND upstream_item_id = ? AND upstream_media_source_id = ?`,
		ms.UpstreamID, ms.UpstreamItemID, ms.UpstreamMediaSourceID).Scan(&existingID)
	if err == nil {
		ms.ID = existingID
		ms.UpdatedAt = now
		if ms.RawSourceJSON == "" {
			ms.RawSourceJSON = "{}"
		}
		_, err = tx.ExecContext(ctx, `
			UPDATE media_sources SET
				virtual_item_id = ?, container = ?, protocol = ?, bitrate = ?, size_bytes = ?,
				width = ?, height = ?, video_codec = ?, hdr_format = ?, audio_codec = ?,
				audio_tracks = ?, subtitle_count = ?, supports_direct_play = ?, edition_tag = ?,
				raw_source_json = ?, updated_at = ?
			WHERE id = ?`,
			ms.VirtualItemID, ms.Container, ms.Protocol, ms.Bitrate, ms.SizeBytes,
			ms.Width, ms.Height, ms.VideoCodec, ms.HDRFormat, ms.AudioCodec,
			ms.AudioTracks, ms.SubtitleCount, boolToInt(ms.SupportsDirectPlay), ms.EditionTag,
			ms.RawSourceJSON, now, existingID,
		)
		if err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return ms, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	if ms.ID == "" {
		ms.ID = NewID()
	}
	if ms.Protocol == "" {
		ms.Protocol = "Http"
	}
	if ms.RawSourceJSON == "" {
		ms.RawSourceJSON = "{}"
	}
	ms.UpdatedAt = now
	_, err = tx.ExecContext(ctx, `
		INSERT INTO media_sources (
			id, virtual_item_id, upstream_id, upstream_item_id, upstream_media_source_id,
			container, protocol, bitrate, size_bytes, width, height, video_codec, hdr_format,
			audio_codec, audio_tracks, subtitle_count, supports_direct_play, edition_tag, raw_source_json, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ms.ID, ms.VirtualItemID, ms.UpstreamID, ms.UpstreamItemID, ms.UpstreamMediaSourceID,
		ms.Container, ms.Protocol, ms.Bitrate, ms.SizeBytes, ms.Width, ms.Height, ms.VideoCodec,
		ms.HDRFormat, ms.AudioCodec, ms.AudioTracks, ms.SubtitleCount, boolToInt(ms.SupportsDirectPlay), ms.EditionTag, ms.RawSourceJSON, now,
	)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ms, nil
}

func (s *Store) GetMediaSourceByID(ctx context.Context, id string) (*MediaSourceRecord, error) {
	var ms MediaSourceRecord
	var directPlay int
	err := s.reader.QueryRowContext(ctx, `
		SELECT id, virtual_item_id, upstream_id, upstream_item_id, upstream_media_source_id,
			container, protocol, bitrate, size_bytes, width, height, video_codec, hdr_format,
			audio_codec, audio_tracks, subtitle_count, supports_direct_play, edition_tag, raw_source_json, updated_at
		FROM media_sources WHERE id = ?`, id).Scan(
		&ms.ID, &ms.VirtualItemID, &ms.UpstreamID, &ms.UpstreamItemID, &ms.UpstreamMediaSourceID,
		&ms.Container, &ms.Protocol, &ms.Bitrate, &ms.SizeBytes, &ms.Width, &ms.Height, &ms.VideoCodec,
		&ms.HDRFormat, &ms.AudioCodec, &ms.AudioTracks, &ms.SubtitleCount, &directPlay, &ms.EditionTag, &ms.RawSourceJSON, &ms.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	ms.SupportsDirectPlay = directPlay != 0
	return &ms, nil
}

func (s *Store) SetFavorite(ctx context.Context, userID, virtualItemID string, fav bool) error {
	if fav {
		_, err := s.writer.ExecContext(ctx, `
			INSERT OR IGNORE INTO favorites (id, user_id, virtual_item_id, created_at) VALUES (?, ?, ?, ?)`,
			NewID(), userID, virtualItemID, time.Now().UTC())
		return err
	}
	_, err := s.writer.ExecContext(ctx, `DELETE FROM favorites WHERE user_id = ? AND virtual_item_id = ?`, userID, virtualItemID)
	return err
}

func (s *Store) IsFavorite(ctx context.Context, userID, virtualItemID string) (bool, error) {
	var n int
	err := s.reader.QueryRowContext(ctx, `SELECT COUNT(1) FROM favorites WHERE user_id = ? AND virtual_item_id = ?`, userID, virtualItemID).Scan(&n)
	return n > 0, err
}

func (s *Store) UpsertPlaybackHistory(ctx context.Context, userID, virtualItemID string, positionTicks int64, played bool, incPlayCount bool) error {
	now := time.Now().UTC()
	inc := 0
	if incPlayCount {
		inc = 1
	}
	_, err := s.writer.ExecContext(ctx, `
		INSERT INTO playback_history (id, user_id, virtual_item_id, position_ticks, played, play_count, last_played_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(user_id, virtual_item_id) DO UPDATE SET
			position_ticks = excluded.position_ticks,
			played = excluded.played,
			play_count = playback_history.play_count + ?,
			last_played_at = excluded.last_played_at,
			updated_at = excluded.updated_at`,
		NewID(), userID, virtualItemID, positionTicks, boolToInt(played), inc, now, now, inc,
	)
	return err
}

func (s *Store) GetPlaybackHistory(ctx context.Context, userID, virtualItemID string) (*PlaybackHistory, error) {
	var h PlaybackHistory
	var played int
	var lastEvent sql.NullTime
	err := s.reader.QueryRowContext(ctx, `
		SELECT id, user_id, virtual_item_id, position_ticks, runtime_ticks, played, play_count,
			last_played_at, last_upstream_id, last_media_source_id, last_session_id,
			last_device_id, last_edition_tag, last_event_at, play_counted_session_id, updated_at
		FROM playback_history WHERE user_id = ? AND virtual_item_id = ?`, userID, virtualItemID).Scan(
		&h.ID, &h.UserID, &h.VirtualItemID, &h.PositionTicks, &h.RuntimeTicks, &played, &h.PlayCount,
		&h.LastPlayedAt, &h.LastUpstreamID, &h.LastMediaSourceID, &h.LastSessionID,
		&h.LastDeviceID, &h.LastEditionTag, &lastEvent, &h.PlayCountedSessionID, &h.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	h.Played = played != 0
	if lastEvent.Valid {
		t := lastEvent.Time
		h.LastEventAt = &t
	}
	return &h, nil
}

// HasMediaSourcesForUpstreamItem returns true if at least one MediaSourceRecord is already
// persisted for (upstreamID, upstreamItemID), using the unique composite index in O(log N).
func (s *Store) HasMediaSourcesForUpstreamItem(ctx context.Context, upstreamID, upstreamItemID string) bool {
	if upstreamID == "" || upstreamItemID == "" {
		return false
	}
	var one int
	err := s.reader.QueryRowContext(ctx, `
		SELECT 1 FROM media_sources WHERE upstream_id = ? AND upstream_item_id = ? LIMIT 1`,
		upstreamID, upstreamItemID,
	).Scan(&one)
	return err == nil
}
