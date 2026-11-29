package transport_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"relay/internal/clientip"
	"relay/internal/config"
	"relay/internal/storage"
	"relay/internal/transport"
	"relay/internal/upstream"
	"relay/migrations"
)

func setupTransportTestStore(t *testing.T) *storage.Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "transport-test.db")
	store, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Migrate(context.Background(), migrations.FS); err != nil {
		t.Fatalf("store.Migrate: %v", err)
	}
	return store
}

var upstreamSeq atomic.Int64

func newTestUpstream(store *storage.Store, t *testing.T, baseURL string) storage.Upstream {
	t.Helper()
	seq := upstreamSeq.Add(1)
	up := &storage.Upstream{
		Name:                  fmt.Sprintf("test-upstream-%d", seq),
		BaseURL:               baseURL,
		Enabled:               true,
		AllowPrivateCIDRsJSON: `["127.0.0.0/8","::1/128"]`,
		MaxPlaybackSessions:   5,
		ConnectTimeoutMS:      5000,
		RequestTimeoutMS:      5000,
		TransportMode:         transport.PolicyAuto,
		AllowDirectRedirect:   true,
	}
	if err := store.CreateUpstream(context.Background(), up); err != nil {
		t.Fatalf("CreateUpstream: %v", err)
	}
	return *up
}

func testCallContext(up storage.Upstream) upstream.CallContext {
	return upstream.CallContext{
		Upstream: up,
		Account: storage.UpstreamAccount{
			ID:               "acc-1",
			UpstreamID:       up.ID,
			UpstreamUserID:   "up-user-1",
			UpstreamUsername: "tester",
		},
		AccessToken: "SECRET_LONG_TERM_TOKEN_998877",
		Password:    "SuperSecretPass!2026",
		DeviceAuth: &storage.DeviceAuthorization{
			UpstreamClientName: "Infuse",
			UpstreamDeviceID:   "dev-1",
			UpstreamDeviceName: "Apple TV",
		},
	}
}

