package userstate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"relay/internal/storage"
)

const (
	repoBatchSize = 500

	repoPlaybackHistorySelectCols = `
		ph.user_id, ph.virtual_item_id, ph.position_ticks, ph.runtime_ticks,
		ph.played, ph.play_count, ph.last_played_at,
		ph.last_upstream_id, ph.last_media_source_id, ph.last_session_id,
		ph.last_device_id, ph.last_edition_tag, ph.last_event_at,
		ph.play_counted_session_id, ph.updated_at`

	repoVirtualItemSelectCols = `
		vi.id, vi.item_type, vi.media_type, vi.title, vi.original_title, vi.sort_name, vi.production_year, vi.runtime_ticks,
		vi.date_created, vi.premiere_date, vi.community_rating, vi.edition_tag, vi.overview, vi.image_tags_json,
		vi.tmdb_id, vi.imdb_id, vi.tvdb_id, vi.parent_virtual_id, vi.series_virtual_id, vi.season_virtual_id,
		vi.season_number, vi.episode_number, vi.metadata_json, vi.created_at, vi.updated_at`
)

type repoExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

type repoScanner interface {
	Scan(dest ...any) error
}

// NewRepository constructs a Repository backed by the shared Relay SQLite Store.
func NewRepository(store *storage.Store) *Repository {
	return &Repository{store: store}
}

