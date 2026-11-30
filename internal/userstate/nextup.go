package userstate

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"relay/internal/metadata"
	"relay/internal/storage"
)

const (
	nextUpMaxCandidateSeries = 40
	nextUpSeriesCacheTTL     = 60 * time.Second
	nextUpFutureGraceWindow  = 24 * time.Hour
)

// ParseNextUpQuery parses Emby GET /Shows/NextUp query parameters case-insensitively.
// ImageTypeLimit defaults to -1 when omitted so an explicit ImageTypeLimit=0 can be
// distinguished from an omitted parameter. EnableResumable remains nil when omitted.
func ParseNextUpQuery(q url.Values, serverID string) NextUpQuery {
	out := NextUpQuery{
		ImageTypeLimit: -1,
		ServerID:       strings.TrimSpace(serverID),
	}
	if len(q) == 0 {
		return out
	}

	if v, ok := resumeQueryInt(q, "StartIndex"); ok && v > 0 {
		out.StartIndex = v
	}
	if v, ok := resumeQueryInt(q, "Limit"); ok && v > 0 {
		out.Limit = v
	}
	if v, ok := resumeQueryGet(q, "SeriesId"); ok {
		out.SeriesID = strings.TrimSpace(v)
	}
	if v, ok := resumeQueryGet(q, "ParentId"); ok {
		out.ParentID = strings.TrimSpace(v)
	}
	out.Fields = resumeQueryCSV(q, "Fields")
	if v, ok := resumeQueryInt(q, "ImageTypeLimit"); ok && v >= 0 {
		out.ImageTypeLimit = v
	}
	if v, ok := resumeQueryBool(q, "EnableResumable"); ok {
		val := v
		out.EnableResumable = &val
	}
	if v, ok := resumeQueryBool(q, "EnableRewatching"); ok {
		out.EnableRewatching = v
	}
	if v, ok := resumeQueryBool(q, "DisableFirstEpisode"); ok {
		out.DisableFirstEpisode = v
	}
	return out
}

type nextUpSeriesGroup struct {
	seriesVID     string
	maxLastPlayed time.Time
	rows          []WatchedEpisodeRow
}

type nextUpEpisodeCandidate struct {
	id                  string
	season              int
	episode             int
	runtimeTicks        int64
	locationType        string
	premiereDate        string
	airsBeforeSeason    int
	airsBeforeEpisode   int
	hasAirsBeforeSeason bool
	dto                 map[string]any
	origIdx             int
}

