package library

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"relay/internal/account"
	"relay/internal/cache"
	"relay/internal/metadata"
	"relay/internal/storage"
	"relay/internal/upstream"
)

const (
	defaultSyncBatchSize       = 200
	defaultSyncMinPause        = 200 * time.Millisecond
	maxTopLevelSyncItems       = 25000
	maxHierarchySyncItems      = 10000
	maxConcurrentLibrarySyncs  = 2
	periodicSyncCheckInterval  = 15 * time.Minute
	periodicIncrementalMinAge  = 30 * time.Minute
	incrementalOverlapDuration = 5 * time.Minute
)

// MappedLibraryView combines an upstream library mapping with its live sync state for Admin UI.
type MappedLibraryView struct {
	UpstreamID        string                    `json:"upstream_id"`
	UpstreamName      string                    `json:"upstream_name"`
	UpstreamLibraryID string                    `json:"upstream_library_id"`
	Name              string                    `json:"name"`
	CollectionType    string                    `json:"collection_type"`
	MappingSource     string                    `json:"mapping_source"`
	Confidence        float64                   `json:"confidence"`
	SyncState         *storage.LibrarySyncState `json:"sync_state,omitempty"`
}

// UnmappedLibraryView represents a discovered upstream library not yet mapped or ignored.
type UnmappedLibraryView struct {
	UpstreamID                  string                    `json:"upstream_id"`
	UpstreamName                string                    `json:"upstream_name"`
	UpstreamLibraryID           string                    `json:"upstream_library_id"`
	Name                        string                    `json:"name"`
	CollectionType              string                    `json:"collection_type"`
	ItemCountReported           int                       `json:"item_count_reported"`
	SuggestedVirtualLibraryID   string                    `json:"suggested_virtual_library_id"`
	SuggestedVirtualLibraryName string                    `json:"suggested_virtual_library_name,omitempty"`
	SuggestionConfidence        float64                   `json:"suggestion_confidence"`
	SuggestionReason            string                    `json:"suggestion_reason"`
	LastSeenAt                  time.Time                 `json:"last_seen_at"`
	SyncState                   *storage.LibrarySyncState `json:"sync_state,omitempty"`
}

// VirtualLibraryOverview is the Admin API representation of a virtual library with real metrics.
type VirtualLibraryOverview struct {
	storage.VirtualLibrary
	AllowedUserIDs   []string            `json:"allowed_user_ids"`
	Mappings         []MappedLibraryView `json:"mappings"`
	MappedCount      int                 `json:"mapped_count"`
	TotalMappedItems int                 `json:"total_mapped_items"`
	DedupedItems     int                 `json:"deduped_items"`
	IndexStatus      string              `json:"index_status"` // unmapped | not_indexed | syncing | partial | indexed | failed
	SyncProgress     float64             `json:"sync_progress"`
	LastSyncedAt     *time.Time          `json:"last_synced_at,omitempty"`
}

// LibrariesAdminOverview aggregates virtual libraries, unmapped libraries, and ignored libraries.
type LibrariesAdminOverview struct {
	VirtualLibraries  []VirtualLibraryOverview `json:"virtual_libraries"`
	UnmappedLibraries []UnmappedLibraryView    `json:"unmapped_libraries"`
	IgnoredLibraries  []MappedLibraryView      `json:"ignored_libraries"`
}

// UpstreamLibraryDetail represents one upstream library inside Upstream Drawer.
type UpstreamLibraryDetail struct {
	UpstreamID                  string                    `json:"upstream_id"`
	UpstreamLibraryID           string                    `json:"upstream_library_id"`
	Name                        string                    `json:"name"`
	CollectionType              string                    `json:"collection_type"`
	ItemCountReported           int                       `json:"item_count_reported"`
	Status                      string                    `json:"status"` // mapped | ignored | unmapped
	VirtualLibraryID            string                    `json:"virtual_library_id,omitempty"`
	VirtualLibraryName          string                    `json:"virtual_library_name,omitempty"`
	MappingSource               string                    `json:"mapping_source,omitempty"`
	SuggestedVirtualLibraryID   string                    `json:"suggested_virtual_library_id,omitempty"`
	SuggestedVirtualLibraryName string                    `json:"suggested_virtual_library_name,omitempty"`
	SuggestionConfidence        float64                   `json:"suggestion_confidence"`
	SuggestionReason            string                    `json:"suggestion_reason,omitempty"`
	SyncState                   *storage.LibrarySyncState `json:"sync_state,omitempty"`
}

// DiscoverResult reports per-upstream library discovery status.
type DiscoverResult struct {
	UpstreamID   string `json:"upstream_id"`
	UpstreamName string `json:"upstream_name"`
	Discovered   int    `json:"discovered"`
	AutoMapped   int    `json:"auto_mapped"`
	Error        string `json:"error,omitempty"`
}

