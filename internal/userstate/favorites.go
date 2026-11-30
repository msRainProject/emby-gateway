package userstate

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"relay/internal/metadata"
	"relay/internal/storage"
)

// SetFavorite persists a user's favorite toggle strictly to Relay's local SQLite store
// (never mutating any upstream server) and returns the authoritative local Emby UserData payload.
func (s *Service) SetFavorite(ctx context.Context, userID, gatewayItemID string, fav bool) (map[string]any, error) {
	uid := strings.TrimSpace(userID)
	if uid == "" {
		return nil, ErrInvalidUserID
	}
	itemID := strings.TrimSpace(gatewayItemID)
	if itemID == "" {
		return nil, ErrInvalidItemID
	}
	if s == nil || s.repo == nil {
		return nil, errors.New("userstate service not initialized")
	}

	if err := s.repo.SetFavorite(ctx, uid, itemID, fav); err != nil {
		return nil, err
	}
	return s.BuildUserDataResponse(ctx, uid, itemID)
}

// ParseFavoritesQuery parses Emby favorites listing query parameters case-insensitively.
func ParseFavoritesQuery(q url.Values, serverID string) FavoritesQuery {
	out := FavoritesQuery{
		ServerID: strings.TrimSpace(serverID),
	}
	if len(q) == 0 {
		return out
	}

	if raw := favQueryGetCI(q, "StartIndex"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			out.StartIndex = n
		}
	}
	if raw := favQueryGetCI(q, "Limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			out.Limit = n
		}
	}

	out.IncludeItemTypes = favQueryTokensCI(q, "IncludeItemTypes")
	out.ExcludeItemTypes = favQueryTokensCI(q, "ExcludeItemTypes")
	out.MediaTypes = favQueryTokensCI(q, "MediaTypes")
	out.ParentID = strings.TrimSpace(favQueryGetCI(q, "ParentId"))
	out.SeriesID = strings.TrimSpace(favQueryGetCI(q, "SeriesId"))
	out.SeasonID = strings.TrimSpace(favQueryGetCI(q, "SeasonId"))
	out.SearchTerm = strings.TrimSpace(favQueryGetCI(q, "SearchTerm"))
	out.SortBy = strings.TrimSpace(favQueryGetCI(q, "SortBy"))

	sortOrder := strings.TrimSpace(favQueryGetCI(q, "SortOrder"))
	if strings.EqualFold(sortOrder, "Descending") || strings.EqualFold(sortOrder, "Desc") {
		out.SortDescending = true
	}

	return out
}

// ListFavorites lists a user's local favorites directly from Relay SQLite without requiring
// upstream availability, applying filtering, sorting, Episode series-name enrichment, and
// authoritative local UserData overlay.
func (s *Service) ListFavorites(ctx context.Context, userID string, q FavoritesQuery) (map[string]any, error) {
	uid := strings.TrimSpace(userID)
	if uid == "" {
		return nil, ErrInvalidUserID
	}
	if s == nil || s.repo == nil {
		return nil, errors.New("userstate service not initialized")
	}

	startIndex := q.StartIndex
	if startIndex < 0 {
		startIndex = 0
	}

	rows, err := s.repo.ListFavoriteRows(ctx, uid)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return map[string]any{
			"Items":            []any{},
			"TotalRecordCount": 0,
			"StartIndex":       startIndex,
		}, nil
	}

	parentID := strings.TrimSpace(q.ParentID)
	var parentScope map[string]struct{}
	if parentID != "" {
		parentScope, err = s.repo.ListItemIDsInParentScope(ctx, parentID)
		if err != nil {
			return nil, err
		}
	}

	includeTypes := favLowerSet(q.IncludeItemTypes)
	excludeTypes := favLowerSet(q.ExcludeItemTypes)
	mediaTypes := favLowerSet(q.MediaTypes)
	seriesID := strings.TrimSpace(q.SeriesID)
	seasonID := strings.TrimSpace(q.SeasonID)
	searchLower := strings.ToLower(strings.TrimSpace(q.SearchTerm))

	filtered := make([]FavoriteItemRow, 0, len(rows))
	for _, row := range rows {
		if row.Item.ID == "" {
			row.Item.ID = row.State.GatewayItemID
		}
		if !favMatchesItemCriteria(row.Item, includeTypes, excludeTypes, mediaTypes, parentID, parentScope, seriesID, seasonID, searchLower, nil) {
			continue
		}
		filtered = append(filtered, row)
	}

	favSortRows(filtered, q.SortBy, q.SortDescending)

	total := len(filtered)
	pageRows := favSliceRows(filtered, startIndex, q.Limit)
	if len(pageRows) == 0 {
		return map[string]any{
			"Items":            []any{},
			"TotalRecordCount": total,
			"StartIndex":       startIndex,
		}, nil
	}

	items := make([]storage.VirtualItem, len(pageRows))
	for i, row := range pageRows {
		items[i] = row.Item
	}

	pageItems, err := s.favBuildEnrichedDTOs(ctx, items, q.ServerID)
	if err != nil {
		return nil, err
	}
	if err := s.OverlayUserData(ctx, uid, pageItems); err != nil {
		return nil, err
	}

	return map[string]any{
		"Items":            pageItems,
		"TotalRecordCount": total,
		"StartIndex":       startIndex,
	}, nil
}

