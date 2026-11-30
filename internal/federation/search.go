package federation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"relay/internal/clientip"
	"relay/internal/metadata"
	"relay/internal/search"
	"relay/internal/storage"
	"relay/internal/upstream"
	"relay/internal/userstate"
)

// SearchDiagnoseOptions configures an Admin Search Diagnostics probe.
type SearchDiagnoseOptions struct {
	Query            string
	Mode             string // "items" | "hints"
	ItemTypes        []string
	VirtualLibraryID string
	Limit            int
	BypassCache      bool
}

// SetSearchCoordinator injects a shared Federated Search Coordinator into the federation Service.
func (s *Service) SetSearchCoordinator(coord *search.Coordinator) {
	if s != nil && coord != nil {
		s.searchCoord = coord
	}
}

// SearchCoordinator returns the active Federated Search Coordinator, lazily initializing a default
// instance if one has not been injected explicitly (e.g. in unit tests).
func (s *Service) SearchCoordinator() *search.Coordinator {
	if s == nil {
		return nil
	}
	s.searchInitMu.Lock()
	defer s.searchInitMu.Unlock()
	if s.searchCoord == nil {
		s.searchCoord = search.NewCoordinator(s.store, s.mapper, s.cacheStore, search.DefaultPolicy, s.logger)
	}
	return s.searchCoord
}

// DiagnoseSearch runs a live federated search for userID and returns the full diagnostic trace
// (per-upstream latency/counts/errors, raw vs deduplicated counts, multi-source merges, cache hit,
// background completion state, and per-item match basis).
func (s *Service) DiagnoseSearch(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	opts SearchDiagnoseOptions,
) (*search.DiagnosticReport, error) {
	term := strings.TrimSpace(opts.Query)
	if term == "" {
		return nil, errors.New("query must not be empty")
	}
	auths, err := s.listEnabledAuthorizedUpstreams(ctx, userID)
	if err != nil {
		return nil, err
	}
	if len(auths) == 0 {
		return nil, ErrNoAuthorizedUpstream
	}

	mode := strings.ToLower(strings.TrimSpace(opts.Mode))
	if mode != "hints" {
		mode = "items"
	}

	q := url.Values{}
	q.Set("SearchTerm", term)
	q.Set("Recursive", "true")
	if len(opts.ItemTypes) > 0 {
		q.Set("IncludeItemTypes", strings.Join(opts.ItemTypes, ","))
	} else if mode == "items" {
		q.Set("IncludeItemTypes", "Movie,Series")
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}
	q.Set("Limit", strconv.Itoa(limit))

	var vl *storage.VirtualLibrary
	if vlibID := strings.TrimSpace(opts.VirtualLibraryID); vlibID != "" {
		foundVL, vlErr := s.store.GetVirtualLibrary(ctx, vlibID)
		if vlErr != nil || foundVL == nil {
			return nil, metadata.ErrItemNotFound
		}
		if !foundVL.Enabled || foundVL.Hidden || !userAllowedForVirtualLibrary(*foundVL, userID) {
			return nil, metadata.ErrItemUnauthorized
		}
		vl = foundVL
	}

	res, err := s.executeFederatedSearch(ctx, userID, dev, ipInfo, auths, vl, mode, true, q, opts.BypassCache, true)
	if err != nil {
		return nil, err
	}
	if res.Diagnostics == nil {
		return &search.DiagnosticReport{
			Query:     term,
			Mode:      mode,
			Complete:  res.Complete,
			Upstreams: []search.UpstreamDiagnostic{},
			Items:     []search.DiagnosticItem{},
		}, nil
	}
	return res.Diagnostics, nil
}

func (s *Service) searchItemsFederated(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	auths []storage.AuthorizedUpstream,
	vl *storage.VirtualLibrary,
	userScoped bool,
	query url.Values,
) (map[string]any, error) {
	res, err := s.executeFederatedSearch(ctx, userID, dev, ipInfo, auths, vl, "items", userScoped, query, false, false)
	if err != nil {
		return nil, err
	}
	out := map[string]any{
		"Items":            res.Items,
		"TotalRecordCount": res.TotalRecordCount,
		"StartIndex":       res.StartIndex,
	}
	s.overlayQueryResultUserData(ctx, userID, "", out)
	return out, nil
}

func (s *Service) searchHintsFederated(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	auths []storage.AuthorizedUpstream,
	vl *storage.VirtualLibrary,
	query url.Values,
) (map[string]any, error) {
	res, err := s.executeFederatedSearch(ctx, userID, dev, ipInfo, auths, vl, "hints", true, query, false, false)
	if err != nil {
		return nil, err
	}
	out := map[string]any{
		"SearchHints":      res.Items,
		"TotalRecordCount": res.TotalRecordCount,
	}
	s.overlayQueryResultUserData(ctx, userID, "", out)
	return out, nil
}