// Service manages virtual libraries, upstream library discovery/mapping, and local metadata indexing.
type Service struct {
	store      *storage.Store
	accounts   *account.Service
	upClient   *upstream.Client
	mapper     *metadata.Mapper
	cacheStore *cache.Cache
	serverID   string
	logger     *slog.Logger

	syncSem     chan struct{}
	syncMu      sync.Mutex
	activeSyncs map[string]context.CancelFunc
	bgCtx       context.Context
	bgCancel    context.CancelFunc
	fullScanFn  func() bool
}

func NewService(
	store *storage.Store,
	accounts *account.Service,
	upClient *upstream.Client,
	mapper *metadata.Mapper,
	cacheStore *cache.Cache,
	serverID string,
	logger *slog.Logger,
) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	bgCtx, bgCancel := context.WithCancel(context.Background())
	return &Service{
		store:       store,
		accounts:    accounts,
		upClient:    upClient,
		mapper:      mapper,
		cacheStore:  cacheStore,
		serverID:    serverID,
		logger:      logger,
		syncSem:     make(chan struct{}, maxConcurrentLibrarySyncs),
		activeSyncs: make(map[string]context.CancelFunc),
		bgCtx:       bgCtx,
		bgCancel:    bgCancel,
	}
}

// Close cancels any running background sync jobs cleanly.
func (s *Service) Close() {
	if s == nil {
		return
	}
	if s.bgCancel != nil {
		s.bgCancel()
	}
	s.syncMu.Lock()
	for k, cancel := range s.activeSyncs {
		cancel()
		delete(s.activeSyncs, k)
	}
	s.syncMu.Unlock()
}

// RecoverStaleSyncs resets any leftover status='syncing' rows from a crashed/restarted process.
func (s *Service) RecoverStaleSyncs(ctx context.Context) (int64, error) {
	if s == nil || s.store == nil {
		return 0, nil
	}
	return s.store.RecoverStaleLibrarySyncs(ctx)
}

// SetFullLibraryScanProvider configures a runtime check controlling whether periodic
// background library scanning is permitted (defaults to false to prevent upstream bans).
func (s *Service) SetFullLibraryScanProvider(fn func() bool) {
	if s == nil {
		return
	}
	s.syncMu.Lock()
	s.fullScanFn = fn
	s.syncMu.Unlock()
}

func (s *Service) isFullLibraryScanEnabled() bool {
	if s == nil {
		return false
	}
	s.syncMu.Lock()
	fn := s.fullScanFn
	s.syncMu.Unlock()
	if fn == nil {
		return false
	}
	return fn()
}

// StartPeriodicSync periodically performs rate-limited incremental updates for completed indexed
// libraries ONLY when full_library_scan is explicitly enabled.
func (s *Service) StartPeriodicSync(ctx context.Context) {
	if s == nil || s.store == nil {
		return
	}
	ticker := time.NewTicker(periodicSyncCheckInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-s.bgCtx.Done():
			return
		case <-ticker.C:
			if !s.isFullLibraryScanEnabled() {
				continue
			}
			s.runPeriodicIncrementalPass(ctx)
		}
	}
}

func (s *Service) runPeriodicIncrementalPass(ctx context.Context) {
	states, err := s.store.ListLibrarySyncStates(ctx)
	if err != nil {
		s.logger.Warn("periodic library sync: failed to list sync states", "err", err)
		return
	}
	cutoff := time.Now().UTC().Add(-periodicIncrementalMinAge)
	for _, st := range states {
		if ctx.Err() != nil || s.bgCtx.Err() != nil || !s.isFullLibraryScanEnabled() {
			return
		}
		// Only run periodic incremental updates on already-completed indexed libraries;
		// never escalate partial/failed libraries into full scans automatically.
		if st.SyncMode != "indexed" || st.Status != "completed" {
			continue
		}
		lastRef := st.LastIncrementalAt
		if lastRef == nil {
			lastRef = st.LastSyncCompletedAt
		}
		if lastRef != nil && lastRef.After(cutoff) {
			continue
		}
		s.StartAsyncLibrarySync(st.UpstreamID, st.UpstreamLibraryID, "incremental")
	}
}

