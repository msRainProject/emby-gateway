package search

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode"

	"relay/internal/matcher"
	"relay/internal/metadata"
	"relay/internal/storage"
)

type rawBatch struct {
	Target Target
	Items  []map[string]any
}

type candidateItem struct {
	Target          Target
	Raw             map[string]any
	UpstreamItemID  string
	ItemType        string
	MediaType       string
	Title           string
	OriginalTitle   string
	SortName        string
	ProductionYear  int
	RuntimeTicks    int64
	DateCreated     string
	PremiereDate    string
	CommunityRating float64
	Overview        string
	TMDBID          string
	IMDbID          string
	TVDBID          string
	SeriesRawID     string
	SeriesVirtualID string
	SeasonNumber    int
	EpisodeNumber   int
	EpisodeEnd      int
	EditionTag      string
	ExistingVID     string
	ExistingLibID   string
	NeedsDBWrite    bool
	HasPrimaryImage bool
	SourceRef       SourceReference
}

type mergeOptions struct {
	Mode                     string
	ServerID                 string
	Query                    string
	EnableDedup              bool
	StripMediaSourcesFromDTO bool
	DeniedLibraryKeys        map[string]struct{}
	Store                    *storage.Store
	Mapper                   *metadata.Mapper
}

type mergeGroup struct {
	Candidates   []*candidateItem
	MatchMethods []string
	MatchReasons []string
	MatchConfs   []float64
	ExistingVID  string
}

// mergeAndPersist performs arrival-order-independent canonical deduplication, selects optimal
// display metadata, and persists stable VirtualItemID / item_mappings into SQLite.
func mergeAndPersist(ctx context.Context, batches []rawBatch, opts mergeOptions) ([]*VirtualMedia, int) {
	if len(batches) == 0 {
		return nil, 0
	}

	// Deterministic ordering by upstream priority, upstream ID, then target index
	// guarantees canonical metadata and virtual ID selection never depend on arrival order.
	ordered := make([]rawBatch, len(batches))
	copy(ordered, batches)
	sort.SliceStable(ordered, func(i, j int) bool {
		ui, uj := ordered[i].Target.Upstream, ordered[j].Target.Upstream
		if ui.Priority != uj.Priority {
			return ui.Priority < uj.Priority
		}
		if ui.ID != uj.ID {
			return ui.ID < uj.ID
		}
		return ordered[i].Target.Index < ordered[j].Target.Index
	})

	candidates := make([]*candidateItem, 0, 64)
	seenUpstreamKey := make(map[string]struct{}, 64)
	rawCount := 0

	for _, batch := range ordered {
		for _, raw := range batch.Items {
			if raw == nil {
				continue
			}
			rawCount++
			cand := buildCandidate(ctx, batch.Target, raw, opts)
			if cand == nil {
				continue
			}
			// Defense-in-depth: never expose items already mapped to a denied/ignored library.
			if cand.ExistingLibID != "" && len(opts.DeniedLibraryKeys) > 0 {
				if _, denied := opts.DeniedLibraryKeys[batch.Target.Upstream.ID+":"+cand.ExistingLibID]; denied {
					continue
				}
			}
			// Deduplicate identical (upstream_id, upstream_item_id) across overlapping libraries.
			upKey := batch.Target.Upstream.ID + "\x00" + cand.UpstreamItemID
			if _, dup := seenUpstreamKey[upKey]; dup {
				continue
			}
			seenUpstreamKey[upKey] = struct{}{}
			candidates = append(candidates, cand)
		}
	}

	if len(candidates) == 0 {
		return nil, rawCount
	}

	groups := make([]*mergeGroup, 0, len(candidates))
	byExistingVID := make(map[string]*mergeGroup, len(candidates))

	for _, cand := range candidates {
		var matchedGroup *mergeGroup
		var matchedRes matcher.MatchResult

		// Always consolidate candidates that ALREADY share the same persisted VirtualItemID
		// in SQLite (even when deduplication=false, disabling new heuristic matching must
		// never emit duplicate VirtualItemIDs into the same response).
		if cand.ExistingVID != "" {
			if g, ok := byExistingVID[cand.ExistingVID]; ok {
				matchedGroup = g
				matchedRes = matcher.MatchResult{
					Matched:    true,
					Confidence: 1.0,
					Method:     "persisted_virtual_id",
					Reason:     "existing_vid:" + cand.ExistingVID,
				}
			}
		}

		// Canonical identity matching across different upstreams when deduplication is enabled.
		if matchedGroup == nil && opts.EnableDedup && isDeduplicableType(cand.ItemType) {
			candSig := cand.signature()
			bestConf := 0.0
			for _, g := range groups {
				if groupHasUpstream(g, cand.Target.Upstream.ID) {
					// Preserve distinct items within the same upstream (e.g. 4K vs 1080p library copies).
					continue
				}
				// Never heuristically merge two items that already hold different authoritative
				// persisted VirtualItemIDs in SQLite (storage will not reassign existing IDs).
				if cand.ExistingVID != "" && g.ExistingVID != "" && cand.ExistingVID != g.ExistingVID {
					continue
				}
				res := compareCandidateToGroup(candSig, g)
				if res.Matched && res.Confidence >= 0.85 && res.Confidence > bestConf {
					bestConf = res.Confidence
					matchedGroup = g
					matchedRes = res
				}
			}
		}

		if matchedGroup != nil {
			cand.SourceRef.MatchMethod = matchedRes.Method
			cand.SourceRef.MatchReason = matchedRes.Reason
			cand.SourceRef.MatchConfidence = matchedRes.Confidence
			matchedGroup.Candidates = append(matchedGroup.Candidates, cand)
			matchedGroup.MatchMethods = append(matchedGroup.MatchMethods, matchedRes.Method)
			matchedGroup.MatchReasons = append(matchedGroup.MatchReasons, matchedRes.Reason)
			matchedGroup.MatchConfs = append(matchedGroup.MatchConfs, matchedRes.Confidence)
			if matchedGroup.ExistingVID == "" && cand.ExistingVID != "" {
				matchedGroup.ExistingVID = cand.ExistingVID
				byExistingVID[cand.ExistingVID] = matchedGroup
			}
		} else {
			cand.SourceRef.MatchMethod = "primary"
			cand.SourceRef.MatchReason = primaryBasis(cand)
			cand.SourceRef.MatchConfidence = 1.0
			g := &mergeGroup{
				Candidates:   []*candidateItem{cand},
				MatchMethods: []string{"primary"},
				MatchReasons: []string{cand.SourceRef.MatchReason},
				MatchConfs:   []float64{1.0},
				ExistingVID:  cand.ExistingVID,
			}
			groups = append(groups, g)
			if cand.ExistingVID != "" {
				byExistingVID[cand.ExistingVID] = g
			}
		}
	}

	out := make([]*VirtualMedia, 0, len(groups))
	for _, g := range groups {
		vm := finalizeGroup(ctx, g, opts)
		if vm != nil {
			out = append(out, vm)
		}
	}
	return out, rawCount
}

