package federation

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"

	"relay/internal/cache"
	"relay/internal/clientip"
	"relay/internal/device"
	"relay/internal/metadata"
	"relay/internal/storage"
	"relay/internal/upstream"
	"relay/internal/userstate"
)

var (
	// ErrPrimaryCatalogUnavailable indicates that no primary catalog upstream is configured,
	// enabled, or authorized for the requesting user.
	ErrPrimaryCatalogUnavailable = errors.New("primary catalog server is not configured or not authorized for user")

	// ErrPrimaryCatalogOffline indicates that the configured primary catalog upstream failed
	// due to a network, timeout, or upstream 5xx error.
	ErrPrimaryCatalogOffline = errors.New("primary catalog server is offline or unreachable")
)

// PrimaryCatalogForUser selects the single enabled, authorized upstream marked as
// PrimaryCatalog for userID. It never silently falls back to non-primary upstreams.
func (s *Service) PrimaryCatalogForUser(
	ctx context.Context,
	userID string,
	auths []storage.AuthorizedUpstream,
) (storage.AuthorizedUpstream, error) {
	for _, au := range auths {
		if au.Upstream.PrimaryCatalog && au.Upstream.Enabled {
			return au, nil
		}
	}

	if s != nil && s.store != nil {
		prim, err := s.store.GetPrimaryCatalogUpstream(ctx)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				return storage.AuthorizedUpstream{}, fmt.Errorf("%w: no primary catalog upstream is configured", ErrPrimaryCatalogUnavailable)
			}
			return storage.AuthorizedUpstream{}, fmt.Errorf("%w: %v", ErrPrimaryCatalogUnavailable, err)
		}
		if prim == nil {
			return storage.AuthorizedUpstream{}, fmt.Errorf("%w: no primary catalog upstream is configured", ErrPrimaryCatalogUnavailable)
		}
		if !prim.Enabled {
			return storage.AuthorizedUpstream{}, fmt.Errorf("%w: primary catalog upstream %q is disabled", ErrPrimaryCatalogUnavailable, prim.Name)
		}
		return storage.AuthorizedUpstream{}, fmt.Errorf("%w: user %s is not authorized for primary catalog upstream %q", ErrPrimaryCatalogUnavailable, userID, prim.Name)
	}

	return storage.AuthorizedUpstream{}, ErrPrimaryCatalogUnavailable
}

// getSingleCatalogViews proxies GET /Users/{uid}/Views strictly to the Primary Catalog upstream,
// caching for 30s per (user, primary upstream/account), recording real API latency, and rewriting
// every real library folder DTO into a stable Relay Gateway ID in item_mappings.
func (s *Service) getSingleCatalogViews(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	auths []storage.AuthorizedUpstream,
) (map[string]any, error) {
	primary, err := s.PrimaryCatalogForUser(ctx, userID, auths)
	if err != nil {
		return nil, err
	}
	if err := s.ensureDeviceAllowed(ctx, dev, &primary); err != nil {
		return nil, err
	}

	cacheKey := cache.BuildUserKey(userID, "catalog_views", fmt.Sprintf("%s:%s", primary.Upstream.ID, primary.Account.ID))
	val, err := s.cachedDo(ctx, cacheKey, viewsCacheTTL, func(loadCtx context.Context) (any, error) {
		var res map[string]any
		callAU := primary
		start := time.Now()
		callErr := s.callWithAuthRetry(loadCtx, dev, &callAU, ipInfo, func(cc upstream.CallContext) error {
			var upErr error
			res, upErr = s.upClient.GetUserViews(loadCtx, cc)
			return upErr
		})
		s.recordPrimaryAPILatency(callAU.Upstream.ID, time.Since(start), callErr)
		if callErr != nil {
			return nil, wrapPrimaryCatalogError(callErr)
		}
		if res == nil {
			res = map[string]any{"Items": []any{}, "TotalRecordCount": 0}
		}

		filterAllowedLibraryViews(callAU, res)

		rawItems, _ := res["Items"].([]any)
		for _, elem := range rawItems {
			itemMap, ok := elem.(map[string]any)
			if !ok || itemMap == nil {
				continue
			}
			if _, err := s.mapper.RewriteItemWithOptions(loadCtx, callAU.Upstream.ID, s.serverID, itemMap, metadata.RewriteOptions{}); err != nil {
				return nil, err
			}
		}
		if _, hasTotal := res["TotalRecordCount"]; !hasTotal {
			res["TotalRecordCount"] = len(rawItems)
		}
		userstate.StripUpstreamQueryResult(res)
		return res, nil
	})
	if err != nil {
		return nil, err
	}

	out := cloneMap(val.(map[string]any))
	s.overlayQueryResultUserData(ctx, userID, primary.Account.AuthMode, out)
	return out, nil
}