func TestInspectRedirectURLSecurityInvariants(t *testing.T) {
	originHTTPS, _ := url.Parse("https://emby.example.com")
	originHTTP, _ := url.Parse("http://emby.example.com")
	token := "SECRET_EMBY_TOKEN_ABC123"
	pass := "MySecretPass!99"

	t.Run("safe cross-origin signed CDN URL", func(t *testing.T) {
		target, _ := url.Parse("https://cdn-edge.example.net/media/movie.mkv?sign=temp_sig_xyz&expires=1999999999")
		a := transport.InspectRedirectURL(originHTTPS, target, false, token, pass, nil, false)
		if !a.Safe || !a.IsCDNRedirect || !a.HasTempSignature {
			t.Fatalf("expected safe CDN redirect, got %+v", a)
		}
		redacted := transport.RedactURL(target)
		if strings.Contains(redacted, "temp_sig_xyz") || strings.Contains(redacted, "1999999999") {
			t.Fatalf("RedactURL leaked query values: %q", redacted)
		}
		if redacted != "https://cdn-edge.example.net/media/movie.mkv?keys=expires,sign" {
			t.Fatalf("unexpected redacted URL: %q", redacted)
		}
	})

	t.Run("reject embedded userinfo credentials", func(t *testing.T) {
		target, _ := url.Parse("https://alice:secret@cdn.example.net/v.mkv?sign=abc")
		a := transport.InspectRedirectURL(originHTTPS, target, false, token, pass, nil, false)
		if a.Safe || !a.ContainsLongTermCred {
			t.Fatalf("expected userinfo rejected, got %+v", a)
		}
	})

	t.Run("reject HTTPS to HTTP downgrade", func(t *testing.T) {
		target, _ := url.Parse("http://cdn.example.net/v.mkv?sign=abc")
		a := transport.InspectRedirectURL(originHTTPS, target, false, token, pass, nil, false)
		if a.Safe || !a.IsHTTPSDowngrade {
			t.Fatalf("expected HTTPS downgrade rejected, got %+v", a)
		}
	})

	t.Run("allow HTTP CDN when origin itself is HTTP", func(t *testing.T) {
		target, _ := url.Parse("http://cdn.example.net/v.mkv?sign=abc")
		a := transport.InspectRedirectURL(originHTTP, target, false, token, pass, nil, false)
		if !a.Safe {
			t.Fatalf("expected HTTP CDN allowed for HTTP origin, got %+v", a)
		}
	})

	t.Run("reject login and web UI redirects", func(t *testing.T) {
		for _, raw := range []string{
			"https://cdn.example.net/web/index.html",
			"https://cdn.example.net/auth/login?next=/v.mkv",
			"https://emby.example.com/Users/AuthenticateByName",
		} {
			target, _ := url.Parse(raw)
			a := transport.InspectRedirectURL(originHTTPS, target, false, token, pass, nil, false)
			if a.Safe || !a.IsLoginRedirect {
				t.Fatalf("expected login redirect rejected for %q, got %+v", raw, a)
			}
		}
	})

	t.Run("reject long-term credential leaks in key or value", func(t *testing.T) {
		cases := []string{
			"https://cdn.example.net/v.mkv?api_key=anything",
			"https://cdn.example.net/v.mkv?api-key=anything",
			"https://cdn.example.net/v.mkv?X-Emby-Token=anything",
			"https://cdn.example.net/v.mkv?password=anything",
			"https://cdn.example.net/v.mkv?sig=" + token,
			"https://cdn.example.net/v.mkv?sig=prefix_" + token + "_suffix",
			"https://cdn.example.net/v.mkv?note=" + url.QueryEscape(pass),
			"https://cdn.example.net/" + url.PathEscape(pass) + "/v.mkv",
			"https://cdn.example.net/%53ECRET_EMBY_TOKEN_ABC123/v.mkv?sign=ok&expires=1999999999",
			"https://cdn.example.net/v.mkv?" + token + "=1",
		}
		for _, raw := range cases {
			target, _ := url.Parse(raw)
			a := transport.InspectRedirectURL(originHTTPS, target, false, token, pass, nil, false)
			if a.Safe || !a.ContainsLongTermCred {
				t.Fatalf("expected credential leak rejected for %q, got %+v", raw, a)
			}
		}
		if got := transport.SanitizePathForDiagnostics("/play/"+token+"/movie.mkv", true, token, pass); got != "/<redacted>" {
			t.Fatalf("expected /<redacted> for credentialed path, got %q", got)
		}
		shortExp, _ := url.Parse(fmt.Sprintf("https://cdn.example.net/v.mkv?sign=ok&expires=%d", time.Now().UTC().Add(25*time.Second).Unix()))
		if ttl := transport.InferRedirectBindingTTL(shortExp, 90*time.Second); ttl <= 0 || ttl > 15*time.Second {
			t.Fatalf("expected TTL bounded to <=15s after skew, got %v", ttl)
		}
		alreadyExp, _ := url.Parse(fmt.Sprintf("https://cdn.example.net/v.mkv?sign=ok&expires=%d", time.Now().UTC().Add(10*time.Second).Unix()))
		if ttl := transport.InferRedirectBindingTTL(alreadyExp, 90*time.Second); ttl != 0 {
			t.Fatalf("expected near-expiry URL not cached (ttl=0), got %v", ttl)
		}
	})

	t.Run("same-origin requires strong temporary signature and no session cookie", func(t *testing.T) {
		unsigned, _ := url.Parse("https://emby.example.com/Videos/42/stream.mkv?Static=true&t=12345")
		if a := transport.InspectRedirectURL(originHTTPS, unsigned, true, token, pass, nil, false); a.Safe {
			t.Fatalf("expected unsigned same-origin redirect rejected, got %+v", a)
		}

		signed, _ := url.Parse("https://emby.example.com/signed/42.mkv?sign=ephemeral_hmac&expires=1999999999")
		if a := transport.InspectRedirectURL(originHTTPS, signed, true, token, pass, nil, true); a.Safe {
			t.Fatalf("expected cookie-bound same-origin redirect rejected, got %+v", a)
		}
		if a := transport.InspectRedirectURL(originHTTPS, signed, true, token, pass, nil, false); !a.Safe || a.IsCDNRedirect {
			t.Fatalf("expected signed cookieless same-origin redirect accepted, got %+v", a)
		}
	})

	t.Run("reject RequiredHttpHeaders with auth or custom headers", func(t *testing.T) {
		target, _ := url.Parse("https://cdn.example.net/v.mkv?sign=abc")
		hdr := http.Header{"Authorization": {"Bearer secret"}}
		if a := transport.InspectRedirectURL(originHTTPS, target, false, token, pass, hdr, false); a.Safe || !a.RequiresAuthHeader {
			t.Fatalf("expected extra auth header rejected, got %+v", a)
		}
		custom := http.Header{"X-CDN-Key": {"xyz"}}
		if a := transport.InspectRedirectURL(originHTTPS, target, false, token, pass, custom, false); a.Safe || !a.RequiresAuthHeader {
			t.Fatalf("expected custom header rejected, got %+v", a)
		}
	})
}