func buildCandidate(ctx context.Context, target Target, raw map[string]any, opts mergeOptions) *candidateItem {
	upItemID := stringVal(raw["Id"])
	if upItemID == "" {
		upItemID = stringVal(raw["ItemId"])
	}
	if upItemID == "" {
		return nil
	}

	itemType := stringVal(raw["Type"])
	title := stringVal(raw["Name"])
	origTitle := stringVal(raw["OriginalTitle"])
	sortName := stringVal(raw["SortName"])
	if sortName == "" {
		sortName = title
	}
	year := intVal(raw["ProductionYear"])
	runtimeTicks := int64Val(raw["RunTimeTicks"])
	seasonNum := intVal(raw["ParentIndexNumber"])
	episodeNum := intVal(raw["IndexNumber"])
	episodeEnd := intVal(raw["IndexNumberEnd"])
	if strings.EqualFold(itemType, "Season") {
		seasonNum = intVal(raw["IndexNumber"])
		episodeNum = 0
		episodeEnd = 0
	}

	editionTag := matcher.ExtractEditionTag(title)
	if strings.EqualFold(itemType, "Episode") && episodeNum > 0 && episodeEnd > episodeNum {
		packTag := fmt.Sprintf("ep_end_%d", episodeEnd)
		if editionTag == "" {
			editionTag = packTag
		} else {
			editionTag = editionTag + ":" + packTag
		}
	}

	var tmdb, imdb, tvdb string
	if pids, ok := raw["ProviderIds"].(map[string]any); ok {
		for k, v := range pids {
			val := storage.CleanProviderID(stringVal(v))
			if val == "" {
				continue
			}
			switch strings.ToLower(k) {
			case "tmdb":
				tmdb = val
			case "imdb":
				imdb = val
			case "tvdb":
				tvdb = val
			}
		}
	}

	seriesRawID := stringVal(raw["SeriesId"])
	var seriesVID, existingVID, existingLibID string
	needsDBWrite := true

	// Enrich from existing persistent SQLite mapping when available (crucial for SearchHints
	// which omit ProviderIds & OriginalTitle, and for avoiding redundant per-item SQLite fsyncs).
	if opts.Store != nil {
		if vi, mp, err := opts.Store.LookupVirtualItemByUpstream(ctx, target.Upstream.ID, upItemID); err == nil && vi != nil {
			existingVID = vi.ID
			if mp != nil {
				existingLibID = mp.UpstreamLibraryID
			}
			// Determine whether this search hit actually brings any new persistent metadata or
			// requires nested People/Studios rewriting or first-time MediaSources persistence.
			needsMediaSourcesWrite := hasRawMediaSources(raw) &&
				(!opts.StripMediaSourcesFromDTO || !opts.Store.HasMediaSourcesForUpstreamItem(ctx, target.Upstream.ID, upItemID))
			needsEnrich := (tmdb != "" && vi.TMDBID == "") ||
				(imdb != "" && vi.IMDbID == "") ||
				(tvdb != "" && vi.TVDBID == "") ||
				(origTitle != "" && vi.OriginalTitle == "") ||
				(year > 0 && vi.ProductionYear == 0) ||
				(target.UpstreamLibraryID != "" && existingLibID == "") ||
				hasNestedRefFields(raw) ||
				needsMediaSourcesWrite
			needsDBWrite = needsEnrich

			if tmdb == "" {
				tmdb = vi.TMDBID
			}
			if imdb == "" {
				imdb = vi.IMDbID
			}
			if tvdb == "" {
				tvdb = vi.TVDBID
			}
			if origTitle == "" {
				origTitle = vi.OriginalTitle
			}
			if year == 0 {
				year = vi.ProductionYear
			}
			if runtimeTicks == 0 {
				runtimeTicks = vi.RuntimeTicks
			}
			if seriesVID == "" {
				seriesVID = vi.SeriesVirtualID
			}
			if editionTag == "" {
				editionTag = vi.EditionTag
			}
		}
		if seriesRawID != "" && seriesVID == "" {
			if svi, _, err := opts.Store.LookupVirtualItemByUpstream(ctx, target.Upstream.ID, seriesRawID); err == nil && svi != nil {
				seriesVID = svi.ID
			}
		}
	}

	hasPrimaryImage := stringVal(raw["PrimaryImageTag"]) != ""
	if !hasPrimaryImage {
		if tags, ok := raw["ImageTags"].(map[string]any); ok && stringVal(tags["Primary"]) != "" {
			hasPrimaryImage = true
		}
	}

	ref := SourceReference{
		UpstreamID:        target.Upstream.ID,
		UpstreamName:      target.Upstream.Name,
		UpstreamItemID:    upItemID,
		UpstreamLibraryID: firstNonEmpty(target.UpstreamLibraryID, existingLibID),
		EditionTag:        editionTag,
		Available:         true,
		AuthorizedScope:   target.AuthorizedScope,
		AuthMode:          target.Account.AuthMode,
	}
	populateLightweightSourceHints(&ref, raw)

	return &candidateItem{
		Target:          target,
		Raw:             raw,
		UpstreamItemID:  upItemID,
		ItemType:        itemType,
		MediaType:       stringVal(raw["MediaType"]),
		Title:           title,
		OriginalTitle:   origTitle,
		SortName:        sortName,
		ProductionYear:  year,
		RuntimeTicks:    runtimeTicks,
		DateCreated:     stringVal(raw["DateCreated"]),
		PremiereDate:    stringVal(raw["PremiereDate"]),
		CommunityRating: floatVal(raw["CommunityRating"]),
		Overview:        stringVal(raw["Overview"]),
		TMDBID:          tmdb,
		IMDbID:          imdb,
		TVDBID:          tvdb,
		SeriesRawID:     seriesRawID,
		SeriesVirtualID: seriesVID,
		SeasonNumber:    seasonNum,
		EpisodeNumber:   episodeNum,
		EpisodeEnd:      episodeEnd,
		EditionTag:      editionTag,
		ExistingVID:     existingVID,
		ExistingLibID:   existingLibID,
		NeedsDBWrite:    needsDBWrite,
		HasPrimaryImage: hasPrimaryImage,
		SourceRef:       ref,
	}
}