// getSingleCatalogItems proxies /Users/{uid}/Items and /Items strictly to the Primary Catalog
// upstream during normal browsing, while cleanly resolving explicit Gateway Ids or non-primary
// exclusive ParentId/SeriesId/SeasonId drill-downs (such as items discovered via federated search).
func (s *Service) getSingleCatalogItems(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	auths []storage.AuthorizedUpstream,
	userScoped bool,
	hadUserID bool,
	query url.Values,
) (map[string]any, error) {
	sanitizedQ, qHadUserID := sanitizeForwardQuery(query)
	hadUserID = hadUserID || qHadUserID
	startIndex, _ := parsePaginationParams(sanitizedQ)

	// 1. Explicit Ids lookup: resolve each Gateway ID via item_mappings and fetch from its
	// mapped authorized upstream(s), so non-primary exclusive search hits work cleanly.
	if idsRaw := findQueryValueCI(sanitizedQ, "Ids"); idsRaw != "" {
		if ids := splitCSV(idsRaw); len(ids) > 0 {
			return s.fetchSingleCatalogItemsByIDs(ctx, userID, dev, ipInfo, auths, userScoped, hadUserID, sanitizedQ, ids)
		}
	}

	q := cloneQuery(sanitizedQ)
	rewriteOpts := metadata.RewriteOptions{}

	// 2. ParentId lookup: route to Primary Catalog if mapped there, or to mapped non-primary
	// upstream(s) when browsing children of a non-primary exclusive Series/Season/Folder.
	var (
		primary       storage.AuthorizedUpstream
		havePrimary   bool
		primaryTarget *storage.AuthorizedUpstream
	)
	if parentID := findQueryValueCI(q, "ParentId"); parentID != "" {
		parentMappings, mapErr := s.resolveCatalogItemMappings(ctx, parentID, auths)
		if mapErr != nil {
			return nil, mapErr
		}
		if pmp, ok := findPrimaryMapping(parentMappings); ok {
			primary = pmp.Authorized
			havePrimary = true
			primaryTarget = &primary
			deleteQueryKeyCI(q, "ParentId")
			q.Set("ParentId", pmp.UpstreamItemID)
			rewriteOpts = s.buildRewriteOptionsForParent(ctx, parentID, pmp)
		} else {
			return s.queryItemsByParentMappings(ctx, userID, dev, ipInfo, parentID, parentMappings, userScoped, query)
		}
	}

	// 3. Explicit SeriesId / SeasonId when ParentId was omitted: support both Primary Catalog
	// and non-primary exclusive show drill-downs.
	if !havePrimary && (findQueryValueCI(q, "SeriesId") != "" || findQueryValueCI(q, "SeasonId") != "") {
		targetAU, targetOpts, matched, err := s.resolveSingleCatalogSeriesSeasonTarget(ctx, q, auths)
		if err != nil {
			return nil, err
		}
		if !matched {
			return map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": startIndex}, nil
		}
		if !targetAU.Upstream.PrimaryCatalog {
			return s.fetchCatalogItemsFromUpstream(ctx, userID, dev, ipInfo, targetAU, userScoped, hadUserID, q, targetOpts, false)
		}
		primary = targetAU
		havePrimary = true
		primaryTarget = &primary
		rewriteOpts = targetOpts
	}

	// 4. Default single-catalog target: strictly Primary Catalog.
	if !havePrimary {
		var err error
		primary, err = s.PrimaryCatalogForUser(ctx, userID, auths)
		if err != nil {
			return nil, err
		}
		primaryTarget = &primary
	}

	// Translate any remaining SeriesId / SeasonId filters for Primary Catalog.
	if findQueryValueCI(q, "SeriesId") != "" && rewriteOpts.KnownSeriesVID == "" {
		matched, knownVID, err := s.translatePrimarySingleIDParam(ctx, q, "SeriesId", *primaryTarget, auths)
		if err != nil {
			return nil, err
		}
		if !matched {
			return map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": startIndex}, nil
		}
		rewriteOpts.KnownSeriesVID = knownVID
	}
	if findQueryValueCI(q, "SeasonId") != "" && rewriteOpts.KnownSeasonVID == "" {
		matched, knownVID, err := s.translatePrimarySingleIDParam(ctx, q, "SeasonId", *primaryTarget, auths)
		if err != nil {
			return nil, err
		}
		if !matched {
			return map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": startIndex}, nil
		}
		rewriteOpts.KnownSeasonVID = knownVID
	}

	// Translate comma-separated GenreIds, PersonIds, StudioIds Gateway IDs to Primary Catalog raw IDs.
	for _, listParam := range []string{"GenreIds", "PersonIds", "StudioIds"} {
		matched, err := s.translatePrimaryIDListParam(ctx, q, listParam, primaryTarget.Upstream.ID)
		if err != nil {
			return nil, err
		}
		if !matched {
			return map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": startIndex}, nil
		}
	}

	return s.fetchCatalogItemsFromUpstream(ctx, userID, dev, ipInfo, *primaryTarget, userScoped, hadUserID, q, rewriteOpts, true)
}

// getSingleCatalogLatest proxies /Users/{uid}/Items/Latest and /Items/Latest strictly to
// Primary Catalog with Gateway ParentId translation, ID rewriting, local UserData overlay,
// and real API latency recording.
func (s *Service) getSingleCatalogLatest(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	auths []storage.AuthorizedUpstream,
	query url.Values,
) ([]map[string]any, error) {
	primary, err := s.PrimaryCatalogForUser(ctx, userID, auths)
	if err != nil {
		return nil, err
	}
	if err := s.ensureDeviceAllowed(ctx, dev, &primary); err != nil {
		return nil, err
	}

	q, _ := sanitizeForwardQuery(query)
	rewriteOpts, matched, err := s.translatePrimaryParentParam(ctx, q, primary, auths)
	if err != nil {
		return nil, err
	}
	if !matched {
		return []map[string]any{}, nil
	}

	ensureFieldsInQuery(q, "ProviderIds", "OriginalTitle", "DateCreated", "PremiereDate", "SortName")

	cacheKey := cache.BuildUserKey(userID, "catalog_latest", fmt.Sprintf("%s:%s:%s:%s:%s",
		primary.Upstream.ID, primary.Account.ID, rewriteOpts.UpstreamLibraryID, rewriteOpts.VirtualLibraryID, q.Encode()))
	val, err := s.cachedDo(ctx, cacheKey, itemsCacheTTL, func(loadCtx context.Context) (any, error) {
		var res []map[string]any
		callAU := primary
		start := time.Now()
		callErr := s.callWithAuthRetry(loadCtx, dev, &callAU, ipInfo, func(cc upstream.CallContext) error {
			var upErr error
			res, upErr = s.upClient.GetLatestItems(loadCtx, cc, q)
			return upErr
		})
		s.recordPrimaryAPILatency(callAU.Upstream.ID, time.Since(start), callErr)
		if callErr != nil {
			return nil, wrapPrimaryCatalogError(callErr)
		}
		if res == nil {
			res = []map[string]any{}
		}
		for _, item := range res {
			if _, err := s.mapper.RewriteItemWithOptions(loadCtx, callAU.Upstream.ID, s.serverID, item, rewriteOpts); err != nil {
				return nil, err
			}
		}
		userstate.StripUpstreamUserDataMaps(res)
		return res, nil
	})
	if err != nil {
		return nil, err
	}

	out := cloneMapSlice(val.([]map[string]any))
	s.overlayItemMapsUserData(ctx, userID, out)
	return out, nil
}