// ProcessDiscoveredViews persists raw upstream Emby /Users/{uid}/Views items into upstream_libraries,
// computes conservative auto-mapping suggestions, auto-maps high-confidence unmapped libraries
// (never overwriting manual mappings or ignored rows), and initializes library_sync_state rows.
func (s *Service) ProcessDiscoveredViews(ctx context.Context, upstreamID string, rawItems []any) (discovered int, autoMapped int, err error) {
	vlibs, err := s.store.ListVirtualLibraries(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("list virtual libraries: %w", err)
	}

	for _, elem := range rawItems {
		item, ok := elem.(map[string]any)
		if !ok || item == nil {
			continue
		}
		libID := strings.TrimSpace(stringVal(item["Id"]))
		if libID == "" {
			continue
		}
		name := strings.TrimSpace(stringVal(item["Name"]))
		if name == "" {
			name = libID
		}
		ct := strings.ToLower(strings.TrimSpace(stringVal(item["CollectionType"])))
		itemType := strings.TrimSpace(stringVal(item["Type"]))
		if itemType == "" {
			itemType = "CollectionFolder"
		}
		childCount := intVal(item["ChildCount"])

		sug := SuggestMapping(name, ct, vlibs)
		_, upErr := s.store.UpsertUpstreamLibrary(ctx, &storage.UpstreamLibrary{
			UpstreamID:                upstreamID,
			UpstreamLibraryID:         libID,
			Name:                      name,
			CollectionType:            ct,
			ItemType:                  itemType,
			SuggestedVirtualLibraryID: sug.VirtualLibraryID,
			SuggestionConfidence:      sug.Confidence,
			SuggestionReason:          sug.Reason,
			ItemCountReported:         childCount,
		})
		if upErr != nil {
			return discovered, autoMapped, fmt.Errorf("upsert upstream library %s: %w", libID, upErr)
		}
		discovered++

		if err := s.store.EnsureLibrarySyncState(ctx, upstreamID, libID); err != nil {
			s.logger.Warn("ensure library sync state failed", "upstream_id", upstreamID, "library_id", libID, "err", err)
		}

		if sug.AutoMap && sug.VirtualLibraryID != "" && sug.Confidence >= 0.85 {
			created, mapErr := s.store.EnsureAutoLibraryMapping(ctx, upstreamID, libID, sug.VirtualLibraryID, sug.Confidence)
			if mapErr != nil {
				s.logger.Warn("ensure auto library mapping failed", "upstream_id", upstreamID, "library_id", libID, "err", mapErr)
			} else if created {
				autoMapped++
			}
		}
	}

	return discovered, autoMapped, nil
}

// DiscoverUpstreamLibraries fetches /Users/{uid}/Views from upstreamID using an active configured
// upstream account and updates upstream_libraries + conservative auto-mappings.
func (s *Service) DiscoverUpstreamLibraries(ctx context.Context, upstreamID string) (DiscoverResult, error) {
	up, err := s.store.GetUpstreamByID(ctx, upstreamID)
	if err != nil {
		return DiscoverResult{UpstreamID: upstreamID, Error: err.Error()}, err
	}
	res := DiscoverResult{UpstreamID: up.ID, UpstreamName: up.Name}

	var views map[string]any
	if err := s.callServiceWithRetry(ctx, up, func(cc upstream.CallContext) error {
		var callErr error
		views, callErr = s.upClient.GetUserViews(ctx, cc)
		return callErr
	}); err != nil {
		res.Error = err.Error()
		return res, err
	}
	rawItems, _ := views["Items"].([]any)
	discovered, autoMapped, err := s.ProcessDiscoveredViews(ctx, up.ID, rawItems)
	res.Discovered = discovered
	res.AutoMapped = autoMapped
	if err != nil {
		res.Error = err.Error()
		return res, err
	}
	if discovered > 0 && s.cacheStore != nil {
		s.cacheStore.InvalidateAll()
	}
	return res, nil
}

// DiscoverAllUpstreams concurrently discovers libraries across all enabled upstreams.
func (s *Service) DiscoverAllUpstreams(ctx context.Context) ([]DiscoverResult, error) {
	upstreams, err := s.store.ListUpstreams(ctx)
	if err != nil {
		return nil, err
	}
	enabled := make([]storage.Upstream, 0, len(upstreams))
	for _, u := range upstreams {
		if u.Enabled {
			enabled = append(enabled, u)
		}
	}
	results := make([]DiscoverResult, len(enabled))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i, u := range enabled {
		wg.Add(1)
		go func(idx int, up storage.Upstream) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				results[idx] = DiscoverResult{UpstreamID: up.ID, UpstreamName: up.Name, Error: ctx.Err().Error()}
				return
			}
			defer func() { <-sem }()

			subCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
			defer cancel()
			dr, _ := s.DiscoverUpstreamLibraries(subCtx, up.ID)
			results[idx] = dr
		}(i, u)
	}
	wg.Wait()
	return results, nil
}

// TriggerSyncVirtualLibrary launches background sync tasks for every mapped upstream library
// belonging to virtualLibraryID. Returns the number of libraries queued.
func (s *Service) TriggerSyncVirtualLibrary(ctx context.Context, virtualLibraryID, mode string) (int, error) {
	if _, err := s.store.GetVirtualLibrary(ctx, virtualLibraryID); err != nil {
		return 0, err
	}
	mappings, err := s.store.ListLibraryMappings(ctx, virtualLibraryID, "")
	if err != nil {
		return 0, err
	}
	queued := 0
	for _, m := range mappings {
		if m.Status != "mapped" {
			continue
		}
		if s.StartAsyncLibrarySync(m.UpstreamID, m.UpstreamLibraryID, mode) {
			queued++
		}
	}
	return queued, nil
}

