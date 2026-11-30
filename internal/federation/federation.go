package federation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"relay/internal/config"
	"relay/internal/device"
	"relay/internal/library"
	"relay/internal/metadata"
	"relay/internal/scheduler"
	"relay/internal/search"
	"relay/internal/session"
	"relay/internal/storage"
	"relay/internal/transport"
	"relay/internal/upstream"
	"relay/internal/userstate"
)

const (
	viewsCacheTTL              = 30 * time.Second
	seasonsCacheTTL            = 30 * time.Second
	itemsCacheTTL              = 15 * time.Second
	searchCacheTTL             = 15 * time.Second
	resumeCacheTTL             = 5 * time.Second
	maxFanoutConcurrency       = 8
	defaultFanoutTimeout       = 15 * time.Second
	maxFanoutFetchPageSize     = 2000
	clientDirectResolveTimeout = 12 * time.Second
	clientDirectBindingTTL     = 90 * time.Second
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
	store            *storage.Store
	accounts         *account.Service
	devices          *device.Manager
	upClient         *upstream.Client
	mapper           *metadata.Mapper
	sessMgr          *session.Manager
	cacheStore       *cache.Cache
	libSvc           *library.Service
	searchInitMu     sync.Mutex
	searchCoord      *search.Coordinator
	userStateMu      sync.Mutex
	userState        *userstate.Service
	schedulerModeFn  func() string
	schedulerWeights config.SchedulerWeights
	serverID         string
	logger           *slog.Logger
	transportMu      sync.Mutex
	transportMgr     *transport.Manager
	authMu           sync.Mutex
	authFlights      map[string]*authFlight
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

// SetUserStateService binds the shared authoritative local UserState service.
func (s *Service) SetUserStateService(us *userstate.Service) {
	if s == nil {
		return
	}
	s.userStateMu.Lock()
	s.userState = us
	s.userStateMu.Unlock()
}

// UserState returns the active local UserState service, lazily creating a default instance
// backed by s.store when not explicitly injected (e.g. in isolated package tests).
func (s *Service) UserState() *userstate.Service {
	if s == nil {
		return nil
	}
	s.userStateMu.Lock()
	defer s.userStateMu.Unlock()
	if s.userState == nil && s.store != nil {
		s.userState = userstate.NewService(s.store, userstate.Config{}, s.logger)
	}
	return s.userState
}

// SetSchedulerPolicyProvider configures the live Smart Auto scheduling mode provider and weights.
func (s *Service) SetSchedulerPolicyProvider(modeFn func() string, weights config.SchedulerWeights) {
	if s == nil {
		return
	}
	s.schedulerModeFn = modeFn
	s.schedulerWeights = weights
}

// SetTransportManager attaches the optional Transport Manager used to advertise a client-safe
// absolute DirectStreamUrl at PlaybackInfo time so header-auth players (SenPlayer/KSPlayer)
// open the origin/CDN URL as a fresh media request instead of following a 302 that forwards
// Relay's X-Emby-Token.
func (s *Service) SetTransportManager(tm *transport.Manager) {
	if s == nil {
		return
	}
	s.transportMu.Lock()
	s.transportMgr = tm
	s.transportMu.Unlock()
}

func (s *Service) transportManager() *transport.Manager {
	if s == nil {
		return nil
	}
	s.transportMu.Lock()
	defer s.transportMu.Unlock()
	return s.transportMgr
}

func (s *Service) currentSchedulerPolicy(requireDownload bool) scheduler.Policy {
	mode := scheduler.ModeBalanced
	if s != nil && s.schedulerModeFn != nil {
		if m := scheduler.NormalizeMode(s.schedulerModeFn()); m != "" {
			mode = m
		}
	}
	weights := scheduler.DefaultWeights()
	if s != nil && (s.schedulerWeights.Quality > 0 || s.schedulerWeights.Compatibility > 0 ||
		s.schedulerWeights.Latency > 0 || s.schedulerWeights.Stability > 0 || s.schedulerWeights.Bandwidth > 0) {
		weights = s.schedulerWeights
	}
	return scheduler.Policy{
		Mode:            mode,
		Weights:         weights,
		RequireDownload: requireDownload,
	}
}

func pickBestMediaSourceByUpstream(recs []storage.MediaSourceRecord) map[string]storage.MediaSourceRecord {
	best := make(map[string]storage.MediaSourceRecord)
	for _, r := range recs {
		cur, ok := best[r.UpstreamID]
		if !ok || r.Height > cur.Height || (r.Height == cur.Height && r.Bitrate > cur.Bitrate) {
			best[r.UpstreamID] = r
		}
	}
	return best
}

func buildSchedulerCandidate(
	au storage.AuthorizedUpstream,
	upstreamItemID string,
	devAuth *storage.DeviceAuthorization,
	activeUpSessions int,
	activeAccSessions int,
	bestRec *storage.MediaSourceRecord,
	globalTransportMode string,
	now time.Time,
) scheduler.Candidate {
	dirElig, dirStatus := upstreamDirectRedirectHint(au.Upstream, globalTransportMode, now)
	cand := scheduler.Candidate{
		Authorized:             au,
		UpstreamItemID:         upstreamItemID,
		DeviceAuth:             devAuth,
		ActiveUpstreamSessions: activeUpSessions,
		ActiveAccountSessions:  activeAccSessions,
		DirectRedirectEligible: dirElig,
		DirectRedirectStatus:   dirStatus,
		PlaybackSuccessCount:   au.Health.PlaybackSuccessCount,
		PlaybackFailureCount:   au.Health.PlaybackFailureCount,
	}
	if au.Health.APILatencyMS > 0 {
		v := int64(au.Health.APILatencyMS)
		cand.APILatencyMS = &v
	} else if au.Health.LatencyMS > 0 {
		v := int64(au.Health.LatencyMS)
		cand.APILatencyMS = &v
	}
	if au.Health.MediaTTFBMS > 0 {
		v := int64(au.Health.MediaTTFBMS)
		cand.TTFBMS = &v
	}
	if bestRec != nil {
		cand.Width = bestRec.Width
		cand.Height = bestRec.Height
		cand.Bitrate = bestRec.Bitrate
		cand.Container = bestRec.Container
		cand.VideoCodec = bestRec.VideoCodec
		cand.HDRFormat = bestRec.HDRFormat
		cand.AudioCodec = bestRec.AudioCodec
		cand.AudioTracks = bestRec.AudioTracks
		cand.SubtitleCount = bestRec.SubtitleCount
		dp := bestRec.SupportsDirectPlay
		cand.SupportsDirectPlay = &dp
	}
	return cand
}

func prioritizePrimaryCatalog(mappings []metadata.ResolvedMapping) []metadata.ResolvedMapping {
	ordered := sortMappingsByHealthAndPriority(mappings)
	sort.SliceStable(ordered, func(i, j int) bool {
		pi := ordered[i].Authorized.Upstream.PrimaryCatalog && ordered[i].Authorized.Health.Status != "offline"
		pj := ordered[j].Authorized.Upstream.PrimaryCatalog && ordered[j].Authorized.Health.Status != "offline"
		if pi != pj {
			return pi
		}
		return false
	})
	return ordered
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

// GetViews proxies the single configured Primary Catalog upstream's real Emby libraries.
// Other upstreams are never queried during normal browsing; virtual libraries are not synthesized.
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
	return s.getSingleCatalogViews(ctx, userID, dev, ipInfo, auths)
}

// GetItems dispatches Emby /Users/{uid}/Items and /Items under Single Catalog · Multi-Source Playback
// with Local User State authority:
//   - Any user-personal-state filter (IsFavorite, IsResumable, IsPlayed, IsUnplayed, IsFavoriteOrLikes):
//     evaluated strictly locally by Relay (never delegated to upstream Emby user state).
//   - With SearchTerm: realtime federated search across all enabled search_enabled authorized upstreams.
//   - Normal browsing: single Primary Catalog proxy (plus seamless resolution for non-primary exclusive
//     ParentId/Ids/SeriesId/SeasonId drill-downs discovered via search).
func (s *Service) GetItems(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	userScoped bool,
	query url.Values,
) (map[string]any, error) {
	if dev != nil && dev.IsBlocked {
		return nil, device.ErrDeviceBlocked
	}

	if spec := userstate.ParseUserStateFilters(query); spec.HasAny() {
		if us := s.UserState(); us != nil {
			var fetchCatalog userstate.CatalogPageFetcher
			if spec.RequiresCatalogBacking() {
				auths, err := s.listEnabledAuthorizedUpstreams(ctx, userID)
				if err != nil {
					return nil, err
				}
				if len(auths) == 0 {
					return nil, ErrNoAuthorizedUpstream
				}
				_, hadUserID := sanitizeForwardQuery(query)
				fetchCatalog = func(fCtx context.Context, cleanedQ url.Values) ([]any, int, error) {
					res, err := s.getSingleCatalogItems(fCtx, userID, dev, ipInfo, auths, userScoped, hadUserID, cleanedQ)
					if err != nil {
						return nil, 0, err
					}
					items, _ := res["Items"].([]any)
					total := intVal(res["TotalRecordCount"])
					if total < len(items) {
						total = len(items)
					}
					return items, total, nil
				}
			}
			return us.FilterByUserState(ctx, userstate.StateFilterRequest{
				UserID:       userID,
				ServerID:     s.serverID,
				RawQuery:     query,
				Spec:         spec,
				FetchCatalog: fetchCatalog,
			})
		}
	}

	auths, err := s.listEnabledAuthorizedUpstreams(ctx, userID)
	if err != nil {
		return nil, err
	}
	if len(auths) == 0 {
		return nil, ErrNoAuthorizedUpstream
	}

	searchTerm := strings.TrimSpace(findQueryValueCI(query, "SearchTerm"))
	if searchTerm != "" &&
		findQueryValueCI(query, "Ids") == "" &&
		findQueryValueCI(query, "SeriesId") == "" &&
		findQueryValueCI(query, "SeasonId") == "" {
		// If client scoped search to a non-primary Series/Season ParentId, let catalog handler handle it;
		// otherwise search across all authorized search_enabled upstreams (including Primary Catalog).
		parentID := findQueryValueCI(query, "ParentId")
		if parentID == "" {
			return s.searchItemsFederated(ctx, userID, dev, ipInfo, auths, nil, userScoped, query)
		}
		// Global search when client passes a real catalog library ParentId: still route through
		// federated search across all search_enabled upstreams (or Primary Catalog if folder-pinned).
		return s.searchItemsFederated(ctx, userID, dev, ipInfo, auths, nil, userScoped, query)
	}

	_, hadUserID := sanitizeForwardQuery(query)
	return s.getSingleCatalogItems(ctx, userID, dev, ipInfo, auths, userScoped, hadUserID, query)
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
		userstate.StripUpstreamQueryResult(res)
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

	mappings, err := s.resolveAuthorizedItemMappings(ctx, userID, virtualItemID, auths)
	if err != nil {
		return nil, err
	}
	// Prefer Primary Catalog for metadata detail when mapped there, falling back cleanly to
	// mapped exclusive upstream(s) for items discovered via federated search.
	ordered := prioritizePrimaryCatalog(mappings)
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
			callStart := time.Now()
			callErr := s.callWithAuthRetry(loadCtx, dev, &callAU, ipInfo, func(cc upstream.CallContext) error {
				var innerErr error
				res, innerErr = s.upClient.GetItem(loadCtx, cc, mp.UpstreamItemID, upstreamQuery)
				return innerErr
			})
			s.recordPrimaryAPILatency(callAU.Upstream.ID, time.Since(callStart), callErr)
			if callErr != nil {
				return nil, callErr
			}
			if res == nil {
				res = map[string]any{}
			}
			if _, err := s.mapper.RewriteItemWithOptions(loadCtx, callAU.Upstream.ID, s.serverID, res, metadata.RewriteOptions{
				UpstreamLibraryID: mp.Mapping.UpstreamLibraryID,
			}); err != nil {
				return nil, err
			}
			userstate.StripUpstreamUserData(res)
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
		// Offline resilience: if the user already has local history/favorite state for this item
		// and all authorized upstreams are temporarily unreachable, return the local display snapshot
		// (without MediaSources so playback availability is still verified honestly on Play).
		if firstErr != nil && isUpstreamOfflineError(firstErr) && s.store != nil {
			if us := s.UserState(); us != nil {
				if hasState, _ := us.HasUserState(ctx, userID, virtualItemID); hasState {
					if vi, viErr := s.store.GetVirtualItem(ctx, virtualItemID); viErr == nil && vi != nil {
						dto := metadata.BuildBaseItemDTO(*vi, s.serverID, "")
						_ = us.OverlayItem(ctx, userID, dto)
						return dto, nil
					}
				}
			}
		}
		return nil, firstErr
	}

	s.overlayItemUserData(ctx, userID, chosenAU.Account.AuthMode, out)
	rawMS, hasRawMS := out["MediaSources"].([]any)
	itemType := stringVal(out["Type"])
	// On-demand cross-upstream source resolution on Detail page open (strictly for playable Movie/Episode
	// items when full detail or MediaSources is requested; protected by Singleflight + 10m TTL + bounded pool
	// so Infuse/SenPlayer wall prefetch never triggers upstream storms).
	rawFields := strings.TrimSpace(findQueryValueCI(query, "Fields"))
	wantsSources := rawFields == "" || queryRequestsField(query, "MediaSources")
	if isPlayableItemType(itemType) && wantsSources {
		if expanded, resErr := s.ResolveCrossUpstreamSources(ctx, userID, dev, ipInfo, virtualItemID, auths); resErr == nil && len(expanded) > 0 {
			mappings = expanded
		}
	}
	if wantsSources && !chosenAU.Upstream.PlaybackEnabled && hasRawMS {
		out["MediaSources"] = []any{}
		rawMS = nil
	}
	var evalByUp map[string]scheduler.Evaluation
	if wantsSources && (len(mappings) > 1 || !chosenAU.Upstream.PlaybackEnabled) && (hasRawMS || isPlayableItemType(itemType)) {
		cachedStreams := s.probeAlternateMediaSources(ctx, userID, dev, ipInfo, virtualItemID, chosenAU.Upstream.ID, mappings, altMediaProbeGetItemCap)
		// Re-evaluate Smart Auto scheduler scores once alternate sources' resolution/bitrate are populated.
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

// GetLatest proxies /Users/{uid}/Items/Latest strictly to the single Primary Catalog upstream.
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
	return s.getSingleCatalogLatest(ctx, userID, dev, ipInfo, auths, query)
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

// GetResume serves /Users/{uid}/Items/Resume and /Items/Resume strictly from Relay's local
// SQLite playback_history for userID (never proxying upstream Resume, supporting non-primary
// exclusive items and offline upstreams).
func (s *Service) GetResume(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	query url.Values,
) (map[string]any, error) {
	if dev != nil && dev.IsBlocked {
		return nil, device.ErrDeviceBlocked
	}
	us := s.UserState()
	if us == nil {
		return map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": 0}, nil
	}
	q := userstate.ParseResumeQuery(query, s.serverID)
	return us.ListResume(ctx, userID, q)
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
		userstate.StripUpstreamQueryResult(res)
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
	// Single Catalog: prefer Primary Catalog if mapped there (avoiding unnecessary multi-upstream
	// fan-out during normal TV browsing), while seamlessly serving exclusive non-primary series.
	ordered := prioritizePrimaryCatalog(seriesMappings)
	upstreamQuery, _ := sanitizeForwardQuery(query)

	fetchOne := func(subCtx context.Context, mp metadata.ResolvedMapping, q url.Values) (map[string]any, error) {
		au := mp.Authorized
		if err := s.ensureDeviceAllowed(subCtx, dev, &au); err != nil {
			return nil, err
		}
		cacheKey := cache.BuildUserKey(userID, "seasons", fmt.Sprintf("%s:%s:%s:%s", au.Upstream.ID, au.Account.ID, virtualSeriesID, q.Encode()))
		val, err := s.cachedDo(subCtx, cacheKey, seasonsCacheTTL, func(loadCtx context.Context) (any, error) {
			var res map[string]any
			callAU := au
			callStart := time.Now()
			callErr := s.callWithAuthRetry(loadCtx, dev, &callAU, ipInfo, func(cc upstream.CallContext) error {
				var innerErr error
				res, innerErr = s.upClient.GetShowSeasons(loadCtx, cc, mp.UpstreamItemID, q)
				return innerErr
			})
			s.recordPrimaryAPILatency(callAU.Upstream.ID, time.Since(callStart), callErr)
			if callErr != nil {
				return nil, callErr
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
			userstate.StripUpstreamQueryResult(res)
			return res, nil
		})
		if err != nil {
			return nil, err
		}
		out := cloneMap(val.(map[string]any))
		s.overlayQueryResultUserData(subCtx, userID, au.Account.AuthMode, out)
		return out, nil
	}

	var firstErr error
	for _, mp := range ordered {
		res, err := fetchOne(ctx, mp, cloneQuery(upstreamQuery))
		if err == nil {
			return res, nil
		}
		if firstErr == nil {
			firstErr = err
		}
		s.logger.Warn("GetSeasons upstream failover",
			"user_id", userID,
			"series_id", virtualSeriesID,
			"upstream_id", mp.Authorized.Upstream.ID,
			"err", err,
		)
	}
	return nil, firstErr
}

// GetEpisodes resolves virtualSeriesID (and optional virtual SeasonId) against the Primary Catalog
// upstream when available (or the series's mapped source for exclusive non-primary items), with
// failover across authorized mappings and no multi-upstream fan-out during normal browsing.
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
	ordered := prioritizePrimaryCatalog(seriesMappings)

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
			callStart := time.Now()
			callErr := s.callWithAuthRetry(loadCtx, dev, &callAU, ipInfo, func(cc upstream.CallContext) error {
				var innerErr error
				res, innerErr = s.upClient.GetShowEpisodes(loadCtx, cc, mp.UpstreamItemID, q)
				return innerErr
			})
			s.recordPrimaryAPILatency(callAU.Upstream.ID, time.Since(callStart), callErr)
			if callErr != nil {
				return nil, callErr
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
			userstate.StripUpstreamQueryResult(res)
			return res, nil
		})
		if err != nil {
			return nil, err
		}
		out := cloneMap(val.(map[string]any))
		s.overlayQueryResultUserData(subCtx, userID, au.Account.AuthMode, out)
		return out, nil
	}

	var firstErr error
	for _, mp := range ordered {
		res, err := fetchOne(ctx, mp, cloneQuery(sanitizedQ))
		if err == nil {
			return res, nil
		}
		if firstErr == nil {
			firstErr = err
		}
		s.logger.Warn("GetEpisodes upstream failover",
			"user_id", userID,
			"series_id", virtualSeriesID,
			"upstream_id", mp.Authorized.Upstream.ID,
			"err", err,
		)
	}
	return nil, firstErr
}

