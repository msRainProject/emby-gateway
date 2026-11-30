package userstate

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"relay/internal/matcher"
)

// upstreamPersonalStateKeys lists lowercased top-level Emby DTO keys that carry
// upstream per-user personal state and must be stripped before caching or overlay.
// Public rating fields such as CommunityRating, CriticRating, and OfficialRating
// are intentionally excluded and preserved.
var upstreamPersonalStateKeys = map[string]struct{}{
	"userdata":              {},
	"playbackpositionticks": {},
	"playedpercentage":      {},
	"playcount":             {},
	"isfavorite":            {},
	"played":                {},
	"lastplayeddate":        {},
	"unplayeditemcount":     {},
	"likes":                 {},
	"rating":                {},
}

// StripUpstreamUserData removes upstream UserData and top-level personal state fields
// from an Emby item or search hint DTO while preserving public metadata (including
// CommunityRating and CriticRating). Safe to call before inserting DTOs into any cache.
func StripUpstreamUserData(item map[string]any) {
	if item == nil {
		return
	}
	for k := range item {
		if _, drop := upstreamPersonalStateKeys[strings.ToLower(k)]; drop {
			delete(item, k)
		}
	}
}

// StripUpstreamUserDataSlice strips upstream personal state fields from every map item in items.
func StripUpstreamUserDataSlice(items []any) {
	for _, elem := range items {
		if m, ok := elem.(map[string]any); ok {
			StripUpstreamUserData(m)
		}
	}
}

// StripUpstreamUserDataMaps strips upstream personal state fields from every map in items.
func StripUpstreamUserDataMaps(items []map[string]any) {
	for _, m := range items {
		StripUpstreamUserData(m)
	}
}

// StripUpstreamQueryResult strips upstream personal state fields from Items and SearchHints
// collections within an Emby QueryResult / SearchHintResult envelope.
func StripUpstreamQueryResult(qr map[string]any) {
	if qr == nil {
		return
	}
	for k, v := range qr {
		if v == nil {
			continue
		}
		if !strings.EqualFold(k, "Items") && !strings.EqualFold(k, "SearchHints") {
			continue
		}
		switch list := v.(type) {
		case []any:
			StripUpstreamUserDataSlice(list)
		case []map[string]any:
			StripUpstreamUserDataMaps(list)
		}
	}
}

// BuildUserDataMap deterministically constructs an Emby UserItemDataDto strictly from
// Relay's authoritative local state without ever falling back to upstream fields.
func BuildUserDataMap(
	gatewayItemID string,
	state *UserMediaState,
	runtimeTicks int64,
	editionTag string,
	progress *ContainerProgressSummary,
) map[string]any {
	played := false
	if state != nil && state.Played {
		played = true
	} else if progress != nil && progress.TotalEpisodes > 0 && progress.PlayedEpisodes >= progress.TotalEpisodes {
		played = true
	}

	var posTicks int64
	if state != nil && !played && state.PositionTicks > 0 &&
		IsVersionResumeCompatible(state.RuntimeTicks, state.LastEditionTag, runtimeTicks, editionTag) {
		posTicks = state.PositionTicks
	}

	playCount := 0
	isFavorite := false
	if state != nil {
		if state.PlayCount > 0 {
			playCount = state.PlayCount
		}
		isFavorite = state.IsFavorite
	}

	effRuntime := runtimeTicks
	if effRuntime <= 0 && state != nil {
		effRuntime = state.RuntimeTicks
	}

	var playedPct float64
	if played {
		playedPct = 100.0
	} else if posTicks > 0 && effRuntime > 0 {
		playedPct = min(100.0, float64(posTicks)*100.0/float64(effRuntime))
	}

	ud := map[string]any{
		"PlaybackPositionTicks": posTicks,
		"PlayCount":             playCount,
		"IsFavorite":            isFavorite,
		"Played":                played,
		"PlayedPercentage":      playedPct,
		"Key":                   gatewayItemID,
		"ItemId":                gatewayItemID,
	}

	if state != nil && state.LastPlayedAt != nil && !state.LastPlayedAt.IsZero() {
		ud["LastPlayedDate"] = state.LastPlayedAt.UTC().Format(time.RFC3339Nano)
	}

	if progress != nil && progress.TotalEpisodes > 0 {
		ud["UnplayedItemCount"] = max(0, progress.TotalEpisodes-progress.PlayedEpisodes)
	}

	return ud
}