// getSingleCatalogResume proxies /Users/{uid}/Items/Resume and /Items/Resume strictly to
// Primary Catalog with ParentId translation, ID rewriting, local UserData overlay, and latency tracking.
func (s *Service) getSingleCatalogResume(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	auths []storage.AuthorizedUpstream,
	query url.Values,
) (map[string]any, error) {
	primary, err := s.PrimaryCatalogForUser(ctx, userID, auths)
	if err != nil {
		return nil, err
	}
	if err := s.ensureDeviceAllowed(ctx, dev, &primary); err != nil {
		return nil, err
	}

	q, _ := sanitizeForwardQuery(query)
	startIndex, _ := parsePaginationParams(q)
	rewriteOpts, matched, err := s.translatePrimaryParentParam(ctx, q, primary, auths)
	if err != nil {
		return nil, err
	}
	if !matched {
		return map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": startIndex}, nil
	}

	ensureFieldsInQuery(q, "ProviderIds", "OriginalTitle", "DateCreated", "PremiereDate", "SortName")

	cacheKey := cache.BuildUserKey(userID, "catalog_resume", fmt.Sprintf("%s:%s:%s:%s:%s",
		primary.Upstream.ID, primary.Account.ID, rewriteOpts.UpstreamLibraryID, rewriteOpts.VirtualLibraryID, q.Encode()))
	val, err := s.cachedDo(ctx, cacheKey, resumeCacheTTL, func(loadCtx context.Context) (any, error) {
		var res map[string]any
		callAU := primary
		start := time.Now()
		callErr := s.callWithAuthRetry(loadCtx, dev, &callAU, ipInfo, func(cc upstream.CallContext) error {
			var upErr error
			res, upErr = s.upClient.GetResumeItems(loadCtx, cc, q)
			return upErr
		})
		s.recordPrimaryAPILatency(callAU.Upstream.ID, time.Since(start), callErr)
		if callErr != nil {
			return nil, wrapPrimaryCatalogError(callErr)
		}
		if res == nil {
			res = map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": startIndex}
		}
		if rawItems, ok := res["Items"].([]any); ok {
			if err := s.mapper.RewriteItemsWithOptions(loadCtx, callAU.Upstream.ID, s.serverID, rawItems, rewriteOpts); err != nil {
				return nil, err
			}
			if _, hasTotal := res["TotalRecordCount"]; !hasTotal {
				res["TotalRecordCount"] = len(rawItems)
			}
		}
		if _, hasStart := res["StartIndex"]; !hasStart {
			res["StartIndex"] = startIndex
		}
		userstate.StripUpstreamQueryResult(res)
		return res, nil
	})
	if err != nil {
		return nil, err
	}

	out := cloneMap(val.(map[string]any))
	s.overlayQueryResultUserData(ctx, userID, primary.Account.AuthMode, out)
	return out, nil
}

// getSingleCatalogNextUp proxies /Shows/NextUp strictly to Primary Catalog with ParentId and
// SeriesId translation, ID rewriting, local UserData overlay, and latency tracking.
func (s *Service) getSingleCatalogNextUp(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	auths []storage.AuthorizedUpstream,
	query url.Values,
) (map[string]any, error) {
	primary, err := s.PrimaryCatalogForUser(ctx, userID, auths)
	if err != nil {
		return nil, err
	}
	if err := s.ensureDeviceAllowed(ctx, dev, &primary); err != nil {
		return nil, err
	}

	q, _ := sanitizeForwardQuery(query)
	startIndex, _ := parsePaginationParams(q)
	rewriteOpts, matched, err := s.translatePrimaryParentParam(ctx, q, primary, auths)
	if err != nil {
		return nil, err
	}
	if !matched {
		return map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": startIndex}, nil
	}

	if findQueryValueCI(q, "SeriesId") != "" {
		seriesMatched, knownSeriesVID, err := s.translatePrimarySingleIDParam(ctx, q, "SeriesId", primary, auths)
		if err != nil {
			return nil, err
		}
		if !seriesMatched {
			return map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": startIndex}, nil
		}
		rewriteOpts.KnownSeriesVID = knownSeriesVID
	}

	ensureFieldsInQuery(q, "ProviderIds", "OriginalTitle", "DateCreated", "PremiereDate", "SortName")

	cacheKey := cache.BuildUserKey(userID, "catalog_nextup", fmt.Sprintf("%s:%s:%s:%s:%s",
		primary.Upstream.ID, primary.Account.ID, rewriteOpts.UpstreamLibraryID, rewriteOpts.KnownSeriesVID, q.Encode()))
	val, err := s.cachedDo(ctx, cacheKey, resumeCacheTTL, func(loadCtx context.Context) (any, error) {
		var res map[string]any
		callAU := primary
		start := time.Now()
		callErr := s.callWithAuthRetry(loadCtx, dev, &callAU, ipInfo, func(cc upstream.CallContext) error {
			var upErr error
			res, upErr = s.upClient.GetNextUp(loadCtx, cc, q)
			return upErr
		})
		s.recordPrimaryAPILatency(callAU.Upstream.ID, time.Since(start), callErr)
		if callErr != nil {
			return nil, wrapPrimaryCatalogError(callErr)
		}
		if res == nil {
			res = map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": startIndex}
		}
		if rawItems, ok := res["Items"].([]any); ok {
			if err := s.mapper.RewriteItemsWithOptions(loadCtx, callAU.Upstream.ID, s.serverID, rawItems, rewriteOpts); err != nil {
				return nil, err
			}
			if _, hasTotal := res["TotalRecordCount"]; !hasTotal {
				res["TotalRecordCount"] = len(rawItems)
			}
		}
		if _, hasStart := res["StartIndex"]; !hasStart {
			res["StartIndex"] = startIndex
		}
		userstate.StripUpstreamQueryResult(res)
		return res, nil
	})
	if err != nil {
		return nil, err
	}

	out := cloneMap(val.(map[string]any))
	s.overlayQueryResultUserData(ctx, userID, primary.Account.AuthMode, out)
	return out, nil
}

