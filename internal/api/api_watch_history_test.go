package api_test

import (
	"bytes"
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
	"relay/internal/storage"
	"relay/internal/userstate"
)

func TestWatchHistoryAPIAndPosterIsolation(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// Create admin, alice (regular user), and bob (regular user without alice's items).
	adminUser := &storage.User{
		Username: "admin-wh", DisplayName: "Admin", PasswordHash: "hash",
		Role: "admin", Enabled: true, MaxConcurrentSessions: 5, MaxDevices: 5,
	}
	aliceUser := &storage.User{
		Username: "alice-wh", DisplayName: "Alice", PasswordHash: "hash",
		Role: "user", Enabled: true, MaxConcurrentSessions: 5, MaxDevices: 5,
	}
	bobUser := &storage.User{
		Username: "bob-wh", DisplayName: "Bob", PasswordHash: "hash",
		Role: "user", Enabled: true, MaxConcurrentSessions: 5, MaxDevices: 5,
	}
	for _, u := range []*storage.User{adminUser, aliceUser, bobUser} {
		if err := env.store.CreateUser(ctx, u); err != nil {
			t.Fatalf("CreateUser(%s): %v", u.Username, err)
		}
	}
	adminTok, _, _ := env.authSvc.IssueToken(ctx, adminUser.ID, nil, "web", "admin-web")
	aliceTok, _, _ := env.authSvc.IssueToken(ctx, aliceUser.ID, nil, "web", "alice-web")
	bobTok, _, _ := env.authSvc.IssueToken(ctx, bobUser.ID, nil, "web", "bob-web")

	// Mock upstream serving distinct JPEG posters and 16:9 backdrops for Movie and parent Series.
	moviePosterBytes := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x01}
	seriesPosterBytes := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x02}
	movieBackdropBytes := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x03}
	seriesBackdropBytes := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x04}
	mockUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emby/Items/up-mov-1/Images/Primary":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(moviePosterBytes)
		case "/emby/Items/up-mov-1/Images/Backdrop/0":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(movieBackdropBytes)
		case "/emby/Items/up-ser-1/Images/Primary":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(seriesPosterBytes)
		case "/emby/Items/up-ser-1/Images/Backdrop/0":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(seriesBackdropBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockUp.Close()

	up := &storage.Upstream{
		Name: "UpCover", BaseURL: mockUp.URL, Enabled: true, Priority: 1,
		PrimaryCatalog: true, SearchEnabled: true, PlaybackEnabled: true,
		AllowPrivateCIDRsJSON: `["127.0.0.1/32"]`,
		ConnectTimeoutMS:      3000, RequestTimeoutMS: 5000,
		MaxPlaybackSessions: 5, MaxDevices: 5, MaxOnlineDevices: 5,
	}
	if err := env.store.CreateUpstream(ctx, up); err != nil {
		t.Fatalf("CreateUpstream: %v", err)
	}
	acc := &storage.UpstreamAccount{
		UpstreamID: up.ID, Label: "shared", AuthMode: "authorized_shared",
		UpstreamUsername: "u1", UpstreamUserID: "up-u1", Enabled: true, Status: "active",
	}
	if err := env.acctSvc.CreateAccount(ctx, acc, "", "tok-up-1"); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	// Authorize ONLY Alice on UpCover (Bob has zero permission on UpCover).
	if err := env.store.UpsertUserPermission(ctx, &storage.UserPermission{
		UserID: aliceUser.ID, UpstreamID: up.ID, UpstreamAccountID: acc.ID,
		AccessMode: "authorized_shared", AllowedLibrariesJSON: "[]", CanPlayback: true, Enabled: true,
	}); err != nil {
		t.Fatalf("UpsertUserPermission: %v", err)
	}

	// Wire Federation + UserState onto API handler.
	cacheStore := cache.New(60*time.Second, 256)
	mapper := metadata.NewMapper(env.store)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	usSvc := userstate.NewService(env.store, userstate.Config{}, logger)
	fedSvc := federation.NewService(env.store, env.acctSvc, env.devMgr, env.upClient, mapper, env.sessMgr, cacheStore, "srv-wh", logger)
	fedSvc.SetUserStateService(usSvc)
	env.handler.SetFederationService(fedSvc)

	// Seed Movie + Series + Episode virtual items & mappings.
	movieVID, err := env.store.ResolveOrCreateVirtualItem(ctx, up.ID, "up-mov-1", "", &storage.VirtualItem{
		ItemType: "Movie", MediaType: "Video", Title: "Interstellar", ProductionYear: 2014, RuntimeTicks: 100_000_000_000,
	})
	if err != nil {
		t.Fatalf("create movie: %v", err)
	}
	seriesVID, err := env.store.ResolveOrCreateVirtualItem(ctx, up.ID, "up-ser-1", "", &storage.VirtualItem{
		ItemType: "Series", Title: "Severance", ProductionYear: 2022,
	})
	if err != nil {
		t.Fatalf("create series: %v", err)
	}
	epVID, err := env.store.ResolveOrCreateVirtualItem(ctx, up.ID, "up-ep-1", "", &storage.VirtualItem{
		ItemType: "Episode", MediaType: "Video", Title: "Good News About Hell",
		SeriesVirtualID: seriesVID, SeasonNumber: 1, EpisodeNumber: 1, RuntimeTicks: 30_000_000_000,
	})
	if err != nil {
		t.Fatalf("create episode: %v", err)
	}

	// Record watch history & favorite strictly for Alice.
	if _, err := usSvc.RecordPlaybackEvent(ctx, userstate.PlaybackEvent{
		UserID: aliceUser.ID, GatewayItemID: movieVID, SessionID: "s1", UpstreamID: up.ID,
		PositionTicks: 25_000_000_000, RuntimeTicks: 100_000_000_000, EventType: userstate.EventProgress, OccurredAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("RecordPlaybackEvent movie: %v", err)
	}
	if _, err := usSvc.RecordPlaybackEvent(ctx, userstate.PlaybackEvent{
		UserID: aliceUser.ID, GatewayItemID: epVID, SessionID: "s2", UpstreamID: up.ID,
		PositionTicks: 29_000_000_000, RuntimeTicks: 30_000_000_000, EventType: userstate.EventStopped, OccurredAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("RecordPlaybackEvent ep: %v", err)
	}
	if _, err := usSvc.SetFavorite(ctx, aliceUser.ID, movieVID, true); err != nil {
		t.Fatalf("SetFavorite: %v", err)
	}

	// 1. Alice sees her own history (2 items, with SeriesName & LastUpstreamName enriched).
	rec := env.doJSON(http.MethodGet, "/api/v1/account/watch-history?tab=history", nil, aliceTok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /account/watch-history status=%d body=%s", rec.Code, rec.Body.String())
	}
	var aliceHist struct {
		Items   []map[string]any `json:"items"`
		Total   int              `json:"total"`
		Summary map[string]any   `json:"summary"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &aliceHist); err != nil {
		t.Fatalf("decode alice history: %v", err)
	}
	if aliceHist.Total != 2 || len(aliceHist.Items) != 2 {
		t.Fatalf("expected 2 history items for Alice, got total=%d items=%+v", aliceHist.Total, aliceHist.Items)
	}
	foundEpSeries := false
	foundUpName := false
	for _, it := range aliceHist.Items {
		if it["gateway_item_id"] == epVID && it["series_name"] == "Severance" {
			foundEpSeries = true
		}
		if it["last_upstream_name"] == "UpCover" {
			foundUpName = true
		}
	}
	if !foundEpSeries || !foundUpName {
		t.Fatalf("expected enriched series_name and last_upstream_name, got %+v", aliceHist.Items)
	}

	// 2. Bob sees 0 items in /account/watch-history AND gets 403 on admin endpoint & Alice's poster!
	bobRec := env.doJSON(http.MethodGet, "/api/v1/account/watch-history?tab=history", nil, bobTok, nil)
	if bobRec.Code != http.StatusOK {
		t.Fatalf("Bob GET /account/watch-history status=%d", bobRec.Code)
	}
	var bobHist struct {
		Total int `json:"total"`
	}
	_ = json.Unmarshal(bobRec.Body.Bytes(), &bobHist)
	if bobHist.Total != 0 {
		t.Fatalf("Bob must not see Alice's history, got total=%d", bobHist.Total)
	}
	if r := env.doJSON(http.MethodGet, "/api/v1/users/"+aliceUser.ID+"/watch-history", nil, bobTok, nil); r.Code != http.StatusForbidden {
		t.Fatalf("Bob accessing admin watch-history must get 403, got %d", r.Code)
	}
	if r := env.doJSON(http.MethodGet, "/api/v1/account/watch-history/"+movieVID+"/poster", nil, bobTok, nil); r.Code != http.StatusForbidden {
		t.Fatalf("Bob accessing unauthorized movie poster must get 403, got %d", r.Code)
	}

	// 3. Alice fetches Movie poster/backdrop & Episode poster/backdrop (falls back to Series cover/backdrop!).
	movPosterRec := env.doJSON(http.MethodGet, "/api/v1/account/watch-history/"+movieVID+"/poster?maxWidth=300", nil, aliceTok, nil)
	if movPosterRec.Code != http.StatusOK || !bytes.Equal(movPosterRec.Body.Bytes(), moviePosterBytes) {
		t.Fatalf("Alice movie poster status=%d len=%d", movPosterRec.Code, movPosterRec.Body.Len())
	}
	movBackdropRec := env.doJSON(http.MethodGet, "/api/v1/account/watch-history/"+movieVID+"/poster?maxWidth=640&type=backdrop", nil, aliceTok, nil)
	if movBackdropRec.Code != http.StatusOK || !bytes.Equal(movBackdropRec.Body.Bytes(), movieBackdropBytes) {
		t.Fatalf("Alice movie backdrop status=%d len=%d", movBackdropRec.Code, movBackdropRec.Body.Len())
	}
	epPosterRec := env.doJSON(http.MethodGet, "/api/v1/account/watch-history/"+epVID+"/poster?maxWidth=300", nil, aliceTok, nil)
	if epPosterRec.Code != http.StatusOK || !bytes.Equal(epPosterRec.Body.Bytes(), seriesPosterBytes) {
		t.Fatalf("Alice episode poster should serve parent series cover: status=%d bytes=%x", epPosterRec.Code, epPosterRec.Body.Bytes())
	}
	epBackdropRec := env.doJSON(http.MethodGet, "/api/v1/account/watch-history/"+epVID+"/poster?maxWidth=640&type=backdrop", nil, aliceTok, nil)
	if epBackdropRec.Code != http.StatusOK || !bytes.Equal(epBackdropRec.Body.Bytes(), seriesBackdropBytes) {
		t.Fatalf("Alice episode backdrop should serve parent series backdrop: status=%d bytes=%x", epBackdropRec.Code, epBackdropRec.Body.Bytes())
	}
	if r := env.doJSON(http.MethodGet, "/api/v1/account/watch-history/"+movieVID+"/poster?type=backdrop", nil, bobTok, nil); r.Code != http.StatusForbidden {
		t.Fatalf("Bob accessing unauthorized movie backdrop must get 403, got %d", r.Code)
	}

	// 4. Admin can view Alice's watch-history, fetch poster, mark played, toggle favorite, and delete record.
	admRec := env.doJSON(http.MethodGet, "/api/v1/users/"+aliceUser.ID+"/watch-history?tab=resume", nil, adminTok, nil)
	if admRec.Code != http.StatusOK {
		t.Fatalf("Admin GET resume status=%d body=%s", admRec.Code, admRec.Body.String())
	}
	admPoster := env.doJSON(http.MethodGet, "/api/v1/users/"+aliceUser.ID+"/watch-history/"+movieVID+"/poster", nil, adminTok, nil)
	if admPoster.Code != http.StatusOK || !bytes.Equal(admPoster.Body.Bytes(), moviePosterBytes) {
		t.Fatalf("Admin poster fetch status=%d", admPoster.Code)
	}

	if r := env.doJSON(http.MethodPut, "/api/v1/users/"+aliceUser.ID+"/watch-history/"+movieVID+"/played", map[string]any{"played": true}, adminTok, nil); r.Code != http.StatusOK {
		t.Fatalf("Admin set played status=%d body=%s", r.Code, r.Body.String())
	}
	if r := env.doJSON(http.MethodPut, "/api/v1/account/watch-history/"+movieVID+"/favorite", map[string]any{"favorite": false}, aliceTok, nil); r.Code != http.StatusOK {
		t.Fatalf("Alice unset favorite status=%d body=%s", r.Code, r.Body.String())
	}
	if r := env.doJSON(http.MethodDelete, "/api/v1/account/watch-history/"+movieVID, nil, aliceTok, nil); r.Code != http.StatusNoContent {
		t.Fatalf("Alice delete history status=%d body=%s", r.Code, r.Body.String())
	}

	// Verify Alice now has 1 history item (epVID) and 0 favorites.
	afterRec := env.doJSON(http.MethodGet, "/api/v1/account/watch-history?tab=history", nil, aliceTok, nil)
	var afterHist struct {
		Total   int `json:"total"`
		Summary struct {
			HistoryCount   int `json:"history_count"`
			FavoritesCount int `json:"favorites_count"`
		} `json:"summary"`
	}
	_ = json.Unmarshal(afterRec.Body.Bytes(), &afterHist)
	if afterHist.Total != 1 || afterHist.Summary.HistoryCount != 1 || afterHist.Summary.FavoritesCount != 0 {
		t.Fatalf("unexpected state after delete/unfavorite: %+v", afterHist)
	}
}