// GetState returns the merged local playback_history and favorites state strictly for
// (userID, gatewayItemID). Returns (nil, ErrNotFound) if neither row exists.
func (r *Repository) GetState(ctx context.Context, userID, gatewayItemID string) (*UserMediaState, error) {
	userID = strings.TrimSpace(userID)
	gatewayItemID = strings.TrimSpace(gatewayItemID)
	if userID == "" {
		return nil, ErrInvalidUserID
	}
	if gatewayItemID == "" {
		return nil, ErrInvalidItemID
	}

	var (
		st         UserMediaState
		hasHistory bool
	)
	err := scanPlaybackHistoryRow(
		r.store.Reader().QueryRowContext(ctx, `
			SELECT `+repoPlaybackHistorySelectCols+`
			FROM playback_history ph
			WHERE ph.user_id = ? AND ph.virtual_item_id = ?`,
			userID, gatewayItemID,
		),
		&st,
	)
	if err == nil {
		hasHistory = true
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	var (
		favCreatedRaw any
		hasFav        bool
	)
	err = r.store.Reader().QueryRowContext(ctx, `
		SELECT created_at
		FROM favorites
		WHERE user_id = ? AND virtual_item_id = ?
		LIMIT 1`,
		userID, gatewayItemID,
	).Scan(&favCreatedRaw)
	if err == nil {
		hasFav = true
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	if !hasHistory && !hasFav {
		return nil, ErrNotFound
	}
	if !hasHistory {
		st = UserMediaState{
			UserID:        userID,
			GatewayItemID: gatewayItemID,
			IsFavorite:    true,
			UpdatedAt:     scanFlexibleTimeValue(favCreatedRaw),
		}
		return &st, nil
	}
	st.IsFavorite = hasFav
	return &st, nil
}

// GetStates returns merged local playback_history and favorites state for a batch of
// Gateway item IDs strictly scoped to userID, chunked in batches of 500 IDs (zero N+1).
func (r *Repository) GetStates(ctx context.Context, userID string, gatewayItemIDs []string) (map[string]UserMediaState, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, ErrInvalidUserID
	}
	unique := repoDedupIDs(gatewayItemIDs)
	out := make(map[string]UserMediaState, len(unique))
	if len(unique) == 0 {
		return out, nil
	}

	for start := 0; start < len(unique); start += repoBatchSize {
		end := start + repoBatchSize
		if end > len(unique) {
			end = len(unique)
		}
		chunk := unique[start:end]
		placeholders := repoSQLPlaceholders(len(chunk))

		args := make([]any, 0, len(chunk)+1)
		args = append(args, userID)
		for _, id := range chunk {
			args = append(args, id)
		}

		phRows, err := r.store.Reader().QueryContext(ctx, `
			SELECT `+repoPlaybackHistorySelectCols+`
			FROM playback_history ph
			WHERE ph.user_id = ? AND ph.virtual_item_id IN (`+placeholders+`)`,
			args...,
		)
		if err != nil {
			return nil, err
		}
		for phRows.Next() {
			var st UserMediaState
			if err := scanPlaybackHistoryRow(phRows, &st); err != nil {
				_ = phRows.Close()
				return nil, err
			}
			out[st.GatewayItemID] = st
		}
		if err := phRows.Err(); err != nil {
			_ = phRows.Close()
			return nil, err
		}
		_ = phRows.Close()

		favRows, err := r.store.Reader().QueryContext(ctx, `
			SELECT virtual_item_id, created_at
			FROM favorites
			WHERE user_id = ? AND virtual_item_id IN (`+placeholders+`)`,
			args...,
		)
		if err != nil {
			return nil, err
		}
		for favRows.Next() {
			var (
				vid        string
				createdRaw any
			)
			if err := favRows.Scan(&vid, &createdRaw); err != nil {
				_ = favRows.Close()
				return nil, err
			}
			if st, ok := out[vid]; ok {
				st.IsFavorite = true
				out[vid] = st
			} else {
				out[vid] = UserMediaState{
					UserID:        userID,
					GatewayItemID: vid,
					IsFavorite:    true,
					UpdatedAt:     scanFlexibleTimeValue(createdRaw),
				}
			}
		}
		if err := favRows.Err(); err != nil {
			_ = favRows.Close()
			return nil, err
		}
		_ = favRows.Close()
	}

	return out, nil
}

// UpsertPlaybackHistoryState performs a full UPSERT of a UserMediaState into playback_history.
func (r *Repository) UpsertPlaybackHistoryState(ctx context.Context, st UserMediaState) error {
	st.UserID = strings.TrimSpace(st.UserID)
	st.GatewayItemID = strings.TrimSpace(st.GatewayItemID)
	if st.UserID == "" {
		return ErrInvalidUserID
	}
	if st.GatewayItemID == "" {
		return ErrInvalidItemID
	}
	return execUpsertPlaybackHistory(ctx, r.store.Writer(), st)
}

// UpsertPlaybackEventTx atomically reads existing playback_history, favorites flag, and
// virtual_items (runtime_ticks, edition_tag) inside an IMMEDIATE write transaction, invokes
// apply, and UPSERTs playback_history when shouldWrite is true. IsFavorite is preserved on
// the returned state.
func (r *Repository) UpsertPlaybackEventTx(
	ctx context.Context,
	userID, gatewayItemID string,
	apply func(existing *UserMediaState, itemRuntimeTicks int64, itemEditionTag string) (UserMediaState, bool, error),
) (*UserMediaState, bool, error) {
	userID = strings.TrimSpace(userID)
	gatewayItemID = strings.TrimSpace(gatewayItemID)
	if userID == "" {
		return nil, false, ErrInvalidUserID
	}
	if gatewayItemID == "" {
		return nil, false, ErrInvalidItemID
	}
	if apply == nil {
		return nil, false, errors.New("apply callback is required")
	}

	tx, err := r.store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()

	var existing *UserMediaState
	var existingRow UserMediaState
	err = scanPlaybackHistoryRow(
		tx.QueryRowContext(ctx, `
			SELECT `+repoPlaybackHistorySelectCols+`
			FROM playback_history ph
			WHERE ph.user_id = ? AND ph.virtual_item_id = ?`,
			userID, gatewayItemID,
		),
		&existingRow,
	)
	if err == nil {
		existing = &existingRow
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, false, err
	}

	var (
		favOne int
		isFav  bool
	)
	err = tx.QueryRowContext(ctx, `
		SELECT 1
		FROM favorites
		WHERE user_id = ? AND virtual_item_id = ?
		LIMIT 1`,
		userID, gatewayItemID,
	).Scan(&favOne)
	if err == nil {
		isFav = true
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, false, err
	}
	if existing != nil {
		existing.IsFavorite = isFav
	}

	var (
		itemRT int64
		itemEd string
	)
	err = tx.QueryRowContext(ctx, `
		SELECT runtime_ticks, edition_tag
		FROM virtual_items
		WHERE id = ?`,
		gatewayItemID,
	).Scan(&itemRT, &itemEd)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, false, err
	}

	next, shouldWrite, err := apply(existing, itemRT, itemEd)
	if err != nil {
		return nil, false, err
	}
	next.UserID = userID
	next.GatewayItemID = gatewayItemID
	next.IsFavorite = isFav

	if !shouldWrite {
		return &next, false, nil
	}

	if next.UpdatedAt.IsZero() {
		next.UpdatedAt = time.Now().UTC()
	} else {
		next.UpdatedAt = next.UpdatedAt.UTC()
	}
	if err := execUpsertPlaybackHistory(ctx, tx, next); err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	return &next, true, nil
}

// SetFavorite marks or unmarks a Gateway item as favorite strictly for userID.
func (r *Repository) SetFavorite(ctx context.Context, userID, gatewayItemID string, fav bool) error {
	userID = strings.TrimSpace(userID)
	gatewayItemID = strings.TrimSpace(gatewayItemID)
	if userID == "" {
		return ErrInvalidUserID
	}
	if gatewayItemID == "" {
		return ErrInvalidItemID
	}

	if fav {
		_, err := r.store.Writer().ExecContext(ctx, `
			INSERT OR IGNORE INTO favorites (id, user_id, virtual_item_id, created_at)
			VALUES (?, ?, ?, ?)`,
			storage.NewID(), userID, gatewayItemID, time.Now().UTC(),
		)
		return err
	}
	_, err := r.store.Writer().ExecContext(ctx, `
		DELETE FROM favorites
		WHERE user_id = ? AND virtual_item_id = ?`,
		userID, gatewayItemID,
	)
	return err
}

