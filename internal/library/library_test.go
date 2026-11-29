package library

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"relay/internal/account"
	"relay/internal/cache"
	"relay/internal/metadata"
	"relay/internal/storage"
	"relay/internal/upstream"
	"relay/migrations"
)

func openTestLibraryEnv(t *testing.T) (*storage.Store, *account.Service, *Service) {
	t.Helper()
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "relay.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Migrate(ctx, migrations.FS); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	cipher, err := account.NewCipher([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	accSvc := account.NewService(store, cipher)
	upClient := upstream.NewClient(nil)
	mapper := metadata.NewMapper(store)
	c := cache.New(30*time.Second, 256)
	svc := NewService(store, accSvc, upClient, mapper, c, "relay-srv-test", nil)
	t.Cleanup(svc.Close)
	return store, accSvc, svc
}

func TestSuggestMappingConservativeRules(t *testing.T) {
	store, _, _ := openTestLibraryEnv(t)
	vlibs, err := store.ListVirtualLibraries(context.Background())
	if err != nil {
		t.Fatalf("ListVirtualLibraries: %v", err)
	}
	if len(vlibs) != 5 {
		t.Fatalf("expected 5 default seeded virtual libraries, got %d", len(vlibs))
	}

	idBySlug := map[string]string{}
	for _, vl := range vlibs {
		idBySlug[vl.Slug] = vl.ID
	}

	tests := []struct {
		name           string
		collectionType string
		wantSlug       string
		wantAutoMap    bool
	}{
		{"Movies", "movies", "movies", true},
		{"欧美电影", "movies", "movies", true},
		{"4K Movies", "", "movies", true},
		{"TV Shows", "tvshows", "tvshows", true},
		{"日韩剧集", "tvshows", "tvshows", true},
		{"Series", "", "tvshows", true},
		// Special genres MUST beat generic CollectionType ("tvshows" or "movies")
		{"日本动漫", "tvshows", "anime", true},
		{"Anime Movies", "movies", "anime", true},
		{"BBC 纪录片", "movies", "documentary", true},
		{"热门综艺", "tvshows", "variety", true},
		// Ambiguous / non-video libraries must NEVER be forced/auto-mapped
		{"音乐 Music", "music", "", false},
		{"精选合集", "boxsets", "", false},
		{"综合影音", "mixed", "", false},
		{"短剧", "tvshows", "", false},
		{"里番合集", "tvshows", "", false},
		{"Mystery Folder", "", "", false},
	}

	for _, tc := range tests {
		sug := SuggestMapping(tc.name, tc.collectionType, vlibs)
		wantID := ""
		if tc.wantSlug != "" {
			wantID = idBySlug[tc.wantSlug]
		}
		if sug.VirtualLibraryID != wantID || sug.AutoMap != tc.wantAutoMap {
			t.Errorf("SuggestMapping(%q, %q) = (id=%q, auto=%v, reason=%q), want (id=%q, auto=%v)",
				tc.name, tc.collectionType, sug.VirtualLibraryID, sug.AutoMap, sug.Reason, wantID, tc.wantAutoMap)
		}
	}
}

