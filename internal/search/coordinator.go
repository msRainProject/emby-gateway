package search

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"relay/internal/cache"
	"relay/internal/matcher"
	"relay/internal/metadata"
	"relay/internal/storage"
)

const (
	maxBackgroundCompletions = 16
	maxFetchWindowPerSource  = 500
	diagnosticItemsCap       = 50
)

type targetExecResult struct {
	target    Target
	resp      TargetResponse
	err       error
	latencyMS int64
}

type cachedSnapshot struct {
	Media               []*VirtualMedia
	RawCount            int
	TotalRecordCount    int
	Complete            bool
	BackgroundPending   bool
	BackgroundCompleted bool
	Truncated           bool
	GraceTriggered      bool
	FirstResponseMS     int64
	TotalElapsedMS      int64
	FetchLimitPerSource int
	DeduplicationOn     bool
	Upstreams           []UpstreamDiagnostic
	ExecutedAt          time.Time
}

type searchFlight struct {
	done     chan struct{}
	cancel   context.CancelFunc
	snap     *cachedSnapshot
	err      error
	waiters  int
	finished bool
}

// Coordinator orchestrates concurrent realtime federated searches across authorized upstreams
// with bounded concurrency, per-upstream timeouts, non-empty-triggered Grace Period fast return,
// bounded background completion, singleflight coalescing, user-scoped caching, and health isolation.
type Coordinator struct {
	store    *storage.Store
	mapper   *metadata.Mapper
	cache    *cache.Cache
	health   *HealthTracker
	policyFn func() Policy
	logger   *slog.Logger

	closeMu  sync.RWMutex
	closed   bool
	bgCtx    context.Context
	bgCancel context.CancelFunc
	bgSem    chan struct{}
	bgWG     sync.WaitGroup

	flightMu sync.Mutex
	flights  map[string]*searchFlight

	// Per-user active background search cancellation (typeahead supersede):
	// when the same user starts a new distinct search query, cancel the previous query's
	// lingering background completion so rapid typing never saturates per-upstream slots.
	userBgMu     sync.Mutex
	userBgActive map[string]userBgEntry
}

type userBgEntry struct {
	queryKey string
	cancel   context.CancelFunc
}

// NewCoordinator constructs a Federated Search Coordinator.
func NewCoordinator(
	store *storage.Store,
	mapper *metadata.Mapper,
	cacheStore *cache.Cache,
	policyFn func() Policy,
	logger *slog.Logger,
) *Coordinator {
	if logger == nil {
		logger = slog.Default()
	}
	if policyFn == nil {
		policyFn = DefaultPolicy
	}
	bgCtx, bgCancel := context.WithCancel(context.Background())
	return &Coordinator{
		store:    store,
		mapper:   mapper,
		cache:    cacheStore,
		health:   NewHealthTracker(),
		policyFn: policyFn,
		logger:   logger,
		bgCtx:    bgCtx,
		bgCancel: bgCancel,
		bgSem:        make(chan struct{}, maxBackgroundCompletions),
		flights:      make(map[string]*searchFlight),
		userBgActive: make(map[string]userBgEntry),
	}
}

// Close rejects new searches, cancels all active foreground/background search work,
// and waits until every worker and persistence step finishes before SQLite closes.
func (c *Coordinator) Close() {
	if c == nil {
		return
	}
	c.closeMu.Lock()
	c.closed = true
	if c.bgCancel != nil {
		c.bgCancel()
	}
	c.closeMu.Unlock()
	c.bgWG.Wait()
}

func (c *Coordinator) enterWork() bool {
	c.closeMu.RLock()
	defer c.closeMu.RUnlock()
	if c.closed {
		return false
	}
	c.bgWG.Add(1)
	return true
}

// Health returns the reactive per-upstream search health tracker.
func (c *Coordinator) Health() *HealthTracker {
	if c == nil {
		return nil
	}
	return c.health
}

// Policy returns the active normalized runtime search policy.
func (c *Coordinator) Policy() Policy {
	if c == nil || c.policyFn == nil {
		return DefaultPolicy()
	}
	return NormalizePolicy(c.policyFn())
}