// ListResumeRows returns resumable local items for userID ordered by most recently played.
func (r *Repository) ListResumeRows(ctx context.Context, userID string, minResumeTicks int64) ([]ResumeItemRow, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, ErrInvalidUserID
	}
	if minResumeTicks < 1 {
		minResumeTicks = 1
	}

	rows, err := r.store.Reader().QueryContext(ctx, `
		SELECT `+repoPlaybackHistorySelectCols+`,
			CASE WHEN f.id IS NOT NULL THEN 1 ELSE 0 END AS is_favorite,
			`+repoVirtualItemSelectCols+`
		FROM playback_history ph
		JOIN virtual_items vi ON vi.id = ph.virtual_item_id
		LEFT JOIN favorites f ON f.user_id = ph.user_id AND f.virtual_item_id = ph.virtual_item_id
		WHERE ph.user_id = ? AND ph.played = 0 AND ph.position_ticks >= ?
		ORDER BY ph.last_played_at DESC, ph.updated_at DESC`,
		userID, minResumeTicks,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	return scanResumeItemRows(rows)
}

// ListAllHistoryRows returns all playback_history items for userID (both in-progress and played),
// joined with local virtual_items snapshots and favorite flags, ordered by last_played_at DESC.
func (r *Repository) ListAllHistoryRows(ctx context.Context, userID string) ([]ResumeItemRow, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, ErrInvalidUserID
	}

	rows, err := r.store.Reader().QueryContext(ctx, `
		SELECT `+repoPlaybackHistorySelectCols+`,
			CASE WHEN f.id IS NOT NULL THEN 1 ELSE 0 END AS is_favorite,
			`+repoVirtualItemSelectCols+`
		FROM playback_history ph
		JOIN virtual_items vi ON vi.id = ph.virtual_item_id
		LEFT JOIN favorites f ON f.user_id = ph.user_id AND f.virtual_item_id = ph.virtual_item_id
		WHERE ph.user_id = ?
		ORDER BY ph.last_played_at DESC, ph.updated_at DESC`,
		userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	return scanResumeItemRows(rows)
}

// DeletePlaybackHistory removes a single playback_history entry strictly for (userID, gatewayItemID).
func (r *Repository) DeletePlaybackHistory(ctx context.Context, userID, gatewayItemID string) error {
	userID = strings.TrimSpace(userID)
	gatewayItemID = strings.TrimSpace(gatewayItemID)
	if userID == "" {
		return ErrInvalidUserID
	}
	if gatewayItemID == "" {
		return ErrInvalidItemID
	}
	_, err := r.store.Writer().ExecContext(ctx, `
		DELETE FROM playback_history
		WHERE user_id = ? AND virtual_item_id = ?`,
		userID, gatewayItemID,
	)
	return err
}

// ListFavoriteRows returns all locally favorited items for userID ordered by favorited time DESC.
func (r *Repository) ListFavoriteRows(ctx context.Context, userID string) ([]FavoriteItemRow, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, ErrInvalidUserID
	}

	rows, err := r.store.Reader().QueryContext(ctx, `
		SELECT
			f.created_at,
			COALESCE(ph.position_ticks, 0),
			COALESCE(ph.runtime_ticks, 0),
			COALESCE(ph.played, 0),
			COALESCE(ph.play_count, 0),
			ph.last_played_at,
			COALESCE(ph.last_upstream_id, ''),
			COALESCE(ph.last_media_source_id, ''),
			COALESCE(ph.last_session_id, ''),
			COALESCE(ph.last_device_id, ''),
			COALESCE(ph.last_edition_tag, ''),
			ph.last_event_at,
			COALESCE(ph.play_counted_session_id, ''),
			ph.updated_at,
			`+repoVirtualItemSelectCols+`
		FROM favorites f
		JOIN virtual_items vi ON vi.id = f.virtual_item_id
		LEFT JOIN playback_history ph ON ph.user_id = f.user_id AND ph.virtual_item_id = f.virtual_item_id
		WHERE f.user_id = ?
		ORDER BY f.created_at DESC`,
		userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]FavoriteItemRow, 0)
	for rows.Next() {
		var (
			row           FavoriteItemRow
			favCreatedRaw any
			playedInt     int
			lastPlayedRaw any
			lastEventRaw  any
			phUpdatedRaw  any
			viCreatedRaw  any
			viUpdatedRaw  any
		)
		if err := rows.Scan(
			&favCreatedRaw,
			&row.State.PositionTicks,
			&row.State.RuntimeTicks,
			&playedInt,
			&row.State.PlayCount,
			&lastPlayedRaw,
			&row.State.LastUpstreamID,
			&row.State.LastMediaSourceID,
			&row.State.LastSessionID,
			&row.State.LastDeviceID,
			&row.State.LastEditionTag,
			&lastEventRaw,
			&row.State.PlayCountedSessionID,
			&phUpdatedRaw,
			&row.Item.ID, &row.Item.ItemType, &row.Item.MediaType, &row.Item.Title, &row.Item.OriginalTitle,
			&row.Item.SortName, &row.Item.ProductionYear, &row.Item.RuntimeTicks,
			&row.Item.DateCreated, &row.Item.PremiereDate, &row.Item.CommunityRating, &row.Item.EditionTag,
			&row.Item.Overview, &row.Item.ImageTagsJSON,
			&row.Item.TMDBID, &row.Item.IMDbID, &row.Item.TVDBID,
			&row.Item.ParentVirtualID, &row.Item.SeriesVirtualID, &row.Item.SeasonVirtualID,
			&row.Item.SeasonNumber, &row.Item.EpisodeNumber, &row.Item.MetadataJSON,
			&viCreatedRaw, &viUpdatedRaw,
		); err != nil {
			return nil, err
		}
		row.FavoritedAt = scanFlexibleTimeValue(favCreatedRaw)
		row.State.UserID = userID
		row.State.GatewayItemID = row.Item.ID
		row.State.Played = playedInt != 0
		row.State.IsFavorite = true
		row.State.LastPlayedAt = scanFlexibleTime(lastPlayedRaw)
		row.State.LastEventAt = scanFlexibleTime(lastEventRaw)
		if phUpdated := scanFlexibleTime(phUpdatedRaw); phUpdated != nil {
			row.State.UpdatedAt = *phUpdated
		} else {
			row.State.UpdatedAt = row.FavoritedAt
		}
		row.Item.CreatedAt = scanFlexibleTimeValue(viCreatedRaw)
		row.Item.UpdatedAt = scanFlexibleTimeValue(viUpdatedRaw)
		out = append(out, row)
	}
	return out, rows.Err()
}