func TestDiscoverProcessViewsPreservesManualOverrideAndSyncsDeduplicatedIndex(t *testing.T) {
	ctx := context.Background()
	store, accSvc, svc := openTestLibraryEnv(t)

	// Mock Upstream 1 & Upstream 2 sharing an identical Movie (TMDB 693134) + unique movies
	makeServer := func(libMoviesID, libMixedID string, movies []map[string]any) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/emby/Users/up-u1/Views":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"TotalRecordCount": 2,
					"Items": []map[string]any{
						{"Id": libMoviesID, "Name": "4K Movies", "CollectionType": "movies", "Type": "CollectionFolder"},
						{"Id": libMixedID, "Name": "精选合集", "CollectionType": "mixed", "Type": "CollectionFolder"},
					},
				})
			case r.URL.Path == "/emby/Users/up-u1/Items":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"TotalRecordCount": len(movies),
					"Items":            movies,
				})
			default:
				http.NotFound(w, r)
			}
		}))
	}

	ts1 := makeServer("up1-movies", "up1-mixed", []map[string]any{
		{
			"Id": "up1-m1", "Name": "Dune: Part Two", "Type": "Movie", "ProductionYear": 2024,
			"ProviderIds": map[string]any{"Tmdb": "693134"}, "DateCreated": "2026-01-10T10:00:00Z",
		},
		{
			"Id": "up1-m2", "Name": "Arrival", "Type": "Movie", "ProductionYear": 2016,
			"ProviderIds": map[string]any{"Tmdb": "329865"}, "DateCreated": "2026-01-05T10:00:00Z",
		},
	})
	defer ts1.Close()

	ts2 := makeServer("up2-movies", "up2-mixed", []map[string]any{
		{
			"Id": "up2-m1", "Name": "沙丘2", "OriginalTitle": "Dune: Part Two", "Type": "Movie", "ProductionYear": 2024,
			"ProviderIds": map[string]any{"Tmdb": "693134"}, "DateCreated": "2026-01-11T10:00:00Z",
		},
		{
			"Id": "up2-m3", "Name": "Blade Runner 2049", "Type": "Movie", "ProductionYear": 2017,
			"ProviderIds": map[string]any{"Tmdb": "335984"}, "DateCreated": "2026-01-08T10:00:00Z",
		},
	})
	defer ts2.Close()

	addUpstream := func(name, url string) *storage.Upstream {
		up := &storage.Upstream{
			Name: name, BaseURL: url, Enabled: true, Priority: 10,
			AllowPrivateCIDRsJSON: `["127.0.0.1/32"]`, RateLimitRPS: 100,
			ConnectTimeoutMS: 5000, RequestTimeoutMS: 5000,
		}
		if err := store.CreateUpstream(ctx, up); err != nil {
			t.Fatalf("create upstream %s: %v", name, err)
		}
		if err := accSvc.CreateAccount(ctx, &storage.UpstreamAccount{
			UpstreamID: up.ID, Label: "default", AuthMode: "user_binding",
			UpstreamUsername: "u", UpstreamUserID: "up-u1", Enabled: true, Status: "active",
		}, "", "tok"); err != nil {
			t.Fatalf("save account %s: %v", name, err)
		}
		return up
	}

	up1 := addUpstream("Up1", ts1.URL)
	up2 := addUpstream("Up2", ts2.URL)

	// 1. Discover all upstreams
	results, err := svc.DiscoverAllUpstreams(ctx)
	if err != nil || len(results) != 2 {
		t.Fatalf("DiscoverAllUpstreams: len=%d err=%v", len(results), err)
	}
	for _, r := range results {
		if r.Error != "" || r.Discovered != 2 || r.AutoMapped != 1 {
			t.Fatalf("unexpected discover result: %+v", r)
		}
	}

	// Verify 2 ambiguous libraries landed in Unmapped (never forced!)
	overview, err := svc.BuildAdminOverview(ctx)
	if err != nil {
		t.Fatalf("BuildAdminOverview: %v", err)
	}
	if len(overview.UnmappedLibraries) != 2 {
		t.Fatalf("expected 2 unmapped ambiguous libraries, got %d", len(overview.UnmappedLibraries))
	}

	// 2. Manually unmap & ignore libraries and re-run discovery: manual decisions MUST NOT be overwritten!
	if err := store.BatchSetLibraryMappings(ctx, []storage.LibraryMappingUpdate{
		{UpstreamID: up1.ID, UpstreamLibraryID: "up1-movies", Status: "unmapped", MappingSource: "manual"},
	}); err != nil {
		t.Fatalf("manual unmap: %v", err)
	}
	resUnmapAgain, err := svc.DiscoverUpstreamLibraries(ctx, up1.ID)
	if err != nil || resUnmapAgain.AutoMapped != 0 {
		t.Fatalf("re-discovery should not overwrite manual unmap: %+v err=%v", resUnmapAgain, err)
	}
	if err := store.BatchSetLibraryMappings(ctx, []storage.LibraryMappingUpdate{
		{UpstreamID: up1.ID, UpstreamLibraryID: "up1-movies", Status: "ignored", MappingSource: "manual"},
	}); err != nil {
		t.Fatalf("ignore mapping: %v", err)
	}
	resAgain, err := svc.DiscoverUpstreamLibraries(ctx, up1.ID)
	if err != nil || resAgain.AutoMapped != 0 {
		t.Fatalf("re-discovery should not overwrite manual ignore: %+v err=%v", resAgain, err)
	}

	// Restore up1-movies back to Movies virtual library
	moviesVLibID := "f1000000000000000000000000000001"
	if err := store.BatchSetLibraryMappings(ctx, []storage.LibraryMappingUpdate{
		{UpstreamID: up1.ID, UpstreamLibraryID: "up1-movies", VirtualLibraryID: moviesVLibID, Status: "mapped", MappingSource: "manual"},
	}); err != nil {
		t.Fatalf("remap up1-movies: %v", err)
	}

	// 3. Sync both mapped movie libraries synchronously and verify deduplicated index counts
	if err := svc.SyncUpstreamLibrary(ctx, up1.ID, "up1-movies", "full"); err != nil {
		t.Fatalf("sync up1: %v", err)
	}
	if err := svc.SyncUpstreamLibrary(ctx, up2.ID, "up2-movies", "full"); err != nil {
		t.Fatalf("sync up2: %v", err)
	}

	overview2, err := svc.BuildAdminOverview(ctx)
	if err != nil {
		t.Fatalf("BuildAdminOverview after sync: %v", err)
	}
	var moviesOverview *VirtualLibraryOverview
	for i := range overview2.VirtualLibraries {
		if overview2.VirtualLibraries[i].ID == moviesVLibID {
			moviesOverview = &overview2.VirtualLibraries[i]
			break
		}
	}
	if moviesOverview == nil {
		t.Fatalf("movies virtual library missing")
	}
	if moviesOverview.IndexStatus != "indexed" {
		t.Fatalf("expected movies index_status=indexed, got %q", moviesOverview.IndexStatus)
	}
	// 2 movies from up1 + 2 movies from up2 = 4 aggregated mappings, 3 unique deduplicated movies!
	if moviesOverview.TotalMappedItems != 4 || moviesOverview.DedupedItems != 3 {
		t.Fatalf("expected total=4 deduped=3, got total=%d deduped=%d", moviesOverview.TotalMappedItems, moviesOverview.DedupedItems)
	}
}