// TriggerSyncAll launches background sync tasks for every mapped upstream library across all enabled virtual libraries.
func (s *Service) TriggerSyncAll(ctx context.Context, mode string) (int, error) {
	vlibs, err := s.store.ListVirtualLibraries(ctx)
	if err != nil {
		return 0, err
	}
	enabledVLib := make(map[string]bool, len(vlibs))
	for _, vl := range vlibs {
		if vl.Enabled {
			enabledVLib[vl.ID] = true
		}
	}
	mappings, err := s.store.ListLibraryMappings(ctx, "", "")
	if err != nil {
		return 0, err
	}
	queued := 0
	for _, m := range mappings {
		if m.Status != "mapped" || m.VirtualLibraryID == nil || !enabledVLib[*m.VirtualLibraryID] {
			continue
		}
		if s.StartAsyncLibrarySync(m.UpstreamID, m.UpstreamLibraryID, mode) {
			queued++
		}
	}
	return queued, nil
}

// StartAsyncLibrarySync schedules a single non-overlapping background sync for (upstreamID, upstreamLibraryID).
func (s *Service) StartAsyncLibrarySync(upstreamID, upstreamLibraryID, mode string) bool {
	if mode == "" {
		mode = "full"
	}
	key := upstreamID + ":" + upstreamLibraryID
	s.syncMu.Lock()
	if _, running := s.activeSyncs[key]; running {
		s.syncMu.Unlock()
		return false
	}
	syncCtx, cancel := context.WithCancel(s.bgCtx)
	s.activeSyncs[key] = cancel
	s.syncMu.Unlock()

	go func() {
		defer func() {
			cancel()
			s.syncMu.Lock()
			delete(s.activeSyncs, key)
			s.syncMu.Unlock()
		}()

		select {
		case s.syncSem <- struct{}{}:
		case <-syncCtx.Done():
			return
		}
		defer func() { <-s.syncSem }()

		if err := s.SyncUpstreamLibrary(syncCtx, upstreamID, upstreamLibraryID, mode); err != nil && syncCtx.Err() == nil {
			s.logger.Warn("upstream library sync failed",
				"upstream_id", upstreamID,
				"library_id", upstreamLibraryID,
				"mode", mode,
				"err", err,
			)
		}
	}()
	return true
}