func TestResolveStream302And307CDNRedirects(t *testing.T) {
	store := setupTransportTestStore(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	upClient := upstream.NewClient(logger)
	t.Cleanup(upClient.Close)

	var cdnHits atomic.Int32
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cdnHits.Add(1)
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("video-bytes"))
	}))
	t.Cleanup(cdnSrv.Close)

	var statusToReturn atomic.Int32
	statusToReturn.Store(http.StatusFound)
	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", cdnSrv.URL+"/edge/movie.mkv?sign=short_sig_123&expires=1999999999")
		w.WriteHeader(int(statusToReturn.Load()))
	}))
	t.Cleanup(embySrv.Close)

	up := newTestUpstream(store, t, embySrv.URL)
	mgr := transport.NewManager(store, upClient, config.Default().Transport, nil, logger)
	mgr.SetAllowPrivateRedirectTargetsForTest(true)

	sess := &storage.PlaybackSession{
		ID:                    "ps-1",
		UpstreamID:            up.ID,
		UpstreamItemID:        "42",
		UpstreamMediaSourceID: "ms-42",
		StreamContainer:       "mkv",
	}

	// 302 CDN redirect
	dec, err := mgr.ResolveStream(context.Background(), transport.ResolveStreamRequest{
		Session:       sess,
		CallContext:   testCallContext(up),
		Method:        http.MethodGet,
		Container:     "mkv",
		ClientName:    "Infuse",
		ClientHeaders: http.Header{"Range": {"bytes=0-1023"}},
	})
	if err != nil {
		t.Fatalf("ResolveStream 302: %v", err)
	}
	if dec.Mode != transport.ModeCDNRedirect || dec.RedirectStatusCode != http.StatusFound {
		t.Fatalf("expected 302 cdn_redirect, got mode=%s status=%d", dec.Mode, dec.RedirectStatusCode)
	}
	if dec.OpenResponse != nil {
		t.Fatalf("expected OpenResponse nil on redirect")
	}
	if cdnHits.Load() != 0 {
		t.Fatalf("expected 0 CDN video downloads during ResolveStream, got %d", cdnHits.Load())
	}
	if strings.Contains(dec.RedactedURL, "short_sig_123") {
		t.Fatalf("RedactedURL must not leak signature: %s", dec.RedactedURL)
	}

	// 307 redirect must preserve 307
	statusToReturn.Store(http.StatusTemporaryRedirect)
	dec307, err := mgr.ResolveStream(context.Background(), transport.ResolveStreamRequest{
		Session:     sess,
		CallContext: testCallContext(up),
		Method:      http.MethodGet,
		Container:   "mkv",
		ClientName:  "Infuse",
	})
	if err != nil {
		t.Fatalf("ResolveStream 307: %v", err)
	}
	if dec307.Mode != transport.ModeCDNRedirect || dec307.RedirectStatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("expected 307 cdn_redirect, got mode=%s status=%d", dec307.Mode, dec307.RedirectStatusCode)
	}
}

