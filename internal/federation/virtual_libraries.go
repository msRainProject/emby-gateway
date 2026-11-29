package federation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"relay/internal/cache"
	"relay/internal/clientip"
	"relay/internal/metadata"
	"relay/internal/scheduler"
	"relay/internal/storage"
	"relay/internal/upstream"
)

type authorizedLibraryTarget struct {
	AU                storage.AuthorizedUpstream
	UpstreamLibraryID string
}

type targetResult[T any] struct {
	target authorizedLibraryTarget
	val    T
	err    error
}

func userAllowedForVirtualLibrary(vl storage.VirtualLibrary, userID string) bool {
	allowlist := storage.ParseUserIDAllowlist(vl.AllowedUserIDsJSON)
	if len(allowlist) == 0 {
		return true
	}
	for _, id := range allowlist {
		if id == userID {
			return true
		}
	}
	return false
}

func (s *Service) resolveAuthorizedTargetsForVirtualLibrary(
	ctx context.Context,
	userID string,
	vl storage.VirtualLibrary,
	auths []storage.AuthorizedUpstream,
) ([]authorizedLibraryTarget, error) {
	if !vl.Enabled || vl.Hidden || !userAllowedForVirtualLibrary(vl, userID) {
		return nil, nil
	}
	authByUp := make(map[string]storage.AuthorizedUpstream, len(auths))
	for _, au := range auths {
		authByUp[au.Upstream.ID] = au
	}
	mappings, err := s.store.ListLibraryMappings(ctx, vl.ID, "")
	if err != nil {
		return nil, err
	}
	out := make([]authorizedLibraryTarget, 0, len(mappings))
	for _, m := range mappings {
		if m.Status != "mapped" {
			continue
		}
		au, ok := authByUp[m.UpstreamID]
		if !ok {
			continue
		}
		if allowed := effectiveAllowedLibraries(au); allowed != nil {
			if _, permitted := allowed[m.UpstreamLibraryID]; !permitted {
				continue
			}
		}
		out = append(out, authorizedLibraryTarget{
			AU:                au,
			UpstreamLibraryID: m.UpstreamLibraryID,
		})
	}
	return out, nil
}

func (s *Service) resolveAllAuthorizedMappedTargets(
	ctx context.Context,
	userID string,
	auths []storage.AuthorizedUpstream,
) ([]authorizedLibraryTarget, error) {
	vlibs, err := s.store.ListVirtualLibraries(ctx)
	if err != nil {
		return nil, err
	}
	allowedVLibs := make(map[string]struct{}, len(vlibs))
	for _, vl := range vlibs {
		if vl.Enabled && !vl.Hidden && userAllowedForVirtualLibrary(vl, userID) {
			allowedVLibs[vl.ID] = struct{}{}
		}
	}
	authByUp := make(map[string]storage.AuthorizedUpstream, len(auths))
	for _, au := range auths {
		authByUp[au.Upstream.ID] = au
	}

	mappings, err := s.store.ListLibraryMappings(ctx, "", "")
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{}, len(mappings))
	out := make([]authorizedLibraryTarget, 0, len(mappings))
	for _, m := range mappings {
		if m.Status != "mapped" || m.VirtualLibraryID == nil {
			continue
		}
		if _, ok := allowedVLibs[*m.VirtualLibraryID]; !ok {
			continue
		}
		au, ok := authByUp[m.UpstreamID]
		if !ok {
			continue
		}
		if allowed := effectiveAllowedLibraries(au); allowed != nil {
			if _, permitted := allowed[m.UpstreamLibraryID]; !permitted {
				continue
			}
		}
		key := m.UpstreamID + ":" + m.UpstreamLibraryID
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, authorizedLibraryTarget{
			AU:                au,
			UpstreamLibraryID: m.UpstreamLibraryID,
		})
	}
	return out, nil
}

func (s *Service) buildVirtualLibraryDTO(
	ctx context.Context,
	vl storage.VirtualLibrary,
	targets []authorizedLibraryTarget,
	syncByKey map[string]storage.LibrarySyncState,
	dedupCount int,
) map[string]any {
	imageTags := map[string]any{}
	if vl.ImageTagsJSON != "" && vl.ImageTagsJSON != "{}" {
		_ = json.Unmarshal([]byte(vl.ImageTagsJSON), &imageTags)
	}
	// If no explicit custom cover image tag is set on the virtual library, derive a stable
	// Primary tag from a representative indexed item so clients load real artwork via /Items/{vl.ID}/Images/Primary.
	if len(imageTags) == 0 && len(targets) > 0 {
		pairs := targetsToPairs(targets)
		if rep, err := s.store.FindRepresentativeMappingForVirtualLibrary(ctx, pairs); err == nil && rep != nil {
			var repTags map[string]any
			if rep.ImageTagsJSON != "" && rep.ImageTagsJSON != "{}" && json.Unmarshal([]byte(rep.ImageTagsJSON), &repTags) == nil {
				if pTag := stringVal(repTags["Primary"]); pTag != "" {
					imageTags["Primary"] = pTag
				}
			}
		}
	}

	allIndexed := len(targets) > 0
	for _, t := range targets {
		st, ok := syncByKey[t.AU.Upstream.ID+":"+t.UpstreamLibraryID]
		if !ok || st.Status != "completed" {
			allIndexed = false
			break
		}
	}

	dto := map[string]any{
		"Id":             vl.ID,
		"Name":           vl.Name,
		"CollectionType": vl.CollectionType,
		"Type":           "CollectionFolder",
		"IsFolder":       true,
		"ServerId":       s.serverID,
		"ImageTags":      imageTags,
		"UserData": map[string]any{
			"PlaybackPositionTicks": int64(0),
			"PlayCount":             0,
			"IsFavorite":            false,
			"Played":                false,
		},
	}
	// Only report ChildCount when every mapped upstream library is honestly fully indexed.
	if allIndexed {
		dto["ChildCount"] = dedupCount
	}
	return dto
}

func targetsToPairs(targets []authorizedLibraryTarget) []storage.UpstreamLibraryPair {
	pairs := make([]storage.UpstreamLibraryPair, 0, len(targets))
	for _, t := range targets {
		pairs = append(pairs, storage.UpstreamLibraryPair{
			UpstreamID:        t.AU.Upstream.ID,
			UpstreamLibraryID: t.UpstreamLibraryID,
		})
	}
	return pairs
}

func (s *Service) hasDiscoveredLibrariesForAuths(ctx context.Context, auths []storage.AuthorizedUpstream) bool {
	if s.store == nil || len(auths) == 0 {
		return false
	}
	for _, au := range auths {
		if cnt, err := s.store.CountUpstreamLibrariesForUpstream(ctx, au.Upstream.ID); err == nil && cnt > 0 {
			return true
		}
	}
	return false
}

// collapseAuthorizedTargets optimizes home-screen/search fan-out: when 100% of an upstream's
// discovered libraries are authorized and mapped for this user (and no upstream/user library
// allowlist restricts them), it collapses per-library requests into a single upstream request
// (cutting upstream rate-limit load while strictly keeping per-library ParentId scoping whenever
// any library on that upstream is ignored, unmapped, hidden, disabled, or user-restricted).
func (s *Service) collapseAuthorizedTargets(ctx context.Context, targets []authorizedLibraryTarget) []authorizedLibraryTarget {
	if len(targets) <= 1 || s.store == nil {
		return targets
	}
	byUp := make(map[string][]authorizedLibraryTarget)
	upOrder := make([]string, 0)
	for _, t := range targets {
		upID := t.AU.Upstream.ID
		if _, exists := byUp[upID]; !exists {
			upOrder = append(upOrder, upID)
		}
		byUp[upID] = append(byUp[upID], t)
	}
	out := make([]authorizedLibraryTarget, 0, len(targets))
	for _, upID := range upOrder {
		group := byUp[upID]
		au := group[0].AU
		totalDisc, err := s.store.CountUpstreamLibrariesForUpstream(ctx, upID)
		if err == nil && totalDisc > 0 && len(group) == totalDisc && effectiveAllowedLibraries(au) == nil {
			out = append(out, authorizedLibraryTarget{AU: au, UpstreamLibraryID: ""})
		} else {
			out = append(out, group...)
		}
	}
	return out
}