func (c *candidateItem) signature() matcher.MediaSignature {
	return matcher.MediaSignature{
		ItemType:         c.ItemType,
		Title:            c.Title,
		OriginalTitle:    c.OriginalTitle,
		ProductionYear:   c.ProductionYear,
		RuntimeTicks:     c.RuntimeTicks,
		TMDBID:           c.TMDBID,
		IMDbID:           c.IMDbID,
		TVDBID:           c.TVDBID,
		SeriesVirtualID:  c.SeriesVirtualID,
		SeasonNumber:     c.SeasonNumber,
		EpisodeNumber:    c.EpisodeNumber,
		EpisodeNumberEnd: c.EpisodeEnd,
		EditionTag:       c.EditionTag,
	}
}

func compareCandidateToGroup(sig matcher.MediaSignature, g *mergeGroup) matcher.MatchResult {
	// Reject immediately if ANY member of the group has an explicit conflicting ProviderId.
	var best matcher.MatchResult
	for _, member := range g.Candidates {
		ms := member.signature()
		if sig.TMDBID != "" && ms.TMDBID != "" && !strings.EqualFold(sig.TMDBID, ms.TMDBID) {
			return matcher.MatchResult{Reason: "group_tmdb_conflict"}
		}
		if sig.IMDbID != "" && ms.IMDbID != "" && !strings.EqualFold(sig.IMDbID, ms.IMDbID) {
			return matcher.MatchResult{Reason: "group_imdb_conflict"}
		}
		if sig.TVDBID != "" && ms.TVDBID != "" && !strings.EqualFold(sig.TVDBID, ms.TVDBID) {
			return matcher.MatchResult{Reason: "group_tvdb_conflict"}
		}
		res := matcher.Compare(sig, ms)
		if res.Matched && res.Confidence > best.Confidence {
			best = res
		}
	}
	return best
}

