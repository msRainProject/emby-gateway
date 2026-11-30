package federation

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"relay/internal/cache"
	"relay/internal/clientip"
	"relay/internal/matcher"
	"relay/internal/metadata"
	"relay/internal/storage"
	"relay/internal/upstream"
)

const (
	sourceResolveCacheTTL        = 10 * time.Minute
	sourceResolveCacheMaxEntries = 4096
	sourceResolveMaxConcurrency  = 4
	sourceResolveTotalBudget     = 3500 * time.Millisecond
	sourceResolveUpstreamTimeout = 2500 * time.Millisecond
	sourceResolvePersistTimeout  = 3 * time.Second
	sourceResolveSearchLimit     = 10
	sourceResolveMinConfidence   = 0.85
)

type sourceResolveFlight struct {
	done        chan struct{}
	cancel      context.CancelFunc
	waiters     int
	finished    bool
	canceled    bool
	invalidated bool
}

type sourceResolveCacheEntry struct {
	attempted map[string]struct{}
}

type sourceResolverState struct {
	sem      chan struct{}
	gen      atomic.Uint64
	resCache *cache.Cache

	flightMu sync.Mutex
	flights  map[string]*sourceResolveFlight
}

var sourceResolverStates sync.Map // map[*Service]*sourceResolverState

func newSourceResolverState() *sourceResolverState {
	return &sourceResolverState{
		sem:      make(chan struct{}, sourceResolveMaxConcurrency),
		resCache: cache.New(sourceResolveCacheTTL, sourceResolveCacheMaxEntries),
		flights:  make(map[string]*sourceResolveFlight),
	}
}

func (s *Service) sourceResolver() *sourceResolverState {
	if v, ok := sourceResolverStates.Load(s); ok {
		return v.(*sourceResolverState)
	}
	st := newSourceResolverState()
	actual, _ := sourceResolverStates.LoadOrStore(s, st)
	return actual.(*sourceResolverState)
}

// InvalidateSourceResolverCache clears all cached positive/negative cross-upstream
// source resolution entries and rotates the episode-list cache generation so role,
// account, or upstream changes take effect immediately.
func (s *Service) InvalidateSourceResolverCache() {
	if s == nil {
		return
	}
	v, ok := sourceResolverStates.Load(s)
	if !ok {
		return
	}
	st := v.(*sourceResolverState)
	st.gen.Add(1)
	st.resCache.InvalidateAll()
	st.flightMu.Lock()
	for k, f := range st.flights {
		f.invalidated = true
		delete(st.flights, k)
	}
	st.flightMu.Unlock()
}

