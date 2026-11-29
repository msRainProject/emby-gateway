package federation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"relay/internal/account"
	"relay/internal/cache"
	"relay/internal/clientip"
	"relay/internal/device"
	"relay/internal/library"
	"relay/internal/metadata"
	"relay/internal/scheduler"
	"relay/internal/session"
	"relay/internal/storage"
	"relay/internal/upstream"
)

const (
	viewsCacheTTL          = 30 * time.Second
	seasonsCacheTTL        = 30 * time.Second
	itemsCacheTTL          = 15 * time.Second
	searchCacheTTL         = 15 * time.Second
	resumeCacheTTL         = 5 * time.Second
	maxFanoutConcurrency   = 8
	defaultFanoutTimeout   = 15 * time.Second
	maxFanoutFetchPageSize = 2000
)

// ErrNoAuthorizedUpstream indicates that a local user has no enabled authorized upstream server.
var ErrNoAuthorizedUpstream = errors.New("user has no authorized upstream server")

// ErrDownloadNotAllowed indicates that a user lacks download permission on the target upstream.
var ErrDownloadNotAllowed = errors.New("user lacks download permission on upstream")

// PlaybackResolution captures the rewritten Emby PlaybackInfo DTO, the bound Relay playback
// session, and the explainable scheduler decision.
type PlaybackResolution struct {
	Response map[string]any
	Session  *storage.PlaybackSession
	Decision scheduler.Decision
}

type authFlight struct {
	done           chan struct{}
	token          string
	upstreamUserID string
	devAuth        *storage.DeviceAuthorization
	err            error
}

// Service orchestrates upstream Emby federation calls, per-user credential & device identity
// isolation, virtual ID rewriting, user-scoped caching, playback scheduling, and session binding.
type Service struct {
	store       *storage.Store
	accounts    *account.Service
	devices     *device.Manager
	upClient    *upstream.Client
	mapper      *metadata.Mapper
	sessMgr     *session.Manager
	cacheStore  *cache.Cache
	libSvc      *library.Service
	serverID    string
	logger      *slog.Logger
	authMu      sync.Mutex
	authFlights map[string]*authFlight
}

// NewService constructs a federation Service.
func NewService(
	store *storage.Store,
	accounts *account.Service,
	devices *device.Manager,
	upClient *upstream.Client,
	mapper *metadata.Mapper,
	sessMgr *session.Manager,
	cacheStore *cache.Cache,
	serverID string,
	logger *slog.Logger,
) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		store:       store,
		accounts:    accounts,
		devices:     devices,
		upClient:    upClient,
		mapper:      mapper,
		sessMgr:     sessMgr,
		cacheStore:  cacheStore,
		libSvc:      library.NewService(store, accounts, upClient, mapper, cacheStore, serverID, logger),
		serverID:    serverID,
		logger:      logger,
		authFlights: make(map[string]*authFlight),
	}
}

// SetLibraryService binds a shared library.Service instance (e.g., shared with the Admin API).
func (s *Service) SetLibraryService(ls *library.Service) {
	if s != nil && ls != nil {
		s.libSvc = ls
	}
}

// BuildCallContext decrypts per-user upstream credentials, ensures a deterministic per-(user, device,
// upstream_account) device identity, rejects revoked/blocked devices, and performs lazy upstream
// authentication via AuthenticateByName when this device has no bound upstream access token yet.
func (s *Service) BuildCallContext(
	ctx context.Context,
	dev *storage.Device,
	au storage.AuthorizedUpstream,
	ipInfo clientip.Info,
) (upstream.CallContext, error) {
	cc, _, _, err := s.buildCallContextWithMeta(ctx, dev, au, ipInfo)
	return cc, err
}

func (s *Service) buildCallContextWithMeta(
	ctx context.Context,
	dev *storage.Device,
	au storage.AuthorizedUpstream,
	ipInfo clientip.Info,
) (upstream.CallContext, bool, string, error) {
	if s == nil || s.accounts == nil || s.upClient == nil {
		return upstream.CallContext{}, false, "", errors.New("federation service is not properly configured")
	}

	creds, err := s.accounts.DecryptCredentials(au.Credential)
	if err != nil {
		return upstream.CallContext{}, false, "", fmt.Errorf("decrypt upstream credentials: %w", err)
	}

	var devAuth *storage.DeviceAuthorization
	if dev != nil {
		if au.Permission.UserID != "" && dev.UserID != au.Permission.UserID {
			return upstream.CallContext{}, false, "", device.ErrDeviceUnauthorized
		}
		if s.devices == nil {
			return upstream.CallContext{}, false, "", errors.New("device manager is not configured")
		}
		devAuth, err = s.devices.EnsureUpstreamIdentity(ctx, dev, &au.Upstream, &au.Account)
		if err != nil {
			return upstream.CallContext{}, false, "", err
		}
		if devAuth.Status == device.StatusRevoked || devAuth.Status == device.StatusUnauthorized {
			return upstream.CallContext{}, false, "", device.ErrDeviceUnauthorized
		}
	}

	canPasswordAuth := strings.TrimSpace(au.Account.UpstreamUsername) != "" &&
		(creds.Password != "" || strings.TrimSpace(creds.AccessToken) == "")
	var activeToken string
	var usedEncDeviceToken string
	usedCachedToken := false

	if devAuth != nil {
		if strings.TrimSpace(devAuth.EncryptedAccessToken) != "" {
			tok, decErr := s.accounts.DecryptToken(devAuth.EncryptedAccessToken)
			if decErr != nil {
				return upstream.CallContext{}, false, "", fmt.Errorf("decrypt device upstream token: %w", decErr)
			}
			activeToken = tok
			usedCachedToken = tok != ""
			usedEncDeviceToken = devAuth.EncryptedAccessToken
		} else if !canPasswordAuth {
			// Token-only upstream account without password: use account-level static token.
			activeToken = creds.AccessToken
			usedCachedToken = activeToken != ""
		}
		// When canPasswordAuth is true and this device has no per-device token yet, leave activeToken
		// empty so this device authenticates under its own deterministic UpstreamDeviceID instead of
		// reusing an admin diagnostic token or another user's token.
	} else {
		activeToken = creds.AccessToken
		usedCachedToken = activeToken != ""
	}

	cc := upstream.CallContext{
		Upstream:    au.Upstream,
		Account:     au.Account,
		AccessToken: activeToken,
		Password:    creds.Password,
		DeviceAuth:  devAuth,
		ClientIP:    ipInfo,
	}

	if cc.AccessToken == "" && canPasswordAuth {
		if err := s.authenticateUpstream(ctx, dev, &au, &cc); err != nil {
			return upstream.CallContext{}, false, "", err
		}
		usedCachedToken = false
		usedEncDeviceToken = ""
	}

	return cc, usedCachedToken, usedEncDeviceToken, nil
}

// BuildSessionCallContext verifies that the session owner is still authorized for
// (sess.UserID, sess.UpstreamID, sess.UpstreamAccountID) and constructs an upstream CallContext.
func (s *Service) BuildSessionCallContext(
	ctx context.Context,
	sess *storage.PlaybackSession,
	dev *storage.Device,
	ipInfo clientip.Info,
) (upstream.CallContext, error) {
	if sess == nil {
		return upstream.CallContext{}, errors.New("playback session is required")
	}
	au, resolvedDev, err := s.resolveSessionUpstreamAndDevice(ctx, sess, dev)
	if err != nil {
		return upstream.CallContext{}, err
	}
	return s.BuildCallContext(ctx, resolvedDev, au, ipInfo)
}

// BuildDownloadSessionCallContext verifies both session ownership/authorization AND explicit
// download permission (can_download=true) on the bound upstream before constructing a CallContext.
func (s *Service) BuildDownloadSessionCallContext(
	ctx context.Context,
	sess *storage.PlaybackSession,
	dev *storage.Device,
	ipInfo clientip.Info,
) (upstream.CallContext, error) {
	if sess == nil {
		return upstream.CallContext{}, errors.New("playback session is required")
	}
	au, resolvedDev, err := s.resolveSessionUpstreamAndDevice(ctx, sess, dev)
	if err != nil {
		return upstream.CallContext{}, err
	}
	if !au.Permission.Enabled || !au.Permission.CanDownload {
		return upstream.CallContext{}, ErrDownloadNotAllowed
	}
	return s.BuildCallContext(ctx, resolvedDev, au, ipInfo)
}

// PrimaryUpstreamForUser selects the highest-priority enabled authorized upstream for userID.
func (s *Service) PrimaryUpstreamForUser(ctx context.Context, userID string) (storage.AuthorizedUpstream, error) {
	auths, err := s.listEnabledAuthorizedUpstreams(ctx, userID)
	if err != nil {
		return storage.AuthorizedUpstream{}, err
	}
	if len(auths) == 0 {
		return storage.AuthorizedUpstream{}, ErrNoAuthorizedUpstream
	}
	return auths[0], nil
}

// GetViews returns ONLY Relay's persistent Virtual Libraries authorized for userID (never raw
// upstream library directories). Upstream /Views are still probed (with 30s per-user/upstream cache)
// to verify device authorization and auto-discover new upstream libraries into upstream_libraries.
func (s *Service) GetViews(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
) (map[string]any, error) {
	auths, err := s.listEnabledAuthorizedUpstreams(ctx, userID)
	if err != nil {
		return nil, err
	}
	if len(auths) == 0 {
		return nil, ErrNoAuthorizedUpstream
	}

	healthyUpstreams := make(map[string]bool, len(auths))
	visibleLibsByUp := make(map[string]map[string]struct{}, len(auths))
	var (
		successCount int
		firstErr     error
	)
	if len(auths) == 1 {
		visIDs, err := s.discoverUpstreamViewsCached(ctx, userID, dev, ipInfo, auths[0])
		if err != nil {
			return nil, err
		}
		healthyUpstreams[auths[0].Upstream.ID] = true
		if len(visIDs) > 0 {
			set := make(map[string]struct{}, len(visIDs))
			for _, id := range visIDs {
				set[id] = struct{}{}
			}
			visibleLibsByUp[auths[0].Upstream.ID] = set
		}
		successCount = 1
	} else {
		results := fanoutUpstreams(ctx, auths, func(subCtx context.Context, au storage.AuthorizedUpstream) ([]string, error) {
			return s.discoverUpstreamViewsCached(subCtx, userID, dev, ipInfo, au)
		})
		for _, r := range results {
			if r.err != nil {
				if firstErr == nil {
					firstErr = r.err
				}
				s.logger.Warn("multi-upstream partial failure",
					"op", "GetViews",
					"user_id", userID,
					"upstream_id", r.au.Upstream.ID,
					"upstream_name", r.au.Upstream.Name,
					"err", r.err,
				)
				continue
			}
			healthyUpstreams[r.au.Upstream.ID] = true
			if len(r.val) > 0 {
				set := make(map[string]struct{}, len(r.val))
				for _, id := range r.val {
					set[id] = struct{}{}
				}
				visibleLibsByUp[r.au.Upstream.ID] = set
			}
			successCount++
		}
		if successCount == 0 {
			return nil, firstErr
		}
	}

	vlibs, err := s.store.ListVirtualLibraries(ctx)
	if err != nil {
		return nil, err
	}
	syncStates, _ := s.store.ListLibrarySyncStates(ctx)
	syncByKey := make(map[string]storage.LibrarySyncState, len(syncStates))
	for _, st := range syncStates {
		syncByKey[st.UpstreamID+":"+st.UpstreamLibraryID] = st
	}

	items := make([]any, 0, len(vlibs))
	for _, vl := range vlibs {
		if !vl.Enabled || vl.Hidden || !userAllowedForVirtualLibrary(vl, userID) {
			continue
		}
		targets, err := s.resolveAuthorizedTargetsForVirtualLibrary(ctx, userID, vl, auths)
		if err != nil {
			return nil, err
		}
		activeTargets := make([]authorizedLibraryTarget, 0, len(targets))
		for _, t := range targets {
			if visSet, hasVis := visibleLibsByUp[t.AU.Upstream.ID]; hasVis {
				if _, visible := visSet[t.UpstreamLibraryID]; !visible {
					continue
				}
			}
			if healthyUpstreams[t.AU.Upstream.ID] {
				activeTargets = append(activeTargets, t)
				continue
			}
			if st, ok := syncByKey[t.AU.Upstream.ID+":"+t.UpstreamLibraryID]; ok && st.Status == "completed" {
				activeTargets = append(activeTargets, t)
			}
		}
		if len(activeTargets) == 0 {
			continue
		}
		dedupCount, _ := s.store.CountIndexedDedupedItemsForPairs(ctx, targetsToPairs(activeTargets))
		items = append(items, s.buildVirtualLibraryDTO(ctx, vl, activeTargets, syncByKey, dedupCount))
	}

	return map[string]any{
		"Items":            items,
		"TotalRecordCount": len(items),
	}, nil
}