// ListPlayedRows returns all played local items for userID ordered by last_played_at DESC.
func (r *Repository) ListPlayedRows(ctx context.Context, userID string) ([]ResumeItemRow, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, ErrInvalidUserID
	}

	rows, err := r.store.Reader().QueryContext(ctx, `
		SELECT `+repoPlaybackHistorySelectCols+`,
			CASE WHEN f.id IS NOT NULL THEN 1 ELSE 0 END AS is_favorite,
			`+repoVirtualItemSelectCols+`
		FROM playback_history ph
		JOIN virtual_items vi ON vi.id = ph.virtual_item_id
		LEFT JOIN favorites f ON f.user_id = ph.user_id AND f.virtual_item_id = ph.virtual_item_id
		WHERE ph.user_id = ? AND ph.played = 1
		ORDER BY ph.last_played_at DESC, ph.updated_at DESC`,
		userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	return scanResumeItemRows(rows)
}

// ListPlayedItemIDSet returns the set of virtual_item_id marked played=1 for userID.
func (r *Repository) ListPlayedItemIDSet(ctx context.Context, userID string) (map[string]struct{}, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, ErrInvalidUserID
	}

	rows, err := r.store.Reader().QueryContext(ctx, `
		SELECT virtual_item_id
		FROM playback_history
		WHERE user_id = ? AND played = 1`,
		userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]struct{})
	for rows.Next() {
		var vid string
		if err := rows.Scan(&vid); err != nil {
			return nil, err
		}
		out[vid] = struct{}{}
	}
	return out, rows.Err()
}

// ListFavoriteItemIDSet returns the set of virtual_item_id favorited by userID.
func (r *Repository) ListFavoriteItemIDSet(ctx context.Context, userID string) (map[string]struct{}, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, ErrInvalidUserID
	}

	rows, err := r.store.Reader().QueryContext(ctx, `
		SELECT virtual_item_id
		FROM favorites
		WHERE user_id = ?`,
		userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]struct{})
	for rows.Next() {
		var vid string
		if err := rows.Scan(&vid); err != nil {
			return nil, err
		}
		out[vid] = struct{}{}
	}
	return out, rows.Err()
}

// ListWatchedEpisodes returns episode playback_history rows for userID (optionally filtered
// to a single seriesVirtualID), ordered by ph.last_played_at DESC, ph.updated_at DESC.
func (r *Repository) ListWatchedEpisodes(ctx context.Context, userID, seriesVirtualID string) ([]WatchedEpisodeRow, error) {
	userID = strings.TrimSpace(userID)
	seriesVirtualID = strings.TrimSpace(seriesVirtualID)
	if userID == "" {
		return nil, ErrInvalidUserID
	}

	query := `
		SELECT ` + repoPlaybackHistorySelectCols + `,
			CASE WHEN f.id IS NOT NULL THEN 1 ELSE 0 END AS is_favorite,
			` + repoVirtualItemSelectCols + `
		FROM playback_history ph
		JOIN virtual_items vi ON vi.id = ph.virtual_item_id
		LEFT JOIN favorites f ON f.user_id = ph.user_id AND f.virtual_item_id = ph.virtual_item_id
		WHERE ph.user_id = ? AND LOWER(vi.item_type) = 'episode' AND vi.series_virtual_id != ''`
	args := []any{userID}
	if seriesVirtualID != "" {
		query += ` AND vi.series_virtual_id = ?`
		args = append(args, seriesVirtualID)
	}
	query += ` ORDER BY ph.last_played_at DESC, ph.updated_at DESC`

	rows, err := r.store.Reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items, err := scanResumeItemRows(rows)
	if err != nil {
		return nil, err
	}
	out := make([]WatchedEpisodeRow, len(items))
	for i, item := range items {
		out[i] = WatchedEpisodeRow{
			State: item.State,
			Item:  item.Item,
		}
	}
	return out, nil
}