// ResolveCrossUpstreamSources lazily discovers and attaches matching media items across
// unmapped eligible playback upstreams for a single VirtualItemID. It is intended ONLY
// for full Item Detail (playable items) and PlaybackInfo resolution — never for poster-wall
// browsing or search fan-out.
func (s *Service) ResolveCrossUpstreamSources(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	virtualItemID string,
	auths []storage.AuthorizedUpstream,
) ([]metadata.ResolvedMapping, error) {
	if s == nil || s.store == nil || s.mapper == nil {
		return nil, errors.New("federation service is not properly configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	virtualItemID = strings.TrimSpace(virtualItemID)
	if virtualItemID == "" {
		return nil, metadata.ErrItemNotFound
	}

	mappings, err := s.mapper.ResolveAuthorizedMappings(ctx, virtualItemID, auths)
	if err != nil {
		return nil, err
	}
	vi, err := s.store.GetVirtualItem(ctx, virtualItemID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return mappings, nil
		}
		return mappings, err
	}
	if s.upClient == nil {
		return mappings, nil
	}

	itemType := strings.TrimSpace(vi.ItemType)
	isMovie := strings.EqualFold(itemType, "Movie")
	isSeries := strings.EqualFold(itemType, "Series")
	isEpisode := strings.EqualFold(itemType, "Episode")
	if !isMovie && !isSeries && !isEpisode {
		return mappings, nil
	}
	if isEpisode && (strings.TrimSpace(vi.SeriesVirtualID) == "" || vi.SeasonNumber < 0 || vi.EpisodeNumber <= 0) {
		return mappings, nil
	}

	mappedUpstreams := make(map[string]struct{}, len(mappings))
	for _, mp := range mappings {
		mappedUpstreams[mp.Authorized.Upstream.ID] = struct{}{}
	}
	unmapped := selectUnmappedPlaybackUpstreams(auths, mappedUpstreams)
	if len(unmapped) == 0 {
		return mappings, nil
	}

	state := s.sourceResolver()
	cacheKey := cache.BuildUserKey(userID, "src_resolve", virtualItemID)
	if pending := filterUnattemptedUpstreams(unmapped, state.cachedAttempted(cacheKey)); len(pending) == 0 {
		return mappings, nil
	}
	if err := ctx.Err(); err != nil {
		return mappings, err
	}

	state.flightMu.Lock()
	pending := filterUnattemptedUpstreams(unmapped, state.cachedAttempted(cacheKey))
	if len(pending) == 0 {
		state.flightMu.Unlock()
		return mappings, nil
	}
	f, exists := state.flights[cacheKey]
	if exists {
		f.waiters++
		state.flightMu.Unlock()
	} else {
		flightCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sourceResolveTotalBudget)
		cacheGen := state.resCache.Generation()
		f = &sourceResolveFlight{
			done:    make(chan struct{}),
			cancel:  cancel,
			waiters: 1,
		}
		state.flights[cacheKey] = f
		state.flightMu.Unlock()

		go s.runSourceResolveFlight(flightCtx, state, f, cacheKey, cacheGen, userID, dev, ipInfo, vi, auths, pending)
	}

	select {
	case <-f.done:
	case <-ctx.Done():
		state.flightMu.Lock()
		if !f.finished {
			f.waiters--
			if f.waiters <= 0 {
				f.canceled = true
				if state.flights[cacheKey] == f {
					delete(state.flights, cacheKey)
				}
				f.cancel()
			}
		}
		state.flightMu.Unlock()
		return mappings, ctx.Err()
	}

	if err := ctx.Err(); err != nil {
		return mappings, err
	}
	return s.mapper.ResolveAuthorizedMappings(ctx, virtualItemID, auths)
}

func (st *sourceResolverState) cachedAttempted(key string) map[string]struct{} {
	if raw, ok := st.resCache.Get(key); ok {
		if entry, ok := raw.(sourceResolveCacheEntry); ok {
			return entry.attempted
		}
	}
	return nil
}

func (s *Service) runSourceResolveFlight(
	flightCtx context.Context,
	state *sourceResolverState,
	f *sourceResolveFlight,
	cacheKey string,
	cacheGen uint64,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	vi *storage.VirtualItem,
	auths []storage.AuthorizedUpstream,
	pending []storage.AuthorizedUpstream,
) {
	var (
		attemptMu sync.Mutex
		attempted = make(map[string]struct{}, len(pending))
	)
	markAttempted := func(upstreamID string) {
		if upstreamID == "" {
			return
		}
		attemptMu.Lock()
		attempted[upstreamID] = struct{}{}
		attemptMu.Unlock()
	}

	defer func() {
		if r := recover(); r != nil && s.logger != nil {
			s.logger.Warn("source resolver panic recovered",
				"user_id", userID,
				"virtual_item_id", vi.ID,
				"panic", r,
			)
		}

		state.flightMu.Lock()
		shouldCache := !f.canceled && !f.invalidated
		state.flightMu.Unlock()

		if shouldCache {
			attemptMu.Lock()
			hasAttempts := len(attempted) > 0
			merged := make(map[string]struct{}, len(attempted))
			if prev := state.cachedAttempted(cacheKey); len(prev) > 0 {
				for id := range prev {
					merged[id] = struct{}{}
				}
			}
			for id := range attempted {
				merged[id] = struct{}{}
			}
			attemptMu.Unlock()

			if hasAttempts {
				state.resCache.SetIfGeneration(cacheKey, sourceResolveCacheEntry{attempted: merged}, sourceResolveCacheTTL, cacheGen)
			}
		}

		state.flightMu.Lock()
		if state.flights[cacheKey] == f {
			delete(state.flights, cacheKey)
		}
		f.finished = true
		close(f.done)
		state.flightMu.Unlock()
		f.cancel()
	}()

	switch {
	case strings.EqualFold(vi.ItemType, "Movie"):
		s.resolveTitleItemAcrossUpstreams(flightCtx, state, userID, dev, ipInfo, vi, "Movie", pending, markAttempted)
	case strings.EqualFold(vi.ItemType, "Series"):
		s.resolveTitleItemAcrossUpstreams(flightCtx, state, userID, dev, ipInfo, vi, "Series", pending, markAttempted)
	case strings.EqualFold(vi.ItemType, "Episode"):
		s.resolveEpisodeAcrossUpstreams(flightCtx, state, userID, dev, ipInfo, vi, auths, pending, markAttempted)
	}
}