// Search executes a federated search over targets for req.
func (c *Coordinator) Search(ctx context.Context, req Request, targets []Target) (*Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !c.enterWork() {
		return nil, context.Canceled
	}
	defer c.bgWG.Done()

	policy := c.Policy()
	normQuery := matcher.NormalizeQuery(req.Query)
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode != "hints" {
		mode = "items"
	}
	req.Mode = mode

	startIndex := req.StartIndex
	if startIndex < 0 {
		startIndex = 0
	}
	limit := req.Limit
	if limit < 0 {
		limit = 0
	}

	if len(targets) == 0 {
		res := &Result{
			Items:            []any{},
			TotalRecordCount: 0,
			StartIndex:       startIndex,
			Complete:         true,
		}
		if req.IncludeDiagnostics {
			res.Diagnostics = &DiagnosticReport{
				Query:               req.Query,
				NormalizedQuery:     normQuery,
				Mode:                mode,
				Complete:            true,
				DeduplicationOn:     policy.Deduplication,
				FetchLimitPerSource: policy.MaxResultsPerUpstream,
				Upstreams:           []UpstreamDiagnostic{},
				Items:               []DiagnosticItem{},
				ExecutedAt:          time.Now().UTC(),
			}
		}
		return res, nil
	}

	fetchLimit := computeFetchLimit(policy.MaxResultsPerUpstream, startIndex, limit)
	cacheKey := buildSearchCacheKey(req, normQuery, fetchLimit, policy.Deduplication)
	cacheTTL := time.Duration(policy.CacheTTLSeconds) * time.Second

	// 1. Check user- and permission-scoped short-lived search cache.
	if !req.BypassCache && c.cache != nil && cacheTTL > 0 {
		if cached, ok := c.cache.Get(cacheKey); ok {
			if snap, valid := cached.(*cachedSnapshot); valid && snap != nil {
				return c.formatResult(ctx, req, normQuery, snap, true), nil
			}
		}
	}

	// Typeahead supersede: when the same user initiates a new page-0 search with a different
	// normalized query, cancel any lingering background completion from their prior keystroke.
	if req.UserID != "" && req.StartIndex == 0 && !req.BypassCache {
		c.supersedeUserBackground(req.UserID, normQuery)
	}

	// 2. Execute directly when BypassCache is requested (e.g. fresh diagnostic run);
	// otherwise coalesce identical concurrent searches via singleflight.
	var (
		snap *cachedSnapshot
		err  error
	)
	if req.BypassCache {
		snap, err = c.executeSearch(ctx, req, normQuery, targets, policy, fetchLimit, cacheKey, cacheTTL)
	} else {
		snap, err = c.doSingleflight(ctx, cacheKey, func(flightCtx context.Context) (*cachedSnapshot, error) {
			return c.executeSearch(flightCtx, req, normQuery, targets, policy, fetchLimit, cacheKey, cacheTTL)
		})
	}
	if err != nil {
		return nil, err
	}
	return c.formatResult(ctx, req, normQuery, snap, false), nil
}

func (c *Coordinator) doSingleflight(
	ctx context.Context,
	key string,
	fn func(context.Context) (*cachedSnapshot, error),
) (*cachedSnapshot, error) {
	c.flightMu.Lock()
	if f, exists := c.flights[key]; exists {
		f.waiters++
		c.flightMu.Unlock()
		return c.waitFlight(ctx, key, f)
	}
	flightCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	f := &searchFlight{
		done:    make(chan struct{}),
		cancel:  cancel,
		waiters: 1,
	}
	c.flights[key] = f
	c.flightMu.Unlock()

	go func() {
		var (
			snap *cachedSnapshot
			err  error
		)
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("search coordinator panic: %v", r)
			}
			c.flightMu.Lock()
			f.snap = snap
			f.err = err
			f.finished = true
			if c.flights[key] == f {
				delete(c.flights, key)
			}
			close(f.done)
			c.flightMu.Unlock()
			cancel()
		}()
		snap, err = fn(flightCtx)
	}()

	return c.waitFlight(ctx, key, f)
}

func (c *Coordinator) waitFlight(ctx context.Context, key string, f *searchFlight) (*cachedSnapshot, error) {
	select {
	case <-f.done:
		return f.snap, f.err
	case <-ctx.Done():
		c.flightMu.Lock()
		if !f.finished {
			f.waiters--
			if f.waiters <= 0 {
				if c.flights[key] == f {
					delete(c.flights, key)
				}
				f.cancel()
			}
		}
		c.flightMu.Unlock()
		return nil, ctx.Err()
	}
}