// ListNextUp computes Relay's authoritative local NextUp list per user using local episode
// watch history and on-demand per-series episode metadata (with a 60s structural cache and
// local virtual_items fallback when upstreams are unavailable).
func (s *Service) ListNextUp(ctx context.Context, userID string, q NextUpQuery) (map[string]any, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, ErrInvalidUserID
	}
	if s == nil || s.repo == nil {
		return nil, errors.New("userstate service not initialized")
	}

	seriesIDFilter := strings.TrimSpace(q.SeriesID)
	parentIDFilter := strings.TrimSpace(q.ParentID)
	startIndex := q.StartIndex
	if startIndex < 0 {
		startIndex = 0
	}

	watchedRows, err := s.repo.ListWatchedEpisodes(ctx, userID, seriesIDFilter)
	if err != nil {
		return nil, err
	}

	if len(watchedRows) == 0 {
		return map[string]any{
			"Items":            []any{},
			"TotalRecordCount": 0,
			"StartIndex":       startIndex,
		}, nil
	}

	var parentScope map[string]struct{}
	if parentIDFilter != "" {
		parentScope, err = s.repo.ListItemIDsInParentScope(ctx, parentIDFilter)
		if err != nil {
			return nil, err
		}
	}

	groupBySeries := make(map[string]*nextUpSeriesGroup)
	for _, row := range watchedRows {
		if !nextUpIsWatchedState(row.State) {
			continue
		}
		seriesVID := strings.TrimSpace(row.Item.SeriesVirtualID)
		if seriesVID == "" {
			continue
		}
		if seriesIDFilter != "" && seriesVID != seriesIDFilter {
			continue
		}
		ts := nextUpStateTimestamp(row.State)
		g, ok := groupBySeries[seriesVID]
		if !ok {
			g = &nextUpSeriesGroup{
				seriesVID:     seriesVID,
				maxLastPlayed: ts,
			}
			groupBySeries[seriesVID] = g
		} else if ts.After(g.maxLastPlayed) {
			g.maxLastPlayed = ts
		}
		g.rows = append(g.rows, row)
	}

	groups := make([]nextUpSeriesGroup, 0, len(groupBySeries))
	for _, g := range groupBySeries {
		if !nextUpMatchesParentScope(*g, parentIDFilter, parentScope) {
			continue
		}
		groups = append(groups, *g)
	}

	sort.Slice(groups, func(i, j int) bool {
		if !groups[i].maxLastPlayed.Equal(groups[j].maxLastPlayed) {
			return groups[i].maxLastPlayed.After(groups[j].maxLastPlayed)
		}
		return groups[i].seriesVID < groups[j].seriesVID
	})
	if len(groups) > nextUpMaxCandidateSeries {
		groups = groups[:nextUpMaxCandidateSeries]
	}

	enableResumable := seriesIDFilter != ""
	if q.EnableResumable != nil {
		enableResumable = *q.EnableResumable
	}

	now := time.Now().UTC()
	chosenDTOs := make([]map[string]any, 0, len(groups))
	for _, group := range groups {
		dto, err := s.nextUpResolveSeries(ctx, userID, q, group, enableResumable, now)
		if err != nil {
			return nil, err
		}
		if dto != nil {
			chosenDTOs = append(chosenDTOs, dto)
		}
	}

	total := len(chosenDTOs)
	var pageDTOs []map[string]any
	if startIndex < total {
		end := total
		if q.Limit > 0 && startIndex+q.Limit < end {
			end = startIndex + q.Limit
		}
		pageDTOs = chosenDTOs[startIndex:end]
	}

	missingSeriesSet := make(map[string]struct{})
	missingSeriesIDs := make([]string, 0)
	for _, dto := range pageDTOs {
		sid := nextUpStringVal(dto["SeriesId"])
		if sid != "" && nextUpStringVal(dto["SeriesName"]) == "" {
			if _, exists := missingSeriesSet[sid]; !exists {
				missingSeriesSet[sid] = struct{}{}
				missingSeriesIDs = append(missingSeriesIDs, sid)
			}
		}
	}
	if len(missingSeriesIDs) > 0 {
		seriesMap, err := s.repo.GetVirtualItemsByIDs(ctx, missingSeriesIDs)
		if err != nil {
			return nil, err
		}
		for _, dto := range pageDTOs {
			sid := nextUpStringVal(dto["SeriesId"])
			if sid == "" {
				continue
			}
			seriesVI, ok := seriesMap[sid]
			if !ok {
				continue
			}
			if nextUpStringVal(dto["SeriesName"]) == "" && seriesVI.Title != "" {
				dto["SeriesName"] = seriesVI.Title
			}
			if q.ImageTypeLimit != 0 && nextUpStringVal(dto["SeriesPrimaryImageTag"]) == "" {
				if tag := resumeExtractPrimaryImageTag(seriesVI.ImageTagsJSON); tag != "" {
					dto["SeriesPrimaryImageTag"] = tag
				}
			}
		}
	}

	pageItems := make([]any, 0, len(pageDTOs))
	for _, dto := range pageDTOs {
		resumeApplyImageTypeLimit(dto, q.ImageTypeLimit)
		pageItems = append(pageItems, dto)
	}

	if len(pageItems) > 0 {
		if err := s.OverlayUserData(ctx, userID, pageItems); err != nil {
			return nil, err
		}
	}

	return map[string]any{
		"Items":            pageItems,
		"TotalRecordCount": total,
		"StartIndex":       startIndex,
	}, nil
}