func groupHasUpstream(g *mergeGroup, upstreamID string) bool {
	for _, c := range g.Candidates {
		if c.Target.Upstream.ID == upstreamID {
			return true
		}
	}
	return false
}

func finalizeGroup(ctx context.Context, g *mergeGroup, opts mergeOptions) *VirtualMedia {
	if len(g.Candidates) == 0 {
		return nil
	}

	// Pick display winner based on metadata richness (never random arrival order).
	bestIdx := pickBestDisplayCandidate(g.Candidates)
	primary := g.Candidates[bestIdx]

	// Determine stable VirtualItemID:
	// 1. Reuse any existing VirtualItemID already persisted in SQLite (first deterministic match).
	// 2. Otherwise persist the primary candidate first, then attach remaining candidates to it.
	targetVID := g.ExistingVID
	var prewrittenPrimaryDTO map[string]any
	if targetVID == "" && opts.Mapper != nil {
		if opts.Mode == "hints" {
			if vid, err := persistHintCandidate(ctx, primary, targetVID, 1.0, "direct", opts); err == nil && vid != "" {
				targetVID = vid
			}
		} else {
			primaryDTO := cloneMap(primary.Raw)
			vid, err := opts.Mapper.RewriteItemWithOptions(ctx, primary.Target.Upstream.ID, opts.ServerID, primaryDTO, metadata.RewriteOptions{
				UpstreamLibraryID: primary.Target.UpstreamLibraryID,
				VirtualLibraryID:  primary.Target.VirtualLibraryID,
				KnownSeriesVID:    primary.SeriesVirtualID,
				DisableDedup:      !opts.EnableDedup,
			})
			if err == nil && vid != "" {
				targetVID = vid
				prewrittenPrimaryDTO = primaryDTO
			}
		}
	}

	// Persist all candidates in the group against targetVID so subsequent GetItem / PlaybackInfo
	// sees every merged upstream immediately (without N+1 PlaybackInfo during search).
	var chosenDTO map[string]any
	sources := make([]SourceReference, 0, len(g.Candidates))
	mergedProviderIDs := make(map[string]any)
	bestTitle := primary.Title
	bestOrigTitle := primary.OriginalTitle
	bestOverview := primary.Overview
	bestYear := primary.ProductionYear
	bestRuntime := primary.RuntimeTicks
	bestDateCreated := primary.DateCreated
	bestPremiere := primary.PremiereDate
	bestRating := primary.CommunityRating
	bestTMDB, bestIMDb, bestTVDB := primary.TMDBID, primary.IMDbID, primary.TVDBID
	var fallbackImageTags map[string]any
	var fallbackPrimaryTag string

	for i, cand := range g.Candidates {
		var dto map[string]any
		var vid string
		var persistErr error

		if i == bestIdx && prewrittenPrimaryDTO != nil {
			dto = prewrittenPrimaryDTO
			vid = targetVID
		} else if cand.ExistingVID != "" && cand.ExistingVID == targetVID && !cand.NeedsDBWrite {
			// Zero-fsync fast path: mapping already exists in SQLite with complete metadata and
			// no nested MediaSources/People requiring persistence. Rewrite in memory cleanly.
			dto = cloneMap(cand.Raw)
			vid = targetVID
			rewriteCachedDTOInMemory(dto, targetVID, cand, opts)
		} else {
			dto = cloneMap(cand.Raw)
			if opts.Mapper != nil {
				if opts.Mode == "hints" {
					if !(i == bestIdx && g.ExistingVID == "" && targetVID != "") {
						vid, persistErr = persistHintCandidate(ctx, cand, targetVID, g.MatchConfs[i], g.MatchMethods[i], opts)
					} else {
						vid = targetVID
					}
				} else {
					vid, persistErr = opts.Mapper.RewriteItemWithOptions(ctx, cand.Target.Upstream.ID, opts.ServerID, dto, metadata.RewriteOptions{
						UpstreamLibraryID: cand.Target.UpstreamLibraryID,
						VirtualLibraryID:  cand.Target.VirtualLibraryID,
						KnownSeriesVID:    cand.SeriesVirtualID,
						DisableDedup:      !opts.EnableDedup,
						TargetVirtualID:   targetVID,
						MatchConfidence:   g.MatchConfs[i],
						MatchMethod:       g.MatchMethods[i],
					})
				}
			}
		}
		if persistErr != nil {
			// Never silently advertise an upstream source whose mapping failed to persist.
			continue
		}
		if targetVID == "" && vid != "" {
			targetVID = vid
		}
		// Never advertise a source under targetVID if storage returned a different authoritative ID.
		if targetVID != "" && vid != "" && vid != targetVID {
			continue
		}

		// Union non-conflicting metadata across merged sources.
		if bestOrigTitle == "" && cand.OriginalTitle != "" {
			bestOrigTitle = cand.OriginalTitle
		}
		if bestYear == 0 && cand.ProductionYear > 0 {
			bestYear = cand.ProductionYear
		}
		if bestRuntime == 0 && cand.RuntimeTicks > 0 {
			bestRuntime = cand.RuntimeTicks
		}
		if cand.DateCreated != "" && (bestDateCreated == "" || cand.DateCreated > bestDateCreated) {
			bestDateCreated = cand.DateCreated
		}
		if bestPremiere == "" && cand.PremiereDate != "" {
			bestPremiere = cand.PremiereDate
		}
		if bestRating == 0 && cand.CommunityRating > 0 {
			bestRating = cand.CommunityRating
		}
		if bestTMDB == "" && cand.TMDBID != "" {
			bestTMDB = cand.TMDBID
		}
		if bestIMDb == "" && cand.IMDbID != "" {
			bestIMDb = cand.IMDbID
		}
		if bestTVDB == "" && cand.TVDBID != "" {
			bestTVDB = cand.TVDBID
		}
		if len(cand.Overview) > len(bestOverview) && (hasCJK(cand.Overview) || !hasCJK(bestOverview)) {
			bestOverview = cand.Overview
		}
		if pids, ok := cand.Raw["ProviderIds"].(map[string]any); ok {
			for k, v := range pids {
				if sv := strings.TrimSpace(stringVal(v)); sv != "" {
					if _, exists := mergedProviderIDs[k]; !exists {
						mergedProviderIDs[k] = sv
					}
				}
			}
		}
		if fallbackImageTags == nil {
			if tags, ok := cand.Raw["ImageTags"].(map[string]any); ok && len(tags) > 0 {
				fallbackImageTags = cloneMap(tags)
			}
		}
		if fallbackPrimaryTag == "" {
			if pt := stringVal(cand.Raw["PrimaryImageTag"]); pt != "" {
				fallbackPrimaryTag = pt
			}
		}

		if i == bestIdx {
			chosenDTO = dto
		}
		sources = append(sources, cand.SourceRef)
	}

	if targetVID == "" || len(sources) == 0 {
		// Never emit raw upstream IDs or unpersisted items when persistence failed.
		return nil
	}
	if chosenDTO == nil {
		chosenDTO = cloneMap(primary.Raw)
		rewriteCachedDTOInMemory(chosenDTO, targetVID, primary, opts)
	}

	// Ensure final DTO carries authoritative VirtualItemID, ServerId, merged ProviderIds,
	// enriched display fields, and never leaks upstream filesystem Path or raw related IDs.
	delete(chosenDTO, "Path")
	if opts.StripMediaSourcesFromDTO {
		delete(chosenDTO, "MediaSources")
	}
	if opts.ServerID != "" {
		chosenDTO["ServerId"] = opts.ServerID
	}
	if opts.Mode == "hints" {
		chosenDTO["ItemId"] = targetVID
		chosenDTO["Id"] = targetVID
		if bestYear > 0 && intVal(chosenDTO["ProductionYear"]) == 0 {
			chosenDTO["ProductionYear"] = bestYear
		}
		if stringVal(chosenDTO["PrimaryImageTag"]) == "" && fallbackPrimaryTag != "" {
			chosenDTO["PrimaryImageTag"] = fallbackPrimaryTag
		}
		if primary.SeriesVirtualID != "" {
			chosenDTO["SeriesId"] = primary.SeriesVirtualID
		} else {
			delete(chosenDTO, "SeriesId")
		}
		// Strip any unvirtualized upstream reference IDs from SearchHints so raw IDs never leak.
		for _, rawRefKey := range []string{
			"ThumbImageItemId", "BackdropImageItemId", "AlbumId", "ChannelId",
			"ParentBackdropItemId", "ParentLogoItemId", "ParentThumbItemId",
		} {
			delete(chosenDTO, rawRefKey)
		}
	} else {
		chosenDTO["Id"] = targetVID
		if bestOrigTitle != "" && stringVal(chosenDTO["OriginalTitle"]) == "" {
			chosenDTO["OriginalTitle"] = bestOrigTitle
		}
		if bestYear > 0 && intVal(chosenDTO["ProductionYear"]) == 0 {
			chosenDTO["ProductionYear"] = bestYear
		}
		if bestOverview != "" && stringVal(chosenDTO["Overview"]) == "" {
			chosenDTO["Overview"] = bestOverview
		}
		if bestTMDB != "" && mergedProviderIDs["Tmdb"] == nil && mergedProviderIDs["tmdb"] == nil {
			mergedProviderIDs["Tmdb"] = bestTMDB
		}
		if bestIMDb != "" && mergedProviderIDs["Imdb"] == nil && mergedProviderIDs["imdb"] == nil {
			mergedProviderIDs["Imdb"] = bestIMDb
		}
		if bestTVDB != "" && mergedProviderIDs["Tvdb"] == nil && mergedProviderIDs["tvdb"] == nil {
			mergedProviderIDs["Tvdb"] = bestTVDB
		}
		if len(mergedProviderIDs) > 0 {
			chosenDTO["ProviderIds"] = mergedProviderIDs
		}
		if tags, ok := chosenDTO["ImageTags"].(map[string]any); (!ok || len(tags) == 0) && len(fallbackImageTags) > 0 {
			chosenDTO["ImageTags"] = fallbackImageTags
		}
	}

	matchBasis := summarizeGroupBasis(g, bestTMDB, bestIMDb, bestTVDB)
	vm := &VirtualMedia{
		VirtualItemID:   targetVID,
		ItemType:        primary.ItemType,
		MediaType:       primary.MediaType,
		Title:           bestTitle,
		OriginalTitle:   bestOrigTitle,
		SortName:        primary.SortName,
		ProductionYear:  bestYear,
		RuntimeTicks:    bestRuntime,
		DateCreated:     bestDateCreated,
		PremiereDate:    bestPremiere,
		CommunityRating: bestRating,
		EditionTag:      primary.EditionTag,
		Overview:        bestOverview,
		TMDBID:          bestTMDB,
		IMDbID:          bestIMDb,
		TVDBID:          bestTVDB,
		SeriesVirtualID: primary.SeriesVirtualID,
		SeasonNumber:    primary.SeasonNumber,
		EpisodeNumber:   primary.EpisodeNumber,
		EpisodeEnd:      primary.EpisodeEnd,
		RelevanceScore:  RelevanceScore(opts.Query, bestTitle, bestOrigTitle, primary.SortName),
		MatchBasis:      matchBasis,
		Sources:         sources,
		PrimaryAuthMode: primary.Target.Account.AuthMode,
		DTO:             chosenDTO,
	}
	return vm
}

