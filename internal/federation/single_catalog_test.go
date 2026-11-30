package federation

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"relay/internal/clientip"
	"relay/internal/config"
	"relay/internal/scheduler"
)

func boolPtr(v bool) *bool { return &v }

func TestSingleCatalogBrowsingIsolationAndEndpoints(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	ipInfo := clientip.Info{ClientRealIP: "198.51.100.11"}
	alice, dev := env.createUserAndDevice(t, "alice-sc", "infuse-sc")

	var hitsPrimary, hitsSecondary, hitsDisabledSearch atomic.Int32

	tsPrimary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsPrimary.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users/u-p/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 2,
				"Items": []map[string]any{
					{"Id": "p-lib-mov", "Name": "1111 电影", "CollectionType": "movies", "Type": "CollectionFolder"},
					{"Id": "p-lib-tv", "Name": "1111 剧集", "CollectionType": "tvshows", "Type": "CollectionFolder"},
				},
			})
		case "/emby/Users/u-p/Items":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items": []map[string]any{
					{
						"Id": "p-mov-1", "ParentId": "p-lib-mov", "Name": "Primary Movie",
						"Type": "Movie", "ProductionYear": 2025,
						"ProviderIds": map[string]any{"Tmdb": "55001"},
					},
				},
			})
		case "/emby/Users/u-p/Items/p-mov-1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": "p-mov-1", "Name": "Primary Movie", "Type": "Movie",
				"Overview": "Wall preview overview", "ImageTags": map[string]any{"Primary": "tag-p"},
			})
		case "/emby/Users/u-p/Items/Latest":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"Id": "p-mov-1", "Name": "Primary Movie", "Type": "Movie"},
			})
		case "/emby/Users/u-p/Items/Resume":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items":            []map[string]any{{"Id": "p-mov-1", "Name": "Primary Movie", "Type": "Movie"}},
			})
		case "/emby/Shows/NextUp":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items":            []map[string]any{{"Id": "p-ep-1", "Name": "Ep 1", "Type": "Episode"}},
			})
		case "/emby/Genres":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items":            []map[string]any{{"Id": "g-scifi", "Name": "Sci-Fi", "Type": "Genre"}},
			})
		case "/emby/Genres/Sci-Fi":
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "g-scifi", "Name": "Sci-Fi", "Type": "Genre"})
		case "/emby/Persons":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items":            []map[string]any{{"Id": "per-1", "Name": "Director A", "Type": "Person"}},
			})
		case "/emby/Persons/Director A":
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "per-1", "Name": "Director A", "Type": "Person"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer tsPrimary.Close()

	tsSecondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsSecondary.Add(1)
		http.Error(w, "secondary must not be called during catalog browse", http.StatusInternalServerError)
	}))
	defer tsSecondary.Close()

	tsNoSearch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsDisabledSearch.Add(1)
		http.Error(w, "disabled search upstream must not be called", http.StatusInternalServerError)
	}))
	defer tsNoSearch.Close()

	upPrimary, _ := env.createAuthorizedUpstream(t, alice, "1111", tsPrimary.URL, 10, "u1", "", "tok-p", "u-p")
	upSec, _ := env.createAuthorizedUpstream(t, alice, "UHD", tsSecondary.URL, 20, "u2", "", "tok-s", "u-s")
	upNoSearch, _ := env.createAuthorizedUpstream(t, alice, "DisabledSearch", tsNoSearch.URL, 30, "u3", "", "tok-n", "u-n")
	if err := env.store.SetPrimaryCatalog(ctx, upPrimary.ID); err != nil {
		t.Fatalf("SetPrimaryCatalog: %v", err)
	}
	if _, err := env.store.UpdateUpstreamRoles(ctx, upSec.ID, boolPtr(false), boolPtr(true), boolPtr(true)); err != nil {
		t.Fatalf("UpdateUpstreamRoles(upSec): %v", err)
	}
	if _, err := env.store.UpdateUpstreamRoles(ctx, upNoSearch.ID, boolPtr(false), boolPtr(false), boolPtr(false)); err != nil {
		t.Fatalf("UpdateUpstreamRoles(upNoSearch): %v", err)
	}

	views, err := env.svc.GetViews(ctx, alice.ID, dev, ipInfo)
	if err != nil {
		t.Fatalf("GetViews: %v", err)
	}
	viewList := views["Items"].([]any)
	if len(viewList) != 2 || viewList[0].(map[string]any)["Name"] != "1111 电影" {
		t.Fatalf("expected strictly Primary Catalog views, got %+v", viewList)
	}
	movLibID := viewList[0].(map[string]any)["Id"].(string)

	items, err := env.svc.GetItems(ctx, alice.ID, dev, ipInfo, true, url.Values{"ParentId": {movLibID}})
	if err != nil {
		t.Fatalf("GetItems browse: %v", err)
	}
	movVID := items["Items"].([]any)[0].(map[string]any)["Id"].(string)

	// Wall prefetch GetItem with limited Fields (no MediaSources) must NOT fan out to secondary upstreams!
	if _, err := env.svc.GetItem(ctx, alice.ID, dev, ipInfo, movVID, url.Values{"Fields": {"Overview,ImageTags"}}); err != nil {
		t.Fatalf("GetItem wall prefetch: %v", err)
	}
	if _, err := env.svc.GetLatest(ctx, alice.ID, dev, ipInfo, nil); err != nil {
		t.Fatalf("GetLatest: %v", err)
	}
	if _, err := env.svc.GetResume(ctx, alice.ID, dev, ipInfo, nil); err != nil {
		t.Fatalf("GetResume: %v", err)
	}
	if _, err := env.svc.GetNextUp(ctx, alice.ID, dev, ipInfo, nil); err != nil {
		t.Fatalf("GetNextUp: %v", err)
	}
	if genres, err := env.svc.GetGenres(ctx, alice.ID, dev, ipInfo, nil); err != nil || len(genres["Items"].([]any)) != 1 {
		t.Fatalf("GetGenres: res=%+v err=%v", genres, err)
	}
	if genre, err := env.svc.GetGenreByName(ctx, alice.ID, dev, ipInfo, "Sci-Fi", nil); err != nil || genre["Name"] != "Sci-Fi" {
		t.Fatalf("GetGenreByName: res=%+v err=%v", genre, err)
	}
	if persons, err := env.svc.GetPersons(ctx, alice.ID, dev, ipInfo, nil); err != nil || len(persons["Items"].([]any)) != 1 {
		t.Fatalf("GetPersons: res=%+v err=%v", persons, err)
	}
	if person, err := env.svc.GetPersonByName(ctx, alice.ID, dev, ipInfo, "Director A", nil); err != nil || person["Name"] != "Director A" {
		t.Fatalf("GetPersonByName: res=%+v err=%v", person, err)
	}

	if hitsSecondary.Load() != 0 || hitsDisabledSearch.Load() != 0 {
		t.Fatalf("normal browsing leaked requests to secondary upstreams: sec=%d disabled=%d",
			hitsSecondary.Load(), hitsDisabledSearch.Load())
	}
	// Primary catalog handles all 8 catalog browse calls (Views, Items, GetItem, Latest, Genres, GenreByName,
	// Persons, PersonByName), while Resume & NextUp are served purely from Relay's local SQLite state.
	if hitsPrimary.Load() < 8 {
		t.Fatalf("expected primary catalog to handle all browse calls, got hits=%d", hitsPrimary.Load())
	}

	health, err := env.store.GetUpstreamHealth(ctx, upPrimary.ID)
	if err != nil || health == nil || health.Status != "online" {
		t.Fatalf("expected Primary Catalog online health with recorded API telemetry, got %+v (err=%v)", health, err)
	}
}