func (s *Service) nextUpResolveSeries(
	ctx context.Context,
	userID string,
	q NextUpQuery,
	group nextUpSeriesGroup,
	enableResumable bool,
	now time.Time,
) (map[string]any, error) {
	if len(group.rows) == 0 {
		return nil, nil
	}

	anchor := nextUpSelectAnchor(group.rows)

	watchedByID := make(map[string]WatchedEpisodeRow, len(group.rows))
	for _, row := range group.rows {
		if existing, ok := watchedByID[row.Item.ID]; !ok || nextUpStateTimestamp(row.State).After(nextUpStateTimestamp(existing.State)) {
			watchedByID[row.Item.ID] = row
		}
	}

	rawDTOs, localByID, err := s.nextUpLoadSeriesEpisodes(ctx, userID, group.seriesVID, q, group.rows)
	if err != nil {
		return nil, err
	}

	idSet := make(map[string]struct{}, len(rawDTOs)+len(group.rows))
	epIDs := make([]string, 0, len(rawDTOs)+len(group.rows))
	addID := func(id string) {
		if id == "" {
			return
		}
		if _, ok := idSet[id]; ok {
			return
		}
		idSet[id] = struct{}{}
		epIDs = append(epIDs, id)
	}
	for _, dto := range rawDTOs {
		addID(nextUpStringVal(dto["Id"]))
	}
	for _, row := range group.rows {
		addID(row.Item.ID)
	}

	states, err := s.repo.GetStates(ctx, userID, epIDs)
	if err != nil {
		return nil, err
	}
	if states == nil {
		states = make(map[string]UserMediaState, len(group.rows))
	}
	for _, row := range group.rows {
		if _, ok := states[row.Item.ID]; !ok {
			states[row.Item.ID] = row.State
		}
	}

	rawCandidates := make([]nextUpEpisodeCandidate, 0, len(rawDTOs))
	for idx, dto := range rawDTOs {
		if dto == nil {
			continue
		}
		id := nextUpStringVal(dto["Id"])
		if id == "" {
			continue
		}
		if itemType := nextUpStringVal(dto["Type"]); itemType != "" && !strings.EqualFold(itemType, "Episode") {
			continue
		}

		vi, hasLocal := localByID[id]
		season, hasSeason := nextUpOptionalIntVal(dto["ParentIndexNumber"])
		if !hasSeason && hasLocal {
			season = vi.SeasonNumber
		}
		episode, hasEpisode := nextUpOptionalIntVal(dto["IndexNumber"])
		if (!hasEpisode || episode == 0) && hasLocal && vi.EpisodeNumber > 0 {
			episode = vi.EpisodeNumber
		}
		if season < 0 || episode < 0 {
			continue
		}

		runtimeTicks := nextUpInt64Val(dto["RunTimeTicks"])
		if runtimeTicks <= 0 && hasLocal && vi.RuntimeTicks > 0 {
			runtimeTicks = vi.RuntimeTicks
		}

		airsBeforeSeason, hasAirsBefore := nextUpOptionalIntVal(dto["AirsBeforeSeasonNumber"])
		airsBeforeEpisode, _ := nextUpOptionalIntVal(dto["AirsBeforeEpisodeNumber"])
		if !hasAirsBefore && hasLocal && vi.MetadataJSON != "" && vi.MetadataJSON != "{}" {
			if abs, abe, ok := nextUpExtractAirsBefore(vi.MetadataJSON); ok {
				airsBeforeSeason = abs
				airsBeforeEpisode = abe
				hasAirsBefore = true
			}
		}

		cand := nextUpEpisodeCandidate{
			id:                  id,
			season:              season,
			episode:             episode,
			runtimeTicks:        runtimeTicks,
			locationType:        nextUpStringVal(dto["LocationType"]),
			premiereDate:        nextUpStringVal(dto["PremiereDate"]),
			airsBeforeSeason:    airsBeforeSeason,
			airsBeforeEpisode:   airsBeforeEpisode,
			hasAirsBeforeSeason: hasAirsBefore && airsBeforeSeason > 0,
			dto:                 dto,
			origIdx:             idx,
		}

		st, hasSt := states[id]
		if nextUpIsUnreleased(cand, st, hasSt, now) {
			continue
		}
		rawCandidates = append(rawCandidates, cand)
	}

	deduped := nextUpDeduplicateCandidates(rawCandidates, anchor.Item.ID, watchedByID, states)

	regularEpisodes := make([]nextUpEpisodeCandidate, 0, len(deduped))
	specialEpisodes := make([]nextUpEpisodeCandidate, 0)
	candByID := make(map[string]nextUpEpisodeCandidate, len(deduped))
	for _, c := range deduped {
		candByID[c.id] = c
		if c.season > 0 {
			regularEpisodes = append(regularEpisodes, c)
		} else {
			specialEpisodes = append(specialEpisodes, c)
		}
	}

	sort.Slice(regularEpisodes, func(i, j int) bool {
		if regularEpisodes[i].season != regularEpisodes[j].season {
			return regularEpisodes[i].season < regularEpisodes[j].season
		}
		if regularEpisodes[i].episode != regularEpisodes[j].episode {
			return regularEpisodes[i].episode < regularEpisodes[j].episode
		}
		return regularEpisodes[i].id < regularEpisodes[j].id
	})
	sort.Slice(specialEpisodes, func(i, j int) bool {
		if specialEpisodes[i].episode != specialEpisodes[j].episode {
			return specialEpisodes[i].episode < specialEpisodes[j].episode
		}
		return specialEpisodes[i].id < specialEpisodes[j].id
	})

	anchorCand, hasAnchorCand := candByID[anchor.Item.ID]
	if !hasAnchorCand {
		anchorDTO := metadata.BuildBaseItemDTO(anchor.Item, q.ServerID, "")
		abs, hasAbs := nextUpOptionalIntVal(anchorDTO["AirsBeforeSeasonNumber"])
		abe, _ := nextUpOptionalIntVal(anchorDTO["AirsBeforeEpisodeNumber"])
		anchorCand = nextUpEpisodeCandidate{
			id:                  anchor.Item.ID,
			season:              anchor.Item.SeasonNumber,
			episode:             anchor.Item.EpisodeNumber,
			runtimeTicks:        anchor.Item.RuntimeTicks,
			airsBeforeSeason:    abs,
			airsBeforeEpisode:   abe,
			hasAirsBeforeSeason: hasAbs && abs > 0,
			dto:                 anchorDTO,
		}
	}

	anchorState := anchor.State
	if st, ok := states[anchor.Item.ID]; ok {
		anchorState = st
	}
	anchorEffRT := anchorCand.runtimeTicks
	if anchorEffRT <= 0 {
		anchorEffRT = resumeEffectiveRuntime(anchor.Item.RuntimeTicks, anchorState.RuntimeTicks)
	}
	anchorCompleted := anchorState.Played || s.IsCompleted(anchorState.PositionTicks, anchorEffRT)

	finalizeDTO := func(c nextUpEpisodeCandidate) map[string]any {
		cloned := nextUpCloneMap(c.dto)
		if q.ServerID != "" && nextUpStringVal(cloned["ServerId"]) == "" {
			cloned["ServerId"] = q.ServerID
		}
		if group.seriesVID != "" && nextUpStringVal(cloned["SeriesId"]) == "" {
			cloned["SeriesId"] = group.seriesVID
		}
		if c.runtimeTicks > 0 && nextUpInt64Val(cloned["RunTimeTicks"]) <= 0 {
			cloned["RunTimeTicks"] = c.runtimeTicks
		}
		return cloned
	}

	// Case 1: Anchor episode is unfinished.
	if !anchorCompleted {
		if s.IsResumable(anchorState.PositionTicks, anchorEffRT, anchorState.Played) {
			if enableResumable {
				if anchorCand.runtimeTicks <= 0 && anchorEffRT > 0 {
					anchorCand.runtimeTicks = anchorEffRT
				}
				return finalizeDTO(anchorCand), nil
			}
			// Already shown in Resume; never skip ahead to a later episode.
			return nil, nil
		}
		// Started briefly (< MinResumeTicks), not in Resume: return anchor itself.
		if anchorCand.runtimeTicks <= 0 && anchorEffRT > 0 {
			anchorCand.runtimeTicks = anchorEffRT
		}
		return finalizeDTO(anchorCand), nil
	}

	// Case 2: Anchor episode is played.
	hasWatchedRegular := false
	var highestRegular *WatchedEpisodeRow
	for i := range group.rows {
		row := group.rows[i]
		rowSeason := row.Item.SeasonNumber
		rowEpisode := row.Item.EpisodeNumber
		if c, ok := candByID[row.Item.ID]; ok {
			rowSeason = c.season
			rowEpisode = c.episode
		}
		if rowSeason <= 0 {
			continue
		}
		hasWatchedRegular = true
		if highestRegular == nil {
			rCopy := row
			rCopy.Item.SeasonNumber = rowSeason
			rCopy.Item.EpisodeNumber = rowEpisode
			highestRegular = &rCopy
			continue
		}
		if rowSeason > highestRegular.Item.SeasonNumber ||
			(rowSeason == highestRegular.Item.SeasonNumber && rowEpisode > highestRegular.Item.EpisodeNumber) ||
			(rowSeason == highestRegular.Item.SeasonNumber && rowEpisode == highestRegular.Item.EpisodeNumber &&
				nextUpStateTimestamp(row.State).After(nextUpStateTimestamp(highestRegular.State))) {
			rCopy := row
			rCopy.Item.SeasonNumber = rowSeason
			rCopy.Item.EpisodeNumber = rowEpisode
			highestRegular = &rCopy
		}
	}

	var chosen *nextUpEpisodeCandidate
	var omitSeries bool

	if anchorCand.season > 0 {
		chosen, omitSeries = s.nextUpPickFirstEligible(
			regularEpisodes,
			states,
			enableResumable,
			q.EnableRewatching,
			func(c nextUpEpisodeCandidate) bool {
				return c.season > anchorCand.season ||
					(c.season == anchorCand.season && c.episode > anchorCand.episode)
			},
		)
	} else {
		// Anchor is a Special (Season 0).
		// 1. Check the next unplayed Special after anchor.
		chosen, omitSeries = s.nextUpPickFirstEligible(
			specialEpisodes,
			states,
			enableResumable,
			q.EnableRewatching,
			func(c nextUpEpisodeCandidate) bool {
				return c.episode > anchorCand.episode
			},
		)
		// 2. If no subsequent Special, honor AirsBeforeSeasonNumber/AirsBeforeEpisodeNumber if present.
		if chosen == nil && !omitSeries && anchorCand.hasAirsBeforeSeason {
			targetSeason := anchorCand.airsBeforeSeason
			targetEp := anchorCand.airsBeforeEpisode
			if targetEp < 0 {
				targetEp = 0
			}
			chosen, omitSeries = s.nextUpPickFirstEligible(
				regularEpisodes,
				states,
				enableResumable,
				q.EnableRewatching,
				func(c nextUpEpisodeCandidate) bool {
					return c.season > targetSeason ||
						(c.season == targetSeason && c.episode >= targetEp)
				},
			)
		}
		// 3. Otherwise fall back to next unplayed regular episode after highest watched regular episode (if any).
		if chosen == nil && !omitSeries {
			if highestRegular != nil {
				hiState := highestRegular.State
				if st, ok := states[highestRegular.Item.ID]; ok {
					hiState = st
				}
				hiRT := resumeEffectiveRuntime(highestRegular.Item.RuntimeTicks, hiState.RuntimeTicks)
				if c, ok := candByID[highestRegular.Item.ID]; ok && c.runtimeTicks > 0 {
					hiRT = c.runtimeTicks
				}
				hiCompleted := hiState.Played || s.IsCompleted(hiState.PositionTicks, hiRT)
				hiSeason := highestRegular.Item.SeasonNumber
				hiEp := highestRegular.Item.EpisodeNumber
				chosen, omitSeries = s.nextUpPickFirstEligible(
					regularEpisodes,
					states,
					enableResumable,
					q.EnableRewatching,
					func(c nextUpEpisodeCandidate) bool {
						if !hiCompleted {
							return c.season > hiSeason || (c.season == hiSeason && c.episode >= hiEp)
						}
						return c.season > hiSeason || (c.season == hiSeason && c.episode > hiEp)
					},
				)
			} else {
				chosen, omitSeries = s.nextUpPickFirstEligible(
					regularEpisodes,
					states,
					enableResumable,
					q.EnableRewatching,
					nil,
				)
			}
		}
	}

	if omitSeries || chosen == nil {
		return nil, nil
	}
	if q.DisableFirstEpisode && chosen.season == 1 && chosen.episode == 1 && !hasWatchedRegular {
		return nil, nil
	}
	return finalizeDTO(*chosen), nil
}