func (s *Service) resolveTitleItemAcrossUpstreams(
	flightCtx context.Context,
	state *sourceResolverState,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	vi *storage.VirtualItem,
	includeType string,
	pending []storage.AuthorizedUpstream,
	markAttempted func(string),
) {
	bestTitle := firstNonEmptyStr(vi.Title, vi.OriginalTitle)
	if bestTitle == "" {
		for _, au := range pending {
			markAttempted(au.Upstream.ID)
		}
		return
	}

	select {
	case state.sem <- struct{}{}:
		defer func() { <-state.sem }()
	case <-flightCtx.Done():
		return
	}

	searchTerms := []string{bestTitle}
	if orig := strings.TrimSpace(vi.OriginalTitle); orig != "" && !strings.EqualFold(orig, bestTitle) {
		searchTerms = append(searchTerms, orig)
	}
	targetSig := signatureFromVirtualItem(vi)

	var wg sync.WaitGroup
	for _, candidate := range pending {
		wg.Add(1)
		go func(au storage.AuthorizedUpstream) {
			defer wg.Done()
			if flightCtx.Err() != nil {
				return
			}
			subCtx, cancel := context.WithTimeout(flightCtx, sourceResolveUpstreamTimeout)
			defer cancel()

			if err := s.ensureDeviceAllowed(subCtx, dev, &au); err != nil {
				markAttempted(au.Upstream.ID)
				return
			}

			allowedLibs := effectiveAllowedLibraries(au)
			var libScopes []string
			if allowedLibs == nil {
				libScopes = []string{""}
			} else {
				if len(allowedLibs) == 0 {
					markAttempted(au.Upstream.ID)
					return
				}
				libScopes = make([]string, 0, len(allowedLibs))
				for id := range allowedLibs {
					libScopes = append(libScopes, id)
				}
				sort.Strings(libScopes)
			}

			var (
				matchedItem  map[string]any
				matchedRes   matcher.MatchResult
				matchedLibID string
			)
		searchLoop:
			for _, term := range searchTerms {
				for _, libID := range libScopes {
					if subCtx.Err() != nil {
						break searchLoop
					}
					q := url.Values{
						"SearchTerm":       {term},
						"IncludeItemTypes": {includeType},
						"Recursive":        {"true"},
						"Fields":           {"ProviderIds,OriginalTitle,MediaSources,DateCreated,PremiereDate"},
						"Limit":            {strconv.Itoa(sourceResolveSearchLimit)},
					}
					if libID != "" {
						q.Set("ParentId", libID)
					}

					var rawRes map[string]any
					callAU := au
					start := time.Now()
					err := s.callWithAuthRetry(subCtx, dev, &callAU, ipInfo, func(cc upstream.CallContext) error {
						userScoped := strings.TrimSpace(cc.Account.UpstreamUserID) != ""
						var callErr error
						rawRes, callErr = s.upClient.GetItems(subCtx, cc, userScoped, q)
						return callErr
					})
					latMS := int(time.Since(start).Milliseconds())
					s.recordResolverAPILatency(flightCtx, callAU.Upstream.ID, latMS, err)
					if err != nil {
						if s.logger != nil {
							s.logger.Debug("cross-upstream source search failed",
								"user_id", userID,
								"virtual_item_id", vi.ID,
								"item_type", includeType,
								"upstream_id", callAU.Upstream.ID,
								"err", err,
							)
						}
						if libID != "" && upstream.CategoryOf(err) == upstream.CategoryNotFound {
							continue
						}
						break searchLoop
					}
					if rawRes == nil {
						continue
					}
					rawItems, _ := rawRes["Items"].([]any)
					if len(rawItems) == 0 {
						continue
					}
					bestItem, bestRes := pickBestMatchedItem(targetSig, rawItems, "")
					if bestItem != nil {
						matchedItem = bestItem
						matchedRes = bestRes
						matchedLibID = libID
						break searchLoop
					}
				}
			}

			if matchedItem != nil {
				s.persistMatchedSourceItem(flightCtx, au.Upstream.ID, vi.ID, matchedLibID, "", "", matchedItem, matchedRes)
			}
			markAttempted(au.Upstream.ID)
		}(candidate)
	}
	wg.Wait()
}