// OverlayUserData strips upstream personal state from all item maps in items and attaches
// Relay's authoritative local UserData using batch SQLite lookups (zero N+1 queries).
func (s *Service) OverlayUserData(ctx context.Context, userID string, items []any) error {
	if len(items) == 0 {
		return nil
	}
	return s.overlayMaps(ctx, userID, overlayExtractMaps(items), false, nil)
}

// OverlayItemMaps strips upstream personal state from all items and attaches Relay's
// authoritative local UserData using batch SQLite lookups (zero N+1 queries).
func (s *Service) OverlayItemMaps(ctx context.Context, userID string, items []map[string]any) error {
	if len(items) == 0 {
		return nil
	}
	return s.overlayMaps(ctx, userID, items, false, nil)
}

// OverlayItem strips upstream personal state from a single Emby item DTO and attaches
// Relay's authoritative local UserData, honoring optional cross-source compatibility
// overrides in opts.
func (s *Service) OverlayItem(ctx context.Context, userID string, item map[string]any, opts ...OverlayOptions) error {
	if item == nil {
		return nil
	}
	var merged *OverlayOptions
	if len(opts) > 0 {
		var o OverlayOptions
		for _, opt := range opts {
			if opt.TargetRuntimeTicks > 0 {
				o.TargetRuntimeTicks = opt.TargetRuntimeTicks
			}
			if ed := strings.TrimSpace(opt.TargetEditionTag); ed != "" {
				o.TargetEditionTag = ed
			}
		}
		if o.TargetRuntimeTicks > 0 || o.TargetEditionTag != "" {
			merged = &o
		}
	}
	return s.overlayMaps(ctx, userID, []map[string]any{item}, false, merged)
}

