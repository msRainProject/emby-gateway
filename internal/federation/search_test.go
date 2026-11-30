package federation

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"relay/internal/clientip"
	"relay/internal/storage"
)

func TestFederatedSearchCollapsesLibrariesAndResolvesMultiSourcePlayback(t *testing.T) {
	ctx := context.Background()
	var upACalls, upBCalls atomic.Int32

	makeMockEmby := func(upName, itemID, title, orig string, year int, tmdb, streamTag string, counter *atomic.Int32) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/emby/Users/AuthenticateByName":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"AccessToken": "dev-tok-" + upName,
					"ServerId":    "srv-" + upName,
					"User":        map[string]any{"Id": "u1", "Name": "u1"},
				})
			case r.URL.Path == "/emby/Users/u1/Items" && r.URL.Query().Get("SearchTerm") != "":
				counter.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []any{
						map[string]any{
							"Id":             itemID,
							"Name":           title,
							"OriginalTitle":  orig,
							"Type":           "Movie",
							"MediaType":      "Video",
							"ProductionYear": year,
							"ProviderIds":    map[string]any{"Tmdb": tmdb},
							"ImageTags":      map[string]any{"Primary": "img-" + itemID},
						},
					},
					"TotalRecordCount": 1,
				})
			case r.URL.Path == "/emby/Items/"+itemID+"/PlaybackInfo" || r.URL.Path == "/emby/Users/u1/Items/"+itemID+"/PlaybackInfo":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"PlaySessionId": "ps-" + upName,
					"MediaSources": []any{
						map[string]any{
							"Id":                 "ms-" + upName,
							"Name":               upName + " " + streamTag,
							"Container":          "mkv",
							"Protocol":           "Http",
							"Bitrate":            20000000,
							"DirectStreamUrl":    "/emby/Videos/" + itemID + "/stream.mkv?Static=true&MediaSourceId=ms-" + upName,
							"SupportsDirectPlay": true,
							"MediaStreams": []any{
								map[string]any{"Type": "Video", "Codec": "hevc", "Width": 3840, "Height": 2160},
							},
						},
					},
				})
			case r.URL.Path == "/emby/Users/u1/Items/"+itemID:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Id":             itemID,
					"Name":           title,
					"OriginalTitle":  orig,
					"Type":           "Movie",
					"MediaType":      "Video",
					"ProductionYear": year,
					"ProviderIds":    map[string]any{"Tmdb": tmdb},
					"MediaSources": []any{
						map[string]any{
							"Id":        "ms-" + upName,
							"Name":      upName + " " + streamTag,
							"Container": "mkv",
							"Bitrate":   20000000,
							"MediaStreams": []any{
								map[string]any{"Type": "Video", "Codec": "hevc", "Width": 3840, "Height": 2160},
							},
						},
					},
				})
			default:
				http.NotFound(w, r)
			}
		}))
	}

	srvA := makeMockEmby("UpA", "up-a-100", "星际穿越", "Interstellar", 2014, "157336", "4K REMUX", &upACalls)
	defer srvA.Close()
	srvB := makeMockEmby("UpB", "up-b-200", "星際穿越", "Interstellar", 2014, "157336", "1080P", &upBCalls)
	defer srvB.Close()

	env := newTestEnv(t)
	alice, dev := env.createUserAndDevice(t, "alice", "dev-search-play")
	upA, _ := env.createAuthorizedUpstream(t, alice, "UpA", srvA.URL, 1, "u1", "pw", "tok-a", "u1")
	upB, _ := env.createAuthorizedUpstream(t, alice, "UpB", srvB.URL, 2, "u1", "pw", "tok-b", "u1")

	// Simulate 4 discovered libraries per upstream (3 mapped + 1 unmapped playlist), just like real Relay!
	vl := &storage.VirtualLibrary{Name: "Test Movies", Slug: "test-movies", CollectionType: "movies", MediaCategory: "movies", Enabled: true}
	if err := env.store.CreateVirtualLibrary(ctx, vl); err != nil {
		t.Fatalf("CreateVirtualLibrary: %v", err)
	}
	for _, up := range []*storage.Upstream{upA, upB} {
		for _, libID := range []string{"lib1", "lib2", "lib3", "lib-playlists"} {
			ct := "movies"
			if libID == "lib-playlists" {
				ct = "playlists"
			}
			if _, err := env.store.UpsertUpstreamLibrary(ctx, &storage.UpstreamLibrary{
				UpstreamID: up.ID, UpstreamLibraryID: libID, Name: libID, CollectionType: ct,
			}); err != nil {
				t.Fatalf("UpsertUpstreamLibrary: %v", err)
			}
			if libID != "lib-playlists" {
				vID := vl.ID
				if err := env.store.UpsertLibraryMapping(ctx, &storage.LibraryMapping{
					UpstreamID: up.ID, UpstreamLibraryID: libID, VirtualLibraryID: &vID, Status: "mapped", MappingSource: "auto",
				}); err != nil {
					t.Fatalf("UpsertLibraryMapping: %v", err)
				}
			}
		}
	}

	ipInfo := clientip.Info{ClientRealIP: "198.51.100.10"}

	// Global search MUST collapse 3 mapped libraries/upstream -> 1 request per upstream (= 2 calls total, NOT 6!),
	// deduplicate into 1 unified VirtualItemID, and resolve BOTH upstreams' MediaSources on playback!
	res, err := env.svc.GetItems(ctx, alice.ID, dev, ipInfo, true, url.Values{
		"SearchTerm":       {"星际穿越"},
		"Recursive":        {"true"},
		"IncludeItemTypes": {"Movie,Series"},
		"Limit":            {"50"},
	})
	if err != nil {
		t.Fatalf("GetItems search failed: %v", err)
	}
	items := res["Items"].([]any)
	if len(items) != 1 {
		t.Fatalf("expected 1 deduplicated item across UpA & UpB, got %d", len(items))
	}
	if upACalls.Load() != 1 || upBCalls.Load() != 1 {
		t.Fatalf("expected 1 collapsed request per upstream (not 3 per library!), got UpA=%d UpB=%d", upACalls.Load(), upBCalls.Load())
	}

	vid := items[0].(map[string]any)["Id"].(string)

	// Verify DiagnoseSearch reports live real metrics with multi_source_count=1
	diag, err := env.svc.DiagnoseSearch(ctx, alice.ID, dev, ipInfo, SearchDiagnoseOptions{
		Query:       "星际穿越",
		Mode:        "items",
		ItemTypes:   []string{"Movie", "Series"},
		BypassCache: false,
	})
	if err != nil {
		t.Fatalf("DiagnoseSearch failed: %v", err)
	}
	if !diag.CacheHit || diag.MultiSourceCount != 1 || diag.DedupedCount != 1 {
		t.Fatalf("unexpected diagnostic summary: %+v", diag)
	}

	// Verify ResolvePlayback on the search-discovered VirtualItemID resolves playable MediaSources cleanly!
	playRes, err := env.svc.ResolvePlayback(ctx, alice.ID, dev, ipInfo, vid, url.Values{}, nil, "/emby")
	if err != nil {
		t.Fatalf("ResolvePlayback on search-discovered VirtualItemID %s failed: %v", vid, err)
	}
	sources, _ := playRes.Response["MediaSources"].([]any)
	if len(sources) < 2 {
		t.Fatalf("expected >= 2 merged MediaSources (UpA + UpB) on PlaybackInfo, got %d", len(sources))
	}
}