// resolveAuthorizedItemMappings enforces BOTH upstream-level authorization AND library-level /
// Virtual Library access boundaries (allowed_libraries_json, library_scope_json, ignored/unmapped
// libraries, disabled/hidden virtual libraries, and virtual library user allowlists).
func (s *Service) resolveAuthorizedItemMappings(
	ctx context.Context,
	userID string,
	virtualItemID string,
	auths []storage.AuthorizedUpstream,
) ([]metadata.ResolvedMapping, error) {
	mappings, err := s.mapper.ResolveAuthorizedMappings(ctx, virtualItemID, auths)
	if err != nil {
		return nil, err
	}
	if len(mappings) == 0 {
		return nil, metadata.ErrItemNotFound
	}

	vlibs, _ := s.store.ListVirtualLibraries(ctx)
	vlibByID := make(map[string]storage.VirtualLibrary, len(vlibs))
	for _, vl := range vlibs {
		vlibByID[vl.ID] = vl
	}
	libMappings, _ := s.store.ListLibraryMappings(ctx, "", "")
	lmByKey := make(map[string]storage.LibraryMapping, len(libMappings))
	for _, lm := range libMappings {
		lmByKey[lm.UpstreamID+":"+lm.UpstreamLibraryID] = lm
	}

	filtered := make([]metadata.ResolvedMapping, 0, len(mappings))
	for _, mp := range mappings {
		upID := mp.Authorized.Upstream.ID
		upLibID := strings.TrimSpace(mp.Mapping.UpstreamLibraryID)

		// 1. Enforce upstream & per-user allowed_libraries scope.
		if allowed := effectiveAllowedLibraries(mp.Authorized); allowed != nil {
			if upLibID == "" {
				// Empty library ID cannot be proven allowed when an explicit allowlist is configured.
				if strings.EqualFold(mp.Mapping.ItemType, "CollectionFolder") || strings.EqualFold(mp.Mapping.ItemType, "Folder") {
					if _, ok := allowed[mp.UpstreamItemID]; !ok {
						continue
					}
				} else {
					continue
				}
			} else if _, ok := allowed[upLibID]; !ok {
				continue
			}
		}

		// 2. Enforce Virtual Library mapping status, enabled/hidden state, and user allowlist.
		if upLibID != "" {
			if lm, exists := lmByKey[upID+":"+upLibID]; exists {
				if lm.Status != "mapped" || lm.VirtualLibraryID == nil {
					continue
				}
				vl, ok := vlibByID[*lm.VirtualLibraryID]
				if !ok || !vl.Enabled || vl.Hidden || !userAllowedForVirtualLibrary(vl, userID) {
					continue
				}
			} else if upLibExists, _ := s.store.UpstreamLibraryExists(ctx, upID, upLibID); upLibExists {
				// Discovered upstream library that has never been mapped to any Virtual Library.
				continue
			}
		}

		filtered = append(filtered, mp)
	}
	if len(filtered) == 0 {
		return nil, metadata.ErrItemUnauthorized
	}
	return filtered, nil
}

var indexedAllowedQueryParams = map[string]bool{
	"parentid":            true,
	"startindex":          true,
	"limit":               true,
	"sortby":              true,
	"sortorder":           true,
	"recursive":           true,
	"includeitemtypes":    true,
	"excludeitemtypes":    true,
	"searchterm":          true,
	"namestartswith":      true,
	"years":               true,
	"ids":                 true,
	"isfavorite":          true,
	"fields":              true,
	"enableimages":        true,
	"imagetypelimit":      true,
	"enableimagetypes":    true,
	"enableuserdata":      true,
	"enabletotalrecordcount": true,
	"userid":              true,
	"api_key":             true,
	"x-emby-token":        true,
	"x-mediabrowser-token": true,
	"token":               true,
}

var indexedSupportedSortKeys = map[string]bool{
	"":                   true,
	"sortname":           true,
	"name":               true,
	"isfolderorsortname": true,
	"datecreated":        true,
	"premieredate":       true,
	"productionyear":     true,
	"communityrating":    true,
	"runtime":            true,
	"random":             true,
}

func (s *Service) canServeFromLocalIndex(ctx context.Context, targets []authorizedLibraryTarget, query url.Values) bool {
	if len(targets) == 0 || s.store == nil {
		return false
	}
	// Strict query-parameter allowlist: any unsupported filter (Genres, PersonIds, IsPlayed,
	// MinCommunityRating, MediaTypes, IsFolder, etc.) falls through to live fan-out cleanly.
	for k, vals := range query {
		if len(vals) == 0 || strings.TrimSpace(vals[0]) == "" {
			continue
		}
		lk := strings.ToLower(strings.TrimSpace(k))
		if !indexedAllowedQueryParams[lk] {
			return false
		}
	}
	if favVal := findQueryValueCI(query, "IsFavorite"); favVal != "" && !strings.EqualFold(favVal, "true") {
		return false
	}
	// Local index guarantees full coverage of top-level Movie and Series only (never Episode/Season/BoxSet).
	for _, it := range splitCSV(findQueryValueCI(query, "IncludeItemTypes")) {
		lit := strings.ToLower(strings.TrimSpace(it))
		if lit != "movie" && lit != "series" {
			return false
		}
	}
	primarySort := strings.ToLower(strings.TrimSpace(findQueryValueCI(query, "SortBy")))
	if idx := strings.IndexByte(primarySort, ','); idx >= 0 {
		primarySort = strings.TrimSpace(primarySort[:idx])
	}
	if !indexedSupportedSortKeys[primarySort] {
		return false
	}

	states, err := s.store.ListLibrarySyncStates(ctx)
	if err != nil {
		return false
	}
	stateByKey := make(map[string]storage.LibrarySyncState, len(states))
	for _, st := range states {
		stateByKey[st.UpstreamID+":"+st.UpstreamLibraryID] = st
	}
	for _, t := range targets {
		st, ok := stateByKey[t.AU.Upstream.ID+":"+t.UpstreamLibraryID]
		if !ok || st.Status != "completed" {
			return false
		}
	}
	return true
}

func (s *Service) queryFromLocalIndex(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	vl *storage.VirtualLibrary,
	targets []authorizedLibraryTarget,
	query url.Values,
) (map[string]any, error) {
	// Verify per-device authorization and multi-account library visibility before serving local index.
	authorizedTargets := make([]authorizedLibraryTarget, 0, len(targets))
	visibleCache := make(map[string]map[string]struct{})
	var firstDevErr error
	for _, t := range targets {
		au := t.AU
		if err := s.ensureDeviceAllowed(ctx, dev, &au); err != nil {
			if firstDevErr == nil {
				firstDevErr = err
			}
			continue
		}
		// If an upstream has multiple configured upstream accounts, intersect with this caller's
		// account-visible library list so Account B cannot read Account A's private indexed libraries.
		upID := au.Upstream.ID
		visSet, checked := visibleCache[upID]
		if !checked {
			accs, accErr := s.store.ListUpstreamAccounts(ctx, upID)
			if accErr == nil && len(accs) > 1 {
				if visIDs, visErr := s.discoverUpstreamViewsCached(ctx, userID, dev, ipInfo, au); visErr == nil {
					visSet = make(map[string]struct{}, len(visIDs))
					for _, id := range visIDs {
						visSet[id] = struct{}{}
					}
				} else {
					// Fail closed on multi-account upstream when caller visibility cannot be verified.
					visSet = make(map[string]struct{})
				}
			}
			visibleCache[upID] = visSet
		}
		if visSet != nil {
			if _, ok := visSet[t.UpstreamLibraryID]; !ok {
				continue
			}
		}
		authorizedTargets = append(authorizedTargets, t)
	}
	if len(authorizedTargets) == 0 {
		if firstDevErr != nil {
			return nil, firstDevErr
		}
		startIndex, _ := parsePaginationParams(query)
		return map[string]any{
			"Items":            []any{},
			"TotalRecordCount": 0,
			"StartIndex":       startIndex,
		}, nil
	}
	targets = authorizedTargets

	startIndex, limit := parsePaginationParams(query)
	sortBy := findQueryValueCI(query, "SortBy")
	sortOrder := strings.ToLower(findQueryValueCI(query, "SortOrder"))
	desc := sortOrder == "descending" || sortOrder == "desc"

	itemTypes := splitCSV(findQueryValueCI(query, "IncludeItemTypes"))
	excludeTypes := splitCSV(findQueryValueCI(query, "ExcludeItemTypes"))
	if len(itemTypes) == 0 {
		// Default top-level browsing returns Movies and/or Series (never loose Seasons/Episodes or raw Folders).
		if vl != nil {
			switch strings.ToLower(vl.CollectionType) {
			case "movies":
				itemTypes = []string{"Movie"}
			case "tvshows":
				itemTypes = []string{"Series"}
			default:
				itemTypes = []string{"Movie", "Series"}
			}
		} else {
			itemTypes = []string{"Movie", "Series"}
		}
	}

	var years []int
	for _, rawY := range splitCSV(findQueryValueCI(query, "Years")) {
		if y, err := strconv.Atoi(rawY); err == nil && y > 0 {
			years = append(years, y)
		}
	}

	isFavOnly := strings.EqualFold(findQueryValueCI(query, "IsFavorite"), "true")
	parentVLibID := ""
	if vl != nil {
		parentVLibID = vl.ID
	}

	res, err := s.store.QueryIndexedVirtualItems(ctx, storage.IndexedQueryParams{
		AllowedPairs:   targetsToPairs(targets),
		ItemTypes:      itemTypes,
		ExcludeTypes:   excludeTypes,
		UserID:         userID,
		IsFavoriteOnly: isFavOnly,
		SearchTerm:     findQueryValueCI(query, "SearchTerm"),
		NameStartsWith: findQueryValueCI(query, "NameStartsWith"),
		Years:          years,
		VirtualIDs:     splitCSV(findQueryValueCI(query, "Ids")),
		SortBy:         sortBy,
		SortDescending: desc,
		StartIndex:     startIndex,
		Limit:          limit,
	})
	if err != nil {
		return nil, err
	}

	items := make([]any, 0, len(res.Items))
	for _, vi := range res.Items {
		dto := metadata.BuildBaseItemDTO(vi, s.serverID, parentVLibID)
		s.overlayItemUserData(ctx, userID, "authorized_shared", dto)
		items = append(items, dto)
	}

	return map[string]any{
		"Items":            items,
		"TotalRecordCount": res.TotalRecordCount,
		"StartIndex":       startIndex,
	}, nil
}

