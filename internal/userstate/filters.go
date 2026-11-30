package userstate

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"relay/internal/storage"
)

const (
	usfDefaultEffectiveLimit = 50
	usfMaxScanItems          = 300
	usfMaxUpstreamPages      = 3
	usfMinCatalogPageSize    = 50
)

type usfLocalCandidate struct {
	item        storage.VirtualItem
	state       UserMediaState
	favoritedAt time.Time
	isFavorite  bool
}

type usfCommonQuery struct {
	startIndex       int
	limit            int
	includeItemTypes []string
	excludeItemTypes []string
	mediaTypes       []string
	parentID         string
	seriesID         string
	seasonID         string
	searchTerm       string
	sortBy           string
	sortDescending   bool
	ids              []string
}

// ParseUserStateFilters extracts Emby personal-state filter directives from query parameters
// (both comma/pipe-delimited Filters tokens and standalone boolean IsFavorite / IsPlayed params).
func ParseUserStateFilters(q url.Values) UserStateFilterSpec {
	var spec UserStateFilterSpec
	if len(q) == 0 {
		return spec
	}

	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	// 1. Parse Filters tokens first.
	for _, k := range keys {
		if !strings.EqualFold(k, "Filters") {
			continue
		}
		for _, raw := range q[k] {
			for _, tok := range favSplitTokens(raw) {
				switch strings.ToLower(tok) {
				case "isfavorite":
					v := true
					spec.IsFavorite = &v
				case "isfavoriteorlikes":
					spec.IsFavoriteOrLikes = true
				case "isresumable":
					spec.IsResumable = true
				case "isplayed":
					v := true
					spec.IsPlayed = &v
				case "isunplayed":
					spec.IsUnplayed = true
				}
			}
		}
	}

	// 2. Parse standalone boolean parameters (case-insensitive).
	for _, k := range keys {
		switch {
		case strings.EqualFold(k, "IsFavorite"):
			for _, raw := range q[k] {
				if v, ok := usfParseBool(raw); ok {
					val := v
					spec.IsFavorite = &val
				}
			}
		case strings.EqualFold(k, "IsPlayed"):
			for _, raw := range q[k] {
				if v, ok := usfParseBool(raw); ok {
					val := v
					spec.IsPlayed = &val
				}
			}
		}
	}

	return spec
}

// StripUserStateFilterParams clones q and removes all Relay-owned personal-state filter
// parameters (IsFavorite, IsPlayed, and personal tokens within Filters) while preserving
// non-personal filter tokens such as IsNotFolder or HasTrailer.
func StripUserStateFilterParams(q url.Values) url.Values {
	out := make(url.Values, len(q))
	if len(q) == 0 {
		return out
	}

	for k, vals := range q {
		if strings.EqualFold(k, "IsFavorite") || strings.EqualFold(k, "IsPlayed") {
			continue
		}
		if strings.EqualFold(k, "Filters") {
			keptVals := make([]string, 0, len(vals))
			for _, raw := range vals {
				var keptTokens []string
				for _, tok := range favSplitTokens(raw) {
					if usfIsPersonalFilterToken(tok) {
						continue
					}
					keptTokens = append(keptTokens, tok)
				}
				if len(keptTokens) > 0 {
					keptVals = append(keptVals, strings.Join(keptTokens, ","))
				}
			}
			if len(keptVals) > 0 {
				out[k] = keptVals
			}
			continue
		}

		cp := make([]string, len(vals))
		copy(cp, vals)
		out[k] = cp
	}

	return out
}