func (s *Service) nextUpLoadSeriesEpisodes(
	ctx context.Context,
	userID, seriesVID string,
	q NextUpQuery,
	watchedRows []WatchedEpisodeRow,
) ([]map[string]any, map[string]storage.VirtualItem, error) {
	var fetchedEps []map[string]any
	if cached, hit := s.getCachedSeriesEpisodes(seriesVID); hit && len(cached) > 0 {
		fetchedEps = cached
	} else if q.FetchSeriesEpisodes != nil {
		fetched, fetchErr := q.FetchSeriesEpisodes(ctx, userID, seriesVID)
		if fetchErr == nil && len(fetched) > 0 {
			cacheCopy := nextUpCloneEpisodeSlice(fetched)
			StripUpstreamUserDataMaps(cacheCopy)
			s.setCachedSeriesEpisodes(seriesVID, cacheCopy, nextUpSeriesCacheTTL)
			fetchedEps = cacheCopy
		} else if fetchErr != nil {
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			if s.logger != nil {
				s.logger.Debug("nextup series episode fetch failed; falling back to local virtual_items",
					"series_id", seriesVID, "error", fetchErr)
			}
		}
	}

	localEps, err := s.repo.ListLocalEpisodesBySeries(ctx, seriesVID)
	if err != nil {
		return nil, nil, err
	}

	localByID := make(map[string]storage.VirtualItem, len(localEps)+len(watchedRows))
	for _, vi := range localEps {
		localByID[vi.ID] = vi
	}
	watchedIDSet := make(map[string]struct{}, len(watchedRows))
	for _, row := range watchedRows {
		watchedIDSet[row.Item.ID] = struct{}{}
		if _, exists := localByID[row.Item.ID]; !exists {
			localByID[row.Item.ID] = row.Item
		}
	}

	combined := make([]map[string]any, 0, len(fetchedEps)+len(localEps))
	seenIDs := make(map[string]struct{}, len(fetchedEps)+len(localEps))
	coveredSE := make(map[[2]int]struct{}, len(fetchedEps))

	for _, dto := range fetchedEps {
		if dto == nil {
			continue
		}
		id := nextUpStringVal(dto["Id"])
		if id == "" {
			continue
		}
		if _, dup := seenIDs[id]; dup {
			continue
		}
		seenIDs[id] = struct{}{}
		combined = append(combined, dto)

		season, hasSeason := nextUpOptionalIntVal(dto["ParentIndexNumber"])
		ep, hasEp := nextUpOptionalIntVal(dto["IndexNumber"])
		if (!hasSeason || !hasEp) && id != "" {
			if vi, ok := localByID[id]; ok {
				if !hasSeason {
					season = vi.SeasonNumber
					hasSeason = true
				}
				if !hasEp && vi.EpisodeNumber > 0 {
					ep = vi.EpisodeNumber
					hasEp = true
				}
			}
		}
		if hasSeason && hasEp && ep > 0 {
			coveredSE[[2]int{season, ep}] = struct{}{}
		}
	}

	for _, vi := range localEps {
		if vi.ID == "" {
			continue
		}
		if _, dup := seenIDs[vi.ID]; dup {
			continue
		}
		_, isWatched := watchedIDSet[vi.ID]
		_, seCovered := coveredSE[[2]int{vi.SeasonNumber, vi.EpisodeNumber}]
		if len(fetchedEps) == 0 || isWatched || vi.EpisodeNumber <= 0 || !seCovered {
			seenIDs[vi.ID] = struct{}{}
			combined = append(combined, metadata.BuildBaseItemDTO(vi, q.ServerID, ""))
			if vi.EpisodeNumber > 0 {
				coveredSE[[2]int{vi.SeasonNumber, vi.EpisodeNumber}] = struct{}{}
			}
		}
	}

	for _, row := range watchedRows {
		if row.Item.ID == "" {
			continue
		}
		if _, dup := seenIDs[row.Item.ID]; dup {
			continue
		}
		seenIDs[row.Item.ID] = struct{}{}
		combined = append(combined, metadata.BuildBaseItemDTO(row.Item, q.ServerID, ""))
	}

	return combined, localByID, nil
}