// GetGenres queries GET /Genres strictly against the Primary Catalog upstream, translating
// ParentId when provided, rewriting returned Genre DTOs into Gateway IDs, and recording latency.
func (s *Service) GetGenres(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	query url.Values,
) (map[string]any, error) {
	auths, err := s.listEnabledAuthorizedUpstreams(ctx, userID)
	if err != nil {
		return nil, err
	}
	if len(auths) == 0 {
		return nil, ErrNoAuthorizedUpstream
	}
	primary, err := s.PrimaryCatalogForUser(ctx, userID, auths)
	if err != nil {
		return nil, err
	}
	if err := s.ensureDeviceAllowed(ctx, dev, &primary); err != nil {
		return nil, err
	}

	q, _ := sanitizeForwardQuery(query)
	startIndex, _ := parsePaginationParams(q)
	_, matched, err := s.translatePrimaryParentParam(ctx, q, primary, auths)
	if err != nil {
		return nil, err
	}
	if !matched {
		return map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": startIndex}, nil
	}

	cacheKey := cache.BuildUserKey(userID, "catalog_genres", fmt.Sprintf("%s:%s:%s", primary.Upstream.ID, primary.Account.ID, q.Encode()))
	val, err := s.cachedDo(ctx, cacheKey, viewsCacheTTL, func(loadCtx context.Context) (any, error) {
		var res map[string]any
		callAU := primary
		start := time.Now()
		callErr := s.callWithAuthRetry(loadCtx, dev, &callAU, ipInfo, func(cc upstream.CallContext) error {
			var upErr error
			res, upErr = s.upClient.GetGenres(loadCtx, cc, q)
			return upErr
		})
		s.recordPrimaryAPILatency(callAU.Upstream.ID, time.Since(start), callErr)
		if callErr != nil {
			return nil, wrapPrimaryCatalogError(callErr)
		}
		if res == nil {
			res = map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": startIndex}
		}
		if rawItems, ok := res["Items"].([]any); ok {
			if err := s.mapper.RewriteItemsWithOptions(loadCtx, callAU.Upstream.ID, s.serverID, rawItems, metadata.RewriteOptions{}); err != nil {
				return nil, err
			}
			if _, hasTotal := res["TotalRecordCount"]; !hasTotal {
				res["TotalRecordCount"] = len(rawItems)
			}
		}
		if _, hasStart := res["StartIndex"]; !hasStart {
			res["StartIndex"] = startIndex
		}
		userstate.StripUpstreamQueryResult(res)
		return res, nil
	})
	if err != nil {
		return nil, err
	}

	out := cloneMap(val.(map[string]any))
	s.overlayQueryResultUserData(ctx, userID, primary.Account.AuthMode, out)
	return out, nil
}

// GetGenreByName queries GET /Genres/{name} strictly against the Primary Catalog upstream,
// rewriting the returned Genre DTO into a Gateway ID and recording API latency.
func (s *Service) GetGenreByName(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	name string,
	query url.Values,
) (map[string]any, error) {
	if strings.TrimSpace(name) == "" {
		return nil, metadata.ErrItemNotFound
	}
	auths, err := s.listEnabledAuthorizedUpstreams(ctx, userID)
	if err != nil {
		return nil, err
	}
	if len(auths) == 0 {
		return nil, ErrNoAuthorizedUpstream
	}
	primary, err := s.PrimaryCatalogForUser(ctx, userID, auths)
	if err != nil {
		return nil, err
	}
	if err := s.ensureDeviceAllowed(ctx, dev, &primary); err != nil {
		return nil, err
	}

	q, _ := sanitizeForwardQuery(query)
	_, matched, err := s.translatePrimaryParentParam(ctx, q, primary, auths)
	if err != nil {
		return nil, err
	}
	if !matched {
		return nil, metadata.ErrItemNotFound
	}

	cacheKey := cache.BuildUserKey(userID, "catalog_genre_name", fmt.Sprintf("%s:%s:%s:%s", primary.Upstream.ID, primary.Account.ID, name, q.Encode()))
	val, err := s.cachedDo(ctx, cacheKey, viewsCacheTTL, func(loadCtx context.Context) (any, error) {
		var res map[string]any
		callAU := primary
		start := time.Now()
		callErr := s.callWithAuthRetry(loadCtx, dev, &callAU, ipInfo, func(cc upstream.CallContext) error {
			var upErr error
			res, upErr = s.upClient.GetGenreByName(loadCtx, cc, name, q)
			return upErr
		})
		s.recordPrimaryAPILatency(callAU.Upstream.ID, time.Since(start), callErr)
		if callErr != nil {
			return nil, wrapPrimaryCatalogError(callErr)
		}
		if res == nil {
			return nil, metadata.ErrItemNotFound
		}
		if _, err := s.mapper.RewriteItemWithOptions(loadCtx, callAU.Upstream.ID, s.serverID, res, metadata.RewriteOptions{}); err != nil {
			return nil, err
		}
		userstate.StripUpstreamUserData(res)
		return res, nil
	})
	if err != nil {
		return nil, err
	}

	out := cloneMap(val.(map[string]any))
	s.overlayItemUserData(ctx, userID, primary.Account.AuthMode, out)
	return out, nil
}

// GetPersons queries GET /Persons strictly against the Primary Catalog upstream, translating
// ParentId when provided, rewriting returned Person DTOs into Gateway IDs, and recording latency.
func (s *Service) GetPersons(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	query url.Values,
) (map[string]any, error) {
	auths, err := s.listEnabledAuthorizedUpstreams(ctx, userID)
	if err != nil {
		return nil, err
	}
	if len(auths) == 0 {
		return nil, ErrNoAuthorizedUpstream
	}
	primary, err := s.PrimaryCatalogForUser(ctx, userID, auths)
	if err != nil {
		return nil, err
	}
	if err := s.ensureDeviceAllowed(ctx, dev, &primary); err != nil {
		return nil, err
	}

	q, _ := sanitizeForwardQuery(query)
	startIndex, _ := parsePaginationParams(q)
	_, matched, err := s.translatePrimaryParentParam(ctx, q, primary, auths)
	if err != nil {
		return nil, err
	}
	if !matched {
		return map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": startIndex}, nil
	}

	cacheKey := cache.BuildUserKey(userID, "catalog_persons", fmt.Sprintf("%s:%s:%s", primary.Upstream.ID, primary.Account.ID, q.Encode()))
	val, err := s.cachedDo(ctx, cacheKey, viewsCacheTTL, func(loadCtx context.Context) (any, error) {
		var res map[string]any
		callAU := primary
		start := time.Now()
		callErr := s.callWithAuthRetry(loadCtx, dev, &callAU, ipInfo, func(cc upstream.CallContext) error {
			var upErr error
			res, upErr = s.upClient.GetPersons(loadCtx, cc, q)
			return upErr
		})
		s.recordPrimaryAPILatency(callAU.Upstream.ID, time.Since(start), callErr)
		if callErr != nil {
			return nil, wrapPrimaryCatalogError(callErr)
		}
		if res == nil {
			res = map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": startIndex}
		}
		if rawItems, ok := res["Items"].([]any); ok {
			if err := s.mapper.RewriteItemsWithOptions(loadCtx, callAU.Upstream.ID, s.serverID, rawItems, metadata.RewriteOptions{}); err != nil {
				return nil, err
			}
			if _, hasTotal := res["TotalRecordCount"]; !hasTotal {
				res["TotalRecordCount"] = len(rawItems)
			}
		}
		if _, hasStart := res["StartIndex"]; !hasStart {
			res["StartIndex"] = startIndex
		}
		userstate.StripUpstreamQueryResult(res)
		return res, nil
	})
	if err != nil {
		return nil, err
	}

	out := cloneMap(val.(map[string]any))
	s.overlayQueryResultUserData(ctx, userID, primary.Account.AuthMode, out)
	return out, nil
}