func TestSingleCatalogFederatedSearchAndExclusiveNonPrimaryLifecycle(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	ipInfo := clientip.Info{ClientRealIP: "198.51.100.12"}
	alice, dev := env.createUserAndDevice(t, "alice-excl", "senplayer-excl")

	var noSearchHits atomic.Int32

	tsPrimary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users/u-p/Items":
			_ = json.NewEncoder(w).Encode(map[string]any{"TotalRecordCount": 0, "Items": []any{}})
		case "/emby/Search/Hints":
			_ = json.NewEncoder(w).Encode(map[string]any{"TotalRecordCount": 0, "SearchHints": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer tsPrimary.Close()

	tsSecondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users/u-s/Items":
			st := strings.ToLower(r.URL.Query().Get("SearchTerm"))
			if strings.Contains(st, "exclusive") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"TotalRecordCount": 2,
					"Items": []map[string]any{
						{
							"Id": "s-mov-excl", "Name": "Exclusive 4K Film", "Type": "Movie",
							"ProductionYear": 2026, "ProviderIds": map[string]any{"Tmdb": "77001"},
							"ImageTags": map[string]any{"Primary": "img-excl-mov"},
							"MediaSources": []map[string]any{{
								"Id": "s-ms-excl", "Container": "mkv", "Bitrate": 32000000,
								"MediaStreams": []map[string]any{
									{"Type": "Video", "Width": 3840, "Height": 2160, "Codec": "hevc", "VideoRangeType": "DOVI"},
									{"Type": "Audio", "Codec": "eac3"},
								},
							}},
						},
						{
							"Id": "s-series-excl", "Name": "Exclusive Drama", "Type": "Series",
							"ProductionYear": 2026, "ProviderIds": map[string]any{"Tmdb": "77002"},
							"ImageTags": map[string]any{"Primary": "img-excl-ser"},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"TotalRecordCount": 0, "Items": []any{}})
		case "/emby/Users/u-s/Items/s-mov-excl":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": "s-mov-excl", "Name": "Exclusive 4K Film", "Type": "Movie",
				"Overview": "Only available on secondary upstream",
				"MediaSources": []map[string]any{{
					"Id": "s-ms-excl", "Container": "mkv", "Bitrate": 32000000,
					"MediaStreams": []map[string]any{
						{"Type": "Video", "Width": 3840, "Height": 2160, "Codec": "hevc", "VideoRangeType": "DOVI"},
					},
				}},
			})
		case "/emby/Shows/s-series-excl/Seasons":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items": []map[string]any{
					{"Id": "s-s1", "SeriesId": "s-series-excl", "Name": "Season 1", "Type": "Season", "IndexNumber": 1},
				},
			})
		case "/emby/Shows/s-series-excl/Episodes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items": []map[string]any{
					{
						"Id": "s-s1e1", "SeriesId": "s-series-excl", "SeasonId": "s-s1",
						"Name": "Pilot", "Type": "Episode", "ParentIndexNumber": 1, "IndexNumber": 1,
					},
				},
			})
		case "/emby/Items/s-mov-excl/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"PlaySessionId": "up-ps-mov",
				"MediaSources":  []map[string]any{{"Id": "s-ms-excl", "Container": "mkv", "Bitrate": 32000000}},
			})
		case "/emby/Items/s-s1e1/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"PlaySessionId": "up-ps-ep",
				"MediaSources":  []map[string]any{{"Id": "s-ms-ep", "Container": "mkv", "Bitrate": 18000000}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer tsSecondary.Close()

	tsNoSearch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		noSearchHits.Add(1)
		http.Error(w, "search_enabled=false must never be queried by search", http.StatusInternalServerError)
	}))
	defer tsNoSearch.Close()

	upPrimary, _ := env.createAuthorizedUpstream(t, alice, "1111", tsPrimary.URL, 10, "u1", "", "tok-p", "u-p")
	upSec, _ := env.createAuthorizedUpstream(t, alice, "SecondaryUHD", tsSecondary.URL, 20, "u2", "", "tok-s", "u-s")
	upNoSearch, _ := env.createAuthorizedUpstream(t, alice, "NoSearch", tsNoSearch.URL, 30, "u3", "", "tok-n", "u-n")
	if err := env.store.SetPrimaryCatalog(ctx, upPrimary.ID); err != nil {
		t.Fatalf("SetPrimaryCatalog: %v", err)
	}
	if _, err := env.store.UpdateUpstreamRoles(ctx, upNoSearch.ID, boolPtr(false), boolPtr(false), boolPtr(true)); err != nil {
		t.Fatalf("UpdateUpstreamRoles: %v", err)
	}

	searchRes, err := env.svc.GetItems(ctx, alice.ID, dev, ipInfo, true, url.Values{
		"SearchTerm": {"Exclusive"},
		"Recursive":  {"true"},
	})
	if err != nil {
		t.Fatalf("federated search: %v", err)
	}
	if noSearchHits.Load() != 0 {
		t.Fatalf("search_enabled=false upstream was queried %d time(s)", noSearchHits.Load())
	}
	var movVID, seriesVID string
	for _, elem := range searchRes["Items"].([]any) {
		m := elem.(map[string]any)
		switch m["Name"] {
		case "Exclusive 4K Film":
			movVID = m["Id"].(string)
		case "Exclusive Drama":
			seriesVID = m["Id"].(string)
		}
	}
	if movVID == "" || seriesVID == "" {
		t.Fatalf("expected both exclusive movie and series in federated search, got %+v", searchRes)
	}

	// Detail, Image candidates, Playback on exclusive Movie
	detail, err := env.svc.GetItem(ctx, alice.ID, dev, ipInfo, movVID, nil)
	if err != nil || detail["Overview"] != "Only available on secondary upstream" {
		t.Fatalf("exclusive movie GetItem failed: %+v err=%v", detail, err)
	}
	imgCands, err := env.svc.ResolveItemImageCandidates(ctx, alice.ID, dev, ipInfo, movVID)
	if err != nil || len(imgCands) != 1 || imgCands[0].CallContext.Upstream.ID != upSec.ID {
		t.Fatalf("exclusive movie image candidates unexpected: %+v err=%v", imgCands, err)
	}
	pbMov, err := env.svc.ResolvePlayback(ctx, alice.ID, dev, ipInfo, movVID, nil, nil, "")
	if err != nil || pbMov.Session.UpstreamID != upSec.ID {
		t.Fatalf("exclusive movie ResolvePlayback failed: %+v err=%v", pbMov, err)
	}
	_, _ = env.sessMgr.Stop(ctx, pbMov.Session.ID, alice.ID, 0)

	// Seasons, Episodes, Playback on exclusive Series
	seasons, err := env.svc.GetSeasons(ctx, alice.ID, dev, ipInfo, seriesVID, nil)
	if err != nil || len(seasons["Items"].([]any)) != 1 {
		t.Fatalf("exclusive series GetSeasons failed: %+v err=%v", seasons, err)
	}
	seasonVID := seasons["Items"].([]any)[0].(map[string]any)["Id"].(string)
	eps, err := env.svc.GetEpisodes(ctx, alice.ID, dev, ipInfo, seriesVID, url.Values{"SeasonId": {seasonVID}})
	if err != nil || len(eps["Items"].([]any)) != 1 {
		t.Fatalf("exclusive series GetEpisodes failed: %+v err=%v", eps, err)
	}
	epVID := eps["Items"].([]any)[0].(map[string]any)["Id"].(string)
	pbEp, err := env.svc.ResolvePlayback(ctx, alice.ID, dev, ipInfo, epVID, nil, nil, "")
	if err != nil || pbEp.Session.UpstreamID != upSec.ID {
		t.Fatalf("exclusive episode ResolvePlayback failed: %+v err=%v", pbEp, err)
	}
	_, _ = env.sessMgr.Stop(ctx, pbEp.Session.ID, alice.ID, 0)
}