func (s *Service) nextUpPickFirstEligible(
	candidates []nextUpEpisodeCandidate,
	states map[string]UserMediaState,
	enableResumable, enableRewatching bool,
	match func(nextUpEpisodeCandidate) bool,
) (*nextUpEpisodeCandidate, bool) {
	for i := range candidates {
		c := candidates[i]
		if match != nil && !match(c) {
			continue
		}
		st, hasSt := states[c.id]
		effRT := c.runtimeTicks
		if effRT <= 0 && hasSt {
			effRT = st.RuntimeTicks
		}
		epPlayed := hasSt && (st.Played || s.IsCompleted(st.PositionTicks, effRT))
		if epPlayed {
			if enableRewatching {
				chosen := c
				return &chosen, false
			}
			continue
		}
		if hasSt && s.IsResumable(st.PositionTicks, effRT, st.Played) {
			if !enableResumable {
				return nil, true
			}
			chosen := c
			return &chosen, false
		}
		chosen := c
		return &chosen, false
	}
	return nil, false
}

func nextUpMatchesParentScope(group nextUpSeriesGroup, parentID string, scope map[string]struct{}) bool {
	if parentID == "" {
		return true
	}
	if group.seriesVID == parentID {
		return true
	}
	if _, ok := scope[group.seriesVID]; ok {
		return true
	}
	for _, row := range group.rows {
		if resumeMatchesParentScope(row.Item, parentID, scope) {
			return true
		}
	}
	return false
}

