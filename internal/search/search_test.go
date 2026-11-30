package search

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"relay/internal/cache"
	"relay/internal/metadata"
	"relay/internal/storage"
	"relay/internal/upstream"
	"relay/migrations"
)

func newTestStore(t *testing.T) (*storage.Store, *metadata.Mapper) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "search_test.db")
	st, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	if err := st.Migrate(context.Background(), migrations.FS); err != nil {
		_ = st.Close()
		t.Fatalf("storage.Migrate: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, metadata.NewMapper(st)
}

func createTestUpstream(t *testing.T, st *storage.Store, name string, prio int) storage.Upstream {
	t.Helper()
	up := &storage.Upstream{
		Name:             name,
		BaseURL:          "https://" + name + ".example.com",
		Enabled:          true,
		Priority:         prio,
		RequestTimeoutMS: 10000,
	}
	if err := st.CreateUpstream(context.Background(), up); err != nil {
		t.Fatalf("CreateUpstream(%s): %v", name, err)
	}
	return *up
}

func makeMovieDTO(id, name, orig string, year int, tmdb, imdb string) map[string]any {
	pids := map[string]any{}
	if tmdb != "" {
		pids["Tmdb"] = tmdb
	}
	if imdb != "" {
		pids["Imdb"] = imdb
	}
	m := map[string]any{
		"Id":             id,
		"Name":           name,
		"OriginalTitle":  orig,
		"Type":           "Movie",
		"MediaType":      "Video",
		"ProductionYear": year,
		"ImageTags":      map[string]any{"Primary": "tag-" + id},
	}
	if len(pids) > 0 {
		m["ProviderIds"] = pids
	}
	return m
}

func TestConcurrentSearchAndBoundedConcurrency(t *testing.T) {
	st, mapper := newTestStore(t)
	c := cache.New(60*time.Second, 256)
	pol := DefaultPolicy()
	pol.MaxConcurrency = 2
	pol.GracePeriodMS = 2000
	coord := NewCoordinator(st, mapper, c, func() Policy { return pol }, slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer coord.Close()

	var current, peak atomic.Int32
	targets := make([]Target, 0, 5)
	for i := 0; i < 5; i++ {
		up := createTestUpstream(t, st, fmt.Sprintf("up-%d", i), i+1)
		idx := i
		targets = append(targets, Target{
			Index:    idx,
			Upstream: up,
			Execute: func(ctx context.Context, fetchLimit int) (TargetResponse, error) {
				cur := current.Add(1)
				for {
					p := peak.Load()
					if cur <= p || peak.CompareAndSwap(p, cur) {
						break
					}
				}
				time.Sleep(40 * time.Millisecond)
				current.Add(-1)
				return TargetResponse{
					RawItems: []map[string]any{
						makeMovieDTO(fmt.Sprintf("item-%d", idx), fmt.Sprintf("Movie %d", idx), "", 2020+idx, fmt.Sprintf("900%d", idx), ""),
					},
					ReportedTotal: 1,
				}, nil
			},
		})
	}

	res, err := coord.Search(context.Background(), Request{
		UserID:             "u1",
		ScopeFingerprint:   "s1",
		Query:              "Movie",
		Mode:               "items",
		IncludeDiagnostics: true,
	}, targets)
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}
	if len(res.Items) != 5 || res.TotalRecordCount != 5 {
		t.Fatalf("expected 5 items, got len=%d total=%d", len(res.Items), res.TotalRecordCount)
	}
	if peak.Load() > 2 {
		t.Fatalf("expected peak concurrency <= 2, got %d", peak.Load())
	}
}

func TestGracePeriodFirstEmptyDoesNotArmEarlyAndBackgroundCompletes(t *testing.T) {
	st, mapper := newTestStore(t)
	c := cache.New(60*time.Second, 256)
	pol := DefaultPolicy()
	pol.GracePeriodMS = 120
	pol.UpstreamTimeoutMS = 3000
	pol.TotalTimeoutMS = 4000
	pol.BackgroundCompletion = true
	coord := NewCoordinator(st, mapper, c, func() Policy { return pol }, slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer coord.Close()

	upEmpty := createTestUpstream(t, st, "up-empty", 1)
	upFast := createTestUpstream(t, st, "up-fast", 2)
	upSlow := createTestUpstream(t, st, "up-slow", 3)

	targets := []Target{
		{
			Index:    0,
			Upstream: upEmpty,
			Execute: func(ctx context.Context, fetchLimit int) (TargetResponse, error) {
				// Fast empty upstream returns in 10ms: MUST NOT arm Grace Period!
				time.Sleep(10 * time.Millisecond)
				return TargetResponse{RawItems: nil, ReportedTotal: 0}, nil
			},
		},
		{
			Index:    1,
			Upstream: upFast,
			Execute: func(ctx context.Context, fetchLimit int) (TargetResponse, error) {
				// First non-empty result arrives at 180ms (> GracePeriodMS 120ms after upEmpty!).
				// If upEmpty had wrongly armed Grace Period at 10ms, this would have been missed!
				time.Sleep(180 * time.Millisecond)
				return TargetResponse{
					RawItems: []map[string]any{
						makeMovieDTO("m-fast", "星际穿越", "Interstellar", 2014, "157336", ""),
					},
					ReportedTotal: 1,
				}, nil
			},
		},
		{
			Index:    2,
			Upstream: upSlow,
			Execute: func(ctx context.Context, fetchLimit int) (TargetResponse, error) {
				// Slow upstream returns at 500ms (after Grace Period 180+120=300ms) -> background completion!
				time.Sleep(500 * time.Millisecond)
				return TargetResponse{
					RawItems: []map[string]any{
						makeMovieDTO("m-slow-same", "星際穿越", "Interstellar", 2014, "157336", ""),
						makeMovieDTO("m-slow-only", "星际探索", "Ad Astra", 2019, "419704", ""),
					},
					ReportedTotal: 2,
				}, nil
			},
		},
	}

	req := Request{
		UserID:             "u1",
		ScopeFingerprint:   "scope-1",
		Query:              "星际穿越",
		Mode:               "items",
		IncludeDiagnostics: true,
	}

	t0 := time.Now()
	res1, err := coord.Search(context.Background(), req, targets)
	elapsed := time.Since(t0)
	if err != nil {
		t.Fatalf("first Search failed: %v", err)
	}
	if len(res1.Items) != 1 {
		t.Fatalf("expected 1 fast item (not 0 from early empty grace!), got %d", len(res1.Items))
	}
	if elapsed >= 480*time.Millisecond {
		t.Fatalf("expected Grace Period fast return before 500ms slow upstream, took %v", elapsed)
	}
	if !res1.BackgroundPending {
		t.Fatalf("expected BackgroundPending=true on initial grace return")
	}
	initialVID := res1.Items[0].(map[string]any)["Id"].(string)

	// Wait for background completion to finish and upgrade cache + SQLite mappings.
	deadline := time.Now().Add(2 * time.Second)
	var res2 *Result
	for time.Now().Before(deadline) {
		r, err := coord.Search(context.Background(), req, targets)
		if err != nil {
			t.Fatalf("cached Search failed: %v", err)
		}
		if r.CacheHit && r.Diagnostics != nil && r.Diagnostics.BackgroundCompleted {
			res2 = r
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if res2 == nil {
		t.Fatalf("background completion did not upgrade cached search snapshot in time")
	}
	if len(res2.Items) != 2 {
		t.Fatalf("expected 2 deduplicated items after background completion, got %d", len(res2.Items))
	}
	afterVID := res2.Items[0].(map[string]any)["Id"].(string)
	if afterVID != initialVID {
		t.Fatalf("VirtualItemID changed after background completion: before=%s after=%s", initialVID, afterVID)
	}
	// Verify SQLite now has BOTH upFast and upSlow attached to the exact same stable VirtualItemID!
	mappings, err := st.GetItemMappingsByVirtualID(context.Background(), initialVID)
	if err != nil {
		t.Fatalf("GetItemMappingsByVirtualID: %v", err)
	}
	if len(mappings) != 2 {
		t.Fatalf("expected 2 upstream mappings attached to %s after background completion, got %d", initialVID, len(mappings))
	}
}

func TestUpstreamTimeoutOfflineAndRateLimitCooldown(t *testing.T) {
	st, mapper := newTestStore(t)
	c := cache.New(60*time.Second, 256)
	pol := DefaultPolicy()
	pol.UpstreamTimeoutMS = 500
	pol.TotalTimeoutMS = 1000
	pol.GracePeriodMS = 400
	pol.BackgroundCompletion = false
	coord := NewCoordinator(st, mapper, c, func() Policy { return pol }, slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer coord.Close()

	upOK := createTestUpstream(t, st, "up-ok", 1)
	upTimeout := createTestUpstream(t, st, "up-timeout", 2)
	upRateLimited := createTestUpstream(t, st, "up-429", 3)

	var rlCalls atomic.Int32
	targets := []Target{
		{
			Index:    0,
			Upstream: upOK,
			Execute: func(ctx context.Context, fetchLimit int) (TargetResponse, error) {
				return TargetResponse{
					RawItems: []map[string]any{makeMovieDTO("ok-1", "Dune", "Dune", 2021, "438631", "")},
				}, nil
			},
		},
		{
			Index:    1,
			Upstream: upTimeout,
			Execute: func(ctx context.Context, fetchLimit int) (TargetResponse, error) {
				select {
				case <-ctx.Done():
					return TargetResponse{}, ctx.Err()
				case <-time.After(3 * time.Second):
					return TargetResponse{}, nil
				}
			},
		},
		{
			Index:    2,
			Upstream: upRateLimited,
			Execute: func(ctx context.Context, fetchLimit int) (TargetResponse, error) {
				rlCalls.Add(1)
				return TargetResponse{}, &upstream.UpstreamError{
					Category:   upstream.CategoryRateLimited,
					StatusCode: 429,
					Message:    "Too Many Requests",
					RetryAfter: 10 * time.Second,
				}
			},
		},
	}

	res1, err := coord.Search(context.Background(), Request{
		UserID:             "u1",
		ScopeFingerprint:   "s1",
		Query:              "Dune",
		BypassCache:        true,
		IncludeDiagnostics: true,
	}, targets)
	if err != nil {
		t.Fatalf("expected partial success despite timeout & 429, got err: %v", err)
	}
	if len(res1.Items) != 1 {
		t.Fatalf("expected 1 item from healthy upstream, got %d", len(res1.Items))
	}
	if rlCalls.Load() != 1 {
		t.Fatalf("expected 1 call to 429 upstream, got %d", rlCalls.Load())
	}

	// Second search immediately after: 429 upstream MUST be skipped via Retry-After cooldown (0 calls!).
	res2, err := coord.Search(context.Background(), Request{
		UserID:             "u1",
		ScopeFingerprint:   "s1",
		Query:              "Dune 2",
		BypassCache:        true,
		IncludeDiagnostics: true,
	}, targets)
	if err != nil {
		t.Fatalf("second search failed: %v", err)
	}
	if rlCalls.Load() != 1 {
		t.Fatalf("expected 429 upstream to be skipped during Retry-After cooldown, got %d calls", rlCalls.Load())
	}
	foundSkipped := false
	for _, ud := range res2.Diagnostics.Upstreams {
		if ud.UpstreamID == upRateLimited.ID && ud.Status == "skipped_cooldown" {
			foundSkipped = true
		}
	}
	if !foundSkipped {
		t.Fatalf("expected skipped_cooldown diagnostic for 429 upstream, got %+v", res2.Diagnostics.Upstreams)
	}
}

func TestSingleflightRequestCoalescingAndCancellation(t *testing.T) {
	st, mapper := newTestStore(t)
	c := cache.New(60*time.Second, 256)
	coord := NewCoordinator(st, mapper, c, DefaultPolicy, slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer coord.Close()

	up := createTestUpstream(t, st, "up-sf", 1)
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})

	targets := []Target{{
		Index:    0,
		Upstream: up,
		Execute: func(ctx context.Context, fetchLimit int) (TargetResponse, error) {
			if calls.Add(1) == 1 {
				close(started)
			}
			select {
			case <-release:
				return TargetResponse{
					RawItems: []map[string]any{makeMovieDTO("sf-1", "Inception", "Inception", 2010, "27205", "")},
				}, nil
			case <-ctx.Done():
				return TargetResponse{}, ctx.Err()
			}
		},
	}}

	req := Request{UserID: "u1", ScopeFingerprint: "sf-scope", Query: "Inception"}

	// Launch 2 concurrent identical searches: cancel #1 while #2 stays alive.
	ctx1, cancel1 := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	var err1, err2 error
	var res2 *Result

	wg.Add(2)
	go func() {
		defer wg.Done()
		_, err1 = coord.Search(ctx1, req, targets)
	}()
	<-started
	go func() {
		defer wg.Done()
		res2, err2 = coord.Search(context.Background(), req, targets)
	}()

	time.Sleep(30 * time.Millisecond)
	cancel1()
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()

	if !errors.Is(err1, context.Canceled) {
		t.Fatalf("expected canceled caller #1 to receive context.Canceled, got %v", err1)
	}
	if err2 != nil || res2 == nil || len(res2.Items) != 1 {
		t.Fatalf("expected caller #2 to succeed via shared flight, got res=%+v err=%v", res2, err2)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected singleflight to coalesce into 1 upstream call, got %d", calls.Load())
	}
}

func TestCacheUserIsolationAndGenerationInvalidation(t *testing.T) {
	st, mapper := newTestStore(t)
	c := cache.New(60*time.Second, 256)
	coord := NewCoordinator(st, mapper, c, DefaultPolicy, slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer coord.Close()

	upAdmin := createTestUpstream(t, st, "up-admin-only", 1)
	upUser := createTestUpstream(t, st, "up-regular", 2)

	adminTargets := []Target{{
		Index:    0,
		Upstream: upAdmin,
		Execute: func(ctx context.Context, fetchLimit int) (TargetResponse, error) {
			return TargetResponse{RawItems: []map[string]any{makeMovieDTO("adm-1", "Secret Admin Film", "", 2024, "77701", "")}}, nil
		},
	}}
	userTargets := []Target{{
		Index:    0,
		Upstream: upUser,
		Execute: func(ctx context.Context, fetchLimit int) (TargetResponse, error) {
			return TargetResponse{RawItems: []map[string]any{makeMovieDTO("usr-1", "Public Film", "", 2024, "77702", "")}}, nil
		},
	}}

	resAdmin, err := coord.Search(context.Background(), Request{UserID: "admin", ScopeFingerprint: "admin-scope", Query: "Film"}, adminTargets)
	if err != nil || len(resAdmin.Items) != 1 {
		t.Fatalf("admin search failed: %+v %v", resAdmin, err)
	}
	resUser, err := coord.Search(context.Background(), Request{UserID: "alice", ScopeFingerprint: "alice-scope", Query: "Film"}, userTargets)
	if err != nil || len(resUser.Items) != 1 {
		t.Fatalf("alice search failed: %+v %v", resUser, err)
	}
	if resUser.CacheHit {
		t.Fatalf("alice MUST NOT hit admin's cached search results")
	}
	if resUser.Items[0].(map[string]any)["Name"] != "Public Film" {
		t.Fatalf("cross-user cache leak detected: got %v", resUser.Items[0])
	}

	// Verify Cache invalidation forces fresh search.
	var userCalls atomic.Int32
	userTargets[0].Execute = func(ctx context.Context, fetchLimit int) (TargetResponse, error) {
		userCalls.Add(1)
		return TargetResponse{RawItems: []map[string]any{makeMovieDTO("usr-1", "Public Film", "", 2024, "77702", "")}}, nil
	}
	c.InvalidateUser("alice")
	resUser2, err := coord.Search(context.Background(), Request{UserID: "alice", ScopeFingerprint: "alice-scope", Query: "Film"}, userTargets)
	if err != nil || resUser2.CacheHit || userCalls.Load() != 1 {
		t.Fatalf("expected cache miss after InvalidateUser: hit=%v calls=%d err=%v", resUser2.CacheHit, userCalls.Load(), err)
	}
}

func TestArrivalOrderIndependenceStableIDDedupRankingAndPagination(t *testing.T) {
	st, mapper := newTestStore(t)
	c := cache.New(60*time.Second, 256)
	coord := NewCoordinator(st, mapper, c, DefaultPolicy, slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer coord.Close()

	upA := createTestUpstream(t, st, "up-a", 1)
	upB := createTestUpstream(t, st, "up-b", 2)
	upC := createTestUpstream(t, st, "up-c", 3)

	// Notice: "沙丘：预言" has 3 sources (all 3 upstreams), whereas exact match "沙丘" (2021) has 2 sources
	// and "沙丘" (1984) has 1 source. Exact matches MUST rank above multi-source partial matches,
	// and Dune 1984 (TMDB 841) MUST stay distinct from Dune 2021 (TMDB 438631)!
	makeTargets := func(delayA, delayB, delayC time.Duration) []Target {
		return []Target{
			{
				Index: 0, Upstream: upA,
				Execute: func(ctx context.Context, fetchLimit int) (TargetResponse, error) {
					time.Sleep(delayA)
					return TargetResponse{RawItems: []map[string]any{
						makeMovieDTO("a-prophecy", "沙丘：预言", "Dune: Prophecy", 2024, "90228", ""),
						makeMovieDTO("a-dune2021", "沙丘", "Dune", 2021, "438631", "tt1160419"),
					}}, nil
				},
			},
			{
				Index: 1, Upstream: upB,
				Execute: func(ctx context.Context, fetchLimit int) (TargetResponse, error) {
					time.Sleep(delayB)
					return TargetResponse{RawItems: []map[string]any{
						makeMovieDTO("b-prophecy", "沙丘：预言", "Dune: Prophecy", 2024, "90228", ""),
						makeMovieDTO("b-dune2021", "沙丘 (2021) 4K HDR", "Dune", 2021, "438631", ""),
						makeMovieDTO("b-dune1984", "沙丘", "Dune", 1984, "841", "tt0087182"),
					}}, nil
				},
			},
			{
				Index: 2, Upstream: upC,
				Execute: func(ctx context.Context, fetchLimit int) (TargetResponse, error) {
					time.Sleep(delayC)
					return TargetResponse{RawItems: []map[string]any{
						makeMovieDTO("c-prophecy", "沙丘：预言", "Dune: Prophecy", 2024, "90228", ""),
						makeMovieDTO("c-jodo", "佐杜洛夫斯基的沙丘", "Jodorowsky's Dune", 2013, "191720", ""),
					}}, nil
				},
			},
		}
	}

	// Pass 1: A fastest, C slowest
	res1, err := coord.Search(context.Background(), Request{
		UserID:             "u1",
		ScopeFingerprint:   "order-1",
		Query:              "沙丘",
		BypassCache:        true,
		IncludeDiagnostics: true,
	}, makeTargets(5*time.Millisecond, 20*time.Millisecond, 40*time.Millisecond))
	if err != nil {
		t.Fatalf("pass 1 failed: %v", err)
	}
	if res1.TotalRecordCount != 4 || len(res1.Items) != 4 {
		t.Fatalf("expected 4 deduplicated works (Dune 2021, Dune 1984, Prophecy, Jodo), got total=%d len=%d", res1.TotalRecordCount, len(res1.Items))
	}

	// Top 2 MUST be exact "沙丘" matches (2021 then 1984), NOT 3-source "沙丘：预言"!
	top0 := res1.Items[0].(map[string]any)
	top1 := res1.Items[1].(map[string]any)
	top2 := res1.Items[2].(map[string]any)
	if top0["Name"] != "沙丘" || top1["Name"] != "沙丘" {
		t.Fatalf("expected exact matches '沙丘' in top 2, got #1=%v #2=%v #3=%v", top0["Name"], top1["Name"], top2["Name"])
	}
	if top0["Id"] == top1["Id"] {
		t.Fatalf("Dune 2021 and Dune 1984 were wrongly merged into the same ID %v", top0["Id"])
	}
	if top2["Name"] != "沙丘：预言" {
		t.Fatalf("expected prefix match '沙丘：预言' at #3, got %v", top2["Name"])
	}

	// Pass 2: Reversed arrival order (C fastest, A slowest) -> MUST yield IDENTICAL VirtualItemIDs & order!
	res2, err := coord.Search(context.Background(), Request{
		UserID:           "u1",
		ScopeFingerprint: "order-1",
		Query:            "沙丘",
		BypassCache:      true,
	}, makeTargets(40*time.Millisecond, 20*time.Millisecond, 5*time.Millisecond))
	if err != nil {
		t.Fatalf("pass 2 failed: %v", err)
	}
	for i := range res1.Items {
		id1 := res1.Items[i].(map[string]any)["Id"]
		id2 := res2.Items[i].(map[string]any)["Id"]
		if id1 != id2 {
			t.Fatalf("arrival order changed VirtualItemID at index %d: %v != %v", i, id1, id2)
		}
	}

	// Verify pagination slicing (Page 1 Limit=2, Page 2 StartIndex=2 Limit=2) on cached snapshot
	p1, err := coord.Search(context.Background(), Request{
		UserID: "u1", ScopeFingerprint: "order-1", Query: "沙丘", StartIndex: 0, Limit: 2,
	}, makeTargets(0, 0, 0))
	if err != nil || len(p1.Items) != 2 || p1.TotalRecordCount != 4 {
		t.Fatalf("page 1 invalid: len=%d total=%d err=%v", len(p1.Items), p1.TotalRecordCount, err)
	}
	p2, err := coord.Search(context.Background(), Request{
		UserID: "u1", ScopeFingerprint: "order-1", Query: "沙丘", StartIndex: 2, Limit: 2,
	}, makeTargets(0, 0, 0))
	if err != nil || !p2.CacheHit || len(p2.Items) != 2 || p2.TotalRecordCount != 4 {
		t.Fatalf("page 2 should hit cached snapshot cleanly: hit=%v len=%d total=%d err=%v", p2.CacheHit, len(p2.Items), p2.TotalRecordCount, err)
	}
	if p1.Items[0].(map[string]any)["Id"] == p2.Items[0].(map[string]any)["Id"] {
		t.Fatalf("page 2 overlapped page 1")
	}

	// Verify explicit SortBy=ProductionYear ascending overrides relevance cleanly
	sortedAsc, err := coord.Search(context.Background(), Request{
		UserID: "u1", ScopeFingerprint: "order-1", Query: "沙丘", SortBy: "ProductionYear", SortDescending: false,
	}, makeTargets(0, 0, 0))
	if err != nil || len(sortedAsc.Items) != 4 {
		t.Fatalf("explicit sort failed: %v", err)
	}
	if sortedAsc.Items[0].(map[string]any)["ProductionYear"] != 1984 {
		t.Fatalf("expected 1984 first when SortBy=ProductionYear ASC, got %v", sortedAsc.Items[0].(map[string]any)["ProductionYear"])
	}
}

func TestNoGoroutineLeakOnCancelAndClose(t *testing.T) {
	st, mapper := newTestStore(t)
	c := cache.New(60*time.Second, 256)
	pol := DefaultPolicy()
	pol.GracePeriodMS = 30
	pol.UpstreamTimeoutMS = 500
	pol.TotalTimeoutMS = 800
	pol.BackgroundCompletion = true
	coord := NewCoordinator(st, mapper, c, func() Policy { return pol }, slog.New(slog.NewTextHandler(io.Discard, nil)))

	upFast := createTestUpstream(t, st, "up-leak-fast", 1)
	upSlow := createTestUpstream(t, st, "up-leak-slow", 2)
	targets := []Target{
		{
			Index: 0, Upstream: upFast,
			Execute: func(ctx context.Context, fetchLimit int) (TargetResponse, error) {
				return TargetResponse{RawItems: []map[string]any{makeMovieDTO("lf-1", "Matrix", "The Matrix", 1999, "603", "")}}, nil
			},
		},
		{
			Index: 1, Upstream: upSlow,
			Execute: func(ctx context.Context, fetchLimit int) (TargetResponse, error) {
				select {
				case <-ctx.Done():
					return TargetResponse{}, ctx.Err()
				case <-time.After(400 * time.Millisecond):
					return TargetResponse{RawItems: []map[string]any{makeMovieDTO("ls-1", "Matrix Reloaded", "", 2003, "604", "")}}, nil
				}
			},
		},
	}

	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	beforeG := runtime.NumGoroutine()

	// Trigger multiple grace-period background searches + canceled searches concurrently
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			_, _ = coord.Search(ctx, Request{
				UserID:           fmt.Sprintf("u-%d", idx),
				ScopeFingerprint: fmt.Sprintf("s-%d", idx),
				Query:            fmt.Sprintf("Matrix %d", idx),
			}, targets)
		}(i)
	}
	wg.Wait()

	// Close MUST cancel & wait for every background worker cleanly.
	coord.Close()
	runtime.GC()
	time.Sleep(40 * time.Millisecond)
	afterG := runtime.NumGoroutine()

	if afterG > beforeG+4 {
		t.Fatalf("possible goroutine leak after Close(): before=%d after=%d", beforeG, afterG)
	}
}

func TestTypeaheadSupersedeCancelsPriorBackgroundCompletion(t *testing.T) {
	st, mapper := newTestStore(t)
	c := cache.New(60*time.Second, 256)
	pol := DefaultPolicy()
	pol.GracePeriodMS = 50
	pol.UpstreamTimeoutMS = 3000
	pol.TotalTimeoutMS = 4000
	pol.BackgroundCompletion = true
	coord := NewCoordinator(st, mapper, c, func() Policy { return pol }, slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer coord.Close()

	upFast := createTestUpstream(t, st, "up-ta-fast", 1)
	upSlow := createTestUpstream(t, st, "up-ta-slow", 2)

	firstSlowCanceled := make(chan struct{}, 1)
	targets1 := []Target{
		{
			Index: 0, Upstream: upFast,
			Execute: func(ctx context.Context, fetchLimit int) (TargetResponse, error) {
				return TargetResponse{RawItems: []map[string]any{makeMovieDTO("ta1-f", "Star", "", 2020, "81001", "")}}, nil
			},
		},
		{
			Index: 1, Upstream: upSlow,
			Execute: func(ctx context.Context, fetchLimit int) (TargetResponse, error) {
				select {
				case <-ctx.Done():
					select {
					case firstSlowCanceled <- struct{}{}:
					default:
					}
					return TargetResponse{}, ctx.Err()
				case <-time.After(2 * time.Second):
					return TargetResponse{RawItems: []map[string]any{makeMovieDTO("ta1-s", "Star Slow", "", 2020, "81002", "")}}, nil
				}
			},
		},
	}

	res1, err := coord.Search(context.Background(), Request{
		UserID:           "typeahead-user",
		ScopeFingerprint: "ta-scope",
		Query:            "St",
	}, targets1)
	if err != nil || !res1.BackgroundPending {
		t.Fatalf("expected initial search with background pending, got res=%+v err=%v", res1, err)
	}

	// Same user types next character -> must cancel the superseded "St" background search.
	targets2 := []Target{
		{
			Index: 0, Upstream: upFast,
			Execute: func(ctx context.Context, fetchLimit int) (TargetResponse, error) {
				return TargetResponse{RawItems: []map[string]any{makeMovieDTO("ta2-f", "Star Wars", "", 1977, "11", "")}}, nil
			},
		},
	}
	res2, err := coord.Search(context.Background(), Request{
		UserID:           "typeahead-user",
		ScopeFingerprint: "ta-scope",
		Query:            "Star Wars",
	}, targets2)
	if err != nil || len(res2.Items) != 1 {
		t.Fatalf("second search failed: res=%+v err=%v", res2, err)
	}

	select {
	case <-firstSlowCanceled:
		// Success: prior typeahead background request was canceled.
	case <-time.After(1 * time.Second):
		t.Fatalf("expected prior typeahead background completion to be canceled on supersede")
	}
}

func TestDeduplicationDisabledStillConsolidatesExistingVirtualID(t *testing.T) {
	st, mapper := newTestStore(t)
	c := cache.New(60*time.Second, 256)

	var dedupOn atomic.Bool
	dedupOn.Store(true)
	coord := NewCoordinator(st, mapper, c, func() Policy {
		p := DefaultPolicy()
		p.Deduplication = dedupOn.Load()
		return p
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer coord.Close()

	upA := createTestUpstream(t, st, "up-dd-a", 1)
	upB := createTestUpstream(t, st, "up-dd-b", 2)

	// First search with deduplication ON attaches both upstreams to one shared VirtualItemID.
	sharedTargets := []Target{
		{
			Index: 0, Upstream: upA,
			Execute: func(ctx context.Context, fetchLimit int) (TargetResponse, error) {
				return TargetResponse{RawItems: []map[string]any{
					makeMovieDTO("dd-a-1", "Arrival", "Arrival", 2016, "329865", ""),
				}}, nil
			},
		},
		{
			Index: 1, Upstream: upB,
			Execute: func(ctx context.Context, fetchLimit int) (TargetResponse, error) {
				return TargetResponse{RawItems: []map[string]any{
					makeMovieDTO("dd-b-1", "Arrival 4K", "Arrival", 2016, "329865", ""),
				}}, nil
			},
		},
	}
	resOn, err := coord.Search(context.Background(), Request{
		UserID: "u1", ScopeFingerprint: "dd-scope", Query: "Arrival", BypassCache: true,
	}, sharedTargets)
	if err != nil || len(resOn.Items) != 1 {
		t.Fatalf("expected 1 merged item with dedup ON, got len=%d err=%v", len(resOn.Items), err)
	}
	sharedVID := resOn.Items[0].(map[string]any)["Id"].(string)

	// Now turn deduplication OFF and search both the already-shared work AND a brand-new unmapped pair.
	dedupOn.Store(false)
	mixedTargets := []Target{
		{
			Index: 0, Upstream: upA,
			Execute: func(ctx context.Context, fetchLimit int) (TargetResponse, error) {
				return TargetResponse{RawItems: []map[string]any{
					makeMovieDTO("dd-a-1", "Arrival", "Arrival", 2016, "329865", ""),
					makeMovieDTO("dd-a-2", "Arrival Unmapped", "Arrival Unmapped", 2022, "", ""),
				}}, nil
			},
		},
		{
			Index: 1, Upstream: upB,
			Execute: func(ctx context.Context, fetchLimit int) (TargetResponse, error) {
				return TargetResponse{RawItems: []map[string]any{
					makeMovieDTO("dd-b-1", "Arrival 4K", "Arrival", 2016, "329865", ""),
					makeMovieDTO("dd-b-2", "Arrival Unmapped", "Arrival Unmapped", 2022, "", ""),
				}}, nil
			},
		},
	}
	resOff, err := coord.Search(context.Background(), Request{
		UserID: "u1", ScopeFingerprint: "dd-scope", Query: "Arrival", BypassCache: true,
	}, mixedTargets)
	if err != nil {
		t.Fatalf("search with dedup OFF failed: %v", err)
	}
	// Expect 3 items total: 1 consolidated existing VirtualItemID (no duplicate Id!) + 2 distinct unmapped items.
	if len(resOff.Items) != 3 {
		t.Fatalf("expected 3 items (1 consolidated shared VID + 2 unmapped), got %d", len(resOff.Items))
	}
	seenIDs := map[string]int{}
	for _, it := range resOff.Items {
		id := it.(map[string]any)["Id"].(string)
		seenIDs[id]++
		if seenIDs[id] > 1 {
			t.Fatalf("duplicate VirtualItemID %s returned when dedup OFF", id)
		}
	}
	if seenIDs[sharedVID] != 1 {
		t.Fatalf("expected shared VirtualItemID %s to remain stable, got %v", sharedVID, seenIDs)
	}
}

func TestCloseRejectsNewSearches(t *testing.T) {
	st, mapper := newTestStore(t)
	c := cache.New(60*time.Second, 256)
	coord := NewCoordinator(st, mapper, c, DefaultPolicy, slog.New(slog.NewTextHandler(io.Discard, nil)))
	coord.Close()

	var called atomic.Int32
	up := createTestUpstream(t, st, "up-closed", 1)
	_, err := coord.Search(context.Background(), Request{
		UserID: "u1", ScopeFingerprint: "closed-scope", Query: "Test",
	}, []Target{{
		Index: 0, Upstream: up,
		Execute: func(ctx context.Context, fetchLimit int) (TargetResponse, error) {
			called.Add(1)
			return TargetResponse{}, nil
		},
	}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled after Close(), got %v", err)
	}
	if called.Load() != 0 {
		t.Fatalf("expected 0 target calls after Close(), got %d", called.Load())
	}
}