func (c *Coordinator) executeSearch(
	ctx context.Context,
	req Request,
	normQuery string,
	targets []Target,
	policy Policy,
	fetchLimit int,
	cacheKey string,
	cacheTTL time.Duration,
) (*cachedSnapshot, error) {
	startTime := time.Now()
	var startGen uint64
	if c.cache != nil {
		startGen = c.cache.Generation()
	}

	// Partition eligible targets vs upstreams currently in reactive cooldown / 429 backoff.
	activeTargets := make([]Target, 0, len(targets))
	skippedDiags := make([]UpstreamDiagnostic, 0)
	for _, tgt := range targets {
		if ok, reason := c.health.Allow(tgt.Upstream.ID); !ok {
			skippedDiags = append(skippedDiags, UpstreamDiagnostic{
				UpstreamID:        tgt.Upstream.ID,
				UpstreamName:      tgt.Upstream.Name,
				UpstreamLibraryID: tgt.UpstreamLibraryID,
				Status:            "skipped_cooldown",
				Error:             reason,
			})
			continue
		}
		activeTargets = append(activeTargets, tgt)
	}

	if len(activeTargets) == 0 {
		if len(skippedDiags) > 0 {
			return nil, fmt.Errorf("all authorized upstreams are temporarily in search cooldown (%s)", skippedDiags[0].Error)
		}
		return &cachedSnapshot{
			Complete:            true,
			FetchLimitPerSource: fetchLimit,
			DeduplicationOn:     policy.Deduplication,
			ExecutedAt:          time.Now().UTC(),
		}, nil
	}

	totalTimeout := time.Duration(policy.TotalTimeoutMS) * time.Millisecond
	upTimeout := time.Duration(policy.UpstreamTimeoutMS) * time.Millisecond
	gracePeriod := time.Duration(policy.GracePeriodMS) * time.Millisecond

	workCtx, workCancel := context.WithTimeout(c.bgCtx, totalTimeout)
	handedOff := false
	defer func() {
		if !handedOff {
			workCancel()
		}
	}()
	resultCh := make(chan targetExecResult, len(activeTargets))

	conc := policy.MaxConcurrency
	if len(activeTargets) < conc {
		conc = len(activeTargets)
	}
	if conc < 1 {
		conc = 1
	}
	sem := make(chan struct{}, conc)

	var workerWG sync.WaitGroup
	for _, tgt := range activeTargets {
		workerWG.Add(1)
		go func(t Target) {
			defer workerWG.Done()
			tStart := time.Now()
			defer func() {
				if r := recover(); r != nil {
					resultCh <- targetExecResult{
						target:    t,
						err:       fmt.Errorf("search worker panic: %v", r),
						latencyMS: time.Since(tStart).Milliseconds(),
					}
				}
			}()

			// Acquire global bounded concurrency slot.
			select {
			case sem <- struct{}{}:
			case <-workCtx.Done():
				resultCh <- targetExecResult{target: t, err: workCtx.Err(), latencyMS: time.Since(tStart).Milliseconds()}
				return
			}
			defer func() { <-sem }()

			// Acquire per-upstream concurrency cap slot and re-verify cooldown/429 backoff right before dispatch.
			releaseUp, skipReason, slotErr := c.health.AcquireSlot(workCtx, t.Upstream.ID)
			if slotErr != nil {
				resultCh <- targetExecResult{target: t, err: slotErr, latencyMS: time.Since(tStart).Milliseconds()}
				return
			}
			if skipReason != "" {
				resultCh <- targetExecResult{target: t, err: errSkippedCooldown(skipReason), latencyMS: time.Since(tStart).Milliseconds()}
				return
			}
			defer releaseUp()

			effTimeout := upTimeout
			if t.Upstream.RequestTimeoutMS > 0 {
				cfgTimeout := time.Duration(t.Upstream.RequestTimeoutMS) * time.Millisecond
				if cfgTimeout < effTimeout {
					effTimeout = cfgTimeout
				}
			}
			subCtx, subCancel := context.WithTimeout(workCtx, effTimeout)
			defer subCancel()

			resp, callErr := t.Execute(subCtx, fetchLimit)
			resultCh <- targetExecResult{
				target:    t,
				resp:      resp,
				err:       callErr,
				latencyMS: time.Since(tStart).Milliseconds(),
			}
		}(tgt)
	}

	// Track worker lifetime cleanly under c.bgWG so Coordinator.Close() guarantees zero leaks.
	c.bgWG.Add(1)
	go func() {
		defer c.bgWG.Done()
		workerWG.Wait()
	}()

	collected := make([]targetExecResult, 0, len(activeTargets))
	received := 0
	hasNonEmpty := false
	graceTriggered := false
	var firstRespMS int64
	var graceTimer *time.Timer
	var graceCh <-chan time.Time
	// For offset-paginated cache misses (StartIndex > 0), wait for full completion up to TotalTimeoutMS
	// instead of cutting early at Grace Period so pagination offsets remain stable.
	allowGraceEarlyReturn := req.StartIndex == 0

collectLoop:
	for received < len(activeTargets) {
		select {
		case res := <-resultCh:
			received++
			var skipErr errSkippedCooldown
			if errors.As(res.err, &skipErr) {
				skippedDiags = append(skippedDiags, UpstreamDiagnostic{
					UpstreamID:        res.target.Upstream.ID,
					UpstreamName:      res.target.Upstream.Name,
					UpstreamLibraryID: res.target.UpstreamLibraryID,
					Status:            "skipped_cooldown",
					Error:             string(skipErr),
				})
				continue
			}
			if res.err != nil {
				c.health.RecordFailure(res.target.Upstream.ID, res.err)
			} else {
				c.health.RecordSuccess(res.target.Upstream.ID)
			}
			collected = append(collected, res)

			// Critical fix over Emby-In-One: arm Grace Period ONLY after the first NON-EMPTY
			// valid result arrives (never on empty or errored responses).
			if res.err == nil && len(res.resp.RawItems) > 0 && !hasNonEmpty {
				hasNonEmpty = true
				firstRespMS = time.Since(startTime).Milliseconds()
				if allowGraceEarlyReturn && received < len(activeTargets) {
					if gracePeriod <= 0 {
						graceTriggered = true
						break collectLoop
					}
					graceTimer = time.NewTimer(gracePeriod)
					graceCh = graceTimer.C
				}
			}

		case <-graceCh:
			graceTriggered = true
			// Non-blocking drain of any results already buffered in resultCh before returning.
		drainGrace:
			for received < len(activeTargets) {
				select {
				case res := <-resultCh:
					received++
					var skipErr errSkippedCooldown
					if errors.As(res.err, &skipErr) {
						skippedDiags = append(skippedDiags, UpstreamDiagnostic{
							UpstreamID:        res.target.Upstream.ID,
							UpstreamName:      res.target.Upstream.Name,
							UpstreamLibraryID: res.target.UpstreamLibraryID,
							Status:            "skipped_cooldown",
							Error:             string(skipErr),
						})
					} else {
						if res.err != nil {
							c.health.RecordFailure(res.target.Upstream.ID, res.err)
						} else {
							c.health.RecordSuccess(res.target.Upstream.ID)
						}
						collected = append(collected, res)
					}
				default:
					break drainGrace
				}
			}
			break collectLoop

		case <-workCtx.Done():
			break collectLoop

		case <-ctx.Done():
			if graceTimer != nil {
				graceTimer.Stop()
			}
			workCancel()
			return nil, ctx.Err()
		}
	}

	if graceTimer != nil {
		graceTimer.Stop()
	}

	remaining := len(activeTargets) - received
	bgPending := false
	acquiredBgSlot := false

	// Decide whether to hand remaining slow upstreams to bounded background completion.
	// IMPORTANT: Reserve the slot now, build & cache the initial foreground snapshot FIRST,
	// and ONLY THEN launch completeInBackground so background completion can NEVER race ahead
	// and be overwritten by the older foreground partial snapshot!
	if remaining > 0 && policy.BackgroundCompletion && workCtx.Err() == nil && c.bgCtx.Err() == nil {
		select {
		case c.bgSem <- struct{}{}:
			if c.enterWork() {
				bgPending = true
				acquiredBgSlot = true
			} else {
				<-c.bgSem
				workCancel()
			}
		default:
			workCancel()
		}
	} else {
		workCancel()
	}

	snap, err := c.buildSnapshot(
		ctx,
		req,
		policy,
		fetchLimit,
		startTime,
		firstRespMS,
		graceTriggered,
		bgPending,
		false,
		activeTargets,
		collected,
		skippedDiags,
	)
	if err != nil {
		if acquiredBgSlot {
			workCancel()
			<-c.bgSem
			c.bgWG.Done()
		}
		return nil, err
	}

	// Publish initial foreground snapshot BEFORE starting background completion goroutine.
	// Only cache when the snapshot is complete OR a background completion worker was genuinely
	// launched to upgrade it (never freeze an incomplete timed-out/pool-saturated snapshot for full TTL).
	if !req.BypassCache && c.cache != nil && cacheTTL > 0 && (snap.Complete || acquiredBgSlot) {
		c.cache.SetIfGeneration(cacheKey, snap, cacheTTL, startGen)
	}

	if acquiredBgSlot {
		if req.UserID != "" && !req.BypassCache {
			c.registerUserBackground(req.UserID, normQuery, workCancel)
		}
		initialCopy := make([]targetExecResult, len(collected))
		copy(initialCopy, collected)
		skippedCopy := make([]UpstreamDiagnostic, len(skippedDiags))
		copy(skippedCopy, skippedDiags)
		allActiveCopy := make([]Target, len(activeTargets))
		copy(allActiveCopy, activeTargets)

		handedOff = true
		go c.completeInBackground(
			workCtx,
			workCancel,
			req,
			normQuery,
			policy,
			fetchLimit,
			cacheKey,
			cacheTTL,
			startGen,
			startTime,
			firstRespMS,
			graceTriggered,
			received,
			allActiveCopy,
			initialCopy,
			skippedCopy,
			resultCh,
		)
	}
	return snap, nil
}