func nextUpSelectAnchor(rows []WatchedEpisodeRow) WatchedEpisodeRow {
	best := rows[0]
	bestTS := nextUpStateTimestamp(best.State)
	for i := 1; i < len(rows); i++ {
		cur := rows[i]
		curTS := nextUpStateTimestamp(cur.State)
		if curTS.After(bestTS) {
			best = cur
			bestTS = curTS
			continue
		}
		if curTS.Before(bestTS) {
			continue
		}
		if cur.Item.SeasonNumber != best.Item.SeasonNumber {
			if cur.Item.SeasonNumber > best.Item.SeasonNumber {
				best = cur
				bestTS = curTS
			}
			continue
		}
		if cur.Item.EpisodeNumber != best.Item.EpisodeNumber {
			if cur.Item.EpisodeNumber > best.Item.EpisodeNumber {
				best = cur
				bestTS = curTS
			}
			continue
		}
		if cur.State.PositionTicks != best.State.PositionTicks {
			if cur.State.PositionTicks > best.State.PositionTicks {
				best = cur
				bestTS = curTS
			}
			continue
		}
		if cur.Item.ID < best.Item.ID {
			best = cur
			bestTS = curTS
		}
	}
	return best
}

func nextUpIsWatchedState(st UserMediaState) bool {
	return st.Played || st.PositionTicks > 0
}