// FilterByUserState evaluates Emby personal-state queries strictly against Relay's local
// SQLite user state. Pure-local positive filters (Favorites, Resumable, Played) are answered
// entirely from local tables; negative/unplayed filters use bounded catalog page fetching
// with local exclusion and authoritative local UserData overlay (never full-library scans).
func (s *Service) FilterByUserState(ctx context.Context, req StateFilterRequest) (map[string]any, error) {
	uid := strings.TrimSpace(req.UserID)
	if uid == "" {
		return nil, ErrInvalidUserID
	}
	if s == nil || s.repo == nil {
		return nil, errors.New("userstate service not initialized")
	}

	cq := usfParseCommonQuery(req.RawQuery)
	spec := req.Spec

	wantFavTrue := (spec.IsFavorite != nil && *spec.IsFavorite) || spec.IsFavoriteOrLikes
	wantFavFalse := spec.IsFavorite != nil && !*spec.IsFavorite
	wantPlayedTrue := spec.IsPlayed != nil && *spec.IsPlayed
	wantPlayedFalse := spec.IsUnplayed || (spec.IsPlayed != nil && !*spec.IsPlayed)

	// Contradictory personal-state constraints can never match any item.
	if (wantFavTrue && wantFavFalse) || (wantPlayedTrue && wantPlayedFalse) {
		return map[string]any{
			"Items":            []any{},
			"TotalRecordCount": 0,
			"StartIndex":       cq.startIndex,
		}, nil
	}

	// Branch 1: Pure-local personal filters.
	// Also serves hybrid combinations that include a positive local selector (such as
	// IsUnplayed + IsResumable, IsFavorite=true + IsUnplayed, or IsPlayed=true + IsFavorite=false)
	// directly from Relay's local tables without hitting upstream catalog.
	if (!spec.RequiresCatalogBacking() && spec.HasAny()) || wantFavTrue || spec.IsResumable || wantPlayedTrue {
		return s.usfFilterPureLocal(ctx, uid, req.ServerID, cq, spec)
	}

	// Branch 2: Hybrid catalog fetch + local exclusion (e.g. IsUnplayed, IsPlayed=false, IsFavorite=false).
	return s.usfFilterHybridCatalog(ctx, uid, cq, req)
}