func persistHintCandidate(
	ctx context.Context,
	cand *candidateItem,
	targetVID string,
	conf float64,
	method string,
	opts mergeOptions,
) (string, error) {
	if opts.Store == nil {
		return targetVID, nil
	}
	seriesVID := cand.SeriesVirtualID
	if seriesVID == "" && cand.SeriesRawID != "" {
		if svid, err := opts.Store.EnsureVirtualItemMapping(ctx, cand.Target.Upstream.ID, cand.SeriesRawID, "Series", stringVal(cand.Raw["Series"])); err == nil {
			seriesVID = svid
			cand.SeriesVirtualID = svid
		}
	}
	vi := &storage.VirtualItem{
		ItemType:        cand.ItemType,
		MediaType:       cand.MediaType,
		Title:           cand.Title,
		OriginalTitle:   cand.OriginalTitle,
		SortName:        cand.SortName,
		ProductionYear:  cand.ProductionYear,
		RuntimeTicks:    cand.RuntimeTicks,
		EditionTag:      cand.EditionTag,
		TMDBID:          cand.TMDBID,
		IMDbID:          cand.IMDbID,
		TVDBID:          cand.TVDBID,
		SeriesVirtualID: seriesVID,
		SeasonNumber:    cand.SeasonNumber,
		EpisodeNumber:   cand.EpisodeNumber,
	}
	if tag := stringVal(cand.Raw["PrimaryImageTag"]); tag != "" {
		if encoded, err := json.Marshal(map[string]string{"Primary": tag}); err == nil {
			vi.ImageTagsJSON = string(encoded)
		}
	}
	if targetVID != "" {
		return opts.Store.AttachUpstreamToVirtualItem(ctx, targetVID, cand.Target.Upstream.ID, cand.UpstreamItemID, cand.Target.UpstreamLibraryID, vi, conf, method)
	}
	return opts.Store.ResolveOrCreateVirtualItemWithDedup(ctx, cand.Target.Upstream.ID, cand.UpstreamItemID, cand.Target.UpstreamLibraryID, vi, opts.EnableDedup)
}

