package userstate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"relay/internal/storage"
	"relay/migrations"
)

func newTestUserStateEnv(t *testing.T, cfg Config) (*storage.Store, *Service) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "userstate-test.db")
	store, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if err := store.Migrate(context.Background(), migrations.FS); err != nil {
		t.Fatalf("store.Migrate: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := NewService(store, cfg, logger)
	return store, svc
}

func seedTestUser(t *testing.T, store *storage.Store, username string) *storage.User {
	t.Helper()
	u := &storage.User{
		Username:              username,
		DisplayName:           username,
		PasswordHash:          "test-hash",
		Role:                  "user",
		Enabled:               true,
		MaxConcurrentSessions: 5,
		MaxDevices:            5,
	}
	if err := store.CreateUser(context.Background(), u); err != nil {
		t.Fatalf("CreateUser(%s): %v", username, err)
	}
	return u
}

func seedTestVirtualItem(t *testing.T, store *storage.Store, vi storage.VirtualItem) storage.VirtualItem {
	t.Helper()
	if vi.ID == "" {
		vi.ID = storage.NewID()
	}
	if vi.ItemType == "" {
		vi.ItemType = "Movie"
	}
	if vi.MediaType == "" {
		switch strings.ToLower(vi.ItemType) {
		case "movie", "episode", "video":
			vi.MediaType = "Video"
		}
	}
	if vi.Title == "" {
		vi.Title = vi.ID
	}
	if vi.SortName == "" {
		vi.SortName = vi.Title
	}
	if vi.ImageTagsJSON == "" {
		vi.ImageTagsJSON = "{}"
	}
	if vi.MetadataJSON == "" {
		vi.MetadataJSON = "{}"
	}
	now := time.Now().UTC()
	if vi.CreatedAt.IsZero() {
		vi.CreatedAt = now
	}
	if vi.UpdatedAt.IsZero() {
		vi.UpdatedAt = now
	}

	_, err := store.Writer().ExecContext(context.Background(), `
		INSERT INTO virtual_items (
			id, item_type, media_type, title, original_title, sort_name, production_year, runtime_ticks,
			date_created, premiere_date, community_rating, edition_tag, overview, image_tags_json,
			tmdb_id, imdb_id, tvdb_id, parent_virtual_id, series_virtual_id, season_virtual_id,
			season_number, episode_number, metadata_json, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		vi.ID, vi.ItemType, vi.MediaType, vi.Title, vi.OriginalTitle, vi.SortName, vi.ProductionYear, vi.RuntimeTicks,
		vi.DateCreated, vi.PremiereDate, vi.CommunityRating, vi.EditionTag, vi.Overview, vi.ImageTagsJSON,
		vi.TMDBID, vi.IMDbID, vi.TVDBID, vi.ParentVirtualID, vi.SeriesVirtualID, vi.SeasonVirtualID,
		vi.SeasonNumber, vi.EpisodeNumber, vi.MetadataJSON, vi.CreatedAt, vi.UpdatedAt,
	)
	if err != nil {
		t.Fatalf("seedTestVirtualItem(%s): %v", vi.ID, err)
	}
	return vi
}

func dirtyUpstreamItemDTO(id, itemType, name string, runtimeTicks int64, communityRating float64) map[string]any {
	return map[string]any{
		"Id":                    id,
		"Type":                  itemType,
		"Name":                  name,
		"RunTimeTicks":          runtimeTicks,
		"CommunityRating":       communityRating,
		"CriticRating":          91,
		"OfficialRating":        "PG-13",
		"IsFavorite":            true,
		"Played":                true,
		"PlaybackPositionTicks": int64(999999999),
		"PlayCount":             42,
		"LastPlayedDate":        "2020-01-01T00:00:00Z",
		"UnplayedItemCount":     7,
		"Likes":                 true,
		"Rating":                9.5,
		"UserData": map[string]any{
			"IsFavorite":            true,
			"Played":                true,
			"PlaybackPositionTicks": int64(999999999),
			"PlayCount":             42,
			"LastPlayedDate":        "2020-01-01T00:00:00Z",
			"UnplayedItemCount":     7,
			"Likes":                 true,
			"Rating":                9.5,
		},
	}
}

func assertCleanZeroUserData(t *testing.T, item map[string]any, wantItemID string) {
	t.Helper()
	for _, forbiddenTop := range []string{
		"IsFavorite", "Played", "PlaybackPositionTicks", "PlayedPercentage",
		"PlayCount", "LastPlayedDate", "UnplayedItemCount", "Likes", "Rating",
	} {
		if _, exists := item[forbiddenTop]; exists {
			t.Fatalf("dirty top-level personal field %q was NOT stripped from item %s: %+v", forbiddenTop, wantItemID, item)
		}
	}

	ud, ok := item["UserData"].(map[string]any)
	if !ok || ud == nil {
		t.Fatalf("missing UserData on item %s: %+v", wantItemID, item)
	}
	if fav, _ := ud["IsFavorite"].(bool); fav {
		t.Fatalf("item %s: expected IsFavorite=false, got true", wantItemID)
	}
	if played, _ := ud["Played"].(bool); played {
		t.Fatalf("item %s: expected Played=false, got true", wantItemID)
	}
	if pos := overlayInt64Val(ud["PlaybackPositionTicks"]); pos != 0 {
		t.Fatalf("item %s: expected PlaybackPositionTicks=0, got %d", wantItemID, pos)
	}
	if pc := overlayInt64Val(ud["PlayCount"]); pc != 0 {
		t.Fatalf("item %s: expected PlayCount=0, got %d", wantItemID, pc)
	}
	for _, forbiddenUD := range []string{"Likes", "Rating", "LastPlayedDate", "UnplayedItemCount"} {
		if _, exists := ud[forbiddenUD]; exists {
			t.Fatalf("item %s: unexpected dirty UserData field %q: %+v", wantItemID, forbiddenUD, ud)
		}
	}
	if gotID, _ := ud["ItemId"].(string); gotID != wantItemID {
		t.Fatalf("item %s: expected UserData.ItemId=%q, got %q", wantItemID, wantItemID, gotID)
	}
}

func extractItemIDs(t *testing.T, res map[string]any) []string {
	t.Helper()
	raw, ok := res["Items"].([]any)
	if !ok {
		t.Fatalf("expected Items []any, got %T (%+v)", res["Items"], res)
	}
	out := make([]string, 0, len(raw))
	for _, elem := range raw {
		m, ok := elem.(map[string]any)
		if !ok {
			t.Fatalf("expected map item, got %T", elem)
		}
		id, _ := m["Id"].(string)
		out = append(out, id)
	}
	return out
}

func boolPtr(v bool) *bool { return &v }

// 1. Migration & Legacy Data Preservation
func TestMigration0007PreservesExistingHistoryAndFavorites(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy-migration.db")
	store, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	// Build a pre-0007 migration FS (0001..0006 only) to simulate upgrading an existing database.
	pre0007 := fstest.MapFS{}
	entries, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		t.Fatalf("ReadDir migrations: %v", err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		if strings.HasPrefix(entry.Name(), "0007_") {
			continue
		}
		raw, readErr := fs.ReadFile(migrations.FS, entry.Name())
		if readErr != nil {
			t.Fatalf("ReadFile %s: %v", entry.Name(), readErr)
		}
		pre0007[entry.Name()] = &fstest.MapFile{Data: raw}
	}
	if err := store.Migrate(ctx, pre0007); err != nil {
		t.Fatalf("apply pre-0007 migrations: %v", err)
	}

	userA := seedTestUser(t, store, "legacy-alice")
	movBackfill := seedTestVirtualItem(t, store, storage.VirtualItem{
		ID:           "legacy-mov-backfill",
		ItemType:     "Movie",
		Title:        "Legacy Movie With Runtime",
		RuntimeTicks: 7200 * TicksPerSecond,
	})
	movZeroRT := seedTestVirtualItem(t, store, storage.VirtualItem{
		ID:           "legacy-mov-zero-rt",
		ItemType:     "Movie",
		Title:        "Legacy Movie Zero Runtime",
		RuntimeTicks: 0,
	})
	movPlayedFav := seedTestVirtualItem(t, store, storage.VirtualItem{
		ID:           "legacy-mov-played-fav",
		ItemType:     "Movie",
		Title:        "Legacy Played Favorite",
		RuntimeTicks: 5400 * TicksPerSecond,
	})

	t1 := time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 1, 11, 10, 0, 0, 0, time.UTC)
	t3 := time.Date(2026, 1, 12, 10, 0, 0, 0, time.UTC)

	// Seed legacy pre-0007 playback_history rows (without 0007 columns).
	for _, row := range []struct {
		vid       string
		posTicks  int64
		played    int
		playCount int
		playedAt  time.Time
	}{
		{movBackfill.ID, 600 * TicksPerSecond, 0, 0, t3},
		{movZeroRT.ID, 120 * TicksPerSecond, 0, 0, t2},
		{movPlayedFav.ID, 0, 1, 2, t1},
	} {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO playback_history (id, user_id, virtual_item_id, position_ticks, played, play_count, last_played_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			storage.NewID(), userA.ID, row.vid, row.posTicks, row.played, row.playCount, row.playedAt, row.playedAt,
		); err != nil {
			t.Fatalf("seed legacy playback_history(%s): %v", row.vid, err)
		}
	}

	// Seed legacy favorites rows.
	for _, fav := range []struct {
		vid       string
		createdAt time.Time
	}{
		{movPlayedFav.ID, t1},
		{movBackfill.ID, t3},
	} {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO favorites (id, user_id, virtual_item_id, created_at)
			VALUES (?, ?, ?, ?)`,
			storage.NewID(), userA.ID, fav.vid, fav.createdAt,
		); err != nil {
			t.Fatalf("seed legacy favorites(%s): %v", fav.vid, err)
		}
	}

	// Apply full migrations including 0007_local_user_state.sql.
	if err := store.Migrate(ctx, migrations.FS); err != nil {
		t.Fatalf("apply 0007 migration: %v", err)
	}

	// Also insert a post-migration row with explicit runtime_ticks = 0 to ensure runtime_ticks=0 rows work seamlessly.
	movZeroRT2 := seedTestVirtualItem(t, store, storage.VirtualItem{
		ID:           "post-mov-zero-rt",
		ItemType:     "Movie",
		Title:        "Post-0007 Zero Runtime",
		RuntimeTicks: 0,
	})
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO playback_history (id, user_id, virtual_item_id, position_ticks, runtime_ticks, played, play_count, last_played_at, updated_at)
		VALUES (?, ?, ?, ?, 0, 0, 0, ?, ?)`,
		storage.NewID(), userA.ID, movZeroRT2.ID, 90*TicksPerSecond, t1, t1,
	); err != nil {
		t.Fatalf("seed zero-runtime row: %v", err)
	}

	svc := NewService(store, Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	// Verify GetStates preserves all rows and backfilled runtime_ticks where virtual_items had runtime_ticks > 0.
	states, err := svc.GetStates(ctx, userA.ID, []string{movBackfill.ID, movZeroRT.ID, movPlayedFav.ID, movZeroRT2.ID})
	if err != nil {
		t.Fatalf("GetStates: %v", err)
	}
	if len(states) != 4 {
		t.Fatalf("expected 4 preserved states, got %d", len(states))
	}
	stBackfill := states[movBackfill.ID]
	if stBackfill.RuntimeTicks != 7200*TicksPerSecond || stBackfill.PositionTicks != 600*TicksPerSecond || !stBackfill.IsFavorite || stBackfill.Played {
		t.Fatalf("unexpected backfilled state: %+v", stBackfill)
	}
	stZero := states[movZeroRT.ID]
	if stZero.RuntimeTicks != 0 || stZero.PositionTicks != 120*TicksPerSecond || stZero.Played || stZero.IsFavorite {
		t.Fatalf("unexpected zero-runtime state: %+v", stZero)
	}
	stPlayed := states[movPlayedFav.ID]
	if !stPlayed.Played || stPlayed.PlayCount != 2 || !stPlayed.IsFavorite || stPlayed.RuntimeTicks != 5400*TicksPerSecond {
		t.Fatalf("unexpected played favorite state: %+v", stPlayed)
	}

	// Verify ListResume returns all 3 resumable rows (including runtime_ticks=0 rows) ordered by last_played_at DESC.
	resumeRes, err := svc.ListResume(ctx, userA.ID, ResumeQuery{ServerID: "srv-1"})
	if err != nil {
		t.Fatalf("ListResume: %v", err)
	}
	resumeIDs := extractItemIDs(t, resumeRes)
	wantResume := []string{movBackfill.ID, movZeroRT.ID, movZeroRT2.ID}
	if strings.Join(resumeIDs, ",") != strings.Join(wantResume, ",") {
		t.Fatalf("ListResume IDs = %v, want %v", resumeIDs, wantResume)
	}

	// Verify ListFavorites returns both preserved favorites.
	favRes, err := svc.ListFavorites(ctx, userA.ID, FavoritesQuery{ServerID: "srv-1"})
	if err != nil {
		t.Fatalf("ListFavorites: %v", err)
	}
	favIDs := extractItemIDs(t, favRes)
	wantFav := []string{movBackfill.ID, movPlayedFav.ID}
	if strings.Join(favIDs, ",") != strings.Join(wantFav, ",") {
		t.Fatalf("ListFavorites IDs = %v, want %v", favIDs, wantFav)
	}

	// Verify GetUserSummary accurately reflects preserved history + favorites.
	summary, err := svc.GetUserSummary(ctx, userA.ID)
	if err != nil {
		t.Fatalf("GetUserSummary: %v", err)
	}
	if summary.HistoryCount != 4 || summary.PlayedCount != 1 || summary.ResumeCount != 3 || summary.FavoritesCount != 2 {
		t.Fatalf("unexpected GetUserSummary: %+v", summary)
	}
	if summary.LastPlayedAt == nil || !summary.LastPlayedAt.UTC().Equal(t3) {
		t.Fatalf("expected LastPlayedAt=%v, got %v", t3, summary.LastPlayedAt)
	}
}

// 2. Multi-User Isolation & Upstream UserData Stripping
func TestMultiUserStateIsolationAndBatchOverlay(t *testing.T) {
	ctx := context.Background()
	store, svc := newTestUserStateEnv(t, Config{})

	userA := seedTestUser(t, store, "iso-alice")
	userB := seedTestUser(t, store, "iso-bob")

	mov1 := seedTestVirtualItem(t, store, storage.VirtualItem{
		ID:              "iso-mov-1",
		ItemType:        "Movie",
		Title:           "Interstellar",
		RuntimeTicks:    7200 * TicksPerSecond,
		CommunityRating: 8.7,
	})
	mov2 := seedTestVirtualItem(t, store, storage.VirtualItem{
		ID:              "iso-mov-2",
		ItemType:        "Movie",
		Title:           "Inception",
		RuntimeTicks:    5400 * TicksPerSecond,
		CommunityRating: 8.8,
	})

	// User A favorites movie 1, watches movie 1 to 10m, marks movie 2 played.
	if _, err := svc.SetFavorite(ctx, userA.ID, mov1.ID, true); err != nil {
		t.Fatalf("SetFavorite(A, mov1): %v", err)
	}
	pos10m := int64(600) * TicksPerSecond
	if _, err := svc.RecordPlaybackEvent(ctx, PlaybackEvent{
		UserID:        userA.ID,
		GatewayItemID: mov1.ID,
		SessionID:     "sess-a-1",
		DeviceID:      "dev-a-1",
		PositionTicks: pos10m,
		RuntimeTicks:  mov1.RuntimeTicks,
		EventType:     EventProgress,
		OccurredAt:    time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("RecordPlaybackEvent(A, mov1): %v", err)
	}
	if _, err := svc.SetPlayed(ctx, userA.ID, mov2.ID, true); err != nil {
		t.Fatalf("SetPlayed(A, mov2): %v", err)
	}

	// 1. GetStates isolation
	statesB, err := svc.GetStates(ctx, userB.ID, []string{mov1.ID, mov2.ID})
	if err != nil {
		t.Fatalf("GetStates(B): %v", err)
	}
	if len(statesB) != 0 {
		t.Fatalf("User B must have zero states, got %+v", statesB)
	}
	statesA, err := svc.GetStates(ctx, userA.ID, []string{mov1.ID, mov2.ID})
	if err != nil {
		t.Fatalf("GetStates(A): %v", err)
	}
	if !statesA[mov1.ID].IsFavorite || statesA[mov1.ID].PositionTicks != pos10m || statesA[mov1.ID].Played {
		t.Fatalf("unexpected User A mov1 state: %+v", statesA[mov1.ID])
	}
	if !statesA[mov2.ID].Played || statesA[mov2.ID].PlayCount != 1 || statesA[mov2.ID].IsFavorite {
		t.Fatalf("unexpected User A mov2 state: %+v", statesA[mov2.ID])
	}

	// 2. OverlayUserData for User B strips 100% of dirty upstream UserData while preserving CommunityRating.
	itemsForB := []any{
		dirtyUpstreamItemDTO(mov1.ID, "Movie", mov1.Title, mov1.RuntimeTicks, 8.7),
		dirtyUpstreamItemDTO(mov2.ID, "Movie", mov2.Title, mov2.RuntimeTicks, 8.8),
	}
	if err := svc.OverlayUserData(ctx, userB.ID, itemsForB); err != nil {
		t.Fatalf("OverlayUserData(B): %v", err)
	}
	for i, wantID := range []string{mov1.ID, mov2.ID} {
		m := itemsForB[i].(map[string]any)
		assertCleanZeroUserData(t, m, wantID)
		if m["CriticRating"] != 91 || m["OfficialRating"] != "PG-13" {
			t.Fatalf("public ratings were unexpectedly modified: %+v", m)
		}
	}
	if got := itemsForB[0].(map[string]any)["CommunityRating"]; got != 8.7 {
		t.Fatalf("CommunityRating lost on mov1: got %v, want 8.7", got)
	}
	if got := itemsForB[1].(map[string]any)["CommunityRating"]; got != 8.8 {
		t.Fatalf("CommunityRating lost on mov2: got %v, want 8.8", got)
	}

	// 3. OverlayItem for User B vs User A
	singleB := dirtyUpstreamItemDTO(mov1.ID, "Movie", mov1.Title, mov1.RuntimeTicks, 8.7)
	if err := svc.OverlayItem(ctx, userB.ID, singleB); err != nil {
		t.Fatalf("OverlayItem(B): %v", err)
	}
	assertCleanZeroUserData(t, singleB, mov1.ID)
	if singleB["CommunityRating"] != 8.7 {
		t.Fatalf("CommunityRating not preserved on OverlayItem(B): %v", singleB["CommunityRating"])
	}

	singleA := dirtyUpstreamItemDTO(mov1.ID, "Movie", mov1.Title, mov1.RuntimeTicks, 8.7)
	if err := svc.OverlayItem(ctx, userA.ID, singleA); err != nil {
		t.Fatalf("OverlayItem(A): %v", err)
	}
	udA := singleA["UserData"].(map[string]any)
	if fav, _ := udA["IsFavorite"].(bool); !fav {
		t.Fatalf("OverlayItem(A) expected IsFavorite=true")
	}
	if pos := overlayInt64Val(udA["PlaybackPositionTicks"]); pos != pos10m {
		t.Fatalf("OverlayItem(A) expected PlaybackPositionTicks=%d, got %d", pos10m, pos)
	}
	if played, _ := udA["Played"].(bool); played {
		t.Fatalf("OverlayItem(A) expected Played=false")
	}
	if _, hasLikes := udA["Likes"]; hasLikes {
		t.Fatalf("OverlayItem(A) leaked upstream Likes field")
	}
	if _, hasRating := udA["Rating"]; hasRating {
		t.Fatalf("OverlayItem(A) leaked upstream Rating field")
	}
	if singleA["CommunityRating"] != 8.7 {
		t.Fatalf("CommunityRating not preserved on OverlayItem(A)")
	}

	// 4. OverlaySearchHints for User B vs User A (keyed by ItemId)
	makeDirtyHints := func() []any {
		return []any{
			map[string]any{
				"ItemId":          mov1.ID,
				"Name":            mov1.Title,
				"Type":            "Movie",
				"RunTimeTicks":    mov1.RuntimeTicks,
				"CommunityRating": 8.7,
				"IsFavorite":      true,
				"Played":          true,
				"UserData": map[string]any{
					"IsFavorite":            true,
					"Played":                true,
					"PlaybackPositionTicks": int64(999999999),
					"PlayCount":             42,
					"Likes":                 true,
					"Rating":                9.5,
				},
			},
			map[string]any{
				"ItemId":          mov2.ID,
				"Name":            mov2.Title,
				"Type":            "Movie",
				"RunTimeTicks":    mov2.RuntimeTicks,
				"CommunityRating": 8.8,
				"UserData": map[string]any{
					"IsFavorite":            true,
					"Played":                true,
					"PlaybackPositionTicks": int64(888888888),
					"PlayCount":             11,
				},
			},
		}
	}

	hintsB := makeDirtyHints()
	if err := svc.OverlaySearchHints(ctx, userB.ID, hintsB); err != nil {
		t.Fatalf("OverlaySearchHints(B): %v", err)
	}
	assertCleanZeroUserData(t, hintsB[0].(map[string]any), mov1.ID)
	assertCleanZeroUserData(t, hintsB[1].(map[string]any), mov2.ID)
	if hintsB[0].(map[string]any)["CommunityRating"] != 8.7 {
		t.Fatalf("CommunityRating lost in SearchHints(B)")
	}

	hintsA := makeDirtyHints()
	if err := svc.OverlaySearchHints(ctx, userA.ID, hintsA); err != nil {
		t.Fatalf("OverlaySearchHints(A): %v", err)
	}
	udHintA1 := hintsA[0].(map[string]any)["UserData"].(map[string]any)
	udHintA2 := hintsA[1].(map[string]any)["UserData"].(map[string]any)
	if fav, _ := udHintA1["IsFavorite"].(bool); !fav || overlayInt64Val(udHintA1["PlaybackPositionTicks"]) != pos10m {
		t.Fatalf("SearchHints(A) mov1 mismatch: %+v", udHintA1)
	}
	if played, _ := udHintA2["Played"].(bool); !played || overlayInt64Val(udHintA2["PlayCount"]) != 1 {
		t.Fatalf("SearchHints(A) mov2 mismatch: %+v", udHintA2)
	}

	// 5. ListResume & ListFavorites isolation
	resumeB, err := svc.ListResume(ctx, userB.ID, ResumeQuery{})
	if err != nil {
		t.Fatalf("ListResume(B): %v", err)
	}
	if len(extractItemIDs(t, resumeB)) != 0 {
		t.Fatalf("User B ListResume must be empty, got %+v", resumeB)
	}
	resumeA, err := svc.ListResume(ctx, userA.ID, ResumeQuery{})
	if err != nil {
		t.Fatalf("ListResume(A): %v", err)
	}
	if ids := extractItemIDs(t, resumeA); len(ids) != 1 || ids[0] != mov1.ID {
		t.Fatalf("User A ListResume expected [%s], got %v", mov1.ID, ids)
	}

	favB, err := svc.ListFavorites(ctx, userB.ID, FavoritesQuery{})
	if err != nil {
		t.Fatalf("ListFavorites(B): %v", err)
	}
	if len(extractItemIDs(t, favB)) != 0 {
		t.Fatalf("User B ListFavorites must be empty, got %+v", favB)
	}
	favA, err := svc.ListFavorites(ctx, userA.ID, FavoritesQuery{})
	if err != nil {
		t.Fatalf("ListFavorites(A): %v", err)
	}
	if ids := extractItemIDs(t, favA); len(ids) != 1 || ids[0] != mov1.ID {
		t.Fatalf("User A ListFavorites expected [%s], got %v", mov1.ID, ids)
	}

	// 6. GetUserSummary & GetAllUserSummaries isolation
	sumB, err := svc.GetUserSummary(ctx, userB.ID)
	if err != nil {
		t.Fatalf("GetUserSummary(B): %v", err)
	}
	if sumB.HistoryCount != 0 || sumB.PlayedCount != 0 || sumB.ResumeCount != 0 || sumB.FavoritesCount != 0 || sumB.LastPlayedAt != nil {
		t.Fatalf("User B summary must be all zero, got %+v", sumB)
	}
	sumA, err := svc.GetUserSummary(ctx, userA.ID)
	if err != nil {
		t.Fatalf("GetUserSummary(A): %v", err)
	}
	if sumA.HistoryCount != 2 || sumA.PlayedCount != 1 || sumA.ResumeCount != 1 || sumA.FavoritesCount != 1 {
		t.Fatalf("unexpected User A summary: %+v", sumA)
	}

	allSums, err := svc.GetAllUserSummaries(ctx)
	if err != nil {
		t.Fatalf("GetAllUserSummaries: %v", err)
	}
	if gotA := allSums[userA.ID]; gotA.HistoryCount != 2 || gotA.PlayedCount != 1 || gotA.ResumeCount != 1 || gotA.FavoritesCount != 1 {
		t.Fatalf("GetAllUserSummaries[A] mismatch: %+v", gotA)
	}
	if gotB, ok := allSums[userB.ID]; ok && (gotB.HistoryCount != 0 || gotB.FavoritesCount != 0 || gotB.PlayedCount != 0 || gotB.ResumeCount != 0) {
		t.Fatalf("GetAllUserSummaries[B] must be absent/zero, got %+v", gotB)
	}
}

// 3. Playback Event Engine, Completion, Backward Seek & Multi-Device Conflicts
func TestPlaybackEventLifecycleBackwardSeekAndMultiDeviceConflict(t *testing.T) {
	ctx := context.Background()
	store, svc := newTestUserStateEnv(t, Config{
		MinResumeSeconds:       30,
		PlayedThresholdPercent: 90,
	})

	userA := seedTestUser(t, store, "play-alice")
	runtime60m := int64(3600) * TicksPerSecond
	mov1 := seedTestVirtualItem(t, store, storage.VirtualItem{
		ID:           "play-mov-1",
		ItemType:     "Movie",
		Title:        "Playback Lifecycle Movie",
		RuntimeTicks: runtime60m,
	})
	mov2 := seedTestVirtualItem(t, store, storage.VirtualItem{
		ID:           "play-mov-2",
		ItemType:     "Movie",
		Title:        "Multi-Device Conflict Movie",
		RuntimeTicks: runtime60m,
	})

	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	// 1. Progress below min_resume_seconds (15s < 30s) -> NOT included in ListResume.
	st, err := svc.RecordPlaybackEvent(ctx, PlaybackEvent{
		UserID:        userA.ID,
		GatewayItemID: mov1.ID,
		SessionID:     "sess-1",
		DeviceID:      "dev-a",
		PositionTicks: 15 * TicksPerSecond,
		RuntimeTicks:  runtime60m,
		EventType:     EventProgress,
		OccurredAt:    t0,
	})
	if err != nil {
		t.Fatalf("RecordPlaybackEvent(15s): %v", err)
	}
	if st.PositionTicks != 15*TicksPerSecond || st.Played {
		t.Fatalf("unexpected state at 15s: %+v", st)
	}
	res, err := svc.ListResume(ctx, userA.ID, ResumeQuery{})
	if err != nil {
		t.Fatalf("ListResume(15s): %v", err)
	}
	if ids := extractItemIDs(t, res); len(ids) != 0 {
		t.Fatalf("15s progress must NOT be in ListResume, got %v", ids)
	}

	// 2. Progress >= min_resume_seconds (120s) -> included in ListResume with exact ticks & PlayedPercentage.
	pos120s := int64(120) * TicksPerSecond
	if _, err := svc.RecordPlaybackEvent(ctx, PlaybackEvent{
		UserID:        userA.ID,
		GatewayItemID: mov1.ID,
		SessionID:     "sess-1",
		DeviceID:      "dev-a",
		PositionTicks: pos120s,
		RuntimeTicks:  runtime60m,
		EventType:     EventProgress,
		OccurredAt:    t0.Add(1 * time.Minute),
	}); err != nil {
		t.Fatalf("RecordPlaybackEvent(120s): %v", err)
	}
	res, err = svc.ListResume(ctx, userA.ID, ResumeQuery{})
	if err != nil {
		t.Fatalf("ListResume(120s): %v", err)
	}
	rawItems := res["Items"].([]any)
	if len(rawItems) != 1 {
		t.Fatalf("expected 1 resume item at 120s, got %d", len(rawItems))
	}
	ud := rawItems[0].(map[string]any)["UserData"].(map[string]any)
	if got := overlayInt64Val(ud["PlaybackPositionTicks"]); got != pos120s {
		t.Fatalf("expected PlaybackPositionTicks=%d, got %d", pos120s, got)
	}
	wantPct := float64(120) * 100.0 / float64(3600)
	gotPct, _ := ud["PlayedPercentage"].(float64)
	if math.Abs(gotPct-wantPct) > 0.001 {
		t.Fatalf("expected PlayedPercentage=%.4f, got %.4f", wantPct, gotPct)
	}

	// 3. Backward seek: Progress 40m -> Progress 15m -> Stopped 15m -> MUST preserve 15m (NOT MAX 40m!).
	pos40m := int64(40*60) * TicksPerSecond
	pos15m := int64(15*60) * TicksPerSecond
	for _, ev := range []PlaybackEvent{
		{
			UserID: userA.ID, GatewayItemID: mov1.ID, SessionID: "sess-1", DeviceID: "dev-a",
			PositionTicks: pos40m, RuntimeTicks: runtime60m, EventType: EventProgress, OccurredAt: t0.Add(2 * time.Minute),
		},
		{
			UserID: userA.ID, GatewayItemID: mov1.ID, SessionID: "sess-1", DeviceID: "dev-a",
			PositionTicks: pos15m, RuntimeTicks: runtime60m, EventType: EventProgress, OccurredAt: t0.Add(3 * time.Minute),
		},
		{
			UserID: userA.ID, GatewayItemID: mov1.ID, SessionID: "sess-1", DeviceID: "dev-a",
			PositionTicks: pos15m, RuntimeTicks: runtime60m, EventType: EventStopped, OccurredAt: t0.Add(4 * time.Minute),
		},
	} {
		if _, err := svc.RecordPlaybackEvent(ctx, ev); err != nil {
			t.Fatalf("backward seek event (%s): %v", ev.EventType, err)
		}
	}
	st, err = svc.GetState(ctx, userA.ID, mov1.ID)
	if err != nil {
		t.Fatalf("GetState after backward seek: %v", err)
	}
	if st.PositionTicks != pos15m || st.Played || st.PlayCount != 0 {
		t.Fatalf("backward seek must preserve 15m (%d), got pos=%d played=%v count=%d", pos15m, st.PositionTicks, st.Played, st.PlayCount)
	}

	// 4. Same-session completion dedup: Progress 91%, Progress 95%, Stopped 98% with SAME SessionID -> PlayCount == 1!
	for _, step := range []struct {
		pct  int64
		kind string
		at   time.Time
	}{
		{91, EventProgress, t0.Add(10 * time.Minute)},
		{95, EventProgress, t0.Add(11 * time.Minute)},
		{98, EventStopped, t0.Add(12 * time.Minute)},
	} {
		pos := (runtime60m / 100) * step.pct
		st, err = svc.RecordPlaybackEvent(ctx, PlaybackEvent{
			UserID:        userA.ID,
			GatewayItemID: mov1.ID,
			SessionID:     "sess-2",
			DeviceID:      "dev-a",
			PositionTicks: pos,
			RuntimeTicks:  runtime60m,
			EventType:     step.kind,
			OccurredAt:    step.at,
		})
		if err != nil {
			t.Fatalf("completion event %d%%: %v", step.pct, err)
		}
	}
	if !st.Played || st.PositionTicks != 0 || st.PlayCount != 1 {
		t.Fatalf("expected Played=true, PositionTicks=0, PlayCount=1; got %+v", st)
	}
	res, err = svc.ListResume(ctx, userA.ID, ResumeQuery{})
	if err != nil {
		t.Fatalf("ListResume after completion: %v", err)
	}
	if ids := extractItemIDs(t, res); len(ids) != 0 {
		t.Fatalf("completed item must drop out of ListResume, got %v", ids)
	}

	// 5. Duplicate Stopped with SAME SessionID -> PlayCount stays 1.
	st, err = svc.RecordPlaybackEvent(ctx, PlaybackEvent{
		UserID:        userA.ID,
		GatewayItemID: mov1.ID,
		SessionID:     "sess-2",
		DeviceID:      "dev-a",
		PositionTicks: (runtime60m / 100) * 99,
		RuntimeTicks:  runtime60m,
		EventType:     EventStopped,
		OccurredAt:    t0.Add(12*time.Minute + 2*time.Second),
	})
	if err != nil {
		t.Fatalf("duplicate Stopped: %v", err)
	}
	if !st.Played || st.PositionTicks != 0 || st.PlayCount != 1 {
		t.Fatalf("duplicate Stopped must keep PlayCount=1, got %+v", st)
	}

	// 6. New rewatch in a NEW SessionID:
	//    - EventPlaying at 0 does NOT wipe Played=true
	//    - EventProgress at 600s sets Played=false, PositionTicks=600s
	//    - Reaching 95% increments PlayCount to 2!
	st, err = svc.RecordPlaybackEvent(ctx, PlaybackEvent{
		UserID:        userA.ID,
		GatewayItemID: mov1.ID,
		SessionID:     "sess-3",
		DeviceID:      "dev-a",
		PositionTicks: 0,
		RuntimeTicks:  runtime60m,
		EventType:     EventPlaying,
		OccurredAt:    t0.Add(20 * time.Minute),
	})
	if err != nil {
		t.Fatalf("rewatch EventPlaying(0): %v", err)
	}
	if !st.Played || st.PlayCount != 1 {
		t.Fatalf("EventPlaying(0) must NOT wipe Played=true, got %+v", st)
	}

	pos600s := int64(600) * TicksPerSecond
	st, err = svc.RecordPlaybackEvent(ctx, PlaybackEvent{
		UserID:        userA.ID,
		GatewayItemID: mov1.ID,
		SessionID:     "sess-3",
		DeviceID:      "dev-a",
		PositionTicks: pos600s,
		RuntimeTicks:  runtime60m,
		EventType:     EventProgress,
		OccurredAt:    t0.Add(25 * time.Minute),
	})
	if err != nil {
		t.Fatalf("rewatch EventProgress(600s): %v", err)
	}
	if st.Played || st.PositionTicks != pos600s || st.PlayCount != 1 {
		t.Fatalf("rewatch EventProgress(600s) expected Played=false, pos=%d, count=1; got %+v", pos600s, st)
	}

	st, err = svc.RecordPlaybackEvent(ctx, PlaybackEvent{
		UserID:        userA.ID,
		GatewayItemID: mov1.ID,
		SessionID:     "sess-3",
		DeviceID:      "dev-a",
		PositionTicks: (runtime60m / 100) * 95,
		RuntimeTicks:  runtime60m,
		EventType:     EventProgress,
		OccurredAt:    t0.Add(55 * time.Minute),
	})
	if err != nil {
		t.Fatalf("rewatch completion 95%%: %v", err)
	}
	if !st.Played || st.PositionTicks != 0 || st.PlayCount != 2 {
		t.Fatalf("rewatch completion expected Played=true, pos=0, PlayCount=2; got %+v", st)
	}

	// 7. Out-of-order / multi-device conflict:
	//    Device B sends progress at T0 + 10s (25m), then Device A sends stale delayed heartbeat at T0 + 5s (10m)
	//    -> stale event MUST be ignored, keeping 25m and Device B!
	pos25m := int64(25*60) * TicksPerSecond
	pos10m := int64(10*60) * TicksPerSecond
	if _, err := svc.RecordPlaybackEvent(ctx, PlaybackEvent{
		UserID:        userA.ID,
		GatewayItemID: mov2.ID,
		SessionID:     "sess-dev-b",
		DeviceID:      "device-B",
		PositionTicks: pos25m,
		RuntimeTicks:  runtime60m,
		EventType:     EventProgress,
		OccurredAt:    t0.Add(10 * time.Second),
	}); err != nil {
		t.Fatalf("Device B progress: %v", err)
	}
	st, err = svc.RecordPlaybackEvent(ctx, PlaybackEvent{
		UserID:        userA.ID,
		GatewayItemID: mov2.ID,
		SessionID:     "sess-dev-a",
		DeviceID:      "device-A",
		PositionTicks: pos10m,
		RuntimeTicks:  runtime60m,
		EventType:     EventProgress,
		OccurredAt:    t0.Add(5 * time.Second),
	})
	if err != nil {
		t.Fatalf("Device A stale heartbeat: %v", err)
	}
	if st.PositionTicks != pos25m || st.LastDeviceID != "device-B" || st.LastSessionID != "sess-dev-b" {
		t.Fatalf("stale event overwrote newer device state: got pos=%d device=%q session=%q, want pos=%d device=device-B",
			st.PositionTicks, st.LastDeviceID, st.LastSessionID, pos25m)
	}
	// Reload from DB to verify persistence matches.
	persisted, err := svc.GetState(ctx, userA.ID, mov2.ID)
	if err != nil {
		t.Fatalf("GetState(mov2): %v", err)
	}
	if persisted.PositionTicks != pos25m || persisted.LastDeviceID != "device-B" {
		t.Fatalf("persisted state mismatch after stale event: %+v", persisted)
	}
}

// 4. Cross-Source Version Compatibility
func TestCrossSourceVersionResumeCompatibility(t *testing.T) {
	ctx := context.Background()
	store, svc := newTestUserStateEnv(t, Config{})

	userA := seedTestUser(t, store, "compat-alice")
	rt120m := int64(120*60) * TicksPerSecond
	rt121m := int64(121*60) * TicksPerSecond
	rt150m := int64(150*60) * TicksPerSecond
	pos45m := int64(45*60) * TicksPerSecond

	// Direct helper checks.
	if !IsVersionResumeCompatible(rt120m, "Theatrical", rt121m, "Theatrical") {
		t.Fatal("same cut with 1m runtime diff must be compatible")
	}
	if !IsVersionResumeCompatible(rt120m, "", rt121m, "standard") {
		t.Fatal("standard/empty edition with 1m diff must be compatible")
	}
	if IsVersionResumeCompatible(rt120m, "Theatrical", rt121m, "Director's Cut") {
		t.Fatal("distinct EditionTag must be incompatible")
	}
	if IsVersionResumeCompatible(rt120m, "", rt150m, "") {
		t.Fatal("120m vs 150m (>10% AND >5m) must be incompatible")
	}
	// Boundary: >5m diff (10m) on a 210m movie is 4.76% <= 10%, so remains compatible.
	if !IsVersionResumeCompatible(int64(200*60)*TicksPerSecond, "", int64(210*60)*TicksPerSecond, "") {
		t.Fatal("200m vs 210m (4.76% <= 10%) should remain compatible")
	}

	movEdition := seedTestVirtualItem(t, store, storage.VirtualItem{
		ID:           "compat-mov-ed",
		ItemType:     "Movie",
		Title:        "Blade Runner",
		RuntimeTicks: rt120m,
		EditionTag:   "Theatrical",
	})
	movRuntime := seedTestVirtualItem(t, store, storage.VirtualItem{
		ID:           "compat-mov-rt",
		ItemType:     "Movie",
		Title:        "Kingdom of Heaven",
		RuntimeTicks: rt120m,
	})

	baseTime := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)

	// Record one completed watch (PlayCount=1), then start a rewatch paused at 45m, and mark Favorite=true.
	for _, item := range []struct {
		id      string
		edition string
	}{
		{movEdition.ID, "Theatrical"},
		{movRuntime.ID, ""},
	} {
		if _, err := svc.SetFavorite(ctx, userA.ID, item.id, true); err != nil {
			t.Fatalf("SetFavorite(%s): %v", item.id, err)
		}
		if _, err := svc.RecordPlaybackEvent(ctx, PlaybackEvent{
			UserID: userA.ID, GatewayItemID: item.id, SessionID: "done-" + item.id,
			EditionTag: item.edition, PositionTicks: (rt120m / 100) * 95, RuntimeTicks: rt120m,
			EventType: EventStopped, OccurredAt: baseTime,
		}); err != nil {
			t.Fatalf("complete watch(%s): %v", item.id, err)
		}
		if _, err := svc.RecordPlaybackEvent(ctx, PlaybackEvent{
			UserID: userA.ID, GatewayItemID: item.id, SessionID: "rewatch-" + item.id,
			EditionTag: item.edition, PositionTicks: pos45m, RuntimeTicks: rt120m,
			EventType: EventProgress, OccurredAt: baseTime.Add(10 * time.Minute),
		}); err != nil {
			t.Fatalf("rewatch progress(%s): %v", item.id, err)
		}
	}

	// Case A: Same cut (4K vs 1080p remux, runtime diff 1m) -> resumes at exact 45m ticks.
	dtoSameCut := map[string]any{
		"Id":           movEdition.ID,
		"Type":         "Movie",
		"Name":         "Blade Runner",
		"RunTimeTicks": rt121m,
		"EditionTag":   "Theatrical",
	}
	if err := svc.OverlayItem(ctx, userA.ID, dtoSameCut); err != nil {
		t.Fatalf("OverlayItem same cut: %v", err)
	}
	udSame := dtoSameCut["UserData"].(map[string]any)
	if got := overlayInt64Val(udSame["PlaybackPositionTicks"]); got != pos45m {
		t.Fatalf("same cut expected resume=%d, got %d", pos45m, got)
	}
	if fav, _ := udSame["IsFavorite"].(bool); !fav || overlayInt64Val(udSame["PlayCount"]) != 1 {
		t.Fatalf("same cut lost favorite/playcount: %+v", udSame)
	}

	// Case B: Distinct EditionTag (Director's Cut vs Theatrical) -> PlaybackPositionTicks=0,
	// while IsFavorite / Played / PlayCount are preserved!
	dtoDiffEd := map[string]any{
		"Id":           movEdition.ID,
		"Type":         "Movie",
		"Name":         "Blade Runner",
		"RunTimeTicks": rt121m,
		"EditionTag":   "Director's Cut",
	}
	if err := svc.OverlayItem(ctx, userA.ID, dtoDiffEd); err != nil {
		t.Fatalf("OverlayItem distinct edition: %v", err)
	}
	udDiffEd := dtoDiffEd["UserData"].(map[string]any)
	if got := overlayInt64Val(udDiffEd["PlaybackPositionTicks"]); got != 0 {
		t.Fatalf("distinct edition must guard PlaybackPositionTicks to 0, got %d", got)
	}
	if fav, _ := udDiffEd["IsFavorite"].(bool); !fav {
		t.Fatalf("distinct edition must preserve IsFavorite=true")
	}
	if played, _ := udDiffEd["Played"].(bool); played {
		t.Fatalf("distinct edition must preserve Played=false")
	}
	if pc := overlayInt64Val(udDiffEd["PlayCount"]); pc != 1 {
		t.Fatalf("distinct edition must preserve PlayCount=1, got %d", pc)
	}

	// Also verify OverlayOptions override for distinct edition.
	dtoOptEd := map[string]any{
		"Id":           movEdition.ID,
		"Type":         "Movie",
		"Name":         "Blade Runner",
		"RunTimeTicks": rt120m,
	}
	if err := svc.OverlayItem(ctx, userA.ID, dtoOptEd, OverlayOptions{TargetEditionTag: "Director's Cut"}); err != nil {
		t.Fatalf("OverlayItem with OverlayOptions edition: %v", err)
	}
	if got := overlayInt64Val(dtoOptEd["UserData"].(map[string]any)["PlaybackPositionTicks"]); got != 0 {
		t.Fatalf("OverlayOptions distinct edition must guard resume ticks to 0, got %d", got)
	}

	// Case C: Large runtime divergence (120m vs 150m, >10% AND >5m) -> guards resume ticks to 0, preserving IsFavorite/PlayCount.
	dtoDiffRT := map[string]any{
		"Id":           movRuntime.ID,
		"Type":         "Movie",
		"Name":         "Kingdom of Heaven",
		"RunTimeTicks": rt150m,
	}
	if err := svc.OverlayItem(ctx, userA.ID, dtoDiffRT); err != nil {
		t.Fatalf("OverlayItem large runtime divergence: %v", err)
	}
	udDiffRT := dtoDiffRT["UserData"].(map[string]any)
	if got := overlayInt64Val(udDiffRT["PlaybackPositionTicks"]); got != 0 {
		t.Fatalf("120m vs 150m must guard PlaybackPositionTicks to 0, got %d", got)
	}
	if fav, _ := udDiffRT["IsFavorite"].(bool); !fav || overlayInt64Val(udDiffRT["PlayCount"]) != 1 {
		t.Fatalf("large runtime divergence must preserve IsFavorite/PlayCount: %+v", udDiffRT)
	}
}

// 5. Local NextUp Comprehensive Edge Cases
func TestNextUpComprehensiveEdgeCases(t *testing.T) {
	ctx := context.Background()
	store, svc := newTestUserStateEnv(t, Config{
		MinResumeSeconds:       30,
		PlayedThresholdPercent: 90,
	})

	userA := seedTestUser(t, store, "nextup-alice")
	userB := seedTestUser(t, store, "nextup-bob")
	epRT := int64(45*60) * TicksPerSecond

	makeEpisodeDTO := func(ep storage.VirtualItem, extra map[string]any) map[string]any {
		dto := map[string]any{
			"Id":                ep.ID,
			"Type":              "Episode",
			"Name":              ep.Title,
			"SeriesId":          ep.SeriesVirtualID,
			"SeasonId":          ep.SeasonVirtualID,
			"ParentIndexNumber": ep.SeasonNumber,
			"IndexNumber":       ep.EpisodeNumber,
			"RunTimeTicks":      ep.RuntimeTicks,
			// Inject dirty upstream UserData to prove NextUp strips & overlays local state.
			"UserData": map[string]any{
				"Played":                true,
				"IsFavorite":            true,
				"PlaybackPositionTicks": int64(999999999),
			},
		}
		for k, v := range extra {
			dto[k] = v
		}
		return dto
	}

	seedSeriesEpisodes := func(prefix string, specs []struct {
		season int
		ep     int
		rt     int64
	}) (storage.VirtualItem, map[string]storage.VirtualItem) {
		ser := seedTestVirtualItem(t, store, storage.VirtualItem{
			ID:       prefix + "-series",
			ItemType: "Series",
			Title:    "Series " + prefix,
		})
		seasons := make(map[int]string)
		eps := make(map[string]storage.VirtualItem, len(specs))
		for _, sp := range specs {
			seasonID, ok := seasons[sp.season]
			if !ok {
				sItem := seedTestVirtualItem(t, store, storage.VirtualItem{
					ID:              fmt.Sprintf("%s-s%02d", prefix, sp.season),
					ItemType:        "Season",
					Title:           fmt.Sprintf("Season %d", sp.season),
					SeriesVirtualID: ser.ID,
					ParentVirtualID: ser.ID,
					SeasonNumber:    sp.season,
				})
				seasonID = sItem.ID
				seasons[sp.season] = seasonID
			}
			key := fmt.Sprintf("S%02dE%02d", sp.season, sp.ep)
			rt := sp.rt
			if rt < 0 {
				rt = epRT
			}
			vi := seedTestVirtualItem(t, store, storage.VirtualItem{
				ID:              fmt.Sprintf("%s-%s", prefix, strings.ToLower(key)),
				ItemType:        "Episode",
				Title:           fmt.Sprintf("%s %s", prefix, key),
				RuntimeTicks:    rt,
				ParentVirtualID: seasonID,
				SeriesVirtualID: ser.ID,
				SeasonVirtualID: seasonID,
				SeasonNumber:    sp.season,
				EpisodeNumber:   sp.ep,
			})
			eps[key] = vi
		}
		return ser, eps
	}

	markEpProgress := func(uid, epID string, posTicks int64, at time.Time) {
		if _, err := svc.RecordPlaybackEvent(ctx, PlaybackEvent{
			UserID: uid, GatewayItemID: epID, SessionID: "s-" + epID + "-" + uid,
			PositionTicks: posTicks, RuntimeTicks: epRT, EventType: EventProgress, OccurredAt: at,
		}); err != nil {
			t.Fatalf("markEpProgress(%s, %s): %v", uid, epID, err)
		}
	}
	markEpDone := func(uid, epID string, at time.Time) {
		if _, err := svc.RecordPlaybackEvent(ctx, PlaybackEvent{
			UserID: uid, GatewayItemID: epID, SessionID: "done-" + epID + "-" + uid,
			PositionTicks: (epRT / 100) * 96, RuntimeTicks: epRT, EventType: EventStopped, OccurredAt: at,
		}); err != nil {
			t.Fatalf("markEpDone(%s, %s): %v", uid, epID, err)
		}
	}

	tBase := time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC)

	// Sub-scenario 1: Unfinished current episode (>= 30s) & brief start (< 30s)
	t.Run("UnfinishedAndBriefStart", func(t *testing.T) {
		ser, eps := seedSeriesEpisodes("nu1", []struct {
			season int
			ep     int
			rt     int64
		}{
			{1, 1, -1}, {1, 2, -1}, {1, 3, -1},
		})
		fetcher := func(_ context.Context, _, _ string) ([]map[string]any, error) {
			return []map[string]any{
				makeEpisodeDTO(eps["S01E01"], nil),
				makeEpisodeDTO(eps["S01E02"], nil),
				makeEpisodeDTO(eps["S01E03"], nil),
			}, nil
		}

		// Started briefly (< 30s): 15s -> NOT in Resume, returned directly even in global NextUp!
		uBrief := seedTestUser(t, store, "nu-brief")
		markEpProgress(uBrief.ID, eps["S01E01"].ID, 15*TicksPerSecond, tBase)

		resBrief, err := svc.ListNextUp(ctx, uBrief.ID, NextUpQuery{FetchSeriesEpisodes: fetcher})
		if err != nil {
			t.Fatalf("ListNextUp(brief): %v", err)
		}
		if ids := extractItemIDs(t, resBrief); len(ids) != 1 || ids[0] != eps["S01E01"].ID {
			t.Fatalf("briefly started ep (<30s) must return itself in global NextUp, got %v", ids)
		}

		// Unfinished >= 30s (600s):
		uMid := seedTestUser(t, store, "nu-mid")
		pos600s := int64(600) * TicksPerSecond
		markEpProgress(uMid.ID, eps["S01E01"].ID, pos600s, tBase)

		// Global NextUp (default EnableResumable == nil): NOT duplicated (already in Resume) and NEVER skips to E02!
		resGlobal, err := svc.ListNextUp(ctx, uMid.ID, NextUpQuery{FetchSeriesEpisodes: fetcher})
		if err != nil {
			t.Fatalf("ListNextUp(global unfinished): %v", err)
		}
		if ids := extractItemIDs(t, resGlobal); len(ids) != 0 {
			t.Fatalf("global NextUp must NOT duplicate resumable ep or skip to E02, got %v", ids)
		}

		// EnableResumable=true -> returns S01E01 itself with its resume ticks!
		resEnableRes, err := svc.ListNextUp(ctx, uMid.ID, NextUpQuery{
			EnableResumable:     boolPtr(true),
			FetchSeriesEpisodes: fetcher,
		})
		if err != nil {
			t.Fatalf("ListNextUp(EnableResumable=true): %v", err)
		}
		if ids := extractItemIDs(t, resEnableRes); len(ids) != 1 || ids[0] != eps["S01E01"].ID {
			t.Fatalf("EnableResumable=true must return current unfinished S01E01, got %v", ids)
		}
		ud := resEnableRes["Items"].([]any)[0].(map[string]any)["UserData"].(map[string]any)
		if got := overlayInt64Val(ud["PlaybackPositionTicks"]); got != pos600s {
			t.Fatalf("expected resume ticks %d on NextUp item, got %d", pos600s, got)
		}

		// SeriesID != "" (EnableResumable == nil) -> returns S01E01 itself with its resume ticks!
		resSeriesScoped, err := svc.ListNextUp(ctx, uMid.ID, NextUpQuery{
			SeriesID:            ser.ID,
			FetchSeriesEpisodes: fetcher,
		})
		if err != nil {
			t.Fatalf("ListNextUp(SeriesID): %v", err)
		}
		if ids := extractItemIDs(t, resSeriesScoped); len(ids) != 1 || ids[0] != eps["S01E01"].ID {
			t.Fatalf("SeriesID-scoped NextUp must return current unfinished S01E01, got %v", ids)
		}
		udSeries := resSeriesScoped["Items"].([]any)[0].(map[string]any)["UserData"].(map[string]any)
		if got := overlayInt64Val(udSeries["PlaybackPositionTicks"]); got != pos600s {
			t.Fatalf("SeriesID-scoped NextUp expected ticks=%d, got %d", pos600s, got)
		}
	})

	// Sub-scenario 2: Completed advancement, cross-season boundary, finished series, and multi-user isolation
	t.Run("SeasonAdvanceFinishedAndMultiUserIsolation", func(t *testing.T) {
		ser, eps := seedSeriesEpisodes("nu2", []struct {
			season int
			ep     int
			rt     int64
		}{
			{1, 1, -1}, {1, 2, -1}, {1, 3, -1},
			{2, 1, -1}, {2, 2, -1},
		})
		var fetchCalls atomic.Int32
		fetcher := func(_ context.Context, _, _ string) ([]map[string]any, error) {
			fetchCalls.Add(1)
			return []map[string]any{
				makeEpisodeDTO(eps["S01E01"], nil),
				makeEpisodeDTO(eps["S01E02"], nil),
				makeEpisodeDTO(eps["S01E03"], nil),
				makeEpisodeDTO(eps["S02E01"], nil),
				makeEpisodeDTO(eps["S02E02"], nil),
			}, nil
		}

		// User A finishes S01E01 -> advances to S01E02.
		markEpDone(userA.ID, eps["S01E01"].ID, tBase)
		// User B finishes S01E03 (end of Season 1) -> advances to S02E01!
		markEpDone(userB.ID, eps["S01E03"].ID, tBase)

		resA, err := svc.ListNextUp(ctx, userA.ID, NextUpQuery{SeriesID: ser.ID, FetchSeriesEpisodes: fetcher})
		if err != nil {
			t.Fatalf("ListNextUp(A): %v", err)
		}
		if ids := extractItemIDs(t, resA); len(ids) != 1 || ids[0] != eps["S01E02"].ID {
			t.Fatalf("User A expected S01E02, got %v", ids)
		}
		// Verify User A's result has clean UserData (dirty upstream Played=true stripped!).
		if played, _ := resA["Items"].([]any)[0].(map[string]any)["UserData"].(map[string]any)["Played"].(bool); played {
			t.Fatalf("NextUp leaked upstream Played=true onto S01E02")
		}

		// User B calls NextUp on the SAME series (hits structural cache warmed by User A!).
		resB, err := svc.ListNextUp(ctx, userB.ID, NextUpQuery{SeriesID: ser.ID, FetchSeriesEpisodes: fetcher})
		if err != nil {
			t.Fatalf("ListNextUp(B): %v", err)
		}
		if ids := extractItemIDs(t, resB); len(ids) != 1 || ids[0] != eps["S02E01"].ID {
			t.Fatalf("User B expected S02E01 (end of S1 -> S2E1), got %v", ids)
		}
		if fetchCalls.Load() != 1 {
			t.Fatalf("expected 1 cached structural series fetch across users, got %d", fetchCalls.Load())
		}

		// Finish series for User B (complete final episode S02E02) -> returns empty!
		markEpDone(userB.ID, eps["S02E02"].ID, tBase.Add(1*time.Hour))
		resDone, err := svc.ListNextUp(ctx, userB.ID, NextUpQuery{SeriesID: ser.ID, FetchSeriesEpisodes: fetcher})
		if err != nil {
			t.Fatalf("ListNextUp(finished): %v", err)
		}
		if ids := extractItemIDs(t, resDone); len(ids) != 0 {
			t.Fatalf("finished series must return empty NextUp, got %v", ids)
		}
	})

	// Sub-scenario 3: Sparse numbering (S01E01, S01E03, S01E05)
	t.Run("SparseNumbering", func(t *testing.T) {
		u := seedTestUser(t, store, "nu-sparse")
		ser, eps := seedSeriesEpisodes("nu-sparse", []struct {
			season int
			ep     int
			rt     int64
		}{
			{1, 1, -1}, {1, 3, -1}, {1, 5, -1},
		})
		fetcher := func(_ context.Context, _, _ string) ([]map[string]any, error) {
			return []map[string]any{
				makeEpisodeDTO(eps["S01E01"], nil),
				makeEpisodeDTO(eps["S01E03"], nil),
				makeEpisodeDTO(eps["S01E05"], nil),
			}, nil
		}
		markEpDone(u.ID, eps["S01E01"].ID, tBase)
		res, err := svc.ListNextUp(ctx, u.ID, NextUpQuery{SeriesID: ser.ID, FetchSeriesEpisodes: fetcher})
		if err != nil {
			t.Fatalf("ListNextUp(sparse): %v", err)
		}
		if ids := extractItemIDs(t, res); len(ids) != 1 || ids[0] != eps["S01E03"].ID {
			t.Fatalf("sparse series after E01 expected E03, got %v", ids)
		}
	})

	// Sub-scenario 4: Specials (Season 0) isolation & progression
	t.Run("SpecialsSeason0", func(t *testing.T) {
		uReg := seedTestUser(t, store, "nu-spec-reg")
		uSpec := seedTestUser(t, store, "nu-spec-s0")
		ser, eps := seedSeriesEpisodes("nu-spec", []struct {
			season int
			ep     int
			rt     int64
		}{
			{0, 1, -1}, {0, 2, -1},
			{1, 1, -1}, {1, 2, -1},
		})
		fetcher := func(_ context.Context, _, _ string) ([]map[string]any, error) {
			return []map[string]any{
				makeEpisodeDTO(eps["S00E01"], nil),
				makeEpisodeDTO(eps["S00E02"], nil),
				makeEpisodeDTO(eps["S01E01"], nil),
				makeEpisodeDTO(eps["S01E02"], nil),
			}, nil
		}

		// Watching S01E01 must advance to S01E02, NEVER jump into S00E01!
		markEpDone(uReg.ID, eps["S01E01"].ID, tBase)
		resReg, err := svc.ListNextUp(ctx, uReg.ID, NextUpQuery{SeriesID: ser.ID, FetchSeriesEpisodes: fetcher})
		if err != nil {
			t.Fatalf("ListNextUp(S01E01): %v", err)
		}
		if ids := extractItemIDs(t, resReg); len(ids) != 1 || ids[0] != eps["S01E02"].ID {
			t.Fatalf("watching S01E01 must advance to S01E02 (not Specials), got %v", ids)
		}

		// Watching S00E01 advances to S00E02.
		markEpDone(uSpec.ID, eps["S00E01"].ID, tBase)
		resS0, err := svc.ListNextUp(ctx, uSpec.ID, NextUpQuery{SeriesID: ser.ID, FetchSeriesEpisodes: fetcher})
		if err != nil {
			t.Fatalf("ListNextUp(S00E01): %v", err)
		}
		if ids := extractItemIDs(t, resS0); len(ids) != 1 || ids[0] != eps["S00E02"].ID {
			t.Fatalf("watching S00E01 expected S00E02, got %v", ids)
		}

		// Watching last special S00E02 falls back cleanly to S01E01.
		markEpDone(uSpec.ID, eps["S00E02"].ID, tBase.Add(1*time.Hour))
		resS0Fallback, err := svc.ListNextUp(ctx, uSpec.ID, NextUpQuery{SeriesID: ser.ID, FetchSeriesEpisodes: fetcher})
		if err != nil {
			t.Fatalf("ListNextUp(S00E02 fallback): %v", err)
		}
		if ids := extractItemIDs(t, resS0Fallback); len(ids) != 1 || ids[0] != eps["S01E01"].ID {
			t.Fatalf("after final special S00E02 expected clean fallback to S01E01, got %v", ids)
		}
	})

	// Sub-scenario 5: Skipped episodes (watched E01, skipped E02, watched E05 -> recommends E06)
	t.Run("SkippedEpisodes", func(t *testing.T) {
		u := seedTestUser(t, store, "nu-skip")
		ser, eps := seedSeriesEpisodes("nu-skip", []struct {
			season int
			ep     int
			rt     int64
		}{
			{1, 1, -1}, {1, 2, -1}, {1, 3, -1}, {1, 4, -1}, {1, 5, -1}, {1, 6, -1},
		})
		fetcher := func(_ context.Context, _, _ string) ([]map[string]any, error) {
			return []map[string]any{
				makeEpisodeDTO(eps["S01E01"], nil),
				makeEpisodeDTO(eps["S01E02"], nil),
				makeEpisodeDTO(eps["S01E03"], nil),
				makeEpisodeDTO(eps["S01E04"], nil),
				makeEpisodeDTO(eps["S01E05"], nil),
				makeEpisodeDTO(eps["S01E06"], nil),
			}, nil
		}
		markEpDone(u.ID, eps["S01E01"].ID, tBase)
		markEpDone(u.ID, eps["S01E05"].ID, tBase.Add(1*time.Hour))
		res, err := svc.ListNextUp(ctx, u.ID, NextUpQuery{SeriesID: ser.ID, FetchSeriesEpisodes: fetcher})
		if err != nil {
			t.Fatalf("ListNextUp(skipped): %v", err)
		}
		if ids := extractItemIDs(t, res); len(ids) != 1 || ids[0] != eps["S01E06"].ID {
			t.Fatalf("after watching E01 and E05 expected E06 (not E02), got %v", ids)
		}
	})

	// Sub-scenario 6: Multi-version duplicate episode (S01E02 4K + 1080p) -> deduplicated, never loops onto itself
	t.Run("MultiVersionDuplicateEpisode", func(t *testing.T) {
		u := seedTestUser(t, store, "nu-multiver")
		ser, eps := seedSeriesEpisodes("nu-mv", []struct {
			season int
			ep     int
			rt     int64
		}{
			{1, 1, -1}, {1, 2, -1}, {1, 3, -1},
		})
		epS1E2Dup := seedTestVirtualItem(t, store, storage.VirtualItem{
			ID:              "nu-mv-s01e02-1080p",
			ItemType:        "Episode",
			Title:           "nu-mv S01E02 (1080p)",
			RuntimeTicks:    epRT,
			ParentVirtualID: eps["S01E02"].SeasonVirtualID,
			SeriesVirtualID: ser.ID,
			SeasonVirtualID: eps["S01E02"].SeasonVirtualID,
			SeasonNumber:    1,
			EpisodeNumber:   2,
		})
		fetcher := func(_ context.Context, _, _ string) ([]map[string]any, error) {
			return []map[string]any{
				makeEpisodeDTO(eps["S01E01"], nil),
				makeEpisodeDTO(eps["S01E02"], map[string]any{"Name": "S01E02 4K"}),
				makeEpisodeDTO(epS1E2Dup, map[string]any{"Name": "S01E02 1080p"}),
				makeEpisodeDTO(eps["S01E03"], nil),
			}, nil
		}

		// Complete S01E02 (4K) -> must deduplicate (1, 2) and advance to S01E03, NEVER loop onto S01E02 (1080p)!
		markEpDone(u.ID, eps["S01E02"].ID, tBase)
		res, err := svc.ListNextUp(ctx, u.ID, NextUpQuery{SeriesID: ser.ID, FetchSeriesEpisodes: fetcher})
		if err != nil {
			t.Fatalf("ListNextUp(multi-version): %v", err)
		}
		if ids := extractItemIDs(t, res); len(ids) != 1 || ids[0] != eps["S01E03"].ID {
			t.Fatalf("multi-version S01E02 must advance to S01E03 (never loop), got %v", ids)
		}
	})

	// Sub-scenario 7: Unreleased / Virtual future episodes skipped
	t.Run("UnreleasedAndVirtualEpisodes", func(t *testing.T) {
		u := seedTestUser(t, store, "nu-unrel")
		ser, eps := seedSeriesEpisodes("nu-unrel", []struct {
			season int
			ep     int
			rt     int64
		}{
			{1, 1, -1},
			{1, 2, -1},
			{1, 3, 0},
		})
		futureDate := time.Now().UTC().AddDate(0, 2, 0).Format(time.RFC3339)
		fetcher := func(_ context.Context, _, _ string) ([]map[string]any, error) {
			return []map[string]any{
				makeEpisodeDTO(eps["S01E01"], nil),
				makeEpisodeDTO(eps["S01E02"], map[string]any{"LocationType": "Virtual"}),
				makeEpisodeDTO(eps["S01E03"], map[string]any{"RunTimeTicks": int64(0), "PremiereDate": futureDate}),
			}, nil
		}
		markEpDone(u.ID, eps["S01E01"].ID, tBase)
		res, err := svc.ListNextUp(ctx, u.ID, NextUpQuery{SeriesID: ser.ID, FetchSeriesEpisodes: fetcher})
		if err != nil {
			t.Fatalf("ListNextUp(unreleased): %v", err)
		}
		if ids := extractItemIDs(t, res); len(ids) != 0 {
			t.Fatalf("Virtual and future unreleased episodes must not be surfaced, got %v", ids)
		}
	})

	// Sub-scenario 8: Offline fallback to local virtual_items when FetchSeriesEpisodes fails
	t.Run("OfflineFallbackToLocalVirtualItems", func(t *testing.T) {
		u := seedTestUser(t, store, "nu-offline")
		ser, eps := seedSeriesEpisodes("nu-off", []struct {
			season int
			ep     int
			rt     int64
		}{
			{1, 1, -1}, {1, 2, -1},
		})
		svc.InvalidateSeriesEpisodesCache(ser.ID)

		markEpDone(u.ID, eps["S01E01"].ID, tBase)
		failingFetcher := func(_ context.Context, _, _ string) ([]map[string]any, error) {
			return nil, errors.New("upstream 502 bad gateway")
		}
		res, err := svc.ListNextUp(ctx, u.ID, NextUpQuery{
			SeriesID:            ser.ID,
			ServerID:            "relay-srv",
			FetchSeriesEpisodes: failingFetcher,
		})
		if err != nil {
			t.Fatalf("ListNextUp offline fallback failed: %v", err)
		}
		if ids := extractItemIDs(t, res); len(ids) != 1 || ids[0] != eps["S01E02"].ID {
			t.Fatalf("offline fallback expected S01E02 from local virtual_items, got %v", ids)
		}
		dto := res["Items"].([]any)[0].(map[string]any)
		if dto["SeriesName"] != ser.Title {
			t.Fatalf("expected SeriesName=%q from local virtual_items enrichment, got %v", ser.Title, dto["SeriesName"])
		}
	})
}

// 6. Local Favorites, Played & User-State Filters
func TestFavoritesPlayedAndLocalStateFilters(t *testing.T) {
	ctx := context.Background()
	store, svc := newTestUserStateEnv(t, Config{
		MinResumeSeconds:       30,
		PlayedThresholdPercent: 90,
	})

	userA := seedTestUser(t, store, "filter-alice")
	rt90m := int64(5400) * TicksPerSecond

	movAlpha := seedTestVirtualItem(t, store, storage.VirtualItem{
		ID:              "flt-mov-alpha",
		ItemType:        "Movie",
		Title:           "Alpha Horizon",
		OriginalTitle:   "Origin Alpha",
		SortName:        "alpha horizon",
		ProductionYear:  2022,
		CommunityRating: 7.5,
		RuntimeTicks:    rt90m,
	})
	movBeta := seedTestVirtualItem(t, store, storage.VirtualItem{
		ID:              "flt-mov-beta",
		ItemType:        "Movie",
		Title:           "Beta Cosmos",
		SortName:        "beta cosmos",
		ProductionYear:  2024,
		CommunityRating: 9.1,
		RuntimeTicks:    rt90m,
	})
	serGamma := seedTestVirtualItem(t, store, storage.VirtualItem{
		ID:              "flt-ser-gamma",
		ItemType:        "Series",
		Title:           "Gamma Chronicles",
		SortName:        "gamma chronicles",
		ProductionYear:  2021,
		CommunityRating: 8.6,
		ImageTagsJSON:   `{"Primary":"gamma-img"}`,
	})
	epGamma1 := seedTestVirtualItem(t, store, storage.VirtualItem{
		ID:              "flt-ep-gamma-1",
		ItemType:        "Episode",
		Title:           "Pilot Horizon",
		SortName:        "pilot horizon",
		ProductionYear:  2021,
		RuntimeTicks:    int64(2700) * TicksPerSecond,
		SeriesVirtualID: serGamma.ID,
		SeasonNumber:    1,
		EpisodeNumber:   1,
	})

	// 1. SetFavorite(true/false) and ListFavorites filtering, search, sorting, pagination.
	udFav, err := svc.SetFavorite(ctx, userA.ID, movAlpha.ID, true)
	if err != nil {
		t.Fatalf("SetFavorite(true): %v", err)
	}
	if fav, _ := udFav["IsFavorite"].(bool); !fav {
		t.Fatalf("expected IsFavorite=true, got %+v", udFav)
	}
	if _, err := svc.SetFavorite(ctx, userA.ID, movBeta.ID, true); err != nil {
		t.Fatalf("SetFavorite(movBeta): %v", err)
	}
	if _, err := svc.SetFavorite(ctx, userA.ID, serGamma.ID, true); err != nil {
		t.Fatalf("SetFavorite(serGamma): %v", err)
	}
	if _, err := svc.SetFavorite(ctx, userA.ID, epGamma1.ID, true); err != nil {
		t.Fatalf("SetFavorite(epGamma1): %v", err)
	}

	// Deterministic favorited timestamps for default FavoritedAt DESC check.
	baseFav := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	for i, vid := range []string{movAlpha.ID, movBeta.ID, serGamma.ID, epGamma1.ID} {
		if _, err := store.Writer().ExecContext(ctx,
			`UPDATE favorites SET created_at = ? WHERE user_id = ? AND virtual_item_id = ?`,
			baseFav.Add(time.Duration(i)*time.Minute), userA.ID, vid,
		); err != nil {
			t.Fatalf("update fav timestamp: %v", err)
		}
	}

	// ListFavorites with IncludeItemTypes=Movie, SortBy=CommunityRating DESC.
	favMovs, err := svc.ListFavorites(ctx, userA.ID, FavoritesQuery{
		IncludeItemTypes: []string{"Movie"},
		SortBy:           "CommunityRating",
		SortDescending:   true,
	})
	if err != nil {
		t.Fatalf("ListFavorites(Movie): %v", err)
	}
	if ids := extractItemIDs(t, favMovs); strings.Join(ids, ",") != movBeta.ID+","+movAlpha.ID {
		t.Fatalf("ListFavorites(Movie, CommunityRating DESC) = %v, want [%s %s]", ids, movBeta.ID, movAlpha.ID)
	}

	// ListFavorites with SearchTerm="horizon" matches movAlpha (Movie) and epGamma1 (Episode), enriching SeriesName.
	favSearch, err := svc.ListFavorites(ctx, userA.ID, FavoritesQuery{
		SearchTerm: "horizon",
		SortBy:     "SortName",
	})
	if err != nil {
		t.Fatalf("ListFavorites(SearchTerm): %v", err)
	}
	if ids := extractItemIDs(t, favSearch); strings.Join(ids, ",") != movAlpha.ID+","+epGamma1.ID {
		t.Fatalf("ListFavorites(SearchTerm=horizon) = %v, want [%s %s]", ids, movAlpha.ID, epGamma1.ID)
	}
	epDTO := favSearch["Items"].([]any)[1].(map[string]any)
	if epDTO["SeriesName"] != serGamma.Title {
		t.Fatalf("Episode favorite expected SeriesName=%q, got %v", serGamma.Title, epDTO["SeriesName"])
	}

	// ListFavorites pagination: StartIndex=1, Limit=2 on default FavoritedAt DESC ([epGamma1, serGamma, movBeta, movAlpha]).
	favPage, err := svc.ListFavorites(ctx, userA.ID, FavoritesQuery{StartIndex: 1, Limit: 2})
	if err != nil {
		t.Fatalf("ListFavorites(page): %v", err)
	}
	if favPage["TotalRecordCount"] != 4 {
		t.Fatalf("expected TotalRecordCount=4, got %v", favPage["TotalRecordCount"])
	}
	if ids := extractItemIDs(t, favPage); strings.Join(ids, ",") != serGamma.ID+","+movBeta.ID {
		t.Fatalf("ListFavorites page(1,2) = %v, want [%s %s]", ids, serGamma.ID, movBeta.ID)
	}

	// Unfavorite serGamma -> disappears from ListFavorites.
	udUnfav, err := svc.SetFavorite(ctx, userA.ID, serGamma.ID, false)
	if err != nil {
		t.Fatalf("SetFavorite(false): %v", err)
	}
	if fav, _ := udUnfav["IsFavorite"].(bool); fav {
		t.Fatalf("expected IsFavorite=false after unfavorite, got %+v", udUnfav)
	}

	// 2. SetPlayed(true) clears resume position & sets Played=true, PlayCount=1;
	//    SetPlayed(false) resets Played=false, PositionTicks=0, PlayCount=0 and omits LastPlayedDate.
	if _, err := svc.RecordPlaybackEvent(ctx, PlaybackEvent{
		UserID: userA.ID, GatewayItemID: movAlpha.ID, SessionID: "s-resume",
		PositionTicks: 900 * TicksPerSecond, RuntimeTicks: rt90m, EventType: EventProgress,
		OccurredAt: baseFav.Add(1 * time.Hour),
	}); err != nil {
		t.Fatalf("RecordPlaybackEvent(movAlpha): %v", err)
	}
	udPlayed, err := svc.SetPlayed(ctx, userA.ID, movAlpha.ID, true)
	if err != nil {
		t.Fatalf("SetPlayed(true): %v", err)
	}
	if played, _ := udPlayed["Played"].(bool); !played ||
		overlayInt64Val(udPlayed["PlaybackPositionTicks"]) != 0 ||
		overlayInt64Val(udPlayed["PlayCount"]) != 1 {
		t.Fatalf("SetPlayed(true) mismatch: %+v", udPlayed)
	}
	if _, hasDate := udPlayed["LastPlayedDate"]; !hasDate {
		t.Fatalf("SetPlayed(true) expected LastPlayedDate to be set")
	}

	udUnplayed, err := svc.SetPlayed(ctx, userA.ID, movAlpha.ID, false)
	if err != nil {
		t.Fatalf("SetPlayed(false): %v", err)
	}
	if played, _ := udUnplayed["Played"].(bool); played ||
		overlayInt64Val(udUnplayed["PlaybackPositionTicks"]) != 0 ||
		overlayInt64Val(udUnplayed["PlayCount"]) != 0 {
		t.Fatalf("SetPlayed(false) mismatch: %+v", udUnplayed)
	}
	if _, hasDate := udUnplayed["LastPlayedDate"]; hasDate {
		t.Fatalf("SetPlayed(false) MUST omit LastPlayedDate, got %+v", udUnplayed)
	}

	// 3. ParseUserStateFilters & StripUserStateFilterParams
	q1 := url.Values{
		"Filters":          {"IsFavorite,IsNotFolder"},
		"IncludeItemTypes": {"Movie"},
	}
	spec1 := ParseUserStateFilters(q1)
	if !spec1.HasAny() || spec1.IsFavorite == nil || !*spec1.IsFavorite || spec1.RequiresCatalogBacking() {
		t.Fatalf("unexpected spec1: %+v", spec1)
	}
	stripped1 := StripUserStateFilterParams(q1)
	if stripped1.Get("Filters") != "IsNotFolder" || stripped1.Get("IncludeItemTypes") != "Movie" {
		t.Fatalf("StripUserStateFilterParams(q1) = %v, want Filters=IsNotFolder", stripped1)
	}

	for _, tc := range []struct {
		name           string
		raw            url.Values
		wantBacking    bool
		wantStrippedFl string
		check          func(t *testing.T, s UserStateFilterSpec)
	}{
		{
			name:        "IsResumable",
			raw:         url.Values{"Filters": {"IsResumable"}},
			wantBacking: false,
			check: func(t *testing.T, s UserStateFilterSpec) {
				if !s.IsResumable {
					t.Fatalf("expected IsResumable=true")
				}
			},
		},
		{
			name:        "IsPlayedFilter",
			raw:         url.Values{"Filters": {"IsPlayed"}},
			wantBacking: false,
			check: func(t *testing.T, s UserStateFilterSpec) {
				if s.IsPlayed == nil || !*s.IsPlayed {
					t.Fatalf("expected IsPlayed=true")
				}
			},
		},
		{
			name:           "IsUnplayedWithNonPersonal",
			raw:            url.Values{"Filters": {"IsUnplayed,HasTrailer"}},
			wantBacking:    true,
			wantStrippedFl: "HasTrailer",
			check: func(t *testing.T, s UserStateFilterSpec) {
				if !s.IsUnplayed {
					t.Fatalf("expected IsUnplayed=true")
				}
			},
		},
		{
			name:        "IsFavoriteOrLikes",
			raw:         url.Values{"Filters": {"IsFavoriteOrLikes"}},
			wantBacking: false,
			check: func(t *testing.T, s UserStateFilterSpec) {
				if !s.IsFavoriteOrLikes {
					t.Fatalf("expected IsFavoriteOrLikes=true")
				}
			},
		},
		{
			name:        "StandaloneBooleansFalse",
			raw:         url.Values{"isFavorite": {"false"}, "isPlayed": {"false"}},
			wantBacking: true,
			check: func(t *testing.T, s UserStateFilterSpec) {
				if s.IsFavorite == nil || *s.IsFavorite || s.IsPlayed == nil || *s.IsPlayed {
					t.Fatalf("expected IsFavorite=false and IsPlayed=false, got %+v", s)
				}
			},
		},
		{
			name:        "StandaloneBooleansTrue",
			raw:         url.Values{"IsFavorite": {"true"}, "IsPlayed": {"true"}},
			wantBacking: false,
			check: func(t *testing.T, s UserStateFilterSpec) {
				if s.IsFavorite == nil || !*s.IsFavorite || s.IsPlayed == nil || !*s.IsPlayed {
					t.Fatalf("expected IsFavorite=true and IsPlayed=true, got %+v", s)
				}
			},
		},
	} {
		t.Run("Parse_"+tc.name, func(t *testing.T) {
			s := ParseUserStateFilters(tc.raw)
			if !s.HasAny() {
				t.Fatalf("expected HasAny()=true")
			}
			if s.RequiresCatalogBacking() != tc.wantBacking {
				t.Fatalf("RequiresCatalogBacking()=%v, want %v", s.RequiresCatalogBacking(), tc.wantBacking)
			}
			tc.check(t, s)
			cl := StripUserStateFilterParams(tc.raw)
			if cl.Get("IsFavorite") != "" || cl.Get("IsPlayed") != "" || cl.Get("isFavorite") != "" || cl.Get("isPlayed") != "" {
				t.Fatalf("standalone personal params not stripped: %v", cl)
			}
			if cl.Get("Filters") != tc.wantStrippedFl {
				t.Fatalf("stripped Filters=%q, want %q", cl.Get("Filters"), tc.wantStrippedFl)
			}
		})
	}

	// 4. FilterByUserState: pure-local path (FetchCatalog MUST NOT be called).
	// Setup local state:
	//   movAlpha: Favorite + Resumable (600s) + Unplayed
	//   movBeta:  Favorite + Played
	//   epGamma1: Favorite + Unplayed (not resumable)
	if _, err := svc.RecordPlaybackEvent(ctx, PlaybackEvent{
		UserID: userA.ID, GatewayItemID: movAlpha.ID, SessionID: "s-flt-alpha",
		PositionTicks: 600 * TicksPerSecond, RuntimeTicks: rt90m, EventType: EventProgress,
		OccurredAt: time.Now().UTC().Add(1 * time.Second),
	}); err != nil {
		t.Fatalf("RecordPlaybackEvent(movAlpha): %v", err)
	}
	if _, err := svc.SetPlayed(ctx, userA.ID, movBeta.ID, true); err != nil {
		t.Fatalf("SetPlayed(movBeta): %v", err)
	}

	forbidCatalog := func(_ context.Context, _ url.Values) ([]any, int, error) {
		t.Fatal("FetchCatalog MUST NOT be called for pure-local personal filters")
		return nil, 0, nil
	}

	// Pure-local: IsFavorite
	resFav, err := svc.FilterByUserState(ctx, StateFilterRequest{
		UserID: userA.ID, RawQuery: url.Values{"Filters": {"IsFavorite"}, "IncludeItemTypes": {"Movie"}, "SortBy": {"SortName"}},
		Spec: ParseUserStateFilters(url.Values{"Filters": {"IsFavorite"}}), FetchCatalog: forbidCatalog,
	})
	if err != nil {
		t.Fatalf("FilterByUserState(IsFavorite): %v", err)
	}
	if ids := extractItemIDs(t, resFav); strings.Join(ids, ",") != movAlpha.ID+","+movBeta.ID {
		t.Fatalf("IsFavorite movies = %v, want [%s %s]", ids, movAlpha.ID, movBeta.ID)
	}

	// Pure-local: IsResumable
	resResum, err := svc.FilterByUserState(ctx, StateFilterRequest{
		UserID: userA.ID, RawQuery: url.Values{"Filters": {"IsResumable"}},
		Spec: ParseUserStateFilters(url.Values{"Filters": {"IsResumable"}}), FetchCatalog: forbidCatalog,
	})
	if err != nil {
		t.Fatalf("FilterByUserState(IsResumable): %v", err)
	}
	if ids := extractItemIDs(t, resResum); strings.Join(ids, ",") != movAlpha.ID {
		t.Fatalf("IsResumable = %v, want [%s]", ids, movAlpha.ID)
	}

	// Pure-local: IsPlayed=true
	resPlayed, err := svc.FilterByUserState(ctx, StateFilterRequest{
		UserID: userA.ID, RawQuery: url.Values{"IsPlayed": {"true"}},
		Spec: ParseUserStateFilters(url.Values{"IsPlayed": {"true"}}), FetchCatalog: forbidCatalog,
	})
	if err != nil {
		t.Fatalf("FilterByUserState(IsPlayed=true): %v", err)
	}
	if ids := extractItemIDs(t, resPlayed); strings.Join(ids, ",") != movBeta.ID {
		t.Fatalf("IsPlayed=true = %v, want [%s]", ids, movBeta.ID)
	}

	// Pure-local intersection: IsFavorite + IsPlayed
	resFavPlayed, err := svc.FilterByUserState(ctx, StateFilterRequest{
		UserID: userA.ID, RawQuery: url.Values{"Filters": {"IsFavorite,IsPlayed"}},
		Spec: ParseUserStateFilters(url.Values{"Filters": {"IsFavorite,IsPlayed"}}), FetchCatalog: forbidCatalog,
	})
	if err != nil {
		t.Fatalf("FilterByUserState(IsFavorite+IsPlayed): %v", err)
	}
	if ids := extractItemIDs(t, resFavPlayed); strings.Join(ids, ",") != movBeta.ID {
		t.Fatalf("IsFavorite+IsPlayed = %v, want [%s]", ids, movBeta.ID)
	}

	// 5. FilterByUserState: hybrid catalog + local exclusion (IsUnplayed and IsPlayed=false) with bounded paging!
	// Build a 600-item catalog where the first 250 items are marked locally Played=true so we exercise
	// bounded multi-page scanning without ever scanning all 600 items!
	const catalogSize = 600
	catalog := make([]map[string]any, catalogSize)
	for i := 0; i < catalogSize; i++ {
		id := fmt.Sprintf("cat-mov-%04d", i)
		catalog[i] = dirtyUpstreamItemDTO(id, "Movie", fmt.Sprintf("Catalog Movie %04d", i), rt90m, 7.0)
	}
	// Mark items 0..9 as played locally (first page test) and verify exact exclusion.
	for i := 0; i < 10; i++ {
		vi := seedTestVirtualItem(t, store, storage.VirtualItem{
			ID:           fmt.Sprintf("cat-mov-%04d", i),
			ItemType:     "Movie",
			Title:        fmt.Sprintf("Catalog Movie %04d", i),
			RuntimeTicks: rt90m,
		})
		if _, err := svc.SetPlayed(ctx, userA.ID, vi.ID, true); err != nil {
			t.Fatalf("SetPlayed(%s): %v", vi.ID, err)
		}
	}

	var catalogPagesFetched int
	var catalogItemsFetched int
	mockCatalog := func(_ context.Context, cleanedQ url.Values) ([]any, int, error) {
		catalogPagesFetched++
		// Verify personal-state params were stripped while non-personal Filters=IsNotFolder remained!
		if cleanedQ.Get("IsPlayed") != "" || cleanedQ.Get("IsFavorite") != "" {
			t.Fatalf("personal params leaked to FetchCatalog: %v", cleanedQ)
		}
		if fl := strings.ToLower(cleanedQ.Get("Filters")); strings.Contains(fl, "unplayed") || strings.Contains(fl, "played") {
			t.Fatalf("personal filter token leaked to FetchCatalog: %v", cleanedQ)
		}
		if cleanedQ.Get("Filters") != "IsNotFolder" {
			t.Fatalf("non-personal filter token lost: got %q, want IsNotFolder", cleanedQ.Get("Filters"))
		}
		start, _ := resumeQueryInt(cleanedQ, "StartIndex")
		limit, _ := resumeQueryInt(cleanedQ, "Limit")
		if limit <= 0 {
			limit = 50
		}
		if start >= len(catalog) {
			return []any{}, len(catalog), nil
		}
		end := start + limit
		if end > len(catalog) {
			end = len(catalog)
		}
		out := make([]any, 0, end-start)
		for i := start; i < end; i++ {
			out = append(out, cloneEpisodeMap(catalog[i]))
		}
		catalogItemsFetched += len(out)
		return out, len(catalog), nil
	}

	rawUnplayedQ := url.Values{
		"Filters":    {"IsUnplayed,IsNotFolder"},
		"StartIndex": {"0"},
		"Limit":      {"15"},
	}
	resUnplayed, err := svc.FilterByUserState(ctx, StateFilterRequest{
		UserID:       userA.ID,
		RawQuery:     rawUnplayedQ,
		Spec:         ParseUserStateFilters(rawUnplayedQ),
		FetchCatalog: mockCatalog,
	})
	if err != nil {
		t.Fatalf("FilterByUserState(IsUnplayed): %v", err)
	}
	gotIDs := extractItemIDs(t, resUnplayed)
	if len(gotIDs) != 15 {
		t.Fatalf("expected 15 unplayed items, got %d (%v)", len(gotIDs), gotIDs)
	}
	// Items 0..9 are locally played, so first returned item MUST be cat-mov-0010 .. cat-mov-0024!
	for idx, id := range gotIDs {
		want := fmt.Sprintf("cat-mov-%04d", 10+idx)
		if id != want {
			t.Fatalf("unplayed[%d] = %q, want %q", idx, id, want)
		}
		// Ensure dirty upstream UserData was stripped and overlaid cleanly!
		assertCleanZeroUserData(t, resUnplayed["Items"].([]any)[idx].(map[string]any), id)
	}
	if catalogPagesFetched > usfMaxUpstreamPages || catalogItemsFetched >= catalogSize {
		t.Fatalf("hybrid paging must be bounded (<= %d pages, < %d items); fetched %d pages / %d items",
			usfMaxUpstreamPages, catalogSize, catalogPagesFetched, catalogItemsFetched)
	}

	// Verify bounded cap even when an entire 350-item prefix is locally played (must stop at <= usfMaxUpstreamPages & <= usfMaxScanItems).
	for i := 10; i < 350; i++ {
		vi := seedTestVirtualItem(t, store, storage.VirtualItem{
			ID:           fmt.Sprintf("cat-mov-%04d", i),
			ItemType:     "Movie",
			Title:        fmt.Sprintf("Catalog Movie %04d", i),
			RuntimeTicks: rt90m,
		})
		if _, err := svc.SetPlayed(ctx, userA.ID, vi.ID, true); err != nil {
			t.Fatalf("SetPlayed(%s): %v", vi.ID, err)
		}
	}
	catalogPagesFetched = 0
	catalogItemsFetched = 0
	rawPlayedFalseQ := url.Values{
		"IsPlayed":   {"false"},
		"Filters":    {"IsNotFolder"},
		"StartIndex": {"0"},
		"Limit":      {"20"},
	}
	resBounded, err := svc.FilterByUserState(ctx, StateFilterRequest{
		UserID:       userA.ID,
		RawQuery:     rawPlayedFalseQ,
		Spec:         ParseUserStateFilters(rawPlayedFalseQ),
		FetchCatalog: mockCatalog,
	})
	if err != nil {
		t.Fatalf("FilterByUserState(IsPlayed=false bounded): %v", err)
	}
	if catalogPagesFetched > usfMaxUpstreamPages || catalogItemsFetched > usfMaxScanItems {
		t.Fatalf("hybrid paging exceeded bounds: pages=%d (max %d), items=%d (max %d)",
			catalogPagesFetched, usfMaxUpstreamPages, catalogItemsFetched, usfMaxScanItems)
	}
	if len(extractItemIDs(t, resBounded)) != 0 {
		t.Fatalf("first 350 items are played and bounded scan is 300, expected 0 items returned, got %v", extractItemIDs(t, resBounded))
	}
}

// 7. Concurrent Multi-User & Multi-Device SQLite Stress (-race safety)
func TestConcurrentMultiUserSQLiteRaceSafety(t *testing.T) {
	ctx := context.Background()
	store, svc := newTestUserStateEnv(t, Config{
		MinResumeSeconds:       30,
		PlayedThresholdPercent: 90,
	})

	const (
		numUsers          = 4
		devicesPerUser    = 3 // 4 * 3 = 12 concurrent goroutines
		itersPerGoroutine = 25
	)

	users := make([]*storage.User, numUsers)
	exclusiveMovies := make([]storage.VirtualItem, numUsers)
	for i := 0; i < numUsers; i++ {
		users[i] = seedTestUser(t, store, fmt.Sprintf("stress-user-%d", i))
		exclusiveMovies[i] = seedTestVirtualItem(t, store, storage.VirtualItem{
			ID:           fmt.Sprintf("stress-excl-mov-%d", i),
			ItemType:     "Movie",
			Title:        fmt.Sprintf("Exclusive Movie %d", i),
			RuntimeTicks: 3600 * TicksPerSecond,
		})
	}

	sharedMovies := make([]storage.VirtualItem, 4)
	for i := range sharedMovies {
		sharedMovies[i] = seedTestVirtualItem(t, store, storage.VirtualItem{
			ID:           fmt.Sprintf("stress-shared-mov-%d", i),
			ItemType:     "Movie",
			Title:        fmt.Sprintf("Shared Movie %d", i),
			RuntimeTicks: 3600 * TicksPerSecond,
		})
	}

	ser := seedTestVirtualItem(t, store, storage.VirtualItem{
		ID:       "stress-series",
		ItemType: "Series",
		Title:    "Stress Test Series",
	})
	season := seedTestVirtualItem(t, store, storage.VirtualItem{
		ID:              "stress-s01",
		ItemType:        "Season",
		Title:           "Season 1",
		SeriesVirtualID: ser.ID,
		ParentVirtualID: ser.ID,
		SeasonNumber:    1,
	})
	episodes := make([]storage.VirtualItem, 4)
	epDTOs := make([]map[string]any, 4)
	for i := range episodes {
		episodes[i] = seedTestVirtualItem(t, store, storage.VirtualItem{
			ID:              fmt.Sprintf("stress-s01e%02d", i+1),
			ItemType:        "Episode",
			Title:           fmt.Sprintf("Episode %d", i+1),
			RuntimeTicks:    2400 * TicksPerSecond,
			ParentVirtualID: season.ID,
			SeriesVirtualID: ser.ID,
			SeasonVirtualID: season.ID,
			SeasonNumber:    1,
			EpisodeNumber:   i + 1,
		})
		epDTOs[i] = map[string]any{
			"Id":                episodes[i].ID,
			"Type":              "Episode",
			"Name":              episodes[i].Title,
			"SeriesId":          ser.ID,
			"SeasonId":          season.ID,
			"ParentIndexNumber": 1,
			"IndexNumber":       i + 1,
			"RunTimeTicks":      episodes[i].RuntimeTicks,
		}
	}

	epFetcher := func(_ context.Context, _, _ string) ([]map[string]any, error) {
		return epDTOs, nil
	}

	errCh := make(chan error, numUsers*devicesPerUser*itersPerGoroutine)
	var wg sync.WaitGroup
	tStart := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)

	for uIdx := 0; uIdx < numUsers; uIdx++ {
		for dIdx := 0; dIdx < devicesPerUser; dIdx++ {
			wg.Add(1)
			go func(uIdx, dIdx int) {
				defer wg.Done()
				uid := users[uIdx].ID
				exclID := exclusiveMovies[uIdx].ID
				devID := fmt.Sprintf("u%d-dev%d", uIdx, dIdx)

				for iter := 0; iter < itersPerGoroutine; iter++ {
					ts := tStart.Add(time.Duration(iter*10+dIdx) * time.Second)
					sharedID := sharedMovies[(uIdx+dIdx+iter)%len(sharedMovies)].ID
					epID := episodes[(dIdx+iter)%len(episodes)].ID

					// Always mark user's OWN exclusive movie as favorite + resumable (never touched by other users).
					if _, err := svc.SetFavorite(ctx, uid, exclID, true); err != nil {
						errCh <- fmt.Errorf("SetFavorite(excl): %w", err)
						return
					}
					if _, err := svc.RecordPlaybackEvent(ctx, PlaybackEvent{
						UserID:        uid,
						GatewayItemID: exclID,
						SessionID:     fmt.Sprintf("sess-excl-%s-%d", devID, iter),
						DeviceID:      devID,
						PositionTicks: int64(300+iter*10) * TicksPerSecond,
						RuntimeTicks:  3600 * TicksPerSecond,
						EventType:     EventProgress,
						OccurredAt:    ts,
					}); err != nil {
						errCh <- fmt.Errorf("RecordPlaybackEvent(excl): %w", err)
						return
					}

					// Interleaved shared movie & episode mutations.
					evType := EventProgress
					pos := int64(120+iter*30) * TicksPerSecond
					switch iter % 3 {
					case 0:
						evType = EventPlaying
					case 2:
						evType = EventStopped
						if iter%6 == 5 {
							pos = 3400 * TicksPerSecond // complete
						}
					}
					if _, err := svc.RecordPlaybackEvent(ctx, PlaybackEvent{
						UserID:        uid,
						GatewayItemID: sharedID,
						SessionID:     fmt.Sprintf("sess-sh-%s-%d", devID, iter/2),
						DeviceID:      devID,
						PositionTicks: pos,
						RuntimeTicks:  3600 * TicksPerSecond,
						EventType:     evType,
						OccurredAt:    ts,
					}); err != nil {
						errCh <- fmt.Errorf("RecordPlaybackEvent(shared): %w", err)
						return
					}

					if _, err := svc.SetFavorite(ctx, uid, sharedID, iter%2 == 0); err != nil {
						errCh <- fmt.Errorf("SetFavorite(shared): %w", err)
						return
					}
					if iter%4 == 0 {
						if _, err := svc.SetPlayed(ctx, uid, epID, iter%8 == 0); err != nil {
							errCh <- fmt.Errorf("SetPlayed(ep): %w", err)
							return
						}
					}

					// Concurrent reads: OverlayUserData, ListResume, ListNextUp, ListFavorites, GetAllUserSummaries.
					overlayItems := []any{
						dirtyUpstreamItemDTO(exclID, "Movie", "Excl", 3600*TicksPerSecond, 8.0),
						dirtyUpstreamItemDTO(sharedID, "Movie", "Shared", 3600*TicksPerSecond, 8.0),
					}
					if err := svc.OverlayUserData(ctx, uid, overlayItems); err != nil {
						errCh <- fmt.Errorf("OverlayUserData: %w", err)
						return
					}
					if _, err := svc.ListResume(ctx, uid, ResumeQuery{Limit: 10}); err != nil {
						errCh <- fmt.Errorf("ListResume: %w", err)
						return
					}
					if _, err := svc.ListNextUp(ctx, uid, NextUpQuery{SeriesID: ser.ID, FetchSeriesEpisodes: epFetcher}); err != nil {
						errCh <- fmt.Errorf("ListNextUp: %w", err)
						return
					}
					if _, err := svc.ListFavorites(ctx, uid, FavoritesQuery{Limit: 10}); err != nil {
						errCh <- fmt.Errorf("ListFavorites: %w", err)
						return
					}
					if _, err := svc.GetAllUserSummaries(ctx); err != nil {
						errCh <- fmt.Errorf("GetAllUserSummaries: %w", err)
						return
					}
				}
			}(uIdx, dIdx)
		}
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent stress error: %v", err)
	}

	// Verify ZERO cross-user leakage across all 4 users' exclusive items!
	allExclIDs := make([]string, numUsers)
	for i := 0; i < numUsers; i++ {
		allExclIDs[i] = exclusiveMovies[i].ID
	}
	for uIdx := 0; uIdx < numUsers; uIdx++ {
		uid := users[uIdx].ID
		ownID := exclusiveMovies[uIdx].ID

		states, err := svc.GetStates(ctx, uid, allExclIDs)
		if err != nil {
			t.Fatalf("GetStates(user %d): %v", uIdx, err)
		}
		if len(states) != 1 {
			keys := make([]string, 0, len(states))
			for k := range states {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			t.Fatalf("user %d leaked cross-user exclusive states: got keys %v, want only [%s]", uIdx, keys, ownID)
		}
		ownSt, ok := states[ownID]
		if !ok || !ownSt.IsFavorite || ownSt.PositionTicks < 300*TicksPerSecond {
			t.Fatalf("user %d own exclusive state corrupted: %+v", uIdx, ownSt)
		}

		// Verify ListFavorites and ListResume never contain any other user's exclusive item.
		favRes, err := svc.ListFavorites(ctx, uid, FavoritesQuery{})
		if err != nil {
			t.Fatalf("ListFavorites(user %d): %v", uIdx, err)
		}
		for _, id := range extractItemIDs(t, favRes) {
			if strings.HasPrefix(id, "stress-excl-mov-") && id != ownID {
				t.Fatalf("user %d ListFavorites leaked another user's exclusive item %s", uIdx, id)
			}
		}
		resRes, err := svc.ListResume(ctx, uid, ResumeQuery{})
		if err != nil {
			t.Fatalf("ListResume(user %d): %v", uIdx, err)
		}
		for _, id := range extractItemIDs(t, resRes) {
			if strings.HasPrefix(id, "stress-excl-mov-") && id != ownID {
				t.Fatalf("user %d ListResume leaked another user's exclusive item %s", uIdx, id)
			}
		}
	}
}