func (s *Service) usfFilterPureLocal(
	ctx context.Context,
	userID string,
	serverID string,
	cq usfCommonQuery,
	spec UserStateFilterSpec,
) (map[string]any, error) {
	wantFavTrue := (spec.IsFavorite != nil && *spec.IsFavorite) || spec.IsFavoriteOrLikes
	wantPlayedTrue := spec.IsPlayed != nil && *spec.IsPlayed

	var candidates []usfLocalCandidate
	defaultSortByFav := false

	switch {
	case wantFavTrue:
		rows, err := s.repo.ListFavoriteRows(ctx, userID)
		if err != nil {
			return nil, err
		}
		defaultSortByFav = true
		candidates = make([]usfLocalCandidate, 0, len(rows))
		for _, r := range rows {
			vi := r.Item
			if vi.ID == "" {
				vi.ID = r.State.GatewayItemID
			}
			candidates = append(candidates, usfLocalCandidate{
				item:        vi,
				state:       r.State,
				favoritedAt: r.FavoritedAt,
				isFavorite:  true,
			})
		}
	case spec.IsResumable:
		rows, err := s.repo.ListResumeRows(ctx, userID, s.cfg.MinResumeTicks())
		if err != nil {
			return nil, err
		}
		candidates = make([]usfLocalCandidate, 0, len(rows))
		for _, r := range rows {
			vi := r.Item
			if vi.ID == "" {
				vi.ID = r.State.GatewayItemID
			}
			candidates = append(candidates, usfLocalCandidate{
				item:       vi,
				state:      r.State,
				isFavorite: r.State.IsFavorite,
			})
		}
	case wantPlayedTrue:
		rows, err := s.repo.ListPlayedRows(ctx, userID)
		if err != nil {
			return nil, err
		}
		candidates = make([]usfLocalCandidate, 0, len(rows))
		for _, r := range rows {
			vi := r.Item
			if vi.ID == "" {
				vi.ID = r.State.GatewayItemID
			}
			candidates = append(candidates, usfLocalCandidate{
				item:       vi,
				state:      r.State,
				isFavorite: r.State.IsFavorite,
			})
		}
	}

	if len(candidates) == 0 {
		return map[string]any{
			"Items":            []any{},
			"TotalRecordCount": 0,
			"StartIndex":       cq.startIndex,
		}, nil
	}

	// When starting from non-favorite rows and filtering on IsFavorite (e.g. IsFavorite=false),
	// consult the authoritative favorite ID set rather than assuming playback_history rows joined favorites.
	var favSet map[string]struct{}
	if !wantFavTrue && (spec.IsFavorite != nil || spec.IsFavoriteOrLikes) {
		var err error
		favSet, err = s.repo.ListFavoriteItemIDSet(ctx, userID)
		if err != nil {
			return nil, err
		}
	}

	var parentScope map[string]struct{}
	if cq.parentID != "" {
		var err error
		parentScope, err = s.repo.ListItemIDsInParentScope(ctx, cq.parentID)
		if err != nil {
			return nil, err
		}
	}

	includeTypes := favLowerSet(cq.includeItemTypes)
	excludeTypes := favLowerSet(cq.excludeItemTypes)
	mediaTypes := favLowerSet(cq.mediaTypes)
	idSet := favExactSet(cq.ids)
	searchLower := strings.ToLower(cq.searchTerm)

	filtered := make([]usfLocalCandidate, 0, len(candidates))
	for _, c := range candidates {
		isFav := c.isFavorite
		if favSet != nil {
			_, isFav = favSet[c.item.ID]
		}
		isPlayed := c.state.Played

		if spec.IsFavorite != nil && *spec.IsFavorite != isFav {
			continue
		}
		if spec.IsFavoriteOrLikes && !isFav {
			continue
		}
		if spec.IsPlayed != nil && *spec.IsPlayed != isPlayed {
			continue
		}
		if spec.IsUnplayed && isPlayed {
			continue
		}
		if spec.IsResumable {
			rt := c.state.RuntimeTicks
			if rt <= 0 {
				rt = c.item.RuntimeTicks
			}
			if !s.IsResumable(c.state.PositionTicks, rt, isPlayed) {
				continue
			}
		}

		if !favMatchesItemCriteria(
			c.item,
			includeTypes,
			excludeTypes,
			mediaTypes,
			cq.parentID,
			parentScope,
			cq.seriesID,
			cq.seasonID,
			searchLower,
			idSet,
		) {
			continue
		}

		filtered = append(filtered, c)
	}

	usfSortLocalCandidates(filtered, cq.sortBy, cq.sortDescending, defaultSortByFav)

	total := len(filtered)
	pageCandidates := usfSliceCandidates(filtered, cq.startIndex, cq.limit)
	if len(pageCandidates) == 0 {
		return map[string]any{
			"Items":            []any{},
			"TotalRecordCount": total,
			"StartIndex":       cq.startIndex,
		}, nil
	}

	pageVirtualItems := make([]storage.VirtualItem, len(pageCandidates))
	for i, c := range pageCandidates {
		pageVirtualItems[i] = c.item
	}

	pageItems, err := s.favBuildEnrichedDTOs(ctx, pageVirtualItems, serverID)
	if err != nil {
		return nil, err
	}
	if err := s.OverlayUserData(ctx, userID, pageItems); err != nil {
		return nil, err
	}

	return map[string]any{
		"Items":            pageItems,
		"TotalRecordCount": total,
		"StartIndex":       cq.startIndex,
	}, nil
}