// SyncUpstreamLibrary performs a rate-limited, batched metadata sync for one upstream library,
// updating library_sync_state with live progress and never downloading media files.
func (s *Service) SyncUpstreamLibrary(ctx context.Context, upstreamID, upstreamLibraryID, mode string) error {
	up, err := s.store.GetUpstreamByID(ctx, upstreamID)
	if err != nil {
		return err
	}
	if !up.Enabled {
		return errors.New("upstream is disabled")
	}

	existingState, _ := s.store.GetLibrarySyncState(ctx, upstreamID, upstreamLibraryID)
	var prevIncrementalAt *time.Time
	if existingState != nil {
		prevIncrementalAt = existingState.LastIncrementalAt
		if prevIncrementalAt == nil {
			prevIncrementalAt = existingState.LastSyncCompletedAt
		}
	}

	now := time.Now().UTC()
	state := &storage.LibrarySyncState{
		UpstreamID:        upstreamID,
		UpstreamLibraryID: upstreamLibraryID,
		Status:            "syncing",
		SyncMode:          "indexed",
		LastSyncStartedAt: &now,
		LastError:         "",
	}
	if existingState != nil {
		state.IndexedItems = existingState.IndexedItems
		state.TotalUpstreamItems = existingState.TotalUpstreamItems
	}
	_ = s.store.UpsertLibrarySyncState(ctx, state)

	failState := func(syncErr error, indexedCount, totalCount int) error {
		st := "failed"
		if indexedCount > 0 {
			st = "partial"
		}
		pct := 0.0
		if totalCount > 0 && indexedCount > 0 {
			pct = float64(indexedCount) * 100.0 / float64(totalCount)
			if pct > 99.0 {
				pct = 99.0
			}
		}
		// Use a short detached cleanup context so cancellation/shutdown still persists final state.
		saveCtx, saveCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer saveCancel()
		_ = s.store.UpsertLibrarySyncState(saveCtx, &storage.LibrarySyncState{
			UpstreamID:         upstreamID,
			UpstreamLibraryID:  upstreamLibraryID,
			Status:             st,
			SyncMode:           "indexed",
			IndexedItems:       indexedCount,
			TotalUpstreamItems: totalCount,
			ProgressPercent:    pct,
			LastError:          syncErr.Error(),
		})
		return syncErr
	}

	cc, credRow, err := s.buildServiceCallContext(ctx, up)
	if err != nil {
		return failState(err, state.IndexedItems, state.TotalUpstreamItems)
	}
	getItemsWithRetry := func(q url.Values) (map[string]any, error) {
		res, callErr := s.upClient.GetItems(ctx, cc, true, q)
		if callErr != nil && upstream.CategoryOf(callErr) == upstream.CategoryTokenExpired &&
			strings.TrimSpace(cc.Account.UpstreamUsername) != "" && cc.Password != "" {
			if reauthErr := s.refreshServiceCallContext(ctx, &cc, credRow); reauthErr == nil {
				res, callErr = s.upClient.GetItems(ctx, cc, true, q)
			}
		}
		return res, callErr
	}

	// Rate-limiting pause derived from upstream.RateLimitRPS (minimum 200ms).
	pause := defaultSyncMinPause
	if up.RateLimitRPS > 0 {
		rpsPause := time.Duration(float64(time.Second) / up.RateLimitRPS)
		if rpsPause > pause {
			pause = rpsPause
		}
	}

	isIncremental := mode == "incremental" && prevIncrementalAt != nil && existingState != nil && existingState.Status == "completed"
	var incCutoff time.Time
	if isIncremental {
		incCutoff = prevIncrementalAt.Add(-incrementalOverlapDuration)
	}

	// Phase 1: Sync top-level Movies and Series first so Series rows exist before Seasons/Episodes.
	mappedVLibID := s.store.GetMappedVirtualLibraryID(ctx, up.ID, upstreamLibraryID)
	syncScanStart := time.Now().UTC()
	indexed := 0
	totalReported := 0
	partial := false
	hasSeries := false

	for offset := 0; offset < maxTopLevelSyncItems; offset += defaultSyncBatchSize {
		if ctx.Err() != nil {
			return failState(ctx.Err(), indexed, totalReported)
		}
		q := url.Values{
			"ParentId":         {upstreamLibraryID},
			"Recursive":        {"true"},
			"IncludeItemTypes": {"Movie,Series"},
			"Fields":           {"ProviderIds,OriginalTitle,DateCreated,PremiereDate,SortName,Overview,CommunityRating,MediaSources"},
			"StartIndex":       {strconv.Itoa(offset)},
			"Limit":            {strconv.Itoa(defaultSyncBatchSize)},
		}
		if isIncremental {
			q.Set("SortBy", "DateCreated")
			q.Set("SortOrder", "Descending")
		} else {
			q.Set("SortBy", "SortName")
			q.Set("SortOrder", "Ascending")
		}

		res, err := getItemsWithRetry(q)
		if err != nil {
			return failState(err, indexed, totalReported)
		}
		if res == nil {
			break
		}
		rawItems, _ := res["Items"].([]any)
		if total := intVal(res["TotalRecordCount"]); total > totalReported {
			totalReported = total
		}
		if len(rawItems) == 0 {
			break
		}

		allOlderThanCutoff := isIncremental
		for _, elem := range rawItems {
			itemMap, ok := elem.(map[string]any)
			if !ok || itemMap == nil {
				continue
			}
			if strings.EqualFold(stringVal(itemMap["Type"]), "Series") {
				hasSeries = true
			}
			if isIncremental {
				if dc := parseTimestamp(stringVal(itemMap["DateCreated"])); dc.IsZero() || !dc.Before(incCutoff) {
					allOlderThanCutoff = false
				}
			}
			if _, err := s.mapper.RewriteItemWithOptions(ctx, up.ID, s.serverID, itemMap, metadata.RewriteOptions{
				UpstreamLibraryID: upstreamLibraryID,
				VirtualLibraryID:  mappedVLibID,
			}); err != nil {
				s.logger.Warn("library sync rewrite item failed", "upstream_id", up.ID, "library_id", upstreamLibraryID, "err", err)
				continue
			}
			indexed++
		}

		pct := 0.0
		if totalReported > 0 {
			pct = float64(indexed) * 100.0 / float64(totalReported)
			if pct > 99.0 {
				pct = 99.0
			}
		}
		_ = s.store.UpsertLibrarySyncState(ctx, &storage.LibrarySyncState{
			UpstreamID:         upstreamID,
			UpstreamLibraryID:  upstreamLibraryID,
			Status:             "syncing",
			SyncMode:           "indexed",
			IndexedItems:       indexed,
			TotalUpstreamItems: totalReported,
			ProgressPercent:    pct,
			LastError:          "",
		})

		if isIncremental && allOlderThanCutoff {
			break
		}
		if len(rawItems) < defaultSyncBatchSize || (totalReported > 0 && offset+len(rawItems) >= totalReported) {
			break
		}
		if offset+defaultSyncBatchSize >= maxTopLevelSyncItems && totalReported > maxTopLevelSyncItems {
			partial = true
			break
		}

		if err := sleepWithContext(ctx, pause); err != nil {
			return failState(err, indexed, totalReported)
		}
	}

	// Reconcile deleted upstream Movie/Series items after a complete successful full scan
	// (preserves virtual_items, favorites, and playback_history).
	if !partial && !isIncremental && indexed > 0 {
		if pruned, pruneErr := s.store.PruneStaleLibraryItemMappings(ctx, up.ID, upstreamLibraryID, syncScanStart); pruneErr != nil {
			s.logger.Warn("prune stale library mappings failed", "upstream_id", up.ID, "library_id", upstreamLibraryID, "err", pruneErr)
		} else if pruned > 0 {
			s.logger.Info("pruned stale upstream item mappings", "upstream_id", up.ID, "library_id", upstreamLibraryID, "count", pruned)
		}
	}

	// Phase 2: Best-effort Season/Episode hierarchy indexing for compact TV libraries or AllowFullSync.
	// Note: Local indexed queries only serve top-level Movie/Series, so Phase 2 enriches hierarchy IDs
	// while still honoring cancellation cleanly.
	if hasSeries && !isIncremental && (up.AllowFullSync || totalReported <= 100) {
	phase2Loop:
		for _, subType := range []string{"Season", "Episode"} {
			for offset := 0; offset < maxHierarchySyncItems; offset += defaultSyncBatchSize {
				if ctx.Err() != nil {
					return failState(ctx.Err(), indexed, totalReported)
				}
				q := url.Values{
					"ParentId":         {upstreamLibraryID},
					"Recursive":        {"true"},
					"IncludeItemTypes": {subType},
					"Fields":           {"ProviderIds,OriginalTitle,DateCreated,PremiereDate,SortName,Overview"},
					"StartIndex":       {strconv.Itoa(offset)},
					"Limit":            {strconv.Itoa(defaultSyncBatchSize)},
				}
				res, err := getItemsWithRetry(q)
				if err != nil {
					s.logger.Warn("library sync phase 2 hierarchy fetch failed",
						"upstream_id", up.ID, "library_id", upstreamLibraryID, "type", subType, "err", err)
					break phase2Loop
				}
				if res == nil {
					break
				}
				rawItems, _ := res["Items"].([]any)
				if len(rawItems) == 0 {
					break
				}
				for _, elem := range rawItems {
					if itemMap, ok := elem.(map[string]any); ok && itemMap != nil {
						_, _ = s.mapper.RewriteItemWithOptions(ctx, up.ID, s.serverID, itemMap, metadata.RewriteOptions{
							UpstreamLibraryID: upstreamLibraryID,
							VirtualLibraryID:  mappedVLibID,
						})
					}
				}
				subTotal := intVal(res["TotalRecordCount"])
				if len(rawItems) < defaultSyncBatchSize || (subTotal > 0 && offset+len(rawItems) >= subTotal) {
					break
				}
				if err := sleepWithContext(ctx, pause); err != nil {
					return failState(err, indexed, totalReported)
				}
			}
		}
	}

	completedAt := time.Now().UTC()
	finalStatus := "completed"
	finalPct := 100.0
	if partial {
		finalStatus = "partial"
		if totalReported > 0 {
			finalPct = float64(indexed) * 100.0 / float64(totalReported)
		}
	}
	finalIndexed := indexed
	if isIncremental && existingState != nil && existingState.IndexedItems > finalIndexed {
		finalIndexed = existingState.IndexedItems
	}
	if totalReported == 0 {
		totalReported = finalIndexed
	}

	if err := s.store.UpsertLibrarySyncState(ctx, &storage.LibrarySyncState{
		UpstreamID:          upstreamID,
		UpstreamLibraryID:   upstreamLibraryID,
		Status:              finalStatus,
		SyncMode:            "indexed",
		IndexedItems:        finalIndexed,
		TotalUpstreamItems:  totalReported,
		ProgressPercent:     finalPct,
		LastSyncCompletedAt: &completedAt,
		LastIncrementalAt:   &completedAt,
		LastError:           "",
	}); err != nil {
		return err
	}

	if s.cacheStore != nil {
		s.cacheStore.InvalidateAll()
	}
	return nil
}