func fanoutTargets[T any](
	ctx context.Context,
	targets []authorizedLibraryTarget,
	fn func(subCtx context.Context, target authorizedLibraryTarget) (T, error),
) []targetResult[T] {
	results := make([]targetResult[T], len(targets))
	if len(targets) == 0 {
		return results
	}
	conc := maxFanoutConcurrency
	if len(targets) < conc {
		conc = len(targets)
	}
	sem := make(chan struct{}, conc)
	var wg sync.WaitGroup
	for i, t := range targets {
		results[i].target = t
		wg.Add(1)
		go func(idx int, tgt authorizedLibraryTarget) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				results[idx].err = ctx.Err()
				return
			}
			defer func() { <-sem }()

			subCtx, cancel := context.WithTimeout(ctx, fanoutTimeoutForUpstream(tgt.AU.Upstream))
			defer cancel()

			val, err := fn(subCtx, tgt)
			results[idx].val = val
			results[idx].err = err
		}(i, t)
	}
	wg.Wait()
	return results
}

func (s *Service) queryTargetsLive(
	ctx context.Context,
	opName string,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	virtualLibraryID string,
	targets []authorizedLibraryTarget,
	userScoped bool,
	rawQuery url.Values,
) (map[string]any, error) {
	if len(targets) == 0 {
		startIndex, _ := parsePaginationParams(rawQuery)
		return map[string]any{
			"Items":            []any{},
			"TotalRecordCount": 0,
			"StartIndex":       startIndex,
		}, nil
	}

	sanitizedQ, hadUserID := sanitizeForwardQuery(rawQuery)
	startIndex, limit := parsePaginationParams(sanitizedQ)
	sortBy := findQueryValueCI(sanitizedQ, "SortBy")
	sortOrder := strings.ToLower(findQueryValueCI(sanitizedQ, "SortOrder"))
	desc := sortOrder == "descending" || sortOrder == "desc"

	// Translate any virtual SeriesId / SeasonId / Ids filters per target upstream so Relay virtual
	// IDs are never forwarded raw to upstream servers.
	hasIDFilters := findQueryValueCI(sanitizedQ, "Ids") != "" ||
		findQueryValueCI(sanitizedQ, "SeriesId") != "" ||
		findQueryValueCI(sanitizedQ, "SeasonId") != ""

	translateTargetQuery := func(tgt authorizedLibraryTarget, base url.Values) (url.Values, bool, error) {
		q := cloneQuery(base)
		deleteQueryKeyCI(q, "ParentId")
		if tgt.UpstreamLibraryID != "" {
			q.Set("ParentId", tgt.UpstreamLibraryID)
		}
		if !hasIDFilters {
			return q, true, nil
		}
		pool := []storage.AuthorizedUpstream{tgt.AU}
		for _, key := range []string{"SeriesId", "SeasonId"} {
			if rawVal := findQueryValueCI(q, key); rawVal != "" {
				mps, err := s.resolveAuthorizedItemMappings(ctx, userID, rawVal, pool)
				if err != nil {
					return nil, false, nil
				}
				deleteQueryKeyCI(q, key)
				q.Set(key, mps[0].UpstreamItemID)
			}
		}
		if rawIDs := findQueryValueCI(q, "Ids"); rawIDs != "" {
			upIDs := make([]string, 0)
			for _, vid := range splitCSV(rawIDs) {
				if mps, err := s.resolveAuthorizedItemMappings(ctx, userID, vid, pool); err == nil && len(mps) > 0 {
					upIDs = append(upIDs, mps[0].UpstreamItemID)
				}
			}
			if len(upIDs) == 0 {
				return nil, false, nil
			}
			deleteQueryKeyCI(q, "Ids")
			q.Set("Ids", strings.Join(upIDs, ","))
		}
		return q, true, nil
	}

	// Single-target fast path: forward StartIndex & Limit directly so single-library virtual
	// libraries support unlimited live pagination past 500 items without prefix truncation!
	if len(targets) == 1 {
		q, ok, err := translateTargetQuery(targets[0], sanitizedQ)
		if err != nil {
			return nil, err
		}
		if !ok {
			return map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": startIndex}, nil
		}
		ensureFieldsInQuery(q, "ProviderIds", "OriginalTitle", "DateCreated", "PremiereDate", "SortName", "CommunityRating", "Overview")
		res, err := s.fetchItemsForTarget(ctx, userID, dev, ipInfo, targets[0].AU, targets[0].UpstreamLibraryID, virtualLibraryID, userScoped, hadUserID, q)
		if err != nil {
			return nil, err
		}
		if _, hasStart := res["StartIndex"]; !hasStart {
			res["StartIndex"] = startIndex
		}
		return res, nil
	}

	// Ensure ProviderIds & sorting metadata are requested from upstreams for accurate cross-upstream dedup and global sort.
	perTargetQ := buildFanoutPageQuery(sanitizedQ, startIndex, limit)
	ensureFieldsInQuery(perTargetQ, "ProviderIds", "OriginalTitle", "DateCreated", "PremiereDate", "SortName", "CommunityRating", "Overview")

	type activeTarget struct {
		tgt authorizedLibraryTarget
		q   url.Values
	}
	active := make([]activeTarget, 0, len(targets))
	for _, tgt := range targets {
		q, ok, err := translateTargetQuery(tgt, perTargetQ)
		if err != nil {
			return nil, err
		}
		if ok {
			active = append(active, activeTarget{tgt: tgt, q: q})
		}
	}
	if len(active) == 0 {
		return map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": startIndex}, nil
	}

	activeTargets := make([]authorizedLibraryTarget, len(active))
	qByKey := make(map[string]url.Values, len(active))
	for i, a := range active {
		activeTargets[i] = a.tgt
		qByKey[a.tgt.AU.Upstream.ID+":"+a.tgt.UpstreamLibraryID] = a.q
	}

	results := fanoutTargets(ctx, activeTargets, func(subCtx context.Context, tgt authorizedLibraryTarget) (map[string]any, error) {
		q := cloneQuery(qByKey[tgt.AU.Upstream.ID+":"+tgt.UpstreamLibraryID])
		return s.fetchItemsForTarget(subCtx, userID, dev, ipInfo, tgt.AU, tgt.UpstreamLibraryID, virtualLibraryID, userScoped, hadUserID, q)
	})

	var (
		successCount int
		firstErr     error
		truncated    bool
		rawTotalSum  int
		dupCount     int
	)
	merged := make([]any, 0)
	seenIDs := make(map[string]struct{})

	for _, r := range results {
		if r.err != nil {
			if firstErr == nil {
				firstErr = r.err
			}
			s.logger.Warn("virtual library fanout partial failure",
				"op", opName,
				"user_id", userID,
				"virtual_library_id", virtualLibraryID,
				"upstream_id", r.target.AU.Upstream.ID,
				"upstream_library_id", r.target.UpstreamLibraryID,
				"err", r.err,
			)
			continue
		}
		successCount++
		if r.val == nil {
			continue
		}
		rawItems, _ := r.val["Items"].([]any)
		upTotal := intVal(r.val["TotalRecordCount"])
		if upTotal > len(rawItems) {
			truncated = true
		}
		if upTotal < len(rawItems) {
			upTotal = len(rawItems)
		}
		rawTotalSum += upTotal

		for _, elem := range rawItems {
			id := extractMergedItemID(elem, "Items")
			if id != "" {
				if _, dup := seenIDs[id]; dup {
					dupCount++
					continue
				}
				seenIDs[id] = struct{}{}
			}
			merged = append(merged, elem)
		}
	}

	if successCount == 0 {
		if firstErr != nil {
			return nil, firstErr
		}
		return nil, ErrNoAuthorizedUpstream
	}

	// Global sort across merged deduplicated items before slicing the requested global page.
	if len(targets) > 1 || sortBy != "" {
		sortMergedItems(merged, sortBy, desc)
	}

	totalCount := len(merged)
	if truncated {
		est := rawTotalSum - dupCount
		if est > totalCount {
			totalCount = est
		}
	}

	paged := sliceAny(merged, startIndex, limit)
	return map[string]any{
		"Items":            paged,
		"TotalRecordCount": totalCount,
		"StartIndex":       startIndex,
	}, nil
}