func (s *Service) usfFilterHybridCatalog(
	ctx context.Context,
	userID string,
	cq usfCommonQuery,
	req StateFilterRequest,
) (map[string]any, error) {
	if req.FetchCatalog == nil {
		return map[string]any{
			"Items":            []any{},
			"TotalRecordCount": 0,
			"StartIndex":       cq.startIndex,
		}, nil
	}

	playedSet, err := s.repo.ListPlayedItemIDSet(ctx, userID)
	if err != nil {
		return nil, err
	}
	favSet, err := s.repo.ListFavoriteItemIDSet(ctx, userID)
	if err != nil {
		return nil, err
	}

	effectiveLimit := cq.limit
	if effectiveLimit <= 0 {
		effectiveLimit = usfDefaultEffectiveLimit
	}
	targetNeeded := cq.startIndex + effectiveLimit
	if targetNeeded > usfMaxScanItems {
		targetNeeded = usfMaxScanItems
	}

	cleanedBase := StripUserStateFilterParams(req.RawQuery)
	seenIDs := make(map[string]struct{})
	matched := make([]any, 0, targetNeeded)

	fetchedCount := 0
	upstreamOffset := 0
	excludedSeen := 0
	maxTotalUpstream := 0
	exhausted := false

	for page := 0; page < usfMaxUpstreamPages && len(matched) < targetNeeded && fetchedCount < usfMaxScanItems; page++ {
		remainingBudget := usfMaxScanItems - fetchedCount
		if remainingBudget <= 0 {
			break
		}
		stillNeeded := targetNeeded - len(matched)
		pageSize := stillNeeded * 2
		if pageSize < usfMinCatalogPageSize {
			pageSize = usfMinCatalogPageSize
		}
		if pageSize > remainingBudget {
			pageSize = remainingBudget
		}

		pageQ := usfCloneValues(cleanedBase)
		usfDeleteQueryKeyCI(pageQ, "StartIndex")
		usfDeleteQueryKeyCI(pageQ, "Limit")
		pageQ.Set("StartIndex", strconv.Itoa(upstreamOffset))
		pageQ.Set("Limit", strconv.Itoa(pageSize))

		rawItems, totalUpstream, err := req.FetchCatalog(ctx, pageQ)
		if err != nil {
			return nil, err
		}
		if totalUpstream > maxTotalUpstream {
			maxTotalUpstream = totalUpstream
		}

		fetchedCount += len(rawItems)
		upstreamOffset += len(rawItems)

		if len(rawItems) == 0 {
			exhausted = true
			break
		}

		StripUpstreamUserDataSlice(rawItems)

		newUnique := 0
		for _, elem := range rawItems {
			id := usfExtractItemID(elem)
			if id != "" {
				if _, dup := seenIDs[id]; dup {
					continue
				}
				seenIDs[id] = struct{}{}
			}
			newUnique++

			if !usfMatchesCatalogSpec(id, req.Spec, playedSet, favSet) {
				excludedSeen++
				continue
			}
			matched = append(matched, elem)
		}

		if len(rawItems) < pageSize || newUnique == 0 {
			exhausted = true
			break
		}
		if maxTotalUpstream > 0 && upstreamOffset >= maxTotalUpstream {
			exhausted = true
			break
		}
	}

	total := len(matched)
	if !exhausted {
		est := maxTotalUpstream - excludedSeen
		if est < total {
			est = total
		}
		total = est
	}

	pageItems := usfSliceAny(matched, cq.startIndex, cq.limit)
	if err := s.OverlayUserData(ctx, userID, pageItems); err != nil {
		return nil, err
	}

	return map[string]any{
		"Items":            pageItems,
		"TotalRecordCount": total,
		"StartIndex":       cq.startIndex,
	}, nil
}

func usfMatchesCatalogSpec(
	gatewayItemID string,
	spec UserStateFilterSpec,
	playedSet map[string]struct{},
	favSet map[string]struct{},
) bool {
	_, isPlayed := playedSet[gatewayItemID]
	_, isFav := favSet[gatewayItemID]

	if spec.IsUnplayed && isPlayed {
		return false
	}
	if spec.IsPlayed != nil && *spec.IsPlayed != isPlayed {
		return false
	}
	if spec.IsFavorite != nil && *spec.IsFavorite != isFav {
		return false
	}
	if spec.IsFavoriteOrLikes && !isFav {
		return false
	}
	return true
}

func usfSortLocalCandidates(items []usfLocalCandidate, sortBy string, desc bool, defaultSortByFav bool) {
	if len(items) <= 1 {
		return
	}

	primary := favPrimarySortField(sortBy)
	if primary == "random" {
		rand.Shuffle(len(items), func(i, j int) {
			items[i], items[j] = items[j], items[i]
		})
		return
	}

	sort.SliceStable(items, func(i, j int) bool {
		a := items[i]
		b := items[j]

		if primary == "" {
			if defaultSortByFav {
				if cmp := favCompareTime(a.favoritedAt, b.favoritedAt); cmp != 0 {
					return cmp > 0 // default FavoritedAt DESC
				}
			} else {
				if cmp := favCompareTime(usfActivityTime(a.state), usfActivityTime(b.state)); cmp != 0 {
					return cmp > 0 // default recent playback activity DESC
				}
			}
			return favCompareItemTieBreak(a.item, b.item) < 0
		}

		cmp, recognized := favCompareSortField(a.item, a.state, a.favoritedAt, b.item, b.state, b.favoritedAt, primary)
		if !recognized {
			if defaultSortByFav {
				if fcmp := favCompareTime(a.favoritedAt, b.favoritedAt); fcmp != 0 {
					return fcmp > 0
				}
			} else {
				if acmp := favCompareTime(usfActivityTime(a.state), usfActivityTime(b.state)); acmp != 0 {
					return acmp > 0
				}
			}
			return favCompareItemTieBreak(a.item, b.item) < 0
		}
		if cmp != 0 {
			if desc {
				return cmp > 0
			}
			return cmp < 0
		}
		return favCompareItemTieBreak(a.item, b.item) < 0
	})
}