func TestResolveStreamRelativeMultiHopRedirectHidesIntermediateToken(t *testing.T) {
	store := setupTransportTestStore(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	upClient := upstream.NewClient(logger)
	t.Cleanup(upClient.Close)

	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(cdnSrv.Close)

	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/emby")
		switch path {
		case "/Videos/42/stream.mkv":
			// Hop 1: relative same-origin redirect containing api_key (must NOT be exposed to client!)
			w.Header().Set("Location", "/internal/dispatch?api_key=SECRET_LONG_TERM_TOKEN_998877&step=2")
			w.WriteHeader(http.StatusFound)
		case "/internal/dispatch":
			// Hop 2: relative same-origin hop without signature
			w.Header().Set("Location", "/internal/cdn-sign")
			w.WriteHeader(http.StatusTemporaryRedirect)
		case "/internal/cdn-sign":
			// Hop 3: cross-origin safe CDN redirect
			w.Header().Set("Location", cdnSrv.URL+"/cdn/movie.mkv?sign=ephemeral_ok&expires=1999999999")
			w.WriteHeader(http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(embySrv.Close)

	up := newTestUpstream(store, t, embySrv.URL)
	mgr := transport.NewManager(store, upClient, config.Default().Transport, nil, logger)
	mgr.SetAllowPrivateRedirectTargetsForTest(true)

	dec, err := mgr.ResolveStream(context.Background(), transport.ResolveStreamRequest{
		Session: &storage.PlaybackSession{
			ID:             "ps-multi",
			UpstreamID:     up.ID,
			UpstreamItemID: "42",
		},
		CallContext: testCallContext(up),
		Method:      http.MethodGet,
		Container:   "mkv",
	})
	if err != nil {
		t.Fatalf("ResolveStream multi-hop: %v", err)
	}
	if dec.Mode != transport.ModeCDNRedirect || dec.RedirectHops != 3 {
		t.Fatalf("expected cdn_redirect after 3 hops, got mode=%s hops=%d", dec.Mode, dec.RedirectHops)
	}
	if strings.Contains(dec.RedirectURL, "SECRET_LONG_TERM_TOKEN") || strings.Contains(dec.RedirectURL, "api_key") {
		t.Fatalf("intermediate credential leaked into client RedirectURL: %s", dec.RedirectURL)
	}
	if !strings.HasPrefix(dec.RedirectURL, cdnSrv.URL+"/cdn/movie.mkv") {
		t.Fatalf("expected final CDN URL, got %s", dec.RedirectURL)
	}
}

func TestResolveStreamLoopMaxHopsAndSSRFGuard(t *testing.T) {
	store := setupTransportTestStore(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	upClient := upstream.NewClient(logger)
	t.Cleanup(upClient.Close)

	t.Run("redirect loop detected", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/step-b" {
				w.Header().Set("Location", "/Videos/42/stream.mkv")
			} else {
				w.Header().Set("Location", "/step-b")
			}
			w.WriteHeader(http.StatusFound)
		}))
		t.Cleanup(srv.Close)

		up := newTestUpstream(store, t, srv.URL)
		mgr := transport.NewManager(store, upClient, config.Default().Transport, nil, logger)
		mgr.SetAllowPrivateRedirectTargetsForTest(true)

		_, err := mgr.ResolveStream(context.Background(), transport.ResolveStreamRequest{
			Session:     &storage.PlaybackSession{UpstreamID: up.ID, UpstreamItemID: "42"},
			CallContext: testCallContext(up),
			Method:      http.MethodGet,
			Container:   "mkv",
		})
		if !errors.Is(err, transport.ErrRedirectLoop) {
			t.Fatalf("expected ErrRedirectLoop, got %v", err)
		}
	})

	t.Run("max hops exceeded", func(t *testing.T) {
		var n atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next := n.Add(1)
			w.Header().Set("Location", fmt.Sprintf("/hop/%d", next))
			w.WriteHeader(http.StatusFound)
		}))
		t.Cleanup(srv.Close)

		up := newTestUpstream(store, t, srv.URL)
		cfg := config.Default().Transport
		cfg.MaxRedirectHops = 3
		mgr := transport.NewManager(store, upClient, cfg, nil, logger)
		mgr.SetAllowPrivateRedirectTargetsForTest(true)

		// In Smart Auto, hop exhaustion falls back cleanly to Proxy Pass; in explicit Redirect mode it returns ErrTooManyRedirects.
		dec, err := mgr.ResolveStream(context.Background(), transport.ResolveStreamRequest{
			Session:     &storage.PlaybackSession{UpstreamID: up.ID, UpstreamItemID: "42"},
			CallContext: testCallContext(up),
			Method:      http.MethodGet,
			Container:   "mkv",
		})
		if err != nil || dec.Mode != transport.ModeProxy {
			t.Fatalf("expected Smart Auto fallback to proxy on hop limit, got dec=%+v err=%v", dec, err)
		}
		up.TransportMode = transport.PolicyRedirect
		_, err = mgr.ResolveStream(context.Background(), transport.ResolveStreamRequest{
			Session:     &storage.PlaybackSession{UpstreamID: up.ID, UpstreamItemID: "42"},
			CallContext: testCallContext(up),
			Method:      http.MethodGet,
			Container:   "mkv",
		})
		if !errors.Is(err, transport.ErrTooManyRedirects) {
			t.Fatalf("expected ErrTooManyRedirects in redirect mode, got %v", err)
		}
	})

	t.Run("private redirect target blocked by default public SSRF guard", func(t *testing.T) {
		cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(cdnSrv.Close)

		embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", cdnSrv.URL+"/private-cdn/movie.mkv?sign=ok")
			w.WriteHeader(http.StatusFound)
		}))
		t.Cleanup(embySrv.Close)

		up := newTestUpstream(store, t, embySrv.URL)
		// Note: allowPrivateRedirectTargets stays FALSE (production default!).
		mgr := transport.NewManager(store, upClient, config.Default().Transport, nil, logger)

		// Smart Auto must refuse to redirect to 127.0.0.1 and fall back to Proxy Pass!
		dec, err := mgr.ResolveStream(context.Background(), transport.ResolveStreamRequest{
			Session:     &storage.PlaybackSession{UpstreamID: up.ID, UpstreamItemID: "42"},
			CallContext: testCallContext(up),
			Method:      http.MethodGet,
			Container:   "mkv",
		})
		if err != nil {
			t.Fatalf("Smart Auto unexpected error: %v", err)
		}
		if dec.Mode != transport.ModeProxy || dec.RedirectURL != "" {
			t.Fatalf("expected proxy fallback for private redirect target, got %+v", dec)
		}

		// Explicit PolicyRedirect must fail with ErrDirectRedirectUnsupported!
		up.TransportMode = transport.PolicyRedirect
		_, err = mgr.ResolveStream(context.Background(), transport.ResolveStreamRequest{
			Session:     &storage.PlaybackSession{UpstreamID: up.ID, UpstreamItemID: "42"},
			CallContext: testCallContext(up),
			Method:      http.MethodGet,
			Container:   "mkv",
		})
		if !errors.Is(err, transport.ErrDirectRedirectUnsupported) {
			t.Fatalf("expected ErrDirectRedirectUnsupported for private target in redirect mode, got %v", err)
		}
	})
}