func (s *Service) fetchItemsForTarget(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	au storage.AuthorizedUpstream,
	upstreamLibraryID string,
	virtualLibraryID string,
	userScoped bool,
	hadUserID bool,
	upstreamQuery url.Values,
) (map[string]any, error) {
	if err := s.ensureDeviceAllowed(ctx, dev, &au); err != nil {
		return nil, err
	}

	cacheKey := cache.BuildUserKey(userID, "vlib_items", fmt.Sprintf("%s:%s:%s:%s:%t:%t:%s",
		au.Upstream.ID, au.Account.ID, upstreamLibraryID, virtualLibraryID, userScoped, hadUserID, upstreamQuery.Encode()))
	val, err := s.cachedDo(ctx, cacheKey, itemsCacheTTL, func(loadCtx context.Context) (any, error) {
		var res map[string]any
		callAU := au
		if err := s.callWithAuthRetry(loadCtx, dev, &callAU, ipInfo, func(cc upstream.CallContext) error {
			q := cloneQuery(upstreamQuery)
			if hadUserID && !userScoped && strings.TrimSpace(cc.Account.UpstreamUserID) != "" {
				q.Set("UserId", cc.Account.UpstreamUserID)
			}
			var callErr error
			res, callErr = s.upClient.GetItems(loadCtx, cc, userScoped, q)
			return callErr
		}); err != nil {
			return nil, err
		}
		if res == nil {
			res = map[string]any{"Items": []any{}, "TotalRecordCount": 0}
		}
		if err := s.mapper.RewriteQueryResultWithOptions(loadCtx, callAU.Upstream.ID, s.serverID, res, metadata.RewriteOptions{
			UpstreamLibraryID: upstreamLibraryID,
			VirtualLibraryID:  virtualLibraryID,
		}); err != nil {
			return nil, err
		}
		return res, nil
	})
	if err != nil {
		return nil, err
	}
	out := cloneMap(val.(map[string]any))
	s.overlayQueryResultUserData(ctx, userID, au.Account.AuthMode, out)
	return out, nil
}

func (s *Service) fetchItemsByVirtualIDs(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	auths []storage.AuthorizedUpstream,
	ids []string,
	rawQuery url.Values,
) (map[string]any, error) {
	items := make([]any, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, vid := range ids {
		if _, dup := seen[vid]; dup {
			continue
		}
		seen[vid] = struct{}{}
		item, err := s.GetItem(ctx, userID, dev, ipInfo, vid, rawQuery)
		if err != nil {
			if errors.Is(err, metadata.ErrItemNotFound) || errors.Is(err, metadata.ErrItemUnauthorized) {
				continue
			}
			s.logger.Warn("fetch item by virtual id failed", "user_id", userID, "virtual_id", vid, "err", err)
			continue
		}
		if item != nil {
			items = append(items, item)
		}
	}
	startIndex, limit := parsePaginationParams(rawQuery)
	sortBy := findQueryValueCI(rawQuery, "SortBy")
	sortOrder := strings.ToLower(findQueryValueCI(rawQuery, "SortOrder"))
	desc := sortOrder == "descending" || sortOrder == "desc"
	if sortBy != "" {
		sortMergedItems(items, sortBy, desc)
	}
	paged := sliceAny(items, startIndex, limit)
	return map[string]any{
		"Items":            paged,
		"TotalRecordCount": len(items),
		"StartIndex":       startIndex,
	}, nil
}

const (
	altMediaProbeSuccessTTL = 5 * time.Minute
	altMediaProbeErrorTTL   = 45 * time.Second
	altMediaProbeConc       = 4
	altMediaProbeGetItemCap = 3500 * time.Millisecond
	altMediaProbePlayCap    = 2500 * time.Millisecond
)

type altProbeCacheEntry struct {
	failed     bool
	streamsByMS map[string][]any // virtualMediaSourceID -> sanitized MediaStreams slice
}

// evaluateItemMappingsForScheduler evaluates live scheduler constraints (active playback sessions,
// device authorization, upstream health/latency, and known quality specs) across all authorized
// upstream mappings for virtualItemID, returning mappings ordered with the auto-primary first.
func (s *Service) evaluateItemMappingsForScheduler(
	ctx context.Context,
	dev *storage.Device,
	virtualItemID string,
	mappings []metadata.ResolvedMapping,
) ([]metadata.ResolvedMapping, map[string]scheduler.Evaluation) {
	if len(mappings) <= 1 || s.store == nil {
		return sortMappingsByHealthAndPriority(mappings), nil
	}

	activeSessions, _ := s.store.ListPlaybackSessions(ctx, true, "", 0)
	upActive := make(map[string]int, len(activeSessions))
	accActive := make(map[string]int, len(activeSessions))
	for _, ps := range activeSessions {
		upActive[ps.UpstreamID]++
		accActive[ps.UpstreamAccountID]++
	}

	devAuthByAcc := make(map[string]*storage.DeviceAuthorization)
	if dev != nil && strings.TrimSpace(dev.ID) != "" {
		if devAuths, err := s.store.ListDeviceAuthorizations(ctx, dev.ID); err == nil {
			for i := range devAuths {
				da := devAuths[i]
				devAuthByAcc[da.UpstreamAccountID] = &da
			}
		}
	}

	storedSources, _ := s.store.ListMediaSourcesByVirtualItemID(ctx, virtualItemID)
	bestBitrateByUp := make(map[string]int64)
	bestHeightByUp := make(map[string]int)
	for _, ms := range storedSources {
		if ms.Bitrate > bestBitrateByUp[ms.UpstreamID] {
			bestBitrateByUp[ms.UpstreamID] = ms.Bitrate
		}
		if ms.Height > bestHeightByUp[ms.UpstreamID] {
			bestHeightByUp[ms.UpstreamID] = ms.Height
		}
	}

	now := time.Now().UTC()
	candidates := make([]scheduler.Candidate, 0, len(mappings))
	globalTransportMode := s.globalTransportDefaultMode(ctx)
	for _, mp := range mappings {
		dirElig, dirStatus := upstreamDirectRedirectHint(mp.Authorized.Upstream, globalTransportMode, now)
		candidates = append(candidates, scheduler.Candidate{
			Authorized:             mp.Authorized,
			UpstreamItemID:         mp.UpstreamItemID,
			DeviceAuth:             devAuthByAcc[mp.Authorized.Account.ID],
			ActiveUpstreamSessions: upActive[mp.Authorized.Upstream.ID],
			ActiveAccountSessions:  accActive[mp.Authorized.Account.ID],
			Bitrate:                bestBitrateByUp[mp.Authorized.Upstream.ID],
			Height:                 bestHeightByUp[mp.Authorized.Upstream.ID],
			DirectRedirectEligible: dirElig,
			DirectRedirectStatus:   dirStatus,
		})
	}

	dec, _ := scheduler.Select(scheduler.Policy{Mode: scheduler.ModeAuto}, candidates)
	evalByUp := make(map[string]scheduler.Evaluation, len(dec.Evaluations))
	for _, ev := range dec.Evaluations {
		evalByUp[ev.UpstreamID] = ev
	}
	selectedUp := ""
	if dec.Selected != nil {
		selectedUp = dec.Selected.Authorized.Upstream.ID
	}

	ordered := make([]metadata.ResolvedMapping, len(mappings))
	copy(ordered, mappings)
	sort.SliceStable(ordered, func(i, j int) bool {
		ui, uj := ordered[i].Authorized.Upstream, ordered[j].Authorized.Upstream
		if ui.ID == selectedUp && uj.ID != selectedUp {
			return true
		}
		if uj.ID == selectedUp && ui.ID != selectedUp {
			return false
		}
		ei, okI := evalByUp[ui.ID]
		ej, okJ := evalByUp[uj.ID]
		if okI && okJ {
			if ei.Eligible != ej.Eligible {
				return ei.Eligible
			}
			if ei.Eligible && ei.Score != ej.Score {
				return ei.Score > ej.Score
			}
		}
		hi := upstreamHealthRank(ordered[i].Authorized.Health.Status)
		hj := upstreamHealthRank(ordered[j].Authorized.Health.Status)
		if hi != hj {
			return hi < hj
		}
		if ui.Priority != uj.Priority {
			return ui.Priority < uj.Priority
		}
		return ui.ID < uj.ID
	})
	return ordered, evalByUp
}

func (s *Service) globalTransportDefaultMode(ctx context.Context) string {
	if s == nil || s.store == nil {
		return "auto"
	}
	raw, err := s.store.GetSetting(ctx, "transport_default_mode")
	if err != nil {
		return "auto"
	}
	var mode string
	if json.Unmarshal([]byte(raw), &mode) == nil {
		mode = strings.ToLower(strings.TrimSpace(mode))
		if mode == "auto" || mode == "redirect" || mode == "proxy" {
			return mode
		}
	}
	return "auto"
}

func upstreamDirectRedirectHint(up storage.Upstream, globalDefaultMode string, now time.Time) (bool, string) {
	if !up.AllowDirectRedirect || up.DirectIPBound {
		return false, ""
	}
	effMode := strings.ToLower(strings.TrimSpace(up.TransportMode))
	if effMode == "" || effMode == "inherit" {
		effMode = strings.ToLower(strings.TrimSpace(globalDefaultMode))
	}
	if effMode == "proxy" {
		return false, ""
	}
	st := strings.ToLower(strings.TrimSpace(up.DirectRedirectStatus))
	if st != "supported" && st != "conditional" {
		return false, ""
	}
	if up.DirectCheckExpiresAt == nil || !up.DirectCheckExpiresAt.After(now) {
		return false, ""
	}
	return true, st
}

func cloneAnySlice(src []any) []any {
	if len(src) == 0 {
		return nil
	}
	out := make([]any, len(src))
	for i, v := range src {
		switch tv := v.(type) {
		case map[string]any:
			out[i] = cloneMap(tv)
		case []any:
			out[i] = cloneAnySlice(tv)
		default:
			out[i] = v
		}
	}
	return out
}

// probeAlternateMediaSources concurrently probes read-only GetItem(..., Fields=MediaSources) on
// other authorized upstreams that also hold virtualItemID whenever SQLite lacks MediaSource rows
// for them, persisting sanitized MediaSourceRecords and caching sanitized MediaStreams briefly.
func (s *Service) probeAlternateMediaSources(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	virtualItemID string,
	skipUpstreamID string,
	authMappings []metadata.ResolvedMapping,
	budget time.Duration,
) map[string][]any {
	streamsByMS := make(map[string][]any)
	if len(authMappings) <= 1 || s.store == nil || s.upClient == nil || virtualItemID == "" {
		return streamsByMS
	}

	stored, _ := s.store.ListMediaSourcesByVirtualItemID(ctx, virtualItemID)
	haveByUp := make(map[string]bool, len(stored))
	for _, rec := range stored {
		haveByUp[rec.UpstreamID] = true
	}

	toProbe := make([]metadata.ResolvedMapping, 0, len(authMappings))
	for _, mp := range authMappings {
		au := mp.Authorized
		if au.Upstream.ID == skipUpstreamID {
			continue
		}
		if !au.Upstream.Enabled || !au.Account.Enabled || au.Account.Status == "disabled" ||
			!au.Permission.Enabled || !au.Permission.CanPlayback ||
			au.Health.Status == "offline" {
			continue
		}
		cacheKey := cache.BuildUserKey(userID, "alt_ms_probe", fmt.Sprintf("%s:%s:%s", au.Upstream.ID, au.Account.ID, virtualItemID))
		if s.cacheStore != nil {
			if raw, ok := s.cacheStore.Get(cacheKey); ok {
				if entry, ok := raw.(altProbeCacheEntry); ok {
					for msid, st := range entry.streamsByMS {
						streamsByMS[msid] = cloneAnySlice(st)
					}
					if entry.failed || haveByUp[au.Upstream.ID] {
						continue
					}
				}
			}
		}
		if haveByUp[au.Upstream.ID] {
			continue
		}
		toProbe = append(toProbe, mp)
	}
	if len(toProbe) == 0 {
		return streamsByMS
	}

	if budget <= 0 {
		budget = altMediaProbeGetItemCap
	}
	// Enforce an overall end-to-end probe deadline before queueing workers so total latency
	// never scales linearly with ceil(N/4) * budget.
	fanCtx, fanCancel := context.WithTimeout(ctx, budget)
	defer fanCancel()

	conc := altMediaProbeConc
	if len(toProbe) < conc {
		conc = len(toProbe)
	}
	sem := make(chan struct{}, conc)
	var (
		wg sync.WaitGroup
		mu sync.Mutex
	)
	for _, mp := range toProbe {
		wg.Add(1)
		go func(m metadata.ResolvedMapping) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-fanCtx.Done():
				return
			}
			defer func() { <-sem }()

			au := m.Authorized
			tmo := fanoutTimeoutForUpstream(au.Upstream)
			if budget < tmo {
				tmo = budget
			}
			subCtx, cancel := context.WithTimeout(fanCtx, tmo)
			defer cancel()

			if dev != nil {
				if err := s.ensureDeviceAllowed(subCtx, dev, &au); err != nil {
					return
				}
			}
			cacheKey := cache.BuildUserKey(userID, "alt_ms_probe", fmt.Sprintf("%s:%s:%s", au.Upstream.ID, au.Account.ID, virtualItemID))
			var itemMap map[string]any
			callAU := au
			err := s.callWithAuthRetry(subCtx, dev, &callAU, ipInfo, func(cc upstream.CallContext) error {
				var callErr error
				itemMap, callErr = s.upClient.GetItem(subCtx, cc, m.UpstreamItemID, url.Values{"Fields": {"MediaSources"}})
				return callErr
			})
			if err != nil || itemMap == nil {
				if s.cacheStore != nil {
					s.cacheStore.Set(cacheKey, altProbeCacheEntry{failed: true}, altMediaProbeErrorTTL)
				}
				return
			}

			rawMSList, _ := itemMap["MediaSources"].([]any)
			localStreams := make(map[string][]any, len(rawMSList))
			for _, elem := range rawMSList {
				msMap, ok := elem.(map[string]any)
				if !ok || msMap == nil {
					continue
				}
				rec, rwErr := s.mapper.RewriteMediaSource(subCtx, virtualItemID, callAU.Upstream.ID, m.UpstreamItemID, msMap)
				if rwErr != nil || rec == nil {
					continue
				}
				if msStreams, ok := msMap["MediaStreams"].([]any); ok && len(msStreams) > 0 {
					localStreams[rec.ID] = cloneAnySlice(msStreams)
				}
			}
			if s.cacheStore != nil {
				s.cacheStore.Set(cacheKey, altProbeCacheEntry{streamsByMS: localStreams}, altMediaProbeSuccessTTL)
			}
			if len(localStreams) > 0 {
				mu.Lock()
				for msid, st := range localStreams {
					streamsByMS[msid] = cloneAnySlice(st)
				}
				mu.Unlock()
			}
		}(mp)
	}
	wg.Wait()
	return streamsByMS
}