// GetPersonByName queries GET /Persons/{name} strictly against the Primary Catalog upstream,
// rewriting the returned Person DTO into a Gateway ID and recording API latency.
func (s *Service) GetPersonByName(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	name string,
	query url.Values,
) (map[string]any, error) {
	if strings.TrimSpace(name) == "" {
		return nil, metadata.ErrItemNotFound
	}
	auths, err := s.listEnabledAuthorizedUpstreams(ctx, userID)
	if err != nil {
		return nil, err
	}
	if len(auths) == 0 {
		return nil, ErrNoAuthorizedUpstream
	}
	primary, err := s.PrimaryCatalogForUser(ctx, userID, auths)
	if err != nil {
		return nil, err
	}
	if err := s.ensureDeviceAllowed(ctx, dev, &primary); err != nil {
		return nil, err
	}

	q, _ := sanitizeForwardQuery(query)
	_, matched, err := s.translatePrimaryParentParam(ctx, q, primary, auths)
	if err != nil {
		return nil, err
	}
	if !matched {
		return nil, metadata.ErrItemNotFound
	}

	cacheKey := cache.BuildUserKey(userID, "catalog_person_name", fmt.Sprintf("%s:%s:%s:%s", primary.Upstream.ID, primary.Account.ID, name, q.Encode()))
	val, err := s.cachedDo(ctx, cacheKey, viewsCacheTTL, func(loadCtx context.Context) (any, error) {
		var res map[string]any
		callAU := primary
		start := time.Now()
		callErr := s.callWithAuthRetry(loadCtx, dev, &callAU, ipInfo, func(cc upstream.CallContext) error {
			var upErr error
			res, upErr = s.upClient.GetPersonByName(loadCtx, cc, name, q)
			return upErr
		})
		s.recordPrimaryAPILatency(callAU.Upstream.ID, time.Since(start), callErr)
		if callErr != nil {
			return nil, wrapPrimaryCatalogError(callErr)
		}
		if res == nil {
			return nil, metadata.ErrItemNotFound
		}
		if _, err := s.mapper.RewriteItemWithOptions(loadCtx, callAU.Upstream.ID, s.serverID, res, metadata.RewriteOptions{}); err != nil {
			return nil, err
		}
		userstate.StripUpstreamUserData(res)
		return res, nil
	})
	if err != nil {
		return nil, err
	}

	out := cloneMap(val.(map[string]any))
	s.overlayItemUserData(ctx, userID, primary.Account.AuthMode, out)
	return out, nil
}

// --- Single-Catalog Internal Helpers ---

func (s *Service) fetchCatalogItemsFromUpstream(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	target storage.AuthorizedUpstream,
	userScoped bool,
	hadUserID bool,
	q url.Values,
	rewriteOpts metadata.RewriteOptions,
	isPrimary bool,
) (map[string]any, error) {
	if err := s.ensureDeviceAllowed(ctx, dev, &target); err != nil {
		return nil, err
	}

	startIndex, _ := parsePaginationParams(q)
	clientAskedMediaSources := queryRequestsField(q, "MediaSources")
	fetchQ := cloneQuery(q)
	ensureFieldsInQuery(fetchQ, "ProviderIds", "OriginalTitle", "DateCreated", "PremiereDate", "SortName", "MediaSources")

	cacheKey := cache.BuildUserKey(userID, "catalog_items", fmt.Sprintf("%s:%s:%t:%t:%s:%s:%s:%s:%s",
		target.Upstream.ID,
		target.Account.ID,
		userScoped,
		hadUserID,
		rewriteOpts.UpstreamLibraryID,
		rewriteOpts.VirtualLibraryID,
		rewriteOpts.KnownSeriesVID,
		rewriteOpts.KnownSeasonVID,
		fetchQ.Encode(),
	))

	val, err := s.cachedDo(ctx, cacheKey, itemsCacheTTL, func(loadCtx context.Context) (any, error) {
		var res map[string]any
		callAU := target
		start := time.Now()
		callErr := s.callWithAuthRetry(loadCtx, dev, &callAU, ipInfo, func(cc upstream.CallContext) error {
			callQ := cloneQuery(fetchQ)
			if hadUserID && !userScoped && strings.TrimSpace(cc.Account.UpstreamUserID) != "" {
				callQ.Set("UserId", cc.Account.UpstreamUserID)
			}
			var upErr error
			res, upErr = s.upClient.GetItems(loadCtx, cc, userScoped, callQ)
			return upErr
		})
		s.recordPrimaryAPILatency(callAU.Upstream.ID, time.Since(start), callErr)
		if callErr != nil {
			if isPrimary {
				return nil, wrapPrimaryCatalogError(callErr)
			}
			return nil, callErr
		}
		if res == nil {
			res = map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": startIndex}
		}
		if rawItems, ok := res["Items"].([]any); ok {
			if err := s.mapper.RewriteItemsWithOptions(loadCtx, callAU.Upstream.ID, s.serverID, rawItems, rewriteOpts); err != nil {
				return nil, err
			}
			if _, hasTotal := res["TotalRecordCount"]; !hasTotal {
				res["TotalRecordCount"] = len(rawItems)
			}
		}
		if _, hasStart := res["StartIndex"]; !hasStart {
			res["StartIndex"] = startIndex
		}
		userstate.StripUpstreamQueryResult(res)
		return res, nil
	})
	if err != nil {
		return nil, err
	}

	out := cloneMap(val.(map[string]any))
	if !clientAskedMediaSources {
		stripMediaSourcesFromResult(out)
	}
	s.overlayQueryResultUserData(ctx, userID, target.Account.AuthMode, out)
	return out, nil
}