func TestResolveStreamCredentialLeakFallbackDirect206AndErrors(t *testing.T) {
	store := setupTransportTestStore(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	upClient := upstream.NewClient(logger)
	t.Cleanup(upClient.Close)

	t.Run("long-term token leaked in CDN URL falls back to proxy", func(t *testing.T) {
		cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(cdnSrv.Close)

		embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", cdnSrv.URL+"/movie.mkv?api_key=SECRET_LONG_TERM_TOKEN_998877")
			w.WriteHeader(http.StatusFound)
		}))
		t.Cleanup(embySrv.Close)

		up := newTestUpstream(store, t, embySrv.URL)
		mgr := transport.NewManager(store, upClient, config.Default().Transport, nil, logger)
		mgr.SetAllowPrivateRedirectTargetsForTest(true)

		dec, err := mgr.ResolveStream(context.Background(), transport.ResolveStreamRequest{
			Session:     &storage.PlaybackSession{UpstreamID: up.ID, UpstreamItemID: "42"},
			CallContext: testCallContext(up),
			Method:      http.MethodGet,
			Container:   "mkv",
		})
		if err != nil {
			t.Fatalf("Smart Auto unexpected error: %v", err)
		}
		if dec.Mode != transport.ModeProxy || dec.RedirectURL != "" {
			t.Fatalf("expected proxy fallback on token leak, got %+v", dec)
		}
	})

	t.Run("direct 206 response reuses OpenResponse in auto and fails in redirect", func(t *testing.T) {
		embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "video/x-matroska")
			w.Header().Set("Content-Range", "bytes 0-10/100")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("0123456789a"))
		}))
		t.Cleanup(embySrv.Close)

		up := newTestUpstream(store, t, embySrv.URL)
		mgr := transport.NewManager(store, upClient, config.Default().Transport, nil, logger)

		dec, err := mgr.ResolveStream(context.Background(), transport.ResolveStreamRequest{
			Session:     &storage.PlaybackSession{UpstreamID: up.ID, UpstreamItemID: "42"},
			CallContext: testCallContext(up),
			Method:      http.MethodGet,
			Container:   "mkv",
		})
		if err != nil {
			t.Fatalf("Smart Auto direct 206: %v", err)
		}
		if dec.Mode != transport.ModeProxy || dec.OpenResponse == nil {
			t.Fatalf("expected proxy with reusable OpenResponse, got %+v", dec)
		}
		body, _ := io.ReadAll(dec.OpenResponse.Body)
		_ = dec.OpenResponse.Body.Close()
		if string(body) != "0123456789a" {
			t.Fatalf("unexpected open response body: %q", string(body))
		}

		up.TransportMode = transport.PolicyRedirect
		_, err = mgr.ResolveStream(context.Background(), transport.ResolveStreamRequest{
			Session:     &storage.PlaybackSession{UpstreamID: up.ID, UpstreamItemID: "42"},
			CallContext: testCallContext(up),
			Method:      http.MethodGet,
			Container:   "mkv",
		})
		if !errors.Is(err, transport.ErrDirectRedirectUnsupported) {
			t.Fatalf("expected ErrDirectRedirectUnsupported when origin serves 206 in redirect mode, got %v", err)
		}
	})

	t.Run("upstream 401 403 429 errors propagate honestly", func(t *testing.T) {
		for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(code)
				_, _ = w.Write([]byte("upstream refused"))
			}))
			up := newTestUpstream(store, t, srv.URL)
			mgr := transport.NewManager(store, upClient, config.Default().Transport, nil, logger)

			_, err := mgr.ResolveStream(context.Background(), transport.ResolveStreamRequest{
				Session:     &storage.PlaybackSession{UpstreamID: up.ID, UpstreamItemID: "42"},
				CallContext: testCallContext(up),
				Method:      http.MethodGet,
				Container:   "mkv",
			})
			srv.Close()
			if err == nil {
				t.Fatalf("expected error for upstream HTTP %d, got nil", code)
			}
			var ue *upstream.UpstreamError
			if !errors.As(err, &ue) || ue.StatusCode != code {
				t.Fatalf("expected UpstreamError with HTTP %d, got %v", code, err)
			}
		}
	})

	t.Run("disabled client and cached unsupported policy", func(t *testing.T) {
		up := storage.Upstream{
			ID:                  "up-x",
			TransportMode:       transport.PolicyAuto,
			AllowDirectRedirect: true,
		}
		mgr := transport.NewManager(store, upClient, config.Default().Transport, func() transport.RuntimePolicy {
			return transport.RuntimePolicy{
				DefaultMode:     transport.PolicyAuto,
				DisabledClients: []string{"SenPlayer"},
			}
		}, logger)

		mode, reason := mgr.EffectivePolicy(up, "SenPlayer iOS")
		if mode != transport.PolicyProxy || !strings.Contains(reason, "disabled") {
			t.Fatalf("expected disabled client forced to proxy, got mode=%s reason=%q", mode, reason)
		}

		// Ephemeral / ForceProxy requests always stay in Proxy Pass to hold session quota.
		decForce, err := mgr.ResolveStream(context.Background(), transport.ResolveStreamRequest{
			Session:     &storage.PlaybackSession{UpstreamID: up.ID, UpstreamItemID: "42"},
			CallContext: testCallContext(up),
			Method:      http.MethodGet,
			ClientName:  "Infuse",
			ForceProxy:  true,
		})
		if err != nil || decForce.Mode != transport.ModeProxy {
			t.Fatalf("expected ForceProxy -> proxy, got dec=%+v err=%v", decForce, err)
		}

		// Unexpired DirectIPBound upstream falls back to Proxy Pass in Smart Auto.
		future := time.Now().UTC().Add(2 * time.Hour)
		up.DirectIPBound = true
		up.DirectCheckExpiresAt = &future
		up.ProxyFallbackReason = "CDN returned 403 IP mismatch"
		cc := testCallContext(up)
		dec, err := mgr.ResolveStream(context.Background(), transport.ResolveStreamRequest{
			Session:     &storage.PlaybackSession{UpstreamID: up.ID, UpstreamItemID: "42"},
			CallContext: cc,
			Method:      http.MethodGet,
			ClientName:  "Infuse",
		})
		if err != nil {
			t.Fatalf("IP-bound ResolveStream: %v", err)
		}
		if dec.Mode != transport.ModeProxy || dec.FallbackReason != "CDN returned 403 IP mismatch" {
			t.Fatalf("expected IP-bound proxy fallback, got %+v", dec)
		}
	})
}

