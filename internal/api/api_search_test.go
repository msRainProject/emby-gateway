package api_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"relay/internal/cache"
	"relay/internal/federation"
	"relay/internal/metadata"
	"relay/internal/search"
	"relay/internal/storage"
)

func TestSearchSettingsAndDiagnoseAPI(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// Seed admin user & issue web token
	adminUser := &storage.User{
		Username:              "admin",
		DisplayName:           "Admin",
		PasswordHash:          "hash",
		Role:                  "admin",
		Enabled:               true,
		MaxConcurrentSessions: 5,
		MaxDevices:            5,
	}
	if err := env.store.CreateUser(ctx, adminUser); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	adminTok, _, err := env.authSvc.IssueToken(ctx, adminUser.ID, nil, "web", "admin-test")
	if err != nil {
		t.Fatalf("IssueToken: %v", err)
	}

	// Wire Federation + Search Coordinator onto API handler
	cacheStore := cache.New(60*time.Second, 256)
	mapper := metadata.NewMapper(env.store)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	coord := search.NewCoordinator(env.store, mapper, cacheStore, env.handler.CurrentSearchPolicy, logger)
	t.Cleanup(coord.Close)
	fedSvc := federation.NewService(env.store, env.acctSvc, env.devMgr, env.upClient, mapper, env.sessMgr, cacheStore, "srv-api-test", logger)
	fedSvc.SetSearchCoordinator(coord)
	env.handler.SetFederationService(fedSvc)

	// 1. Verify GET /api/v1/settings returns default search policy with full_library_scan=false
	rec := env.doJSON(http.MethodGet, "/api/v1/settings", nil, adminTok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /settings status=%d body=%s", rec.Code, rec.Body.String())
	}
	var gotSettings map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &gotSettings); err != nil {
		t.Fatalf("decode settings: %v", err)
	}
	if gotSettings["search_full_library_scan"] != false {
		t.Fatalf("expected search_full_library_scan=false by default, got %v", gotSettings["search_full_library_scan"])
	}
	if int(gotSettings["search_grace_period_ms"].(float64)) != 1000 {
		t.Fatalf("expected default grace_period_ms=1000, got %v", gotSettings["search_grace_period_ms"])
	}

	// 2. Verify PUT /api/v1/settings persists updated search policy and rejects invalid bounds
	badRec := env.doJSON(http.MethodPut, "/api/v1/settings", map[string]any{
		"search_max_concurrency": 999,
	}, adminTok, nil)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on out-of-range search_max_concurrency, got %d", badRec.Code)
	}

	updRec := env.doJSON(http.MethodPut, "/api/v1/settings", map[string]any{
		"search_max_concurrency":           12,
		"search_upstream_timeout_ms":       4000,
		"search_grace_period_ms":           800,
		"search_total_timeout_ms":          5500,
		"search_cache_ttl_seconds":         45,
		"search_max_results_per_upstream":  60,
		"search_background_completion":     true,
		"search_deduplication":             true,
		"search_full_library_scan":         false,
	}, adminTok, nil)
	if updRec.Code != http.StatusOK {
		t.Fatalf("PUT /settings status=%d body=%s", updRec.Code, updRec.Body.String())
	}
	pol := env.handler.CurrentSearchPolicy()
	if pol.MaxConcurrency != 12 || pol.GracePeriodMS != 800 || pol.CacheTTLSeconds != 45 || pol.FullLibraryScan {
		t.Fatalf("live search policy did not update: %+v", pol)
	}

	// 3. Verify POST /api/v1/search/diagnose returns live backend metrics against mock upstream
	mockUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Items": []any{
				map[string]any{
					"Id":             "m-diag-1",
					"Name":           "奥本海默",
					"OriginalTitle":  "Oppenheimer",
					"Type":           "Movie",
					"MediaType":      "Video",
					"ProductionYear": 2023,
					"ProviderIds":    map[string]any{"Tmdb": "872585"},
				},
			},
			"TotalRecordCount": 1,
		})
	}))
	defer mockUp.Close()

	up := &storage.Upstream{
		Name:                  "DiagUp",
		BaseURL:               mockUp.URL,
		Enabled:               true,
		Priority:              1,
		AllowPrivateCIDRsJSON: `["127.0.0.1/32","::1/128"]`,
		MaxPlaybackSessions:   5,
	}
	if err := env.store.CreateUpstream(ctx, up); err != nil {
		t.Fatalf("CreateUpstream: %v", err)
	}
	acc := &storage.UpstreamAccount{
		UpstreamID:       up.ID,
		Label:            "diag-acc",
		AuthMode:         "authorized_shared",
		UpstreamUserID:   "up-u1",
		UpstreamUsername: "u1",
		Enabled:          true,
		Status:           "active",
	}
	if err := env.acctSvc.CreateAccount(ctx, acc, "pw", "tok-diag"); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	if err := env.store.UpsertUserPermission(ctx, &storage.UserPermission{
		UserID:            adminUser.ID,
		UpstreamID:        up.ID,
		UpstreamAccountID: acc.ID,
		AccessMode:        "authorized_shared",
		CanPlayback:       true,
		Enabled:           true,
	}); err != nil {
		t.Fatalf("UpsertUserPermission: %v", err)
	}

	diagRec := env.doJSON(http.MethodPost, "/api/v1/search/diagnose", map[string]any{
		"query":        "奥本海默",
		"mode":         "items",
		"bypass_cache": true,
	}, adminTok, nil)
	if diagRec.Code != http.StatusOK {
		t.Fatalf("POST /search/diagnose status=%d body=%s", diagRec.Code, diagRec.Body.String())
	}
	var report search.DiagnosticReport
	if err := json.Unmarshal(diagRec.Body.Bytes(), &report); err != nil {
		t.Fatalf("decode diagnose report: %v", err)
	}
	if report.RawCount != 1 || report.DedupedCount != 1 || len(report.Upstreams) != 1 || report.Upstreams[0].Status != "ok" {
		t.Fatalf("unexpected diagnostic report: %+v", report)
	}
	if len(report.Items) != 1 || report.Items[0].Title != "奥本海默" || report.Items[0].RelevanceScore != 1000 {
		t.Fatalf("unexpected diagnostic items: %+v", report.Items)
	}
}