func (c *Coordinator) completeInBackground(
	workCtx context.Context,
	workCancel context.CancelFunc,
	req Request,
	normQuery string,
	policy Policy,
	fetchLimit int,
	cacheKey string,
	cacheTTL time.Duration,
	startGen uint64,
	startTime time.Time,
	firstRespMS int64,
	graceTriggered bool,
	initialReceived int,
	allActiveTargets []Target,
	collected []targetExecResult,
	skippedDiags []UpstreamDiagnostic,
	resultCh <-chan targetExecResult,
) {
	defer func() {
		workCancel()
		c.clearUserBackground(req.UserID, normQuery)
		<-c.bgSem
		c.bgWG.Done()
	}()

	totalActive := len(allActiveTargets)
	received := initialReceived
	lateCount := 0
	for received < totalActive {
		select {
		case res := <-resultCh:
			received++
			var skipErr errSkippedCooldown
			if errors.As(res.err, &skipErr) {
				skippedDiags = append(skippedDiags, UpstreamDiagnostic{
					UpstreamID:        res.target.Upstream.ID,
					UpstreamName:      res.target.Upstream.Name,
					UpstreamLibraryID: res.target.UpstreamLibraryID,
					Status:            "skipped_cooldown",
					Error:             string(skipErr),
				})
				continue
			}
			lateCount++
			if res.err != nil {
				c.health.RecordFailure(res.target.Upstream.ID, res.err)
			} else {
				c.health.RecordSuccess(res.target.Upstream.ID)
			}
			collected = append(collected, res)
		case <-workCtx.Done():
			goto finalize
		}
	}

finalize:
	if lateCount == 0 {
		// Even when no late targets succeeded before workCtx timed out, update the cached snapshot
		// so BackgroundPending clears cleanly and diagnostics reflect timed-out targets.
		persistCtx, persistCancel := context.WithTimeout(c.bgCtx, 5*time.Second)
		defer persistCancel()
		if updatedSnap, err := c.buildSnapshot(
			persistCtx, req, policy, fetchLimit, startTime, firstRespMS, graceTriggered,
			false, true, allActiveTargets, collected, skippedDiags,
		); err == nil && !req.BypassCache && c.cache != nil && cacheTTL > 0 {
			c.cache.SetIfGeneration(cacheKey, updatedSnap, cacheTTL, startGen)
		}
		return
	}
	// Use a bounded persistence context detached from expired workCtx so late results collected
	// right before totalTimeout still persist cleanly while honoring Coordinator shutdown (c.bgCtx).
	persistCtx, persistCancel := context.WithTimeout(c.bgCtx, 5*time.Second)
	defer persistCancel()

	// Build updated complete snapshot, persisting newly discovered source mappings onto stable virtual IDs.
	updatedSnap, err := c.buildSnapshot(
		persistCtx,
		req,
		policy,
		fetchLimit,
		startTime,
		firstRespMS,
		graceTriggered,
		false,
		true,
		allActiveTargets,
		collected,
		skippedDiags,
	)
	if err != nil {
		return
	}
	// Mark targets that arrived after Grace Period in diagnostics.
	initialSet := make(map[string]struct{}, len(collected)-lateCount)
	for i := 0; i < len(collected)-lateCount; i++ {
		initialSet[targetKey(collected[i].target)] = struct{}{}
	}
	for i := range updatedSnap.Upstreams {
		k := updatedSnap.Upstreams[i].UpstreamID + ":" + updatedSnap.Upstreams[i].UpstreamLibraryID
		if _, wasInitial := initialSet[k]; !wasInitial && updatedSnap.Upstreams[i].Status != "skipped_cooldown" {
			updatedSnap.Upstreams[i].CompletedInBg = true
		}
	}

	if !req.BypassCache && c.cache != nil && cacheTTL > 0 {
		c.cache.SetIfGeneration(cacheKey, updatedSnap, cacheTTL, startGen)
	}
}