func nextUpStateTimestamp(st UserMediaState) time.Time {
	if st.LastPlayedAt != nil && !st.LastPlayedAt.IsZero() {
		return st.LastPlayedAt.UTC()
	}
	if st.LastEventAt != nil && !st.LastEventAt.IsZero() {
		return st.LastEventAt.UTC()
	}
	return st.UpdatedAt.UTC()
}

func nextUpIsUnreleased(c nextUpEpisodeCandidate, st UserMediaState, hasSt bool, now time.Time) bool {
	if strings.EqualFold(c.locationType, "Virtual") {
		return true
	}
	if c.premiereDate == "" || c.runtimeTicks > 0 {
		return false
	}
	if hasSt && nextUpIsWatchedState(st) {
		return false
	}
	premiereAt, ok := nextUpParseDateTime(c.premiereDate)
	if !ok {
		return false
	}
	return premiereAt.After(now.Add(nextUpFutureGraceWindow))
}

func nextUpParseDateTime(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func nextUpDeduplicateCandidates(
	raw []nextUpEpisodeCandidate,
	anchorID string,
	watchedByID map[string]WatchedEpisodeRow,
	states map[string]UserMediaState,
) []nextUpEpisodeCandidate {
	// 1. Deduplicate identical IDs (keep first canonical occurrence).
	byID := make(map[string]struct{}, len(raw))
	unique := make([]nextUpEpisodeCandidate, 0, len(raw))
	for _, c := range raw {
		if _, dup := byID[c.id]; dup {
			continue
		}
		byID[c.id] = struct{}{}
		unique = append(unique, c)
	}

	// 2. Deduplicate multi-version copies sharing the same (SeasonNumber, EpisodeNumber).
	// Unnumbered specials (episode == 0) with distinct IDs are kept distinct.
	type seKey struct {
		season  int
		episode int
	}
	isCandidateBetter := func(cand, incumbent nextUpEpisodeCandidate) bool {
		if cand.id == anchorID {
			return true
		}
		if incumbent.id == anchorID {
			return false
		}
		candSt, candHasSt := states[cand.id]
		_, candInWatched := watchedByID[cand.id]
		candWatched := candInWatched || (candHasSt && nextUpIsWatchedState(candSt))

		incSt, incHasSt := states[incumbent.id]
		_, incInWatched := watchedByID[incumbent.id]
		incWatched := incInWatched || (incHasSt && nextUpIsWatchedState(incSt))

		if candWatched != incWatched {
			return candWatched
		}
		if candWatched && incWatched {
			candTS := nextUpStateTimestamp(candSt)
			if row, ok := watchedByID[cand.id]; ok && nextUpStateTimestamp(row.State).After(candTS) {
				candTS = nextUpStateTimestamp(row.State)
			}
			incTS := nextUpStateTimestamp(incSt)
			if row, ok := watchedByID[incumbent.id]; ok && nextUpStateTimestamp(row.State).After(incTS) {
				incTS = nextUpStateTimestamp(row.State)
			}
			if !candTS.Equal(incTS) {
				return candTS.After(incTS)
			}
		}
		return cand.origIdx < incumbent.origIdx
	}

	slotIdx := make(map[seKey]int, len(unique))
	out := make([]nextUpEpisodeCandidate, 0, len(unique))
	for _, c := range unique {
		if c.episode <= 0 {
			out = append(out, c)
			continue
		}
		k := seKey{season: c.season, episode: c.episode}
		pos, exists := slotIdx[k]
		if !exists {
			slotIdx[k] = len(out)
			out = append(out, c)
			continue
		}
		if isCandidateBetter(c, out[pos]) {
			out[pos] = c
		}
	}
	return out
}

func nextUpExtractAirsBefore(metadataJSON string) (int, int, bool) {
	var snap map[string]any
	if err := json.Unmarshal([]byte(metadataJSON), &snap); err != nil {
		return 0, 0, false
	}
	abs, ok := nextUpOptionalIntVal(snap["AirsBeforeSeasonNumber"])
	if !ok || abs <= 0 {
		return 0, 0, false
	}
	abe, _ := nextUpOptionalIntVal(snap["AirsBeforeEpisodeNumber"])
	return abs, abe, true
}

func nextUpCloneEpisodeSlice(items []map[string]any) []map[string]any {
	if len(items) == 0 {
		return nil
	}
	out := make([]map[string]any, len(items))
	for i, item := range items {
		out[i] = nextUpCloneMap(item)
	}
	return out
}

func nextUpCloneMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = nextUpCloneValue(v)
	}
	return out
}

func nextUpCloneValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		return nextUpCloneMap(val)
	case map[string]string:
		cp := make(map[string]string, len(val))
		for k, s := range val {
			cp[k] = s
		}
		return cp
	case []any:
		cp := make([]any, len(val))
		for i, elem := range val {
			cp[i] = nextUpCloneValue(elem)
		}
		return cp
	case []string:
		cp := make([]string, len(val))
		copy(cp, val)
		return cp
	default:
		return v
	}
}

func nextUpStringVal(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

func nextUpInt64Val(v any) int64 {
	return resumeInt64Val(v)
}

func nextUpOptionalIntVal(v any) (int, bool) {
	if v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case int:
		return n, true
	case int32:
		return int(n), true
	case int64:
		return int(n), true
	case uint:
		return int(n), true
	case uint32:
		return int(n), true
	case uint64:
		return int(n), true
	case float32:
		return int(n), true
	case float64:
		return int(n), true
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return int(i), true
		}
		if f, err := n.Float64(); err == nil {
			return int(f), true
		}
	case string:
		s := strings.TrimSpace(n)
		if s == "" {
			return 0, false
		}
		if i, err := strconv.Atoi(s); err == nil {
			return i, true
		}
	}
	return 0, false
}