func TestSingleCatalogOnDemandResolutionAndSmartAutoPolicies(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	ipInfo := clientip.Info{ClientRealIP: "198.51.100.13"}
	alice, dev := env.createUserAndDevice(t, "alice-sched", "infuse-sched")

	var (
		modeMu      sync.RWMutex
		currentMode = scheduler.ModeBalanced
	)
	env.svc.SetSchedulerPolicyProvider(func() string {
		modeMu.RLock()
		defer modeMu.RUnlock()
		return currentMode
	}, config.Default().Scheduler.Weights)

	var secSearchHits, noPlaybackHits atomic.Int32

	tsPrimary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users/u-p/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 2,
				"Items": []map[string]any{
					{"Id": "p-mov-lib", "Name": "1111 Movies", "CollectionType": "movies", "Type": "CollectionFolder"},
					{"Id": "p-tv-lib", "Name": "1111 TV", "CollectionType": "tvshows", "Type": "CollectionFolder"},
				},
			})
		case "/emby/Users/u-p/Items":
			pid := r.URL.Query().Get("ParentId")
			switch pid {
			case "p-mov-lib":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"TotalRecordCount": 1,
					"Items": []map[string]any{{
						"Id": "p-shared-mov", "ParentId": "p-mov-lib", "Name": "Shared Movie",
						"Type": "Movie", "ProductionYear": 2024, "ProviderIds": map[string]any{"Tmdb": "99001"},
					}},
				})
			case "p-tv-lib":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"TotalRecordCount": 1,
					"Items": []map[string]any{{
						"Id": "p-shared-ser", "ParentId": "p-tv-lib", "Name": "Shared Series",
						"Type": "Series", "ProductionYear": 2023, "ProviderIds": map[string]any{"Tmdb": "88001"},
					}},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"TotalRecordCount": 0, "Items": []any{}})
			}
		case "/emby/Users/u-p/Items/p-shared-mov":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": "p-shared-mov", "Name": "Shared Movie", "Type": "Movie",
				"ProductionYear": 2024, "ProviderIds": map[string]any{"Tmdb": "99001"},
				"MediaSources": []map[string]any{{
					"Id": "p-ms-1080", "Container": "mp4", "Bitrate": 6_000_000, "SupportsDirectPlay": true,
					"MediaStreams": []map[string]any{
						{"Type": "Video", "Width": 1920, "Height": 1080, "Codec": "h264", "VideoRangeType": "SDR"},
					},
				}},
			})
		case "/emby/Items/p-shared-mov/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"PlaySessionId": "p-ps-mov",
				"MediaSources": []map[string]any{{
					"Id": "p-ms-1080", "Container": "mp4", "Bitrate": 6_000_000, "SupportsDirectPlay": true,
					"MediaStreams": []map[string]any{
						{"Type": "Video", "Width": 1920, "Height": 1080, "Codec": "h264", "VideoRangeType": "SDR"},
					},
				}},
			})
		case "/emby/Shows/p-shared-ser/Seasons":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items":            []map[string]any{{"Id": "p-s1", "SeriesId": "p-shared-ser", "Name": "Season 1", "Type": "Season", "IndexNumber": 1}},
			})
		case "/emby/Shows/p-shared-ser/Episodes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items": []map[string]any{{
					"Id": "p-s1e1", "SeriesId": "p-shared-ser", "SeasonId": "p-s1",
					"Name": "Episode One", "Type": "Episode", "ParentIndexNumber": 1, "IndexNumber": 1,
					"MediaSources": []map[string]any{{
						"Id": "p-ep-ms", "Container": "mp4", "Bitrate": 5_000_000,
						"MediaStreams": []map[string]any{{"Type": "Video", "Width": 1920, "Height": 1080, "Codec": "h264"}},
					}},
				}},
			})
		case "/emby/Items/p-s1e1/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"PlaySessionId": "p-ps-ep",
				"MediaSources": []map[string]any{{
					"Id": "p-ep-ms", "Container": "mp4", "Bitrate": 5_000_000,
					"MediaStreams": []map[string]any{{"Type": "Video", "Width": 1920, "Height": 1080, "Codec": "h264"}},
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer tsPrimary.Close()

	tsSecondaryUHD := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users/u-s/Items":
			secSearchHits.Add(1)
			st := strings.ToLower(r.URL.Query().Get("SearchTerm"))
			switch {
			case strings.Contains(st, "shared movie"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"TotalRecordCount": 1,
					"Items": []map[string]any{{
						"Id": "s-shared-mov", "Name": "Shared Movie", "Type": "Movie",
						"ProductionYear": 2024, "ProviderIds": map[string]any{"Tmdb": "99001"},
						"MediaSources": []map[string]any{{
							"Id": "s-ms-4kdv", "Container": "mkv", "Bitrate": 32_000_000, "SupportsDirectPlay": true,
							"MediaStreams": []map[string]any{
								{"Type": "Video", "Width": 3840, "Height": 2160, "Codec": "hevc", "VideoRangeType": "DOVI"},
								{"Type": "Audio", "Codec": "truehd"},
							},
						}},
					}},
				})
			case strings.Contains(st, "shared series"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"TotalRecordCount": 1,
					"Items": []map[string]any{{
						"Id": "s-shared-ser", "Name": "Shared Series", "Type": "Series",
						"ProductionYear": 2023, "ProviderIds": map[string]any{"Tmdb": "88001"},
					}},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"TotalRecordCount": 0, "Items": []any{}})
			}
		case "/emby/Users/u-s/Items/s-shared-mov":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": "s-shared-mov", "Name": "Shared Movie", "Type": "Movie",
				"ProductionYear": 2024, "ProviderIds": map[string]any{"Tmdb": "99001"},
				"MediaSources": []map[string]any{{
					"Id": "s-ms-4kdv", "Container": "mkv", "Bitrate": 32_000_000, "SupportsDirectPlay": true,
					"MediaStreams": []map[string]any{
						{"Type": "Video", "Width": 3840, "Height": 2160, "Codec": "hevc", "VideoRangeType": "DOVI"},
					},
				}},
			})
		case "/emby/Items/s-shared-mov/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"PlaySessionId": "s-ps-mov",
				"MediaSources": []map[string]any{{
					"Id": "s-ms-4kdv", "Container": "mkv", "Bitrate": 32_000_000, "SupportsDirectPlay": true,
					"MediaStreams": []map[string]any{
						{"Type": "Video", "Width": 3840, "Height": 2160, "Codec": "hevc", "VideoRangeType": "DOVI"},
					},
				}},
			})
		case "/emby/Shows/s-shared-ser/Episodes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items": []map[string]any{{
					"Id": "s-s1e1", "SeriesId": "s-shared-ser", "Name": "Episode One",
					"Type": "Episode", "ParentIndexNumber": 1, "IndexNumber": 1,
					"MediaSources": []map[string]any{{
						"Id": "s-ep-ms-4k", "Container": "mkv", "Bitrate": 24_000_000, "SupportsDirectPlay": true,
						"MediaStreams": []map[string]any{{"Type": "Video", "Width": 3840, "Height": 2160, "Codec": "hevc", "VideoRangeType": "HDR10"}},
					}},
				}},
			})
		case "/emby/Items/s-s1e1/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"PlaySessionId": "s-ps-ep",
				"MediaSources": []map[string]any{{
					"Id": "s-ep-ms-4k", "Container": "mkv", "Bitrate": 24_000_000, "SupportsDirectPlay": true,
					"MediaStreams": []map[string]any{{"Type": "Video", "Width": 3840, "Height": 2160, "Codec": "hevc", "VideoRangeType": "HDR10"}},
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer tsSecondaryUHD.Close()

	tsNoPlayback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		noPlaybackHits.Add(1)
		http.Error(w, "playback_enabled=false must never be queried by source resolver", http.StatusInternalServerError)
	}))
	defer tsNoPlayback.Close()

	upPrimary, _ := env.createAuthorizedUpstream(t, alice, "1111", tsPrimary.URL, 10, "u1", "", "tok-p", "u-p")
	upSecUHD, _ := env.createAuthorizedUpstream(t, alice, "UHD", tsSecondaryUHD.URL, 20, "u2", "", "tok-s", "u-s")
	upNoPB, _ := env.createAuthorizedUpstream(t, alice, "NoPlayback", tsNoPlayback.URL, 5, "u3", "", "tok-n", "u-n")
	if err := env.store.SetPrimaryCatalog(ctx, upPrimary.ID); err != nil {
		t.Fatalf("SetPrimaryCatalog: %v", err)
	}
	if _, err := env.store.UpdateUpstreamRoles(ctx, upNoPB.ID, boolPtr(false), boolPtr(true), boolPtr(false)); err != nil {
		t.Fatalf("UpdateUpstreamRoles(upNoPB): %v", err)
	}

	// Seed equal baseline API latency so quality difference is clean in balanced mode.
	env.store.RecordUpstreamAPILatency(ctx, upPrimary.ID, 120, true, "", "")
	env.store.RecordUpstreamAPILatency(ctx, upSecUHD.ID, 120, true, "", "")

	// Browse Primary Catalog ONLY -> zero calls to SecondaryUHD!
	views, err := env.svc.GetViews(ctx, alice.ID, dev, ipInfo)
	if err != nil {
		t.Fatalf("GetViews: %v", err)
	}
	movLibID := views["Items"].([]any)[0].(map[string]any)["Id"].(string)
	tvLibID := views["Items"].([]any)[1].(map[string]any)["Id"].(string)

	movItems, err := env.svc.GetItems(ctx, alice.ID, dev, ipInfo, true, url.Values{"ParentId": {movLibID}})
	if err != nil {
		t.Fatalf("GetItems(movies): %v", err)
	}
	movVID := movItems["Items"].([]any)[0].(map[string]any)["Id"].(string)
	if secSearchHits.Load() != 0 {
		t.Fatalf("normal catalog browse hit SecondaryUHD %d times", secSearchHits.Load())
	}

	// Opening full Detail triggers on-demand ResolveCrossUpstreamSources!
	detail, err := env.svc.GetItem(ctx, alice.ID, dev, ipInfo, movVID, nil)
	if err != nil {
		t.Fatalf("GetItem full detail: %v", err)
	}
	if secSearchHits.Load() == 0 {
		t.Fatalf("expected on-demand source resolver to query SecondaryUHD on full detail open")
	}
	if noPlaybackHits.Load() != 0 {
		t.Fatalf("playback_enabled=false upstream was queried %d times by source resolver", noPlaybackHits.Load())
	}
	detailSources, _ := detail["MediaSources"].([]any)
	if len(detailSources) < 2 {
		t.Fatalf("expected detail MediaSources merged from 1111 + UHD (>=2), got %d (%+v)", len(detailSources), detailSources)
	}

	// 1. Default Smart Auto (balanced): 1111 does NOT get artificial primary bias; 4K DV on SecondaryUHD beats 1080P on 1111!
	pbBalanced, err := env.svc.ResolvePlayback(ctx, alice.ID, dev, ipInfo, movVID, nil, nil, "")
	if err != nil {
		t.Fatalf("ResolvePlayback(balanced): %v", err)
	}
	if pbBalanced.Session.UpstreamID != upSecUHD.ID {
		t.Fatalf("expected balanced Smart Auto to pick 4K DV SecondaryUHD (%s) over 1080P Primary 1111 (%s), got %s (reason=%s)",
			upSecUHD.ID, upPrimary.ID, pbBalanced.Session.UpstreamID, pbBalanced.Decision.Reason)
	}
	_, _ = env.sessMgr.Stop(ctx, pbBalanced.Session.ID, alice.ID, 0)

	msRecs, msErr := env.store.ListMediaSourcesByVirtualItemID(ctx, movVID)
	if msErr != nil {
		t.Fatalf("ListMediaSourcesByVirtualItemID: %v", msErr)
	}
	primaryMSID := ""
	for _, rec := range msRecs {
		if rec.UpstreamID == upPrimary.ID {
			primaryMSID = rec.ID
			break
		}
	}
	if primaryMSID == "" {
		t.Fatalf("expected a persisted MediaSource for Primary 1111 on %s", movVID)
	}
	// Explicit MediaSourceId selection (e.g. picking a specific upstream/encode in SenPlayer/Infuse)
	// must honor ModeSelect and bind to that exact upstream!
	pbManual, err := env.svc.ResolvePlayback(ctx, alice.ID, dev, ipInfo, movVID,
		url.Values{"MediaSourceId": {primaryMSID}},
		[]byte(`{"MediaSourceId":"`+primaryMSID+`"}`),
		"",
	)
	if err != nil {
		t.Fatalf("ResolvePlayback(explicit MediaSourceId): %v", err)
	}
	if pbManual.Session.UpstreamID != upPrimary.ID {
		t.Fatalf("explicit MediaSourceId selection must route to chosen upstream (%s), got %s reason=%s",
			upPrimary.ID, pbManual.Session.UpstreamID, pbManual.Decision.Reason)
	}
	if pbManual.Decision.Mode != scheduler.ModeSelect {
		t.Fatalf("explicit MediaSourceId must use ModeSelect, got %s", pbManual.Decision.Mode)
	}
	_, _ = env.sessMgr.Stop(ctx, pbManual.Session.ID, alice.ID, 0)


	// 2. primary_first: Primary Catalog 1111 wins!
	modeMu.Lock()
	currentMode = scheduler.ModePrimaryFirst
	modeMu.Unlock()
	pbPrimaryFirst, err := env.svc.ResolvePlayback(ctx, alice.ID, dev, ipInfo, movVID, nil, nil, "")
	if err != nil {
		t.Fatalf("ResolvePlayback(primary_first): %v", err)
	}
	if pbPrimaryFirst.Session.UpstreamID != upPrimary.ID {
		t.Fatalf("expected primary_first to select Primary 1111 (%s), got %s", upPrimary.ID, pbPrimaryFirst.Session.UpstreamID)
	}
	_, _ = env.sessMgr.Stop(ctx, pbPrimaryFirst.Session.ID, alice.ID, 0)

	// 3. quality_first: 4K DV SecondaryUHD wins!
	modeMu.Lock()
	currentMode = scheduler.ModeQualityFirst
	modeMu.Unlock()
	pbQualityFirst, err := env.svc.ResolvePlayback(ctx, alice.ID, dev, ipInfo, movVID, nil, nil, "")
	if err != nil {
		t.Fatalf("ResolvePlayback(quality_first): %v", err)
	}
	if pbQualityFirst.Session.UpstreamID != upSecUHD.ID {
		t.Fatalf("expected quality_first to select SecondaryUHD (%s), got %s", upSecUHD.ID, pbQualityFirst.Session.UpstreamID)
	}
	_, _ = env.sessMgr.Stop(ctx, pbQualityFirst.Session.ID, alice.ID, 0)

	// 4. speed_first: fast TTFB on Primary 1111 (25ms) beats slow SecondaryUHD (1800ms)!
	env.store.RecordUpstreamMediaTelemetry(ctx, upPrimary.ID, 25, true)
	env.store.RecordUpstreamMediaTelemetry(ctx, upSecUHD.ID, 1800, true)
	modeMu.Lock()
	currentMode = scheduler.ModeSpeedFirst
	modeMu.Unlock()
	pbSpeedFirst, err := env.svc.ResolvePlayback(ctx, alice.ID, dev, ipInfo, movVID, nil, nil, "")
	if err != nil {
		t.Fatalf("ResolvePlayback(speed_first): %v", err)
	}
	if pbSpeedFirst.Session.UpstreamID != upPrimary.ID {
		t.Fatalf("expected speed_first to select fast Primary 1111 (%s), got %s (reason=%s)",
			upPrimary.ID, pbSpeedFirst.Session.UpstreamID, pbSpeedFirst.Decision.Reason)
	}
	_, _ = env.sessMgr.Stop(ctx, pbSpeedFirst.Session.ID, alice.ID, 0)

	// 5. TV Episode on-demand resolution across upstreams!
	modeMu.Lock()
	currentMode = scheduler.ModeBalanced
	modeMu.Unlock()
	env.store.RecordUpstreamMediaTelemetry(ctx, upSecUHD.ID, 90, true)
	tvItems, err := env.svc.GetItems(ctx, alice.ID, dev, ipInfo, true, url.Values{"ParentId": {tvLibID}})
	if err != nil {
		t.Fatalf("GetItems(tv): %v", err)
	}
	seriesVID := tvItems["Items"].([]any)[0].(map[string]any)["Id"].(string)
	seasons, err := env.svc.GetSeasons(ctx, alice.ID, dev, ipInfo, seriesVID, nil)
	if err != nil {
		t.Fatalf("GetSeasons: %v", err)
	}
	seasonVID := seasons["Items"].([]any)[0].(map[string]any)["Id"].(string)
	eps, err := env.svc.GetEpisodes(ctx, alice.ID, dev, ipInfo, seriesVID, url.Values{"SeasonId": {seasonVID}})
	if err != nil {
		t.Fatalf("GetEpisodes: %v", err)
	}
	epVID := eps["Items"].([]any)[0].(map[string]any)["Id"].(string)

	pbEp, err := env.svc.ResolvePlayback(ctx, alice.ID, dev, ipInfo, epVID, nil, nil, "")
	if err != nil {
		t.Fatalf("ResolvePlayback(episode): %v", err)
	}
	epSources, _ := pbEp.Response["MediaSources"].([]any)
	if len(epSources) < 2 {
		t.Fatalf("expected episode on-demand resolution to merge both upstreams' sources (>=2), got %d (%+v)", len(epSources), epSources)
	}
	_, _ = env.sessMgr.Stop(ctx, pbEp.Session.ID, alice.ID, 0)
}