// GetNextUp computes /Shows/NextUp strictly from Relay's local per-user watch history,
// fetching episode order on demand for watched series only (never full-library scan and
// never inheriting upstream NextUp state), with automatic local snapshot fallback when offline.
func (s *Service) GetNextUp(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	query url.Values,
) (map[string]any, error) {
	if dev != nil && dev.IsBlocked {
		return nil, device.ErrDeviceBlocked
	}
	us := s.UserState()
	if us == nil {
		return map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": 0}, nil
	}
	q := userstate.ParseNextUpQuery(query, s.serverID)
	q.FetchSeriesEpisodes = func(fCtx context.Context, uid, seriesVID string) ([]map[string]any, error) {
		return s.fetchSeriesEpisodesForNextUp(fCtx, uid, dev, ipInfo, seriesVID)
	}
	return us.ListNextUp(ctx, userID, q)
}

func (s *Service) fetchSeriesEpisodesForNextUp(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	seriesVID string,
) ([]map[string]any, error) {
	q := url.Values{}
	q.Set("Fields", "Overview,PremiereDate,ProviderIds,DateCreated,SortName")
	res, err := s.GetEpisodes(ctx, userID, dev, ipInfo, seriesVID, q)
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
		userstate.StripUpstreamQueryResult(res)
		return res, nil
	})
	if err != nil {
		return nil, err
	}
	out := cloneMap(val.(map[string]any))
	s.overlayQueryResultUserData(ctx, userID, au.Account.AuthMode, out)
	return out, nil
}