func (c *Coordinator) supersedeUserBackground(userID, nextQuery string) {
	c.userBgMu.Lock()
	prev, ok := c.userBgActive[userID]
	if ok && prev.queryKey != nextQuery {
		delete(c.userBgActive, userID)
		c.userBgMu.Unlock()
		if prev.cancel != nil {
			prev.cancel()
		}
		return
	}
	c.userBgMu.Unlock()
}

func (c *Coordinator) registerUserBackground(userID, queryKey string, cancel context.CancelFunc) {
	c.userBgMu.Lock()
	prev, ok := c.userBgActive[userID]
	c.userBgActive[userID] = userBgEntry{queryKey: queryKey, cancel: cancel}
	c.userBgMu.Unlock()
	if ok && prev.queryKey != queryKey && prev.cancel != nil {
		prev.cancel()
	}
}

func (c *Coordinator) clearUserBackground(userID, queryKey string) {
	if userID == "" {
		return
	}
	c.userBgMu.Lock()
	if cur, ok := c.userBgActive[userID]; ok && cur.queryKey == queryKey {
		delete(c.userBgActive, userID)
	}
	c.userBgMu.Unlock()
}

func (c *Coordinator) buildSnapshot(
	ctx context.Context,
	req Request,
	policy Policy,
	fetchLimit int,
	startTime time.Time,
	firstRespMS int64,
	graceTriggered bool,
	bgPending bool,
	bgCompleted bool,
	allActiveTargets []Target,
	collected []targetExecResult,
	skippedDiags []UpstreamDiagnostic,
) (*cachedSnapshot, error) {
	var (
		successCount int
		firstErr     error
		truncated    bool
	)
	batches := make([]rawBatch, 0, len(collected))
	diags := make([]UpstreamDiagnostic, 0, len(collected)+len(skippedDiags))
	seenTargets := make(map[string]struct{}, len(collected))

	for _, r := range collected {
		seenTargets[targetKey(r.target)] = struct{}{}
		ud := UpstreamDiagnostic{
			UpstreamID:        r.target.Upstream.ID,
			UpstreamName:      r.target.Upstream.Name,
			UpstreamLibraryID: r.target.UpstreamLibraryID,
			LatencyMS:         r.latencyMS,
			ResultCount:       len(r.resp.RawItems),
			ReportedTotal:     r.resp.ReportedTotal,
		}
		if r.err != nil {
			if firstErr == nil {
				firstErr = r.err
			}
			if errors.Is(r.err, context.DeadlineExceeded) {
				ud.Status = "timeout"
			} else {
				ud.Status = "error"
			}
			ud.Error = r.err.Error()
			diags = append(diags, ud)
			continue
		}
		successCount++
		if len(r.resp.RawItems) == 0 {
			ud.Status = "empty"
		} else {
			ud.Status = "ok"
			batches = append(batches, rawBatch{
				Target: r.target,
				Items:  r.resp.RawItems,
			})
			// Only flag truncation when an upstream actually filled the requested fetch window
			// and reported more matching records beyond it.
			if len(r.resp.RawItems) >= fetchLimit && r.resp.ReportedTotal > len(r.resp.RawItems) {
				truncated = true
			}
		}
		diags = append(diags, ud)
	}

	// Record still-pending or timed-out targets transparently for diagnostics.
	for _, t := range allActiveTargets {
		if _, done := seenTargets[targetKey(t)]; done {
			continue
		}
		status := "timeout"
		if bgPending {
			status = "pending_background"
		}
		diags = append(diags, UpstreamDiagnostic{
			UpstreamID:        t.Upstream.ID,
			UpstreamName:      t.Upstream.Name,
			UpstreamLibraryID: t.UpstreamLibraryID,
			Status:            status,
			LatencyMS:         time.Since(startTime).Milliseconds(),
		})
	}
	diags = append(diags, skippedDiags...)

	// Sort upstream diagnostics deterministically by upstream name + library ID.
	sort.SliceStable(diags, func(i, j int) bool {
		if diags[i].UpstreamName != diags[j].UpstreamName {
			return diags[i].UpstreamName < diags[j].UpstreamName
		}
		return diags[i].UpstreamLibraryID < diags[j].UpstreamLibraryID
	})

	if successCount == 0 {
		if firstErr != nil {
			return nil, firstErr
		}
		if len(skippedDiags) > 0 {
			return nil, fmt.Errorf("all upstreams skipped or timed out (%s)", skippedDiags[0].Error)
		}
		return nil, context.DeadlineExceeded
	}

	media, rawCount := mergeAndPersist(ctx, batches, mergeOptions{
		Mode:                     req.Mode,
		ServerID:                 req.ServerID,
		Query:                    req.Query,
		EnableDedup:              policy.Deduplication,
		StripMediaSourcesFromDTO: req.StripMediaSourcesFromDTO,
		DeniedLibraryKeys:        req.DeniedLibraryKeys,
		Store:                    c.store,
		Mapper:                   c.mapper,
	})

	SortVirtualMedia(media, req.Query, req.SortBy, req.SortDescending)

	if firstRespMS == 0 && len(media) > 0 {
		firstRespMS = time.Since(startTime).Milliseconds()
	}

	return &cachedSnapshot{
		Media:               media,
		RawCount:            rawCount,
		TotalRecordCount:    len(media),
		Complete:            !bgPending && len(collected) == len(allActiveTargets),
		BackgroundPending:   bgPending,
		BackgroundCompleted: bgCompleted,
		Truncated:           truncated,
		GraceTriggered:      graceTriggered,
		FirstResponseMS:     firstRespMS,
		TotalElapsedMS:      time.Since(startTime).Milliseconds(),
		FetchLimitPerSource: fetchLimit,
		DeduplicationOn:     policy.Deduplication,
		Upstreams:           diags,
		ExecutedAt:          time.Now().UTC(),
	}, nil
}