func (s *Service) executeFederatedSearch(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	auths []storage.AuthorizedUpstream,
	vl *storage.VirtualLibrary,
	mode string,
	userScoped bool,
	rawQuery url.Values,
	bypassCache bool,
	includeDiagnostics bool,
) (*search.Result, error) {
	sanitizedQ, hadUserID := sanitizeForwardQuery(rawQuery)
	startIndex, limit := parsePaginationParams(sanitizedQ)
	term := strings.TrimSpace(findQueryValueCI(sanitizedQ, "SearchTerm"))
	if term == "" {
		return &search.Result{
			Items:            []any{},
			TotalRecordCount: 0,
			StartIndex:       startIndex,
			Complete:         true,
		}, nil
	}

	sortBy := findQueryValueCI(sanitizedQ, "SortBy")
	sortOrder := strings.ToLower(findQueryValueCI(sanitizedQ, "SortOrder"))
	desc := sortOrder == "descending" || sortOrder == "desc"

	itemTypes := splitCSV(findQueryValueCI(sanitizedQ, "IncludeItemTypes"))
	excludeTypes := splitCSV(findQueryValueCI(sanitizedQ, "ExcludeItemTypes"))

	// Filter authorized upstreams by SearchEnabled role AND device authorization BEFORE cache/singleflight lookup
	// so search-disabled upstreams are never queried and revoked/unauthorized devices never read cached results.
	deviceAllowedAuths := make([]storage.AuthorizedUpstream, 0, len(auths))
	var firstDevErr error
	for _, au := range auths {
		if !au.Upstream.Enabled || !au.Upstream.SearchEnabled {
			continue
		}
		checkAU := au
		if devErr := s.ensureDeviceAllowed(ctx, dev, &checkAU); devErr != nil {
			if firstDevErr == nil {
				firstDevErr = devErr
			}
			continue
		}
		deviceAllowedAuths = append(deviceAllowedAuths, au)
	}
	if len(deviceAllowedAuths) == 0 {
		if firstDevErr != nil {
			return nil, firstDevErr
		}
		return &search.Result{
			Items:            []any{},
			TotalRecordCount: 0,
			StartIndex:       startIndex,
			Complete:         true,
		}, nil
	}

	devScopeID := "admin-web"
	if dev != nil && strings.TrimSpace(dev.ID) != "" {
		devScopeID = dev.ID
	}

	resolvedTargets, scopeFingerprint, deniedLibKeys, inferredItemTypes, err := s.resolveSearchTargets(ctx, userID, devScopeID, deviceAllowedAuths, vl, mode, itemTypes)
	if err != nil {
		return nil, err
	}

	if len(resolvedTargets) == 0 {
		coord := s.SearchCoordinator()
		return coord.Search(ctx, search.Request{
			UserID:             userID,
			ScopeFingerprint:   scopeFingerprint,
			Query:              term,
			Mode:               mode,
			ItemTypes:          itemTypes,
			ExcludeItemTypes:   excludeTypes,
			SortBy:             sortBy,
			SortDescending:     desc,
			StartIndex:         startIndex,
			Limit:              limit,
			ServerID:           s.serverID,
			BypassCache:        bypassCache,
			IncludeDiagnostics: includeDiagnostics,
		}, nil)
	}

	// Build clean upstream base query stripped of pagination/parent params; preserve explicit
	// SortBy/SortOrder when requested by the client so upstream top-N windows align with global sort.
	baseQ := cloneQuery(sanitizedQ)
	deleteQueryKeyCI(baseQ, "StartIndex")
	deleteQueryKeyCI(baseQ, "Limit")
	deleteQueryKeyCI(baseQ, "ParentId")

	clientAskedMediaSources := queryRequestsField(sanitizedQ, "MediaSources")

	if mode == "items" {
		if findQueryValueCI(baseQ, "Recursive") == "" {
			baseQ.Set("Recursive", "true")
		}
		if len(itemTypes) == 0 && len(inferredItemTypes) > 0 {
			baseQ.Set("IncludeItemTypes", strings.Join(inferredItemTypes, ","))
			itemTypes = inferredItemTypes
		}
		ensureFieldsInQuery(baseQ, "ProviderIds", "OriginalTitle", "DateCreated", "PremiereDate", "SortName", "Overview", "CommunityRating", "MediaSources")
	}

	// Canonicalize extra filtering, recursion, and field projection params into cache key.
	extraFilterKey := buildExtraFilterKey(baseQ)

	vlibID := ""
	if vl != nil {
		vlibID = vl.ID
	}

	coordTargets := make([]search.Target, 0, len(resolvedTargets))
	for i, tgt := range resolvedTargets {
		t := tgt
		scopeDesc := "whole_upstream"
		if t.UpstreamLibraryID != "" {
			scopeDesc = "library:" + t.UpstreamLibraryID
		}
		coordTargets = append(coordTargets, search.Target{
			Index:             i,
			Upstream:          t.AU.Upstream,
			Account:           t.AU.Account,
			UpstreamLibraryID: t.UpstreamLibraryID,
			VirtualLibraryID:  vlibID,
			AuthorizedScope:   scopeDesc,
			Execute: func(subCtx context.Context, fetchLimit int) (search.TargetResponse, error) {
				au := t.AU
				if err := s.ensureDeviceAllowed(subCtx, dev, &au); err != nil {
					return search.TargetResponse{}, err
				}
				q := cloneQuery(baseQ)
				q.Set("StartIndex", "0")
				q.Set("Limit", strconv.Itoa(fetchLimit))
				if t.UpstreamLibraryID != "" {
					q.Set("ParentId", t.UpstreamLibraryID)
				}

				var rawRes map[string]any
				callAU := au
				callStart := time.Now()
				callErr := s.callWithAuthRetry(subCtx, dev, &callAU, ipInfo, func(cc upstream.CallContext) error {
					callQ := cloneQuery(q)
					var innerErr error
					if mode == "hints" {
						rawRes, innerErr = s.upClient.GetSearchHints(subCtx, cc, callQ)
					} else {
						if hadUserID && !userScoped && strings.TrimSpace(cc.Account.UpstreamUserID) != "" {
							callQ.Set("UserId", cc.Account.UpstreamUserID)
						}
						rawRes, innerErr = s.upClient.GetItems(subCtx, cc, userScoped, callQ)
					}
					return innerErr
				})
				latMS := int(time.Since(callStart).Milliseconds())
				if s.store != nil && !errors.Is(callErr, context.Canceled) {
					if callErr == nil {
						s.store.RecordUpstreamAPILatency(context.Background(), callAU.Upstream.ID, latMS, true, "", "")
					} else {
						s.store.RecordUpstreamAPILatency(context.Background(), callAU.Upstream.ID, latMS, false, string(upstream.CategoryOf(callErr)), callErr.Error())
					}
				}
				if callErr != nil {
					return search.TargetResponse{}, callErr
				}

				itemsKey := "Items"
				if mode == "hints" {
					itemsKey = "SearchHints"
				}
				return extractTargetResponse(rawRes, itemsKey, q), nil
			},
		})
	}

	req := search.Request{
		UserID:             userID,
		ScopeFingerprint:   scopeFingerprint,
		Query:              term,
		Mode:               mode,
		ItemTypes:          itemTypes,
		ExcludeItemTypes:   excludeTypes,
		ParentVirtualLibID: vlibID,
		SortBy:             sortBy,
		SortDescending:     desc,
		StartIndex:         startIndex,
		Limit:              limit,
		ServerID:           s.serverID,
		ExtraFilterKey:     extraFilterKey,
		BypassCache:              bypassCache,
		IncludeDiagnostics:       includeDiagnostics,
		StripMediaSourcesFromDTO: !clientAskedMediaSources,
		DeniedLibraryKeys:        deniedLibKeys,
	}

	return s.SearchCoordinator().Search(ctx, req, coordTargets)
}