// OverlayQueryResult strips upstream personal state and overlays Relay's authoritative
// local UserData onto both Items and SearchHints within qr.
func (s *Service) OverlayQueryResult(ctx context.Context, userID string, qr map[string]any) error {
	if qr == nil {
		return nil
	}
	// Strip upfront so no upstream personal state can leak even if a query fails partway.
	StripUpstreamQueryResult(qr)

	for k, v := range qr {
		if v == nil {
			continue
		}
		switch {
		case strings.EqualFold(k, "Items"):
			switch items := v.(type) {
			case []any:
				if err := s.OverlayUserData(ctx, userID, items); err != nil {
					return err
				}
			case []map[string]any:
				if err := s.OverlayItemMaps(ctx, userID, items); err != nil {
					return err
				}
			}
		case strings.EqualFold(k, "SearchHints"):
			switch hints := v.(type) {
			case []any:
				if err := s.OverlaySearchHints(ctx, userID, hints); err != nil {
					return err
				}
			case []map[string]any:
				if err := s.overlayMaps(ctx, userID, hints, true, nil); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// OverlaySearchHints strips upstream personal state from each SearchHint DTO, batch-loads
// local user state by ItemId (or Id fallback), and attaches authoritative UserData.
func (s *Service) OverlaySearchHints(ctx context.Context, userID string, hints []any) error {
	if len(hints) == 0 {
		return nil
	}
	return s.overlayMaps(ctx, userID, overlayExtractMaps(hints), true, nil)
}

// BuildUserDataResponse builds an authoritative Emby UserData response map for direct
// UserData endpoints (such as FavoriteItems and PlayedItems) from Relay local state and
// optional virtual_items metadata.
func (s *Service) BuildUserDataResponse(ctx context.Context, userID, gatewayItemID string) (map[string]any, error) {
	uid := strings.TrimSpace(userID)
	if uid == "" {
		return nil, ErrInvalidUserID
	}
	itemID := strings.TrimSpace(gatewayItemID)
	if itemID == "" {
		return nil, ErrInvalidItemID
	}
	if s == nil || s.repo == nil {
		return BuildUserDataMap(itemID, nil, 0, "", nil), nil
	}

	state, err := s.repo.GetState(ctx, uid, itemID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			state = nil
		} else {
			return nil, err
		}
	}

	var runtimeTicks int64
	var editionTag string
	var progress *ContainerProgressSummary

	vitems, err := s.repo.GetVirtualItemsByIDs(ctx, []string{itemID})
	if err != nil {
		return nil, err
	}
	if vi, ok := vitems[itemID]; ok {
		runtimeTicks = vi.RuntimeTicks
		editionTag = overlayNormalizeTargetEdition(vi.EditionTag)
		if editionTag == "" {
			editionTag = matcher.ExtractEditionTag(vi.Title)
		}
		if editionTag == "" {
			editionTag = matcher.ExtractEditionTag(vi.OriginalTitle)
		}

		if strings.EqualFold(vi.ItemType, "Series") {
			counts, cErr := s.repo.GetSeriesProgressCounts(ctx, uid, []string{itemID})
			if cErr != nil {
				return nil, cErr
			}
			if p, ok := counts[itemID]; ok {
				pCopy := p
				progress = &pCopy
			}
		} else if strings.EqualFold(vi.ItemType, "Season") {
			counts, cErr := s.repo.GetSeasonProgressCounts(ctx, uid, []string{itemID})
			if cErr != nil {
				return nil, cErr
			}
			if p, ok := counts[itemID]; ok {
				pCopy := p
				progress = &pCopy
			}
		}
	}

	return BuildUserDataMap(itemID, state, runtimeTicks, editionTag, progress), nil
}

func (s *Service) overlayMaps(
	ctx context.Context,
	userID string,
	items []map[string]any,
	preferItemID bool,
	overrideOpts *OverlayOptions,
) error {
	if len(items) == 0 {
		return nil
	}

	// Always strip upstream personal state first to guarantee zero leakage regardless of
	// auth mode, user state presence, or subsequent lookup errors.
	StripUpstreamUserDataMaps(items)

	ids := make([]string, len(items))
	types := make([]string, len(items))
	seenAll := make(map[string]struct{}, len(items))
	allIDs := make([]string, 0, len(items))

	var seenSeries map[string]struct{}
	var seriesIDs []string
	var seenSeason map[string]struct{}
	var seasonIDs []string

	for i, item := range items {
		if item == nil {
			continue
		}
		id := overlayExtractItemID(item, preferItemID)
		if id == "" {
			continue
		}
		ids[i] = id
		if _, exists := seenAll[id]; !exists {
			seenAll[id] = struct{}{}
			allIDs = append(allIDs, id)
		}

		itemType := overlayExtractItemType(item)
		types[i] = itemType
		if strings.EqualFold(itemType, "Series") {
			if seenSeries == nil {
				seenSeries = make(map[string]struct{})
			}
			if _, exists := seenSeries[id]; !exists {
				seenSeries[id] = struct{}{}
				seriesIDs = append(seriesIDs, id)
			}
		} else if strings.EqualFold(itemType, "Season") {
			if seenSeason == nil {
				seenSeason = make(map[string]struct{})
			}
			if _, exists := seenSeason[id]; !exists {
				seenSeason[id] = struct{}{}
				seasonIDs = append(seasonIDs, id)
			}
		}
	}

	if len(allIDs) == 0 {
		return nil
	}

	var states map[string]UserMediaState
	var seriesProgress map[string]ContainerProgressSummary
	var seasonProgress map[string]ContainerProgressSummary

	uid := strings.TrimSpace(userID)
	if s != nil && s.repo != nil && uid != "" {
		var err error
		states, err = s.repo.GetStates(ctx, uid, allIDs)
		if err != nil {
			return err
		}
		if len(seriesIDs) > 0 {
			seriesProgress, err = s.repo.GetSeriesProgressCounts(ctx, uid, seriesIDs)
			if err != nil {
				return err
			}
		}
		if len(seasonIDs) > 0 {
			seasonProgress, err = s.repo.GetSeasonProgressCounts(ctx, uid, seasonIDs)
			if err != nil {
				return err
			}
		}
	}

	for i, item := range items {
		if item == nil {
			continue
		}
		id := ids[i]
		if id == "" {
			continue
		}

		var statePtr *UserMediaState
		if st, ok := states[id]; ok {
			stCopy := st
			statePtr = &stCopy
		}

		runtimeTicks := overlayExtractRuntimeTicks(item)
		editionTag := overlayExtractEditionTag(item)
		if overrideOpts != nil {
			if overrideOpts.TargetRuntimeTicks > 0 {
				runtimeTicks = overrideOpts.TargetRuntimeTicks
			}
			if ed := overlayNormalizeTargetEdition(overrideOpts.TargetEditionTag); ed != "" {
				editionTag = ed
			}
		}

		var progressPtr *ContainerProgressSummary
		if strings.EqualFold(types[i], "Series") {
			if p, ok := seriesProgress[id]; ok {
				pCopy := p
				progressPtr = &pCopy
			}
		} else if strings.EqualFold(types[i], "Season") {
			if p, ok := seasonProgress[id]; ok {
				pCopy := p
				progressPtr = &pCopy
			}
		}

		item["UserData"] = BuildUserDataMap(id, statePtr, runtimeTicks, editionTag, progressPtr)
	}

	return nil
}

func overlayExtractMaps(items []any) []map[string]any {
	if len(items) == 0 {
		return nil
	}
	maps := make([]map[string]any, 0, len(items))
	for _, elem := range items {
		if m, ok := elem.(map[string]any); ok && m != nil {
			maps = append(maps, m)
		}
	}
	return maps
}

func overlayExtractItemID(item map[string]any, preferItemID bool) string {
	if item == nil {
		return ""
	}
	if preferItemID {
		if id := strings.TrimSpace(overlayStringVal(item["ItemId"])); id != "" {
			return id
		}
		if id := strings.TrimSpace(overlayStringVal(item["Id"])); id != "" {
			return id
		}
		return ""
	}
	if id := strings.TrimSpace(overlayStringVal(item["Id"])); id != "" {
		return id
	}
	if id := strings.TrimSpace(overlayStringVal(item["ItemId"])); id != "" {
		return id
	}
	return ""
}

func overlayExtractItemType(item map[string]any) string {
	if item == nil {
		return ""
	}
	return strings.TrimSpace(overlayStringVal(item["Type"]))
}

func overlayExtractRuntimeTicks(item map[string]any) int64 {
	if item == nil {
		return 0
	}
	if rt := overlayInt64Val(item["RunTimeTicks"]); rt > 0 {
		return rt
	}
	if ms := overlaySingleMediaSource(item["MediaSources"]); ms != nil {
		if rt := overlayInt64Val(ms["RunTimeTicks"]); rt > 0 {
			return rt
		}
	}
	return 0
}

func overlayExtractEditionTag(item map[string]any) string {
	if item == nil {
		return ""
	}
	if ed := overlayNormalizeTargetEdition(overlayStringVal(item["EditionTag"])); ed != "" {
		return ed
	}
	if ed := matcher.ExtractEditionTag(overlayStringVal(item["Name"])); ed != "" {
		return ed
	}
	if ed := matcher.ExtractEditionTag(overlayStringVal(item["OriginalTitle"])); ed != "" {
		return ed
	}
	if ms := overlaySingleMediaSource(item["MediaSources"]); ms != nil {
		if ed := overlayNormalizeTargetEdition(overlayStringVal(ms["EditionTag"])); ed != "" {
			return ed
		}
		if ed := matcher.ExtractEditionTag(overlayStringVal(ms["Name"])); ed != "" {
			return ed
		}
		if ed := matcher.ExtractEditionTag(overlayStringVal(ms["Path"])); ed != "" {
			return ed
		}
	}
	return ""
}

func overlayNormalizeTargetEdition(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if extracted := matcher.ExtractEditionTag(trimmed); extracted != "" {
		return extracted
	}
	return trimmed
}

func overlaySingleMediaSource(raw any) map[string]any {
	switch list := raw.(type) {
	case []any:
		if len(list) == 1 {
			if m, ok := list[0].(map[string]any); ok {
				return m
			}
		}
	case []map[string]any:
		if len(list) == 1 {
			return list[0]
		}
	}
	return nil
}

func overlayStringVal(v any) string {
	switch s := v.(type) {
	case string:
		return s
	case json.Number:
		return s.String()
	default:
		return ""
	}
}

func overlayInt64Val(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case int32:
		return int64(n)
	case int16:
		return int64(n)
	case int8:
		return int64(n)
	case uint64:
		return int64(n)
	case uint:
		return int64(n)
	case uint32:
		return int64(n)
	case float64:
		return int64(n)
	case float32:
		return int64(n)
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i
		}
		if f, err := n.Float64(); err == nil {
			return int64(f)
		}
	}
	return 0
}
