package emby

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestParseClientAuthVariants(t *testing.T) {
	// Infuse style X-Emby-Authorization
	r1 := httptest.NewRequest(http.MethodGet, "/emby/Items", nil)
	r1.Header.Set("X-Emby-Authorization", `MediaBrowser Client="Infuse-Direct", Device="Apple TV 4K", DeviceId="dev-ABC-123", Version="7.7.2", Token="tok-xyz"`)
	a1 := ParseClientAuth(r1)
	if a1.Client != "Infuse-Direct" || a1.Device != "Apple TV 4K" || a1.DeviceID != "dev-ABC-123" || a1.Version != "7.7.2" || a1.Token != "tok-xyz" {
		t.Fatalf("unexpected a1: %+v", a1)
	}

	// Emby scheme in standard Authorization header + X-Emby-Token
	r2 := httptest.NewRequest(http.MethodPost, "/Users/AuthenticateByName", nil)
	r2.Header.Set("Authorization", `Emby Client="VidHub", Device="iPhone%2016", DeviceId=vid-99, Version="1.6.0"`)
	r2.Header.Set("X-Emby-Token", "secret-token")
	a2 := ParseClientAuth(r2)
	if a2.Client != "VidHub" || a2.Device != "iPhone 16" || a2.DeviceID != "vid-99" || a2.Token != "secret-token" {
		t.Fatalf("unexpected a2: %+v", a2)
	}

	// Query parameters style (video stream tag / SenPlayer)
	r3 := httptest.NewRequest(http.MethodGet, "/emby/videos/item1/stream.mkv?Static=true&api_key=qtok&X-Emby-Client=SenPlayer&X-Emby-Device-Id=sen-1", nil)
	a3 := ParseClientAuth(r3)
	if a3.Token != "qtok" || a3.Client != "SenPlayer" || a3.DeviceID != "sen-1" {
		t.Fatalf("unexpected a3: %+v", a3)
	}
}

func TestNormalizeEmbyPath(t *testing.T) {
	cases := []struct {
		in         string
		wantPath   string
		wantPrefix bool
		wantEmby   bool
	}{
		{"/emby/videos/AbC123/stream.mkv", "/Videos/AbC123/stream.mkv", true, true},
		{"/users/MyUserID/items/latest", "/Users/MyUserID/Items/Latest", false, true},
		{"/emby/items/ItemXyZ/playbackinfo", "/Items/ItemXyZ/PlaybackInfo", true, true},
		{"/emby/items/ItemXyZ/images/primary", "/Items/ItemXyZ/Images/Primary", true, true},
		{"/emby/videos/It1/Ms2/subtitles/3/stream.srt", "/Videos/It1/Ms2/Subtitles/3/Stream.srt", true, true},
		{"/emby/sessions/playing/progress", "/Sessions/Playing/Progress", true, true},
		{"/admin/upstreams", "/admin/upstreams", false, false},
		{"/api/v1/overview", "/api/v1/overview", false, false},
		{"/account", "/account", false, false},
	}

	for _, tc := range cases {
		gotPath, gotPrefix, gotEmby := NormalizeEmbyPath(tc.in)
		if gotPath != tc.wantPath || gotPrefix != tc.wantPrefix || gotEmby != tc.wantEmby {
			t.Errorf("NormalizeEmbyPath(%q) = (%q, %v, %v), want (%q, %v, %v)",
				tc.in, gotPath, gotPrefix, gotEmby, tc.wantPath, tc.wantPrefix, tc.wantEmby)
		}
	}
}