// GetItems serves /Users/{uid}/Items and /Items over Relay's Virtual Library Federation architecture.
// When ParentId is a VirtualLibraryID, queries use the local SQLite index (if all mapped libraries are
// synced) or live fan-out across authorized mapped upstream libraries with true global deduplication,
// global sorting, and global pagination.
func (s *Service) GetItems(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	userScoped bool,
	query url.Values,
) (map[string]any, error) {
	auths, err := s.listEnabledAuthorizedUpstreams(ctx, userID)
	if err != nil {
		return nil, err
	}
	if len(auths) == 0 {
		return nil, ErrNoAuthorizedUpstream
	}

	// 1. ParentId handling: VirtualLibraryID first, then multi-upstream virtual item (Series/Season/Folder).
	if parentID := findQueryValueCI(query, "ParentId"); parentID != "" {
		if vl, vlErr := s.store.GetVirtualLibrary(ctx, parentID); vlErr == nil && vl != nil {
			if !vl.Enabled || vl.Hidden || !userAllowedForVirtualLibrary(*vl, userID) {
				return nil, metadata.ErrItemUnauthorized
			}
			targets, err := s.resolveAuthorizedTargetsForVirtualLibrary(ctx, userID, *vl, auths)
			if err != nil {
				return nil, err
			}
			if len(targets) == 0 {
				startIndex, _ := parsePaginationParams(query)
				return map[string]any{
					"Items":            []any{},
					"TotalRecordCount": 0,
					"StartIndex":       startIndex,
				}, nil
			}
			if s.canServeFromLocalIndex(ctx, targets, query) {
				return s.queryFromLocalIndex(ctx, userID, dev, ipInfo, vl, targets, query)
			}
			return s.queryTargetsLive(ctx, "GetItems", userID, dev, ipInfo, vl.ID, targets, userScoped, query)
		}

		parentMappings, mapErr := s.resolveAuthorizedItemMappings(ctx, userID, parentID, auths)
		if errors.Is(mapErr, metadata.ErrItemUnauthorized) {
			return nil, metadata.ErrItemUnauthorized
		}
		if mapErr == nil && len(parentMappings) > 0 {
			return s.queryItemsByParentMappings(ctx, userID, dev, ipInfo, parentID, parentMappings, userScoped, query)
		}
		// Never forward an unresolved client ParentId to raw upstream servers once libraries are discovered.
		if s.hasDiscoveredLibrariesForAuths(ctx, auths) {
			return nil, metadata.ErrItemNotFound
		}
	}

	// 2. Explicit Ids batch lookup (supports both VirtualLibraryIDs and deduplicated VirtualItemIDs).
	if idsRaw := findQueryValueCI(query, "Ids"); idsRaw != "" {
		if ids := splitCSV(idsRaw); len(ids) > 0 {
			return s.fetchItemsByVirtualIDsBatched(ctx, userID, dev, ipInfo, auths, ids, userScoped, query)
		}
	}

	// 3. Explicit SeriesId / SeasonId query translation.
	if findQueryValueCI(query, "SeriesId") != "" || findQueryValueCI(query, "SeasonId") != "" {
		au, upstreamQuery, hadUserID, isPinned, err := s.prepareUpstreamQuery(ctx, auths, nil, query, []string{"SeriesId", "SeasonId"}, false)
		if err != nil {
			return nil, err
		}
		if len(auths) == 1 || isPinned {
			return s.fetchItemsSingle(ctx, userID, dev, ipInfo, au, userScoped, hadUserID, upstreamQuery)
		}
	}

	// 4. Global unpinned query: scope strictly to user's authorized mapped libraries (local index or live fan-out).
	targets, err := s.resolveAllAuthorizedMappedTargets(ctx, userID, auths)
	if err != nil {
		return nil, err
	}
	if len(targets) > 0 {
		if s.canServeFromLocalIndex(ctx, targets, query) {
			return s.queryFromLocalIndex(ctx, userID, dev, ipInfo, nil, targets, query)
		}
		return s.queryTargetsLive(ctx, "GetItems", userID, dev, ipInfo, "", targets, userScoped, query)
	}
	// Never fail open to raw upstream libraries once libraries have been discovered.
	if s.hasDiscoveredLibrariesForAuths(ctx, auths) {
		startIndex, _ := parsePaginationParams(query)
		return map[string]any{
			"Items":            []any{},
			"TotalRecordCount": 0,
			"StartIndex":       startIndex,
		}, nil
	}

	// Fallback when no upstream libraries have been discovered/mapped yet.
	au, upstreamQuery, hadUserID, isPinned, err := s.prepareUpstreamQuery(ctx, auths, nil, query, []string{"ParentId", "SeriesId", "SeasonId"}, true)
	if err != nil {
		return nil, err
	}
	if len(auths) == 1 || isPinned {
		return s.fetchItemsSingle(ctx, userID, dev, ipInfo, au, userScoped, hadUserID, upstreamQuery)
	}

	startIndex, limit := parsePaginationParams(upstreamQuery)
	sortBy := findQueryValueCI(upstreamQuery, "SortBy")
	sortOrder := strings.ToLower(findQueryValueCI(upstreamQuery, "SortOrder"))
	desc := sortOrder == "descending" || sortOrder == "desc"
	perUpQuery := buildFanoutPageQuery(upstreamQuery, startIndex, limit)
	ensureFieldsInQuery(perUpQuery, "ProviderIds", "OriginalTitle", "DateCreated", "PremiereDate", "SortName")
	results := fanoutUpstreams(ctx, auths, func(subCtx context.Context, target storage.AuthorizedUpstream) (map[string]any, error) {
		return s.fetchItemsSingle(subCtx, userID, dev, ipInfo, target, userScoped, hadUserID, cloneQuery(perUpQuery))
	})
	return s.mergeFanoutQueryResults("GetItems", userID, results, "Items", startIndex, limit, func(items []any) {
		sortMergedItems(items, sortBy, desc)
	}, true)
}