// ListLocalEpisodesBySeries returns locally cached episodes for seriesVirtualID ordered by
// season_number ASC, episode_number ASC, sort_name ASC.
func (r *Repository) ListLocalEpisodesBySeries(ctx context.Context, seriesVirtualID string) ([]storage.VirtualItem, error) {
	seriesVirtualID = strings.TrimSpace(seriesVirtualID)
	if seriesVirtualID == "" {
		return []storage.VirtualItem{}, nil
	}

	rows, err := r.store.Reader().QueryContext(ctx, `
		SELECT `+repoVirtualItemSelectCols+`
		FROM virtual_items vi
		WHERE vi.series_virtual_id = ? AND LOWER(vi.item_type) = 'episode'
		ORDER BY vi.season_number ASC, vi.episode_number ASC, vi.sort_name ASC`,
		seriesVirtualID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]storage.VirtualItem, 0)
	for rows.Next() {
		var vi storage.VirtualItem
		if err := scanVirtualItemRow(rows, &vi); err != nil {
			return nil, err
		}
		out = append(out, vi)
	}
	return out, rows.Err()
}

// GetVirtualItemsByIDs batch-loads virtual_items by ID in chunks of 500.
func (r *Repository) GetVirtualItemsByIDs(ctx context.Context, ids []string) (map[string]storage.VirtualItem, error) {
	unique := repoDedupIDs(ids)
	out := make(map[string]storage.VirtualItem, len(unique))
	if len(unique) == 0 {
		return out, nil
	}

	for start := 0; start < len(unique); start += repoBatchSize {
		end := start + repoBatchSize
		if end > len(unique) {
			end = len(unique)
		}
		chunk := unique[start:end]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}

		rows, err := r.store.Reader().QueryContext(ctx, `
			SELECT `+repoVirtualItemSelectCols+`
			FROM virtual_items vi
			WHERE vi.id IN (`+repoSQLPlaceholders(len(chunk))+`)`,
			args...,
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var vi storage.VirtualItem
			if err := scanVirtualItemRow(rows, &vi); err != nil {
				_ = rows.Close()
				return nil, err
			}
			out[vi.ID] = vi
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}

	return out, nil
}

// GetSeriesProgressCounts returns per-series total and locally played episode counts for userID.
func (r *Repository) GetSeriesProgressCounts(ctx context.Context, userID string, seriesIDs []string) (map[string]ContainerProgressSummary, error) {
	return r.getContainerProgressCounts(ctx, userID, seriesIDs, "series_virtual_id")
}

// GetSeasonProgressCounts returns per-season total and locally played episode counts for userID.
func (r *Repository) GetSeasonProgressCounts(ctx context.Context, userID string, seasonIDs []string) (map[string]ContainerProgressSummary, error) {
	return r.getContainerProgressCounts(ctx, userID, seasonIDs, "season_virtual_id")
}

func (r *Repository) getContainerProgressCounts(ctx context.Context, userID string, containerIDs []string, column string) (map[string]ContainerProgressSummary, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, ErrInvalidUserID
	}
	if column != "series_virtual_id" && column != "season_virtual_id" {
		return nil, fmt.Errorf("unsupported progress column: %s", column)
	}

	unique := repoDedupIDs(containerIDs)
	out := make(map[string]ContainerProgressSummary, len(unique))
	if len(unique) == 0 {
		return out, nil
	}

	for start := 0; start < len(unique); start += repoBatchSize {
		end := start + repoBatchSize
		if end > len(unique) {
			end = len(unique)
		}
		chunk := unique[start:end]
		args := make([]any, 0, len(chunk)+1)
		args = append(args, userID)
		for _, id := range chunk {
			args = append(args, id)
		}

		rows, err := r.store.Reader().QueryContext(ctx, `
			SELECT
				vi.`+column+`,
				COUNT(DISTINCT vi.id) AS total_episodes,
				COUNT(DISTINCT CASE WHEN ph.played = 1 THEN vi.id END) AS played_episodes
			FROM virtual_items vi
			LEFT JOIN playback_history ph
				ON ph.virtual_item_id = vi.id AND ph.user_id = ?
			WHERE LOWER(vi.item_type) = 'episode'
			  AND vi.`+column+` IN (`+repoSQLPlaceholders(len(chunk))+`)
			GROUP BY vi.`+column,
			args...,
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var (
				containerID string
				summary     ContainerProgressSummary
			)
			if err := rows.Scan(&containerID, &summary.TotalEpisodes, &summary.PlayedEpisodes); err != nil {
				_ = rows.Close()
				return nil, err
			}
			out[containerID] = summary
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}

	return out, nil
}