func (s *Service) fetchSingleCatalogItemsByIDs(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	auths []storage.AuthorizedUpstream,
	userScoped bool,
	hadUserID bool,
	sanitizedQ url.Values,
	ids []string,
) (map[string]any, error) {
	startIndex, limit := parsePaginationParams(sanitizedQ)
	sortBy := findQueryValueCI(sanitizedQ, "SortBy")
	sortOrder := strings.ToLower(findQueryValueCI(sanitizedQ, "SortOrder"))
	desc := sortOrder == "descending" || sortOrder == "desc"

	authByUp := make(map[string]storage.AuthorizedUpstream, len(auths))
	for _, au := range auths {
		authByUp[au.Upstream.ID] = au
	}

	type upBatch struct {
		au    storage.AuthorizedUpstream
		upIDs []string
	}
	batchByUp := make(map[string]*upBatch)
	batchOrder := make([]string, 0)
	seenInput := make(map[string]struct{}, len(ids))
	unauthorizedCount := 0

	for _, rawID := range ids {
		vid := strings.TrimSpace(rawID)
		if vid == "" {
			continue
		}
		if _, dup := seenInput[vid]; dup {
			continue
		}
		seenInput[vid] = struct{}{}

		rawMappings, err := s.store.GetItemMappingsByVirtualID(ctx, vid)
		if err != nil {
			return nil, err
		}
		if len(rawMappings) == 0 {
			continue
		}

		resolved := make([]metadata.ResolvedMapping, 0, len(rawMappings))
		for _, mp := range rawMappings {
			au, ok := authByUp[mp.UpstreamID]
			if !ok {
				continue
			}
			if !mappingAllowedByScope(au, mp) {
				continue
			}
			resolved = append(resolved, metadata.ResolvedMapping{
				VirtualItemID:  vid,
				UpstreamItemID: mp.UpstreamItemID,
				Authorized:     au,
				Mapping:        mp,
			})
		}
		if len(resolved) == 0 {
			unauthorizedCount++
			continue
		}

		// Prefer the Primary Catalog copy for consistent catalog metadata; otherwise select
		// the healthiest / highest-priority authorized upstream holding this exclusive item.
		var chosen metadata.ResolvedMapping
		if pmp, ok := findPrimaryMapping(resolved); ok {
			chosen = pmp
		} else {
			chosen = sortMappingsByHealthAndPriority(resolved)[0]
		}

		b, exists := batchByUp[chosen.Authorized.Upstream.ID]
		if !exists {
			b = &upBatch{au: chosen.Authorized}
			batchByUp[chosen.Authorized.Upstream.ID] = b
			batchOrder = append(batchOrder, chosen.Authorized.Upstream.ID)
		}
		b.upIDs = append(b.upIDs, chosen.UpstreamItemID)
	}

	if len(batchOrder) == 0 {
		if unauthorizedCount > 0 {
			return nil, metadata.ErrItemUnauthorized
		}
		return map[string]any{
			"Items":            []any{},
			"TotalRecordCount": 0,
			"StartIndex":       startIndex,
		}, nil
	}

	// Single-upstream fast path preserves upstream StartIndex/Limit directly.
	if len(batchOrder) == 1 {
		b := batchByUp[batchOrder[0]]
		q := cloneQuery(sanitizedQ)
		deleteQueryKeyCI(q, "Ids")
		deleteQueryKeyCI(q, "ParentId")
		q.Set("Ids", strings.Join(b.upIDs, ","))
		return s.fetchCatalogItemsFromUpstream(ctx, userID, dev, ipInfo, b.au, userScoped, hadUserID, q, metadata.RewriteOptions{}, b.au.Upstream.PrimaryCatalog)
	}

	targets := make([]authorizedLibraryTarget, 0, len(batchOrder))
	idsByUp := make(map[string][]string, len(batchOrder))
	for _, upID := range batchOrder {
		b := batchByUp[upID]
		targets = append(targets, authorizedLibraryTarget{AU: b.au})
		idsByUp[upID] = b.upIDs
	}

	perQ := cloneQuery(sanitizedQ)
	deleteQueryKeyCI(perQ, "StartIndex")
	deleteQueryKeyCI(perQ, "Limit")
	deleteQueryKeyCI(perQ, "ParentId")

	results := fanoutTargets(ctx, targets, func(subCtx context.Context, tgt authorizedLibraryTarget) (map[string]any, error) {
		q := cloneQuery(perQ)
		deleteQueryKeyCI(q, "Ids")
		q.Set("Ids", strings.Join(idsByUp[tgt.AU.Upstream.ID], ","))
		return s.fetchCatalogItemsFromUpstream(subCtx, userID, dev, ipInfo, tgt.AU, userScoped, hadUserID, q, metadata.RewriteOptions{}, tgt.AU.Upstream.PrimaryCatalog)
	})

	var (
		successCount int
		firstErr     error
	)
	merged := make([]any, 0, len(ids))
	seenOut := make(map[string]struct{}, len(ids))
	for _, r := range results {
		if r.err != nil {
			if firstErr == nil {
				firstErr = r.err
			}
			continue
		}
		successCount++
		if r.val == nil {
			continue
		}
		rawItems, _ := r.val["Items"].([]any)
		for _, elem := range rawItems {
			if id := extractMergedItemID(elem, "Items"); id != "" {
				if _, dup := seenOut[id]; dup {
					continue
				}
				seenOut[id] = struct{}{}
			}
			merged = append(merged, elem)
		}
	}
	if successCount == 0 {
		return nil, firstErr
	}

	if sortBy != "" {
		sortMergedItems(merged, sortBy, desc)
	}
	paged := sliceAny(merged, startIndex, limit)
	return map[string]any{
		"Items":            paged,
		"TotalRecordCount": len(merged),
		"StartIndex":       startIndex,
	}, nil
}