// isPlayableItemType reports whether an Emby item DTO represents a playable media item that
// carries MediaSources (Movie, Episode, Video, MusicVideo).
func isPlayableItemType(itemType string) bool {
	switch strings.ToLower(strings.TrimSpace(itemType)) {
	case "movie", "episode", "video", "musicvideo":
		return true
	default:
		return false
	}
}

// appendAlternateMediaSources enriches a GetItem or PlaybackInfo response with sanitized
// MediaSources from other authorized upstreams that also hold the same deduplicated
// virtualItemID, ordered by live scheduler ranking and strictly enforcing library boundaries.
func (s *Service) appendAlternateMediaSources(
	ctx context.Context,
	userID string,
	virtualItemID string,
	chosenUpstreamID string,
	auths []storage.AuthorizedUpstream,
	evalByUp map[string]scheduler.Evaluation,
	cachedStreams map[string][]any,
	prefix string,
	pbResp map[string]any,
	seenMSIDs map[string]struct{},
) {
	if s.store == nil || pbResp == nil {
		return
	}
	storedSources, err := s.store.ListMediaSourcesByVirtualItemID(ctx, virtualItemID)
	if err != nil || len(storedSources) == 0 {
		return
	}
	authMappings, err := s.resolveAuthorizedItemMappings(ctx, userID, virtualItemID, auths)
	if err != nil || len(authMappings) == 0 {
		return
	}
	// Authorize strictly by complete (upstream_id, upstream_item_id) mapping so a denied
	// library copy on the same upstream is never leaked through another allowed copy.
	authByPair := make(map[string]storage.AuthorizedUpstream, len(authMappings))
	for _, mp := range authMappings {
		au := mp.Authorized
		if au.Permission.Enabled && au.Permission.CanPlayback &&
			au.Upstream.Enabled && au.Account.Enabled && au.Account.Status != "disabled" &&
			au.Health.Status != "offline" {
			authByPair[au.Upstream.ID+":"+mp.UpstreamItemID] = au
		}
	}

	type altCandidate struct {
		rec       storage.MediaSourceRecord
		au        storage.AuthorizedUpstream
		eligible  bool
		quotaFull bool
		score     float64
	}
	alts := make([]altCandidate, 0, len(storedSources))
	for _, rec := range storedSources {
		if rec.UpstreamID == chosenUpstreamID {
			continue
		}
		if _, dup := seenMSIDs[rec.ID]; dup {
			continue
		}
		au, ok := authByPair[rec.UpstreamID+":"+rec.UpstreamItemID]
		if !ok {
			continue
		}
		eligible := true
		quotaFull := false
		score := 0.0
		if evalByUp != nil {
			if ev, hasEv := evalByUp[rec.UpstreamID]; hasEv {
				eligible = ev.Eligible
				score = ev.Score
				if !ev.Eligible {
					if strings.Contains(strings.ToLower(ev.ExcludedReason), "quota full") {
						quotaFull = true
					} else {
						// Skip offline / disabled / auth-failed / unauthorized upstreams from client dropdown.
						continue
					}
				}
			}
		}
		seenMSIDs[rec.ID] = struct{}{}
		alts = append(alts, altCandidate{
			rec:       rec,
			au:        au,
			eligible:  eligible,
			quotaFull: quotaFull,
			score:     score,
		})
	}
	if len(alts) == 0 {
		return
	}

	sort.SliceStable(alts, func(i, j int) bool {
		if alts[i].eligible != alts[j].eligible {
			return alts[i].eligible
		}
		if alts[i].score != alts[j].score {
			return alts[i].score > alts[j].score
		}
		if alts[i].rec.Height != alts[j].rec.Height {
			return alts[i].rec.Height > alts[j].rec.Height
		}
		if alts[i].rec.Bitrate != alts[j].rec.Bitrate {
			return alts[i].rec.Bitrate > alts[j].rec.Bitrate
		}
		if alts[i].au.Upstream.Priority != alts[j].au.Upstream.Priority {
			return alts[i].au.Upstream.Priority < alts[j].au.Upstream.Priority
		}
		return alts[i].rec.ID < alts[j].rec.ID
	})

	rawSources, _ := pbResp["MediaSources"].([]any)
	for _, cand := range alts {
		rec := cand.rec
		au := cand.au
		streamSegment := "stream"
		if cont := sanitizeContainer(rec.Container); cont != "" {
			streamSegment = "stream." + cont
		}
		altURL := fmt.Sprintf("%s/Videos/%s/%s?Static=true&MediaSourceId=%s",
			prefix,
			url.PathEscape(virtualItemID),
			streamSegment,
			url.QueryEscape(rec.ID),
		)
		statusSuffix := ""
		if cand.quotaFull {
			statusSuffix = "Quota Full"
		}
		altDTO := map[string]any{
			"Id":                   rec.ID,
			"ItemId":               virtualItemID,
			"Name":                 metadata.FormatMediaSourceDisplayName(au.Upstream.Name, rec, statusSuffix),
			"Protocol":             "Http",
			"Container":            rec.Container,
			"Bitrate":              rec.Bitrate,
			"Size":                 rec.SizeBytes,
			"SupportsDirectPlay":   false,
			"SupportsDirectStream": true,
			"SupportsTranscoding":  false,
			"DirectStreamUrl":      altURL,
		}
		if cachedStreams != nil {
			if st, ok := cachedStreams[rec.ID]; ok && len(st) > 0 {
				altDTO["MediaStreams"] = cloneAnySlice(st)
				metadata.SanitizeMediaSource(altDTO, prefix, virtualItemID, rec.ID)
				altDTO["DirectStreamUrl"] = altURL
			}
		}
		rawSources = append(rawSources, altDTO)
	}
	pbResp["MediaSources"] = rawSources
}