// GetUserSummary returns concise per-user personal state counts and latest playback timestamp.
func (r *Repository) GetUserSummary(ctx context.Context, userID string, minResumeTicks int64) (UserStateSummary, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return UserStateSummary{}, ErrInvalidUserID
	}
	if minResumeTicks < 1 {
		minResumeTicks = 1
	}

	var (
		summary       UserStateSummary
		lastPlayedRaw any
	)
	err := r.store.Reader().QueryRowContext(ctx, `
		SELECT
			COUNT(1),
			COALESCE(SUM(CASE WHEN played = 1 THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN played = 0 AND position_ticks >= ? THEN 1 ELSE 0 END), 0),
			MAX(last_played_at)
		FROM playback_history
		WHERE user_id = ?`,
		minResumeTicks, userID,
	).Scan(&summary.HistoryCount, &summary.PlayedCount, &summary.ResumeCount, &lastPlayedRaw)
	if err != nil {
		return UserStateSummary{}, err
	}
	summary.LastPlayedAt = scanFlexibleTime(lastPlayedRaw)

	err = r.store.Reader().QueryRowContext(ctx, `
		SELECT COUNT(1)
		FROM favorites
		WHERE user_id = ?`,
		userID,
	).Scan(&summary.FavoritesCount)
	if err != nil {
		return UserStateSummary{}, err
	}

	return summary, nil
}

// GetAllUserSummaries returns per-user state summaries for all users with local state using
// grouped SQL queries (zero N+1).
func (r *Repository) GetAllUserSummaries(ctx context.Context, minResumeTicks int64) (map[string]UserStateSummary, error) {
	if minResumeTicks < 1 {
		minResumeTicks = 1
	}

	out := make(map[string]UserStateSummary)

	phRows, err := r.store.Reader().QueryContext(ctx, `
		SELECT
			user_id,
			COUNT(1),
			COALESCE(SUM(CASE WHEN played = 1 THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN played = 0 AND position_ticks >= ? THEN 1 ELSE 0 END), 0),
			MAX(last_played_at)
		FROM playback_history
		GROUP BY user_id`,
		minResumeTicks,
	)
	if err != nil {
		return nil, err
	}
	for phRows.Next() {
		var (
			uid           string
			summary       UserStateSummary
			lastPlayedRaw any
		)
		if err := phRows.Scan(&uid, &summary.HistoryCount, &summary.PlayedCount, &summary.ResumeCount, &lastPlayedRaw); err != nil {
			_ = phRows.Close()
			return nil, err
		}
		summary.LastPlayedAt = scanFlexibleTime(lastPlayedRaw)
		out[uid] = summary
	}
	if err := phRows.Err(); err != nil {
		_ = phRows.Close()
		return nil, err
	}
	_ = phRows.Close()

	favRows, err := r.store.Reader().QueryContext(ctx, `
		SELECT user_id, COUNT(1)
		FROM favorites
		GROUP BY user_id`,
	)
	if err != nil {
		return nil, err
	}
	for favRows.Next() {
		var (
			uid      string
			favCount int
		)
		if err := favRows.Scan(&uid, &favCount); err != nil {
			_ = favRows.Close()
			return nil, err
		}
		summary := out[uid]
		summary.FavoritesCount = favCount
		out[uid] = summary
	}
	if err := favRows.Err(); err != nil {
		_ = favRows.Close()
		return nil, err
	}
	_ = favRows.Close()

	return out, nil
}