// favBuildEnrichedDTOs converts VirtualItems into Emby BaseItemDtos and batch-populates
// missing SeriesName (and SeriesPrimaryImageTag) for Episode items.
func (s *Service) favBuildEnrichedDTOs(ctx context.Context, items []storage.VirtualItem, serverID string) ([]any, error) {
	if len(items) == 0 {
		return []any{}, nil
	}

	var seriesIDs []string
	seenSeries := make(map[string]struct{})
	for _, vi := range items {
		if strings.EqualFold(vi.ItemType, "Episode") && vi.SeriesVirtualID != "" {
			if _, ok := seenSeries[vi.SeriesVirtualID]; !ok {
				seenSeries[vi.SeriesVirtualID] = struct{}{}
				seriesIDs = append(seriesIDs, vi.SeriesVirtualID)
			}
		}
	}

	var seriesMap map[string]storage.VirtualItem
	if len(seriesIDs) > 0 && s != nil && s.repo != nil {
		var err error
		seriesMap, err = s.repo.GetVirtualItemsByIDs(ctx, seriesIDs)
		if err != nil {
			return nil, err
		}
	}

	out := make([]any, 0, len(items))
	for _, vi := range items {
		dto := metadata.BuildBaseItemDTO(vi, serverID, "")
		if strings.EqualFold(vi.ItemType, "Episode") && vi.SeriesVirtualID != "" {
			if series, ok := seriesMap[vi.SeriesVirtualID]; ok {
				if strings.TrimSpace(favMapString(dto["SeriesName"])) == "" && series.Title != "" {
					dto["SeriesName"] = series.Title
				}
				if strings.TrimSpace(favMapString(dto["SeriesPrimaryImageTag"])) == "" {
					if primaryTag := favExtractPrimaryImageTag(series.ImageTagsJSON); primaryTag != "" {
						dto["SeriesPrimaryImageTag"] = primaryTag
					}
				}
			}
		}
		out = append(out, dto)
	}
	return out, nil
}

func favMatchesItemCriteria(
	vi storage.VirtualItem,
	includeTypes map[string]struct{},
	excludeTypes map[string]struct{},
	mediaTypes map[string]struct{},
	parentID string,
	parentScope map[string]struct{},
	seriesID string,
	seasonID string,
	searchLower string,
	idSet map[string]struct{},
) bool {
	if len(idSet) > 0 {
		if _, ok := idSet[vi.ID]; !ok {
			return false
		}
	}

	itemTypeLower := strings.ToLower(strings.TrimSpace(vi.ItemType))
	if len(includeTypes) > 0 {
		if _, ok := includeTypes[itemTypeLower]; !ok {
			return false
		}
	}
	if len(excludeTypes) > 0 {
		if _, ok := excludeTypes[itemTypeLower]; ok {
			return false
		}
	}

	if len(mediaTypes) > 0 {
		mt := strings.ToLower(favEffectiveMediaType(vi))
		if mt == "" {
			return false
		}
		if _, ok := mediaTypes[mt]; !ok {
			return false
		}
	}

	if parentID != "" {
		_, inScope := parentScope[vi.ID]
		if !inScope &&
			vi.ParentVirtualID != parentID &&
			vi.SeriesVirtualID != parentID &&
			vi.SeasonVirtualID != parentID {
			return false
		}
	}

	if seriesID != "" && vi.SeriesVirtualID != seriesID {
		return false
	}
	if seasonID != "" && vi.SeasonVirtualID != seasonID {
		return false
	}

	if searchLower != "" {
		titleMatch := strings.Contains(strings.ToLower(vi.Title), searchLower)
		origMatch := vi.OriginalTitle != "" && strings.Contains(strings.ToLower(vi.OriginalTitle), searchLower)
		if !titleMatch && !origMatch {
			return false
		}
	}

	return true
}