// resolveSearchTargets builds 1 direct search target per enabled, search-enabled authorized upstream
// (respecting explicit per-user allowed_libraries only when configured on user_permissions).
// No virtual library lookup or library scan is required.
func (s *Service) resolveSearchTargets(
	ctx context.Context,
	userID string,
	devScopeID string,
	auths []storage.AuthorizedUpstream,
	vl *storage.VirtualLibrary,
	mode string,
	itemTypes []string,
) (targets []authorizedLibraryTarget, scopeFingerprint string, deniedLibKeys map[string]struct{}, inferredTypes []string, err error) {
	deniedLibKeys = make(map[string]struct{})
	out := make([]authorizedLibraryTarget, 0, len(auths))
	for _, au := range auths {
		if !au.Upstream.Enabled || !au.Upstream.SearchEnabled {
			continue
		}
		if allowed := effectiveAllowedLibraries(au); allowed != nil {
			ids := make([]string, 0, len(allowed))
			for id := range allowed {
				ids = append(ids, id)
			}
			sort.Strings(ids)
			for _, libID := range ids {
				out = append(out, authorizedLibraryTarget{AU: au, UpstreamLibraryID: libID})
			}
		} else {
			out = append(out, authorizedLibraryTarget{AU: au, UpstreamLibraryID: ""})
		}
	}
	return out, buildScopeFingerprint(userID, devScopeID, auths, out, ""), deniedLibKeys, nil, nil
}