type episodeResolveTarget struct {
	au                storage.AuthorizedUpstream
	upstreamSeriesID  string
	upstreamLibraryID string
}

func (s *Service) resolveEpisodeAcrossUpstreams(
	flightCtx context.Context,
	state *sourceResolverState,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	vi *storage.VirtualItem,
	auths []storage.AuthorizedUpstream,
	pending []storage.AuthorizedUpstream,
	markAttempted func(string),
) {
	// Step 1: Resolve parent Series across eligible playback upstreams BEFORE acquiring
	// state.sem so nested Episode -> Series resolutions can never deadlock the semaphore.
	seriesMappings, seriesErr := s.ResolveCrossUpstreamSources(flightCtx, userID, dev, ipInfo, vi.SeriesVirtualID, auths)
	if seriesErr != nil {
		if flightCtx.Err() != nil {
			return
		}
		seriesMappings, _ = s.mapper.ResolveAuthorizedMappings(flightCtx, vi.SeriesVirtualID, auths)
	}

	seriesByUp := make(map[string]metadata.ResolvedMapping, len(seriesMappings))
	for _, sm := range seriesMappings {
		seriesByUp[sm.Authorized.Upstream.ID] = sm
	}

	targets := make([]episodeResolveTarget, 0, len(pending))
	for _, au := range pending {
		sm, ok := seriesByUp[au.Upstream.ID]
		if !ok || strings.TrimSpace(sm.UpstreamItemID) == "" {
			if flightCtx.Err() == nil {
				markAttempted(au.Upstream.ID)
			}
			continue
		}
		targets = append(targets, episodeResolveTarget{
			au:                au,
			upstreamSeriesID:  sm.UpstreamItemID,
			upstreamLibraryID: sm.Mapping.UpstreamLibraryID,
		})
	}
	if len(targets) == 0 {
		return
	}

	select {
	case state.sem <- struct{}{}:
		defer func() { <-state.sem }()
	case <-flightCtx.Done():
		return
	}

	targetSig := signatureFromVirtualItem(vi)
	epGen := state.gen.Load()

	var wg sync.WaitGroup
	for _, target := range targets {
		wg.Add(1)
		go func(t episodeResolveTarget) {
			defer wg.Done()
			if flightCtx.Err() != nil {
				return
			}
			subCtx, cancel := context.WithTimeout(flightCtx, sourceResolveUpstreamTimeout)
			defer cancel()

			au := t.au
			if err := s.ensureDeviceAllowed(subCtx, dev, &au); err != nil {
				markAttempted(au.Upstream.ID)
				return
			}

			epCacheKey := cache.BuildUserKey(
				userID,
				"src_resolve_episodes",
				fmt.Sprintf("g%d:%s:%s:%s:%d", epGen, au.Upstream.ID, au.Account.ID, t.upstreamSeriesID, vi.SeasonNumber),
			)
			val, err := s.cachedDo(subCtx, epCacheKey, sourceResolveCacheTTL, func(loadCtx context.Context) (any, error) {
				reqCtx, reqCancel := context.WithTimeout(loadCtx, sourceResolveUpstreamTimeout)
				defer reqCancel()

				q := url.Values{
					"Fields": {"ProviderIds,OriginalTitle,MediaSources"},
				}
				if vi.SeasonNumber > 0 {
					q.Set("Season", strconv.Itoa(vi.SeasonNumber))
				}

				var rawRes map[string]any
				callAU := au
				start := time.Now()
				callErr := s.callWithAuthRetry(reqCtx, dev, &callAU, ipInfo, func(cc upstream.CallContext) error {
					var innerErr error
					rawRes, innerErr = s.upClient.GetShowEpisodes(reqCtx, cc, t.upstreamSeriesID, q)
					return innerErr
				})
				latMS := int(time.Since(start).Milliseconds())
				s.recordResolverAPILatency(loadCtx, callAU.Upstream.ID, latMS, callErr)
				if callErr != nil {
					return nil, callErr
				}
				if rawRes == nil {
					rawRes = map[string]any{"Items": []any{}}
				}
				return rawRes, nil
			})
			if err != nil {
				if s.logger != nil {
					s.logger.Debug("cross-upstream episode lookup failed",
						"user_id", userID,
						"virtual_item_id", vi.ID,
						"series_virtual_id", vi.SeriesVirtualID,
						"upstream_id", au.Upstream.ID,
						"err", err,
					)
				}
				markAttempted(au.Upstream.ID)
				return
			}

			rawRes, _ := val.(map[string]any)
			rawItems, _ := rawRes["Items"].([]any)
			if len(rawItems) > 0 {
				bestItem, bestRes := pickBestMatchedItem(targetSig, rawItems, vi.SeriesVirtualID)
				if bestItem != nil {
					s.persistMatchedSourceItem(
						flightCtx,
						au.Upstream.ID,
						vi.ID,
						t.upstreamLibraryID,
						vi.SeriesVirtualID,
						vi.SeasonVirtualID,
						bestItem,
						bestRes,
					)
				}
			}
			markAttempted(au.Upstream.ID)
		}(target)
	}
	wg.Wait()
}