func sortMergedItems(items []any, sortBy string, desc bool) {
	if len(items) <= 1 {
		return
	}
	primary := strings.ToLower(strings.TrimSpace(sortBy))
	if idx := strings.IndexByte(primary, ','); idx >= 0 {
		primary = strings.TrimSpace(primary[:idx])
	}
	if primary == "random" {
		rand.Shuffle(len(items), func(i, j int) {
			items[i], items[j] = items[j], items[i]
		})
		return
	}

	sort.SliceStable(items, func(i, j int) bool {
		mi, _ := items[i].(map[string]any)
		mj, _ := items[j].(map[string]any)
		cmp := comparePrimaryEmbyField(mi, mj, primary)
		if cmp != 0 {
			if desc {
				return cmp > 0
			}
			return cmp < 0
		}
		// Secondary fallback (SortName/Name) and tie-breaker (Id) are ALWAYS ascending,
		// matching buildIndexedOrderBy in SQLite for live/indexed pagination parity.
		if primary != "" && primary != "sortname" && primary != "name" && primary != "isfolderorsortname" {
			na := strings.ToLower(firstNonEmptyStr(stringVal(mi["SortName"]), stringVal(mi["Name"])))
			nb := strings.ToLower(firstNonEmptyStr(stringVal(mj["SortName"]), stringVal(mj["Name"])))
			if na != nb {
				return na < nb
			}
		}
		return strings.Compare(stringVal(mi["Id"]), stringVal(mj["Id"])) < 0
	})
}

func comparePrimaryEmbyField(a, b map[string]any, primary string) int {
	switch primary {
	case "datecreated":
		ta := parseEmbyTimestamp(stringVal(a["DateCreated"]))
		tb := parseEmbyTimestamp(stringVal(b["DateCreated"]))
		if !ta.Equal(tb) {
			if ta.Before(tb) {
				return -1
			}
			return 1
		}
		return 0
	case "premieredate":
		pa := stringVal(a["PremiereDate"])
		pb := stringVal(b["PremiereDate"])
		return strings.Compare(pa, pb)
	case "productionyear":
		ya := intVal(a["ProductionYear"])
		yb := intVal(b["ProductionYear"])
		if ya < yb {
			return -1
		}
		if ya > yb {
			return 1
		}
		return 0
	case "communityrating":
		ra := floatVal(a["CommunityRating"])
		rb := floatVal(b["CommunityRating"])
		if ra < rb {
			return -1
		}
		if ra > rb {
			return 1
		}
		return 0
	case "runtime":
		ra := int64Val(a["RunTimeTicks"])
		rb := int64Val(b["RunTimeTicks"])
		if ra < rb {
			return -1
		}
		if ra > rb {
			return 1
		}
		return 0
	case "parentindexnumber", "indexnumber":
		pa, pb := intVal(a["ParentIndexNumber"]), intVal(b["ParentIndexNumber"])
		if pa != pb {
			if pa < pb {
				return -1
			}
			return 1
		}
		ia, ib := intVal(a["IndexNumber"]), intVal(b["IndexNumber"])
		if ia < ib {
			return -1
		}
		if ia > ib {
			return 1
		}
		return 0
	case "dateplayed":
		ta := itemLastPlayedTime(a)
		tb := itemLastPlayedTime(b)
		if !ta.Equal(tb) {
			if ta.Before(tb) {
				return -1
			}
			return 1
		}
		return 0
	default:
		na := strings.ToLower(firstNonEmptyStr(stringVal(a["SortName"]), stringVal(a["Name"])))
		nb := strings.ToLower(firstNonEmptyStr(stringVal(b["SortName"]), stringVal(b["Name"])))
		return strings.Compare(na, nb)
	}
}

func ensureFieldsInQuery(q url.Values, required ...string) {
	existingKey, vals, ok := findQueryEntryCI(q, "Fields")
	fieldSet := make(map[string]struct{})
	ordered := make([]string, 0, len(required)+4)
	if ok {
		for _, v := range vals {
			for _, part := range strings.Split(v, ",") {
				f := strings.TrimSpace(part)
				if f == "" {
					continue
				}
				lf := strings.ToLower(f)
				if _, dup := fieldSet[lf]; !dup {
					fieldSet[lf] = struct{}{}
					ordered = append(ordered, f)
				}
			}
		}
		q.Del(existingKey)
	}
	for _, r := range required {
		lr := strings.ToLower(r)
		if _, dup := fieldSet[lr]; !dup {
			fieldSet[lr] = struct{}{}
			ordered = append(ordered, r)
		}
	}
	q.Set("Fields", strings.Join(ordered, ","))
}

func splitCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func floatVal(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case float32:
		return float64(n)
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case json.Number:
		if f, err := n.Float64(); err == nil {
			return f
		}
	}
	return 0
}

// ItemCallCandidate binds an upstream CallContext to a specific upstream item ID for failover.
type ItemCallCandidate struct {
	CallContext    upstream.CallContext
	UpstreamItemID string
}

func upstreamHealthRank(status string) int {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "online":
		return 0
	case "", "unknown":
		return 1
	case "degraded":
		return 2
	case "offline":
		return 3
	default:
		return 2
	}
}

func sortMappingsByHealthAndPriority(mappings []metadata.ResolvedMapping) []metadata.ResolvedMapping {
	if len(mappings) <= 1 {
		return mappings
	}
	copied := make([]metadata.ResolvedMapping, len(mappings))
	copy(copied, mappings)
	sort.SliceStable(copied, func(i, j int) bool {
		ri := upstreamHealthRank(copied[i].Authorized.Health.Status)
		rj := upstreamHealthRank(copied[j].Authorized.Health.Status)
		if ri != rj {
			return ri < rj
		}
		pi := copied[i].Authorized.Upstream.Priority
		pj := copied[j].Authorized.Upstream.Priority
		if pi != pj {
			return pi < pj
		}
		if copied[i].Authorized.Upstream.Name != copied[j].Authorized.Upstream.Name {
			return copied[i].Authorized.Upstream.Name < copied[j].Authorized.Upstream.Name
		}
		return copied[i].Authorized.Upstream.ID < copied[j].Authorized.Upstream.ID
	})
	return copied
}