func (s *Service) resolveCatalogItemMappings(
	ctx context.Context,
	virtualItemID string,
	auths []storage.AuthorizedUpstream,
) ([]metadata.ResolvedMapping, error) {
	mappings, err := s.mapper.ResolveAuthorizedMappings(ctx, virtualItemID, auths)
	if err != nil {
		return nil, err
	}
	filtered := make([]metadata.ResolvedMapping, 0, len(mappings))
	for _, mp := range mappings {
		if !mappingAllowedByScope(mp.Authorized, mp.Mapping) {
			continue
		}
		filtered = append(filtered, mp)
	}
	if len(filtered) == 0 {
		return nil, metadata.ErrItemUnauthorized
	}
	return filtered, nil
}

func mappingAllowedByScope(au storage.AuthorizedUpstream, mp storage.ItemMapping) bool {
	allowed := effectiveAllowedLibraries(au)
	if allowed == nil {
		return true
	}
	upLibID := strings.TrimSpace(mp.UpstreamLibraryID)
	if upLibID != "" {
		_, ok := allowed[upLibID]
		return ok
	}
	if strings.EqualFold(mp.ItemType, "CollectionFolder") ||
		strings.EqualFold(mp.ItemType, "UserView") ||
		strings.EqualFold(mp.ItemType, "Folder") {
		_, ok := allowed[mp.UpstreamItemID]
		return ok
	}
	return true
}

func findPrimaryMapping(mappings []metadata.ResolvedMapping) (metadata.ResolvedMapping, bool) {
	for _, mp := range mappings {
		if mp.Authorized.Upstream.PrimaryCatalog && mp.Authorized.Upstream.Enabled {
			return mp, true
		}
	}
	return metadata.ResolvedMapping{}, false
}

func (s *Service) buildRewriteOptionsForParent(
	ctx context.Context,
	parentVID string,
	mp metadata.ResolvedMapping,
) metadata.RewriteOptions {
	opts := metadata.RewriteOptions{
		UpstreamLibraryID: mp.Mapping.UpstreamLibraryID,
	}
	itemType := strings.TrimSpace(mp.Mapping.ItemType)
	var vi *storage.VirtualItem
	if s.store != nil {
		if loaded, err := s.store.GetVirtualItem(ctx, parentVID); err == nil && loaded != nil {
			vi = loaded
			if itemType == "" {
				itemType = strings.TrimSpace(loaded.ItemType)
			}
		}
	}

	switch strings.ToLower(itemType) {
	case "collectionfolder", "userview":
		// Real Primary Catalog library folder: preserve its Gateway ID as children's ParentId
		// and record its raw upstream library ID in item_mappings.upstream_library_id.
		opts.UpstreamLibraryID = mp.UpstreamItemID
		opts.VirtualLibraryID = parentVID
	case "series":
		opts.KnownSeriesVID = parentVID
	case "season":
		opts.KnownSeasonVID = parentVID
		if vi != nil && vi.SeriesVirtualID != "" {
			opts.KnownSeriesVID = vi.SeriesVirtualID
		}
	}
	return opts
}

func (s *Service) translatePrimaryParentParam(
	ctx context.Context,
	q url.Values,
	primary storage.AuthorizedUpstream,
	auths []storage.AuthorizedUpstream,
) (metadata.RewriteOptions, bool, error) {
	parentID := findQueryValueCI(q, "ParentId")
	if parentID == "" {
		return metadata.RewriteOptions{}, true, nil
	}
	mappings, err := s.resolveCatalogItemMappings(ctx, parentID, auths)
	if err != nil {
		return metadata.RewriteOptions{}, false, err
	}
	for _, mp := range mappings {
		if mp.Authorized.Upstream.ID == primary.Upstream.ID {
			deleteQueryKeyCI(q, "ParentId")
			q.Set("ParentId", mp.UpstreamItemID)
			return s.buildRewriteOptionsForParent(ctx, parentID, mp), true, nil
		}
	}
	return metadata.RewriteOptions{}, false, nil
}

func (s *Service) translatePrimarySingleIDParam(
	ctx context.Context,
	q url.Values,
	paramName string,
	primary storage.AuthorizedUpstream,
	auths []storage.AuthorizedUpstream,
) (matched bool, gatewayID string, err error) {
	rawID := findQueryValueCI(q, paramName)
	if rawID == "" {
		return true, "", nil
	}
	mappings, err := s.resolveCatalogItemMappings(ctx, rawID, auths)
	if err != nil {
		return false, "", err
	}
	for _, mp := range mappings {
		if mp.Authorized.Upstream.ID == primary.Upstream.ID {
			deleteQueryKeyCI(q, paramName)
			q.Set(paramName, mp.UpstreamItemID)
			return true, rawID, nil
		}
	}
	return false, "", nil
}

func (s *Service) resolveSingleCatalogSeriesSeasonTarget(
	ctx context.Context,
	q url.Values,
	auths []storage.AuthorizedUpstream,
) (storage.AuthorizedUpstream, metadata.RewriteOptions, bool, error) {
	seriesVID := findQueryValueCI(q, "SeriesId")
	seasonVID := findQueryValueCI(q, "SeasonId")

	var (
		seriesMaps []metadata.ResolvedMapping
		seasonMaps []metadata.ResolvedMapping
		err        error
	)
	if seriesVID != "" {
		seriesMaps, err = s.resolveCatalogItemMappings(ctx, seriesVID, auths)
		if err != nil {
			return storage.AuthorizedUpstream{}, metadata.RewriteOptions{}, false, err
		}
	}
	if seasonVID != "" {
		seasonMaps, err = s.resolveCatalogItemMappings(ctx, seasonVID, auths)
		if err != nil {
			return storage.AuthorizedUpstream{}, metadata.RewriteOptions{}, false, err
		}
	}

	// Build candidate list intersecting SeriesId and SeasonId when both are supplied.
	var candidates []metadata.ResolvedMapping
	seasonByUp := make(map[string]metadata.ResolvedMapping, len(seasonMaps))
	for _, sm := range seasonMaps {
		seasonByUp[sm.Authorized.Upstream.ID] = sm
	}
	if len(seriesMaps) > 0 && len(seasonMaps) > 0 {
		for _, ser := range seriesMaps {
			if _, ok := seasonByUp[ser.Authorized.Upstream.ID]; ok {
				candidates = append(candidates, ser)
			}
		}
		if len(candidates) == 0 {
			return storage.AuthorizedUpstream{}, metadata.RewriteOptions{}, false, nil
		}
	} else if len(seriesMaps) > 0 {
		candidates = seriesMaps
	} else {
		candidates = seasonMaps
	}

	var chosen metadata.ResolvedMapping
	if pmp, ok := findPrimaryMapping(candidates); ok {
		chosen = pmp
	} else {
		chosen = sortMappingsByHealthAndPriority(candidates)[0]
	}

	opts := metadata.RewriteOptions{
		UpstreamLibraryID: chosen.Mapping.UpstreamLibraryID,
	}
	if seriesVID != "" {
		deleteQueryKeyCI(q, "SeriesId")
		for _, ser := range seriesMaps {
			if ser.Authorized.Upstream.ID == chosen.Authorized.Upstream.ID {
				q.Set("SeriesId", ser.UpstreamItemID)
				break
			}
		}
		opts.KnownSeriesVID = seriesVID
	}
	if seasonVID != "" {
		deleteQueryKeyCI(q, "SeasonId")
		if sm, ok := seasonByUp[chosen.Authorized.Upstream.ID]; ok {
			q.Set("SeasonId", sm.UpstreamItemID)
		}
		opts.KnownSeasonVID = seasonVID
		if opts.KnownSeriesVID == "" && s.store != nil {
			if vi, viErr := s.store.GetVirtualItem(ctx, seasonVID); viErr == nil && vi != nil && vi.SeriesVirtualID != "" {
				opts.KnownSeriesVID = vi.SeriesVirtualID
			}
		}
	}
	return chosen.Authorized, opts, true, nil
}

