package federation

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"relay/internal/clientip"
	"relay/internal/storage"
	"relay/internal/userstate"
)

func newUserStateTestEnv(t *testing.T) (*testEnv, *userstate.Service) {
	t.Helper()
	env := newTestEnv(t)
	us := userstate.NewService(
		env.store,
		userstate.Config{
			MinResumeSeconds:       userstate.DefaultMinResumeSeconds,
			PlayedThresholdPercent: userstate.DefaultPlayedThresholdPercent,
			UpstreamStateSync:      false,
		},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	env.sessMgr.SetUserStateService(us)
	env.svc.SetUserStateService(us)
	return env, us
}

func (e *testEnv) createSharedAccountAndGrant(
	t *testing.T,
	up *storage.Upstream,
	label, upUsername, plainToken, upUserID string,
	users ...*storage.User,
) *storage.UpstreamAccount {
	t.Helper()
	ctx := context.Background()
	acc := &storage.UpstreamAccount{
		UpstreamID:          up.ID,
		Label:               label,
		AuthMode:            "authorized_shared",
		UpstreamUserID:      upUserID,
		UpstreamUsername:    upUsername,
		Enabled:             true,
		MaxPlaybackSessions: 10,
		Status:              "active",
	}
	if err := e.accounts.CreateAccount(ctx, acc, "", plainToken); err != nil {
		t.Fatalf("CreateAccount(%s): %v", label, err)
	}
	for _, u := range users {
		if err := e.store.UpsertUserPermission(ctx, &storage.UserPermission{
			UserID:            u.ID,
			UpstreamID:        up.ID,
			UpstreamAccountID: acc.ID,
			AccessMode:        "authorized_shared",
			CanPlayback:       true,
			Enabled:           true,
		}); err != nil {
			t.Fatalf("UpsertUserPermission(%s, %s): %v", u.Username, up.Name, err)
		}
	}
	return acc
}

func (e *testEnv) grantUserBindingOnUpstream(
	t *testing.T,
	up *storage.Upstream,
	user *storage.User,
	upUsername, plainToken, upUserID string,
) *storage.UpstreamAccount {
	t.Helper()
	ctx := context.Background()
	ownerID := user.ID
	acc := &storage.UpstreamAccount{
		UpstreamID:          up.ID,
		Label:               up.Name + "-" + user.Username,
		AuthMode:            "user_binding",
		OwnerUserID:         &ownerID,
		UpstreamUserID:      upUserID,
		UpstreamUsername:    upUsername,
		Enabled:             true,
		MaxPlaybackSessions: 10,
		Status:              "active",
	}
	if err := e.accounts.CreateAccount(ctx, acc, "", plainToken); err != nil {
		t.Fatalf("CreateAccount(%s): %v", acc.Label, err)
	}
	if err := e.store.UpsertUserPermission(ctx, &storage.UserPermission{
		UserID:            user.ID,
		UpstreamID:        up.ID,
		UpstreamAccountID: acc.ID,
		AccessMode:        "user_binding",
		CanPlayback:       true,
		Enabled:           true,
	}); err != nil {
		t.Fatalf("UpsertUserPermission(%s): %v", user.Username, err)
	}
	return acc
}

func dirtyUpstreamUserDataPayload() map[string]any {
	return map[string]any{
		"IsFavorite":            true,
		"Played":                true,
		"PlaybackPositionTicks": int64(5_550_000_000),
		"PlayCount":             9,
		"LastPlayedDate":        "2021-02-03T04:05:06Z",
		"UnplayedItemCount":     12,
		"Likes":                 true,
		"Rating":                9.8,
	}
}

func assertFederationCleanUserData(t *testing.T, item map[string]any, label string) {
	t.Helper()
	ud, ok := item["UserData"].(map[string]any)
	if !ok || ud == nil {
		t.Fatalf("%s: missing UserData on item: %+v", label, item)
	}
	if fav, _ := ud["IsFavorite"].(bool); fav {
		t.Fatalf("%s: expected IsFavorite=false, got true (%+v)", label, ud)
	}
	if played, _ := ud["Played"].(bool); played {
		t.Fatalf("%s: expected Played=false, got true (%+v)", label, ud)
	}
	if pos := int64Val(ud["PlaybackPositionTicks"]); pos != 0 {
		t.Fatalf("%s: expected PlaybackPositionTicks=0, got %d (%+v)", label, pos, ud)
	}
	if pc := intVal(ud["PlayCount"]); pc != 0 {
		t.Fatalf("%s: expected PlayCount=0, got %d (%+v)", label, pc, ud)
	}
	for _, forbidden := range []string{"Likes", "Rating", "LastPlayedDate"} {
		if _, exists := ud[forbidden]; exists {
			t.Fatalf("%s: dirty upstream UserData field %q leaked (%+v)", label, forbidden, ud)
		}
	}
}

func fedExtractItemIDs(t *testing.T, res map[string]any) []string {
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

// 1. Upstream UserData is 100% stripped for BOTH user_binding and authorized_shared users across
//    every endpoint, and warm caches never leak User A's local state to User B.
func TestFederationUpstreamUserDataStrippedForAllAuthModes(t *testing.T) {
	env, _ := newUserStateTestEnv(t)
	ctx := context.Background()
	ipInfo := clientip.Info{ClientRealIP: "198.51.100.21"}

	userBind, devBind := env.createUserAndDevice(t, "bind-alice", "infuse-bind-a")
	sharedA, devSharedA := env.createUserAndDevice(t, "shared-alice", "infuse-shared-a")
	sharedB, devSharedB := env.createUserAndDevice(t, "shared-bob", "infuse-shared-b")

	movRT := int64(7200) * userstate.TicksPerSecond
	epRT := int64(2700) * userstate.TicksPerSecond

	tsPrimary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := r.URL.Path
		dirtyUD := dirtyUpstreamUserDataPayload()
		switch {
		case strings.HasSuffix(p, "/Views"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 2,
				"Items": []map[string]any{
					{"Id": "p-lib-mov", "Name": "Movies", "CollectionType": "movies", "Type": "CollectionFolder", "UserData": dirtyUD},
					{"Id": "p-lib-tv", "Name": "TV Shows", "CollectionType": "tvshows", "Type": "CollectionFolder", "UserData": dirtyUD},
				},
			})
		case strings.HasSuffix(p, "/Items/Latest"):
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"Id": "p-mov-1", "ParentId": "p-lib-mov", "Name": "Dune Arrival", "Type": "Movie",
					"ProductionYear": 2024, "RunTimeTicks": movRT, "CommunityRating": 8.4,
					"ProviderIds": map[string]any{"Tmdb": "438631"},
					"UserData":    dirtyUD,
				},
			})
		case strings.HasSuffix(p, "/Items/p-mov-1"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": "p-mov-1", "ParentId": "p-lib-mov", "Name": "Dune Arrival", "Type": "Movie",
				"ProductionYear": 2024, "RunTimeTicks": movRT, "CommunityRating": 8.4,
				"ProviderIds": map[string]any{"Tmdb": "438631"},
				"UserData":    dirtyUD,
			})
		case strings.HasSuffix(p, "/Items/p-ser-1"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": "p-ser-1", "ParentId": "p-lib-tv", "Name": "Silo", "Type": "Series",
				"ProductionYear": 2023, "CommunityRating": 8.4,
				"ProviderIds": map[string]any{"Tmdb": "125988"},
				"UserData":    dirtyUD,
			})
		case strings.HasSuffix(p, "/Items"):
			parentID := r.URL.Query().Get("ParentId")
			st := strings.ToLower(r.URL.Query().Get("SearchTerm"))
			switch {
			case strings.Contains(st, "dune"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"TotalRecordCount": 1,
					"Items": []map[string]any{{
						"Id": "p-mov-1", "ParentId": "p-lib-mov", "Name": "Dune Arrival", "Type": "Movie",
						"ProductionYear": 2024, "RunTimeTicks": movRT, "CommunityRating": 8.4,
						"ProviderIds": map[string]any{"Tmdb": "438631"},
						"UserData":    dirtyUD,
					}},
				})
			case parentID == "p-lib-tv":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"TotalRecordCount": 1,
					"Items": []map[string]any{{
						"Id": "p-ser-1", "ParentId": "p-lib-tv", "Name": "Silo", "Type": "Series",
						"ProductionYear": 2023, "CommunityRating": 8.4,
						"ProviderIds": map[string]any{"Tmdb": "125988"},
						"UserData":    dirtyUD,
					}},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"TotalRecordCount": 1,
					"Items": []map[string]any{{
						"Id": "p-mov-1", "ParentId": "p-lib-mov", "Name": "Dune Arrival", "Type": "Movie",
						"ProductionYear": 2024, "RunTimeTicks": movRT, "CommunityRating": 8.4,
						"ProviderIds": map[string]any{"Tmdb": "438631"},
						"UserData":    dirtyUD,
					}},
				})
			}
		case p == "/emby/Shows/p-ser-1/Seasons":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items": []map[string]any{{
					"Id": "p-s1", "SeriesId": "p-ser-1", "Name": "Season 1", "Type": "Season", "IndexNumber": 1,
					"UserData": dirtyUD,
				}},
			})
		case p == "/emby/Shows/p-ser-1/Episodes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 2,
				"Items": []map[string]any{
					{
						"Id": "p-s1e1", "SeriesId": "p-ser-1", "SeasonId": "p-s1",
						"Name": "Freedom Day", "Type": "Episode", "ParentIndexNumber": 1, "IndexNumber": 1,
						"RunTimeTicks": epRT, "UserData": dirtyUD,
					},
					{
						"Id": "p-s1e2", "SeriesId": "p-ser-1", "SeasonId": "p-s1",
						"Name": "Holston's Pick", "Type": "Episode", "ParentIndexNumber": 1, "IndexNumber": 2,
						"RunTimeTicks": epRT, "UserData": dirtyUD,
					},
				},
			})
		case p == "/emby/Search/Hints":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"SearchHints": []map[string]any{{
					"ItemId": "p-mov-1", "Id": "p-mov-1", "Name": "Dune Arrival", "Type": "Movie",
					"ProductionYear": 2024, "RunTimeTicks": movRT, "CommunityRating": 8.4,
					"IsFavorite": true, "Played": true,
					"UserData": dirtyUD,
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer tsPrimary.Close()

	// Create Primary Catalog upstream 1111 with:
	// - a user_binding account for userBind
	// - an authorized_shared account shared by sharedA and sharedB
	upPrimary, _ := env.createAuthorizedUpstream(t, userBind, "1111", tsPrimary.URL, 10, "bind-u", "", "tok-bind", "u-bind")
	env.createSharedAccountAndGrant(t, upPrimary, "1111-shared", "shared-u", "tok-shared", "u-shared", sharedA, sharedB)
	if err := env.store.SetPrimaryCatalog(ctx, upPrimary.ID); err != nil {
		t.Fatalf("SetPrimaryCatalog: %v", err)
	}

	var movVID, serVID, ep1VID string

	// Helper to exercise EVERY endpoint for a given user and assert clean zeroed UserData.
	verifyAllEndpointsClean := func(tag string, u *storage.User, dev *storage.Device) {
		views, err := env.svc.GetViews(ctx, u.ID, dev, ipInfo)
		if err != nil {
			t.Fatalf("%s GetViews: %v", tag, err)
		}
		vItems := views["Items"].([]any)
		for _, elem := range vItems {
			assertFederationCleanUserData(t, elem.(map[string]any), tag+" Views")
		}
		movLibID := vItems[0].(map[string]any)["Id"].(string)
		tvLibID := vItems[1].(map[string]any)["Id"].(string)

		movItems, err := env.svc.GetItems(ctx, u.ID, dev, ipInfo, true, url.Values{"ParentId": {movLibID}})
		if err != nil {
			t.Fatalf("%s GetItems(movies): %v", tag, err)
		}
		movDTO := movItems["Items"].([]any)[0].(map[string]any)
		assertFederationCleanUserData(t, movDTO, tag+" GetItems(movies)")
		if movDTO["CommunityRating"] != 8.4 {
			t.Fatalf("%s GetItems lost CommunityRating: %v", tag, movDTO["CommunityRating"])
		}
		movVID = movDTO["Id"].(string)

		tvItems, err := env.svc.GetItems(ctx, u.ID, dev, ipInfo, true, url.Values{"ParentId": {tvLibID}})
		if err != nil {
			t.Fatalf("%s GetItems(tv): %v", tag, err)
		}
		serDTO := tvItems["Items"].([]any)[0].(map[string]any)
		assertFederationCleanUserData(t, serDTO, tag+" GetItems(tv)")
		serVID = serDTO["Id"].(string)

		latest, err := env.svc.GetLatest(ctx, u.ID, dev, ipInfo, nil)
		if err != nil {
			t.Fatalf("%s GetLatest: %v", tag, err)
		}
		assertFederationCleanUserData(t, latest[0], tag+" GetLatest")

		gotItem, err := env.svc.GetItem(ctx, u.ID, dev, ipInfo, movVID, url.Values{"Fields": {"Overview,ImageTags"}})
		if err != nil {
			t.Fatalf("%s GetItem: %v", tag, err)
		}
		assertFederationCleanUserData(t, gotItem, tag+" GetItem")
		if gotItem["CommunityRating"] != 8.4 {
			t.Fatalf("%s GetItem lost CommunityRating: %v", tag, gotItem["CommunityRating"])
		}

		seasons, err := env.svc.GetSeasons(ctx, u.ID, dev, ipInfo, serVID, nil)
		if err != nil {
			t.Fatalf("%s GetSeasons: %v", tag, err)
		}
		assertFederationCleanUserData(t, seasons["Items"].([]any)[0].(map[string]any), tag+" GetSeasons")

		episodes, err := env.svc.GetEpisodes(ctx, u.ID, dev, ipInfo, serVID, nil)
		if err != nil {
			t.Fatalf("%s GetEpisodes: %v", tag, err)
		}
		for _, elem := range episodes["Items"].([]any) {
			assertFederationCleanUserData(t, elem.(map[string]any), tag+" GetEpisodes")
		}
		ep1VID = episodes["Items"].([]any)[0].(map[string]any)["Id"].(string)

		searchItems, err := env.svc.GetItems(ctx, u.ID, dev, ipInfo, true, url.Values{"SearchTerm": {"Dune"}})
		if err != nil {
			t.Fatalf("%s SearchItems: %v", tag, err)
		}
		assertFederationCleanUserData(t, searchItems["Items"].([]any)[0].(map[string]any), tag+" SearchItems")

		hints, err := env.svc.GetSearchHints(ctx, u.ID, dev, ipInfo, url.Values{"SearchTerm": {"Dune"}})
		if err != nil {
			t.Fatalf("%s GetSearchHints: %v", tag, err)
		}
		hintItem := hints["SearchHints"].([]any)[0].(map[string]any)
		assertFederationCleanUserData(t, hintItem, tag+" SearchHints")
	}

	// Phase 1: Both user_binding and authorized_shared users start with clean stripped local UserData.
	verifyAllEndpointsClean("user_binding", userBind, devBind)
	verifyAllEndpointsClean("authorized_shared_A", sharedA, devSharedA)
	verifyAllEndpointsClean("authorized_shared_B", sharedB, devSharedB)

	// Phase 2: Mutate local state strictly for sharedA (favorite mov, watch mov 10m, mark ep1 played).
	pos10m := int64(600) * userstate.TicksPerSecond
	if _, err := env.svc.SetFavorite(ctx, sharedA.ID, devSharedA, ipInfo, movVID, true); err != nil {
		t.Fatalf("SetFavorite(sharedA): %v", err)
	}
	if err := env.svc.RecordDirectPlaybackEvent(ctx, sharedA.ID, devSharedA, movVID, "", "/Progress", pos10m, false); err != nil {
		t.Fatalf("RecordDirectPlaybackEvent(sharedA): %v", err)
	}
	if _, err := env.svc.SetPlayed(ctx, sharedA.ID, devSharedA, ipInfo, ep1VID, true); err != nil {
		t.Fatalf("SetPlayed(sharedA, ep1): %v", err)
	}

	// Warm caches as sharedA and verify sharedA sees their local state everywhere!
	gotMovA, err := env.svc.GetItem(ctx, sharedA.ID, devSharedA, ipInfo, movVID, url.Values{"Fields": {"Overview"}})
	if err != nil {
		t.Fatalf("GetItem(sharedA): %v", err)
	}
	udMovA := gotMovA["UserData"].(map[string]any)
	if fav, _ := udMovA["IsFavorite"].(bool); !fav || int64Val(udMovA["PlaybackPositionTicks"]) != pos10m {
		t.Fatalf("sharedA GetItem expected fav=true pos=%d, got %+v", pos10m, udMovA)
	}
	if _, err := env.svc.GetLatest(ctx, sharedA.ID, devSharedA, ipInfo, nil); err != nil {
		t.Fatalf("GetLatest(sharedA): %v", err)
	}
	if _, err := env.svc.GetEpisodes(ctx, sharedA.ID, devSharedA, ipInfo, serVID, nil); err != nil {
		t.Fatalf("GetEpisodes(sharedA): %v", err)
	}
	if _, err := env.svc.GetItems(ctx, sharedA.ID, devSharedA, ipInfo, true, url.Values{"SearchTerm": {"Dune"}}); err != nil {
		t.Fatalf("SearchItems(sharedA): %v", err)
	}
	if _, err := env.svc.GetSearchHints(ctx, sharedA.ID, devSharedA, ipInfo, url.Values{"SearchTerm": {"Dune"}}); err != nil {
		t.Fatalf("SearchHints(sharedA): %v", err)
	}

	// Phase 3: With caches warm from sharedA, verify sharedB (same authorized_shared upstream account!)
	// AND userBind NEVER see any leakage of sharedA's local state!
	verifyAllEndpointsClean("sharedB_after_sharedA_warm_cache", sharedB, devSharedB)
	verifyAllEndpointsClean("userBind_after_sharedA_warm_cache", userBind, devBind)
}

// 2. Cross-Upstream Seamless Resume & Zero Upstream Writeback (default upstream_state_sync=false)
func TestFederationCrossUpstreamResumeAndZeroUpstreamWriteback(t *testing.T) {
	env, _ := newUserStateTestEnv(t)
	ctx := context.Background()
	ipInfo := clientip.Info{ClientRealIP: "198.51.100.22"}

	userA, devA := env.createUserAndDevice(t, "xup-alice", "infuse-xup-a")
	userB, devB := env.createUserAndDevice(t, "xup-bob", "infuse-xup-b")

	movMRT := int64(10140) * userstate.TicksPerSecond // 2h 49m (Interstellar)
	movNRT := int64(8880) * userstate.TicksPerSecond  // 2h 28m (Inception)

	type stoppedRecord struct {
		upstream string
		body     map[string]any
	}
	var (
		forbiddenFavCalls      atomic.Int32
		forbiddenPlayedCalls   atomic.Int32
		forbiddenPlayingCalls  atomic.Int32
		forbiddenProgressCalls atomic.Int32
		stoppedMu              sync.Mutex
		stoppedRecords         []stoppedRecord
	)

	auditRequest := func(upName string, w http.ResponseWriter, r *http.Request) bool {
		p := r.URL.Path
		switch {
		case strings.Contains(p, "/FavoriteItems/"):
			forbiddenFavCalls.Add(1)
			http.Error(w, "upstream FavoriteItems writeback forbidden", http.StatusInternalServerError)
			return true
		case strings.Contains(p, "/PlayedItems/"):
			forbiddenPlayedCalls.Add(1)
			http.Error(w, "upstream PlayedItems writeback forbidden", http.StatusInternalServerError)
			return true
		case p == "/emby/Sessions/Playing":
			forbiddenPlayingCalls.Add(1)
			http.Error(w, "upstream Sessions/Playing writeback forbidden", http.StatusInternalServerError)
			return true
		case p == "/emby/Sessions/Playing/Progress":
			forbiddenProgressCalls.Add(1)
			http.Error(w, "upstream Sessions/Playing/Progress writeback forbidden", http.StatusInternalServerError)
			return true
		case p == "/emby/Sessions/Playing/Stopped":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			stoppedMu.Lock()
			stoppedRecords = append(stoppedRecords, stoppedRecord{upstream: upName, body: body})
			stoppedMu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return true
		default:
			return false
		}
	}

	// Primary Catalog 1111 (metadata catalog, playback disabled so playback routes to okemby / uhd).
	ts1111 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if auditRequest("1111", w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		p := r.URL.Path
		switch {
		case strings.HasSuffix(p, "/Views"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items":            []map[string]any{{"Id": "p-lib-mov", "Name": "Movies", "CollectionType": "movies", "Type": "CollectionFolder"}},
			})
		case strings.HasSuffix(p, "/Items"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 2,
				"Items": []map[string]any{
					{
						"Id": "p-mov-m", "ParentId": "p-lib-mov", "Name": "Interstellar", "Type": "Movie",
						"ProductionYear": 2014, "RunTimeTicks": movMRT,
						"ProviderIds": map[string]any{"Tmdb": "157336"},
					},
					{
						"Id": "p-mov-n", "ParentId": "p-lib-mov", "Name": "Inception", "Type": "Movie",
						"ProductionYear": 2010, "RunTimeTicks": movNRT,
						"ProviderIds": map[string]any{"Tmdb": "27205"},
					},
				},
			})
		case strings.HasSuffix(p, "/Items/p-mov-m"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": "p-mov-m", "ParentId": "p-lib-mov", "Name": "Interstellar", "Type": "Movie",
				"ProductionYear": 2014, "RunTimeTicks": movMRT,
				"ProviderIds": map[string]any{"Tmdb": "157336"},
			})
		case strings.HasSuffix(p, "/Items/p-mov-n"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": "p-mov-n", "ParentId": "p-lib-mov", "Name": "Inception", "Type": "Movie",
				"ProductionYear": 2010, "RunTimeTicks": movNRT,
				"ProviderIds": map[string]any{"Tmdb": "27205"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts1111.Close()

	// Secondary playback upstream: okemby (has Movie M TMDB 157336)
	tsOkemby := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if auditRequest("okemby", w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		p := r.URL.Path
		switch {
		case strings.HasSuffix(p, "/Items"):
			if strings.Contains(strings.ToLower(r.URL.Query().Get("SearchTerm")), "interstellar") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"TotalRecordCount": 1,
					"Items": []map[string]any{{
						"Id": "ok-mov-m", "Name": "Interstellar", "Type": "Movie",
						"ProductionYear": 2014, "RunTimeTicks": movMRT,
						"ProviderIds": map[string]any{"Tmdb": "157336"},
						"MediaSources": []map[string]any{{
							"Id": "ok-ms-4k", "Container": "mkv", "Bitrate": 28_000_000, "RunTimeTicks": movMRT,
							"SupportsDirectPlay": true,
							"MediaStreams": []map[string]any{
								{"Type": "Video", "Width": 3840, "Height": 2160, "Codec": "hevc", "VideoRangeType": "HDR10"},
							},
						}},
					}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"TotalRecordCount": 0, "Items": []any{}})
		case strings.HasSuffix(p, "/Items/ok-mov-m"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": "ok-mov-m", "Name": "Interstellar", "Type": "Movie",
				"ProductionYear": 2014, "RunTimeTicks": movMRT,
				"ProviderIds": map[string]any{"Tmdb": "157336"},
				"MediaSources": []map[string]any{{
					"Id": "ok-ms-4k", "Container": "mkv", "Bitrate": 28_000_000, "RunTimeTicks": movMRT,
					"SupportsDirectPlay": true,
					"MediaStreams": []map[string]any{
						{"Type": "Video", "Width": 3840, "Height": 2160, "Codec": "hevc", "VideoRangeType": "HDR10"},
					},
				}},
			})
		case p == "/emby/Items/ok-mov-m/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"PlaySessionId": "ok-ps-1",
				"MediaSources": []map[string]any{{
					"Id": "ok-ms-4k", "Container": "mkv", "Bitrate": 28_000_000, "RunTimeTicks": movMRT,
					"SupportsDirectPlay": true,
					"MediaStreams": []map[string]any{
						{"Type": "Video", "Width": 3840, "Height": 2160, "Codec": "hevc", "VideoRangeType": "HDR10"},
					},
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer tsOkemby.Close()

	// Secondary playback upstream: uhd (also has Movie M TMDB 157336)
	tsUHD := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if auditRequest("uhd", w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		p := r.URL.Path
		switch {
		case strings.HasSuffix(p, "/Items"):
			if strings.Contains(strings.ToLower(r.URL.Query().Get("SearchTerm")), "interstellar") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"TotalRecordCount": 1,
					"Items": []map[string]any{{
						"Id": "uhd-mov-m", "Name": "Interstellar", "Type": "Movie",
						"ProductionYear": 2014, "RunTimeTicks": movMRT,
						"ProviderIds": map[string]any{"Tmdb": "157336"},
						"MediaSources": []map[string]any{{
							"Id": "uhd-ms-4k", "Container": "mkv", "Bitrate": 36_000_000, "RunTimeTicks": movMRT,
							"SupportsDirectPlay": true,
							"MediaStreams": []map[string]any{
								{"Type": "Video", "Width": 3840, "Height": 2160, "Codec": "hevc", "VideoRangeType": "DOVI"},
							},
						}},
					}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"TotalRecordCount": 0, "Items": []any{}})
		case strings.HasSuffix(p, "/Items/uhd-mov-m"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": "uhd-mov-m", "Name": "Interstellar", "Type": "Movie",
				"ProductionYear": 2014, "RunTimeTicks": movMRT,
				"ProviderIds": map[string]any{"Tmdb": "157336"},
				"MediaSources": []map[string]any{{
					"Id": "uhd-ms-4k", "Container": "mkv", "Bitrate": 36_000_000, "RunTimeTicks": movMRT,
					"SupportsDirectPlay": true,
					"MediaStreams": []map[string]any{
						{"Type": "Video", "Width": 3840, "Height": 2160, "Codec": "hevc", "VideoRangeType": "DOVI"},
					},
				}},
			})
		case p == "/emby/Items/uhd-mov-m/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"PlaySessionId": "uhd-ps-1",
				"MediaSources": []map[string]any{{
					"Id": "uhd-ms-4k", "Container": "mkv", "Bitrate": 36_000_000, "RunTimeTicks": movMRT,
					"SupportsDirectPlay": true,
					"MediaStreams": []map[string]any{
						{"Type": "Video", "Width": 3840, "Height": 2160, "Codec": "hevc", "VideoRangeType": "DOVI"},
					},
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer tsUHD.Close()

	up1111, _ := env.createAuthorizedUpstream(t, userA, "1111", ts1111.URL, 10, "a-1111", "", "tok-1111-a", "u-1111-a")
	env.grantUserBindingOnUpstream(t, up1111, userB, "b-1111", "tok-1111-b", "u-1111-b")
	upOk, _ := env.createAuthorizedUpstream(t, userA, "okemby", tsOkemby.URL, 20, "a-ok", "", "tok-ok-a", "u-ok-a")
	env.grantUserBindingOnUpstream(t, upOk, userB, "b-ok", "tok-ok-b", "u-ok-b")
	upUHD, _ := env.createAuthorizedUpstream(t, userA, "uhd", tsUHD.URL, 30, "a-uhd", "", "tok-uhd-a", "u-uhd-a")
	env.grantUserBindingOnUpstream(t, upUHD, userB, "b-uhd", "tok-uhd-b", "u-uhd-b")

	if err := env.store.SetPrimaryCatalog(ctx, up1111.ID); err != nil {
		t.Fatalf("SetPrimaryCatalog: %v", err)
	}
	if _, err := env.store.UpdateUpstreamRoles(ctx, up1111.ID, boolPtr(true), boolPtr(true), boolPtr(false)); err != nil {
		t.Fatalf("UpdateUpstreamRoles(1111): %v", err)
	}
	if _, err := env.store.UpdateUpstreamRoles(ctx, upOk.ID, boolPtr(false), boolPtr(true), boolPtr(true)); err != nil {
		t.Fatalf("UpdateUpstreamRoles(okemby): %v", err)
	}
	if _, err := env.store.UpdateUpstreamRoles(ctx, upUHD.ID, boolPtr(false), boolPtr(true), boolPtr(true)); err != nil {
		t.Fatalf("UpdateUpstreamRoles(uhd): %v", err)
	}

	// Browse 1111 to discover Movie M and Movie N Gateway IDs.
	views, err := env.svc.GetViews(ctx, userA.ID, devA, ipInfo)
	if err != nil {
		t.Fatalf("GetViews: %v", err)
	}
	libID := views["Items"].([]any)[0].(map[string]any)["Id"].(string)
	itemsRes, err := env.svc.GetItems(ctx, userA.ID, devA, ipInfo, true, url.Values{"ParentId": {libID}})
	if err != nil {
		t.Fatalf("GetItems: %v", err)
	}
	items := itemsRes["Items"].([]any)
	movM := items[0].(map[string]any)["Id"].(string)
	movN := items[1].(map[string]any)["Id"].(string)

	// Open GetItem(movM) so cross-upstream sources on okemby and uhd are discovered & persisted.
	if _, err := env.svc.GetItem(ctx, userA.ID, devA, ipInfo, movM, nil); err != nil {
		t.Fatalf("GetItem(movM): %v", err)
	}
	msRecs, err := env.store.ListMediaSourcesByVirtualItemID(ctx, movM)
	if err != nil {
		t.Fatalf("ListMediaSourcesByVirtualItemID: %v", err)
	}
	var okMSID, uhdMSID string
	for _, rec := range msRecs {
		switch rec.UpstreamID {
		case upOk.ID:
			okMSID = rec.ID
		case upUHD.ID:
			uhdMSID = rec.ID
		}
	}
	if okMSID == "" || uhdMSID == "" {
		t.Fatalf("expected both okemby and uhd media sources discovered, got ok=%q uhd=%q (recs=%+v)", okMSID, uhdMSID, msRecs)
	}

	// User A plays Movie M via okemby: ResolvePlayback -> MarkPlaying -> ReportProgress -> Stop at 01:12:30.
	pos01_12_30 := int64(1*3600+12*60+30) * userstate.TicksPerSecond
	playRes, err := env.svc.ResolvePlayback(ctx, userA.ID, devA, ipInfo, movM, url.Values{"MediaSourceId": {okMSID}}, nil, "")
	if err != nil {
		t.Fatalf("ResolvePlayback(okemby): %v", err)
	}
	if playRes.Session.UpstreamID != upOk.ID {
		t.Fatalf("expected playback bound to okemby (%s), got %s", upOk.ID, playRes.Session.UpstreamID)
	}

	sess, err := env.sessMgr.MarkPlaying(ctx, playRes.Session.ID, userA.ID, 0)
	if err != nil {
		t.Fatalf("MarkPlaying: %v", err)
	}
	if err := env.svc.ForwardPlaybackEvent(ctx, sess, devA, ipInfo, "/Playing", map[string]any{"PositionTicks": int64(0)}); err != nil {
		t.Fatalf("ForwardPlaybackEvent(/Playing): %v", err)
	}

	sess, err = env.sessMgr.ReportProgress(ctx, sess.ID, userA.ID, pos01_12_30, false)
	if err != nil {
		t.Fatalf("ReportProgress: %v", err)
	}
	if err := env.svc.ForwardPlaybackEvent(ctx, sess, devA, ipInfo, "/Progress", map[string]any{"PositionTicks": pos01_12_30}); err != nil {
		t.Fatalf("ForwardPlaybackEvent(/Progress): %v", err)
	}

	sess, err = env.sessMgr.Stop(ctx, sess.ID, userA.ID, pos01_12_30)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := env.svc.ForwardPlaybackEvent(ctx, sess, devA, ipInfo, "/Stopped", map[string]any{"PositionTicks": pos01_12_30}); err != nil {
		t.Fatalf("ForwardPlaybackEvent(/Stopped): %v", err)
	}

	// User A favorites Movie M and marks Movie N played.
	if _, err := env.svc.SetFavorite(ctx, userA.ID, devA, ipInfo, movM, true); err != nil {
		t.Fatalf("SetFavorite(movM): %v", err)
	}
	if _, err := env.svc.SetPlayed(ctx, userA.ID, devA, ipInfo, movN, true); err != nil {
		t.Fatalf("SetPlayed(movN): %v", err)
	}

	// Verify ZERO upstream personal-state writebacks hit ANY upstream!
	if forbiddenFavCalls.Load() != 0 || forbiddenPlayedCalls.Load() != 0 ||
		forbiddenPlayingCalls.Load() != 0 || forbiddenProgressCalls.Load() != 0 {
		t.Fatalf("forbidden upstream writebacks detected: fav=%d played=%d playing=%d progress=%d",
			forbiddenFavCalls.Load(), forbiddenPlayedCalls.Load(), forbiddenPlayingCalls.Load(), forbiddenProgressCalls.Load())
	}
	stoppedMu.Lock()
	if len(stoppedRecords) != 1 {
		t.Fatalf("expected exactly 1 minimal upstream Stopped release call, got %d (%+v)", len(stoppedRecords), stoppedRecords)
	}
	rec := stoppedRecords[0]
	stoppedMu.Unlock()
	if rec.upstream != "okemby" || rec.body["PlaySessionId"] != "ok-ps-1" || int64Val(rec.body["PositionTicks"]) != 0 {
		t.Fatalf("expected minimal Stopped release on okemby with PlaySessionId=ok-ps-1 and PositionTicks=0, got %+v", rec)
	}

	// Switch to uhd and check GetItem & GetResume for User A -> seamless exact 01:12:30 resume position!
	uhdPlayRes, err := env.svc.ResolvePlayback(ctx, userA.ID, devA, ipInfo, movM, url.Values{"MediaSourceId": {uhdMSID}}, nil, "")
	if err != nil {
		t.Fatalf("ResolvePlayback(uhd): %v", err)
	}
	if uhdPlayRes.Session.UpstreamID != upUHD.ID {
		t.Fatalf("expected switched playback on uhd (%s), got %s", upUHD.ID, uhdPlayRes.Session.UpstreamID)
	}

	gotItemA, err := env.svc.GetItem(ctx, userA.ID, devA, ipInfo, movM, nil)
	if err != nil {
		t.Fatalf("GetItem(A, movM): %v", err)
	}
	udA := gotItemA["UserData"].(map[string]any)
	if int64Val(udA["PlaybackPositionTicks"]) != pos01_12_30 || udA["IsFavorite"] != true || udA["Played"] != false {
		t.Fatalf("User A GetItem(movM) expected pos=%d fav=true played=false, got %+v", pos01_12_30, udA)
	}

	resumeA, err := env.svc.GetResume(ctx, userA.ID, devA, ipInfo, nil)
	if err != nil {
		t.Fatalf("GetResume(A): %v", err)
	}
	if ids := fedExtractItemIDs(t, resumeA); len(ids) != 1 || ids[0] != movM {
		t.Fatalf("User A GetResume expected [%s], got %v", movM, ids)
	}
	resumeUDA := resumeA["Items"].([]any)[0].(map[string]any)["UserData"].(map[string]any)
	if int64Val(resumeUDA["PlaybackPositionTicks"]) != pos01_12_30 {
		t.Fatalf("User A GetResume expected pos=%d, got %d", pos01_12_30, int64Val(resumeUDA["PlaybackPositionTicks"]))
	}

	// Verify User B sees completely clean zero state and empty GetResume!
	gotItemB, err := env.svc.GetItem(ctx, userB.ID, devB, ipInfo, movM, nil)
	if err != nil {
		t.Fatalf("GetItem(B, movM): %v", err)
	}
	assertFederationCleanUserData(t, gotItemB, "User B GetItem(movM)")

	resumeB, err := env.svc.GetResume(ctx, userB.ID, devB, ipInfo, nil)
	if err != nil {
		t.Fatalf("GetResume(B): %v", err)
	}
	if ids := fedExtractItemIDs(t, resumeB); len(ids) != 0 {
		t.Fatalf("User B GetResume must be empty, got %v", ids)
	}
}

// 3. Non-Primary Exclusive Items: Discover via Search, Favorite, Watch, and Offline Resilience
func TestFederationNonPrimaryExclusiveItemsResumeFavoritesAndOffline(t *testing.T) {
	env, _ := newUserStateTestEnv(t)
	ctx := context.Background()
	ipInfo := clientip.Info{ClientRealIP: "198.51.100.23"}

	userA, devA := env.createUserAndDevice(t, "excl-alice", "infuse-excl-a")
	movXRT := int64(7200) * userstate.TicksPerSecond

	var uhdOffline atomic.Bool

	// Primary Catalog 1111 does NOT have Movie X.
	ts1111 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := r.URL.Path
		switch {
		case strings.HasSuffix(p, "/Views"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items":            []map[string]any{{"Id": "p-lib-mov", "Name": "Movies", "CollectionType": "movies", "Type": "CollectionFolder"}},
			})
		case strings.HasSuffix(p, "/Items"):
			_ = json.NewEncoder(w).Encode(map[string]any{"TotalRecordCount": 0, "Items": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts1111.Close()

	// Secondary upstream uhd holds Exclusive Movie X.
	tsUHD := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if uhdOffline.Load() {
			http.Error(w, "uhd upstream temporarily offline", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		p := r.URL.Path
		switch {
		case strings.HasSuffix(p, "/Items"):
			if strings.Contains(strings.ToLower(r.URL.Query().Get("SearchTerm")), "nebula") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"TotalRecordCount": 1,
					"Items": []map[string]any{{
						"Id": "uhd-excl-x", "Name": "Exclusive Nebula", "Type": "Movie",
						"ProductionYear": 2025, "RunTimeTicks": movXRT, "Overview": "Exclusive UHD cut",
						"ProviderIds": map[string]any{"Tmdb": "777123"},
					}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"TotalRecordCount": 0, "Items": []any{}})
		case strings.HasSuffix(p, "/Items/uhd-excl-x"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": "uhd-excl-x", "Name": "Exclusive Nebula", "Type": "Movie",
				"ProductionYear": 2025, "RunTimeTicks": movXRT, "Overview": "Exclusive UHD cut",
				"ProviderIds": map[string]any{"Tmdb": "777123"},
				"MediaSources": []map[string]any{{
					"Id": "uhd-excl-ms", "Container": "mkv", "Bitrate": 30_000_000, "RunTimeTicks": movXRT,
					"SupportsDirectPlay": true,
				}},
			})
		case p == "/emby/Items/uhd-excl-x/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"PlaySessionId": "uhd-excl-ps",
				"MediaSources": []map[string]any{{
					"Id": "uhd-excl-ms", "Container": "mkv", "Bitrate": 30_000_000, "RunTimeTicks": movXRT,
					"SupportsDirectPlay": true,
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer tsUHD.Close()

	up1111, _ := env.createAuthorizedUpstream(t, userA, "1111", ts1111.URL, 10, "a-1111", "", "tok-1111", "u-1111")
	upUHD, _ := env.createAuthorizedUpstream(t, userA, "uhd", tsUHD.URL, 20, "a-uhd", "", "tok-uhd", "u-uhd")
	if err := env.store.SetPrimaryCatalog(ctx, up1111.ID); err != nil {
		t.Fatalf("SetPrimaryCatalog: %v", err)
	}
	if _, err := env.store.UpdateUpstreamRoles(ctx, upUHD.ID, boolPtr(false), boolPtr(true), boolPtr(true)); err != nil {
		t.Fatalf("UpdateUpstreamRoles(uhd): %v", err)
	}

	// 1. Discover Exclusive Movie X via federated search.
	searchRes, err := env.svc.GetItems(ctx, userA.ID, devA, ipInfo, true, url.Values{"SearchTerm": {"Exclusive Nebula"}})
	if err != nil {
		t.Fatalf("federated search: %v", err)
	}
	foundIDs := fedExtractItemIDs(t, searchRes)
	if len(foundIDs) != 1 {
		t.Fatalf("expected 1 exclusive search result, got %v", foundIDs)
	}
	movXVID := foundIDs[0]

	// 2. Favorite Movie X and watch it to 20m.
	pos20m := int64(20*60) * userstate.TicksPerSecond
	if _, err := env.svc.SetFavorite(ctx, userA.ID, devA, ipInfo, movXVID, true); err != nil {
		t.Fatalf("SetFavorite(movX): %v", err)
	}
	if err := env.svc.RecordDirectPlaybackEvent(ctx, userA.ID, devA, movXVID, "", "/Progress", pos20m, false); err != nil {
		t.Fatalf("RecordDirectPlaybackEvent(movX): %v", err)
	}

	// 3. Verify Movie X appears in GetResume and GetItems?Filters=IsFavorite while online.
	resumeOnline, err := env.svc.GetResume(ctx, userA.ID, devA, ipInfo, nil)
	if err != nil {
		t.Fatalf("GetResume(online): %v", err)
	}
	if ids := fedExtractItemIDs(t, resumeOnline); len(ids) != 1 || ids[0] != movXVID {
		t.Fatalf("GetResume(online) expected [%s], got %v", movXVID, ids)
	}
	favOnline, err := env.svc.GetItems(ctx, userA.ID, devA, ipInfo, true, url.Values{"Filters": {"IsFavorite"}})
	if err != nil {
		t.Fatalf("GetItems(Filters=IsFavorite online): %v", err)
	}
	if ids := fedExtractItemIDs(t, favOnline); len(ids) != 1 || ids[0] != movXVID {
		t.Fatalf("GetItems(Filters=IsFavorite online) expected [%s], got %v", movXVID, ids)
	}

	// 4. Take uhd OFFLINE (HTTP 502) and clear cache!
	uhdOffline.Store(true)
	env.cache.InvalidateAll()

	// Verify GetResume, GetItems?Filters=IsFavorite, and GetItem STILL display Movie X cleanly
	// from local SQLite snapshot with User A's local state!
	resumeOffline, err := env.svc.GetResume(ctx, userA.ID, devA, ipInfo, nil)
	if err != nil {
		t.Fatalf("GetResume(offline): %v", err)
	}
	if ids := fedExtractItemIDs(t, resumeOffline); len(ids) != 1 || ids[0] != movXVID {
		t.Fatalf("GetResume(offline) expected [%s], got %v", movXVID, ids)
	}
	resOffItem := resumeOffline["Items"].([]any)[0].(map[string]any)
	if resOffItem["Name"] != "Exclusive Nebula" {
		t.Fatalf("GetResume(offline) expected Name='Exclusive Nebula', got %v", resOffItem["Name"])
	}
	if int64Val(resOffItem["UserData"].(map[string]any)["PlaybackPositionTicks"]) != pos20m {
		t.Fatalf("GetResume(offline) expected pos=%d, got %+v", pos20m, resOffItem["UserData"])
	}

	favOffline, err := env.svc.GetItems(ctx, userA.ID, devA, ipInfo, true, url.Values{"Filters": {"IsFavorite"}})
	if err != nil {
		t.Fatalf("GetItems(Filters=IsFavorite offline): %v", err)
	}
	if ids := fedExtractItemIDs(t, favOffline); len(ids) != 1 || ids[0] != movXVID {
		t.Fatalf("GetItems(Filters=IsFavorite offline) expected [%s], got %v", movXVID, ids)
	}
	favOffUD := favOffline["Items"].([]any)[0].(map[string]any)["UserData"].(map[string]any)
	if favOffUD["IsFavorite"] != true || int64Val(favOffUD["PlaybackPositionTicks"]) != pos20m {
		t.Fatalf("GetItems(Filters=IsFavorite offline) local state mismatch: %+v", favOffUD)
	}

	itemOffline, err := env.svc.GetItem(ctx, userA.ID, devA, ipInfo, movXVID, nil)
	if err != nil {
		t.Fatalf("GetItem(offline) must fall back to local snapshot for user-state item, got err: %v", err)
	}
	if itemOffline["Id"] != movXVID || itemOffline["Name"] != "Exclusive Nebula" {
		t.Fatalf("GetItem(offline) unexpected snapshot: %+v", itemOffline)
	}
	itemOffUD := itemOffline["UserData"].(map[string]any)
	if itemOffUD["IsFavorite"] != true || int64Val(itemOffUD["PlaybackPositionTicks"]) != pos20m {
		t.Fatalf("GetItem(offline) local state mismatch: %+v", itemOffUD)
	}

	// Verify ResolvePlayback honestly fails when uhd is offline!
	if _, err := env.svc.ResolvePlayback(ctx, userA.ID, devA, ipInfo, movXVID, nil, nil, ""); err == nil {
		t.Fatal("ResolvePlayback MUST fail honestly when uhd is offline")
	}
}

// 4. Primary Catalog Switch Preserves All Local User State via Stable TMDB/Dedup Gateway IDs
func TestFederationPrimaryCatalogSwitchPreservesAllLocalUserState(t *testing.T) {
	env, us := newUserStateTestEnv(t)
	ctx := context.Background()
	ipInfo := clientip.Info{ClientRealIP: "198.51.100.24"}

	userA, devA := env.createUserAndDevice(t, "switch-alice", "infuse-switch-a")
	movRT := int64(7200) * userstate.TicksPerSecond
	epRT := int64(2700) * userstate.TicksPerSecond

	// Factory creating a mock catalog server with a distinct upstream ID prefix ("a-" vs "b-")
	// but matching TMDB IDs and TV hierarchy.
	newCatalogServer := func(prefix string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			p := r.URL.Path
			switch {
			case strings.HasSuffix(p, "/Views"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"TotalRecordCount": 2,
					"Items": []map[string]any{
						{"Id": prefix + "-lib-mov", "Name": prefix + " Movies", "CollectionType": "movies", "Type": "CollectionFolder"},
						{"Id": prefix + "-lib-tv", "Name": prefix + " TV", "CollectionType": "tvshows", "Type": "CollectionFolder"},
					},
				})
			case strings.HasSuffix(p, "/Items"):
				switch r.URL.Query().Get("ParentId") {
				case prefix + "-lib-tv":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"TotalRecordCount": 1,
						"Items": []map[string]any{{
							"Id": prefix + "-ser-1", "ParentId": prefix + "-lib-tv",
							"Name": "Severance", "Type": "Series", "ProductionYear": 2022,
							"ProviderIds": map[string]any{"Tmdb": "95396"},
						}},
					})
				default:
					_ = json.NewEncoder(w).Encode(map[string]any{
						"TotalRecordCount": 3,
						"Items": []map[string]any{
							{
								"Id": prefix + "-mov-fav", "ParentId": prefix + "-lib-mov",
								"Name": "Favorite Film", "Type": "Movie", "ProductionYear": 2020, "RunTimeTicks": movRT,
								"ProviderIds": map[string]any{"Tmdb": "10001"},
							},
							{
								"Id": prefix + "-mov-res", "ParentId": prefix + "-lib-mov",
								"Name": "Resumable Film", "Type": "Movie", "ProductionYear": 2021, "RunTimeTicks": movRT,
								"ProviderIds": map[string]any{"Tmdb": "10002"},
							},
							{
								"Id": prefix + "-mov-done", "ParentId": prefix + "-lib-mov",
								"Name": "Played Film", "Type": "Movie", "ProductionYear": 2022, "RunTimeTicks": movRT,
								"ProviderIds": map[string]any{"Tmdb": "10003"},
							},
						},
					})
				}
			case p == "/emby/Shows/"+prefix+"-ser-1/Seasons":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"TotalRecordCount": 1,
					"Items": []map[string]any{{
						"Id": prefix + "-s1", "SeriesId": prefix + "-ser-1",
						"Name": "Season 1", "Type": "Season", "IndexNumber": 1,
					}},
				})
			case p == "/emby/Shows/"+prefix+"-ser-1/Episodes":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"TotalRecordCount": 2,
					"Items": []map[string]any{
						{
							"Id": prefix + "-s1e1", "SeriesId": prefix + "-ser-1", "SeasonId": prefix + "-s1",
							"Name": "Good News About Hell", "Type": "Episode",
							"ParentIndexNumber": 1, "IndexNumber": 1, "RunTimeTicks": epRT,
						},
						{
							"Id": prefix + "-s1e2", "SeriesId": prefix + "-ser-1", "SeasonId": prefix + "-s1",
							"Name": "Half Loop", "Type": "Episode",
							"ParentIndexNumber": 1, "IndexNumber": 2, "RunTimeTicks": epRT,
						},
					},
				})
			default:
				http.NotFound(w, r)
			}
		}))
	}

	tsA := newCatalogServer("srvA")
	defer tsA.Close()
	tsB := newCatalogServer("srvB")
	defer tsB.Close()

	upA, _ := env.createAuthorizedUpstream(t, userA, "ServerA", tsA.URL, 10, "u-a", "", "tok-a", "ua")
	upB, _ := env.createAuthorizedUpstream(t, userA, "ServerB", tsB.URL, 20, "u-b", "", "tok-b", "ub")
	if err := env.store.SetPrimaryCatalog(ctx, upA.ID); err != nil {
		t.Fatalf("SetPrimaryCatalog(A): %v", err)
	}

	// Phase 1: Browse ServerA and create favorites, resumable movie, played movie, and NextUp TV progress.
	viewsA, err := env.svc.GetViews(ctx, userA.ID, devA, ipInfo)
	if err != nil {
		t.Fatalf("GetViews(A): %v", err)
	}
	movLibA := viewsA["Items"].([]any)[0].(map[string]any)["Id"].(string)
	tvLibA := viewsA["Items"].([]any)[1].(map[string]any)["Id"].(string)

	movResA, err := env.svc.GetItems(ctx, userA.ID, devA, ipInfo, true, url.Values{"ParentId": {movLibA}})
	if err != nil {
		t.Fatalf("GetItems(A, movies): %v", err)
	}
	movItemsA := movResA["Items"].([]any)
	vidFav := movItemsA[0].(map[string]any)["Id"].(string)
	vidRes := movItemsA[1].(map[string]any)["Id"].(string)
	vidDone := movItemsA[2].(map[string]any)["Id"].(string)

	tvResA, err := env.svc.GetItems(ctx, userA.ID, devA, ipInfo, true, url.Values{"ParentId": {tvLibA}})
	if err != nil {
		t.Fatalf("GetItems(A, tv): %v", err)
	}
	vidSer := tvResA["Items"].([]any)[0].(map[string]any)["Id"].(string)

	epsResA, err := env.svc.GetEpisodes(ctx, userA.ID, devA, ipInfo, vidSer, nil)
	if err != nil {
		t.Fatalf("GetEpisodes(A): %v", err)
	}
	vidEp1 := epsResA["Items"].([]any)[0].(map[string]any)["Id"].(string)
	vidEp2 := epsResA["Items"].([]any)[1].(map[string]any)["Id"].(string)

	pos35m := int64(35*60) * userstate.TicksPerSecond
	if _, err := env.svc.SetFavorite(ctx, userA.ID, devA, ipInfo, vidFav, true); err != nil {
		t.Fatalf("SetFavorite: %v", err)
	}
	if err := env.svc.RecordDirectPlaybackEvent(ctx, userA.ID, devA, vidRes, "", "/Progress", pos35m, false); err != nil {
		t.Fatalf("RecordDirectPlaybackEvent(movRes): %v", err)
	}
	if _, err := env.svc.SetPlayed(ctx, userA.ID, devA, ipInfo, vidDone, true); err != nil {
		t.Fatalf("SetPlayed(movDone): %v", err)
	}
	if _, err := env.svc.SetPlayed(ctx, userA.ID, devA, ipInfo, vidEp1, true); err != nil {
		t.Fatalf("SetPlayed(ep1): %v", err)
	}

	// Phase 2: Switch Primary Catalog from ServerA -> ServerB!
	if err := env.store.SetPrimaryCatalog(ctx, upB.ID); err != nil {
		t.Fatalf("SetPrimaryCatalog(B): %v", err)
	}
	env.cache.InvalidateAll()
	us.InvalidateSeriesEpisodesCache("")

	// Browse ServerB: all items must deduplicate onto the EXACT SAME persistent Gateway IDs and preserve state!
	viewsB, err := env.svc.GetViews(ctx, userA.ID, devA, ipInfo)
	if err != nil {
		t.Fatalf("GetViews(B): %v", err)
	}
	movLibB := viewsB["Items"].([]any)[0].(map[string]any)["Id"].(string)
	tvLibB := viewsB["Items"].([]any)[1].(map[string]any)["Id"].(string)

	movResB, err := env.svc.GetItems(ctx, userA.ID, devA, ipInfo, true, url.Values{"ParentId": {movLibB}})
	if err != nil {
		t.Fatalf("GetItems(B, movies): %v", err)
	}
	movItemsB := movResB["Items"].([]any)
	bFav := movItemsB[0].(map[string]any)
	bRes := movItemsB[1].(map[string]any)
	bDone := movItemsB[2].(map[string]any)

	if bFav["Id"] != vidFav || bRes["Id"] != vidRes || bDone["Id"] != vidDone {
		t.Fatalf("Primary switch failed to preserve Gateway IDs: got (%v, %v, %v), want (%s, %s, %s)",
			bFav["Id"], bRes["Id"], bDone["Id"], vidFav, vidRes, vidDone)
	}
	if bFav["UserData"].(map[string]any)["IsFavorite"] != true {
		t.Fatalf("ServerB movFav lost IsFavorite=true: %+v", bFav["UserData"])
	}
	if int64Val(bRes["UserData"].(map[string]any)["PlaybackPositionTicks"]) != pos35m {
		t.Fatalf("ServerB movRes lost PlaybackPositionTicks=%d: %+v", pos35m, bRes["UserData"])
	}
	if bDone["UserData"].(map[string]any)["Played"] != true {
		t.Fatalf("ServerB movDone lost Played=true: %+v", bDone["UserData"])
	}

	// Verify TV Series + Episodes deduplicated onto ServerB as well.
	tvResB, err := env.svc.GetItems(ctx, userA.ID, devA, ipInfo, true, url.Values{"ParentId": {tvLibB}})
	if err != nil {
		t.Fatalf("GetItems(B, tv): %v", err)
	}
	if gotSer := tvResB["Items"].([]any)[0].(map[string]any)["Id"]; gotSer != vidSer {
		t.Fatalf("ServerB Series Gateway ID changed: got %v, want %s", gotSer, vidSer)
	}

	// Verify GetResume, GetNextUp, and Filters=IsFavorite remain 100% intact after Primary Catalog switch!
	resumeAfter, err := env.svc.GetResume(ctx, userA.ID, devA, ipInfo, nil)
	if err != nil {
		t.Fatalf("GetResume(after switch): %v", err)
	}
	if ids := fedExtractItemIDs(t, resumeAfter); len(ids) != 1 || ids[0] != vidRes {
		t.Fatalf("GetResume after switch expected [%s], got %v", vidRes, ids)
	}

	nextUpAfter, err := env.svc.GetNextUp(ctx, userA.ID, devA, ipInfo, nil)
	if err != nil {
		t.Fatalf("GetNextUp(after switch): %v", err)
	}
	if ids := fedExtractItemIDs(t, nextUpAfter); len(ids) != 1 || ids[0] != vidEp2 {
		t.Fatalf("GetNextUp after switch expected S01E02 [%s], got %v", vidEp2, ids)
	}

	favAfter, err := env.svc.GetItems(ctx, userA.ID, devA, ipInfo, true, url.Values{"Filters": {"IsFavorite"}})
	if err != nil {
		t.Fatalf("GetItems(Filters=IsFavorite after switch): %v", err)
	}
	if ids := fedExtractItemIDs(t, favAfter); len(ids) != 1 || ids[0] != vidFav {
		t.Fatalf("Filters=IsFavorite after switch expected [%s], got %v", vidFav, ids)
	}
}

// 5. Local User-State Filters NEVER Delegate Personal Filter Params to Upstream
func TestFederationLocalUserStateFiltersNeverDelegateToUpstream(t *testing.T) {
	env, _ := newUserStateTestEnv(t)
	ctx := context.Background()
	ipInfo := clientip.Info{ClientRealIP: "198.51.100.25"}

	userA, devA := env.createUserAndDevice(t, "nondel-alice", "infuse-nondel-a")
	movRT := int64(5400) * userstate.TicksPerSecond

	var (
		delegationViolations atomic.Int32
		sawNonPersonalFilter atomic.Bool
	)

	ts1111 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		for k, vals := range q {
			lk := strings.ToLower(k)
			if lk == "isfavorite" || lk == "isplayed" {
				delegationViolations.Add(1)
				t.Errorf("upstream received forbidden personal filter param %s=%v", k, vals)
			}
			if lk == "filters" {
				for _, raw := range vals {
					for _, tok := range strings.Split(raw, ",") {
						lt := strings.ToLower(strings.TrimSpace(tok))
						switch lt {
						case "isfavorite", "isfavoriteorlikes", "isresumable", "isplayed", "isunplayed":
							delegationViolations.Add(1)
							t.Errorf("upstream received forbidden personal Filters token %q in %q", tok, raw)
						case "isnotfolder":
							sawNonPersonalFilter.Store(true)
						}
					}
				}
			}
		}

		w.Header().Set("Content-Type", "application/json")
		p := r.URL.Path
		switch {
		case strings.HasSuffix(p, "/Views"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items":            []map[string]any{{"Id": "p-lib-mov", "Name": "Movies", "CollectionType": "movies", "Type": "CollectionFolder"}},
			})
		case strings.HasSuffix(p, "/Items"):
			// Deliberately mark Movie 1 as Played: true & IsFavorite: true on upstream!
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 4,
				"Items": []map[string]any{
					{
						"Id": "p-m1", "ParentId": "p-lib-mov", "Name": "Movie 1 Upstream Dirty", "Type": "Movie",
						"RunTimeTicks": movRT,
						"UserData":     map[string]any{"Played": true, "IsFavorite": true, "PlaybackPositionTicks": int64(999999999), "PlayCount": 7},
					},
					{
						"Id": "p-m2", "ParentId": "p-lib-mov", "Name": "Movie 2 Local Favorite", "Type": "Movie",
						"RunTimeTicks": movRT,
					},
					{
						"Id": "p-m3", "ParentId": "p-lib-mov", "Name": "Movie 3 Local Resumable", "Type": "Movie",
						"RunTimeTicks": movRT,
					},
					{
						"Id": "p-m4", "ParentId": "p-lib-mov", "Name": "Movie 4 Local Played", "Type": "Movie",
						"RunTimeTicks": movRT,
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts1111.Close()

	up1111, _ := env.createAuthorizedUpstream(t, userA, "1111", ts1111.URL, 10, "u-1111", "", "tok-1111", "u-1111")
	if err := env.store.SetPrimaryCatalog(ctx, up1111.ID); err != nil {
		t.Fatalf("SetPrimaryCatalog: %v", err)
	}

	// Browse 1111 first so m1..m4 are mapped to Gateway IDs.
	views, err := env.svc.GetViews(ctx, userA.ID, devA, ipInfo)
	if err != nil {
		t.Fatalf("GetViews: %v", err)
	}
	libID := views["Items"].([]any)[0].(map[string]any)["Id"].(string)
	browseRes, err := env.svc.GetItems(ctx, userA.ID, devA, ipInfo, true, url.Values{"ParentId": {libID}})
	if err != nil {
		t.Fatalf("GetItems(browse): %v", err)
	}
	allIDs := fedExtractItemIDs(t, browseRes)
	if len(allIDs) != 4 {
		t.Fatalf("expected 4 movies, got %v", allIDs)
	}
	m1, m2, m3, m4 := allIDs[0], allIDs[1], allIDs[2], allIDs[3]

	// Set User A's local state: m2 Favorite, m3 Resumable (15m), m4 Played, m1 untouched!
	if _, err := env.svc.SetFavorite(ctx, userA.ID, devA, ipInfo, m2, true); err != nil {
		t.Fatalf("SetFavorite(m2): %v", err)
	}
	if err := env.svc.RecordDirectPlaybackEvent(ctx, userA.ID, devA, m3, "", "/Progress", 15*60*userstate.TicksPerSecond, false); err != nil {
		t.Fatalf("RecordDirectPlaybackEvent(m3): %v", err)
	}
	if _, err := env.svc.SetPlayed(ctx, userA.ID, devA, ipInfo, m4, true); err != nil {
		t.Fatalf("SetPlayed(m4): %v", err)
	}

	// 1. Filters=IsFavorite -> strictly [m2] (never m1 despite upstream IsFavorite=true!)
	resFav, err := env.svc.GetItems(ctx, userA.ID, devA, ipInfo, true, url.Values{"Filters": {"IsFavorite"}})
	if err != nil {
		t.Fatalf("GetItems(Filters=IsFavorite): %v", err)
	}
	if ids := fedExtractItemIDs(t, resFav); strings.Join(ids, ",") != m2 {
		t.Fatalf("Filters=IsFavorite = %v, want [%s]", ids, m2)
	}

	// 2. Filters=IsResumable -> strictly [m3]
	resResum, err := env.svc.GetItems(ctx, userA.ID, devA, ipInfo, true, url.Values{"Filters": {"IsResumable"}})
	if err != nil {
		t.Fatalf("GetItems(Filters=IsResumable): %v", err)
	}
	if ids := fedExtractItemIDs(t, resResum); strings.Join(ids, ",") != m3 {
		t.Fatalf("Filters=IsResumable = %v, want [%s]", ids, m3)
	}

	// 3. Filters=IsPlayed -> strictly [m4] (never m1 despite upstream Played=true!)
	resPlayed, err := env.svc.GetItems(ctx, userA.ID, devA, ipInfo, true, url.Values{"Filters": {"IsPlayed"}})
	if err != nil {
		t.Fatalf("GetItems(Filters=IsPlayed): %v", err)
	}
	if ids := fedExtractItemIDs(t, resPlayed); strings.Join(ids, ",") != m4 {
		t.Fatalf("Filters=IsPlayed = %v, want [%s]", ids, m4)
	}

	// 4. Filters=IsUnplayed,IsNotFolder -> forwards Filters=IsNotFolder (NO IsUnplayed!), excludes local m4,
	//    and INCLUDES m1 with clean local UserData (Played=false, IsFavorite=false)!
	resUnplayed, err := env.svc.GetItems(ctx, userA.ID, devA, ipInfo, true, url.Values{
		"ParentId": {libID},
		"Filters":  {"IsUnplayed,IsNotFolder"},
	})
	if err != nil {
		t.Fatalf("GetItems(Filters=IsUnplayed): %v", err)
	}
	wantUnplayed := strings.Join([]string{m1, m2, m3}, ",")
	if ids := fedExtractItemIDs(t, resUnplayed); strings.Join(ids, ",") != wantUnplayed {
		t.Fatalf("Filters=IsUnplayed = %v, want [%s]", ids, wantUnplayed)
	}
	assertFederationCleanUserData(t, resUnplayed["Items"].([]any)[0].(map[string]any), "m1 in IsUnplayed result")
	if !sawNonPersonalFilter.Load() {
		t.Fatal("expected non-personal Filters token IsNotFolder to be preserved when fetching catalog for IsUnplayed")
	}

	// 5. Standalone boolean params IsFavorite=true & IsPlayed=false never delegate to upstream either!
	resFavBool, err := env.svc.GetItems(ctx, userA.ID, devA, ipInfo, true, url.Values{"IsFavorite": {"true"}})
	if err != nil {
		t.Fatalf("GetItems(IsFavorite=true): %v", err)
	}
	if ids := fedExtractItemIDs(t, resFavBool); strings.Join(ids, ",") != m2 {
		t.Fatalf("IsFavorite=true = %v, want [%s]", ids, m2)
	}

	resUnplayedBool, err := env.svc.GetItems(ctx, userA.ID, devA, ipInfo, true, url.Values{
		"ParentId": {libID},
		"IsPlayed": {"false"},
	})
	if err != nil {
		t.Fatalf("GetItems(IsPlayed=false): %v", err)
	}
	if ids := fedExtractItemIDs(t, resUnplayedBool); strings.Join(ids, ",") != wantUnplayed {
		t.Fatalf("IsPlayed=false = %v, want [%s]", ids, wantUnplayed)
	}

	if delegationViolations.Load() != 0 {
		t.Fatalf("upstream received %d forbidden personal-state filter delegations", delegationViolations.Load())
	}
}
