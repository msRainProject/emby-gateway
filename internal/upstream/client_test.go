package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"relay/internal/clientip"
	"relay/internal/storage"
)

func TestBuildEmbyAuthHeader(t *testing.T) {
	t.Parallel()

	def := BuildEmbyAuthHeader(nil, "")
	if !strings.HasPrefix(def, "MediaBrowser ") ||
		!strings.Contains(def, `Client="Relay"`) ||
		!strings.Contains(def, `DeviceId="relay-gateway-default"`) ||
		strings.Contains(def, "Token=") {
		t.Errorf("unexpected default auth header: %q", def)
	}

	da := &storage.DeviceAuthorization{
		UpstreamClientName:    "Infuse\"Injected\r\n",
		UpstreamDeviceName:    "Apple TV",
		UpstreamDeviceID:      "dev-user1-abc",
		UpstreamClientVersion: "7.8.1",
	}
	got := BuildEmbyAuthHeader(da, "tok-secret-123")
	if strings.ContainsAny(got, "\r\n") {
		t.Fatalf("auth header contains CRLF: %q", got)
	}
	for _, want := range []string{
		`Client="Infuse'Injected"`,
		`Device="Apple TV"`,
		`DeviceId="dev-user1-abc"`,
		`Version="7.8.1"`,
		`Token="tok-secret-123"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("auth header %q missing %q", got, want)
		}
	}
}

func TestBuildUpstreamURL_NormalizesEmbyPrefixWithoutDuplication(t *testing.T) {
	t.Parallel()

	tests := []struct {
		baseURL string
		apiPath string
		query   url.Values
		want    string
	}{
		{
			baseURL: "https://emby.example.com",
			apiPath: "/System/Info/Public",
			want:    "https://emby.example.com/emby/System/Info/Public",
		},
		{
			baseURL: "https://emby.example.com/",
			apiPath: "System/Info/Public",
			want:    "https://emby.example.com/emby/System/Info/Public",
		},
		{
			baseURL: "https://emby.example.com/emby",
			apiPath: "/System/Info/Public",
			want:    "https://emby.example.com/emby/System/Info/Public",
		},
		{
			baseURL: "https://emby.example.com/emby/",
			apiPath: "/emby/System/Info/Public",
			want:    "https://emby.example.com/emby/System/Info/Public",
		},
		{
			baseURL: "https://emby.example.com/sub/EMBY/",
			apiPath: "/Emby/Users/u1/Views",
			want:    "https://emby.example.com/sub/emby/Users/u1/Views",
		},
		{
			baseURL: "https://emby.example.com/sub",
			apiPath: "/Videos/42/stream?Static=true",
			query:   url.Values{"MediaSourceId": {"ms1"}},
			want:    "https://emby.example.com/sub/emby/Videos/42/stream?MediaSourceId=ms1&Static=true",
		},
		{
			baseURL: "https://emby.example.com/emby",
			apiPath: "/Users/u1/Items/" + url.PathEscape("id/with/slash"),
			want:    "https://emby.example.com/emby/Users/u1/Items/id%2Fwith%2Fslash",
		},
	}

	for _, tc := range tests {
		u, err := buildUpstreamURL(tc.baseURL, tc.apiPath, tc.query)
		if err != nil {
			t.Errorf("buildUpstreamURL(%q, %q) error: %v", tc.baseURL, tc.apiPath, err)
			continue
		}
		if u.String() != tc.want {
			t.Errorf("buildUpstreamURL(%q, %q) = %q, want %q", tc.baseURL, tc.apiPath, u.String(), tc.want)
		}
	}
}

func TestClient_EmbyMethodsAndStream(t *testing.T) {
	t.Parallel()

	var lastHost, lastCustom, lastToken, lastEmbyAuth, lastStdAuth, lastRange, lastXFF string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastHost = r.Host
		lastCustom = r.Header.Get("X-Custom-Header")
		lastToken = r.Header.Get("X-Emby-Token")
		lastEmbyAuth = r.Header.Get("X-Emby-Authorization")
		lastStdAuth = r.Header.Get("Authorization")
		lastRange = r.Header.Get("Range")
		lastXFF = r.Header.Get("X-Forwarded-For")

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/emby/System/Info/Public":
			_ = json.NewEncoder(w).Encode(PublicInfo{ServerName: "MockEmby", Version: "4.8.10", ID: "srv-1"})
		case r.Method == http.MethodPost && r.URL.Path == "/emby/Users/AuthenticateByName":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["Username"] != "alice" || body["Pw"] != "pass123" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte("Invalid credentials"))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "tok-abc",
				"ServerId":    "srv-1",
				"User":        map[string]string{"Id": "uid-1", "Name": "alice"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/emby/System/Info":
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "srv-1", "ServerName": "MockEmby"})
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Users/uid-1/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{{"Id": "lib-1", "Name": "Movies"}}})
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Users/uid-1/Items":
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{{"Id": "mov-1", "Name": "Dune"}}})
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Users/uid-1/Items/mov-1":
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "mov-1", "Name": "Dune"})
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Users/uid-1/Items/Latest":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "mov-1"}})
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Users/uid-1/Items/Resume":
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{{"Id": "mov-1"}}})
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Shows/ser-1/Seasons":
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{{"Id": "sea-1"}}, "UserId": r.URL.Query().Get("UserId")})
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Shows/ser-1/Episodes":
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{{"Id": "ep-1"}}})
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Shows/NextUp":
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{{"Id": "ep-2"}}})
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Search/Hints":
			_ = json.NewEncoder(w).Encode(map[string]any{"SearchHints": []map[string]any{{"ItemId": "mov-1"}}})
		case r.Method == http.MethodPost && r.URL.Path == "/emby/Items/mov-1/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{"PlaySessionId": "ps-1", "MediaSources": []map[string]any{{"Id": "ms-1"}}})
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/emby/Sessions/Playing"):
			w.WriteHeader(http.StatusNoContent)
		case (r.Method == http.MethodPost || r.Method == http.MethodDelete) && r.URL.Path == "/emby/Users/uid-1/FavoriteItems/mov-1":
			_ = json.NewEncoder(w).Encode(map[string]any{"IsFavorite": r.Method == http.MethodPost})
		case (r.Method == http.MethodPost || r.Method == http.MethodDelete) && r.URL.Path == "/emby/Users/uid-1/PlayedItems/mov-1":
			_ = json.NewEncoder(w).Encode(map[string]any{"Played": r.Method == http.MethodPost})
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Videos/mov-1/stream":
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Range", "bytes 0-3/100")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("DATA"))
		case r.Method == http.MethodGet && r.URL.Path == "/emby/Videos/missing/stream":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("video not found"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := NewClient(slog.Default())
	defer c.Close()

	cc := CallContext{
		Upstream: storage.Upstream{
			ID:                    "up-1",
			BaseURL:               srv.URL + "/emby/",
			AllowPrivateCIDRsJSON: `["127.0.0.1/32"]`,
			CustomHeadersJSON:     `{"X-Custom-Header":"hello","Host":"evil.override.example","X-Emby-Token":"hijack"}`,
			ClientIPMode:          clientip.ModeTrustedForward,
			ForwardRealIP:         true,
		},
		Account: storage.UpstreamAccount{
			UpstreamUserID:   "uid-1",
			UpstreamUsername: "alice",
		},
		AccessToken: "tok-abc",
		DeviceAuth: &storage.DeviceAuthorization{
			UpstreamClientName:    "Infuse",
			UpstreamDeviceName:    "iPad",
			UpstreamDeviceID:      "dev-stable-1",
			UpstreamClientVersion: "7.8",
		},
		ClientIP: clientip.Info{
			ClientRealIP:   "203.0.113.7",
			RelayInboundIP: "127.0.0.1",
			Proto:          "https",
		},
	}

	ctx := context.Background()

	pub, err := c.GetPublicInfo(ctx, cc)
	if err != nil || pub.ID != "srv-1" {
		t.Fatalf("GetPublicInfo = (%+v, %v)", pub, err)
	}
	if lastHost == "evil.override.example" {
		t.Fatalf("CustomHeadersJSON must NEVER override Host header")
	}
	if lastCustom != "hello" {
		t.Errorf("X-Custom-Header = %q, want 'hello'", lastCustom)
	}
	if lastToken != "tok-abc" {
		t.Errorf("X-Emby-Token = %q, want 'tok-abc' (must not be overridden by CustomHeadersJSON)", lastToken)
	}
	if !strings.Contains(lastEmbyAuth, `DeviceId="dev-stable-1"`) {
		t.Errorf("X-Emby-Authorization = %q, missing DeviceId", lastEmbyAuth)
	}
	if lastStdAuth != lastEmbyAuth {
		t.Errorf("Authorization = %q, want same as X-Emby-Authorization %q", lastStdAuth, lastEmbyAuth)
	}
	if lastXFF != "203.0.113.7" {
		t.Errorf("X-Forwarded-For = %q, want 203.0.113.7", lastXFF)
	}

	authRes, err := c.AuthenticateByName(ctx, cc, "alice", "pass123")
	if err != nil || authRes.AccessToken != "tok-abc" || authRes.User.ID != "uid-1" {
		t.Fatalf("AuthenticateByName = (%+v, %v)", authRes, err)
	}
	if _, err := c.GetSystemInfo(ctx, cc); err != nil {
		t.Fatalf("GetSystemInfo failed: %v", err)
	}
	if _, err := c.GetUserViews(ctx, cc); err != nil {
		t.Fatalf("GetUserViews failed: %v", err)
	}
	if _, err := c.GetItems(ctx, cc, true, nil); err != nil {
		t.Fatalf("GetItems failed: %v", err)
	}
	if _, err := c.GetItem(ctx, cc, "mov-1", nil); err != nil {
		t.Fatalf("GetItem failed: %v", err)
	}
	if latest, err := c.GetLatestItems(ctx, cc, nil); err != nil || len(latest) != 1 {
		t.Fatalf("GetLatestItems = (%v, %v)", latest, err)
	}
	if _, err := c.GetResumeItems(ctx, cc, nil); err != nil {
		t.Fatalf("GetResumeItems failed: %v", err)
	}
	if seasons, err := c.GetShowSeasons(ctx, cc, "ser-1", nil); err != nil || seasons["UserId"] != "uid-1" {
		t.Fatalf("GetShowSeasons = (%v, %v)", seasons, err)
	}
	if _, err := c.GetShowEpisodes(ctx, cc, "ser-1", nil); err != nil {
		t.Fatalf("GetShowEpisodes failed: %v", err)
	}
	if _, err := c.GetNextUp(ctx, cc, nil); err != nil {
		t.Fatalf("GetNextUp failed: %v", err)
	}
	if _, err := c.GetSearchHints(ctx, cc, url.Values{"searchTerm": {"dune"}}); err != nil {
		t.Fatalf("GetSearchHints failed: %v", err)
	}
	if _, err := c.GetPlaybackInfo(ctx, cc, "mov-1", nil, nil); err != nil {
		t.Fatalf("GetPlaybackInfo failed: %v", err)
	}
	for _, sub := range []string{"", "/Progress", "/Stopped"} {
		if err := c.ReportPlaying(ctx, cc, sub, map[string]any{"ItemId": "mov-1"}); err != nil {
			t.Fatalf("ReportPlaying(%q) failed: %v", sub, err)
		}
	}
	if fav, err := c.SetFavorite(ctx, cc, "mov-1", true); err != nil || fav["IsFavorite"] != true {
		t.Fatalf("SetFavorite(true) = (%v, %v)", fav, err)
	}
	if fav, err := c.SetFavorite(ctx, cc, "mov-1", false); err != nil || fav["IsFavorite"] != false {
		t.Fatalf("SetFavorite(false) = (%v, %v)", fav, err)
	}
	if played, err := c.SetPlayed(ctx, cc, "mov-1", true); err != nil || played["Played"] != true {
		t.Fatalf("SetPlayed(true) = (%v, %v)", played, err)
	}
	if played, err := c.SetPlayed(ctx, cc, "mov-1", false); err != nil || played["Played"] != false {
		t.Fatalf("SetPlayed(false) = (%v, %v)", played, err)
	}

	// OpenStream 206 Partial Content
	resp, fwd, err := c.OpenStream(ctx, cc, http.MethodGet, "/Videos/mov-1/stream", url.Values{"Static": {"true"}}, http.Header{
		"Range":  {"bytes=0-3"},
		"Cookie": {"ignored=1"},
	})
	if err != nil {
		t.Fatalf("OpenStream failed: %v", err)
	}
	streamData, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || string(streamData) != "DATA" || lastRange != "bytes=0-3" || fwd != "203.0.113.7" {
		t.Fatalf("OpenStream mismatch: status=%d data=%q range=%q fwd=%q", resp.StatusCode, string(streamData), lastRange, fwd)
	}

	// OpenStream 404 classified as CategoryNotFound
	_, _, err = c.OpenStream(ctx, cc, http.MethodGet, "/Videos/missing/stream", nil, nil)
	if CategoryOf(err) != CategoryNotFound {
		t.Fatalf("OpenStream 404 category = %q, want %q", CategoryOf(err), CategoryNotFound)
	}
}

func TestClient_RunDiagnostics_AllScenarios(t *testing.T) {
	t.Parallel()

	t.Run("full 5-step success standard mode", func(t *testing.T) {
		t.Parallel()
		srv := newMockDiagnosticUpstream(t, mockDiagOpts{hasPlayableItem: true})
		defer srv.Close()

		c := NewClient(slog.Default())
		defer c.Close()

		report := c.RunDiagnostics(context.Background(), CallContext{
			Upstream: storage.Upstream{
				BaseURL:               srv.URL,
				AllowPrivateCIDRsJSON: `["127.0.0.1/32"]`,
				ClientIPMode:          clientip.ModeStandard,
				ForwardRealIP:         false,
			},
			Account:  storage.UpstreamAccount{UpstreamUsername: "alice"},
			Password: "secret",
			ClientIP: clientip.Info{ClientRealIP: "198.51.100.25", RelayInboundIP: "127.0.0.1"},
		})

		if !report.Connection.OK || !report.Auth.OK || !report.API.OK || !report.Range.OK {
			t.Fatalf("expected all 4 steps OK, got %+v", report)
		}
		if report.ErrorCategory != "" {
			t.Errorf("ErrorCategory = %q, want empty", report.ErrorCategory)
		}
		if report.PublicInfo == nil || report.PublicInfo.ID != "emby-diag-1" {
			t.Errorf("PublicInfo = %+v", report.PublicInfo)
		}
		if report.AuthResult == nil || report.AuthResult.AccessToken != "diag-tok" {
			t.Errorf("AuthResult = %+v", report.AuthResult)
		}
		if report.IPForward.VerificationStatus != clientip.VerifyNotApplicable {
			t.Errorf("IPForward.VerificationStatus = %q, want %q", report.IPForward.VerificationStatus, clientip.VerifyNotApplicable)
		}
		if report.IPForward.RelayOutboundIP == "" {
			t.Errorf("expected real RelayOutboundIP captured from socket, got empty")
		}
	})

	t.Run("empty library range honest + trusted_forward unverified without echo", func(t *testing.T) {
		t.Parallel()
		srv := newMockDiagnosticUpstream(t, mockDiagOpts{hasPlayableItem: false})
		defer srv.Close()

		c := NewClient(slog.Default())
		defer c.Close()

		report := c.RunDiagnostics(context.Background(), CallContext{
			Upstream: storage.Upstream{
				BaseURL:               srv.URL,
				AllowPrivateCIDRsJSON: `["127.0.0.1/32"]`,
				ClientIPMode:          clientip.ModeTrustedForward,
				ForwardRealIP:         true,
			},
			Account:     storage.UpstreamAccount{UpstreamUserID: "u-diag"},
			AccessToken: "diag-tok",
			ClientIP:    clientip.Info{ClientRealIP: "198.51.100.25", RelayInboundIP: "127.0.0.1", Proto: "https"},
		})

		if report.Range.OK || report.Range.StatusCode != 0 || !strings.HasPrefix(report.Range.Message, "Skipped:") {
			t.Errorf("unexpected empty-library Range step: %+v", report.Range)
		}
		if report.IPForward.VerificationStatus != clientip.VerifyUnverified {
			t.Errorf("IPForward.VerificationStatus = %q, want %q", report.IPForward.VerificationStatus, clientip.VerifyUnverified)
		}
		if report.IPForward.ForwardedClientIP != "198.51.100.25" {
			t.Errorf("ForwardedClientIP = %q, want 198.51.100.25", report.IPForward.ForwardedClientIP)
		}
		if !strings.Contains(report.IPForward.Note, "HTTP headers do not change TCP source IP") {
			t.Errorf("Note missing honest explanation: %q", report.IPForward.Note)
		}
	})

	t.Run("trusted_forward verified when upstream echoes matching IP", func(t *testing.T) {
		t.Parallel()
		srv := newMockDiagnosticUpstream(t, mockDiagOpts{
			hasPlayableItem: true,
			echoHeaderIP:    "198.51.100.25",
		})
		defer srv.Close()

		c := NewClient(slog.Default())
		defer c.Close()

		report := c.RunDiagnostics(context.Background(), CallContext{
			Upstream: storage.Upstream{
				BaseURL:               srv.URL,
				AllowPrivateCIDRsJSON: `["127.0.0.1/32"]`,
				ClientIPMode:          clientip.ModeTrustedForward,
				ForwardRealIP:         true,
			},
			Account:     storage.UpstreamAccount{UpstreamUserID: "u-diag"},
			AccessToken: "diag-tok",
			ClientIP:    clientip.Info{ClientRealIP: "198.51.100.25", RelayInboundIP: "127.0.0.1"},
		})

		if report.IPForward.VerificationStatus != clientip.VerifyVerified {
			t.Errorf("VerificationStatus = %q, want %q", report.IPForward.VerificationStatus, clientip.VerifyVerified)
		}
		if report.IPForward.UpstreamObservedIP != "198.51.100.25" {
			t.Errorf("UpstreamObservedIP = %q, want 198.51.100.25", report.IPForward.UpstreamObservedIP)
		}
	})

	t.Run("trusted_forward rejected when upstream echoes mismatched IP", func(t *testing.T) {
		t.Parallel()
		srv := newMockDiagnosticUpstream(t, mockDiagOpts{
			hasPlayableItem: true,
			echoHeaderIP:    "192.0.2.99",
		})
		defer srv.Close()

		c := NewClient(slog.Default())
		defer c.Close()

		report := c.RunDiagnostics(context.Background(), CallContext{
			Upstream: storage.Upstream{
				BaseURL:               srv.URL,
				AllowPrivateCIDRsJSON: `["127.0.0.1/32"]`,
				ClientIPMode:          clientip.ModeTrustedForward,
				ForwardRealIP:         true,
			},
			Account:     storage.UpstreamAccount{UpstreamUserID: "u-diag"},
			AccessToken: "diag-tok",
			ClientIP:    clientip.Info{ClientRealIP: "198.51.100.25", RelayInboundIP: "127.0.0.1"},
		})

		if report.IPForward.VerificationStatus != clientip.VerifyRejected {
			t.Errorf("VerificationStatus = %q, want %q", report.IPForward.VerificationStatus, clientip.VerifyRejected)
		}
		if report.IPForward.UpstreamObservedIP != "192.0.2.99" {
			t.Errorf("UpstreamObservedIP = %q, want 192.0.2.99", report.IPForward.UpstreamObservedIP)
		}
	})

	t.Run("SSRF blocked upstream fails connection step cleanly", func(t *testing.T) {
		t.Parallel()
		srv := newMockDiagnosticUpstream(t, mockDiagOpts{})
		defer srv.Close()

		c := NewClient(slog.Default())
		defer c.Close()

		report := c.RunDiagnostics(context.Background(), CallContext{
			Upstream: storage.Upstream{
				BaseURL: srv.URL, // 127.0.0.1 without allow_private_cidrs_json
			},
		})
		if report.Connection.OK {
			t.Fatalf("expected connection to fail under SSRF guard")
		}
		if report.ErrorCategory != string(CategoryNetwork) {
			t.Errorf("ErrorCategory = %q, want %q", report.ErrorCategory, CategoryNetwork)
		}
		if !strings.Contains(report.Connection.Message, ErrSSRFBlocked.Error()) {
			t.Errorf("Connection.Message = %q, expected SSRF guard message", report.Connection.Message)
		}
	})

	t.Run("auth failure classifies device unauthorized", func(t *testing.T) {
		t.Parallel()
		srv := newMockDiagnosticUpstream(t, mockDiagOpts{rejectDevice: true})
		defer srv.Close()

		c := NewClient(slog.Default())
		defer c.Close()

		report := c.RunDiagnostics(context.Background(), CallContext{
			Upstream: storage.Upstream{
				BaseURL:               srv.URL,
				AllowPrivateCIDRsJSON: `["127.0.0.1/32"]`,
			},
			Account:     storage.UpstreamAccount{UpstreamUserID: "u-diag"},
			AccessToken: "diag-tok",
		})
		if !report.Connection.OK {
			t.Fatalf("connection should succeed: %+v", report.Connection)
		}
		if report.Auth.OK || report.ErrorCategory != string(CategoryDeviceUnauthorized) {
			t.Fatalf("expected device_unauthorized, got auth=%+v errCat=%q", report.Auth, report.ErrorCategory)
		}
	})
}

func TestClient_RunDiagnostics_EmptyPasswordAndMissingUsername(t *testing.T) {
	t.Parallel()

	t.Run("username with empty password still posts AuthenticateByName", func(t *testing.T) {
		t.Parallel()
		var gotPw string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/emby/System/Info/Public":
				_ = json.NewEncoder(w).Encode(PublicInfo{ServerName: "Nya", Version: "4.8.10", ID: "nya-1"})
			case "/emby/Users/AuthenticateByName":
				var body map[string]string
				_ = json.NewDecoder(r.Body).Decode(&body)
				gotPw = body["Pw"]
				if body["Username"] != "taul" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"AccessToken": "nya-tok",
					"User":        map[string]string{"Id": "u-nya", "Name": "taul"},
				})
			case "/emby/System/Info":
				_ = json.NewEncoder(w).Encode(map[string]any{"Id": "nya-1"})
			case "/emby/Users/u-nya/Views":
				_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{{"Id": "v1"}}})
			case "/emby/Users/u-nya/Items":
				_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		c := NewClient(slog.Default())
		defer c.Close()
		report := c.RunDiagnostics(context.Background(), CallContext{
			Upstream: storage.Upstream{
				BaseURL:               srv.URL,
				AllowPrivateCIDRsJSON: `["127.0.0.1/32"]`,
			},
			Account:  storage.UpstreamAccount{UpstreamUsername: "taul"},
			Password: "",
		})
		if !report.Auth.OK {
			t.Fatalf("expected empty-password auth to succeed, got %+v", report.Auth)
		}
		if gotPw != "" {
			t.Fatalf("AuthenticateByName Pw = %q, want empty", gotPw)
		}
		if report.AuthResult == nil || report.AuthResult.AccessToken != "nya-tok" {
			t.Fatalf("AuthResult = %+v", report.AuthResult)
		}
	})

	t.Run("no token and no username skips auth", func(t *testing.T) {
		t.Parallel()
		srv := newMockDiagnosticUpstream(t, mockDiagOpts{hasPlayableItem: true})
		defer srv.Close()
		c := NewClient(slog.Default())
		defer c.Close()
		report := c.RunDiagnostics(context.Background(), CallContext{
			Upstream: storage.Upstream{
				BaseURL:               srv.URL,
				AllowPrivateCIDRsJSON: `["127.0.0.1/32"]`,
			},
		})
		if report.Auth.OK || report.ErrorCategory != string(CategoryAuthFailed) {
			t.Fatalf("expected auth_failed skip, got %+v", report)
		}
		if !strings.Contains(report.Auth.Message, "No access token or username") {
			t.Fatalf("Auth.Message = %q", report.Auth.Message)
		}
	})
}



type mockDiagOpts struct {
	hasPlayableItem bool
	echoHeaderIP    string
	rejectDevice    bool
}

func newMockDiagnosticUpstream(t *testing.T, opts mockDiagOpts) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if opts.echoHeaderIP != "" {
			w.Header().Set(observedClientIPHeader, opts.echoHeaderIP)
		}
		switch r.URL.Path {
		case "/emby/System/Info/Public":
			_ = json.NewEncoder(w).Encode(PublicInfo{ServerName: "DiagEmby", Version: "4.8.10", ID: "emby-diag-1"})
		case "/emby/Users/AuthenticateByName":
			if opts.rejectDevice {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte("Device unauthorized"))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "diag-tok",
				"ServerId":    "emby-diag-1",
				"User":        map[string]string{"Id": "u-diag", "Name": "alice"},
			})
		case "/emby/System/Info":
			if opts.rejectDevice {
				w.Header().Set("X-Emby-Device-Unauthorized", "true")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte("Device not authorized"))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "emby-diag-1"})
		case "/emby/Users/u-diag/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{{"Id": "v1"}, {"Id": "v2"}}})
		case "/emby/Users/u-diag/Items":
			if opts.hasPlayableItem {
				_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{{"Id": "item-play-1"}}})
			} else {
				_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{}})
			}
		case "/emby/Videos/item-play-1/stream":
			if r.Header.Get("Range") != "bytes=0-1023" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Range", "bytes 0-1023/1048576")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(make([]byte, 1024))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func TestClient_DoJSON_InvalidURLReturnsNetworkError(t *testing.T) {
	t.Parallel()
	c := NewClient(nil)
	_, _, err := c.DoJSON(context.Background(), CallContext{
		Upstream: storage.Upstream{BaseURL: "file:///etc/passwd"},
	}, http.MethodGet, "/System/Info/Public", nil, nil, nil)
	if err == nil || CategoryOf(err) != CategoryNetwork {
		t.Fatalf("expected network_error for invalid URL, got %v", err)
	}
	var ue *UpstreamError
	if !errors.As(err, &ue) {
		t.Fatalf("expected *UpstreamError, got %T", err)
	}
}

func TestClient_UserAgentNeverGoDefault(t *testing.T) {
	t.Parallel()

	var (
		mu     sync.Mutex
		gotUAs []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotUAs = append(gotUAs, r.Header.Get("User-Agent"))
		mu.Unlock()
		switch r.URL.Path {
		case "/emby/System/Info/Public":
			_ = json.NewEncoder(w).Encode(PublicInfo{ServerName: "Mock", Version: "4.8.10", ID: "srv-ua"})
		case "/emby/Videos/1/stream":
			w.Header().Set("Content-Range", "bytes 0-3/100")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("DATA"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := NewClient(slog.Default())
	defer c.Close()

	baseCC := CallContext{
		Upstream: storage.Upstream{
			BaseURL:               srv.URL,
			AllowPrivateCIDRsJSON: `["127.0.0.1/32"]`,
		},
	}

	// 1. Default User-Agent without DeviceAuth -> Relay/0.1
	if _, err := c.GetPublicInfo(context.Background(), baseCC); err != nil {
		t.Fatalf("GetPublicInfo default UA: %v", err)
	}
	// 2. Derived from DeviceAuth -> Infuse/7.8 Relay/0.1
	devCC := baseCC
	devCC.DeviceAuth = &storage.DeviceAuthorization{
		UpstreamClientName:    "Infuse",
		UpstreamClientVersion: "7.8",
	}
	resp, _, err := c.OpenStream(context.Background(), devCC, http.MethodGet, "/Videos/1/stream", nil, http.Header{"Range": {"bytes=0-3"}})
	if err != nil {
		t.Fatalf("OpenStream dev UA: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	// 3. Explicit custom User-Agent preserved
	customCC := devCC
	customCC.Upstream.CustomHeadersJSON = `{"User-Agent":"CustomPlayer/2.0"}`
	if _, err := c.GetPublicInfo(context.Background(), customCC); err != nil {
		t.Fatalf("GetPublicInfo custom UA: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(gotUAs) != 3 {
		t.Fatalf("expected 3 UA observations, got %d (%v)", len(gotUAs), gotUAs)
	}
	if gotUAs[0] != "Relay/0.1" {
		t.Errorf("default UA = %q, want Relay/0.1", gotUAs[0])
	}
	if gotUAs[1] != "Infuse/7.8 Relay/0.1" {
		t.Errorf("deviceAuth UA = %q, want Infuse/7.8 Relay/0.1", gotUAs[1])
	}
	if gotUAs[2] != "CustomPlayer/2.0" {
		t.Errorf("custom UA = %q, want CustomPlayer/2.0", gotUAs[2])
	}
	for _, ua := range gotUAs {
		if strings.Contains(ua, "Go-http-client") {
			t.Errorf("User-Agent must never contain Go-http-client, got %q", ua)
		}
	}
}

func TestClient_RunDiagnostics_Emby48PlaybackInfoDirectStreamAnd302CDN(t *testing.T) {
	t.Parallel()

	t.Run("range probe succeeds via PlaybackInfo DirectStreamUrl original.mkv when bare stream returns 404", func(t *testing.T) {
		t.Parallel()

		var (
			mu                sync.Mutex
			playbackInfoCalls int
			originalCalls     int
			sawGoUA           bool
		)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			if strings.Contains(r.Header.Get("User-Agent"), "Go-http-client") {
				sawGoUA = true
			}
			mu.Unlock()

			switch r.URL.Path {
			case "/emby/System/Info/Public":
				_ = json.NewEncoder(w).Encode(PublicInfo{ServerName: "ProEmby", Version: "4.8.10.0", ID: "emby-48"})
			case "/emby/System/Info":
				_ = json.NewEncoder(w).Encode(map[string]any{"Id": "emby-48"})
			case "/emby/Users/u-48/Views":
				_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{{"Id": "v1"}}})
			case "/emby/Users/u-48/Items":
				if r.URL.Query().Get("Limit") != "3" {
					t.Errorf("expected Limit=3 on diagnostic items query, got %q", r.URL.Query().Get("Limit"))
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{{"Id": "item-48", "Name": "Test 4.8 Movie"}},
				})
			case "/emby/Items/item-48/PlaybackInfo":
				if r.Method != http.MethodPost {
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				if r.URL.Query().Get("UserId") != "u-48" {
					t.Errorf("PlaybackInfo UserId query = %q, want u-48", r.URL.Query().Get("UserId"))
				}
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				if body["IsPlayback"] != true || body["AutoOpenLiveStream"] != true || body["UserId"] != "u-48" {
					t.Errorf("unexpected PlaybackInfo body: %+v", body)
				}
				mu.Lock()
				playbackInfoCalls++
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"PlaySessionId": "ps-48",
					"MediaSources": []map[string]any{
						{
							"Id":              "ms-48",
							"Container":       "mkv",
							"DirectStreamUrl": "/videos/item-48/original.mkv?MediaSourceId=ms-48&PlaySessionId=ps-48&api_key=tok-48",
						},
					},
				})
			case "/emby/Videos/item-48/stream":
				w.Header().Set("Content-Type", "text/html")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`<!doctype html><html><head><title>404 Not Found</title></head><body><script src="https://static.cloudflareinsights.com/beacon.min.js"></script></body></html>`))
			case "/emby/videos/item-48/original.mkv":
				if r.Header.Get("Range") != "bytes=0-1023" {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if r.URL.Query().Get("MediaSourceId") != "ms-48" || r.URL.Query().Get("PlaySessionId") != "ps-48" {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				mu.Lock()
				originalCalls++
				mu.Unlock()
				w.Header().Set("Content-Type", "video/x-matroska")
				w.Header().Set("Content-Range", "bytes 0-1023/999999")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(make([]byte, 1024))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		c := NewClient(slog.Default())
		defer c.Close()

		report := c.RunDiagnostics(context.Background(), CallContext{
			Upstream: storage.Upstream{
				BaseURL:               srv.URL,
				AllowPrivateCIDRsJSON: `["127.0.0.1/32"]`,
			},
			Account:     storage.UpstreamAccount{UpstreamUserID: "u-48"},
			AccessToken: "tok-48",
		})

		if !report.Connection.OK || !report.Auth.OK || !report.API.OK || !report.Range.OK {
			t.Fatalf("expected all 4 steps OK, got %+v", report)
		}
		if report.Range.StatusCode != http.StatusPartialContent {
			t.Errorf("Range.StatusCode = %d, want 206", report.Range.StatusCode)
		}
		mu.Lock()
		defer mu.Unlock()
		if playbackInfoCalls != 1 || originalCalls != 1 {
			t.Errorf("playbackInfoCalls=%d originalCalls=%d, want 1 and 1", playbackInfoCalls, originalCalls)
		}
		if sawGoUA {
			t.Errorf("observed Go-http-client User-Agent during diagnostics")
		}
	})

	t.Run("cross-origin 302 CDN redirect strips Emby auth headers while preserving Range", func(t *testing.T) {
		t.Parallel()

		var (
			mu                sync.Mutex
			cdnRange          string
			cdnUA             string
			cdnEmbyToken      string
			cdnEmbyAuth       string
			cdnAuth           string
			cdnXFF            string
			cdnXRealIP        string
			cdnForwarded      string
			cdnCookie         string
			cdnHits           int
			originSawToken    bool
			originSawEmbyAuth bool
		)

		// Separate httptest server on another local port -> cross-origin host:port!
		cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			cdnHits++
			cdnRange = r.Header.Get("Range")
			cdnUA = r.Header.Get("User-Agent")
			cdnEmbyToken = r.Header.Get("X-Emby-Token")
			cdnEmbyAuth = r.Header.Get("X-Emby-Authorization")
			cdnAuth = r.Header.Get("Authorization")
			cdnXFF = r.Header.Get("X-Forwarded-For")
			cdnXRealIP = r.Header.Get("X-Real-IP")
			cdnForwarded = r.Header.Get("Forwarded")
			cdnCookie = r.Header.Get("Cookie")
			mu.Unlock()

			if r.Header.Get("Range") != "bytes=0-1023" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "video/x-matroska")
			w.Header().Set("Content-Range", "bytes 0-1023/2048000")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(make([]byte, 1024))
		}))
		defer cdnSrv.Close()

		embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/emby/System/Info/Public":
				_ = json.NewEncoder(w).Encode(PublicInfo{ServerName: "Emby302", Version: "4.8.10", ID: "emby-302"})
			case "/emby/System/Info":
				_ = json.NewEncoder(w).Encode(map[string]any{"Id": "emby-302"})
			case "/emby/Users/u-302/Views":
				_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{{"Id": "v1"}}})
			case "/emby/Users/u-302/Items":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{{"Id": "item-302"}},
				})
			case "/emby/Items/item-302/PlaybackInfo":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"PlaySessionId": "ps-302",
					"MediaSources": []map[string]any{
						{
							"Id":              "ms-302",
							"Container":       "mkv",
							"DirectStreamUrl": "/videos/item-302/original.mkv?MediaSourceId=ms-302&PlaySessionId=ps-302",
						},
					},
				})
			case "/emby/videos/item-302/original.mkv":
				mu.Lock()
				originSawToken = r.Header.Get("X-Emby-Token") == "secret-upstream-token"
				originSawEmbyAuth = strings.Contains(r.Header.Get("X-Emby-Authorization"), `Token="secret-upstream-token"`)
				mu.Unlock()
				http.Redirect(w, r, cdnSrv.URL+"/signed/movie.mkv?sig=valid%2Btoken", http.StatusFound)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer embySrv.Close()

		c := NewClient(slog.Default())
		defer c.Close()

		cc := CallContext{
			Upstream: storage.Upstream{
				BaseURL:               embySrv.URL,
				AllowPrivateCIDRsJSON: `["127.0.0.1/32"]`,
				ClientIPMode:          clientip.ModeTrustedForward,
				ForwardRealIP:         true,
			},
			Account:     storage.UpstreamAccount{UpstreamUserID: "u-302"},
			AccessToken: "secret-upstream-token",
			DeviceAuth: &storage.DeviceAuthorization{
				UpstreamClientName:    "VidHub",
				UpstreamClientVersion: "1.6",
			},
			ClientIP: clientip.Info{
				ClientRealIP: "198.51.100.77",
			},
		}

		// 1. RunDiagnostics follows same-origin -> cross-origin 302 CDN redirect cleanly.
		report := c.RunDiagnostics(context.Background(), cc)
		if !report.Range.OK || report.Range.StatusCode != http.StatusPartialContent {
			t.Fatalf("expected 302 CDN Range probe OK, got %+v", report)
		}

		mu.Lock()
		if !originSawToken || !originSawEmbyAuth {
			t.Errorf("origin should receive Emby auth headers: token=%v auth=%v", originSawToken, originSawEmbyAuth)
		}
		if cdnHits != 1 {
			t.Errorf("cdnHits = %d, want 1", cdnHits)
		}
		if cdnRange != "bytes=0-1023" {
			t.Errorf("CDN Range header = %q, want bytes=0-1023", cdnRange)
		}
		if cdnUA != "VidHub/1.6 Relay/0.1" {
			t.Errorf("CDN User-Agent = %q, want VidHub/1.6 Relay/0.1", cdnUA)
		}
		if cdnEmbyToken != "" || cdnEmbyAuth != "" || cdnAuth != "" || cdnCookie != "" || cdnXFF != "" || cdnXRealIP != "" || cdnForwarded != "" {
			t.Errorf("cross-origin 302 leaked credentials or client IP headers to CDN: token=%q embyAuth=%q auth=%q cookie=%q xff=%q xreal=%q fwd=%q",
				cdnEmbyToken, cdnEmbyAuth, cdnAuth, cdnCookie, cdnXFF, cdnXRealIP, cdnForwarded)
		}
		mu.Unlock()

		// 2. Direct absolute cross-origin OpenStreamURL must NOT send Emby auth or X-Forwarded-For.
		resp, _, err := c.OpenStreamURL(context.Background(), cc, http.MethodGet, cdnSrv.URL+"/direct/movie.mkv?sig=xyz", http.Header{
			"Range": {"bytes=0-1023"},
		})
		if err != nil {
			t.Fatalf("OpenStreamURL direct cross-origin failed: %v", err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()

		mu.Lock()
		if cdnEmbyToken != "" || cdnEmbyAuth != "" || cdnXFF != "" {
			t.Errorf("direct cross-origin OpenStreamURL leaked headers: token=%q embyAuth=%q xff=%q",
				cdnEmbyToken, cdnEmbyAuth, cdnXFF)
		}
		if cdnRange != "bytes=0-1023" || cdnUA != "VidHub/1.6 Relay/0.1" {
			t.Errorf("direct cross-origin OpenStreamURL lost Range/UA: range=%q ua=%q", cdnRange, cdnUA)
		}
		mu.Unlock()

		// 3. Direct absolute URL pointing to blocked metadata IP must be rejected by SSRFGuard.
		_, _, ssrfErr := c.OpenStreamURL(context.Background(), cc, http.MethodGet, "http://169.254.169.254/latest/meta-data", http.Header{
			"Range": {"bytes=0-1023"},
		})
		if !errors.Is(ssrfErr, ErrSSRFBlocked) {
			t.Errorf("expected ErrSSRFBlocked for metadata URL, got %v", ssrfErr)
		}
	})

	t.Run("multi-item fallback skips broken 404 item and succeeds via original container fallback", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/emby/System/Info/Public":
				_ = json.NewEncoder(w).Encode(PublicInfo{ServerName: "FallbackEmby", Version: "4.8.10", ID: "emby-fb"})
			case "/emby/System/Info":
				_ = json.NewEncoder(w).Encode(map[string]any{"Id": "emby-fb"})
			case "/emby/Users/u-fb/Views":
				_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{{"Id": "v1"}}})
			case "/emby/Users/u-fb/Items":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{
						{"Id": "dead-strm-1"},
						{"Id": "live-item-2"},
					},
				})
			case "/emby/Items/dead-strm-1/PlaybackInfo":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"PlaySessionId": "ps-dead",
					"MediaSources":  []map[string]any{{"Id": "ms-dead", "Container": "mkv"}},
				})
			case "/emby/Items/live-item-2/PlaybackInfo":
				// No DirectStreamUrl -> exercises /Videos/{id}/stream.mkv (404) -> /videos/{id}/original.mkv (206).
				_ = json.NewEncoder(w).Encode(map[string]any{
					"PlaySessionId": "ps-live",
					"MediaSources":  []map[string]any{{"Id": "ms-live", "Container": "mkv"}},
				})
			case "/emby/videos/live-item-2/original.mkv":
				w.Header().Set("Content-Range", "bytes 0-1023/4096")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(make([]byte, 1024))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		c := NewClient(slog.Default())
		defer c.Close()

		report := c.RunDiagnostics(context.Background(), CallContext{
			Upstream: storage.Upstream{
				BaseURL:               srv.URL,
				AllowPrivateCIDRsJSON: `["127.0.0.1/32"]`,
			},
			Account:     storage.UpstreamAccount{UpstreamUserID: "u-fb"},
			AccessToken: "tok-fb",
		})
		if !report.Range.OK || report.Range.StatusCode != http.StatusPartialContent {
			t.Fatalf("expected fallback Range probe OK, got %+v", report)
		}
	})

	t.Run("quota exceeded during Range probe stops immediately", func(t *testing.T) {
		t.Parallel()

		var (
			mu         sync.Mutex
			probeCalls int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/emby/System/Info/Public":
				_ = json.NewEncoder(w).Encode(PublicInfo{ServerName: "QuotaEmby", Version: "4.8.10", ID: "emby-q"})
			case "/emby/System/Info":
				_ = json.NewEncoder(w).Encode(map[string]any{"Id": "emby-q"})
			case "/emby/Users/u-q/Views":
				_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{{"Id": "v1"}}})
			case "/emby/Users/u-q/Items":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{{"Id": "q-1"}, {"Id": "q-2"}},
				})
			case "/emby/Items/q-1/PlaybackInfo":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"PlaySessionId": "ps-q1",
					"MediaSources": []map[string]any{
						{"Id": "ms-q1", "Container": "mkv", "DirectStreamUrl": "/videos/q-1/original.mkv"},
					},
				})
			case "/emby/videos/q-1/original.mkv":
				mu.Lock()
				probeCalls++
				mu.Unlock()
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte("Maximum concurrent stream limit reached"))
			default:
				mu.Lock()
				probeCalls++
				mu.Unlock()
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		c := NewClient(slog.Default())
		defer c.Close()

		report := c.RunDiagnostics(context.Background(), CallContext{
			Upstream: storage.Upstream{
				BaseURL:               srv.URL,
				AllowPrivateCIDRsJSON: `["127.0.0.1/32"]`,
			},
			Account:     storage.UpstreamAccount{UpstreamUserID: "u-q"},
			AccessToken: "tok-q",
		})
		if report.Range.OK || report.Range.ErrorCategory != string(CategoryQuotaExceeded) || report.ErrorCategory != string(CategoryQuotaExceeded) {
			t.Fatalf("expected immediate quota_exceeded failure, got %+v", report)
		}
		mu.Lock()
		defer mu.Unlock()
		if probeCalls != 1 {
			t.Errorf("expected probe to stop immediately after quota error (1 call), got %d", probeCalls)
		}
	})

	t.Run("empty 403 on /play/video DirectStreamUrl retries standard stream.mkv", func(t *testing.T) {
		t.Parallel()

		var (
			mu         sync.Mutex
			playHits   int
			streamHits int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/emby/System/Info/Public":
				_ = json.NewEncoder(w).Encode(PublicInfo{ServerName: "UHD", Version: "4.9.3.0", ID: "UHD"})
			case "/emby/System/Info":
				_ = json.NewEncoder(w).Encode(map[string]any{"Id": "UHD"})
			case "/emby/Users/u-uhd/Views":
				_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{{"Id": "v1"}}})
			case "/emby/Users/u-uhd/Items":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{{"Id": "uhd-ep", "Container": "mkv"}},
				})
			case "/emby/Items/uhd-ep/PlaybackInfo":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"PlaySessionId": "ps-uhd",
					"MediaSources": []map[string]any{
						{
							"Id":              "ms-uhd",
							"Container":       "mkv",
							"DirectStreamUrl": "/play/video/abc?api_key=k",
						},
					},
				})
			case "/play/video/abc":
				mu.Lock()
				playHits++
				mu.Unlock()
				w.Header().Set("X-Cdn-Node", "JP")
				w.Header().Set("X-Cache-Status", "BYPASS")
				w.WriteHeader(http.StatusForbidden)
			case "/emby/Videos/uhd-ep/stream.mkv":
				mu.Lock()
				streamHits++
				mu.Unlock()
				w.Header().Set("Content-Range", "bytes 0-1023/4096")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(make([]byte, 1024))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		c := NewClient(slog.Default())
		defer c.Close()
		report := c.RunDiagnostics(context.Background(), CallContext{
			Upstream: storage.Upstream{
				BaseURL:               srv.URL,
				AllowPrivateCIDRsJSON: `["127.0.0.1/32"]`,
			},
			Account:     storage.UpstreamAccount{UpstreamUserID: "u-uhd"},
			AccessToken: "tok-uhd",
		})
		if !report.Range.OK || report.Range.StatusCode != http.StatusPartialContent {
			t.Fatalf("expected Range probe to fall back past /play/video 403, got %+v", report)
		}
		mu.Lock()
		defer mu.Unlock()
		if playHits != 1 || streamHits != 1 {
			t.Fatalf("playHits=%d streamHits=%d, want 1 and 1", playHits, streamHits)
		}
	})
}

func TestClient_OpenStreamURL_CustomRelativePathAndHTTPSUpgrade(t *testing.T) {
	t.Parallel()

	t.Run("custom non-Emby relative path resolves at root first with /emby fallback", func(t *testing.T) {
		t.Parallel()

		var seenPaths []string
		var mu sync.Mutex
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			seenPaths = append(seenPaths, r.URL.Path)
			mu.Unlock()
			switch r.URL.Path {
			case "/play/video/abc":
				w.Header().Set("Content-Range", "bytes 0-3/4")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write([]byte("DATA"))
			case "/emby/customonly/xyz":
				w.Header().Set("Content-Range", "bytes 0-3/4")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write([]byte("FALL"))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		c := NewClient(slog.Default())
		defer c.Close()
		cc := CallContext{
			Upstream: storage.Upstream{
				BaseURL:               srv.URL,
				AllowPrivateCIDRsJSON: `["127.0.0.1/32"]`,
			},
			AccessToken: "tok-1",
		}

		// 1. /play/video/abc hits root directly without prepending /emby.
		resp, _, err := c.OpenStreamURL(context.Background(), cc, http.MethodGet, "/play/video/abc?api_key=k1", http.Header{"Range": {"bytes=0-3"}})
		if err != nil {
			t.Fatalf("OpenStreamURL /play/video/abc failed: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if string(body) != "DATA" {
			t.Fatalf("body=%q, want DATA", string(body))
		}

		// 2. /customonly/xyz tries root (404), then falls back to /emby/customonly/xyz (206).
		resp2, _, err := c.OpenStreamURL(context.Background(), cc, http.MethodGet, "/customonly/xyz?item_id=1", http.Header{"Range": {"bytes=0-3"}})
		if err != nil {
			t.Fatalf("OpenStreamURL /customonly/xyz fallback failed: %v", err)
		}
		body2, _ := io.ReadAll(resp2.Body)
		_ = resp2.Body.Close()
		if string(body2) != "FALL" {
			t.Fatalf("body2=%q, want FALL", string(body2))
		}

		mu.Lock()
		gotPaths := append([]string(nil), seenPaths...)
		mu.Unlock()
		if len(gotPaths) != 3 || gotPaths[0] != "/play/video/abc" || gotPaths[1] != "/customonly/xyz" || gotPaths[2] != "/emby/customonly/xyz" {
			t.Fatalf("unexpected path sequence: %v", gotPaths)
		}
	})

	t.Run("ClassifyHTTPResponse extracts msg JSON field", func(t *testing.T) {
		t.Parallel()
		ue := ClassifyHTTPResponse(http.StatusUnauthorized, `{"ok":false,"msg":"missing authorization token"}`, nil)
		if ue.Message != "missing authorization token" {
			t.Fatalf("Message=%q, want 'missing authorization token'", ue.Message)
		}
	})

	t.Run("ClassifyTransportError redacts query tokens and userinfo from url.Error", func(t *testing.T) {
		t.Parallel()
		rawErr := &url.Error{
			Op:  "Get",
			URL: "https://alice:topsecret@media.example.com/play/video/123?api_key=SUPER_SECRET_TOKEN&sign=SIG999",
			Err: context.DeadlineExceeded,
		}
		ue := ClassifyTransportError(rawErr)
		if ue == nil || ue.Category != CategoryNetwork {
			t.Fatalf("expected CategoryNetwork, got %+v", ue)
		}
		if !errors.Is(ue, context.DeadlineExceeded) {
			t.Fatalf("expected Unwrap to preserve context.DeadlineExceeded")
		}
		got := ue.Error()
		for _, secret := range []string{"SUPER_SECRET_TOKEN", "SIG999", "topsecret"} {
			if strings.Contains(got, secret) {
				t.Fatalf("redacted transport error leaked %q: %s", secret, got)
			}
		}
		if !strings.Contains(got, "https://media.example.com/play/video/123?<redacted>") {
			t.Fatalf("expected redacted URL path preserved, got %s", got)
		}
	})

	t.Run("hostWithoutDefaultPort and SafeCheckRedirect default-port canonicalization", func(t *testing.T) {
		t.Parallel()

		u443, _ := url.Parse("https://emby.example.com:443")
		if got := hostWithoutDefaultPort(u443); got != "emby.example.com" {
			t.Fatalf("hostWithoutDefaultPort(:443) = %q, want emby.example.com", got)
		}
		u8443, _ := url.Parse("https://emby.example.com:8443")
		if got := hostWithoutDefaultPort(u8443); got != "emby.example.com:8443" {
			t.Fatalf("hostWithoutDefaultPort(:8443) = %q, want emby.example.com:8443", got)
		}

		// Same-origin redirect from https://127.0.0.1:443 to https://127.0.0.1/play/video/1 must preserve auth.
		guard, err := NewSSRFGuard([]string{"127.0.0.1/32"})
		if err != nil {
			t.Fatalf("NewSSRFGuard: %v", err)
		}
		check := SafeCheckRedirect(guard, "127.0.0.1:443")
		origReq, _ := http.NewRequest(http.MethodGet, "https://127.0.0.1:443/emby/Videos/1/stream.mkv", nil)
		redirReq, _ := http.NewRequest(http.MethodGet, "https://127.0.0.1/play/video/1", nil)
		redirReq.Header.Set("X-Emby-Token", "keep-same-origin")
		if err := check(redirReq, []*http.Request{origReq}); err != nil {
			t.Fatalf("same-origin :443 -> bare host redirect failed: %v", err)
		}
		if redirReq.Header.Get("X-Emby-Token") != "keep-same-origin" {
			t.Fatalf("same-origin :443 -> bare host redirect stripped X-Emby-Token")
		}

		// Non-standard relative probe candidate key must not prepend /emby.
		gotKey := canonicalProbeCandidateKey("https://emby.example.com:443", "/play/video/123?api_key=k")
		if strings.Contains(gotKey, "/emby/") {
			t.Fatalf("canonicalProbeCandidateKey unexpectedly prepended /emby: %q", gotKey)
		}
	})

	t.Run("same-origin 302 Set-Cookie is sent on the next hop", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/emby/Videos/1/stream.mkv":
				http.SetCookie(w, &http.Cookie{Name: "play", Value: "ok", Path: "/"})
				http.Redirect(w, r, "/play/video/1?api_key=k", http.StatusFound)
			case "/play/video/1":
				c, err := r.Cookie("play")
				if err != nil || c.Value != "ok" {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				w.Header().Set("Content-Range", "bytes 0-3/4")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write([]byte("DATA"))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		c := NewClient(slog.Default())
		defer c.Close()
		cc := CallContext{
			Upstream: storage.Upstream{
				BaseURL:               srv.URL,
				AllowPrivateCIDRsJSON: `["127.0.0.1/32"]`,
			},
			AccessToken: "tok-1",
		}
		resp, _, err := c.OpenStream(context.Background(), cc, http.MethodGet, "/Videos/1/stream.mkv", nil, nil)
		if err != nil {
			t.Fatalf("OpenStream cookie 302: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if string(body) != "DATA" {
			t.Fatalf("body=%q, want DATA (cookie not forwarded on 302)", string(body))
		}
	})

	t.Run("ExtraStreamHeaders and Referer are sent on same-origin streams", func(t *testing.T) {
		t.Parallel()
		var gotSecret, gotReferer, gotAuth string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotSecret = r.Header.Get("X-Secret")
			gotReferer = r.Header.Get("Referer")
			gotAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Range", "bytes 0-3/4")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("DATA"))
		}))
		defer srv.Close()

		c := NewClient(slog.Default())
		defer c.Close()
		cc := CallContext{
			Upstream: storage.Upstream{
				BaseURL:               srv.URL,
				AllowPrivateCIDRsJSON: `["127.0.0.1/32"]`,
			},
			AccessToken: "tok-1",
			ExtraStreamHeaders: http.Header{
				"X-Secret": []string{"from-playbackinfo"},
			},
		}
		resp, _, err := c.OpenStream(context.Background(), cc, http.MethodGet, "/Videos/1/stream", nil, http.Header{"Range": {"bytes=0-3"}})
		if err != nil {
			t.Fatalf("OpenStream extra headers: %v", err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if gotSecret != "from-playbackinfo" {
			t.Fatalf("X-Secret = %q, want from-playbackinfo", gotSecret)
		}
		if !strings.HasPrefix(gotReferer, srv.URL) {
			t.Fatalf("Referer = %q, want prefix %s", gotReferer, srv.URL)
		}
		if !strings.Contains(gotAuth, "MediaBrowser") {
			t.Fatalf("Authorization = %q, want MediaBrowser", gotAuth)
		}
	})

	t.Run("IsRetryableBoundStreamError", func(t *testing.T) {
		t.Parallel()
		if IsRetryableBoundStreamError(nil) {
			t.Fatal("nil should not retry")
		}
		if !IsRetryableBoundStreamError(ClassifyHTTPResponse(http.StatusNotFound, "missing", nil)) {
			t.Fatal("404 should retry")
		}
		if !IsRetryableBoundStreamError(ClassifyHTTPResponse(http.StatusForbidden, "", http.Header{"X-Cdn-Node": {"JP"}})) {
			t.Fatal("empty CDN 403 should retry")
		}
		cdn403 := ClassifyHTTPResponse(http.StatusForbidden, "", http.Header{"X-Cdn-Node": {"JP"}})
		if cdn403.Category != CategoryIPPolicyRejected {
			t.Fatalf("empty CDN 403 category = %s, want ip_policy_rejected", cdn403.Category)
		}
		if IsRetryableBoundStreamError(ClassifyHTTPResponse(http.StatusForbidden, "device is not authorized", nil)) {
			t.Fatal("device unauthorized 403 must not retry")
		}
		if IsRetryableBoundStreamError(ClassifyHTTPResponse(http.StatusForbidden, "Maximum concurrent stream limit reached", nil)) {
			t.Fatal("quota 403 must not retry")
		}
	})

	t.Run("DirectURLUsesCDNPlayPath", func(t *testing.T) {
		t.Parallel()
		if !DirectURLUsesCDNPlayPath("http://emby.example.com/play/video/abc?api_key=k") {
			t.Fatal("absolute /play/video should match")
		}
		if !DirectURLUsesCDNPlayPath("/play/video/abc?api_key=k") {
			t.Fatal("relative /play/video should match")
		}
		if DirectURLUsesCDNPlayPath("/videos/item/original.mkv?MediaSourceId=ms") {
			t.Fatal("standard emby original path must not match")
		}
		if DirectURLUsesCDNPlayPath("") {
			t.Fatal("empty must not match")
		}
	})
}