func TestProbeUpstreamControlledRangeAndNoCrossOriginHeaderLeak(t *testing.T) {
	store := setupTransportTestStore(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	upClient := upstream.NewClient(logger)
	t.Cleanup(upClient.Close)

	payload := bytes.Repeat([]byte("M"), 2<<20) // 2 MiB media payload

	t.Run("206 CDN redirect strips all sensitive headers and persists check", func(t *testing.T) {
		var leakedHeader string
		var seenRange string
		cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for _, forbidden := range []string{
				"Authorization",
				"X-Emby-Authorization",
				"X-Emby-Token",
				"X-MediaBrowser-Token",
				"Cookie",
				"X-Forwarded-For",
				"X-Real-IP",
			} {
				if v := r.Header.Get(forbidden); v != "" {
					leakedHeader = forbidden + "=" + v
				}
			}
			seenRange = r.Header.Get("Range")
			w.Header().Set("Content-Type", "video/x-matroska")
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-65535/%d", len(payload)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[:65536])
		}))
		t.Cleanup(cdnSrv.Close)

		embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			path := strings.TrimPrefix(r.URL.Path, "/emby")
			switch {
			case path == "/System/Info":
				_ = json.NewEncoder(w).Encode(map[string]any{"Id": "srv-1", "ServerName": "MockEmby"})
			case strings.HasSuffix(path, "/Items"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{{"Id": "item-99", "Name": "Interstellar"}},
				})
			case strings.Contains(path, "/PlaybackInfo"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"PlaySessionId": "up-ps-99",
					"MediaSources": []map[string]any{{
						"Id":              "ms-99",
						"Container":       "mkv",
						"DirectStreamUrl": "/Videos/item-99/stream.mkv?Static=true&MediaSourceId=ms-99",
					}},
				})
			case path == "/Videos/item-99/stream.mkv":
				// Set an origin cookie to ensure it NEVER leaks cross-origin to CDN!
				w.Header().Set("Set-Cookie", "emby_session=secret_cookie_value; Path=/")
				w.Header().Set("Location", cdnSrv.URL+"/cdn/interstellar.mkv?sign=ephemeral_cdn_sig&expires=1999999999")
				w.WriteHeader(http.StatusFound)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(embySrv.Close)

		up := newTestUpstream(store, t, embySrv.URL)
		cc := testCallContext(up)
		cc.ClientIP = clientip.Info{ClientRealIP: "203.0.113.50"}

		mgr := transport.NewManager(store, upClient, config.Default().Transport, nil, logger)
		mgr.SetAllowPrivateRedirectTargetsForTest(true)

		report, chk, err := mgr.ProbeUpstream(context.Background(), cc, transport.ProbeOptions{
			ClientUA:      "Infuse/8.0",
			PersistResult: true,
		})
		if err != nil {
			t.Fatalf("ProbeUpstream: %v", err)
		}
		if leakedHeader != "" {
			t.Fatalf("SECURITY VIOLATION: cross-origin CDN received sensitive header: %s", leakedHeader)
		}
		if seenRange != "bytes=0-65535" {
			t.Fatalf("expected Range bytes=0-65535 on CDN probe, got %q", seenRange)
		}
		if report.Status != transport.StatusSupported || !report.HasCDNRedirect || !report.SafeRedirectURL || !report.RangeSupported || !report.ServerRedirectReady {
			t.Fatalf("unexpected probe report: %+v", report)
		}
		if report.ClientDirectVerified {
			t.Fatalf("server-side probe must NEVER claim ClientDirectVerified=true")
		}
		if report.BytesRead != 65536 {
			t.Fatalf("expected 65536 bytes read, got %d", report.BytesRead)
		}
		if chk == nil || strings.Contains(chk.DetailsJSON, "ephemeral_cdn_sig") {
			t.Fatalf("persisted check leaked signed CDN parameter value: %s", chk.DetailsJSON)
		}

		// Verify SQLite persistence updated upstream summary + check history.
		gotUp, err := store.GetUpstreamByID(context.Background(), up.ID)
		if err != nil {
			t.Fatalf("GetUpstreamByID: %v", err)
		}
		if gotUp.DirectRedirectStatus != transport.StatusSupported || !gotUp.DirectCDNDetected || !gotUp.DirectRangeSupported {
			t.Fatalf("upstream transport capability not persisted cleanly: %+v", gotUp)
		}
		checks, err := store.ListUpstreamTransportChecks(context.Background(), up.ID, 5)
		if err != nil || len(checks) != 1 {
			t.Fatalf("expected 1 persisted check, got len=%d err=%v", len(checks), err)
		}
	})

	t.Run("HTTP 200 full-file CDN response stops at 64 KiB cap", func(t *testing.T) {
		cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "video/mp4")
			w.WriteHeader(http.StatusOK) // ignores Range, tries to stream 2 MiB
			_, _ = w.Write(payload)
		}))
		t.Cleanup(cdnSrv.Close)

		embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			path := strings.TrimPrefix(r.URL.Path, "/emby")
			switch {
			case path == "/System/Info":
				_ = json.NewEncoder(w).Encode(map[string]any{"Id": "srv-2"})
			case strings.Contains(path, "/PlaybackInfo"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"MediaSources": []map[string]any{{"Id": "ms-2", "Container": "mp4"}},
				})
			default:
				w.Header().Set("Location", cdnSrv.URL+"/video.mp4?sign=ok")
				w.WriteHeader(http.StatusFound)
			}
		}))
		t.Cleanup(embySrv.Close)

		up := newTestUpstream(store, t, embySrv.URL)
		mgr := transport.NewManager(store, upClient, config.Default().Transport, nil, logger)
		mgr.SetAllowPrivateRedirectTargetsForTest(true)

		report, _, err := mgr.ProbeUpstream(context.Background(), testCallContext(up), transport.ProbeOptions{
			ItemID:        "item-200",
			ItemTitle:     "NoRangeMovie",
			PersistResult: false,
		})
		if err != nil {
			t.Fatalf("ProbeUpstream 200: %v", err)
		}
		if report.BytesRead > 65536 {
			t.Fatalf("probe exceeded 64 KiB cap: read %d bytes", report.BytesRead)
		}
		if report.Status != transport.StatusConditional || report.RangeSupported {
			t.Fatalf("expected conditional without Range support, got status=%s range=%v", report.Status, report.RangeSupported)
		}
	})

	t.Run("CDN 403 marks unsupported and IPBoundSuspected", func(t *testing.T) {
		cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("ip mismatch"))
		}))
		t.Cleanup(cdnSrv.Close)

		embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			path := strings.TrimPrefix(r.URL.Path, "/emby")
			switch {
			case path == "/System/Info":
				_ = json.NewEncoder(w).Encode(map[string]any{"Id": "srv-3"})
			case strings.Contains(path, "/PlaybackInfo"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"MediaSources": []map[string]any{{"Id": "ms-3", "Container": "mkv"}},
				})
			default:
				w.Header().Set("Location", cdnSrv.URL+"/video.mkv?sign=ok")
				w.WriteHeader(http.StatusFound)
			}
		}))
		t.Cleanup(embySrv.Close)

		up := newTestUpstream(store, t, embySrv.URL)
		mgr := transport.NewManager(store, upClient, config.Default().Transport, nil, logger)
		mgr.SetAllowPrivateRedirectTargetsForTest(true)

		report, _, err := mgr.ProbeUpstream(context.Background(), testCallContext(up), transport.ProbeOptions{
			ItemID:        "item-403",
			PersistResult: false,
		})
		if err != nil {
			t.Fatalf("ProbeUpstream 403: %v", err)
		}
		if report.Status != transport.StatusUnsupported || !report.IPBoundSuspected || report.RecommendedMode != transport.PolicyProxy {
			t.Fatalf("expected unsupported + IPBoundSuspected + proxy recommendation, got %+v", report)
		}
	})
}
