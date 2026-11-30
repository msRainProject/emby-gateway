package storage

import (
	"context"
	"path/filepath"
	"testing"

	"relay/migrations"
)

func openDedupTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "dedup.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := st.Migrate(context.Background(), migrations.FS); err != nil {
		_ = st.Close()
		t.Fatalf("Migrate: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestMergeDuplicateVirtualItemsConsolidatesAndPreservesRelations(t *testing.T) {
	ctx := context.Background()
	st := openDedupTestStore(t)

	// Create 3 upstreams + 1 user.
	ups := make([]*Upstream, 3)
	for i, name := range []string{"up-a", "up-b", "up-c"} {
		up := &Upstream{Name: name, BaseURL: "https://" + name + ".example.com", Enabled: true, Priority: 100}
		if err := st.CreateUpstream(ctx, up); err != nil {
			t.Fatalf("CreateUpstream(%s): %v", name, err)
		}
		ups[i] = up
	}
	u := &User{Username: "alice", DisplayName: "Alice", PasswordHash: "x", Role: "user", Enabled: true}
	if err := st.CreateUser(ctx, u); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	// Simulate historical split Movie:
	// keepVID has 2 upstreams (up-a, up-b), dropVID has 1 upstream (up-c), same TMDB "1671548".
	keepVID, err := st.ResolveOrCreateVirtualItemWithDedup(ctx, ups[0].ID, "m-a", "lib-1", &VirtualItem{
		ItemType: "Movie", Title: "给阿嬷的情书", ProductionYear: 2026, TMDBID: "1671548", IMDbID: "tt41791573",
	}, false)
	if err != nil {
		t.Fatalf("create keepVID: %v", err)
	}
	if _, err := st.AttachUpstreamToVirtualItem(ctx, keepVID, ups[1].ID, "m-b", "lib-2", &VirtualItem{
		ItemType: "Movie", Title: "给阿嬷的情书", ProductionYear: 2026, TMDBID: "1671548",
	}, 1.0, "tmdb_id"); err != nil {
		t.Fatalf("attach up-b: %v", err)
	}
	dropVID, err := st.ResolveOrCreateVirtualItemWithDedup(ctx, ups[2].ID, "m-c", "lib-3", &VirtualItem{
		ItemType: "Movie", Title: "给阿嬷的情书", ProductionYear: 2026, TMDBID: "1671548", IMDbID: "tt41791573",
	}, false)
	if err != nil {
		t.Fatalf("create dropVID: %v", err)
	}
	if keepVID == dropVID {
		t.Fatalf("expected distinct split IDs before merge")
	}

	// Attach media source, favorite, and playback history to BOTH so conflict-safe merging is exercised.
	if _, err := st.UpsertMediaSource(ctx, &MediaSourceRecord{
		VirtualItemID: keepVID, UpstreamID: ups[0].ID, UpstreamItemID: "m-a", UpstreamMediaSourceID: "ms-a", Height: 2160, Bitrate: 20000000,
	}); err != nil {
		t.Fatalf("UpsertMediaSource keep: %v", err)
	}
	if _, err := st.UpsertMediaSource(ctx, &MediaSourceRecord{
		VirtualItemID: dropVID, UpstreamID: ups[2].ID, UpstreamItemID: "m-c", UpstreamMediaSourceID: "ms-c", Height: 1080, Bitrate: 3000000,
	}); err != nil {
		t.Fatalf("UpsertMediaSource drop: %v", err)
	}
	if err := st.SetFavorite(ctx, u.ID, keepVID, true); err != nil {
		t.Fatalf("SetFavorite keep: %v", err)
	}
	if err := st.SetFavorite(ctx, u.ID, dropVID, true); err != nil {
		t.Fatalf("SetFavorite drop: %v", err)
	}
	if err := st.UpsertPlaybackHistory(ctx, u.ID, keepVID, 100, false, true); err != nil {
		t.Fatalf("UpsertPlaybackHistory keep: %v", err)
	}
	if err := st.UpsertPlaybackHistory(ctx, u.ID, dropVID, 500, true, true); err != nil {
		t.Fatalf("UpsertPlaybackHistory drop: %v", err)
	}
	if err := st.UpsertPlaybackHistory(ctx, u.ID, dropVID, 500, true, true); err != nil {
		t.Fatalf("UpsertPlaybackHistory drop #2: %v", err)
	}

	// Simulate different EditionTag (Director's Cut) -> MUST NOT merge!
	dcVID, err := st.ResolveOrCreateVirtualItemWithDedup(ctx, ups[0].ID, "m-a-dc", "lib-1", &VirtualItem{
		ItemType: "Movie", Title: "给阿嬷的情书 导演剪辑版", ProductionYear: 2026, TMDBID: "1671548", EditionTag: "directors_cut",
	}, false)
	if err != nil {
		t.Fatalf("create dcVID: %v", err)
	}

	// Simulate dirty literal "None" TMDB on two Episodes -> MUST be sanitized and NOT merged!
	ep1VID, _ := st.ResolveOrCreateVirtualItemWithDedup(ctx, ups[0].ID, "ep-1", "lib-1", &VirtualItem{
		ItemType: "Episode", Title: "第 1 集", SeasonNumber: 1, EpisodeNumber: 1,
	}, false)
	ep2VID, _ := st.ResolveOrCreateVirtualItemWithDedup(ctx, ups[1].ID, "ep-2", "lib-2", &VirtualItem{
		ItemType: "Episode", Title: "第 2 集", SeasonNumber: 1, EpisodeNumber: 2,
	}, false)
	_, _ = st.writer.ExecContext(ctx, `UPDATE virtual_items SET tmdb_id = 'None' WHERE id IN (?, ?)`, ep1VID, ep2VID)

	// Simulate split Series + duplicate child Season & Episode -> MUST cascade cleanly!
	serKeep, _ := st.ResolveOrCreateVirtualItemWithDedup(ctx, ups[0].ID, "s-a", "lib-1", &VirtualItem{
		ItemType: "Series", Title: "绝命毒师", ProductionYear: 2008, TMDBID: "1396",
	}, false)
	_, _ = st.AttachUpstreamToVirtualItem(ctx, serKeep, ups[1].ID, "s-b", "lib-2", &VirtualItem{
		ItemType: "Series", Title: "绝命毒师", ProductionYear: 2008, TMDBID: "1396",
	}, 1.0, "tmdb_id")
	serDrop, _ := st.ResolveOrCreateVirtualItemWithDedup(ctx, ups[2].ID, "s-c", "lib-3", &VirtualItem{
		ItemType: "Series", Title: "绝命毒师", ProductionYear: 2008, TMDBID: "1396",
	}, false)
	snKeep, _ := st.ResolveOrCreateVirtualItemWithDedup(ctx, ups[0].ID, "sn1-a", "lib-1", &VirtualItem{
		ItemType: "Season", Title: "第 1 季", SeriesVirtualID: serKeep, ParentVirtualID: serKeep, SeasonNumber: 1,
	}, false)
	snDrop, _ := st.ResolveOrCreateVirtualItemWithDedup(ctx, ups[2].ID, "sn1-c", "lib-3", &VirtualItem{
		ItemType: "Season", Title: "第 1 季", SeriesVirtualID: serDrop, ParentVirtualID: serDrop, SeasonNumber: 1,
	}, false)
	_, _ = st.ResolveOrCreateVirtualItemWithDedup(ctx, ups[0].ID, "e11-a", "lib-1", &VirtualItem{
		ItemType: "Episode", Title: "Pilot", SeriesVirtualID: serKeep, SeasonVirtualID: snKeep, ParentVirtualID: snKeep, SeasonNumber: 1, EpisodeNumber: 1,
	}, false)
	_, _ = st.ResolveOrCreateVirtualItemWithDedup(ctx, ups[2].ID, "e11-c", "lib-3", &VirtualItem{
		ItemType: "Episode", Title: "Pilot", SeriesVirtualID: serDrop, SeasonVirtualID: snDrop, ParentVirtualID: snDrop, SeasonNumber: 1, EpisodeNumber: 1,
	}, false)

	// Run MergeDuplicateVirtualItems!
	sum, err := st.MergeDuplicateVirtualItems(ctx)
	if err != nil {
		t.Fatalf("MergeDuplicateVirtualItems: %v", err)
	}
	if sum.SanitizedProviderIDs != 2 || sum.MergedMovies != 1 || sum.MergedSeries != 1 || sum.MergedSeasons != 1 || sum.MergedEpisodes != 1 {
		t.Fatalf("unexpected merge summary: %+v", sum)
	}

	// Verify keepVID absorbed all 3 upstreams & both media sources, and dropVID is gone.
	mappings, err := st.GetItemMappingsByVirtualID(ctx, keepVID)
	if err != nil || len(mappings) != 3 {
		t.Fatalf("expected 3 mappings on keepVID, got len=%d err=%v", len(mappings), err)
	}
	msList, err := st.ListMediaSourcesByVirtualItemID(ctx, keepVID)
	if err != nil || len(msList) != 2 {
		t.Fatalf("expected 2 media sources on keepVID, got len=%d err=%v", len(msList), err)
	}
	if _, err := st.GetVirtualItem(ctx, dropVID); err == nil {
		t.Fatalf("expected dropVID to be deleted")
	}
	// Verify Director's Cut stayed separate!
	if _, err := st.GetVirtualItem(ctx, dcVID); err != nil {
		t.Fatalf("Director's Cut should NOT have been merged: %v", err)
	}
	// Verify playback_history merged max position (500), played=true, play_count=3.
	hist, err := st.GetPlaybackHistory(ctx, u.ID, keepVID)
	if err != nil || hist.PositionTicks != 500 || !hist.Played || hist.PlayCount != 3 {
		t.Fatalf("unexpected merged playback history: %+v err=%v", hist, err)
	}
	// Verify dirty "None" episodes stayed distinct and sanitized.
	ep1, err := st.GetVirtualItem(ctx, ep1VID)
	if err != nil || ep1.TMDBID != "" {
		t.Fatalf("expected ep1 sanitized TMDBID='', got %+v err=%v", ep1, err)
	}
	if _, err := st.GetVirtualItem(ctx, ep2VID); err != nil {
		t.Fatalf("ep2 should remain distinct: %v", err)
	}

	// Second run must be an idempotent no-op!
	sum2, err := st.MergeDuplicateVirtualItems(ctx)
	if err != nil || sum2.TotalMerged() != 0 || sum2.SanitizedProviderIDs != 0 {
		t.Fatalf("expected idempotent 0-change second pass, got %+v err=%v", sum2, err)
	}
}