// HasUserState reports whether userID has any local row in favorites or playback_history for gatewayItemID.
func (r *Repository) HasUserState(ctx context.Context, userID, gatewayItemID string) (bool, error) {
	userID = strings.TrimSpace(userID)
	gatewayItemID = strings.TrimSpace(gatewayItemID)
	if userID == "" || gatewayItemID == "" {
		return false, nil
	}

	var exists int
	err := r.store.Reader().QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM favorites WHERE user_id = ? AND virtual_item_id = ?
			UNION ALL
			SELECT 1 FROM playback_history WHERE user_id = ? AND virtual_item_id = ?
		)`,
		userID, gatewayItemID, userID, gatewayItemID,
	).Scan(&exists)
	if err != nil {
		return false, err
	}
	return exists != 0, nil
}

// ListItemIDsInParentScope returns the set of virtual_item_id belonging to parentVirtualID:
// direct virtual_items hierarchy matches (parent_virtual_id, series_virtual_id, season_virtual_id),
// item_mappings whose (upstream_id, upstream_library_id) matches (upstream_id, upstream_item_id)
// of parentVirtualID (supporting Primary Catalog real library folders), virtual library mappings,
// plus child seasons/episodes under matched series/folders.
func (r *Repository) ListItemIDsInParentScope(ctx context.Context, parentVirtualID string) (map[string]struct{}, error) {
	parentVirtualID = strings.TrimSpace(parentVirtualID)
	out := make(map[string]struct{})
	if parentVirtualID == "" {
		return out, nil
	}

	rows, err := r.store.Reader().QueryContext(ctx, `
		WITH direct_scope(vid) AS (
			SELECT id
			FROM virtual_items
			WHERE parent_virtual_id = ?
			   OR series_virtual_id = ?
			   OR season_virtual_id = ?
			UNION
			SELECT im.virtual_item_id
			FROM item_mappings im
			JOIN item_mappings parent_im
				ON parent_im.upstream_id = im.upstream_id
			   AND parent_im.upstream_item_id = im.upstream_library_id
			WHERE parent_im.virtual_item_id = ?
			  AND parent_im.upstream_item_id != ''
			  AND im.upstream_library_id != ''
			UNION
			SELECT im.virtual_item_id
			FROM item_mappings im
			JOIN library_mappings lm
				ON lm.upstream_id = im.upstream_id
			   AND lm.upstream_library_id = im.upstream_library_id
			WHERE lm.virtual_library_id = ?
			  AND lm.status = 'mapped'
			  AND im.upstream_library_id != ''
		)
		SELECT vid FROM direct_scope
		UNION
		SELECT vi.id
		FROM virtual_items vi
		WHERE (vi.series_virtual_id != '' AND vi.series_virtual_id IN (SELECT vid FROM direct_scope))
		   OR (vi.season_virtual_id != '' AND vi.season_virtual_id IN (SELECT vid FROM direct_scope))
		   OR (vi.parent_virtual_id != '' AND vi.parent_virtual_id IN (SELECT vid FROM direct_scope))`,
		parentVirtualID, parentVirtualID, parentVirtualID, parentVirtualID, parentVirtualID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var vid string
		if err := rows.Scan(&vid); err != nil {
			return nil, err
		}
		if vid != "" {
			out[vid] = struct{}{}
		}
	}
	return out, rows.Err()
}

func execUpsertPlaybackHistory(ctx context.Context, exec repoExecer, st UserMediaState) error {
	updatedAt := st.UpdatedAt.UTC()
	if st.UpdatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	lastPlayedAt := updatedAt
	if st.LastPlayedAt != nil && !st.LastPlayedAt.IsZero() {
		lastPlayedAt = st.LastPlayedAt.UTC()
	}
	var lastEventAt any
	if st.LastEventAt != nil && !st.LastEventAt.IsZero() {
		lastEventAt = st.LastEventAt.UTC()
	}

	posTicks := st.PositionTicks
	if posTicks < 0 {
		posTicks = 0
	}
	rtTicks := st.RuntimeTicks
	if rtTicks < 0 {
		rtTicks = 0
	}
	playCount := st.PlayCount
	if playCount < 0 {
		playCount = 0
	}

	_, err := exec.ExecContext(ctx, `
		INSERT INTO playback_history (
			id, user_id, virtual_item_id,
			position_ticks, runtime_ticks, played, play_count, last_played_at,
			last_upstream_id, last_media_source_id, last_session_id, last_device_id,
			last_edition_tag, last_event_at, play_counted_session_id, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(user_id, virtual_item_id) DO UPDATE SET
			position_ticks = excluded.position_ticks,
			runtime_ticks = excluded.runtime_ticks,
			played = excluded.played,
			play_count = excluded.play_count,
			last_played_at = excluded.last_played_at,
			last_upstream_id = excluded.last_upstream_id,
			last_media_source_id = excluded.last_media_source_id,
			last_session_id = excluded.last_session_id,
			last_device_id = excluded.last_device_id,
			last_edition_tag = excluded.last_edition_tag,
			last_event_at = excluded.last_event_at,
			play_counted_session_id = excluded.play_counted_session_id,
			updated_at = excluded.updated_at`,
		storage.NewID(), st.UserID, st.GatewayItemID,
		posTicks, rtTicks, repoBoolToInt(st.Played), playCount, lastPlayedAt,
		st.LastUpstreamID, st.LastMediaSourceID, st.LastSessionID, st.LastDeviceID,
		st.LastEditionTag, lastEventAt, st.PlayCountedSessionID, updatedAt,
	)
	return err
}

func scanPlaybackHistoryRow(s repoScanner, st *UserMediaState) error {
	var (
		playedInt     int
		lastPlayedRaw any
		lastEventRaw  any
		updatedRaw    any
	)
	err := s.Scan(
		&st.UserID, &st.GatewayItemID, &st.PositionTicks, &st.RuntimeTicks,
		&playedInt, &st.PlayCount, &lastPlayedRaw,
		&st.LastUpstreamID, &st.LastMediaSourceID, &st.LastSessionID,
		&st.LastDeviceID, &st.LastEditionTag, &lastEventRaw,
		&st.PlayCountedSessionID, &updatedRaw,
	)
	if err != nil {
		return err
	}
	st.Played = playedInt != 0
	st.LastPlayedAt = scanFlexibleTime(lastPlayedRaw)
	st.LastEventAt = scanFlexibleTime(lastEventRaw)
	st.UpdatedAt = scanFlexibleTimeValue(updatedRaw)
	return nil
}

func scanVirtualItemRow(s repoScanner, vi *storage.VirtualItem) error {
	var (
		createdRaw any
		updatedRaw any
	)
	err := s.Scan(
		&vi.ID, &vi.ItemType, &vi.MediaType, &vi.Title, &vi.OriginalTitle, &vi.SortName, &vi.ProductionYear, &vi.RuntimeTicks,
		&vi.DateCreated, &vi.PremiereDate, &vi.CommunityRating, &vi.EditionTag, &vi.Overview, &vi.ImageTagsJSON,
		&vi.TMDBID, &vi.IMDbID, &vi.TVDBID, &vi.ParentVirtualID, &vi.SeriesVirtualID, &vi.SeasonVirtualID,
		&vi.SeasonNumber, &vi.EpisodeNumber, &vi.MetadataJSON, &createdRaw, &updatedRaw,
	)
	if err != nil {
		return err
	}
	vi.CreatedAt = scanFlexibleTimeValue(createdRaw)
	vi.UpdatedAt = scanFlexibleTimeValue(updatedRaw)
	return nil
}

func scanResumeItemRows(rows *sql.Rows) ([]ResumeItemRow, error) {
	out := make([]ResumeItemRow, 0)
	for rows.Next() {
		var (
			row           ResumeItemRow
			playedInt     int
			favInt        int
			lastPlayedRaw any
			lastEventRaw  any
			phUpdatedRaw  any
			viCreatedRaw  any
			viUpdatedRaw  any
		)
		if err := rows.Scan(
			&row.State.UserID, &row.State.GatewayItemID, &row.State.PositionTicks, &row.State.RuntimeTicks,
			&playedInt, &row.State.PlayCount, &lastPlayedRaw,
			&row.State.LastUpstreamID, &row.State.LastMediaSourceID, &row.State.LastSessionID,
			&row.State.LastDeviceID, &row.State.LastEditionTag, &lastEventRaw,
			&row.State.PlayCountedSessionID, &phUpdatedRaw,
			&favInt,
			&row.Item.ID, &row.Item.ItemType, &row.Item.MediaType, &row.Item.Title, &row.Item.OriginalTitle,
			&row.Item.SortName, &row.Item.ProductionYear, &row.Item.RuntimeTicks,
			&row.Item.DateCreated, &row.Item.PremiereDate, &row.Item.CommunityRating, &row.Item.EditionTag,
			&row.Item.Overview, &row.Item.ImageTagsJSON,
			&row.Item.TMDBID, &row.Item.IMDbID, &row.Item.TVDBID,
			&row.Item.ParentVirtualID, &row.Item.SeriesVirtualID, &row.Item.SeasonVirtualID,
			&row.Item.SeasonNumber, &row.Item.EpisodeNumber, &row.Item.MetadataJSON,
			&viCreatedRaw, &viUpdatedRaw,
		); err != nil {
			return nil, err
		}
		row.State.Played = playedInt != 0
		row.State.IsFavorite = favInt != 0
		row.State.LastPlayedAt = scanFlexibleTime(lastPlayedRaw)
		row.State.LastEventAt = scanFlexibleTime(lastEventRaw)
		row.State.UpdatedAt = scanFlexibleTimeValue(phUpdatedRaw)
		row.Item.CreatedAt = scanFlexibleTimeValue(viCreatedRaw)
		row.Item.UpdatedAt = scanFlexibleTimeValue(viUpdatedRaw)
		out = append(out, row)
	}
	return out, rows.Err()
}

var flexibleTimeLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05Z07:00",
	"2006-01-02 15:04:05.999999999 -0700 MST",
	"2006-01-02 15:04:05 -0700 MST",
	"2006-01-02 15:04:05.999999999 -0700",
	"2006-01-02 15:04:05 -0700",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02 15:04:05",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02T15:04:05",
	"2006-01-02",
}

// scanFlexibleTime converts a SQLite DATETIME value scanned into any (time.Time, string, []byte,
// or nil) into a UTC *time.Time. Handles both Go-serialized timestamps and SQLite CURRENT_TIMESTAMP.
func scanFlexibleTime(raw any) *time.Time {
	if raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case time.Time:
		if v.IsZero() {
			return nil
		}
		t := v.UTC()
		return &t
	case *time.Time:
		if v == nil || v.IsZero() {
			return nil
		}
		t := v.UTC()
		return &t
	case []byte:
		return parseFlexibleTimeString(string(v))
	case string:
		return parseFlexibleTimeString(v)
	default:
		return parseFlexibleTimeString(fmt.Sprint(v))
	}
}

func parseFlexibleTimeString(s string) *time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	if idx := strings.Index(s, " m="); idx > 0 {
		s = strings.TrimSpace(s[:idx])
	}
	for _, layout := range flexibleTimeLayouts {
		if parsed, err := time.Parse(layout, s); err == nil {
			t := parsed.UTC()
			return &t
		}
	}
	return nil
}

func scanFlexibleTimeValue(raw any) time.Time {
	if t := scanFlexibleTime(raw); t != nil {
		return *t
	}
	return time.Time{}
}

func repoDedupIDs(ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func repoSQLPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(n*2 - 1)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('?')
	}
	return b.String()
}

func repoBoolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