func TestSingleCatalogPrimarySwitchPreservesStateAndOfflineBehavior(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	ipInfo := clientip.Info{ClientRealIP: "198.51.100.14"}
	alice, dev := env.createUserAndDevice(t, "alice-sw", "infuse-sw")

	tsA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users/u-a/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items":            []map[string]any{{"Id": "a-lib", "Name": "ServerA Movies", "CollectionType": "movies", "Type": "CollectionFolder"}},
			})
		case "/emby/Users/u-a/Items":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items": []map[string]any{{
					"Id": "a-mov-1", "ParentId": "a-lib", "Name": "Identity Film", "Type": "Movie",
					"ProductionYear": 2025, "ProviderIds": map[string]any{"Tmdb": "66001"},
				}},
			})
		case "/emby/Search/Hints":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"SearchHints":      []map[string]any{{"ItemId": "a-mov-1", "Id": "a-mov-1", "Name": "Identity Film", "Type": "Movie", "ProductionYear": 2025}},
			})
		case "/emby/Users/u-a/FavoriteItems/a-mov-1":
			_ = json.NewEncoder(w).Encode(map[string]any{"IsFavorite": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer tsA.Close()

	tsB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users/u-b/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items":            []map[string]any{{"Id": "b-lib", "Name": "ServerB Cinema", "CollectionType": "movies", "Type": "CollectionFolder"}},
			})
		case "/emby/Users/u-b/Items":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items": []map[string]any{{
					"Id": "b-mov-99", "ParentId": "b-lib", "Name": "Identity Film", "Type": "Movie",
					"ProductionYear": 2025, "ProviderIds": map[string]any{"Tmdb": "66001"},
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))

	upA, _ := env.createAuthorizedUpstream(t, alice, "ServerA", tsA.URL, 10, "ua", "", "tok-a", "u-a")
	upB, _ := env.createAuthorizedUpstream(t, alice, "ServerB", tsB.URL, 20, "ub", "", "tok-b", "u-b")
	if err := env.store.SetPrimaryCatalog(ctx, upA.ID); err != nil {
		t.Fatalf("SetPrimaryCatalog(A): %v", err)
	}

	// Browse on Primary A -> mark favorite & record playback progress.
	viewsA, err := env.svc.GetViews(ctx, alice.ID, dev, ipInfo)
	if err != nil || viewsA["Items"].([]any)[0].(map[string]any)["Name"] != "ServerA Movies" {
		t.Fatalf("viewsA unexpected: %+v err=%v", viewsA, err)
	}
	itemsA, err := env.svc.GetItems(ctx, alice.ID, dev, ipInfo, true, url.Values{"ParentId": {viewsA["Items"].([]any)[0].(map[string]any)["Id"].(string)}})
	if err != nil {
		t.Fatalf("itemsA: %v", err)
	}
	movVID := itemsA["Items"].([]any)[0].(map[string]any)["Id"].(string)
	if _, err := env.svc.SetFavorite(ctx, alice.ID, dev, ipInfo, movVID, true); err != nil {
		t.Fatalf("SetFavorite: %v", err)
	}
	if err := env.store.UpsertPlaybackHistory(ctx, alice.ID, movVID, 900_000_000, false, true); err != nil {
		t.Fatalf("UpsertPlaybackHistory: %v", err)
	}

	// Switch Primary Catalog from A -> B without any library scan!
	if err := env.store.SetPrimaryCatalog(ctx, upB.ID); err != nil {
		t.Fatalf("SetPrimaryCatalog(B): %v", err)
	}
	env.cache.InvalidateAll()
	env.svc.InvalidateSourceResolverCache()

	viewsB, err := env.svc.GetViews(ctx, alice.ID, dev, ipInfo)
	if err != nil || viewsB["Items"].([]any)[0].(map[string]any)["Name"] != "ServerB Cinema" {
		t.Fatalf("expected switched Primary Catalog ServerB views, got %+v err=%v", viewsB, err)
	}
	itemsB, err := env.svc.GetItems(ctx, alice.ID, dev, ipInfo, true, url.Values{"ParentId": {viewsB["Items"].([]any)[0].(map[string]any)["Id"].(string)}})
	if err != nil {
		t.Fatalf("itemsB: %v", err)
	}
	itemB := itemsB["Items"].([]any)[0].(map[string]any)
	if itemB["Id"] != movVID {
		t.Fatalf("VirtualItemID changed after switching Primary Catalog! before=%q after=%q", movVID, itemB["Id"])
	}
	ud, _ := itemB["UserData"].(map[string]any)
	if fav, _ := ud["IsFavorite"].(bool); !fav {
		t.Fatalf("favorite lost after switching Primary Catalog! UserData=%+v", ud)
	}
	if pos := intVal(ud["PlaybackPositionTicks"]); pos != 900_000_000 {
		t.Fatalf("playback progress lost after switching Primary Catalog! got %d", pos)
	}

	// Take Primary Catalog B completely offline (ECONNREFUSED):
	// GetViews MUST return ErrPrimaryCatalogOffline (never silently fall back to A),
	// while federated Search MUST still succeed using surviving online ServerA!
	tsB.Close()
	env.cache.InvalidateAll()

	if _, err := env.svc.GetViews(ctx, alice.ID, dev, ipInfo); !errors.Is(err, ErrPrimaryCatalogOffline) {
		t.Fatalf("expected ErrPrimaryCatalogOffline when Primary B is down, got %v", err)
	}
	searchSurviving, err := env.svc.GetItems(ctx, alice.ID, dev, ipInfo, true, url.Values{"SearchTerm": {"Identity"}, "Recursive": {"true"}})
	if err != nil || len(searchSurviving["Items"].([]any)) != 1 {
		t.Fatalf("expected federated search to succeed via ServerA while Primary B is offline, got %+v (err=%v)", searchSurviving, err)
	}
}