// BuildAdminOverview returns the complete real-time state of all Virtual Libraries,
// Mapped Upstream Libraries, Unmapped Upstream Libraries, and Ignored Libraries.
func (s *Service) BuildAdminOverview(ctx context.Context) (*LibrariesAdminOverview, error) {
	vlibs, err := s.store.ListVirtualLibraries(ctx)
	if err != nil {
		return nil, err
	}
	upLibs, err := s.store.ListUpstreamLibraries(ctx, "")
	if err != nil {
		return nil, err
	}
	mappings, err := s.store.ListLibraryMappings(ctx, "", "")
	if err != nil {
		return nil, err
	}
	syncStates, err := s.store.ListLibrarySyncStates(ctx)
	if err != nil {
		return nil, err
	}
	countsByVLib, err := s.store.GetVirtualLibraryItemCounts(ctx)
	if err != nil {
		return nil, err
	}

	vlibNameByID := make(map[string]string, len(vlibs))
	for _, vl := range vlibs {
		vlibNameByID[vl.ID] = vl.Name
	}

	syncByKey := make(map[string]*storage.LibrarySyncState, len(syncStates))
	for i := range syncStates {
		st := syncStates[i]
		syncByKey[st.UpstreamID+":"+st.UpstreamLibraryID] = &st
	}

	mappingByKey := make(map[string]storage.LibraryMapping, len(mappings))
	mappedByVLib := make(map[string][]MappedLibraryView)
	ignored := make([]MappedLibraryView, 0)

	for _, m := range mappings {
		key := m.UpstreamID + ":" + m.UpstreamLibraryID
		mappingByKey[key] = m
		view := MappedLibraryView{
			UpstreamID:        m.UpstreamID,
			UpstreamName:      m.UpstreamName,
			UpstreamLibraryID: m.UpstreamLibraryID,
			Name:              m.UpstreamLibName,
			CollectionType:    m.CollectionType,
			MappingSource:     m.MappingSource,
			Confidence:        m.Confidence,
			SyncState:         syncByKey[key],
		}
		if m.Status == "ignored" {
			ignored = append(ignored, view)
		} else if m.Status == "mapped" && m.VirtualLibraryID != nil {
			mappedByVLib[*m.VirtualLibraryID] = append(mappedByVLib[*m.VirtualLibraryID], view)
		}
	}

	unmapped := make([]UnmappedLibraryView, 0)
	for _, ul := range upLibs {
		key := ul.UpstreamID + ":" + ul.UpstreamLibraryID
		if m, exists := mappingByKey[key]; exists && m.Status != "unmapped" {
			continue
		}
		unmapped = append(unmapped, UnmappedLibraryView{
			UpstreamID:                  ul.UpstreamID,
			UpstreamName:                ul.UpstreamName,
			UpstreamLibraryID:           ul.UpstreamLibraryID,
			Name:                        ul.Name,
			CollectionType:              ul.CollectionType,
			ItemCountReported:           ul.ItemCountReported,
			SuggestedVirtualLibraryID:   ul.SuggestedVirtualLibraryID,
			SuggestedVirtualLibraryName: vlibNameByID[ul.SuggestedVirtualLibraryID],
			SuggestionConfidence:        ul.SuggestionConfidence,
			SuggestionReason:            ul.SuggestionReason,
			LastSeenAt:                  ul.LastSeenAt,
			SyncState:                   syncByKey[key],
		})
	}

	overviews := make([]VirtualLibraryOverview, 0, len(vlibs))
	for _, vl := range vlibs {
		mList := mappedByVLib[vl.ID]
		if mList == nil {
			mList = []MappedLibraryView{}
		}
		counts := countsByVLib[vl.ID]
		idxStatus, progress, lastSynced := aggregateSyncStatus(mList)
		allowed := storage.ParseUserIDAllowlist(vl.AllowedUserIDsJSON)
		if allowed == nil {
			allowed = []string{}
		}
		overviews = append(overviews, VirtualLibraryOverview{
			VirtualLibrary:   vl,
			AllowedUserIDs:   allowed,
			Mappings:         mList,
			MappedCount:      len(mList),
			TotalMappedItems: counts.TotalMappedItems,
			DedupedItems:     counts.DedupedItems,
			IndexStatus:      idxStatus,
			SyncProgress:     progress,
			LastSyncedAt:     lastSynced,
		})
	}

	return &LibrariesAdminOverview{
		VirtualLibraries:  overviews,
		UnmappedLibraries: unmapped,
		IgnoredLibraries:  ignored,
	}, nil
}