func (s *Service) fetchItemsSingle(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	au storage.AuthorizedUpstream,
	userScoped bool,
	hadUserID bool,
	upstreamQuery url.Values,
) (map[string]any, error) {
	if err := s.ensureDeviceAllowed(ctx, dev, &au); err != nil {
		return nil, err
	}

	cacheKey := cache.BuildUserKey(userID, "items", fmt.Sprintf("%s:%s:%t:%t:%s", au.Upstream.ID, au.Account.ID, userScoped, hadUserID, upstreamQuery.Encode()))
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
		if err := s.mapper.RewriteQueryResult(loadCtx, callAU.Upstream.ID, s.serverID, res); err != nil {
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

// GetItem resolves a VirtualLibraryID or deduplicated VirtualItemID strictly against the user's
// authorized upstreams, failing over automatically across healthy upstreams if the primary fails,
// enriching multi-upstream MediaSources, and overlaying local favorites & playback history.
func (s *Service) GetItem(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	virtualItemID string,
	query url.Values,
) (map[string]any, error) {
	auths, err := s.listEnabledAuthorizedUpstreams(ctx, userID)
	if err != nil {
		return nil, err
	}
	if len(auths) == 0 {
		return nil, ErrNoAuthorizedUpstream
	}

	if vl, vlErr := s.store.GetVirtualLibrary(ctx, virtualItemID); vlErr == nil && vl != nil {
		if !vl.Enabled || vl.Hidden || !userAllowedForVirtualLibrary(*vl, userID) {
			return nil, metadata.ErrItemUnauthorized
		}
		targets, err := s.resolveAuthorizedTargetsForVirtualLibrary(ctx, userID, *vl, auths)
		if err != nil {
			return nil, err
		}
		syncStates, _ := s.store.ListLibrarySyncStates(ctx)
		syncByKey := make(map[string]storage.LibrarySyncState, len(syncStates))
		for _, st := range syncStates {
			syncByKey[st.UpstreamID+":"+st.UpstreamLibraryID] = st
		}
		dedupCount, _ := s.store.CountIndexedDedupedItemsForPairs(ctx, targetsToPairs(targets))
		return s.buildVirtualLibraryDTO(ctx, *vl, targets, syncByKey, dedupCount), nil
	}

	mappings, err := s.resolveAuthorizedItemMappings(ctx, userID, virtualItemID, auths)
	if err != nil {
		return nil, err
	}
	ordered, evalByUp := s.evaluateItemMappingsForScheduler(ctx, dev, virtualItemID, mappings)
	upstreamQuery, _ := sanitizeForwardQuery(query)

	var (
		firstErr error
		out      map[string]any
		chosenAU storage.AuthorizedUpstream
	)
	for _, mp := range ordered {
		au := mp.Authorized
		if err := s.ensureDeviceAllowed(ctx, dev, &au); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		cacheKey := cache.BuildUserKey(userID, "item", fmt.Sprintf("%s:%s:%s:%s", au.Upstream.ID, au.Account.ID, virtualItemID, upstreamQuery.Encode()))
		val, fetchErr := s.cachedDo(ctx, cacheKey, itemsCacheTTL, func(loadCtx context.Context) (any, error) {
			var res map[string]any
			callAU := au
			if err := s.callWithAuthRetry(loadCtx, dev, &callAU, ipInfo, func(cc upstream.CallContext) error {
				var callErr error
				res, callErr = s.upClient.GetItem(loadCtx, cc, mp.UpstreamItemID, upstreamQuery)
				return callErr
			}); err != nil {
				return nil, err
			}
			if res == nil {
				res = map[string]any{}
			}
			mappedVLib := s.store.GetMappedVirtualLibraryID(loadCtx, callAU.Upstream.ID, mp.Mapping.UpstreamLibraryID)
			if _, err := s.mapper.RewriteItemWithOptions(loadCtx, callAU.Upstream.ID, s.serverID, res, metadata.RewriteOptions{
				UpstreamLibraryID: mp.Mapping.UpstreamLibraryID,
				VirtualLibraryID:  mappedVLib,
			}); err != nil {
				return nil, err
			}
			return res, nil
		})
		if fetchErr != nil {
			if firstErr == nil {
				firstErr = fetchErr
			}
			s.logger.Warn("GetItem upstream failover",
				"user_id", userID,
				"virtual_item_id", virtualItemID,
				"upstream_id", au.Upstream.ID,
				"err", fetchErr,
			)
			continue
		}
		out = cloneMap(val.(map[string]any))
		chosenAU = au
		break
	}
	if out == nil {
		return nil, firstErr
	}

	s.overlayItemUserData(ctx, userID, chosenAU.Account.AuthMode, out)
	rawMS, hasRawMS := out["MediaSources"].([]any)
	if len(mappings) > 1 && (hasRawMS || isPlayableItemType(stringVal(out["Type"]))) {
		cachedStreams := s.probeAlternateMediaSources(ctx, userID, dev, ipInfo, virtualItemID, chosenAU.Upstream.ID, mappings, altMediaProbeGetItemCap)
		// Re-evaluate scheduler scores once alternate sources' resolution/bitrate are populated.
		_, evalByUp = s.evaluateItemMappingsForScheduler(ctx, dev, virtualItemID, mappings)
		seenMS := make(map[string]struct{}, len(rawMS))
		storedByID := make(map[string]storage.MediaSourceRecord)
		if recs, recErr := s.store.ListMediaSourcesByVirtualItemID(ctx, virtualItemID); recErr == nil {
			for _, rec := range recs {
				storedByID[rec.ID] = rec
			}
		}
		for _, elem := range rawMS {
			if m, ok := elem.(map[string]any); ok {
				if id := stringVal(m["Id"]); id != "" {
					seenMS[id] = struct{}{}
					if rec, found := storedByID[id]; found {
						statusSuffix := ""
						if ev, hasEv := evalByUp[chosenAU.Upstream.ID]; hasEv && !ev.Eligible && strings.Contains(strings.ToLower(ev.ExcludedReason), "quota full") {
							statusSuffix = "Quota Full"
						}
						if lbl := metadata.FormatMediaSourceDisplayName(chosenAU.Upstream.Name, rec, statusSuffix); lbl != "" {
							m["Name"] = lbl
						}
					}
				}
			}
		}
		s.appendAlternateMediaSources(ctx, userID, virtualItemID, chosenAU.Upstream.ID, auths, evalByUp, cachedStreams, "", out, seenMS)
		// Sort GetItem's MediaSources so the live auto-primary upstream appears first even if
		// probing newly discovered a higher-quality source on another upstream.
		if allSources, ok := out["MediaSources"].([]any); ok && len(allSources) > 1 {
			if recs, recErr := s.store.ListMediaSourcesByVirtualItemID(ctx, virtualItemID); recErr == nil {
				recByID := make(map[string]storage.MediaSourceRecord, len(recs))
				for _, rec := range recs {
					recByID[rec.ID] = rec
				}
				sort.SliceStable(allSources, func(i, j int) bool {
					mi, _ := allSources[i].(map[string]any)
					mj, _ := allSources[j].(map[string]any)
					ri, okI := recByID[stringVal(mi["Id"])]
					rj, okJ := recByID[stringVal(mj["Id"])]
					if !okI || !okJ {
						return okI && !okJ
					}
					ei, hasI := evalByUp[ri.UpstreamID]
					ej, hasJ := evalByUp[rj.UpstreamID]
					if hasI && hasJ {
						if ei.Eligible != ej.Eligible {
							return ei.Eligible
						}
						if ei.Eligible && ei.Score != ej.Score {
							return ei.Score > ej.Score
						}
					}
					if ri.Height != rj.Height {
						return ri.Height > rj.Height
					}
					return ri.Bitrate > rj.Bitrate
				})
				out["MediaSources"] = allSources
			}
		}
	}
	return out, nil
}

// GetLatest queries /Users/{uid}/Items/Latest over Relay's Virtual Library Federation.
// Supports ParentId=VirtualLibraryID (serving from local index if synced, else live target fan-out),
// deduplicates identical items across upstreams, and sorts globally by DateCreated DESC.
func (s *Service) GetLatest(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	query url.Values,
) ([]map[string]any, error) {
	auths, err := s.listEnabledAuthorizedUpstreams(ctx, userID)
	if err != nil {
		return nil, err
	}
	if len(auths) == 0 {
		return nil, ErrNoAuthorizedUpstream
	}

	if parentID := findQueryValueCI(query, "ParentId"); parentID != "" {
		if vl, vlErr := s.store.GetVirtualLibrary(ctx, parentID); vlErr == nil && vl != nil {
			if !vl.Enabled || vl.Hidden || !userAllowedForVirtualLibrary(*vl, userID) {
				return nil, metadata.ErrItemUnauthorized
			}
			targets, err := s.resolveAuthorizedTargetsForVirtualLibrary(ctx, userID, *vl, auths)
			if err != nil {
				return nil, err
			}
			if len(targets) == 0 {
				return []map[string]any{}, nil
			}
			if findQueryValueCI(query, "GroupItems") == "" && s.canServeFromLocalIndex(ctx, targets, query) {
				return s.queryLocalIndexLatest(ctx, userID, dev, ipInfo, vl, targets, query)
			}
			return s.queryLatestTargetsLive(ctx, userID, dev, ipInfo, vl.ID, targets, query)
		}
		if s.hasDiscoveredLibrariesForAuths(ctx, auths) {
			return nil, metadata.ErrItemNotFound
		}
	} else {
		targets, err := s.resolveAllAuthorizedMappedTargets(ctx, userID, auths)
		if err != nil {
			return nil, err
		}
		if len(targets) > 0 {
			if findQueryValueCI(query, "GroupItems") == "" && s.canServeFromLocalIndex(ctx, targets, query) {
				return s.queryLocalIndexLatest(ctx, userID, dev, ipInfo, nil, targets, query)
			}
			return s.queryLatestTargetsLive(ctx, userID, dev, ipInfo, "", targets, query)
		}
		if s.hasDiscoveredLibrariesForAuths(ctx, auths) {
			return []map[string]any{}, nil
		}
	}

	au, upstreamQuery, _, isPinned, err := s.prepareUpstreamQuery(ctx, auths, nil, query, []string{"ParentId"}, false)
	if err != nil {
		return nil, err
	}
	if len(auths) == 1 || isPinned || findQueryValueCI(query, "ParentId") != "" {
		return s.fetchLatestSingle(ctx, userID, dev, ipInfo, au, upstreamQuery)
	}

	_, limit := parsePaginationParams(upstreamQuery)
	ensureFieldsInQuery(upstreamQuery, "ProviderIds", "OriginalTitle", "DateCreated", "PremiereDate", "SortName")
	results := fanoutUpstreams(ctx, auths, func(subCtx context.Context, target storage.AuthorizedUpstream) ([]map[string]any, error) {
		return s.fetchLatestSingle(subCtx, userID, dev, ipInfo, target, cloneQuery(upstreamQuery))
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
			s.logger.Warn("multi-upstream partial failure",
				"op", "GetLatest",
				"user_id", userID,
				"upstream_id", r.au.Upstream.ID,
				"upstream_name", r.au.Upstream.Name,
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

func (s *Service) fetchLatestSingle(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	au storage.AuthorizedUpstream,
	upstreamQuery url.Values,
) ([]map[string]any, error) {
	if err := s.ensureDeviceAllowed(ctx, dev, &au); err != nil {
		return nil, err
	}

	cacheKey := cache.BuildUserKey(userID, "latest", fmt.Sprintf("%s:%s:%s", au.Upstream.ID, au.Account.ID, upstreamQuery.Encode()))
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
			if _, err := s.mapper.RewriteItem(loadCtx, callAU.Upstream.ID, s.serverID, item); err != nil {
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

// GetResume queries upstream /Users/{uid}/Items/Resume and rewrites virtual IDs.
// Supports ParentId=VirtualLibraryID and concurrent multi-upstream fan-out with deduplication.
func (s *Service) GetResume(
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

	if parentID := findQueryValueCI(query, "ParentId"); parentID != "" {
		if vl, vlErr := s.store.GetVirtualLibrary(ctx, parentID); vlErr == nil && vl != nil {
			if !vl.Enabled || vl.Hidden || !userAllowedForVirtualLibrary(*vl, userID) {
				return nil, metadata.ErrItemUnauthorized
			}
			targets, err := s.resolveAuthorizedTargetsForVirtualLibrary(ctx, userID, *vl, auths)
			if err != nil {
				return nil, err
			}
			startIndex, limit := parsePaginationParams(query)
			if len(targets) == 0 {
				return map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": startIndex}, nil
			}
			sanitizedQ, _ := sanitizeForwardQuery(query)
			perQ := buildFanoutPageQuery(sanitizedQ, startIndex, limit)
			ensureFieldsInQuery(perQ, "ProviderIds", "OriginalTitle")
			results := fanoutTargets(ctx, targets, func(subCtx context.Context, tgt authorizedLibraryTarget) (map[string]any, error) {
				q := cloneQuery(perQ)
				deleteQueryKeyCI(q, "ParentId")
				q.Set("ParentId", tgt.UpstreamLibraryID)
				return s.fetchResumeSingle(subCtx, userID, dev, ipInfo, tgt.AU, q)
			})
			return s.mergeTargetQueryResults("GetResume", userID, results, "Items", startIndex, limit, func(items []any) {
				sort.SliceStable(items, func(i, j int) bool {
					return itemLastPlayedTime(items[i]).After(itemLastPlayedTime(items[j]))
				})
			}, true)
		}
		if s.hasDiscoveredLibrariesForAuths(ctx, auths) {
			return nil, metadata.ErrItemNotFound
		}
	} else if s.hasDiscoveredLibrariesForAuths(ctx, auths) {
		targets, err := s.resolveAllAuthorizedMappedTargets(ctx, userID, auths)
		if err != nil {
			return nil, err
		}
		startIndex, limit := parsePaginationParams(query)
		if len(targets) == 0 {
			return map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": startIndex}, nil
		}
		targets = s.collapseAuthorizedTargets(ctx, targets)
		sanitizedQ, _ := sanitizeForwardQuery(query)
		perQ := buildFanoutPageQuery(sanitizedQ, startIndex, limit)
		ensureFieldsInQuery(perQ, "ProviderIds", "OriginalTitle")
		results := fanoutTargets(ctx, targets, func(subCtx context.Context, tgt authorizedLibraryTarget) (map[string]any, error) {
			q := cloneQuery(perQ)
			deleteQueryKeyCI(q, "ParentId")
			if tgt.UpstreamLibraryID != "" {
				q.Set("ParentId", tgt.UpstreamLibraryID)
			}
			return s.fetchResumeSingle(subCtx, userID, dev, ipInfo, tgt.AU, q)
		})
		return s.mergeTargetQueryResults("GetResume", userID, results, "Items", startIndex, limit, func(items []any) {
			sort.SliceStable(items, func(i, j int) bool {
				return itemLastPlayedTime(items[i]).After(itemLastPlayedTime(items[j]))
			})
		}, true)
	}

	au, upstreamQuery, _, isPinned, err := s.prepareUpstreamQuery(ctx, auths, nil, query, []string{"ParentId"}, false)
	if err != nil {
		return nil, err
	}
	if len(auths) == 1 || isPinned {
		return s.fetchResumeSingle(ctx, userID, dev, ipInfo, au, upstreamQuery)
	}

	startIndex, limit := parsePaginationParams(upstreamQuery)
	perUpQuery := buildFanoutPageQuery(upstreamQuery, startIndex, limit)
	ensureFieldsInQuery(perUpQuery, "ProviderIds", "OriginalTitle")
	results := fanoutUpstreams(ctx, auths, func(subCtx context.Context, target storage.AuthorizedUpstream) (map[string]any, error) {
		return s.fetchResumeSingle(subCtx, userID, dev, ipInfo, target, cloneQuery(perUpQuery))
	})
	return s.mergeFanoutQueryResults("GetResume", userID, results, "Items", startIndex, limit, func(items []any) {
		sort.SliceStable(items, func(i, j int) bool {
			return itemLastPlayedTime(items[i]).After(itemLastPlayedTime(items[j]))
		})
	}, true)
}

func (s *Service) fetchResumeSingle(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	au storage.AuthorizedUpstream,
	upstreamQuery url.Values,
) (map[string]any, error) {
	if err := s.ensureDeviceAllowed(ctx, dev, &au); err != nil {
		return nil, err
	}

	cacheKey := cache.BuildUserKey(userID, "resume", fmt.Sprintf("%s:%s:%s", au.Upstream.ID, au.Account.ID, upstreamQuery.Encode()))
	val, err := s.cachedDo(ctx, cacheKey, resumeCacheTTL, func(loadCtx context.Context) (any, error) {
		var res map[string]any
		callAU := au
		if err := s.callWithAuthRetry(loadCtx, dev, &callAU, ipInfo, func(cc upstream.CallContext) error {
			var callErr error
			res, callErr = s.upClient.GetResumeItems(loadCtx, cc, upstreamQuery)
			return callErr
		}); err != nil {
			return nil, err
		}
		if res == nil {
			res = map[string]any{"Items": []any{}, "TotalRecordCount": 0}
		}
		if err := s.mapper.RewriteQueryResult(loadCtx, callAU.Upstream.ID, s.serverID, res); err != nil {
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

// GetSeasons resolves virtualSeriesID across ALL authorized upstreams holding that deduplicated
// series, merges and deduplicates seasons into unified persistent virtual Season IDs, and sorts
// globally by Season IndexNumber.
func (s *Service) GetSeasons(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	virtualSeriesID string,
	query url.Values,
) (map[string]any, error) {
	auths, err := s.listEnabledAuthorizedUpstreams(ctx, userID)
	if err != nil {
		return nil, err
	}
	if len(auths) == 0 {
		return nil, ErrNoAuthorizedUpstream
	}
	seriesMappings, err := s.resolveAuthorizedItemMappings(ctx, userID, virtualSeriesID, auths)
	if err != nil {
		return nil, err
	}
	ordered := sortMappingsByHealthAndPriority(seriesMappings)
	upstreamQuery, _ := sanitizeForwardQuery(query)
	startIndex, limit := parsePaginationParams(upstreamQuery)

	fetchOne := func(subCtx context.Context, mp metadata.ResolvedMapping, q url.Values) (map[string]any, error) {
		au := mp.Authorized
		if err := s.ensureDeviceAllowed(subCtx, dev, &au); err != nil {
			return nil, err
		}
		cacheKey := cache.BuildUserKey(userID, "seasons", fmt.Sprintf("%s:%s:%s:%s", au.Upstream.ID, au.Account.ID, virtualSeriesID, q.Encode()))
		val, err := s.cachedDo(subCtx, cacheKey, seasonsCacheTTL, func(loadCtx context.Context) (any, error) {
			var res map[string]any
			callAU := au
			if err := s.callWithAuthRetry(loadCtx, dev, &callAU, ipInfo, func(cc upstream.CallContext) error {
				var callErr error
				res, callErr = s.upClient.GetShowSeasons(loadCtx, cc, mp.UpstreamItemID, q)
				return callErr
			}); err != nil {
				return nil, err
			}
			if res == nil {
				res = map[string]any{"Items": []any{}, "TotalRecordCount": 0}
			}
			if err := s.mapper.RewriteQueryResultWithOptions(loadCtx, callAU.Upstream.ID, s.serverID, res, metadata.RewriteOptions{
				UpstreamLibraryID: mp.Mapping.UpstreamLibraryID,
				KnownSeriesVID:    virtualSeriesID,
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
		return fetchOne(ctx, ordered[0], cloneQuery(upstreamQuery))
	}

	perQ := buildFanoutPageQuery(upstreamQuery, startIndex, limit)
	type seasonRes struct {
		mp  metadata.ResolvedMapping
		val map[string]any
		err error
	}
	results := make([]seasonRes, len(ordered))
	var wg sync.WaitGroup
	for i, mp := range ordered {
		results[i].mp = mp
		wg.Add(1)
		go func(idx int, m metadata.ResolvedMapping) {
			defer wg.Done()
			subCtx, cancel := context.WithTimeout(ctx, fanoutTimeoutForUpstream(m.Authorized.Upstream))
			defer cancel()
			val, err := fetchOne(subCtx, m, cloneQuery(perQ))
			results[idx].val = val
			results[idx].err = err
		}(i, mp)
	}
	wg.Wait()

	var (
		successCount int
		firstErr     error
	)
	merged := make([]any, 0)
	seen := make(map[string]struct{})
	for _, r := range results {
		if r.err != nil {
			if firstErr == nil {
				firstErr = r.err
			}
			s.logger.Warn("GetSeasons partial failure",
				"user_id", userID,
				"series_id", virtualSeriesID,
				"upstream_id", r.mp.Authorized.Upstream.ID,
				"err", r.err,
			)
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

	sortMergedItems(merged, "IndexNumber", false)
	paged := sliceAny(merged, startIndex, limit)
	return map[string]any{
		"Items":            paged,
		"TotalRecordCount": len(merged),
		"StartIndex":       startIndex,
	}, nil
}

// GetEpisodes resolves virtualSeriesID (and optional virtual SeasonId) across ALL authorized
// upstreams holding that series, merges and deduplicates episodes into unified persistent virtual
// Episode IDs, and sorts globally by (SeasonNumber, EpisodeNumber).
func (s *Service) GetEpisodes(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	virtualSeriesID string,
	query url.Values,
) (map[string]any, error) {
	auths, err := s.listEnabledAuthorizedUpstreams(ctx, userID)
	if err != nil {
		return nil, err
	}
	if len(auths) == 0 {
		return nil, ErrNoAuthorizedUpstream
	}
	seriesMappings, err := s.resolveAuthorizedItemMappings(ctx, userID, virtualSeriesID, auths)
	if err != nil {
		return nil, err
	}
	ordered := sortMappingsByHealthAndPriority(seriesMappings)

	seasonParam := findQueryValueCI(query, "SeasonId")
	seasonUpByUpID := make(map[string]string)
	var knownSeasonVID string
	if seasonParam != "" {
		seasonMappings, seasonErr := s.resolveAuthorizedItemMappings(ctx, userID, seasonParam, auths)
		if errors.Is(seasonErr, metadata.ErrItemUnauthorized) {
			return nil, metadata.ErrItemUnauthorized
		}
		if seasonErr == nil && len(seasonMappings) > 0 {
			knownSeasonVID = seasonParam
			for _, sm := range seasonMappings {
				seasonUpByUpID[sm.Authorized.Upstream.ID] = sm.UpstreamItemID
			}
			common := make([]metadata.ResolvedMapping, 0, len(ordered))
			for _, ser := range ordered {
				if _, ok := seasonUpByUpID[ser.Authorized.Upstream.ID]; ok {
					common = append(common, ser)
				}
			}
			if len(common) > 0 {
				ordered = common
			}
		}
	}

	sanitizedQ, _ := sanitizeForwardQuery(query)
	startIndex, limit := parsePaginationParams(sanitizedQ)
	sortBy := findQueryValueCI(sanitizedQ, "SortBy")
	sortOrder := strings.ToLower(findQueryValueCI(sanitizedQ, "SortOrder"))
	desc := sortOrder == "descending" || sortOrder == "desc"

	fetchOne := func(subCtx context.Context, mp metadata.ResolvedMapping, q url.Values) (map[string]any, error) {
		au := mp.Authorized
		if err := s.ensureDeviceAllowed(subCtx, dev, &au); err != nil {
			return nil, err
		}
		if seasonParam != "" {
			if upSeasonID, ok := seasonUpByUpID[au.Upstream.ID]; ok {
				deleteQueryKeyCI(q, "SeasonId")
				q.Set("SeasonId", upSeasonID)
			}
		}
		cacheKey := cache.BuildUserKey(userID, "episodes", fmt.Sprintf("%s:%s:%s:%s", au.Upstream.ID, au.Account.ID, virtualSeriesID, q.Encode()))
		val, err := s.cachedDo(subCtx, cacheKey, itemsCacheTTL, func(loadCtx context.Context) (any, error) {
			var res map[string]any
			callAU := au
			if err := s.callWithAuthRetry(loadCtx, dev, &callAU, ipInfo, func(cc upstream.CallContext) error {
				var callErr error
				res, callErr = s.upClient.GetShowEpisodes(loadCtx, cc, mp.UpstreamItemID, q)
				return callErr
			}); err != nil {
				return nil, err
			}
			if res == nil {
				res = map[string]any{"Items": []any{}, "TotalRecordCount": 0}
			}
			if err := s.mapper.RewriteQueryResultWithOptions(loadCtx, callAU.Upstream.ID, s.serverID, res, metadata.RewriteOptions{
				UpstreamLibraryID: mp.Mapping.UpstreamLibraryID,
				KnownSeriesVID:    virtualSeriesID,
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
	ensureFieldsInQuery(perQ, "ProviderIds", "OriginalTitle", "Overview")
	type epRes struct {
		mp  metadata.ResolvedMapping
		val map[string]any
		err error
	}
	results := make([]epRes, len(ordered))
	var wg sync.WaitGroup
	for i, mp := range ordered {
		results[i].mp = mp
		wg.Add(1)
		go func(idx int, m metadata.ResolvedMapping) {
			defer wg.Done()
			subCtx, cancel := context.WithTimeout(ctx, fanoutTimeoutForUpstream(m.Authorized.Upstream))
			defer cancel()
			val, err := fetchOne(subCtx, m, cloneQuery(perQ))
			results[idx].val = val
			results[idx].err = err
		}(i, mp)
	}
	wg.Wait()

	var (
		successCount int
		firstErr     error
	)
	merged := make([]any, 0)
	seen := make(map[string]struct{})
	for _, r := range results {
		if r.err != nil {
			if firstErr == nil {
				firstErr = r.err
			}
			s.logger.Warn("GetEpisodes partial failure",
				"user_id", userID,
				"series_id", virtualSeriesID,
				"upstream_id", r.mp.Authorized.Upstream.ID,
				"err", r.err,
			)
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
	if effectiveSort == "" {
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

// GetNextUp queries upstream /Shows/NextUp, supporting ParentId=VirtualLibraryID and translating
// optional virtual SeriesId params with deduplicated multi-upstream fan-out.
func (s *Service) GetNextUp(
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

	if parentID := findQueryValueCI(query, "ParentId"); parentID != "" {
		if vl, vlErr := s.store.GetVirtualLibrary(ctx, parentID); vlErr == nil && vl != nil {
			if !vl.Enabled || vl.Hidden || !userAllowedForVirtualLibrary(*vl, userID) {
				return nil, metadata.ErrItemUnauthorized
			}
			targets, err := s.resolveAuthorizedTargetsForVirtualLibrary(ctx, userID, *vl, auths)
			if err != nil {
				return nil, err
			}
			startIndex, limit := parsePaginationParams(query)
			if len(targets) == 0 {
				return map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": startIndex}, nil
			}
			sanitizedQ, _ := sanitizeForwardQuery(query)
			perQ := buildFanoutPageQuery(sanitizedQ, startIndex, limit)
			ensureFieldsInQuery(perQ, "ProviderIds", "OriginalTitle")
			results := fanoutTargets(ctx, targets, func(subCtx context.Context, tgt authorizedLibraryTarget) (map[string]any, error) {
				q := cloneQuery(perQ)
				deleteQueryKeyCI(q, "ParentId")
				q.Set("ParentId", tgt.UpstreamLibraryID)
				return s.fetchNextUpSingle(subCtx, userID, dev, ipInfo, tgt.AU, q)
			})
			return s.mergeTargetQueryResults("GetNextUp", userID, results, "Items", startIndex, limit, nil, true)
		}
		if s.hasDiscoveredLibrariesForAuths(ctx, auths) {
			return nil, metadata.ErrItemNotFound
		}
	} else if findQueryValueCI(query, "SeriesId") == "" && s.hasDiscoveredLibrariesForAuths(ctx, auths) {
		targets, err := s.resolveAllAuthorizedMappedTargets(ctx, userID, auths)
		if err != nil {
			return nil, err
		}
		startIndex, limit := parsePaginationParams(query)
		if len(targets) == 0 {
			return map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": startIndex}, nil
		}
		targets = s.collapseAuthorizedTargets(ctx, targets)
		sanitizedQ, _ := sanitizeForwardQuery(query)
		perQ := buildFanoutPageQuery(sanitizedQ, startIndex, limit)
		ensureFieldsInQuery(perQ, "ProviderIds", "OriginalTitle")
		results := fanoutTargets(ctx, targets, func(subCtx context.Context, tgt authorizedLibraryTarget) (map[string]any, error) {
			q := cloneQuery(perQ)
			deleteQueryKeyCI(q, "ParentId")
			if tgt.UpstreamLibraryID != "" {
				q.Set("ParentId", tgt.UpstreamLibraryID)
			}
			return s.fetchNextUpSingle(subCtx, userID, dev, ipInfo, tgt.AU, q)
		})
		return s.mergeTargetQueryResults("GetNextUp", userID, results, "Items", startIndex, limit, nil, true)
	}

	au, upstreamQuery, _, isPinned, err := s.prepareUpstreamQuery(ctx, auths, nil, query, []string{"ParentId", "SeriesId"}, false)
	if err != nil {
		return nil, err
	}
	if len(auths) == 1 || isPinned {
		return s.fetchNextUpSingle(ctx, userID, dev, ipInfo, au, upstreamQuery)
	}

	startIndex, limit := parsePaginationParams(upstreamQuery)
	perUpQuery := buildFanoutPageQuery(upstreamQuery, startIndex, limit)
	ensureFieldsInQuery(perUpQuery, "ProviderIds", "OriginalTitle")
	results := fanoutUpstreams(ctx, auths, func(subCtx context.Context, target storage.AuthorizedUpstream) (map[string]any, error) {
		return s.fetchNextUpSingle(subCtx, userID, dev, ipInfo, target, cloneQuery(perUpQuery))
	})
	return s.mergeFanoutQueryResults("GetNextUp", userID, results, "Items", startIndex, limit, nil, true)
}

func (s *Service) fetchNextUpSingle(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	au storage.AuthorizedUpstream,
	upstreamQuery url.Values,
) (map[string]any, error) {
	if err := s.ensureDeviceAllowed(ctx, dev, &au); err != nil {
		return nil, err
	}

	cacheKey := cache.BuildUserKey(userID, "nextup", fmt.Sprintf("%s:%s:%s", au.Upstream.ID, au.Account.ID, upstreamQuery.Encode()))
	val, err := s.cachedDo(ctx, cacheKey, resumeCacheTTL, func(loadCtx context.Context) (any, error) {
		var res map[string]any
		callAU := au
		if err := s.callWithAuthRetry(loadCtx, dev, &callAU, ipInfo, func(cc upstream.CallContext) error {
			var callErr error
			res, callErr = s.upClient.GetNextUp(loadCtx, cc, upstreamQuery)
			return callErr
		}); err != nil {
			return nil, err
		}
		if res == nil {
			res = map[string]any{"Items": []any{}, "TotalRecordCount": 0}
		}
		if err := s.mapper.RewriteQueryResult(loadCtx, callAU.Upstream.ID, s.serverID, res); err != nil {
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

// GetSearchHints queries upstream /Search/Hints and deduplicates returned SearchHints across
// upstreams into unified persistent virtual IDs. Supports ParentId=VirtualLibraryID.
func (s *Service) GetSearchHints(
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

	if parentID := findQueryValueCI(query, "ParentId"); parentID != "" {
		if vl, vlErr := s.store.GetVirtualLibrary(ctx, parentID); vlErr == nil && vl != nil {
			if !vl.Enabled || vl.Hidden || !userAllowedForVirtualLibrary(*vl, userID) {
				return nil, metadata.ErrItemUnauthorized
			}
			targets, err := s.resolveAuthorizedTargetsForVirtualLibrary(ctx, userID, *vl, auths)
			if err != nil {
				return nil, err
			}
			startIndex, limit := parsePaginationParams(query)
			if len(targets) == 0 {
				return map[string]any{"SearchHints": []any{}, "TotalRecordCount": 0}, nil
			}
			sanitizedQ, _ := sanitizeForwardQuery(query)
			perQ := buildFanoutPageQuery(sanitizedQ, startIndex, limit)
			results := fanoutTargets(ctx, targets, func(subCtx context.Context, tgt authorizedLibraryTarget) (map[string]any, error) {
				q := cloneQuery(perQ)
				deleteQueryKeyCI(q, "ParentId")
				q.Set("ParentId", tgt.UpstreamLibraryID)
				return s.fetchSearchHintsSingle(subCtx, userID, dev, ipInfo, tgt.AU, q)
			})
			return s.mergeTargetQueryResults("GetSearchHints", userID, results, "SearchHints", startIndex, limit, nil, false)
		}
		if s.hasDiscoveredLibrariesForAuths(ctx, auths) {
			return nil, metadata.ErrItemNotFound
		}
	} else if s.hasDiscoveredLibrariesForAuths(ctx, auths) {
		targets, err := s.resolveAllAuthorizedMappedTargets(ctx, userID, auths)
		if err != nil {
			return nil, err
		}
		startIndex, limit := parsePaginationParams(query)
		if len(targets) == 0 {
			return map[string]any{"SearchHints": []any{}, "TotalRecordCount": 0}, nil
		}
		targets = s.collapseAuthorizedTargets(ctx, targets)
		sanitizedQ, _ := sanitizeForwardQuery(query)
		perQ := buildFanoutPageQuery(sanitizedQ, startIndex, limit)
		results := fanoutTargets(ctx, targets, func(subCtx context.Context, tgt authorizedLibraryTarget) (map[string]any, error) {
			q := cloneQuery(perQ)
			deleteQueryKeyCI(q, "ParentId")
			if tgt.UpstreamLibraryID != "" {
				q.Set("ParentId", tgt.UpstreamLibraryID)
			}
			return s.fetchSearchHintsSingle(subCtx, userID, dev, ipInfo, tgt.AU, q)
		})
		return s.mergeTargetQueryResults("GetSearchHints", userID, results, "SearchHints", startIndex, limit, nil, false)
	}

	au, upstreamQuery, _, isPinned, err := s.prepareUpstreamQuery(ctx, auths, nil, query, []string{"ParentId"}, false)
	if err != nil {
		return nil, err
	}
	if len(auths) == 1 || isPinned {
		return s.fetchSearchHintsSingle(ctx, userID, dev, ipInfo, au, upstreamQuery)
	}

	startIndex, limit := parsePaginationParams(upstreamQuery)
	perUpQuery := buildFanoutPageQuery(upstreamQuery, startIndex, limit)
	results := fanoutUpstreams(ctx, auths, func(subCtx context.Context, target storage.AuthorizedUpstream) (map[string]any, error) {
		return s.fetchSearchHintsSingle(subCtx, userID, dev, ipInfo, target, cloneQuery(perUpQuery))
	})
	return s.mergeFanoutQueryResults("GetSearchHints", userID, results, "SearchHints", startIndex, limit, nil, false)
}

func (s *Service) fetchSearchHintsSingle(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	au storage.AuthorizedUpstream,
	upstreamQuery url.Values,
) (map[string]any, error) {
	if err := s.ensureDeviceAllowed(ctx, dev, &au); err != nil {
		return nil, err
	}

	cacheKey := cache.BuildUserKey(userID, "search", fmt.Sprintf("%s:%s:%s", au.Upstream.ID, au.Account.ID, upstreamQuery.Encode()))
	val, err := s.cachedDo(ctx, cacheKey, searchCacheTTL, func(loadCtx context.Context) (any, error) {
		var res map[string]any
		callAU := au
		if err := s.callWithAuthRetry(loadCtx, dev, &callAU, ipInfo, func(cc upstream.CallContext) error {
			var callErr error
			res, callErr = s.upClient.GetSearchHints(loadCtx, cc, upstreamQuery)
			return callErr
		}); err != nil {
			return nil, err
		}
		if res == nil {
			res = map[string]any{"SearchHints": []any{}, "TotalRecordCount": 0}
		}
		if err := s.mapper.RewriteSearchHints(loadCtx, callAU.Upstream.ID, res); err != nil {
			return nil, err
		}
		return res, nil
	})
	if err != nil {
		return nil, err
	}
	return cloneMap(val.(map[string]any)), nil
}

// ResolvePlayback resolves authorized upstreams for virtualItemID, schedules an eligible source,
// fetches upstream PlaybackInfo, rewrites MediaSources and PlaySessionId, atomically reserves
// playback quota, and returns a bound session + rewritten PlaybackInfo response.
func (s *Service) ResolvePlayback(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	virtualItemID string,
	query url.Values,
	reqBody []byte,
	urlPrefix string,
) (*PlaybackResolution, error) {
	return s.resolvePlayback(ctx, userID, dev, ipInfo, virtualItemID, query, reqBody, urlPrefix, false)
}

// ResolveDownload behaves like ResolvePlayback but strictly requires can_download permission on
// the selected upstream source.
func (s *Service) ResolveDownload(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	virtualItemID string,
	query url.Values,
	reqBody []byte,
	urlPrefix string,
) (*PlaybackResolution, error) {
	return s.resolvePlayback(ctx, userID, dev, ipInfo, virtualItemID, query, reqBody, urlPrefix, true)
}

func (s *Service) resolvePlayback(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	virtualItemID string,
	query url.Values,
	reqBody []byte,
	urlPrefix string,
	requireDownload bool,
) (*PlaybackResolution, error) {
	if dev == nil || strings.TrimSpace(dev.ID) == "" {
		return nil, errors.New("registered device is required for playback")
	}
	if dev.UserID != userID {
		return nil, device.ErrDeviceUnauthorized
	}
	if dev.IsBlocked {
		return nil, device.ErrDeviceBlocked
	}

	// 1. Resolve authorized mappings for virtualItemID strictly for userID (enforcing upstream,
	// library scope, and Virtual Library access boundaries).
	auths, err := s.store.ListAuthorizedUpstreamsForUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	mappings, err := s.resolveAuthorizedItemMappings(ctx, userID, virtualItemID, auths)
	if err != nil {
		return nil, err
	}

	requestedVirtualMSID := extractRequestedMediaSourceID(query, reqBody)
	var requestedMSRec *storage.MediaSourceRecord
	var pinnedMapping *metadata.ResolvedMapping
	if requestedVirtualMSID != "" {
		if msRec, msErr := s.store.GetMediaSourceByID(ctx, requestedVirtualMSID); msErr == nil && msRec.VirtualItemID == virtualItemID {
			requestedMSRec = msRec
			// Authorize strictly against the exact (upstream_id, upstream_item_id) mapping before
			// mutating or releasing any existing playback session.
			for i := range mappings {
				if mappings[i].Authorized.Upstream.ID == msRec.UpstreamID &&
					mappings[i].UpstreamItemID == msRec.UpstreamItemID {
					mCopy := mappings[i]
					pinnedMapping = &mCopy
					break
				}
			}
			if pinnedMapping == nil {
				return nil, metadata.ErrItemUnauthorized
			}
		}
	}

	// 2. Build scheduler.Candidate list using live session counts and device authorizations.
	activeSessions, err := s.store.ListPlaybackSessions(ctx, true, "", 0)
	if err != nil {
		return nil, err
	}
	devAuths, err := s.store.ListDeviceAuthorizations(ctx, dev.ID)
	if err != nil {
		return nil, err
	}
	devAuthByAcc := make(map[string]*storage.DeviceAuthorization, len(devAuths))
	for i := range devAuths {
		da := devAuths[i]
		devAuthByAcc[da.UpstreamAccountID] = &da
	}

	// Only release an unused 'reserved' session for the exact same (user, device, item) AFTER
	// validating that the requested replacement source belongs to an authorized, enabled,
	// non-offline target mapping and authorized device.
	if requestedMSRec != nil && pinnedMapping != nil && s.sessMgr != nil {
		au := pinnedMapping.Authorized
		da := devAuthByAcc[au.Account.ID]
		targetBasicOK := au.Permission.Enabled && au.Permission.CanPlayback &&
			(!requireDownload || au.Permission.CanDownload) &&
			au.Upstream.Enabled && au.Account.Enabled &&
			au.Account.Status != "disabled" && au.Account.Status != "auth_failed" && au.Account.Status != "token_expired" &&
			au.Health.Status != "offline" &&
			(da == nil || (da.Status != "unauthorized" && da.Status != "revoked"))
		if targetBasicOK {
			filtered := activeSessions[:0]
			for _, ps := range activeSessions {
				if ps.State == "reserved" && ps.BytesSent == 0 &&
					ps.UserID == userID && ps.DeviceID == dev.ID &&
					ps.VirtualItemID == virtualItemID &&
					ps.VirtualMediaSourceID != requestedMSRec.ID {
					if termErr := s.sessMgr.TerminateByUser(ctx, ps.ID, userID); termErr == nil {
						continue
					}
				}
				filtered = append(filtered, ps)
			}
			activeSessions = filtered
		}
	}
	upActive := make(map[string]int, len(activeSessions))
	accActive := make(map[string]int, len(activeSessions))
	for _, ps := range activeSessions {
		upActive[ps.UpstreamID]++
		accActive[ps.UpstreamAccountID]++
	}

	storedSources, _ := s.store.ListMediaSourcesByVirtualItemID(ctx, virtualItemID)
	bestBitrateByPair := make(map[string]int64)
	bestHeightByPair := make(map[string]int)
	for _, ms := range storedSources {
		pairKey := ms.UpstreamID + ":" + ms.UpstreamItemID
		if ms.Bitrate > bestBitrateByPair[pairKey] {
			bestBitrateByPair[pairKey] = ms.Bitrate
		}
		if ms.Height > bestHeightByPair[pairKey] {
			bestHeightByPair[pairKey] = ms.Height
		}
	}

	candidateMappings := mappings
	pinnedUpstreamID := ""
	if pinnedMapping != nil {
		candidateMappings = []metadata.ResolvedMapping{*pinnedMapping}
		pinnedUpstreamID = pinnedMapping.Authorized.Upstream.ID
	}

	now := time.Now().UTC()
	candidates := make([]scheduler.Candidate, 0, len(candidateMappings))
	for _, mp := range candidateMappings {
		pairKey := mp.Authorized.Upstream.ID + ":" + mp.UpstreamItemID
		dirElig, dirStatus := upstreamDirectRedirectHint(mp.Authorized.Upstream, s.globalTransportDefaultMode(ctx), now)
		candidates = append(candidates, scheduler.Candidate{
			Authorized:             mp.Authorized,
			UpstreamItemID:         mp.UpstreamItemID,
			DeviceAuth:             devAuthByAcc[mp.Authorized.Account.ID],
			ActiveUpstreamSessions: upActive[mp.Authorized.Upstream.ID],
			ActiveAccountSessions:  accActive[mp.Authorized.Account.ID],
			Bitrate:                bestBitrateByPair[pairKey],
			Height:                 bestHeightByPair[pairKey],
			DirectRedirectEligible: dirElig,
			DirectRedirectStatus:   dirStatus,
		})
	}

	// 3 & 4. Evaluate scheduler constraints, query upstream PlaybackInfo, and fail over across
	// alternate eligible upstreams when an upstream returns a runtime failure or empty sources.
	policy := scheduler.Policy{
		Mode:            scheduler.ModeAuto,
		RequireDownload: requireDownload,
	}
	if pinnedUpstreamID != "" {
		policy = scheduler.Policy{
			Mode:               scheduler.ModeSelect,
			SelectedUpstreamID: pinnedUpstreamID,
			RequireDownload:    requireDownload,
		}
	}

	remaining := make([]scheduler.Candidate, len(candidates))
	copy(remaining, candidates)

	var (
		decision       scheduler.Decision
		chosen         storage.AuthorizedUpstream
		upstreamItemID string
		pbResp         map[string]any
		rawSources     []any
		lastErr        error
		lastDecision   scheduler.Decision
		attempted      int
	)

	for len(remaining) > 0 {
		dec, selErr := scheduler.Select(policy, remaining)
		if selErr != nil {
			if attempted > 0 && lastErr != nil {
				return &PlaybackResolution{Decision: lastDecision}, lastErr
			}
			return &PlaybackResolution{Decision: dec}, selErr
		}
		attempted++
		decision = dec
		lastDecision = dec
		chosen = decision.Selected.Authorized
		upstreamItemID = decision.Selected.UpstreamItemID

		upstreamQuery, upstreamBody := preparePlaybackRequest(query, reqBody, chosen.Upstream.ID, requestedMSRec)
		var respMap map[string]any
		callErr := s.callWithAuthRetry(ctx, dev, &chosen, ipInfo, func(cc upstream.CallContext) error {
			var innerErr error
			respMap, innerErr = s.upClient.GetPlaybackInfo(ctx, cc, upstreamItemID, upstreamQuery, upstreamBody)
			return innerErr
		})
		if callErr == nil {
			if respMap == nil {
				respMap = map[string]any{}
			}
			srcs, ok := respMap["MediaSources"].([]any)
			if ok && len(srcs) > 0 {
				pbResp = respMap
				rawSources = srcs
				break
			}
			callErr = errors.New("upstream playback info returned no media sources")
		}

		lastErr = callErr
		// If the user explicitly pinned a specific upstream MediaSourceId, do not silently
		// switch to a different upstream on failure.
		if pinnedUpstreamID != "" || len(remaining) <= 1 {
			return &PlaybackResolution{Decision: decision}, callErr
		}

		s.logger.Warn("playback failover: primary upstream failed, trying next eligible source",
			"user_id", userID,
			"virtual_item_id", virtualItemID,
			"failed_upstream_id", chosen.Upstream.ID,
			"failed_upstream_name", chosen.Upstream.Name,
			"err", callErr,
		)
		nextRemaining := make([]scheduler.Candidate, 0, len(remaining)-1)
		for _, c := range remaining {
			if c.Authorized.Upstream.ID != chosen.Upstream.ID {
				nextRemaining = append(nextRemaining, c)
			}
		}
		remaining = nextRemaining
	}
	if len(rawSources) == 0 {
		if lastErr != nil {
			return &PlaybackResolution{Decision: lastDecision}, lastErr
		}
		return &PlaybackResolution{Decision: decision}, errors.New("upstream playback info returned no media sources")
	}

	upstreamPlaySessionID := stringVal(pbResp["PlaySessionId"])

	type rewrittenSource struct {
		rec          *storage.MediaSourceRecord
		ms           map[string]any
		rawDirectURL string
		rawHeaders   http.Header
	}
	rewritten := make([]rewrittenSource, 0, len(rawSources))
	for _, rawMS := range rawSources {
		msMap, ok := rawMS.(map[string]any)
		if !ok || msMap == nil {
			continue
		}
		// Capture upstream's DirectStreamUrl before RewriteMediaSource/SanitizeMediaSource strips it.
		rawDirectURL := strings.TrimSpace(stringVal(msMap["DirectStreamUrl"]))
		rawHeaders := extractRequiredHTTPHeaders(msMap)
		rec, err := s.mapper.RewriteMediaSource(ctx, virtualItemID, chosen.Upstream.ID, upstreamItemID, msMap)
		if err != nil {
			return &PlaybackResolution{Decision: decision}, fmt.Errorf("rewrite media source: %w", err)
		}
		if rec == nil {
			continue
		}
		rewritten = append(rewritten, rewrittenSource{
			rec:          rec,
			ms:           msMap,
			rawDirectURL: rawDirectURL,
			rawHeaders:   rawHeaders,
		})
	}
	if len(rewritten) == 0 {
		return &PlaybackResolution{Decision: decision}, errors.New("upstream playback info returned no valid media sources")
	}

	selected := rewritten[0]
	if requestedVirtualMSID != "" {
		matchedRequested := false
		for _, item := range rewritten {
			if item.rec.ID == requestedVirtualMSID ||
				(requestedMSRec != nil && item.rec.UpstreamMediaSourceID == requestedMSRec.UpstreamMediaSourceID) {
				selected = item
				matchedRequested = true
				break
			}
		}
		if requestedMSRec != nil && !matchedRequested {
			return &PlaybackResolution{Decision: decision}, errors.New("requested media source is no longer available on upstream")
		}
	}

	var itemTitle string
	var runtimeTicks int64
	if vi, viErr := s.store.GetVirtualItem(ctx, virtualItemID); viErr == nil && vi != nil {
		itemTitle = vi.Title
		runtimeTicks = vi.RuntimeTicks
	}
	if runtimeTicks <= 0 {
		runtimeTicks = int64Val(selected.ms["RunTimeTicks"])
	}
	if itemTitle == "" {
		itemTitle = stringVal(selected.ms["Name"])
		if itemTitle == "" {
			itemTitle = virtualItemID
		}
	}

	// 6. Determine forwarded client IP and honest per-session ip_forward_status.
	// Never copy historical upstream diagnostic verification onto an unobserved playback session.
	forwardedIP, ipStatus := clientip.ApplyUpstreamForwardHeaders(http.Header{}, ipInfo, clientip.ForwardPolicy{
		Mode:          chosen.Upstream.ClientIPMode,
		ForwardRealIP: chosen.Upstream.ForwardRealIP,
	})

	// 7. Atomically reserve playback quota and bind playback session.
	sess, err := s.sessMgr.CreateBoundSession(ctx, &storage.PlaybackSession{
		UserID:                userID,
		DeviceID:              dev.ID,
		VirtualItemID:         virtualItemID,
		VirtualMediaSourceID:  selected.rec.ID,
		UpstreamID:            chosen.Upstream.ID,
		UpstreamAccountID:     chosen.Account.ID,
		UpstreamItemID:        upstreamItemID,
		UpstreamMediaSourceID: selected.rec.UpstreamMediaSourceID,
		UpstreamPlaySessionID: upstreamPlaySessionID,
		StreamContainer:       selected.rec.Container,
		ItemTitle:             itemTitle,
		PlayMethod:            "DirectStream",
		RuntimeTicks:          runtimeTicks,
		Bitrate:               selected.rec.Bitrate,
		ClientRealIP:          ipInfo.ClientRealIP,
		RelayInboundIP:        ipInfo.RelayInboundIP,
		ForwardedClientIP:     forwardedIP,
		IPForwardStatus:       ipStatus,
		RouteReason:           decision.Reason,
	})
	if err != nil {
		return &PlaybackResolution{Decision: decision}, err
	}
	if boundURL := bindableUpstreamDirectURL(selected.rawDirectURL); boundURL != "" || len(selected.rawHeaders) > 0 {
		s.sessMgr.SetUpstreamStreamBinding(sess.ID, boundURL, selected.rawHeaders)
	}

	// 8. Rewrite PlaySessionId and each MediaSource's DirectStreamUrl, stripping upstream URLs/tokens.
	prefix := strings.TrimRight(strings.TrimSpace(urlPrefix), "/")
	pbResp["PlaySessionId"] = sess.ID

	seenMSIDs := make(map[string]struct{}, len(rewritten))
	for _, item := range rewritten {
		seenMSIDs[item.rec.ID] = struct{}{}
		streamSegment := "stream"
		if container := sanitizeContainer(item.rec.Container); container != "" {
			streamSegment = "stream." + container
		}
		var directURL string
		if item.rec.ID == selected.rec.ID {
			directURL = fmt.Sprintf("%s/Videos/%s/%s?Static=true&MediaSourceId=%s&PlaySessionId=%s",
				prefix,
				url.PathEscape(virtualItemID),
				streamSegment,
				url.QueryEscape(item.rec.ID),
				url.QueryEscape(sess.ID),
			)
		} else {
			// Alternate sources omit the bound session ID so selecting them triggers a fresh
			// session binding instead of failing affinity validation.
			directURL = fmt.Sprintf("%s/Videos/%s/%s?Static=true&MediaSourceId=%s",
				prefix,
				url.PathEscape(virtualItemID),
				streamSegment,
				url.QueryEscape(item.rec.ID),
			)
		}

		metadata.SanitizeMediaSource(item.ms, prefix, virtualItemID, item.rec.ID)
		item.ms["DirectStreamUrl"] = directURL
		if len(mappings) > 1 {
			if lbl := metadata.FormatMediaSourceDisplayName(chosen.Upstream.Name, *item.rec, ""); lbl != "" {
				item.ms["Name"] = lbl
			}
		}
	}

	// Include sanitized alternate MediaSources from other authorized upstreams holding the same
	// deduplicated virtual item (probing missing upstreams concurrently with tight timeouts, and
	// omitting the active PlaySessionId so selecting an alternate upstream binds cleanly).
	if len(mappings) > 1 {
		cachedStreams := s.probeAlternateMediaSources(ctx, userID, dev, ipInfo, virtualItemID, chosen.Upstream.ID, mappings, altMediaProbePlayCap)
		// Compute unconstrained ModeAuto evaluations so alternate sources are ranked by real
		// health/quota/quality even when the caller explicitly pinned one upstream (ModeSelect).
		_, evalByUp := s.evaluateItemMappingsForScheduler(ctx, dev, virtualItemID, mappings)
		s.appendAlternateMediaSources(ctx, userID, virtualItemID, chosen.Upstream.ID, auths, evalByUp, cachedStreams, prefix, pbResp, seenMSIDs)
	}

	// 9. Return complete resolution.
	return &PlaybackResolution{
		Response: pbResp,
		Session:  sess,
		Decision: decision,
	}, nil
}

// ForwardPlaybackEvent rewrites Relay virtual IDs in a playback event payload back to the bound
// upstream item/media source/play session IDs and forwards it via ReportPlaying.
func (s *Service) ForwardPlaybackEvent(
	ctx context.Context,
	sess *storage.PlaybackSession,
	dev *storage.Device,
	ipInfo clientip.Info,
	subPath string,
	payload map[string]any,
) error {
	if sess == nil {
		return errors.New("playback session is required")
	}
	au, resolvedDev, err := s.resolveSessionUpstreamAndDevice(ctx, sess, dev)
	if err != nil {
		return err
	}

	fwd := cloneMap(payload)
	if fwd == nil {
		fwd = map[string]any{}
	}
	deleteMapKeyCI(fwd, "ItemId")
	deleteMapKeyCI(fwd, "MediaSourceId")
	deleteMapKeyCI(fwd, "PlaySessionId")
	deleteMapKeyCI(fwd, "UserId")

	fwd["ItemId"] = sess.UpstreamItemID
	fwd["MediaSourceId"] = sess.UpstreamMediaSourceID
	if sess.UpstreamPlaySessionID != "" {
		fwd["PlaySessionId"] = sess.UpstreamPlaySessionID
	}

	err = s.callWithAuthRetry(ctx, resolvedDev, &au, ipInfo, func(cc upstream.CallContext) error {
		return s.upClient.ReportPlaying(ctx, cc, subPath, fwd)
	})
	if err != nil {
		return err
	}

	if s.cacheStore != nil && strings.EqualFold(strings.TrimPrefix(strings.TrimSpace(subPath), "/"), "stopped") {
		s.cacheStore.InvalidateUser(sess.UserID)
	}
	return nil
}

// SetFavorite updates favorite status for virtualItemID in Relay's local store and syncs to
// the authorized upstream (skipping upstream mutation for authorized_shared accounts to preserve
// strict per-user isolation).
func (s *Service) SetFavorite(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	virtualItemID string,
	fav bool,
) (map[string]any, error) {
	chosen, err := s.resolvePrimaryAuthorizedMapping(ctx, userID, virtualItemID)
	if err != nil {
		return nil, err
	}
	au := chosen.Authorized
	if err := s.ensureDeviceAllowed(ctx, dev, &au); err != nil {
		return nil, err
	}

	var res map[string]any
	if au.Account.AuthMode != "authorized_shared" {
		if err := s.callWithAuthRetry(ctx, dev, &au, ipInfo, func(cc upstream.CallContext) error {
			var callErr error
			res, callErr = s.upClient.SetFavorite(ctx, cc, chosen.UpstreamItemID, fav)
			return callErr
		}); err != nil {
			return nil, err
		}
	}

	if err := s.store.SetFavorite(ctx, userID, virtualItemID, fav); err != nil {
		return nil, err
	}
	if s.cacheStore != nil {
		s.cacheStore.InvalidateUser(userID)
	}

	if res == nil {
		res = map[string]any{}
	}
	res["IsFavorite"] = fav
	s.overlayUserDataMap(ctx, userID, virtualItemID, au.Account.AuthMode, res)
	return res, nil
}

// SetPlayed updates played status for virtualItemID in Relay's local playback history and syncs
// to the authorized upstream (skipping upstream mutation for authorized_shared accounts).
func (s *Service) SetPlayed(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	virtualItemID string,
	played bool,
) (map[string]any, error) {
	chosen, err := s.resolvePrimaryAuthorizedMapping(ctx, userID, virtualItemID)
	if err != nil {
		return nil, err
	}
	au := chosen.Authorized
	if err := s.ensureDeviceAllowed(ctx, dev, &au); err != nil {
		return nil, err
	}

	var res map[string]any
	if au.Account.AuthMode != "authorized_shared" {
		if err := s.callWithAuthRetry(ctx, dev, &au, ipInfo, func(cc upstream.CallContext) error {
			var callErr error
			res, callErr = s.upClient.SetPlayed(ctx, cc, chosen.UpstreamItemID, played)
			return callErr
		}); err != nil {
			return nil, err
		}
	}

	if err := s.store.UpsertPlaybackHistory(ctx, userID, virtualItemID, 0, played, played); err != nil {
		return nil, err
	}
	if s.cacheStore != nil {
		s.cacheStore.InvalidateUser(userID)
	}

	if res == nil {
		res = map[string]any{}
	}
	res["Played"] = played
	res["PlaybackPositionTicks"] = int64(0)
	s.overlayUserDataMap(ctx, userID, virtualItemID, au.Account.AuthMode, res)
	return res, nil
}

// ResolveMediaSourceCallContext resolves a virtual media source for subtitle/stream auxiliary
// requests, verifying strict per-user upstream authorization and virtualItemID affinity.
func (s *Service) ResolveMediaSourceCallContext(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	virtualItemID, virtualMSID string,
) (upstream.CallContext, *storage.MediaSourceRecord, error) {
	msRec, err := s.store.GetMediaSourceByID(ctx, virtualMSID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return upstream.CallContext{}, nil, metadata.ErrItemNotFound
		}
		return upstream.CallContext{}, nil, err
	}

	auths, err := s.store.ListAuthorizedUpstreamsForUser(ctx, userID)
	if err != nil {
		return upstream.CallContext{}, nil, err
	}
	var matched *storage.AuthorizedUpstream
	for i := range auths {
		if auths[i].Upstream.ID == msRec.UpstreamID && auths[i].Account.Status != "disabled" {
			au := auths[i]
			matched = &au
			break
		}
	}
	if matched == nil || !matched.Permission.CanPlayback {
		return upstream.CallContext{}, nil, metadata.ErrItemUnauthorized
	}
	if virtualItemID != "" && msRec.VirtualItemID != virtualItemID {
		return upstream.CallContext{}, nil, metadata.ErrItemNotFound
	}
	if err := s.enforceLibraryScopeForVirtualItem(ctx, *matched, msRec.VirtualItemID); err != nil {
		return upstream.CallContext{}, nil, err
	}

	cc, err := s.BuildCallContext(ctx, dev, *matched, ipInfo)
	if err != nil {
		return upstream.CallContext{}, nil, err
	}
	return cc, msRec, nil
}

// ResolveItemCallContext resolves virtualItemID (or a VirtualLibraryID cover) strictly against the
// user's authorized upstreams and builds an upstream CallContext (used for proxying item images).
func (s *Service) ResolveItemCallContext(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	virtualItemID string,
) (upstream.CallContext, string, error) {
	cands, err := s.ResolveItemImageCandidates(ctx, userID, dev, ipInfo, virtualItemID)
	if err != nil {
		return upstream.CallContext{}, "", err
	}
	return cands[0].CallContext, cands[0].UpstreamItemID, nil
}

// ResolveItemImageCandidates returns health-and-priority-ordered upstream image candidates for
// virtualItemID (supporting both VirtualLibraryID representative covers and multi-upstream item failover).
func (s *Service) ResolveItemImageCandidates(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	virtualItemID string,
) ([]ItemCallCandidate, error) {
	auths, err := s.listEnabledAuthorizedUpstreams(ctx, userID)
	if err != nil {
		return nil, err
	}
	if len(auths) == 0 {
		return nil, ErrNoAuthorizedUpstream
	}

	if vl, vlErr := s.store.GetVirtualLibrary(ctx, virtualItemID); vlErr == nil && vl != nil {
		if !vl.Enabled || vl.Hidden || !userAllowedForVirtualLibrary(*vl, userID) {
			return nil, metadata.ErrItemUnauthorized
		}
		targets, err := s.resolveAuthorizedTargetsForVirtualLibrary(ctx, userID, *vl, auths)
		if err != nil {
			return nil, err
		}
		if len(targets) == 0 {
			return nil, metadata.ErrItemNotFound
		}
		rep, err := s.store.FindRepresentativeMappingForVirtualLibrary(ctx, targetsToPairs(targets))
		if err != nil || rep == nil {
			return nil, metadata.ErrItemNotFound
		}
		for _, t := range targets {
			if t.AU.Upstream.ID == rep.UpstreamID {
				cc, buildErr := s.BuildCallContext(ctx, dev, t.AU, ipInfo)
				if buildErr != nil {
					return nil, buildErr
				}
				return []ItemCallCandidate{{CallContext: cc, UpstreamItemID: rep.UpstreamItemID}}, nil
			}
		}
		return nil, metadata.ErrItemNotFound
	}

	mappings, err := s.resolveAuthorizedItemMappings(ctx, userID, virtualItemID, auths)
	if err != nil {
		return nil, err
	}
	ordered := sortMappingsByHealthAndPriority(mappings)
	cands := make([]ItemCallCandidate, 0, len(ordered))
	var firstErr error
	for _, mp := range ordered {
		cc, buildErr := s.BuildCallContext(ctx, dev, mp.Authorized, ipInfo)
		if buildErr != nil {
			if firstErr == nil {
				firstErr = buildErr
			}
			continue
		}
		cands = append(cands, ItemCallCandidate{
			CallContext:    cc,
			UpstreamItemID: mp.UpstreamItemID,
		})
	}
	if len(cands) == 0 {
		if firstErr != nil {
			return nil, firstErr
		}
		return nil, metadata.ErrItemNotFound
	}
	return cands, nil
}

// authenticateUpstream runs AuthenticateByName against the upstream Emby server (coalesced per
// device/account to avoid duplicate logins under concurrent client requests), persists the encrypted
// per-device and account access tokens, records device authorization outcome, and updates
// account/health status on classified failures.
func (s *Service) authenticateUpstream(
	ctx context.Context,
	dev *storage.Device,
	au *storage.AuthorizedUpstream,
	cc *upstream.CallContext,
) error {
	expectedEncPw := au.Credential.EncryptedPassword
	credHash := sha256.Sum256([]byte(expectedEncPw))
	credTag := hex.EncodeToString(credHash[:8])

	flightKey := "acc:" + au.Account.ID + ":" + credTag
	if cc.DeviceAuth != nil && cc.DeviceAuth.ID != "" {
		flightKey = "dev:" + cc.DeviceAuth.ID + ":" + credTag
	}

	s.authMu.Lock()
	if s.authFlights == nil {
		s.authFlights = make(map[string]*authFlight)
	}
	if existing, ok := s.authFlights[flightKey]; ok {
		s.authMu.Unlock()
		select {
		case <-existing.done:
			if existing.err != nil {
				return existing.err
			}
			cc.AccessToken = existing.token
			if existing.upstreamUserID != "" {
				cc.Account.UpstreamUserID = existing.upstreamUserID
				au.Account.UpstreamUserID = existing.upstreamUserID
			}
			cc.Account.Status = "active"
			cc.Account.LastError = ""
			au.Account.Status = "active"
			au.Account.LastError = ""
			if existing.devAuth != nil {
				cc.DeviceAuth = existing.devAuth
			}
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	flight := &authFlight{done: make(chan struct{})}
	s.authFlights[flightKey] = flight
	s.authMu.Unlock()

	// Detach upstream login context from the leader's request cancellation so coalesced
	// followers are not aborted if caller 1 disconnects, while bounding runtime tightly.
	loginTimeout := time.Duration(au.Upstream.RequestTimeoutMS) * time.Millisecond
	if loginTimeout <= 0 {
		loginTimeout = 30 * time.Second
	}
	loginCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), loginTimeout)

	completed := false
	defer func() {
		cancel()
		if !completed && flight.err == nil {
			flight.err = errors.New("upstream authentication aborted unexpectedly")
		}
		s.authMu.Lock()
		delete(s.authFlights, flightKey)
		s.authMu.Unlock()
		close(flight.done)
	}()

	authResp, err := s.upClient.AuthenticateByName(loginCtx, *cc, au.Account.UpstreamUsername, cc.Password)
	if err != nil {
		cat := upstream.CategoryOf(err)
		switch cat {
		case upstream.CategoryDeviceUnauthorized:
			if dev != nil && s.devices != nil {
				_, _ = s.devices.RecordAuthOutcome(loginCtx, dev, &au.Upstream, &au.Account, device.StatusUnauthorized, err.Error())
			}
			s.recordUpstreamHealthError(loginCtx, au.Upstream.ID, "degraded", string(cat), err.Error())
		case upstream.CategoryAuthFailed, upstream.CategoryTokenExpired:
			_, _ = s.accounts.SaveAuthResultIfCredMatches(loginCtx, au.Account.ID, expectedEncPw, au.Account.UpstreamUserID, "auth_failed", err.Error(), "")
		}
		flight.err = err
		completed = true
		return err
	}

	if authResp == nil || strings.TrimSpace(authResp.AccessToken) == "" {
		authErr := &upstream.UpstreamError{
			Category: upstream.CategoryAuthFailed,
			Message:  "upstream login returned empty access token",
		}
		_, _ = s.accounts.SaveAuthResultIfCredMatches(loginCtx, au.Account.ID, expectedEncPw, au.Account.UpstreamUserID, "auth_failed", authErr.Error(), "")
		flight.err = authErr
		completed = true
		return authErr
	}

	upstreamUserID := strings.TrimSpace(authResp.User.ID)
	if upstreamUserID == "" {
		upstreamUserID = au.Account.UpstreamUserID
	}

	// Only write the account-level access token when no device context exists (e.g., admin/system
	// calls bound to relay-gateway-default), or when bootstrapping a single-owner account that has
	// no account-level token yet. Never write a device token onto an authorized_shared account row
	// or overwrite an existing account-level token from a per-device login.
	accountPlainToken := ""
	if cc.DeviceAuth == nil || cc.DeviceAuth.ID == "" {
		accountPlainToken = authResp.AccessToken
	} else if au.Account.AuthMode != "authorized_shared" && au.Credential.EncryptedAccessToken == "" {
		accountPlainToken = authResp.AccessToken
	}

	matched, err := s.accounts.SaveAuthResultIfCredMatches(loginCtx, au.Account.ID, expectedEncPw, upstreamUserID, "active", "", accountPlainToken)
	if err != nil {
		retErr := fmt.Errorf("save upstream auth result: %w", err)
		flight.err = retErr
		completed = true
		return retErr
	}
	if !matched {
		retErr := &upstream.UpstreamError{
			Category: upstream.CategoryAuthFailed,
			Message:  "upstream credentials were rotated during authentication",
		}
		flight.err = retErr
		completed = true
		return retErr
	}

	var encDeviceTok string
	if cc.DeviceAuth != nil && cc.DeviceAuth.ID != "" {
		encTok, encErr := s.accounts.EncryptToken(authResp.AccessToken)
		if encErr != nil {
			retErr := fmt.Errorf("encrypt per-device upstream access token: %w", encErr)
			flight.err = retErr
			completed = true
			return retErr
		}
		updated, err := s.store.UpdateDeviceAuthorizationTokenIfCredMatches(loginCtx, cc.DeviceAuth.ID, au.Account.ID, expectedEncPw, encTok)
		if err != nil {
			retErr := fmt.Errorf("save per-device upstream access token: %w", err)
			flight.err = retErr
			completed = true
			return retErr
		}
		if !updated {
			retErr := &upstream.UpstreamError{
				Category: upstream.CategoryAuthFailed,
				Message:  "upstream credentials were rotated during authentication",
			}
			flight.err = retErr
			completed = true
			return retErr
		}
		encDeviceTok = encTok
		cc.DeviceAuth.EncryptedAccessToken = encTok
	}

	cc.AccessToken = authResp.AccessToken
	cc.Account.UpstreamUserID = upstreamUserID
	cc.Account.Status = "active"
	cc.Account.LastError = ""

	au.Account.UpstreamUserID = upstreamUserID
	au.Account.Status = "active"
	au.Account.LastError = ""

	if dev != nil && s.devices != nil {
		if updatedAuth, recErr := s.devices.RecordAuthOutcome(loginCtx, dev, &au.Upstream, &au.Account, device.StatusAuthorized, ""); recErr == nil && updatedAuth != nil {
			if encDeviceTok != "" {
				updatedAuth.EncryptedAccessToken = encDeviceTok
			}
			cc.DeviceAuth = updatedAuth
		}
	}

	flight.token = authResp.AccessToken
	flight.upstreamUserID = upstreamUserID
	flight.devAuth = cc.DeviceAuth
	completed = true
	return nil
}

// callWithAuthRetry builds an upstream CallContext, executes fn, records device authorization
// transitions (pending -> authorized on success; unauthorized on CategoryDeviceUnauthorized),
// and retries once after password re-authentication if upstream returns CategoryTokenExpired.
func (s *Service) callWithAuthRetry(
	ctx context.Context,
	dev *storage.Device,
	au *storage.AuthorizedUpstream,
	ipInfo clientip.Info,
	fn func(cc upstream.CallContext) error,
) error {
	cc, usedCachedToken, usedEncDeviceToken, err := s.buildCallContextWithMeta(ctx, dev, *au, ipInfo)
	if err != nil {
		return err
	}
	au.Account = cc.Account

	err = fn(cc)
	if err == nil {
		s.recordDeviceAuthorizedIfNeeded(ctx, dev, au, cc.DeviceAuth)
		return nil
	}

	cat := upstream.CategoryOf(err)
	if cat == upstream.CategoryDeviceUnauthorized {
		if dev != nil && s.devices != nil {
			_, _ = s.devices.RecordAuthOutcome(ctx, dev, &au.Upstream, &au.Account, device.StatusUnauthorized, err.Error())
		}
		s.recordUpstreamHealthError(ctx, au.Upstream.ID, "degraded", string(cat), err.Error())
		return err
	}

	if cat == upstream.CategoryTokenExpired {
		expectedEncPw := au.Credential.EncryptedPassword
		if usedCachedToken && strings.TrimSpace(au.Account.UpstreamUsername) != "" {
			reusedFreshToken := false
			if cc.DeviceAuth != nil && cc.DeviceAuth.ID != "" && usedEncDeviceToken != "" {
				cleared, currentEncTok, clrErr := s.store.CompareAndClearDeviceAuthorizationToken(ctx, cc.DeviceAuth.ID, usedEncDeviceToken)
				if clrErr == nil && !cleared && currentEncTok != "" {
					if freshTok, decErr := s.accounts.DecryptToken(currentEncTok); decErr == nil && freshTok != "" {
						cc.AccessToken = freshTok
						cc.DeviceAuth.EncryptedAccessToken = currentEncTok
						reusedFreshToken = true
					}
				}
				if !reusedFreshToken {
					cc.DeviceAuth.EncryptedAccessToken = ""
				}
			}
			if !reusedFreshToken {
				if reauthErr := s.authenticateUpstream(ctx, dev, au, &cc); reauthErr != nil {
					return reauthErr
				}
			}
			retryErr := fn(cc)
			if retryErr == nil {
				s.recordDeviceAuthorizedIfNeeded(ctx, dev, au, cc.DeviceAuth)
				return nil
			}
			retryCat := upstream.CategoryOf(retryErr)
			if retryCat == upstream.CategoryDeviceUnauthorized {
				if dev != nil && s.devices != nil {
					_, _ = s.devices.RecordAuthOutcome(ctx, dev, &au.Upstream, &au.Account, device.StatusUnauthorized, retryErr.Error())
				}
				s.recordUpstreamHealthError(ctx, au.Upstream.ID, "degraded", string(retryCat), retryErr.Error())
			} else if retryCat == upstream.CategoryTokenExpired {
				_, _ = s.accounts.SaveAuthResultIfCredMatches(ctx, au.Account.ID, expectedEncPw, au.Account.UpstreamUserID, "token_expired", retryErr.Error(), "")
			}
			return retryErr
		}
		_, _ = s.accounts.SaveAuthResultIfCredMatches(ctx, au.Account.ID, expectedEncPw, au.Account.UpstreamUserID, "token_expired", err.Error(), "")
	}

	return err
}

func (s *Service) recordDeviceAuthorizedIfNeeded(
	ctx context.Context,
	dev *storage.Device,
	au *storage.AuthorizedUpstream,
	devAuth *storage.DeviceAuthorization,
) {
	if dev == nil || s.devices == nil || devAuth == nil {
		return
	}
	// Only promote pending -> authorized; never silently promote unauthorized or revoked devices.
	if devAuth.Status == device.StatusPending {
		_, _ = s.devices.RecordAuthOutcome(ctx, dev, &au.Upstream, &au.Account, device.StatusAuthorized, "")
	}
}

func (s *Service) recordUpstreamHealthError(ctx context.Context, upstreamID, status, errCode, errMsg string) {
	if s.store == nil || upstreamID == "" {
		return
	}
	h, err := s.store.GetUpstreamHealth(ctx, upstreamID)
	if err != nil || h == nil {
		h = &storage.UpstreamHealth{UpstreamID: upstreamID}
	}
	now := time.Now().UTC()
	h.UpstreamID = upstreamID
	h.Status = status
	h.LastCheckAt = &now
	h.LastErrorCode = errCode
	h.LastErrorMessage = errMsg
	h.ConsecutiveFailures++
	if err := s.store.UpsertUpstreamHealth(ctx, h); err != nil {
		s.logger.Warn("failed to update upstream health", "upstream_id", upstreamID, "err", err)
	}
}

func (s *Service) resolveSessionUpstreamAndDevice(
	ctx context.Context,
	sess *storage.PlaybackSession,
	dev *storage.Device,
) (storage.AuthorizedUpstream, *storage.Device, error) {
	auths, err := s.store.ListAuthorizedUpstreamsForUser(ctx, sess.UserID)
	if err != nil {
		return storage.AuthorizedUpstream{}, nil, err
	}

	var matched *storage.AuthorizedUpstream
	for i := range auths {
		if auths[i].Upstream.ID == sess.UpstreamID && auths[i].Account.ID == sess.UpstreamAccountID {
			au := auths[i]
			matched = &au
			break
		}
	}
	if matched == nil {
		return storage.AuthorizedUpstream{}, nil, fmt.Errorf("user %s no longer authorized for upstream %s account %s: %w",
			sess.UserID, sess.UpstreamID, sess.UpstreamAccountID, ErrNoAuthorizedUpstream)
	}

	resolvedDev := dev
	if resolvedDev != nil {
		if resolvedDev.UserID != sess.UserID {
			return storage.AuthorizedUpstream{}, nil, device.ErrDeviceUnauthorized
		}
	} else if sess.DeviceID != "" {
		storedDev, err := s.store.GetDeviceByID(ctx, sess.DeviceID)
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return storage.AuthorizedUpstream{}, nil, err
		}
		if storedDev != nil {
			if storedDev.UserID != sess.UserID {
				return storage.AuthorizedUpstream{}, nil, device.ErrDeviceUnauthorized
			}
			resolvedDev = storedDev
		}
	}

	return *matched, resolvedDev, nil
}

func (s *Service) listEnabledAuthorizedUpstreams(ctx context.Context, userID string) ([]storage.AuthorizedUpstream, error) {
	auths, err := s.store.ListAuthorizedUpstreamsForUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make([]storage.AuthorizedUpstream, 0, len(auths))
	for _, au := range auths {
		if !au.Permission.Enabled || !au.Upstream.Enabled || !au.Account.Enabled || au.Account.Status == "disabled" {
			continue
		}
		out = append(out, au)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Upstream.Priority != out[j].Upstream.Priority {
			return out[i].Upstream.Priority < out[j].Upstream.Priority
		}
		if out[i].Upstream.Name != out[j].Upstream.Name {
			return out[i].Upstream.Name < out[j].Upstream.Name
		}
		return out[i].Upstream.ID < out[j].Upstream.ID
	})
	return out, nil
}

func (s *Service) resolvePrimaryAuthorizedMapping(ctx context.Context, userID, virtualItemID string) (metadata.ResolvedMapping, error) {
	auths, err := s.listEnabledAuthorizedUpstreams(ctx, userID)
	if err != nil {
		return metadata.ResolvedMapping{}, err
	}
	mappings, err := s.resolveAuthorizedItemMappings(ctx, userID, virtualItemID, auths)
	if err != nil {
		return metadata.ResolvedMapping{}, err
	}
	return selectPrimaryMapping(mappings), nil
}

func selectPrimaryMapping(mappings []metadata.ResolvedMapping) metadata.ResolvedMapping {
	return sortMappingsByHealthAndPriority(mappings)[0]
}

func (s *Service) ensureDeviceAllowed(ctx context.Context, dev *storage.Device, au *storage.AuthorizedUpstream) error {
	if dev == nil {
		return nil
	}
	if au.Permission.UserID != "" && dev.UserID != au.Permission.UserID {
		return device.ErrDeviceUnauthorized
	}
	if s.devices == nil {
		return errors.New("device manager is not configured")
	}
	devAuth, err := s.devices.EnsureUpstreamIdentity(ctx, dev, &au.Upstream, &au.Account)
	if err != nil {
		return err
	}
	if devAuth.Status == device.StatusRevoked || devAuth.Status == device.StatusUnauthorized {
		return device.ErrDeviceUnauthorized
	}
	return nil
}

func effectiveAllowedLibraries(au storage.AuthorizedUpstream) map[string]struct{} {
	parseList := func(raw string) map[string]struct{} {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || trimmed == "[]" || trimmed == "null" {
			return nil
		}
		var list []string
		if err := json.Unmarshal([]byte(trimmed), &list); err != nil || len(list) == 0 {
			return nil
		}
		out := make(map[string]struct{}, len(list))
		for _, id := range list {
			if s := strings.TrimSpace(id); s != "" {
				out[s] = struct{}{}
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	}
	permSet := parseList(au.Permission.AllowedLibrariesJSON)
	upSet := parseList(au.Upstream.LibraryScopeJSON)
	switch {
	case permSet == nil && upSet == nil:
		return nil
	case permSet == nil:
		return upSet
	case upSet == nil:
		return permSet
	default:
		inter := make(map[string]struct{})
		for k := range permSet {
			if _, ok := upSet[k]; ok {
				inter[k] = struct{}{}
			}
		}
		return inter
	}
}

func filterAllowedLibraryViews(au storage.AuthorizedUpstream, res map[string]any) {
	allowed := effectiveAllowedLibraries(au)
	if allowed == nil || res == nil {
		return
	}
	rawItems, ok := res["Items"].([]any)
	if !ok {
		return
	}
	filtered := make([]any, 0, len(rawItems))
	for _, elem := range rawItems {
		item, ok := elem.(map[string]any)
		if !ok {
			continue
		}
		id := strings.TrimSpace(stringVal(item["Id"]))
		if _, permitted := allowed[id]; permitted {
			filtered = append(filtered, item)
		}
	}
	res["Items"] = filtered
	res["TotalRecordCount"] = len(filtered)
}

func (s *Service) enforceLibraryScopeForVirtualItem(ctx context.Context, au storage.AuthorizedUpstream, virtualItemID string) error {
	allowed := effectiveAllowedLibraries(au)
	if allowed == nil || virtualItemID == "" {
		return nil
	}
	mappings, err := s.store.GetItemMappingsByVirtualID(ctx, virtualItemID)
	if err != nil {
		return err
	}
	for _, m := range mappings {
		if m.UpstreamID != au.Upstream.ID {
			continue
		}
		if m.UpstreamLibraryID != "" {
			if _, ok := allowed[m.UpstreamLibraryID]; !ok {
				return metadata.ErrItemUnauthorized
			}
		}
		if strings.EqualFold(m.ItemType, "CollectionFolder") || strings.EqualFold(m.ItemType, "Folder") {
			if _, ok := allowed[m.UpstreamItemID]; !ok {
				return metadata.ErrItemUnauthorized
			}
		}
	}
	return nil
}

func (s *Service) cachedDo(ctx context.Context, key string, ttl time.Duration, fn func(context.Context) (any, error)) (any, error) {
	if s.cacheStore == nil {
		return fn(ctx)
	}
	return s.cacheStore.Do(ctx, key, ttl, fn)
}

func (s *Service) prepareUpstreamQuery(
	ctx context.Context,
	auths []storage.AuthorizedUpstream,
	pinned *storage.AuthorizedUpstream,
	rawQuery url.Values,
	singleIDKeys []string,
	translateIDsList bool,
) (storage.AuthorizedUpstream, url.Values, bool, bool, error) {
	var selected storage.AuthorizedUpstream
	isPinned := false
	if pinned != nil {
		selected = *pinned
		isPinned = true
	} else {
		selected = auths[0]
	}

	q, hadUserID := sanitizeForwardQuery(rawQuery)

	for _, targetKey := range singleIDKeys {
		actualKey, vals, ok := findQueryEntryCI(q, targetKey)
		if !ok || len(vals) == 0 {
			continue
		}
		rawID := strings.TrimSpace(vals[0])
		if rawID == "" {
			continue
		}

		resolvePool := auths
		if isPinned {
			resolvePool = []storage.AuthorizedUpstream{selected}
		}
		mappings, err := s.mapper.ResolveAuthorizedMappings(ctx, rawID, resolvePool)
		if err != nil {
			if errors.Is(err, metadata.ErrItemUnauthorized) {
				// Double-check against full auths when pinned: if unauthorized overall, reject!
				if isPinned {
					if _, fullErr := s.mapper.ResolveAuthorizedMappings(ctx, rawID, auths); errors.Is(fullErr, metadata.ErrItemUnauthorized) {
						return storage.AuthorizedUpstream{}, nil, false, false, metadata.ErrItemUnauthorized
					}
					continue
				}
				return storage.AuthorizedUpstream{}, nil, false, false, metadata.ErrItemUnauthorized
			}
			if errors.Is(err, metadata.ErrItemNotFound) {
				continue
			}
			return storage.AuthorizedUpstream{}, nil, false, false, err
		}

		chosen := selectPrimaryMapping(mappings)
		if !isPinned {
			selected = chosen.Authorized
			isPinned = true
		}
		q.Set(actualKey, chosen.UpstreamItemID)
	}

	if translateIDsList {
		if actualKey, vals, ok := findQueryEntryCI(q, "Ids"); ok && len(vals) > 0 {
			translatedVals := make([]string, 0, len(vals))
			for _, rawList := range vals {
				parts := strings.Split(rawList, ",")
				outParts := make([]string, 0, len(parts))
				for _, part := range parts {
					tok := strings.TrimSpace(part)
					if tok == "" {
						continue
					}
					resolvePool := auths
					if isPinned {
						resolvePool = []storage.AuthorizedUpstream{selected}
					}
					mappings, err := s.mapper.ResolveAuthorizedMappings(ctx, tok, resolvePool)
					if err != nil {
						if errors.Is(err, metadata.ErrItemUnauthorized) {
							if isPinned {
								if _, fullErr := s.mapper.ResolveAuthorizedMappings(ctx, tok, auths); errors.Is(fullErr, metadata.ErrItemUnauthorized) {
									return storage.AuthorizedUpstream{}, nil, false, false, metadata.ErrItemUnauthorized
								}
								outParts = append(outParts, tok)
								continue
							}
							return storage.AuthorizedUpstream{}, nil, false, false, metadata.ErrItemUnauthorized
						}
						if errors.Is(err, metadata.ErrItemNotFound) {
							outParts = append(outParts, tok)
							continue
						}
						return storage.AuthorizedUpstream{}, nil, false, false, err
					}
					chosen := selectPrimaryMapping(mappings)
					if !isPinned {
						selected = chosen.Authorized
						isPinned = true
					}
					outParts = append(outParts, chosen.UpstreamItemID)
				}
				if len(outParts) > 0 {
					translatedVals = append(translatedVals, strings.Join(outParts, ","))
				}
			}
			if len(translatedVals) > 0 {
				q[actualKey] = translatedVals
			}
		}
	}

	return selected, q, hadUserID, isPinned, nil
}

type fanoutResult[T any] struct {
	au  storage.AuthorizedUpstream
	val T
	err error
}

func fanoutTimeoutForUpstream(up storage.Upstream) time.Duration {
	if up.RequestTimeoutMS > 0 {
		d := time.Duration(up.RequestTimeoutMS) * time.Millisecond
		if d < defaultFanoutTimeout {
			return d
		}
	}
	return defaultFanoutTimeout
}

func fanoutUpstreams[T any](
	ctx context.Context,
	auths []storage.AuthorizedUpstream,
	fn func(subCtx context.Context, au storage.AuthorizedUpstream) (T, error),
) []fanoutResult[T] {
	results := make([]fanoutResult[T], len(auths))
	if len(auths) == 0 {
		return results
	}

	conc := maxFanoutConcurrency
	if len(auths) < conc {
		conc = len(auths)
	}
	sem := make(chan struct{}, conc)

	var wg sync.WaitGroup
	for i, au := range auths {
		results[i].au = au
		wg.Add(1)
		go func(idx int, target storage.AuthorizedUpstream) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				results[idx].err = ctx.Err()
				return
			}
			defer func() { <-sem }()

			subCtx, cancel := context.WithTimeout(ctx, fanoutTimeoutForUpstream(target.Upstream))
			defer cancel()

			val, err := fn(subCtx, target)
			results[idx].val = val
			results[idx].err = err
		}(i, au)
	}
	wg.Wait()
	return results
}

func (s *Service) mergeFanoutQueryResults(
	opName, userID string,
	results []fanoutResult[map[string]any],
	itemsKey string,
	startIndex, limit int,
	sortFn func([]any),
	includeStartIndex bool,
) (map[string]any, error) {
	var (
		successCount int
		firstErr     error
		totalCount   int
		dupCount     int
	)
	merged := make([]any, 0)
	seenIDs := make(map[string]struct{})

	for _, r := range results {
		if r.err != nil {
			if firstErr == nil {
				firstErr = r.err
			}
			s.logger.Warn("multi-upstream partial failure",
				"op", opName,
				"user_id", userID,
				"upstream_id", r.au.Upstream.ID,
				"upstream_name", r.au.Upstream.Name,
				"err", r.err,
			)
			continue
		}
		successCount++
		if r.val == nil {
			continue
		}
		rawItems, _ := r.val[itemsKey].([]any)
		upTotal := intVal(r.val["TotalRecordCount"])
		if upTotal < len(rawItems) {
			upTotal = len(rawItems)
		}
		totalCount += upTotal

		for _, elem := range rawItems {
			id := extractMergedItemID(elem, itemsKey)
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

	if sortFn != nil && len(merged) > 1 {
		sortFn(merged)
	}

	totalCount -= dupCount
	if totalCount < len(merged) {
		totalCount = len(merged)
	}

	paged := sliceAny(merged, startIndex, limit)
	out := map[string]any{
		itemsKey:           paged,
		"TotalRecordCount": totalCount,
	}
	if includeStartIndex {
		out["StartIndex"] = startIndex
	}
	return out, nil
}

func parsePaginationParams(q url.Values) (startIndex, limit int) {
	if raw := findQueryValueCI(q, "StartIndex"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			startIndex = n
		}
	}
	if raw := findQueryValueCI(q, "Limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	return startIndex, limit
}

func buildFanoutPageQuery(base url.Values, startIndex, limit int) url.Values {
	q := cloneQuery(base)
	deleteQueryKeyCI(q, "StartIndex")
	if limit > 0 {
		fetchLimit := startIndex + limit
		if fetchLimit <= 0 || fetchLimit > maxFanoutFetchPageSize {
			if limit > maxFanoutFetchPageSize {
				fetchLimit = limit
			} else {
				fetchLimit = maxFanoutFetchPageSize
			}
		}
		deleteQueryKeyCI(q, "Limit")
		q.Set("Limit", strconv.Itoa(fetchLimit))
	}
	return q
}

func deleteQueryKeyCI(q url.Values, name string) {
	for k := range q {
		if strings.EqualFold(k, name) {
			delete(q, k)
		}
	}
}

func sliceAny(items []any, startIndex, limit int) []any {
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

func extractMergedItemID(elem any, itemsKey string) string {
	m, ok := elem.(map[string]any)
	if !ok || m == nil {
		return ""
	}
	if itemsKey == "SearchHints" {
		if id := strings.TrimSpace(stringVal(m["ItemId"])); id != "" {
			return id
		}
	}
	return strings.TrimSpace(stringVal(m["Id"]))
}

func itemLastPlayedTime(elem any) time.Time {
	m, ok := elem.(map[string]any)
	if !ok || m == nil {
		return time.Time{}
	}
	ud, ok := m["UserData"].(map[string]any)
	if !ok || ud == nil {
		return time.Time{}
	}
	return parseEmbyTimestamp(stringVal(ud["LastPlayedDate"]))
}

func parseEmbyTimestamp(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t
	}
	return time.Time{}
}

func (s *Service) overlayQueryResultUserData(ctx context.Context, userID, authMode string, qr map[string]any) {
	if qr == nil {
		return
	}
	items, ok := qr["Items"].([]any)
	if !ok {
		return
	}
	for _, elem := range items {
		if itemMap, ok := elem.(map[string]any); ok {
			s.overlayItemUserData(ctx, userID, authMode, itemMap)
		}
	}
}

func (s *Service) overlayItemUserData(ctx context.Context, userID, authMode string, item map[string]any) {
	if item == nil || s.store == nil || userID == "" {
		return
	}
	vid := stringVal(item["Id"])
	if vid == "" {
		return
	}

	isFav, favErr := s.store.IsFavorite(ctx, userID, vid)
	hist, histErr := s.store.GetPlaybackHistory(ctx, userID, vid)
	hasHist := histErr == nil && hist != nil

	if authMode != "authorized_shared" && (favErr != nil || !isFav) && !hasHist {
		return
	}

	ud, ok := item["UserData"].(map[string]any)
	if !ok || ud == nil {
		ud = map[string]any{}
		item["UserData"] = ud
	}
	s.applyLocalUserData(ud, authMode, favErr == nil, isFav, hist, hasHist)
}

func (s *Service) overlayUserDataMap(ctx context.Context, userID, virtualItemID, authMode string, ud map[string]any) {
	if ud == nil || s.store == nil || userID == "" || virtualItemID == "" {
		return
	}
	isFav, favErr := s.store.IsFavorite(ctx, userID, virtualItemID)
	hist, histErr := s.store.GetPlaybackHistory(ctx, userID, virtualItemID)
	hasHist := histErr == nil && hist != nil
	s.applyLocalUserData(ud, authMode, favErr == nil, isFav, hist, hasHist)
}

func (s *Service) applyLocalUserData(
	ud map[string]any,
	authMode string,
	favOK, isFav bool,
	hist *storage.PlaybackHistory,
	hasHist bool,
) {
	if authMode == "authorized_shared" {
		if favOK {
			ud["IsFavorite"] = isFav
		}
		if hasHist {
			ud["PlaybackPositionTicks"] = hist.PositionTicks
			ud["Played"] = hist.Played
			ud["PlayCount"] = hist.PlayCount
			if !hist.LastPlayedAt.IsZero() {
				ud["LastPlayedDate"] = hist.LastPlayedAt.UTC().Format(time.RFC3339Nano)
			}
		} else {
			ud["PlaybackPositionTicks"] = int64(0)
			ud["Played"] = false
			ud["PlayCount"] = 0
			delete(ud, "LastPlayedDate")
		}
		return
	}

	if favOK && isFav {
		ud["IsFavorite"] = true
	}
	if hasHist {
		ud["PlaybackPositionTicks"] = hist.PositionTicks
		ud["Played"] = hist.Played
		ud["PlayCount"] = hist.PlayCount
		if !hist.LastPlayedAt.IsZero() {
			ud["LastPlayedDate"] = hist.LastPlayedAt.UTC().Format(time.RFC3339Nano)
		}
	}
}

func sanitizeForwardQuery(raw url.Values) (url.Values, bool) {
	out := make(url.Values, len(raw))
	hadUserID := false
	for k, vals := range raw {
		switch strings.ToLower(k) {
		case "api_key", "x-emby-token", "x-mediabrowser-token", "token":
			continue
		case "userid":
			hadUserID = true
			continue
		}
		copied := make([]string, len(vals))
		copy(copied, vals)
		out[k] = copied
	}
	return out, hadUserID
}

func preparePlaybackRequest(
	rawQuery url.Values,
	reqBody []byte,
	chosenUpstreamID string,
	requestedMSRec *storage.MediaSourceRecord,
) (url.Values, []byte) {
	q, _ := sanitizeForwardQuery(rawQuery)

	if key, _, ok := findQueryEntryCI(q, "MediaSourceId"); ok {
		q.Del(key)
		if requestedMSRec != nil && requestedMSRec.UpstreamID == chosenUpstreamID {
			q.Set("MediaSourceId", requestedMSRec.UpstreamMediaSourceID)
		}
	}

	if len(bytes.TrimSpace(reqBody)) == 0 {
		return q, nil
	}

	var bodyMap map[string]any
	if err := json.Unmarshal(reqBody, &bodyMap); err != nil {
		return q, reqBody
	}
	deleteMapKeyCI(bodyMap, "UserId")
	if deleteMapKeyCI(bodyMap, "MediaSourceId") {
		if requestedMSRec != nil && requestedMSRec.UpstreamID == chosenUpstreamID {
			bodyMap["MediaSourceId"] = requestedMSRec.UpstreamMediaSourceID
		}
	}
	encoded, err := json.Marshal(bodyMap)
	if err != nil {
		return q, reqBody
	}
	return q, encoded
}

func extractRequestedMediaSourceID(query url.Values, reqBody []byte) string {
	if v := findQueryValueCI(query, "MediaSourceId"); v != "" {
		return v
	}
	if len(bytes.TrimSpace(reqBody)) == 0 {
		return ""
	}
	var bodyMap map[string]any
	if err := json.Unmarshal(reqBody, &bodyMap); err != nil {
		return ""
	}
	for k, v := range bodyMap {
		if strings.EqualFold(k, "MediaSourceId") {
			if s := strings.TrimSpace(stringVal(v)); s != "" {
				return s
			}
		}
	}
	return ""
}

func bindableUpstreamDirectURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || upstream.DirectURLUsesCDNPlayPath(trimmed) {
		return ""
	}
	return trimmed
}

func sanitizeContainer(raw string) string {
	s := strings.ToLower(strings.TrimLeft(strings.TrimSpace(raw), "."))
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func findQueryEntryCI(q url.Values, name string) (string, []string, bool) {
	for k, vals := range q {
		if strings.EqualFold(k, name) {
			return k, vals, true
		}
	}
	return "", nil, false
}

func findQueryValueCI(q url.Values, name string) string {
	_, vals, ok := findQueryEntryCI(q, name)
	if !ok || len(vals) == 0 {
		return ""
	}
	return strings.TrimSpace(vals[0])
}

func deleteMapKeyCI(m map[string]any, target string) bool {
	removed := false
	for k := range m {
		if strings.EqualFold(k, target) {
			delete(m, k)
			removed = true
		}
	}
	return removed
}

func cloneQuery(q url.Values) url.Values {
	out := make(url.Values, len(q))
	for k, vals := range q {
		copied := make([]string, len(vals))
		copy(copied, vals)
		out[k] = copied
	}
	return out
}

func cloneMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = cloneAny(v)
	}
	return dst
}

func cloneMapSlice(src []map[string]any) []map[string]any {
	if src == nil {
		return nil
	}
	dst := make([]map[string]any, len(src))
	for i, m := range src {
		dst[i] = cloneMap(m)
	}
	return dst
}

func cloneAny(v any) any {
	switch t := v.(type) {
	case map[string]any:
		return cloneMap(t)
	case []any:
		out := make([]any, len(t))
		for i, elem := range t {
			out[i] = cloneAny(elem)
		}
		return out
	case []map[string]any:
		return cloneMapSlice(t)
	default:
		return v
	}
}

func extractRequiredHTTPHeaders(ms map[string]any) http.Header {
	if ms == nil {
		return nil
	}
	var raw any
	found := false
	for k, v := range ms {
		if strings.EqualFold(k, "RequiredHttpHeaders") {
			raw = v
			found = true
			break
		}
	}
	if !found || raw == nil {
		return nil
	}
	out := make(http.Header)
	switch t := raw.(type) {
	case map[string]string:
		for k, v := range t {
			k = strings.TrimSpace(k)
			v = strings.TrimSpace(v)
			if k == "" || v == "" || strings.ContainsAny(k, "\r\n") || strings.ContainsAny(v, "\r\n") {
				continue
			}
			out.Set(k, v)
		}
	case map[string]any:
		for k, v := range t {
			k = strings.TrimSpace(k)
			val := strings.TrimSpace(stringVal(v))
			if k == "" || val == "" || strings.ContainsAny(k, "\r\n") || strings.ContainsAny(val, "\r\n") {
				continue
			}
			out.Set(k, val)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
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
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return int(i)
		}
	}
	return 0
}

func int64Val(v any) int64 {
	switch n := v.(type) {
	case int:
		return int64(n)
	case int64:
		return n
	case float64:
		return int64(n)
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i
		}
	}
	return 0
}