func groupTargetsByUpstream(targets []authorizedLibraryTarget) [][]authorizedLibraryTarget {
	order := make([]string, 0)
	grouped := make(map[string][]authorizedLibraryTarget)
	for _, t := range targets {
		id := t.AU.Upstream.ID
		if _, exists := grouped[id]; !exists {
			order = append(order, id)
		}
		grouped[id] = append(grouped[id], t)
	}
	out := make([][]authorizedLibraryTarget, 0, len(order))
	for _, id := range order {
		out = append(out, grouped[id])
	}
	return out
}

func collectionTypeOverlapsItemTypes(colType string, itemTypes []string) bool {
	if len(itemTypes) == 0 || colType == "" || colType == "mixed" {
		return true
	}
	for _, raw := range itemTypes {
		t := strings.ToLower(strings.TrimSpace(raw))
		switch colType {
		case "movies":
			if t == "movie" || t == "video" {
				return true
			}
		case "tvshows":
			if t == "series" || t == "season" || t == "episode" {
				return true
			}
		case "music":
			if t == "audio" || t == "musicalbum" || t == "musicartist" {
				return true
			}
		case "boxsets":
			if t == "boxset" {
				return true
			}
		case "playlists":
			if t == "playlist" {
				return true
			}
		default:
			return true
		}
	}
	return false
}

func itemTypesFitCollectionType(itemTypes []string, colType string) bool {
	if len(itemTypes) == 0 {
		return true
	}
	for _, raw := range itemTypes {
		t := strings.ToLower(strings.TrimSpace(raw))
		switch colType {
		case "movies":
			if t != "movie" {
				return false
			}
		case "tvshows":
			if t != "series" && t != "season" && t != "episode" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func buildScopeFingerprint(userID, devScopeID string, auths []storage.AuthorizedUpstream, targets []authorizedLibraryTarget, vlibID string) string {
	parts := make([]string, 0, len(auths)+len(targets)+3)
	parts = append(parts, "u:"+userID, "d:"+devScopeID, "vl:"+vlibID)
	authParts := make([]string, 0, len(auths))
	for _, au := range auths {
		authParts = append(authParts, fmt.Sprintf("a:%s:%s:%s:%s",
			au.Upstream.ID, au.Account.ID, au.Permission.AccessMode, au.Permission.AllowedLibrariesJSON))
	}
	sort.Strings(authParts)
	parts = append(parts, authParts...)

	tgtParts := make([]string, 0, len(targets))
	for _, t := range targets {
		tgtParts = append(tgtParts, "t:"+t.AU.Upstream.ID+":"+t.UpstreamLibraryID)
	}
	sort.Strings(tgtParts)
	parts = append(parts, tgtParts...)

	sum := sha256.Sum256([]byte(strings.Join(parts, "|")))
	return hex.EncodeToString(sum[:12])
}

func buildExtraFilterKey(q url.Values) string {
	skip := map[string]bool{
		"searchterm":       true,
		"includeitemtypes": true,
		"excludeitemtypes": true,
		"startindex":       true,
		"limit":            true,
		"sortby":           true,
		"sortorder":        true,
		"parentid":         true,
		"userid":           true,
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		if !skip[strings.ToLower(k)] {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return ""
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		lk := strings.ToLower(k)
		if lk == "fields" {
			flds := splitCSV(strings.Join(q[k], ","))
			for i := range flds {
				flds[i] = strings.ToLower(strings.TrimSpace(flds[i]))
			}
			sort.Strings(flds)
			parts = append(parts, "fields="+strings.Join(flds, ","))
			continue
		}
		parts = append(parts, lk+"="+strings.Join(q[k], ","))
	}
	return strings.Join(parts, "&")
}

func extractTargetResponse(raw map[string]any, itemsKey string, q url.Values) search.TargetResponse {
	if raw == nil {
		return search.TargetResponse{QueryUsed: q}
	}
	rawSlice, _ := raw[itemsKey].([]any)
	items := make([]map[string]any, 0, len(rawSlice))
	for _, elem := range rawSlice {
		if m, ok := elem.(map[string]any); ok && m != nil {
			userstate.StripUpstreamUserData(m)
			items = append(items, m)
		}
	}
	return search.TargetResponse{
		RawItems:      items,
		ReportedTotal: intVal(raw["TotalRecordCount"]),
		QueryUsed:     q,
	}
}