// ListUpstreamLibraryDetails returns all discovered libraries for one upstream with their
// mapping status, suggestion, and sync state (used in Upstream Drawer).
func (s *Service) ListUpstreamLibraryDetails(ctx context.Context, upstreamID string) ([]UpstreamLibraryDetail, error) {
	vlibs, err := s.store.ListVirtualLibraries(ctx)
	if err != nil {
		return nil, err
	}
	vlibName := make(map[string]string, len(vlibs))
	for _, vl := range vlibs {
		vlibName[vl.ID] = vl.Name
	}

	upLibs, err := s.store.ListUpstreamLibraries(ctx, upstreamID)
	if err != nil {
		return nil, err
	}
	mappings, err := s.store.ListLibraryMappings(ctx, "", upstreamID)
	if err != nil {
		return nil, err
	}
	syncStates, err := s.store.ListLibrarySyncStates(ctx)
	if err != nil {
		return nil, err
	}

	mapByLib := make(map[string]storage.LibraryMapping, len(mappings))
	for _, m := range mappings {
		mapByLib[m.UpstreamLibraryID] = m
	}
	syncByLib := make(map[string]*storage.LibrarySyncState)
	for i := range syncStates {
		if syncStates[i].UpstreamID == upstreamID {
			st := syncStates[i]
			syncByLib[st.UpstreamLibraryID] = &st
		}
	}

	out := make([]UpstreamLibraryDetail, 0, len(upLibs))
	for _, ul := range upLibs {
		d := UpstreamLibraryDetail{
			UpstreamID:                  ul.UpstreamID,
			UpstreamLibraryID:           ul.UpstreamLibraryID,
			Name:                        ul.Name,
			CollectionType:              ul.CollectionType,
			ItemCountReported:           ul.ItemCountReported,
			Status:                      "unmapped",
			SuggestedVirtualLibraryID:   ul.SuggestedVirtualLibraryID,
			SuggestedVirtualLibraryName: vlibName[ul.SuggestedVirtualLibraryID],
			SuggestionConfidence:        ul.SuggestionConfidence,
			SuggestionReason:            ul.SuggestionReason,
			SyncState:                   syncByLib[ul.UpstreamLibraryID],
		}
		if m, ok := mapByLib[ul.UpstreamLibraryID]; ok {
			d.Status = m.Status
			d.MappingSource = m.MappingSource
			if m.VirtualLibraryID != nil {
				d.VirtualLibraryID = *m.VirtualLibraryID
				d.VirtualLibraryName = vlibName[*m.VirtualLibraryID]
			}
		}
		out = append(out, d)
	}
	return out, nil
}