// GetSearchHints executes realtime federated /Search/Hints across authorized upstreams
// with Grace Period fast return, canonical deduplication, relevance ranking, and caching.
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
		parentMappings, mapErr := s.resolveAuthorizedItemMappings(ctx, userID, parentID, auths)
		if errors.Is(mapErr, metadata.ErrItemUnauthorized) {
			return nil, metadata.ErrItemUnauthorized
		}
		if mapErr == nil && len(parentMappings) > 0 {
			ordered := prioritizePrimaryCatalog(parentMappings)
			sanitizedQ, _ := sanitizeForwardQuery(query)
			deleteQueryKeyCI(sanitizedQ, "ParentId")
			sanitizedQ.Set("ParentId", ordered[0].UpstreamItemID)
			return s.fetchSearchHintsSingle(ctx, userID, dev, ipInfo, ordered[0].Authorized, sanitizedQ)
		}
	}

	return s.searchHintsFederated(ctx, userID, dev, ipInfo, auths, nil, query)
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
		userstate.StripUpstreamQueryResult(res)
		return res, nil
	})
	if err != nil {
		return nil, err
	}
	out := cloneMap(val.(map[string]any))
	s.overlayQueryResultUserData(ctx, userID, au.Account.AuthMode, out)
	return out, nil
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

	// 1. Resolve authorized mappings for virtualItemID strictly for userID.
	auths, err := s.store.ListAuthorizedUpstreamsForUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	mappings, err := s.resolveAuthorizedItemMappings(ctx, userID, virtualItemID, auths)
	if err != nil {
		return nil, err
	}

	requestedVirtualMSID := extractRequestedMediaSourceID(query, reqBody)
	// Resolve sibling copies across playback_enabled upstreams (10m TTL cached) so both Smart Auto
	// and multi-source MediaSources dropdown stay complete.
	if expanded, resErr := s.ResolveCrossUpstreamSources(ctx, userID, dev, ipInfo, virtualItemID, auths); resErr == nil && len(expanded) > 0 {
		mappings = expanded
	}
	var requestedMSRec *storage.MediaSourceRecord
	var requestedMSMapping *metadata.ResolvedMapping
	if requestedVirtualMSID != "" {
		if msRec, msErr := s.store.GetMediaSourceByID(ctx, requestedVirtualMSID); msErr == nil && msRec.VirtualItemID == virtualItemID {
			requestedMSRec = msRec
			for i := range mappings {
				if mappings[i].Authorized.Upstream.ID == msRec.UpstreamID &&
					mappings[i].UpstreamItemID == msRec.UpstreamItemID {
					mCopy := mappings[i]
					requestedMSMapping = &mCopy
					break
				}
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

	// SenPlayer re-POSTs PlaybackInfo for the same item. Do not terminate the live session
	// (that 410s the in-flight PlaySessionId). Omit it from Smart Auto quota counts so a
	// reuse/replace can proceed, and pin scheduling to the existing upstream to avoid
	// flipping 1111 → uhd between the two POSTs.
	var reuseSess *storage.PlaybackSession
	if !requireDownload {
		reuseSess = findLiveItemSession(activeSessions, userID, dev.ID, virtualItemID)
	}
	upActive := make(map[string]int, len(activeSessions))
	accActive := make(map[string]int, len(activeSessions))
	for _, ps := range activeSessions {
		if reuseSess != nil && ps.ID == reuseSess.ID {
			continue
		}
		upActive[ps.UpstreamID]++
		accActive[ps.UpstreamAccountID]++
	}

	storedSources, _ := s.store.ListMediaSourcesByVirtualItemID(ctx, virtualItemID)
	bestRecByPair := make(map[string]storage.MediaSourceRecord)
	for _, ms := range storedSources {
		pairKey := ms.UpstreamID + ":" + ms.UpstreamItemID
		cur, ok := bestRecByPair[pairKey]
		if !ok || ms.Height > cur.Height || (ms.Height == cur.Height && ms.Bitrate > cur.Bitrate) {
			bestRecByPair[pairKey] = ms
		}
	}

	candidateMappings := mappings
	pinnedUpstreamID := ""
	if requestedMSMapping != nil && requestedMSMapping.Authorized.Upstream.PlaybackEnabled {
		candidateMappings = []metadata.ResolvedMapping{*requestedMSMapping}
		pinnedUpstreamID = requestedMSMapping.Authorized.Upstream.ID
	} else if reuseSess != nil && strings.TrimSpace(reuseSess.UpstreamID) != "" {
		for i := range mappings {
			if mappings[i].Authorized.Upstream.ID == reuseSess.UpstreamID {
				mCopy := mappings[i]
				candidateMappings = []metadata.ResolvedMapping{mCopy}
				pinnedUpstreamID = reuseSess.UpstreamID
				break
			}
		}
	}

	now := time.Now().UTC()
	globalTransportMode := s.globalTransportDefaultMode(ctx)
	candidates := make([]scheduler.Candidate, 0, len(candidateMappings))
	for _, mp := range candidateMappings {
		pairKey := mp.Authorized.Upstream.ID + ":" + mp.UpstreamItemID
		var recPtr *storage.MediaSourceRecord
		if rec, ok := bestRecByPair[pairKey]; ok {
			r := rec
			recPtr = &r
		}
		candidates = append(candidates, buildSchedulerCandidate(
			mp.Authorized,
			mp.UpstreamItemID,
			devAuthByAcc[mp.Authorized.Account.ID],
			upActive[mp.Authorized.Upstream.ID],
			accActive[mp.Authorized.Account.ID],
			recPtr,
			globalTransportMode,
			now,
		))
	}

	// 3 & 4. Evaluate Smart Auto scheduler constraints (or ModeSelect when user explicitly picked a
	// MediaSourceId), query upstream PlaybackInfo, and fail over on auto-scheduled runtime failures.
	policy := s.currentSchedulerPolicy(requireDownload)
	if pinnedUpstreamID != "" {
		policy = scheduler.Policy{
			Mode:               scheduler.ModeSelect,
			SelectedUpstreamID: pinnedUpstreamID,
			Weights:            policy.Weights,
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
		pbStart := time.Now()
		callErr := s.callWithAuthRetry(ctx, dev, &chosen, ipInfo, func(cc upstream.CallContext) error {
			var innerErr error
			respMap, innerErr = s.upClient.GetPlaybackInfo(ctx, cc, upstreamItemID, upstreamQuery, upstreamBody)
			return innerErr
		})
		s.recordPrimaryAPILatency(chosen.Upstream.ID, time.Since(pbStart), callErr)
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
	if requestedMSRec != nil && requestedMSRec.UpstreamID == chosen.Upstream.ID {
		for _, item := range rewritten {
			if item.rec.ID == requestedVirtualMSID ||
				item.rec.UpstreamMediaSourceID == requestedMSRec.UpstreamMediaSourceID {
				selected = item
				break
			}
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

	// 7. Reuse the live same-item session (SenPlayer double-POST) or atomically reserve a new one.
	var sess *storage.PlaybackSession
	if reuseSess != nil && reuseSess.UpstreamID == chosen.Upstream.ID &&
		(requestedVirtualMSID == "" || requestedVirtualMSID == reuseSess.VirtualMediaSourceID || selected.rec.ID == reuseSess.VirtualMediaSourceID) {
		sess = reuseSess
		_ = s.sessMgr.TouchStreamActivity(ctx, sess.ID, 0)
	} else {
		bound, bindErr := s.sessMgr.CreateBoundSession(ctx, &storage.PlaybackSession{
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
		if bindErr != nil {
			return &PlaybackResolution{Decision: decision}, bindErr
		}
		sess = bound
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

	if !requireDownload {
		s.maybeInjectClientDirectURL(ctx, sess, dev, ipInfo, chosen, selected.ms, selected.rec, selected.rawHeaders)
	}

	// Include sanitized alternate MediaSources from other authorized upstreams holding the same
	// deduplicated virtual item (probing missing upstreams concurrently with tight timeouts, and
	// omitting the active PlaySessionId so selecting an alternate upstream binds cleanly).
	if len(mappings) > 1 {
		cachedStreams := s.probeAlternateMediaSources(ctx, userID, dev, ipInfo, virtualItemID, chosen.Upstream.ID, mappings, altMediaProbePlayCap)
		// Rank alternate sources by live Smart Auto scores.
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

// ForwardPlaybackEvent handles upstream session lifecycle signaling after Relay has recorded
// the playback event locally.
//
// When user_state.upstream_state_sync is false (default):
//   - Playing and Progress events are NEVER synced to upstream (personal progress stays strictly local).
//   - Stopped events ONLY send a minimal protocol-only session-release notification (with PositionTicks: 0)
//     when an upstream PlaySessionId was opened, so upstream concurrency/device slots are released cleanly
//     without leaking or mutating upstream watch history/progress.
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

	sub := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(subPath), "/"))
	syncUpstream := false
	if us := s.UserState(); us != nil {
		syncUpstream = us.UpstreamStateSyncEnabled()
	}

	if !syncUpstream {
		if sub != "stopped" {
			return nil
		}
		if s.cacheStore != nil {
			s.cacheStore.InvalidateUser(sess.UserID)
		}
		// Only release an explicitly issued upstream play session slot (with PositionTicks=0 so
		// personal playback position is never written back to the upstream Emby account).
		if strings.TrimSpace(sess.UpstreamPlaySessionID) == "" {
			return nil
		}
		au, resolvedDev, err := s.resolveSessionUpstreamAndDevice(ctx, sess, dev)
		if err != nil {
			return err
		}
		releasePayload := map[string]any{
			"ItemId":        sess.UpstreamItemID,
			"MediaSourceId": sess.UpstreamMediaSourceID,
			"PlaySessionId": sess.UpstreamPlaySessionID,
			"PositionTicks": int64(0),
		}
		return s.callWithAuthRetry(ctx, resolvedDev, &au, ipInfo, func(cc upstream.CallContext) error {
			return s.upClient.ReportPlaying(ctx, cc, "/Stopped", releasePayload)
		})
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

	if s.cacheStore != nil && sub == "stopped" {
		s.cacheStore.InvalidateUser(sess.UserID)
	}
	return nil
}

// RecordDirectPlaybackEvent records a playback lifecycle event directly into Relay's local
// UserState store for clients that report Progress/Stopped with ItemId (and optional MediaSourceId)
// without a bound PlaySessionId (e.g. sessionless alternate-source direct streams).
func (s *Service) RecordDirectPlaybackEvent(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	virtualItemID string,
	virtualMediaSourceID string,
	subPath string,
	posTicks int64,
	isPaused bool,
) error {
	if dev != nil && dev.IsBlocked {
		return device.ErrDeviceBlocked
	}
	if strings.TrimSpace(virtualItemID) == "" {
		return metadata.ErrItemNotFound
	}
	chosen, err := s.resolvePrimaryAuthorizedMapping(ctx, userID, virtualItemID)
	if err != nil {
		return err
	}
	us := s.UserState()
	if us == nil {
		return nil
	}

	eventType := userstate.EventPlaying
	switch strings.ToLower(strings.TrimPrefix(strings.TrimSpace(subPath), "/")) {
	case "progress":
		eventType = userstate.EventProgress
	case "stopped":
		eventType = userstate.EventStopped
	}

	upstreamID := chosen.Authorized.Upstream.ID
	var editionTag string
	if virtualMediaSourceID != "" && s.store != nil {
		if ms, msErr := s.store.GetMediaSourceByID(ctx, virtualMediaSourceID); msErr == nil && ms != nil {
			if ms.UpstreamID != "" {
				upstreamID = ms.UpstreamID
			}
			editionTag = ms.EditionTag
		}
	}
	deviceID := ""
	if dev != nil {
		deviceID = dev.ID
	}
	var runtimeTicks int64
	if s.store != nil {
		if vi, viErr := s.store.GetVirtualItem(ctx, virtualItemID); viErr == nil && vi != nil {
			runtimeTicks = vi.RuntimeTicks
			if editionTag == "" {
				editionTag = vi.EditionTag
			}
		}
	}

	_, err = us.RecordPlaybackEvent(ctx, userstate.PlaybackEvent{
		UserID:        userID,
		GatewayItemID: virtualItemID,
		DeviceID:      deviceID,
		UpstreamID:    upstreamID,
		MediaSourceID: virtualMediaSourceID,
		EditionTag:    editionTag,
		PositionTicks: posTicks,
		RuntimeTicks:  runtimeTicks,
		IsPaused:      isPaused,
		EventType:     eventType,
		OccurredAt:    time.Now().UTC(),
	})
	if err == nil && s.cacheStore != nil && eventType == userstate.EventStopped {
		s.cacheStore.InvalidateUser(userID)
	}
	return err
}

// SetFavorite updates favorite status for virtualItemID strictly in Relay's local SQLite store
// for userID. Unless user_state.upstream_state_sync is explicitly enabled, no upstream Emby
// account is ever mutated, ensuring strict per-user isolation and offline resilience.
func (s *Service) SetFavorite(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	virtualItemID string,
	fav bool,
) (map[string]any, error) {
	if dev != nil && dev.IsBlocked {
		return nil, device.ErrDeviceBlocked
	}

	us := s.UserState()
	chosen, err := s.resolvePrimaryAuthorizedMapping(ctx, userID, virtualItemID)
	if err != nil {
		// Allow removing an existing local favorite even if its upstream was later disabled/removed.
		if !fav && us != nil {
			if hasState, hErr := us.HasUserState(ctx, userID, virtualItemID); hErr == nil && hasState {
				res, setErr := us.SetFavorite(ctx, userID, virtualItemID, false)
				if setErr != nil {
					return nil, setErr
				}
				if s.cacheStore != nil {
					s.cacheStore.InvalidateUser(userID)
				}
				return res, nil
			}
		}
		return nil, err
	}

	au := chosen.Authorized
	if us != nil && us.UpstreamStateSyncEnabled() && au.Account.AuthMode != "authorized_shared" {
		if err := s.ensureDeviceAllowed(ctx, dev, &au); err != nil {
			return nil, err
		}
		if err := s.callWithAuthRetry(ctx, dev, &au, ipInfo, func(cc upstream.CallContext) error {
			_, callErr := s.upClient.SetFavorite(ctx, cc, chosen.UpstreamItemID, fav)
			return callErr
		}); err != nil {
			return nil, err
		}
	}

	var res map[string]any
	if us != nil {
		res, err = us.SetFavorite(ctx, userID, virtualItemID, fav)
		if err != nil {
			return nil, err
		}
	} else {
		if err := s.store.SetFavorite(ctx, userID, virtualItemID, fav); err != nil {
			return nil, err
		}
		res = map[string]any{"IsFavorite": fav}
	}
	if s.cacheStore != nil {
		s.cacheStore.InvalidateUser(userID)
	}
	return res, nil
}

// SetPlayed updates played status for virtualItemID strictly in Relay's local SQLite store
// for userID. Unless user_state.upstream_state_sync is explicitly enabled, no upstream Emby
// account is ever mutated, ensuring strict per-user isolation and offline resilience.
func (s *Service) SetPlayed(
	ctx context.Context,
	userID string,
	dev *storage.Device,
	ipInfo clientip.Info,
	virtualItemID string,
	played bool,
) (map[string]any, error) {
	if dev != nil && dev.IsBlocked {
		return nil, device.ErrDeviceBlocked
	}

	us := s.UserState()
	chosen, err := s.resolvePrimaryAuthorizedMapping(ctx, userID, virtualItemID)
	if err != nil {
		// Allow clearing an existing local played record even if its upstream was later disabled/removed.
		if !played && us != nil {
			if hasState, hErr := us.HasUserState(ctx, userID, virtualItemID); hErr == nil && hasState {
				res, setErr := us.SetPlayed(ctx, userID, virtualItemID, false)
				if setErr != nil {
					return nil, setErr
				}
				if s.cacheStore != nil {
					s.cacheStore.InvalidateUser(userID)
				}
				return res, nil
			}
		}
		return nil, err
	}

	au := chosen.Authorized
	if us != nil && us.UpstreamStateSyncEnabled() && au.Account.AuthMode != "authorized_shared" {
		if err := s.ensureDeviceAllowed(ctx, dev, &au); err != nil {
			return nil, err
		}
		if err := s.callWithAuthRetry(ctx, dev, &au, ipInfo, func(cc upstream.CallContext) error {
			_, callErr := s.upClient.SetPlayed(ctx, cc, chosen.UpstreamItemID, played)
			return callErr
		}); err != nil {
			return nil, err
		}
	}

	var res map[string]any
	if us != nil {
		res, err = us.SetPlayed(ctx, userID, virtualItemID, played)
		if err != nil {
			return nil, err
		}
	} else {
		if err := s.store.UpsertPlaybackHistory(ctx, userID, virtualItemID, 0, played, played); err != nil {
			return nil, err
		}
		res = map[string]any{"Played": played, "PlaybackPositionTicks": int64(0)}
	}
	if s.cacheStore != nil {
		s.cacheStore.InvalidateUser(userID)
	}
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

	mappings, err := s.resolveAuthorizedItemMappings(ctx, userID, virtualItemID, auths)
	if err != nil {
		return nil, err
	}
	ordered := prioritizePrimaryCatalog(mappings)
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

func (s *Service) overlayQueryResultUserData(ctx context.Context, userID, _ string, qr map[string]any) {
	if qr == nil {
		return
	}
	if us := s.UserState(); us != nil {
		_ = us.OverlayQueryResult(ctx, userID, qr)
		return
	}
	userstate.StripUpstreamQueryResult(qr)
}

func (s *Service) overlayItemMapsUserData(ctx context.Context, userID string, items []map[string]any) {
	if len(items) == 0 {
		return
	}
	if us := s.UserState(); us != nil {
		_ = us.OverlayItemMaps(ctx, userID, items)
		return
	}
	userstate.StripUpstreamUserDataMaps(items)
}

func (s *Service) overlayItemUserData(ctx context.Context, userID, _ string, item map[string]any) {
	if item == nil {
		return
	}
	if us := s.UserState(); us != nil {
		_ = us.OverlayItem(ctx, userID, item)
		return
	}
	userstate.StripUpstreamUserData(item)
}

func (s *Service) overlayUserDataMap(ctx context.Context, userID, virtualItemID, _ string, ud map[string]any) {
	if ud == nil || userID == "" || virtualItemID == "" {
		return
	}
	for k := range ud {
		delete(ud, k)
	}
	if us := s.UserState(); us != nil {
		if fresh, err := us.BuildUserDataResponse(ctx, userID, virtualItemID); err == nil {
			for k, v := range fresh {
				ud[k] = v
			}
			return
		}
	}
	fresh := userstate.BuildUserDataMap(virtualItemID, nil, 0, "", nil)
	for k, v := range fresh {
		ud[k] = v
	}
}

func isUpstreamOfflineError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, device.ErrDeviceBlocked) ||
		errors.Is(err, device.ErrDeviceUnauthorized) ||
		errors.Is(err, metadata.ErrItemUnauthorized) ||
		errors.Is(err, metadata.ErrItemNotFound) {
		return false
	}
	if errors.Is(err, ErrPrimaryCatalogOffline) {
		return true
	}
	cat := upstream.CategoryOf(err)
	switch cat {
	case upstream.CategoryNetwork, upstream.CategoryUpstreamServer:
		return true
	default:
		return false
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

// maybeInjectClientDirectURL advertises a tokenized origin DirectStreamUrl for header-auth
// players. CDN URLs are not advertised: SenPlayer then never returns to Relay, so a client-side
// CDN 403/404 has no Proxy Pass fallback. CDN playback stays on the Relay URL and 302s at
// /Videos/stream. Failures are silent: PlaybackInfo keeps the Relay-relative URL.
func (s *Service) maybeInjectClientDirectURL(
	ctx context.Context,
	sess *storage.PlaybackSession,
	dev *storage.Device,
	ipInfo clientip.Info,
	chosen storage.AuthorizedUpstream,
	ms map[string]any,
	rec *storage.MediaSourceRecord,
	extraHeaders http.Header,
) {
	if s == nil || sess == nil || ms == nil || rec == nil {
		return
	}
	tm := s.transportManager()
	if tm == nil {
		return
	}
	if chosen.Upstream.DirectCDNDetected {
		return
	}
	clientName := ""
	if dev != nil {
		clientName = strings.TrimSpace(dev.ClientName)
		if sess.ClientName == "" {
			sess.ClientName = clientName
		}
	}
	if mode, disabled := tm.EffectivePolicy(chosen.Upstream, clientName); disabled != "" || mode == transport.PolicyProxy {
		return
	}

	cc, err := s.BuildCallContext(ctx, dev, chosen, ipInfo)
	if err != nil {
		return
	}
	cc.ExtraStreamHeaders = extraHeaders

	resolveCtx, cancel := context.WithTimeout(ctx, clientDirectResolveTimeout)
	defer cancel()

	headers := http.Header{"Range": {"bytes=0-65535"}}
	if dev != nil {
		if cn := strings.TrimSpace(dev.ClientName); cn != "" {
			headers.Set("User-Agent", cn)
		}
	}

	boundURL := ""
	if s.sessMgr != nil {
		boundURL = s.sessMgr.UpstreamStreamURL(sess.ID)
	}
	container := sanitizeContainer(rec.Container)
	dec, decErr := tm.ResolveStream(resolveCtx, transport.ResolveStreamRequest{
		Session:        sess,
		CallContext:    cc,
		Method:         http.MethodGet,
		Container:      container,
		ClientName:     clientName,
		ClientHeaders:  headers,
		BoundStreamURL: boundURL,
	})
	if dec != nil && dec.OpenResponse != nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(dec.OpenResponse.Body, 512))
		_ = dec.OpenResponse.Body.Close()
	}
	if decErr != nil || dec == nil {
		return
	}
	if dec.Mode != transport.ModeDirect {
		return
	}
	target := strings.TrimSpace(dec.RedirectURL)
	parsed, parseErr := url.Parse(target)
	if parseErr != nil || parsed == nil || parsed.Host == "" {
		return
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return
	}
	if parsed.User != nil {
		return
	}

	ms["DirectStreamUrl"] = target
	ms["Path"] = target
	ms["Protocol"] = "Http"
	ms["IsRemote"] = true
	ms["SupportsDirectPlay"] = true
	ms["SupportsDirectStream"] = true
	sess.PlayMethod = "DirectPlay"
	sess.TransportMode = dec.Mode
	sess.TransportReason = dec.Reason

	if s.sessMgr != nil {
		ttl := transport.InferRedirectBindingTTL(parsed, clientDirectBindingTTL)
		if ttl > 0 {
			s.sessMgr.SetRedirectBinding(sess.ID, session.RedirectBinding{
				URL:        target,
				StatusCode: dec.RedirectStatusCode,
				Mode:       dec.Mode,
				Reason:     dec.Reason,
				RequestKey: "playbackinfo-query",
				ExpiresAt:  time.Now().UTC().Add(ttl),
			})
		}
		_ = s.sessMgr.RecordTransportDecision(resolveCtx, sess.ID, dec.Mode, dec.Reason, "", "")
	}
	tm.RecordUpstreamSuccess(resolveCtx, chosen.Upstream.ID, dec.Mode, "")
	if s.logger != nil {
		s.logger.Info("playbackinfo advertised client-direct url",
			"session_id", sess.ID,
			"upstream_id", chosen.Upstream.ID,
			"transport_mode", dec.Mode,
			"redacted_target", dec.RedactedURL,
		)
	}
}

func bindableUpstreamDirectURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || upstream.DirectURLUsesCDNPlayPath(trimmed) {
		return ""
	}
	return trimmed
}

func findLiveItemSession(sessions []storage.PlaybackSession, userID, deviceID, itemID string) *storage.PlaybackSession {
	if userID == "" || deviceID == "" || itemID == "" {
		return nil
	}
	for i := range sessions {
		ps := sessions[i]
		if ps.UserID == userID && ps.DeviceID == deviceID && ps.VirtualItemID == itemID {
			copied := ps
			return &copied
		}
	}
	return nil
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