func hasNestedRefFields(raw map[string]any) bool {
	for _, k := range []string{"People", "Studios", "GenreItems", "ArtistItems", "AlbumArtists"} {
		if arr, ok := raw[k].([]any); ok && len(arr) > 0 {
			return true
		}
	}
	return false
}

func hasRawMediaSources(raw map[string]any) bool {
	arr, ok := raw["MediaSources"].([]any)
	return ok && len(arr) > 0
}

func rewriteCachedDTOInMemory(dto map[string]any, vid string, cand *candidateItem, opts mergeOptions) {
	if dto == nil {
		return
	}
	delete(dto, "Path")
	if opts.StripMediaSourcesFromDTO {
		delete(dto, "MediaSources")
	}
	dto["Id"] = vid
	if opts.Mode == "hints" {
		dto["ItemId"] = vid
	}
	if opts.ServerID != "" {
		dto["ServerId"] = opts.ServerID
	}
	if cand.SeriesVirtualID != "" {
		dto["SeriesId"] = cand.SeriesVirtualID
	} else {
		delete(dto, "SeriesId")
	}
	if cand.Target.VirtualLibraryID != "" {
		dto["ParentId"] = cand.Target.VirtualLibraryID
	} else {
		delete(dto, "ParentId")
	}
	for _, k := range []string{"SeasonId", "ParentBackdropItemId", "ParentLogoItemId", "ParentThumbItemId"} {
		delete(dto, k)
	}
}