func (c *Coordinator) formatResult(
	ctx context.Context,
	req Request,
	normQuery string,
	snap *cachedSnapshot,
	cacheHit bool,
) *Result {
	startIndex := req.StartIndex
	if startIndex < 0 {
		startIndex = 0
	}
	limit := req.Limit

	total := len(snap.Media)
	sliced := sliceMedia(snap.Media, startIndex, limit)

	outItems := make([]any, 0, len(sliced))
	for _, vm := range sliced {
		dto := cloneMap(vm.DTO)
		if req.PostProcessItem != nil && req.Mode != "hints" {
			req.PostProcessItem(ctx, dto, vm.PrimaryAuthMode)
		}
		outItems = append(outItems, dto)
	}

	res := &Result{
		Items:             outItems,
		TotalRecordCount:  total,
		StartIndex:        startIndex,
		Complete:          snap.Complete,
		BackgroundPending: snap.BackgroundPending,
		Truncated:         snap.Truncated,
		CacheHit:          cacheHit,
	}

	if req.IncludeDiagnostics {
		multiCount := 0
		diagItems := make([]DiagnosticItem, 0, min(len(snap.Media), diagnosticItemsCap))
		for _, vm := range snap.Media {
			if len(vm.Sources) > 1 {
				multiCount++
			}
			if len(diagItems) < diagnosticItemsCap {
				srcs := make([]SourceReference, len(vm.Sources))
				copy(srcs, vm.Sources)
				diagItems = append(diagItems, DiagnosticItem{
					VirtualItemID:  vm.VirtualItemID,
					Title:          vm.Title,
					OriginalTitle:  vm.OriginalTitle,
					ItemType:       vm.ItemType,
					ProductionYear: vm.ProductionYear,
					TMDBID:         vm.TMDBID,
					IMDbID:         vm.IMDbID,
					TVDBID:         vm.TVDBID,
					RelevanceScore: vm.RelevanceScore,
					SourceCount:    len(vm.Sources),
					MatchBasis:     vm.MatchBasis,
					Sources:        srcs,
				})
			}
		}
		upsCopy := make([]UpstreamDiagnostic, len(snap.Upstreams))
		copy(upsCopy, snap.Upstreams)

		res.Diagnostics = &DiagnosticReport{
			Query:               req.Query,
			NormalizedQuery:     normQuery,
			Mode:                req.Mode,
			CacheHit:            cacheHit,
			FirstResponseMS:     snap.FirstResponseMS,
			TotalElapsedMS:      snap.TotalElapsedMS,
			GraceTriggered:      snap.GraceTriggered,
			BackgroundPending:   snap.BackgroundPending,
			BackgroundCompleted: snap.BackgroundCompleted,
			Complete:            snap.Complete,
			Truncated:           snap.Truncated,
			DeduplicationOn:     snap.DeduplicationOn,
			RawCount:            snap.RawCount,
			DedupedCount:        len(snap.Media),
			MultiSourceCount:    multiCount,
			TotalRecordCount:    total,
			FetchLimitPerSource: snap.FetchLimitPerSource,
			Upstreams:           upsCopy,
			Items:               diagItems,
			ExecutedAt:          snap.ExecutedAt,
		}
	}
	return res
}