func (s *Service) discoverUpstreamViewsCached(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	au storage.AuthorizedUpstream,
) ([]string, error) {
	if err := s.ensureDeviceAllowed(ctx, dev, &au); err != nil {
		return nil, err
	}

	cacheKey := cache.BuildUserKey(userID, "views_disc", au.Upstream.ID+":"+au.Account.ID)
	val, err := s.cachedDo(ctx, cacheKey, viewsCacheTTL, func(loadCtx context.Context) (any, error) {
		var res map[string]any
		callAU := au
		if err := s.callWithAuthRetry(loadCtx, dev, &callAU, ipInfo, func(cc upstream.CallContext) error {
			var callErr error
			res, callErr = s.upClient.GetUserViews(loadCtx, cc)
			return callErr
		}); err != nil {
			return nil, err
		}
		rawItems, _ := res["Items"].([]any)
		if s.libSvc != nil && len(rawItems) > 0 {
			if _, _, procErr := s.libSvc.ProcessDiscoveredViews(loadCtx, callAU.Upstream.ID, rawItems); procErr != nil {
				s.logger.Warn("process discovered upstream views failed",
					"upstream_id", callAU.Upstream.ID,
					"err", procErr,
				)
			}
		}
		libIDs := make([]string, 0, len(rawItems))
		for _, elem := range rawItems {
			if m, ok := elem.(map[string]any); ok && m != nil {
				if id := strings.TrimSpace(stringVal(m["Id"])); id != "" {
					libIDs = append(libIDs, id)
				}
			}
		}
		return libIDs, nil
	})
	if err != nil {
		return nil, err
	}
	ids, _ := val.([]string)
	out := make([]string, len(ids))
	copy(out, ids)
	return out, nil
}