// translatePrimaryIDListParam translates comma-separated Gateway IDs (GenreIds, PersonIds,
// StudioIds) to Primary Catalog raw upstream IDs via item_mappings. Returns matched=false when
// the filter was provided but none of its IDs map to Primary Catalog.
func (s *Service) translatePrimaryIDListParam(
	ctx context.Context,
	q url.Values,
	paramName string,
	primaryUpstreamID string,
) (bool, error) {
	actualKey, vals, ok := findQueryEntryCI(q, paramName)
	if !ok || len(vals) == 0 {
		return true, nil
	}
	rawIDs := make([]string, 0)
	for _, v := range vals {
		rawIDs = append(rawIDs, splitCSV(v)...)
	}
	if len(rawIDs) == 0 {
		return true, nil
	}

	translated := make([]string, 0, len(rawIDs))
	seen := make(map[string]struct{}, len(rawIDs))
	for _, id := range rawIDs {
		mappings, err := s.store.GetItemMappingsByVirtualID(ctx, id)
		if err != nil {
			return false, err
		}
		if len(mappings) > 0 {
			for _, mp := range mappings {
				if mp.UpstreamID == primaryUpstreamID && strings.TrimSpace(mp.UpstreamItemID) != "" {
					if _, dup := seen[mp.UpstreamItemID]; !dup {
						seen[mp.UpstreamItemID] = struct{}{}
						translated = append(translated, mp.UpstreamItemID)
					}
					break
				}
			}
			continue
		}
		// Never forward an unmapped Relay Gateway ID raw to upstream.
		if !looksLikeGatewayID(id) {
			if _, dup := seen[id]; !dup {
				seen[id] = struct{}{}
				translated = append(translated, id)
			}
		}
	}

	if len(translated) == 0 {
		return false, nil
	}
	q.Del(actualKey)
	q.Set(paramName, strings.Join(translated, ","))
	return true, nil
}

func looksLikeGatewayID(s string) bool {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) == 32 {
		for i := 0; i < len(trimmed); i++ {
			c := trimmed[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return false
			}
		}
		return true
	}
	if len(trimmed) == 36 && trimmed[8] == '-' && trimmed[13] == '-' && trimmed[18] == '-' && trimmed[23] == '-' {
		for i := 0; i < len(trimmed); i++ {
			if i == 8 || i == 13 || i == 18 || i == 23 {
				continue
			}
			c := trimmed[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return false
			}
		}
		return true
	}
	return false
}

func (s *Service) recordPrimaryAPILatency(upstreamID string, elapsed time.Duration, err error) {
	if s == nil || s.store == nil || upstreamID == "" {
		return
	}
	if err == nil {
		recCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		s.store.RecordUpstreamAPILatency(recCtx, upstreamID, int(elapsed.Milliseconds()), true, "", "")
		return
	}
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, device.ErrDeviceBlocked) ||
		errors.Is(err, device.ErrDeviceUnauthorized) {
		return
	}
	cat := upstream.CategoryOf(err)
	if cat == upstream.CategoryNotFound {
		// Upstream responded cleanly with 404 (e.g. unknown genre/person); do not mark degraded/offline.
		recCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		s.store.RecordUpstreamAPILatency(recCtx, upstreamID, int(elapsed.Milliseconds()), true, "", "")
		return
	}
	recCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	s.store.RecordUpstreamAPILatency(recCtx, upstreamID, int(elapsed.Milliseconds()), false, string(cat), err.Error())
}

func wrapPrimaryCatalogError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrPrimaryCatalogUnavailable) || errors.Is(err, ErrPrimaryCatalogOffline) {
		return err
	}
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, upstream.ErrSSRFBlocked) ||
		errors.Is(err, device.ErrDeviceBlocked) ||
		errors.Is(err, device.ErrDeviceUnauthorized) ||
		errors.Is(err, metadata.ErrItemNotFound) ||
		errors.Is(err, metadata.ErrItemUnauthorized) {
		return err
	}
	var ue *upstream.UpstreamError
	if errors.As(err, &ue) && ue != nil {
		if ue.StatusCode == http.StatusServiceUnavailable || ue.StatusCode == 530 || (ue.StatusCode >= 520 && ue.StatusCode <= 526) {
			return fmt.Errorf("%w: %w", ErrPrimaryCatalogOffline, err)
		}
		if ue.StatusCode > 0 {
			return err
		}
	}
	if errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.ENETUNREACH) {
		return fmt.Errorf("%w: %w", ErrPrimaryCatalogOffline, err)
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return fmt.Errorf("%w: %w", ErrPrimaryCatalogOffline, err)
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr != nil && opErr.Op == "dial" && !opErr.Timeout() {
		return fmt.Errorf("%w: %w", ErrPrimaryCatalogOffline, err)
	}
	return err
}