func computeFetchLimit(defaultLimit, startIndex, limit int) int {
	if defaultLimit < 10 {
		defaultLimit = 50
	}
	needed := defaultLimit
	if limit > 0 {
		if want := startIndex + limit; want > needed {
			needed = want
		}
	} else if startIndex > 0 {
		if want := startIndex + defaultLimit; want > needed {
			needed = want
		}
	}
	if needed > maxFetchWindowPerSource {
		needed = maxFetchWindowPerSource
	}
	return needed
}

func buildSearchCacheKey(req Request, normQuery string, fetchLimit int, dedup bool) string {
	types := normalizeCSVTokens(req.ItemTypes)
	excludes := normalizeCSVTokens(req.ExcludeItemTypes)
	raw := fmt.Sprintf(
		"scope=%s|q=%s|mode=%s|types=%s|excl=%s|vlib=%s|sort=%s|desc=%t|win=%d|dedup=%t|extra=%s",
		req.ScopeFingerprint,
		normQuery,
		req.Mode,
		strings.Join(types, ","),
		strings.Join(excludes, ","),
		req.ParentVirtualLibID,
		strings.ToLower(strings.TrimSpace(req.SortBy)),
		req.SortDescending,
		fetchLimit,
		dedup,
		req.ExtraFilterKey,
	)
	sum := sha256.Sum256([]byte(raw))
	return cache.BuildUserKey(req.UserID, "fedsearch", hex.EncodeToString(sum[:16]))
}

func normalizeCSVTokens(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, v := range in {
		if s := strings.ToLower(strings.TrimSpace(v)); s != "" {
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

func sliceMedia(items []*VirtualMedia, startIndex, limit int) []*VirtualMedia {
	if startIndex < 0 {
		startIndex = 0
	}
	if startIndex >= len(items) {
		return []*VirtualMedia{}
	}
	end := len(items)
	if limit > 0 && startIndex+limit < end {
		end = startIndex + limit
	}
	return items[startIndex:end]
}

func targetKey(t Target) string {
	return t.Upstream.ID + ":" + t.UpstreamLibraryID
}

type errSkippedCooldown string

func (e errSkippedCooldown) Error() string { return string(e) }