func pickBestDisplayCandidate(cands []*candidateItem) int {
	if len(cands) <= 1 {
		return 0
	}
	bestIdx := 0
	bestScore := candidateDisplayScore(cands[0])
	for i := 1; i < len(cands); i++ {
		if sc := candidateDisplayScore(cands[i]); sc > bestScore {
			bestScore = sc
			bestIdx = i
		}
	}
	return bestIdx
}

func candidateDisplayScore(c *candidateItem) int {
	score := 0
	if c.HasPrimaryImage {
		score += 40
	}
	if hasCJK(c.Title) {
		score += 25
	}
	if hasCJK(c.Overview) {
		score += 30
	} else if c.Overview != "" {
		score += 10
	}
	if len(c.Overview) > 40 {
		score += 10
	}
	if c.TMDBID != "" || c.IMDbID != "" || c.TVDBID != "" {
		score += 15
	}
	if c.ProductionYear > 0 {
		score += 10
	}
	if c.OriginalTitle != "" {
		score += 5
	}
	return score
}

func hasCJK(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

func primaryBasis(c *candidateItem) string {
	switch {
	case c.TMDBID != "":
		return "tmdb:" + c.TMDBID
	case c.IMDbID != "":
		return "imdb:" + strings.ToLower(c.IMDbID)
	case c.TVDBID != "":
		return "tvdb:" + c.TVDBID
	case c.ProductionYear > 0:
		return fmt.Sprintf("title_year:%s (%d)", matcher.NormalizeTitle(c.Title), c.ProductionYear)
	default:
		return "single_source"
	}
}

func summarizeGroupBasis(g *mergeGroup, tmdb, imdb, tvdb string) string {
	if len(g.Candidates) <= 1 {
		if tmdb != "" {
			return "single_source (tmdb:" + tmdb + ")"
		}
		if imdb != "" {
			return "single_source (imdb:" + strings.ToLower(imdb) + ")"
		}
		if tvdb != "" {
			return "single_source (tvdb:" + tvdb + ")"
		}
		return "single_source"
	}
	methods := make([]string, 0, len(g.MatchMethods))
	seen := make(map[string]struct{}, len(g.MatchMethods))
	for i := 1; i < len(g.MatchMethods); i++ {
		m := g.MatchMethods[i]
		if m == "" {
			continue
		}
		if _, dup := seen[m]; dup {
			continue
		}
		seen[m] = struct{}{}
		methods = append(methods, m)
	}
	if len(methods) == 0 {
		return "merged"
	}
	return "merged:" + strings.Join(methods, "+")
}

// populateLightweightSourceHints extracts resolution/codec/HDR metadata ONLY if already
// included in the lightweight search item payload (never makes extra PlaybackInfo calls).
func populateLightweightSourceHints(ref *SourceReference, raw map[string]any) {
	sources, ok := raw["MediaSources"].([]any)
	if !ok || len(sources) == 0 {
		return
	}
	ms, ok := sources[0].(map[string]any)
	if !ok || ms == nil {
		return
	}
	ref.UpstreamMediaSourceID = stringVal(ms["Id"])
	streams, _ := ms["MediaStreams"].([]any)
	for _, elem := range streams {
		st, ok := elem.(map[string]any)
		if !ok || st == nil {
			continue
		}
		switch strings.ToLower(stringVal(st["Type"])) {
		case "video":
			if ref.VideoCodec == "" {
				ref.VideoCodec = strings.ToUpper(stringVal(st["Codec"]))
			}
			if ref.Resolution == "" {
				h := intVal(st["Height"])
				w := intVal(st["Width"])
				switch {
				case h >= 2160 || w >= 3800:
					ref.Resolution = "4K"
				case h >= 1080 || w >= 1900:
					ref.Resolution = "1080P"
				case h >= 720 || w >= 1200:
					ref.Resolution = "720P"
				case h > 0:
					ref.Resolution = fmt.Sprintf("%dp", h)
				}
			}
			if ref.HDRFormat == "" {
				vr := strings.TrimSpace(stringVal(st["VideoRange"]))
				vrt := strings.TrimSpace(stringVal(st["VideoRangeType"]))
				if vrt != "" && !strings.EqualFold(vrt, "SDR") {
					ref.HDRFormat = vrt
				} else if vr != "" && !strings.EqualFold(vr, "SDR") {
					ref.HDRFormat = vr
				}
			}
		case "audio":
			if ref.AudioCodec == "" {
				ref.AudioCodec = strings.ToUpper(stringVal(st["Codec"]))
			}
		}
	}
}

func isDeduplicableType(itemType string) bool {
	switch strings.ToLower(strings.TrimSpace(itemType)) {
	case "movie", "series", "season", "episode":
		return true
	default:
		return false
	}
}

func cloneMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = cloneAny(v)
	}
	return out
}

func cloneAny(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return cloneMap(x)
	case []any:
		cp := make([]any, len(x))
		for i, elem := range x {
			cp[i] = cloneAny(elem)
		}
		return cp
	default:
		return v
	}
}

func stringVal(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func intVal(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	}
	return 0
}

func int64Val(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case float64:
		return int64(n)
	}
	return 0
}

func floatVal(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	}
	return 0
}