func favEffectiveMediaType(vi storage.VirtualItem) string {
	if mt := strings.TrimSpace(vi.MediaType); mt != "" {
		return mt
	}
	if favIsFolderType(vi.ItemType) {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(vi.ItemType)) {
	case "movie", "episode", "video":
		return "Video"
	case "audio":
		return "Audio"
	default:
		return ""
	}
}

func favIsFolderType(itemType string) bool {
	switch strings.ToLower(strings.TrimSpace(itemType)) {
	case "series", "season", "collectionfolder", "folder", "boxset":
		return true
	default:
		return false
	}
}

func favSortRows(rows []FavoriteItemRow, sortBy string, desc bool) {
	if len(rows) <= 1 {
		return
	}

	primary := favPrimarySortField(sortBy)
	if primary == "random" {
		rand.Shuffle(len(rows), func(i, j int) {
			rows[i], rows[j] = rows[j], rows[i]
		})
		return
	}

	sort.SliceStable(rows, func(i, j int) bool {
		a := rows[i]
		b := rows[j]

		if primary == "" {
			if cmp := favCompareTime(a.FavoritedAt, b.FavoritedAt); cmp != 0 {
				return cmp > 0 // default FavoritedAt DESC
			}
			return favCompareItemTieBreak(a.Item, b.Item) < 0
		}

		cmp, recognized := favCompareSortField(a.Item, a.State, a.FavoritedAt, b.Item, b.State, b.FavoritedAt, primary)
		if !recognized {
			if fcmp := favCompareTime(a.FavoritedAt, b.FavoritedAt); fcmp != 0 {
				return fcmp > 0
			}
			return favCompareItemTieBreak(a.Item, b.Item) < 0
		}
		if cmp != 0 {
			if desc {
				return cmp > 0
			}
			return cmp < 0
		}
		return favCompareItemTieBreak(a.Item, b.Item) < 0
	})
}

func favCompareSortField(
	itemA storage.VirtualItem,
	stateA UserMediaState,
	favAtA time.Time,
	itemB storage.VirtualItem,
	stateB UserMediaState,
	favAtB time.Time,
	primary string,
) (int, bool) {
	switch primary {
	case "sortname":
		return strings.Compare(favNormalizedSortName(itemA), favNormalizedSortName(itemB)), true
	case "name":
		return strings.Compare(strings.ToLower(itemA.Title), strings.ToLower(itemB.Title)), true
	case "isfolderorsortname":
		fa := favIsFolderType(itemA.ItemType)
		fb := favIsFolderType(itemB.ItemType)
		if fa != fb {
			if fa {
				return -1, true
			}
			return 1, true
		}
		return strings.Compare(favNormalizedSortName(itemA), favNormalizedSortName(itemB)), true
	case "datecreated":
		return favCompareDateCreated(itemA, itemB), true
	case "premieredate":
		return favCompareDateStrings(itemA.PremiereDate, itemB.PremiereDate), true
	case "productionyear":
		return favCompareInt(itemA.ProductionYear, itemB.ProductionYear), true
	case "communityrating":
		return favCompareFloat(itemA.CommunityRating, itemB.CommunityRating), true
	case "dateplayed":
		return favCompareTimePtr(stateA.LastPlayedAt, stateB.LastPlayedAt), true
	case "playcount":
		return favCompareInt(stateA.PlayCount, stateB.PlayCount), true
	case "runtime":
		return favCompareInt64(itemA.RuntimeTicks, itemB.RuntimeTicks), true
	case "favoritedat", "datefavorited":
		return favCompareTime(favAtA, favAtB), true
	default:
		return 0, false
	}
}

