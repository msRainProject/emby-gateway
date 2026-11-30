package transport_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"relay/internal/config"
	"relay/internal/storage"
	"relay/internal/transport"
	"relay/internal/upstream"
)

func TestResolveStreamOriginDirectUnauthenticatedRangeProof(t *testing.T) {
	store := setupTransportTestStore(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	upClient := upstream.NewClient(logger)
	t.Cleanup(upClient.Close)

	t.Run("unauthenticated range succeeds and redirects safely", func(t *testing.T) {
		var authHits, unauthHits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authenticated := r.Header.Get("X-Emby-Token") != "" ||
				r.Header.Get("Authorization") != "" ||
				r.Header.Get("X-Emby-Authorization") != ""
			if authenticated {
				authHits.Add(1)
				if r.URL.Query().Get("api_key") != "SECRET_LONG_TERM_TOKEN_998877" {
					t.Errorf("authenticated stream URL did not contain test credentials: %s", r.URL)
				}
			} else {
				unauthHits.Add(1)
				if got := r.Header.Get("Range"); got != "bytes=0-65535" {
					t.Errorf("unauthenticated proof Range = %q, want bytes=0-65535", got)
				}
				for key := range r.URL.Query() {
					if strings.EqualFold(key, "api_key") || strings.EqualFold(key, "token") {
						t.Errorf("unauthenticated proof URL retained credential query key %q: %s", key, r.URL)
					}
				}
			}
			w.Header().Set("Content-Type", "video/x-matroska")
			w.Header().Set("Content-Range", "bytes 0-10/100")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("0123456789a"))
		}))
		t.Cleanup(server.Close)

		up := newTestUpstream(store, t, server.URL)
		mgr := transport.NewManager(store, upClient, config.Default().Transport, nil, logger)
		mgr.SetAllowPrivateRedirectTargetsForTest(true)

		dec, err := mgr.ResolveStream(context.Background(), transport.ResolveStreamRequest{
			Session: &storage.PlaybackSession{
				UpstreamID:            up.ID,
				UpstreamItemID:        "42",
				UpstreamMediaSourceID: "ms-42",
				StreamContainer:       "mkv",
			},
			CallContext:   testCallContext(up),
			Method:        http.MethodGet,
			Container:     "mkv",
			ClientName:    "Infuse",
			ClientHeaders: http.Header{"Range": {"bytes=0-1023"}},
			BoundStreamURL: server.URL + "/Videos/42/stream.mkv?api_key=SECRET_LONG_TERM_TOKEN_998877&keep=ok",
		})
		if err != nil {
			t.Fatalf("ResolveStream: %v", err)
		}
		if dec.Mode != transport.ModeDirect {
			t.Fatalf("expected direct mode after unauthenticated origin proof, got %+v", dec)
		}
		if dec.RedirectURL == "" || dec.OpenResponse != nil {
			t.Fatalf("expected redirect URL and no open response for direct mode, got %+v", dec)
		}
		if authHits.Load() == 0 || unauthHits.Load() == 0 {
			t.Fatalf("expected authenticated origin request and unauthenticated proof, auth=%d unauth=%d", authHits.Load(), unauthHits.Load())
		}
		target, err := url.Parse(dec.RedirectURL)
		if err != nil {
			t.Fatalf("parse redirect URL: %v", err)
		}
		for key := range target.Query() {
			if strings.EqualFold(key, "api_key") {
				t.Fatalf("redirect URL contains long-term credential query key %q: %s", key, dec.RedirectURL)
			}
		}
		if strings.Contains(dec.RedirectURL, "SECRET_LONG_TERM_TOKEN_998877") {
			t.Fatalf("redirect URL contains long-term token: %s", dec.RedirectURL)
		}
	})

	t.Run("credential-required origin falls back with original response", func(t *testing.T) {
		var authHits, unauthHits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authenticated := r.Header.Get("X-Emby-Token") != "" ||
				r.Header.Get("Authorization") != "" ||
				r.Header.Get("X-Emby-Authorization") != ""
			if authenticated {
				authHits.Add(1)
				w.Header().Set("Content-Type", "video/x-matroska")
				w.Header().Set("Content-Range", "bytes 0-10/100")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write([]byte("authenticated"))
				return
			}
			unauthHits.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("authentication required"))
		}))
		t.Cleanup(server.Close)

		up := newTestUpstream(store, t, server.URL)
		mgr := transport.NewManager(store, upClient, config.Default().Transport, nil, logger)
		mgr.SetAllowPrivateRedirectTargetsForTest(true)

		dec, err := mgr.ResolveStream(context.Background(), transport.ResolveStreamRequest{
			Session: &storage.PlaybackSession{
				UpstreamID:            up.ID,
				UpstreamItemID:        "42",
				UpstreamMediaSourceID: "ms-42",
				StreamContainer:       "mkv",
			},
			CallContext:   testCallContext(up),
			Method:        http.MethodGet,
			Container:     "mkv",
			ClientName:    "Infuse",
			ClientHeaders: http.Header{"Range": {"bytes=0-1023"}},
		})
		if err != nil {
			t.Fatalf("ResolveStream: %v", err)
		}
		if dec.Mode != transport.ModeProxy || dec.OpenResponse == nil {
			t.Fatalf("expected proxy fallback with original open response, got %+v", dec)
		}
		if dec.FallbackReason == "" || (!strings.Contains(strings.ToLower(dec.FallbackReason), "credential") && !strings.Contains(strings.ToLower(dec.FallbackReason), "origin")) {
			t.Fatalf("fallback reason should mention origin or credentials, got %q", dec.FallbackReason)
		}
		if authHits.Load() == 0 || unauthHits.Load() == 0 {
			t.Fatalf("expected authenticated origin request and unauthenticated probe, auth=%d unauth=%d", authHits.Load(), unauthHits.Load())
		}
		body, readErr := io.ReadAll(dec.OpenResponse.Body)
		closeErr := dec.OpenResponse.Body.Close()
		if readErr != nil {
			t.Fatalf("read original open response: %v", readErr)
		}
		if closeErr != nil {
			t.Fatalf("close original open response: %v", closeErr)
		}
		if string(body) != "authenticated" {
			t.Fatalf("expected original authenticated response body, got %q", body)
		}
	})
}