func (s *Service) persistMatchedSourceItem(
	parentCtx context.Context,
	upstreamID string,
	targetVirtualID string,
	explicitLibID string,
	knownSeriesVID string,
	knownSeasonVID string,
	rawItem map[string]any,
	matchRes matcher.MatchResult,
) {
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(parentCtx), sourceResolvePersistTimeout)
	defer cancel()

	cloned := cloneMap(rawItem)
	if strings.TrimSpace(stringVal(cloned["Type"])) == "" && knownSeriesVID != "" {
		cloned["Type"] = "Episode"
	}

	upLibID := strings.TrimSpace(explicitLibID)
	var mappedVLibID string
	if upLibID != "" {
		mappedVLibID = s.store.GetMappedVirtualLibraryID(persistCtx, upstreamID, upLibID)
	} else if parentID := strings.TrimSpace(stringVal(cloned["ParentId"])); parentID != "" {
		// Only record an inferred UpstreamLibraryID when it is already mapped to a Virtual Library;
		// playback-only upstreams may not map their libraries to catalog Virtual Libraries.
		if vlID := s.store.GetMappedVirtualLibraryID(persistCtx, upstreamID, parentID); vlID != "" {
			upLibID = parentID
			mappedVLibID = vlID
		}
	}

	if _, err := s.mapper.RewriteItemWithOptions(persistCtx, upstreamID, s.serverID, cloned, metadata.RewriteOptions{
		UpstreamLibraryID: upLibID,
		VirtualLibraryID:  mappedVLibID,
		KnownSeriesVID:    knownSeriesVID,
		KnownSeasonVID:    knownSeasonVID,
		TargetVirtualID:   targetVirtualID,
		MatchConfidence:   matchRes.Confidence,
		MatchMethod:       matchRes.Method,
	}); err != nil && s.logger != nil {
		s.logger.Warn("failed to persist cross-upstream matched item",
			"virtual_item_id", targetVirtualID,
			"upstream_id", upstreamID,
			"match_method", matchRes.Method,
			"err", err,
		)
	}
}