func usfActivityTime(st UserMediaState) time.Time {
	if st.LastPlayedAt != nil && !st.LastPlayedAt.IsZero() {
		return *st.LastPlayedAt
	}
	if st.LastEventAt != nil && !st.LastEventAt.IsZero() {
		return *st.LastEventAt
	}
	return st.UpdatedAt
}

func usfParseCommonQuery(q url.Values) usfCommonQuery {
	var out usfCommonQuery
	if len(q) == 0 {
		return out
	}

	if raw := favQueryGetCI(q, "StartIndex"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			out.startIndex = n
		}
	}
	if raw := favQueryGetCI(q, "Limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			out.limit = n
		}
	}

	out.includeItemTypes = favQueryTokensCI(q, "IncludeItemTypes")
	out.excludeItemTypes = favQueryTokensCI(q, "ExcludeItemTypes")
	out.mediaTypes = favQueryTokensCI(q, "MediaTypes")
	out.parentID = strings.TrimSpace(favQueryGetCI(q, "ParentId"))
	out.seriesID = strings.TrimSpace(favQueryGetCI(q, "SeriesId"))
	out.seasonID = strings.TrimSpace(favQueryGetCI(q, "SeasonId"))
	out.searchTerm = strings.TrimSpace(favQueryGetCI(q, "SearchTerm"))
	out.sortBy = strings.TrimSpace(favQueryGetCI(q, "SortBy"))
	out.ids = favQueryTokensCI(q, "Ids")

	sortOrder := strings.TrimSpace(favQueryGetCI(q, "SortOrder"))
	if strings.EqualFold(sortOrder, "Descending") || strings.EqualFold(sortOrder, "Desc") {
		out.sortDescending = true
	}

	return out
}

func usfParseBool(raw string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "1", "yes":
		return true, true
	case "false", "0", "no":
		return false, true
	default:
		return false, false
	}
}

func usfIsPersonalFilterToken(tok string) bool {
	switch strings.ToLower(strings.TrimSpace(tok)) {
	case "isfavorite", "isfavoriteorlikes", "isresumable", "isplayed", "isunplayed":
		return true
	default:
		return false
	}
}

func usfExtractItemID(elem any) string {
	m, ok := elem.(map[string]any)
	if !ok || m == nil {
		return ""
	}
	if id := strings.TrimSpace(favMapString(m["Id"])); id != "" {
		return id
	}
	return strings.TrimSpace(favMapString(m["ItemId"]))
}

func usfCloneValues(q url.Values) url.Values {
	out := make(url.Values, len(q))
	for k, vals := range q {
		cp := make([]string, len(vals))
		copy(cp, vals)
		out[k] = cp
	}
	return out
}

func usfDeleteQueryKeyCI(q url.Values, name string) {
	for k := range q {
		if strings.EqualFold(k, name) {
			delete(q, k)
		}
	}
}

func usfSliceCandidates(items []usfLocalCandidate, startIndex, limit int) []usfLocalCandidate {
	if startIndex < 0 {
		startIndex = 0
	}
	if startIndex >= len(items) {
		return nil
	}
	end := len(items)
	if limit > 0 && startIndex+limit < end {
		end = startIndex + limit
	}
	return items[startIndex:end]
}

func usfSliceAny(items []any, startIndex, limit int) []any {
	if startIndex < 0 {
		startIndex = 0
	}
	if startIndex >= len(items) {
		return []any{}
	}
	end := len(items)
	if limit > 0 && startIndex+limit < end {
		end = startIndex + limit
	}
	out := make([]any, end-startIndex)
	copy(out, items[startIndex:end])
	return out
}