func aggregateSyncStatus(mappings []MappedLibraryView) (status string, progress float64, lastSynced *time.Time) {
	if len(mappings) == 0 {
		return "unmapped", 0, nil
	}
	var syncingCount, completedCount, partialCount, failedCount int
	var sumProgress float64
	for _, m := range mappings {
		st := m.SyncState
		if st == nil {
			continue
		}
		sumProgress += st.ProgressPercent
		if st.LastSyncCompletedAt != nil {
			if lastSynced == nil || st.LastSyncCompletedAt.After(*lastSynced) {
				t := *st.LastSyncCompletedAt
				lastSynced = &t
			}
		}
		switch st.Status {
		case "syncing":
			syncingCount++
		case "completed":
			completedCount++
		case "partial":
			partialCount++
		case "failed":
			failedCount++
		}
	}
	progress = sumProgress / float64(len(mappings))
	switch {
	case syncingCount > 0:
		return "syncing", progress, lastSynced
	case completedCount == len(mappings):
		return "indexed", 100, lastSynced
	case completedCount > 0 || partialCount > 0:
		return "partial", progress, lastSynced
	case failedCount > 0:
		return "failed", progress, lastSynced
	default:
		return "not_indexed", 0, lastSynced
	}
}

func (s *Service) callServiceWithRetry(ctx context.Context, up *storage.Upstream, fn func(cc upstream.CallContext) error) error {
	cc, credRow, err := s.buildServiceCallContext(ctx, up)
	if err != nil {
		return err
	}
	if err := fn(cc); err != nil {
		if upstream.CategoryOf(err) == upstream.CategoryTokenExpired &&
			strings.TrimSpace(cc.Account.UpstreamUsername) != "" && cc.Password != "" {
			if reauthErr := s.refreshServiceCallContext(ctx, &cc, credRow); reauthErr == nil {
				return fn(cc)
			}
		}
		return err
	}
	return nil
}

func (s *Service) refreshServiceCallContext(ctx context.Context, cc *upstream.CallContext, credRow *storage.UpstreamCredential) error {
	authResp, err := s.upClient.AuthenticateByName(ctx, *cc, cc.Account.UpstreamUsername, cc.Password)
	if err != nil {
		return err
	}
	if authResp == nil || strings.TrimSpace(authResp.AccessToken) == "" {
		return errors.New("upstream returned empty access token")
	}
	uid := strings.TrimSpace(authResp.User.ID)
	if uid == "" {
		uid = cc.Account.UpstreamUserID
	}
	expectedEncPw := ""
	if credRow != nil {
		expectedEncPw = credRow.EncryptedPassword
	}
	_, _ = s.accounts.SaveAuthResultIfCredMatches(ctx, cc.Account.ID, expectedEncPw, uid, "active", "", authResp.AccessToken)
	cc.AccessToken = authResp.AccessToken
	cc.Account.UpstreamUserID = uid
	return nil
}

func (s *Service) buildServiceCallContext(ctx context.Context, up *storage.Upstream) (upstream.CallContext, *storage.UpstreamCredential, error) {
	accs, err := s.store.ListUpstreamAccounts(ctx, up.ID)
	if err != nil {
		return upstream.CallContext{}, nil, err
	}
	sort.SliceStable(accs, func(i, j int) bool {
		if accs[i].Enabled != accs[j].Enabled {
			return accs[i].Enabled
		}
		return accs[i].Status == "active" && accs[j].Status != "active"
	})
	var chosen *storage.UpstreamAccount
	for i := range accs {
		if accs[i].Enabled && accs[i].Status != "disabled" {
			a := accs[i]
			chosen = &a
			break
		}
	}
	if chosen == nil {
		return upstream.CallContext{}, nil, errors.New("no enabled account configured for upstream")
	}

	_, credRow, err := s.store.GetUpstreamAccountWithCred(ctx, chosen.ID)
	if err != nil {
		return upstream.CallContext{}, nil, err
	}
	creds, err := s.accounts.DecryptCredentials(*credRow)
	if err != nil {
		return upstream.CallContext{}, nil, fmt.Errorf("decrypt upstream credentials: %w", err)
	}

	cc := upstream.CallContext{
		Upstream:    *up,
		Account:     *chosen,
		AccessToken: creds.AccessToken,
		Password:    creds.Password,
	}

	if cc.AccessToken == "" && strings.TrimSpace(chosen.UpstreamUsername) != "" && creds.Password != "" {
		if err := s.refreshServiceCallContext(ctx, &cc, credRow); err != nil {
			return upstream.CallContext{}, nil, err
		}
	}

	return cc, credRow, nil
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

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func parseTimestamp(raw string) time.Time {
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