func (s *Service) recordResolverAPILatency(parentCtx context.Context, upstreamID string, latencyMS int, callErr error) {
	if s == nil || s.store == nil || upstreamID == "" {
		return
	}
	if callErr != nil && errors.Is(callErr, context.Canceled) && parentCtx.Err() != nil {
		return
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(parentCtx), 2*time.Second)
	defer cancel()
	if callErr == nil {
		s.store.RecordUpstreamAPILatency(writeCtx, upstreamID, latencyMS, true, "", "")
		return
	}
	s.store.RecordUpstreamAPILatency(writeCtx, upstreamID, latencyMS, false, string(upstream.CategoryOf(callErr)), callErr.Error())
}

func isEligiblePlaybackUpstream(au storage.AuthorizedUpstream) bool {
	return au.Upstream.Enabled &&
		au.Upstream.PlaybackEnabled &&
		au.Permission.Enabled &&
		au.Permission.CanPlayback &&
		au.Account.Enabled &&
		strings.EqualFold(strings.TrimSpace(au.Account.Status), "active") &&
		!strings.EqualFold(strings.TrimSpace(au.Health.Status), "offline")
}

func selectUnmappedPlaybackUpstreams(auths []storage.AuthorizedUpstream, mapped map[string]struct{}) []storage.AuthorizedUpstream {
	if len(auths) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(auths))
	out := make([]storage.AuthorizedUpstream, 0, len(auths))
	for _, au := range auths {
		upID := au.Upstream.ID
		if upID == "" {
			continue
		}
		if _, alreadyMapped := mapped[upID]; alreadyMapped {
			continue
		}
		if _, dup := seen[upID]; dup {
			continue
		}
		if !isEligiblePlaybackUpstream(au) {
			continue
		}
		seen[upID] = struct{}{}
		out = append(out, au)
	}
	return out
}

func filterUnattemptedUpstreams(candidates []storage.AuthorizedUpstream, attempted map[string]struct{}) []storage.AuthorizedUpstream {
	if len(candidates) == 0 {
		return nil
	}
	if len(attempted) == 0 {
		return candidates
	}
	out := make([]storage.AuthorizedUpstream, 0, len(candidates))
	for _, au := range candidates {
		if _, done := attempted[au.Upstream.ID]; !done {
			out = append(out, au)
		}
	}
	return out
}

func signatureFromVirtualItem(vi *storage.VirtualItem) matcher.MediaSignature {
	editionTag := strings.TrimSpace(vi.EditionTag)
	epEnd := 0
	if strings.EqualFold(vi.ItemType, "Episode") && editionTag != "" {
		editionTag, epEnd = splitEpisodePackEditionTag(editionTag)
	}
	year := vi.ProductionYear
	if year <= 0 {
		year = parseLeadingYear(vi.PremiereDate)
	}
	return matcher.MediaSignature{
		ItemType:         strings.TrimSpace(vi.ItemType),
		Title:            vi.Title,
		OriginalTitle:    vi.OriginalTitle,
		ProductionYear:   year,
		RuntimeTicks:     vi.RuntimeTicks,
		TMDBID:           storage.CleanProviderID(vi.TMDBID),
		IMDbID:           storage.CleanProviderID(vi.IMDbID),
		TVDBID:           storage.CleanProviderID(vi.TVDBID),
		SeriesVirtualID:  strings.TrimSpace(vi.SeriesVirtualID),
		SeasonNumber:     vi.SeasonNumber,
		EpisodeNumber:    vi.EpisodeNumber,
		EpisodeNumberEnd: epEnd,
		EditionTag:       editionTag,
	}
}