func favCompareItemTieBreak(a, b storage.VirtualItem) int {
	if cmp := strings.Compare(favNormalizedSortName(a), favNormalizedSortName(b)); cmp != 0 {
		return cmp
	}
	return strings.Compare(a.ID, b.ID)
}

func favNormalizedSortName(vi storage.VirtualItem) string {
	if s := strings.TrimSpace(vi.SortName); s != "" {
		return strings.ToLower(s)
	}
	return strings.ToLower(strings.TrimSpace(vi.Title))
}

func favCompareDateCreated(a, b storage.VirtualItem) int {
	ta, okA := favParseTimestamp(a.DateCreated)
	if !okA && !a.CreatedAt.IsZero() {
		ta, okA = a.CreatedAt, true
	}
	tb, okB := favParseTimestamp(b.DateCreated)
	if !okB && !b.CreatedAt.IsZero() {
		tb, okB = b.CreatedAt, true
	}
	if okA && okB {
		return favCompareTime(ta, tb)
	}
	if okA != okB {
		if okA {
			return 1
		}
		return -1
	}
	return strings.Compare(strings.TrimSpace(a.DateCreated), strings.TrimSpace(b.DateCreated))
}

func favCompareDateStrings(a, b string) int {
	ta, okA := favParseTimestamp(a)
	tb, okB := favParseTimestamp(b)
	if okA && okB {
		return favCompareTime(ta, tb)
	}
	if okA != okB {
		if okA {
			return 1
		}
		return -1
	}
	return strings.Compare(strings.TrimSpace(a), strings.TrimSpace(b))
}

func favParseTimestamp(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func favCompareTime(a, b time.Time) int {
	if a.Before(b) {
		return -1
	}
	if a.After(b) {
		return 1
	}
	return 0
}

func favCompareTimePtr(a, b *time.Time) int {
	var ta, tb time.Time
	if a != nil {
		ta = *a
	}
	if b != nil {
		tb = *b
	}
	return favCompareTime(ta, tb)
}

func favCompareInt(a, b int) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

func favCompareInt64(a, b int64) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

func favCompareFloat(a, b float64) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

func favPrimarySortField(sortBy string) string {
	s := strings.ToLower(strings.TrimSpace(sortBy))
	if idx := strings.IndexByte(s, ','); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	return s
}

func favSliceRows(rows []FavoriteItemRow, startIndex, limit int) []FavoriteItemRow {
	if startIndex < 0 {
		startIndex = 0
	}
	if startIndex >= len(rows) {
		return nil
	}
	end := len(rows)
	if limit > 0 && startIndex+limit < end {
		end = startIndex + limit
	}
	return rows[startIndex:end]
}

func favQueryGetCI(q url.Values, key string) string {
	for k, vals := range q {
		if strings.EqualFold(k, key) {
			for _, v := range vals {
				if trimmed := strings.TrimSpace(v); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

func favQueryTokensCI(q url.Values, key string) []string {
	var out []string
	for k, vals := range q {
		if !strings.EqualFold(k, key) {
			continue
		}
		for _, raw := range vals {
			for _, tok := range favSplitTokens(raw) {
				out = append(out, tok)
			}
		}
	}
	return out
}

func favSplitTokens(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '|'
	})
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func favLowerSet(values []string) map[string]struct{} {
	if len(values) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(values))
	for _, v := range values {
		if s := strings.ToLower(strings.TrimSpace(v)); s != "" {
			out[s] = struct{}{}
		}
	}
	return out
}

func favExactSet(values []string) map[string]struct{} {
	if len(values) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(values))
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			out[s] = struct{}{}
		}
	}
	return out
}

func favMapString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func favExtractPrimaryImageTag(imageTagsJSON string) string {
	if imageTagsJSON == "" || imageTagsJSON == "{}" {
		return ""
	}
	var tags map[string]any
	if err := json.Unmarshal([]byte(imageTagsJSON), &tags); err != nil {
		return ""
	}
	if p, ok := tags["Primary"].(string); ok {
		return strings.TrimSpace(p)
	}
	return ""
}