func (s *Service) fetchItemsByVirtualIDsBatched(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	auths []storage.AuthorizedUpstream,
	ids []string,
	userScoped bool,
	rawQuery url.Values,
) (map[string]any, error) {
	sanitizedQ, hadUserID := sanitizeForwardQuery(rawQuery)
	startIndex, limit := parsePaginationParams(sanitizedQ)
	sortBy := findQueryValueCI(sanitizedQ, "SortBy")
	sortOrder := strings.ToLower(findQueryValueCI(sanitizedQ, "SortOrder"))
	desc := sortOrder == "descending" || sortOrder == "desc"

	vlibDTOs := make([]any, 0)
	type upBatch struct {
		au  storage.AuthorizedUpstream
		ids []string
	}
	batchByUp := make(map[string]*upBatch)
	batchOrder := make([]string, 0)
	unmappedIDs := make([]string, 0)

	seenInput := make(map[string]struct{}, len(ids))
	for _, rawID := range ids {
		id := strings.TrimSpace(rawID)
		if id == "" {
			continue
		}
		if _, dup := seenInput[id]; dup {
			continue
		}
		seenInput[id] = struct{}{}

		if vl, vlErr := s.store.GetVirtualLibrary(ctx, id); vlErr == nil && vl != nil {
			if !vl.Enabled || vl.Hidden || !userAllowedForVirtualLibrary(*vl, userID) {
				return nil, metadata.ErrItemUnauthorized
			}
			targets, _ := s.resolveAuthorizedTargetsForVirtualLibrary(ctx, userID, *vl, auths)
			syncStates, _ := s.store.ListLibrarySyncStates(ctx)
			syncByKey := make(map[string]storage.LibrarySyncState, len(syncStates))
			for _, st := range syncStates {
				syncByKey[st.UpstreamID+":"+st.UpstreamLibraryID] = st
			}
			dedupCount, _ := s.store.CountIndexedDedupedItemsForPairs(ctx, targetsToPairs(targets))
			vlibDTOs = append(vlibDTOs, s.buildVirtualLibraryDTO(ctx, *vl, targets, syncByKey, dedupCount))
			continue
		}

		mappings, err := s.resolveAuthorizedItemMappings(ctx, userID, id, auths)
		if err != nil {
			if errors.Is(err, metadata.ErrItemUnauthorized) {
				return nil, metadata.ErrItemUnauthorized
			}
			if errors.Is(err, metadata.ErrItemNotFound) {
				unmappedIDs = append(unmappedIDs, id)
				continue
			}
			return nil, err
		}
		ordered := sortMappingsByHealthAndPriority(mappings)
		chosen := ordered[0]
		b, exists := batchByUp[chosen.Authorized.Upstream.ID]
		if !exists {
			b = &upBatch{au: chosen.Authorized}
			batchByUp[chosen.Authorized.Upstream.ID] = b
			batchOrder = append(batchOrder, chosen.Authorized.Upstream.ID)
		}
		b.ids = append(b.ids, chosen.UpstreamItemID)
	}

	// Single-upstream fast path (also handles legacy raw upstream IDs cleanly when 1 upstream is authorized).
	if len(vlibDTOs) == 0 && len(batchOrder) <= 1 && (len(batchOrder) == 1 || len(auths) == 1) {
		targetAU := auths[0]
		outIDs := make([]string, 0, len(ids))
		if len(batchOrder) == 1 {
			b := batchByUp[batchOrder[0]]
			targetAU = b.au
			outIDs = append(outIDs, b.ids...)
		}
		outIDs = append(outIDs, unmappedIDs...)
		if len(outIDs) == 0 {
			return map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": startIndex}, nil
		}
		q := cloneQuery(sanitizedQ)
		deleteQueryKeyCI(q, "Ids")
		q.Set("Ids", strings.Join(outIDs, ","))
		return s.fetchItemsSingle(ctx, userID, dev, ipInfo, targetAU, userScoped, hadUserID, q)
	}

	merged := make([]any, 0, len(ids))
	seenOut := make(map[string]struct{}, len(ids))
	for _, dto := range vlibDTOs {
		if id := extractMergedItemID(dto, "Items"); id != "" {
			seenOut[id] = struct{}{}
		}
		merged = append(merged, dto)
	}

	if len(batchOrder) > 0 {
		batches := make([]*upBatch, 0, len(batchOrder))
		for _, upID := range batchOrder {
			batches = append(batches, batchByUp[upID])
		}
		targets := make([]authorizedLibraryTarget, 0, len(batches))
		batchByIdx := make(map[string][]string, len(batches))
		for _, b := range batches {
			targets = append(targets, authorizedLibraryTarget{AU: b.au})
			batchByIdx[b.au.Upstream.ID] = b.ids
		}
		perQ := cloneQuery(sanitizedQ)
		deleteQueryKeyCI(perQ, "StartIndex")
		deleteQueryKeyCI(perQ, "Limit")
		results := fanoutTargets(ctx, targets, func(subCtx context.Context, tgt authorizedLibraryTarget) (map[string]any, error) {
			q := cloneQuery(perQ)
			deleteQueryKeyCI(q, "Ids")
			q.Set("Ids", strings.Join(batchByIdx[tgt.AU.Upstream.ID], ","))
			return s.fetchItemsSingle(subCtx, userID, dev, ipInfo, tgt.AU, userScoped, hadUserID, q)
		})
		for _, r := range results {
			if r.err != nil || r.val == nil {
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

func (s *Service) queryItemsByParentMappings(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	parentVID string,
	mappings []metadata.ResolvedMapping,
	userScoped bool,
	rawQuery url.Values,
) (map[string]any, error) {
	ordered := sortMappingsByHealthAndPriority(mappings)
	sanitizedQ, hadUserID := sanitizeForwardQuery(rawQuery)
	startIndex, limit := parsePaginationParams(sanitizedQ)
	sortBy := findQueryValueCI(sanitizedQ, "SortBy")
	sortOrder := strings.ToLower(findQueryValueCI(sanitizedQ, "SortOrder"))
	desc := sortOrder == "descending" || sortOrder == "desc"

	var knownSeriesVID, knownSeasonVID string
	if vi, err := s.store.GetVirtualItem(ctx, parentVID); err == nil && vi != nil {
		switch strings.ToLower(vi.ItemType) {
		case "series":
			knownSeriesVID = vi.ID
		case "season":
			knownSeasonVID = vi.ID
			knownSeriesVID = vi.SeriesVirtualID
		}
	}

	fetchOne := func(subCtx context.Context, mp metadata.ResolvedMapping, q url.Values) (map[string]any, error) {
		au := mp.Authorized
		if err := s.ensureDeviceAllowed(subCtx, dev, &au); err != nil {
			return nil, err
		}
		deleteQueryKeyCI(q, "ParentId")
		q.Set("ParentId", mp.UpstreamItemID)

		cacheKey := cache.BuildUserKey(userID, "parent_items", fmt.Sprintf("%s:%s:%s:%t:%t:%s",
			au.Upstream.ID, au.Account.ID, parentVID, userScoped, hadUserID, q.Encode()))
		val, err := s.cachedDo(subCtx, cacheKey, itemsCacheTTL, func(loadCtx context.Context) (any, error) {
			var res map[string]any
			callAU := au
			if err := s.callWithAuthRetry(loadCtx, dev, &callAU, ipInfo, func(cc upstream.CallContext) error {
				callQ := cloneQuery(q)
				if hadUserID && !userScoped && strings.TrimSpace(cc.Account.UpstreamUserID) != "" {
					callQ.Set("UserId", cc.Account.UpstreamUserID)
				}
				var callErr error
				res, callErr = s.upClient.GetItems(loadCtx, cc, userScoped, callQ)
				return callErr
			}); err != nil {
				return nil, err
			}
			if res == nil {
				res = map[string]any{"Items": []any{}, "TotalRecordCount": 0}
			}
			if err := s.mapper.RewriteQueryResultWithOptions(loadCtx, callAU.Upstream.ID, s.serverID, res, metadata.RewriteOptions{
				UpstreamLibraryID: mp.Mapping.UpstreamLibraryID,
				KnownSeriesVID:    knownSeriesVID,
				KnownSeasonVID:    knownSeasonVID,
			}); err != nil {
				return nil, err
			}
			return res, nil
		})
		if err != nil {
			return nil, err
		}
		out := cloneMap(val.(map[string]any))
		s.overlayQueryResultUserData(subCtx, userID, au.Account.AuthMode, out)
		return out, nil
	}

	if len(ordered) == 1 {
		return fetchOne(ctx, ordered[0], cloneQuery(sanitizedQ))
	}

	perQ := buildFanoutPageQuery(sanitizedQ, startIndex, limit)
	ensureFieldsInQuery(perQ, "ProviderIds", "OriginalTitle", "DateCreated", "PremiereDate", "SortName")

	type mpRes struct {
		mp  metadata.ResolvedMapping
		val map[string]any
		err error
	}
	resList := make([]mpRes, len(ordered))
	var wg sync.WaitGroup
	for i, mp := range ordered {
		resList[i].mp = mp
		wg.Add(1)
		go func(idx int, m metadata.ResolvedMapping) {
			defer wg.Done()
			subCtx, cancel := context.WithTimeout(ctx, fanoutTimeoutForUpstream(m.Authorized.Upstream))
			defer cancel()
			val, err := fetchOne(subCtx, m, cloneQuery(perQ))
			resList[idx].val = val
			resList[idx].err = err
		}(i, mp)
	}
	wg.Wait()

	var (
		successCount int
		firstErr     error
	)
	merged := make([]any, 0)
	seen := make(map[string]struct{})
	for _, r := range resList {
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
			id := extractMergedItemID(elem, "Items")
			if id != "" {
				if _, dup := seen[id]; dup {
					continue
				}
				seen[id] = struct{}{}
			}
			merged = append(merged, elem)
		}
	}
	if successCount == 0 {
		return nil, firstErr
	}

	effectiveSort := sortBy
	if effectiveSort == "" && (knownSeriesVID != "" || knownSeasonVID != "") {
		effectiveSort = "ParentIndexNumber"
	}
	sortMergedItems(merged, effectiveSort, desc)
	paged := sliceAny(merged, startIndex, limit)
	return map[string]any{
		"Items":            paged,
		"TotalRecordCount": len(merged),
		"StartIndex":       startIndex,
	}, nil
}

func (s *Service) queryLocalIndexLatest(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	vl *storage.VirtualLibrary,
	targets []authorizedLibraryTarget,
	query url.Values,
) ([]map[string]any, error) {
	q := cloneQuery(query)
	deleteQueryKeyCI(q, "SortBy")
	deleteQueryKeyCI(q, "SortOrder")
	deleteQueryKeyCI(q, "StartIndex")
	q.Set("SortBy", "DateCreated")
	q.Set("SortOrder", "Descending")
	if findQueryValueCI(q, "Limit") == "" {
		q.Set("Limit", "16")
	}
	res, err := s.queryFromLocalIndex(ctx, userID, dev, ipInfo, vl, targets, q)
	if err != nil {
		return nil, err
	}
	rawItems, _ := res["Items"].([]any)
	out := make([]map[string]any, 0, len(rawItems))
	for _, elem := range rawItems {
		if m, ok := elem.(map[string]any); ok && m != nil {
			out = append(out, m)
		}
	}
	return out, nil
}

func (s *Service) queryLatestTargetsLive(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	virtualLibraryID string,
	targets []authorizedLibraryTarget,
	rawQuery url.Values,
) ([]map[string]any, error) {
	if len(targets) == 0 {
		return []map[string]any{}, nil
	}
	sanitizedQ, _ := sanitizeForwardQuery(rawQuery)
	_, limit := parsePaginationParams(sanitizedQ)
	ensureFieldsInQuery(sanitizedQ, "ProviderIds", "OriginalTitle", "DateCreated", "PremiereDate", "SortName")

	results := fanoutTargets(ctx, targets, func(subCtx context.Context, tgt authorizedLibraryTarget) ([]map[string]any, error) {
		q := cloneQuery(sanitizedQ)
		deleteQueryKeyCI(q, "ParentId")
		if tgt.UpstreamLibraryID != "" {
			q.Set("ParentId", tgt.UpstreamLibraryID)
		}
		return s.fetchLatestForTarget(subCtx, userID, dev, ipInfo, tgt.AU, tgt.UpstreamLibraryID, virtualLibraryID, q)
	})

	var (
		successCount int
		firstErr     error
	)
	merged := make([]map[string]any, 0)
	seenIDs := make(map[string]struct{})
	for _, r := range results {
		if r.err != nil {
			if firstErr == nil {
				firstErr = r.err
			}
			s.logger.Warn("virtual library latest partial failure",
				"user_id", userID,
				"virtual_library_id", virtualLibraryID,
				"upstream_id", r.target.AU.Upstream.ID,
				"upstream_library_id", r.target.UpstreamLibraryID,
				"err", r.err,
			)
			continue
		}
		successCount++
		for _, item := range r.val {
			id := strings.TrimSpace(stringVal(item["Id"]))
			if id != "" {
				if _, dup := seenIDs[id]; dup {
					continue
				}
				seenIDs[id] = struct{}{}
			}
			merged = append(merged, item)
		}
	}
	if successCount == 0 {
		return nil, firstErr
	}

	if len(merged) > 1 {
		sort.SliceStable(merged, func(i, j int) bool {
			ti := parseEmbyTimestamp(stringVal(merged[i]["DateCreated"]))
			tj := parseEmbyTimestamp(stringVal(merged[j]["DateCreated"]))
			return ti.After(tj)
		})
	}
	if limit > 0 && len(merged) > limit {
		merged = merged[:limit]
	}
	return merged, nil
}

func (s *Service) fetchLatestForTarget(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	au storage.AuthorizedUpstream,
	upstreamLibraryID string,
	virtualLibraryID string,
	upstreamQuery url.Values,
) ([]map[string]any, error) {
	if err := s.ensureDeviceAllowed(ctx, dev, &au); err != nil {
		return nil, err
	}
	cacheKey := cache.BuildUserKey(userID, "vlib_latest", fmt.Sprintf("%s:%s:%s:%s:%s",
		au.Upstream.ID, au.Account.ID, upstreamLibraryID, virtualLibraryID, upstreamQuery.Encode()))
	val, err := s.cachedDo(ctx, cacheKey, itemsCacheTTL, func(loadCtx context.Context) (any, error) {
		var res []map[string]any
		callAU := au
		if err := s.callWithAuthRetry(loadCtx, dev, &callAU, ipInfo, func(cc upstream.CallContext) error {
			var callErr error
			res, callErr = s.upClient.GetLatestItems(loadCtx, cc, upstreamQuery)
			return callErr
		}); err != nil {
			return nil, err
		}
		if res == nil {
			res = []map[string]any{}
		}
		for _, item := range res {
			if _, err := s.mapper.RewriteItemWithOptions(loadCtx, callAU.Upstream.ID, s.serverID, item, metadata.RewriteOptions{
				UpstreamLibraryID: upstreamLibraryID,
				VirtualLibraryID:  virtualLibraryID,
			}); err != nil {
				return nil, err
			}
		}
		return res, nil
	})
	if err != nil {
		return nil, err
	}
	out := cloneMapSlice(val.([]map[string]any))
	for _, item := range out {
		s.overlayItemUserData(ctx, userID, au.Account.AuthMode, item)
	}
	return out, nil
}

func (s *Service) mergeTargetQueryResults(
	opName, userID string,
	results []targetResult[map[string]any],
	itemsKey string,
	startIndex, limit int,
	sortFn func([]any),
	includeStartIndex bool,
) (map[string]any, error) {
	converted := make([]fanoutResult[map[string]any], len(results))
	for i, r := range results {
		converted[i] = fanoutResult[map[string]any]{
			au:  r.target.AU,
			val: r.val,
			err: r.err,
		}
	}
	return s.mergeFanoutQueryResults(opName, userID, converted, itemsKey, startIndex, limit, sortFn, includeStartIndex)
}