func signatureFromEmbyItem(raw map[string]any, knownSeriesVID string) matcher.MediaSignature {
	itemType := strings.TrimSpace(stringVal(raw["Type"]))
	title := stringVal(raw["Name"])
	seasonNum := intVal(raw["ParentIndexNumber"])
	episodeNum := intVal(raw["IndexNumber"])
	episodeEnd := intVal(raw["IndexNumberEnd"])
	if strings.EqualFold(itemType, "Season") {
		seasonNum = intVal(raw["IndexNumber"])
		episodeNum = 0
		episodeEnd = 0
	}
	year := intVal(raw["ProductionYear"])
	if year <= 0 {
		year = parseLeadingYear(stringVal(raw["PremiereDate"]))
	}
	sig := matcher.MediaSignature{
		ItemType:         itemType,
		Title:            title,
		OriginalTitle:    stringVal(raw["OriginalTitle"]),
		ProductionYear:   year,
		RuntimeTicks:     int64Val(raw["RunTimeTicks"]),
		SeriesVirtualID:  strings.TrimSpace(knownSeriesVID),
		SeasonNumber:     seasonNum,
		EpisodeNumber:    episodeNum,
		EpisodeNumberEnd: episodeEnd,
		EditionTag:       matcher.ExtractEditionTag(title),
	}
	if pids, ok := raw["ProviderIds"].(map[string]any); ok {
		for k, v := range pids {
			val := storage.CleanProviderID(stringVal(v))
			if val == "" {
				continue
			}
			switch strings.ToLower(k) {
			case "tmdb":
				sig.TMDBID = val
			case "imdb":
				sig.IMDbID = val
			case "tvdb":
				sig.TVDBID = val
			}
		}
	}
	return sig
}

func splitEpisodePackEditionTag(raw string) (editionTag string, epEnd int) {
	parts := strings.Split(raw, ":")
	kept := make([]string, 0, len(parts))
	for _, part := range parts {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		if strings.HasPrefix(p, "ep_end_") {
			if n, err := strconv.Atoi(strings.TrimPrefix(p, "ep_end_")); err == nil && n > 0 {
				epEnd = n
				continue
			}
		}
		kept = append(kept, p)
	}
	return strings.Join(kept, ":"), epEnd
}

func parseLeadingYear(raw string) int {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) < 4 {
		return 0
	}
	y, err := strconv.Atoi(trimmed[:4])
	if err != nil || y < 1880 || y > 2100 {
		return 0
	}
	return y
}

func pickBestMatchedItem(targetSig matcher.MediaSignature, items []any, knownSeriesVID string) (map[string]any, matcher.MatchResult) {
	var (
		bestItem map[string]any
		bestRes  matcher.MatchResult
		bestQual int
	)
	for _, elem := range items {
		itemMap, ok := elem.(map[string]any)
		if !ok || itemMap == nil {
			continue
		}
		if strings.TrimSpace(stringVal(itemMap["Id"])) == "" {
			continue
		}
		candSig := signatureFromEmbyItem(itemMap, knownSeriesVID)
		if candSig.ItemType == "" && strings.EqualFold(targetSig.ItemType, "Episode") {
			candSig.ItemType = "Episode"
		}
		res := matcher.Compare(targetSig, candSig)
		if !res.Matched || res.Confidence < sourceResolveMinConfidence {
			continue
		}
		qual := itemMediaSourceQualityHint(itemMap)
		if bestItem == nil || res.Confidence > bestRes.Confidence || (res.Confidence == bestRes.Confidence && qual > bestQual) {
			bestItem = itemMap
			bestRes = res
			bestQual = qual
		}
	}
	return bestItem, bestRes
}

func itemMediaSourceQualityHint(item map[string]any) int {
	rawSources, ok := item["MediaSources"].([]any)
	if !ok || len(rawSources) == 0 {
		return 0
	}
	best := 1 // prefer candidates that include MediaSources over those without
	for _, elem := range rawSources {
		ms, ok := elem.(map[string]any)
		if !ok || ms == nil {
			continue
		}
		if streams, ok := ms["MediaStreams"].([]any); ok {
			for _, se := range streams {
				sm, ok := se.(map[string]any)
				if !ok || sm == nil {
					continue
				}
				if strings.EqualFold(stringVal(sm["Type"]), "Video") {
					h := intVal(sm["Height"])
					w := intVal(sm["Width"])
					score := h
					if w >= 7000 && score < 4320 {
						score = 4320
					} else if w >= 3800 && score < 2160 {
						score = 2160
					} else if w >= 1900 && score < 1080 {
						score = 1080
					}
					if score > best {
						best = score
					}
				}
			}
		}
	}
	return best
}
