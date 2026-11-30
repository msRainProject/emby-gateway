package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"time"

	"relay/internal/config"
	"relay/internal/storage"
	"relay/internal/upstream"
)

const (
	// Policy modes configurable globally or per upstream.
	PolicyInherit  = "inherit"
	PolicyAuto     = "auto"
	PolicyRedirect = "redirect"
	PolicyProxy    = "proxy"

	// Observed actual transport modes recorded on playback sessions and upstreams.
	ModeProxy       = "proxy"
	ModeDirect      = "direct"
	ModeCDNRedirect = "cdn_redirect"

	// Upstream direct-redirect capability states.
	StatusSupported   = "supported"
	StatusUnsupported = "unsupported"
	StatusConditional = "conditional"
	StatusUnknown     = "unknown"
	StatusFailed      = "failed"

	maxDrainBytes = 512
)

var (
	ErrRedirectLoop              = errors.New("upstream redirect loop detected")
	ErrTooManyRedirects          = errors.New("upstream exceeded maximum redirect hops")
	ErrDirectRedirectUnsupported = errors.New("authorized direct redirect unavailable for this media source")
)

// RuntimePolicy provides live global transport defaults (loaded from config + system_settings).
type RuntimePolicy struct {
	DefaultMode     string
	DisabledClients []string
}

// Manager coordinates Smart Auto / Direct Redirect / Proxy Pass decisions, non-following
// redirect chain inspection, security validation, and controlled diagnostic probing.
type Manager struct {
	store    *storage.Store
	upClient *upstream.Client
	cfg      config.TransportConfig
	policyFn func() RuntimePolicy
	logger   *slog.Logger

	// allowPrivateRedirectTargets is strictly false in production so Relay never redirects
	// clients to RFC1918/loopback/internal addresses. Only enabled by unit tests using httptest.
	allowPrivateRedirectTargets bool

	compatMu    sync.RWMutex
	compatCache map[string]redirectCompatEntry
}

// NewManager creates a Transport Manager with safe production defaults.
func NewManager(
	store *storage.Store,
	upClient *upstream.Client,
	cfg config.TransportConfig,
	policyFn func() RuntimePolicy,
	logger *slog.Logger,
) *Manager {
	if cfg.DefaultMode == "" {
		cfg.DefaultMode = PolicyAuto
	}
	if cfg.MaxRedirectHops <= 0 {
		cfg.MaxRedirectHops = 6
	}
	if cfg.ProbeMaxBytes <= 0 {
		cfg.ProbeMaxBytes = 1 << 20
	}
	if cfg.ProbeTimeout <= 0 {
		cfg.ProbeTimeout = 12 * time.Second
	}
	if cfg.CheckCacheTTL <= 0 {
		cfg.CheckCacheTTL = 24 * time.Hour
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Manager{
		store:    store,
		upClient: upClient,
		cfg:      cfg,
		policyFn: policyFn,
		logger:   logger,
	}
}

// NormalizePolicyMode validates and normalizes a per-upstream transport mode.
func NormalizePolicyMode(raw string, allowInherit bool) (string, bool) {
	m := strings.ToLower(strings.TrimSpace(raw))
	if m == "" {
		if allowInherit {
			return PolicyInherit, true
		}
		return PolicyAuto, true
	}
	switch m {
	case PolicyAuto, PolicyRedirect, PolicyProxy, PolicyDirect:
		return m, true
	case PolicyRelay:
		return PolicyProxy, true
	case PolicyInherit:
		return m, allowInherit
	default:
		return "", false
	}
}

func (m *Manager) currentPolicy() RuntimePolicy {
	if m != nil && m.policyFn != nil {
		p := m.policyFn()
		if p.DefaultMode == "" {
			p.DefaultMode = m.cfg.DefaultMode
		}
		return p
	}
	if m != nil {
		return RuntimePolicy{
			DefaultMode:     m.cfg.DefaultMode,
			DisabledClients: m.cfg.DisabledClients,
		}
	}
	return RuntimePolicy{DefaultMode: PolicyAuto}
}

// EffectivePolicy resolves the active transport policy for an upstream and client name,
// returning (policyMode, disabledReason).
func (m *Manager) EffectivePolicy(up storage.Upstream, clientName string) (string, string) {
	rp := m.currentPolicy()
	if isClientDisabledForRedirect(clientName, rp.DisabledClients) {
		return PolicyProxy, fmt.Sprintf("direct redirect disabled for client %q", strings.TrimSpace(clientName))
	}

	mode := strings.ToLower(strings.TrimSpace(up.TransportMode))
	if mode == PolicyRelay {
		mode = PolicyProxy
	}
	if mode == "" || mode == PolicyInherit {
		mode = strings.ToLower(strings.TrimSpace(rp.DefaultMode))
		if mode == PolicyRelay {
			mode = PolicyProxy
		}
	}
	if mode != PolicyAuto && mode != PolicyRedirect && mode != PolicyProxy && mode != PolicyDirect {
		mode = PolicyAuto
	}
	if mode == PolicyProxy {
		return PolicyProxy, ""
	}
	if !up.AllowDirectRedirect {
		if mode == PolicyRedirect || mode == PolicyDirect {
			return mode, "upstream has allow_direct_redirect disabled"
		}
		return PolicyProxy, "upstream has direct redirect disabled"
	}
	return mode, ""
}

func isClientDisabledForRedirect(clientName string, disabled []string) bool {
	cn := strings.ToLower(strings.TrimSpace(clientName))
	if cn == "" || len(disabled) == 0 {
		return false
	}
	for _, entry := range disabled {
		e := strings.ToLower(strings.TrimSpace(entry))
		if e != "" && strings.Contains(cn, e) {
			return true
		}
	}
	return false
}

// ResolveStreamRequest holds inputs for deciding whether a live video stream request should be
// redirected (302/307) or proxied via Streaming Proxy Pass.
type ResolveStreamRequest struct {
	Session        *storage.PlaybackSession
	CallContext    upstream.CallContext
	Method         string
	Container      string
	ClientName     string
	ClientHeaders  http.Header
	ClientQuery    url.Values
	BoundStreamURL string
	ForceProxy     bool // True for ephemeral (no PlaySessionId) or download requests that must hold quota.
}

// StreamDecision is the outcome of Manager.ResolveStream.
// If Mode is ModeCDNRedirect or ModeDirect, RedirectURL and RedirectStatusCode are populated and
// OpenResponse is nil.
// If Mode is ModeProxy, OpenResponse may already hold an open upstream *http.Response (caller
// owns resp.Body.Close()) to avoid duplicate upstream round-trips.
type StreamDecision struct {
	Mode               string // cdn_redirect | direct | proxy
	RedirectURL        string
	RedactedURL        string
	RedirectStatusCode int
	OpenResponse       *http.Response
	Reason             string
	FallbackReason     string
	RedirectHops       int
}

// ResolveStream evaluates transport policy and inspects upstream redirects without downloading
// video bytes when a safe authorized CDN/direct redirect is returned.
func (m *Manager) ResolveStream(ctx context.Context, req ResolveStreamRequest) (*StreamDecision, error) {
	if req.ForceProxy {
		return &StreamDecision{
			Mode:           ModeProxy,
			Reason:         "ephemeral or download request forced to proxy pass to enforce session quota",
			FallbackReason: "no persistent PlaySessionId for redirect quota tracking",
		}, nil
	}

	up := req.CallContext.Upstream
	effMode, disabledReason := m.EffectivePolicy(up, req.ClientName)

	// Fast path: Proxy Pass explicitly configured or client disabled.
	if effMode == PolicyProxy {
		reason := "configured proxy pass mode"
		if disabledReason != "" {
			reason = disabledReason
		}
		return &StreamDecision{
			Mode:           ModeProxy,
			Reason:         reason,
			FallbackReason: disabledReason,
		}, nil
	}
	if (effMode == PolicyRedirect || effMode == PolicyDirect) && disabledReason != "" {
		return nil, fmt.Errorf("%w: %s", ErrDirectRedirectUnsupported, disabledReason)
	}

	// In Smart Auto, respect an unexpired probe finding that this upstream's redirect URLs are
	// IP-bound (where handing 302 to an external player causes CDN 403). For non-IP-bound upstreams,
	// always evaluate per media source live: a single DoStreamHop costs zero extra round-trips
	// because origin 200/206 responses are passed straight into Proxy Pass via OpenResponse!
	now := time.Now().UTC()
	if effMode == PolicyAuto &&
		up.DirectIPBound &&
		up.DirectCheckExpiresAt != nil && up.DirectCheckExpiresAt.After(now) {
		fb := up.ProxyFallbackReason
		if fb == "" {
			fb = "upstream direct redirect suspected IP-bound"
		}
		return &StreamDecision{
			Mode:           ModeProxy,
			Reason:         "smart auto selected proxy pass (upstream redirect suspected IP-bound)",
			FallbackReason: fb,
		}, nil
	}

	// Check if PlaybackInfo RequiredHttpHeaders already prohibits 302 redirect.
	if reqAuth, why := RequiresExtraAuthHeaders(req.CallContext.ExtraStreamHeaders); reqAuth {
		if effMode == PolicyRedirect {
			return nil, fmt.Errorf("%w: %s", ErrDirectRedirectUnsupported, why)
		}
		return &StreamDecision{
			Mode:           ModeProxy,
			Reason:         "smart auto fallback to proxy pass",
			FallbackReason: why,
		}, nil
	}

	originURL, err := upstream.ValidateUpstreamURL(up.BaseURL)
	if err != nil {
		return nil, err
	}

	// Build ordered initial stream target candidates (matching proxy.Streamer candidate order).
	candidates := buildStreamCandidateURLs(req.Session, up.BaseURL, req.BoundStreamURL, req.Container, req.ClientQuery)
	if len(candidates) == 0 {
		return nil, errors.New("no valid upstream stream URL candidates")
	}

	var lastErr error
	for idx, cand := range candidates {
		dec, tryErr := m.inspectCandidateForStream(ctx, originURL, req, cand, effMode)
		if tryErr == nil && dec != nil {
			return dec, nil
		}
		lastErr = tryErr
		if ctx.Err() != nil || idx == len(candidates)-1 {
			break
		}
		// Only try alternate Emby stream path candidates on retryable 404/405 path errors.
		if !upstream.IsRetryableBoundStreamError(tryErr) {
			break
		}
	}
	return nil, lastErr
}

type candidateTarget struct {
	URL        *url.URL
	SameOrigin bool
}

func buildStreamCandidateURLs(sess *storage.PlaybackSession, baseURL, boundURL, container string, clientQuery url.Values) []candidateTarget {
	out := make([]candidateTarget, 0, 5)
	seen := make(map[string]struct{}, 5)
	add := func(u *url.URL, sameOrig bool) {
		if u == nil {
			return
		}
		key := u.String()
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		out = append(out, candidateTarget{URL: u, SameOrigin: sameOrig})
	}

	if strings.TrimSpace(boundURL) != "" && !upstream.DirectURLUsesCDNPlayPath(boundURL) {
		if prim, fb, sameOrig, err := upstream.ResolveStreamURL(baseURL, boundURL); err == nil {
			add(prim, sameOrig)
			if fb != nil {
				add(fb, true)
			}
		}
	}

	if sess == nil || strings.TrimSpace(sess.UpstreamItemID) == "" {
		return out
	}

	q := url.Values{}
	if clientQuery != nil {
		for _, k := range []string{"AudioStreamIndex", "SubtitleStreamIndex", "StartTimeTicks", "Tag"} {
			if v := strings.TrimSpace(clientQuery.Get(k)); v != "" {
				q.Set(k, v)
			}
		}
	}
	q.Set("Static", "true")
	if sess.UpstreamMediaSourceID != "" {
		q.Set("MediaSourceId", sess.UpstreamMediaSourceID)
	}
	if sess.UpstreamPlaySessionID != "" {
		q.Set("PlaySessionId", sess.UpstreamPlaySessionID)
	}

	fallbackContainer := strings.ToLower(strings.TrimSpace(container))
	if fallbackContainer == "" {
		fallbackContainer = strings.ToLower(strings.TrimSpace(sess.StreamContainer))
	}
	escID := url.PathEscape(sess.UpstreamItemID)
	paths := make([]string, 0, 4)
	if container != "" {
		paths = append(paths, fmt.Sprintf("/Videos/%s/stream.%s", escID, container))
	} else {
		paths = append(paths, fmt.Sprintf("/Videos/%s/stream", escID))
	}
	if fallbackContainer != "" {
		if container == "" {
			paths = append(paths, fmt.Sprintf("/Videos/%s/stream.%s", escID, fallbackContainer))
		}
		paths = append(paths, fmt.Sprintf("/videos/%s/original.%s", escID, fallbackContainer))
	}
	if container != "" {
		paths = append(paths, fmt.Sprintf("/Videos/%s/stream", escID))
	}
	for _, p := range paths {
		if u, err := upstream.BuildStreamAPIURL(baseURL, p, q); err == nil {
			add(u, true)
		}
	}
	return out
}

func (m *Manager) inspectCandidateForStream(
	ctx context.Context,
	originURL *url.URL,
	req ResolveStreamRequest,
	initial candidateTarget,
	effMode string,
) (*StreamDecision, error) {
	allowTokenRedirect := CanAllowTokenRedirect(req.CallContext.Upstream, req.CallContext.Account)
	// If boundURL itself is ALREADY a cross-origin CDN URL (e.g. returned directly inside
	// PlaybackInfo DirectStreamUrl without requiring an upstream hop!), evaluate it directly!
	if !initial.SameOrigin {
		assessment := InspectRedirectURLWithOptions(
			originURL,
			initial.URL,
			false,
			req.CallContext.AccessToken,
			req.CallContext.Password,
			req.CallContext.ExtraStreamHeaders,
			false,
			allowTokenRedirect,
		)
		if assessment.Safe {
			if err := m.checkClientRedirectHostSSRF(ctx, req.CallContext.Upstream, initial.URL.Hostname()); err != nil {
				assessment.Safe = false
				assessment.Reason = "redirect host failed public SSRF validation"
			}
		}
		if assessment.Safe {
			if assessment.ContainsLongTermCred {
				if ok, incompatReason := m.checkTokenRedirectClientCompat(ctx, originURL, req, initial.URL); !ok {
					if effMode == PolicyRedirect || effMode == PolicyDirect {
						return nil, fmt.Errorf("%w: %s", ErrDirectRedirectUnsupported, incompatReason)
					}
					return &StreamDecision{
						Mode:           ModeProxy,
						Reason:         "smart auto fallback to proxy pass",
						FallbackReason: incompatReason,
					}, nil
				}
			}
			return &StreamDecision{
				Mode:               ModeCDNRedirect,
				RedirectURL:        initial.URL.String(),
				RedactedURL:        RedactURL(initial.URL, req.CallContext.AccessToken, req.CallContext.Password),
				RedirectStatusCode: http.StatusFound,
				Reason:             "authorized CDN URL from PlaybackInfo",
			}, nil
		}
		if effMode == PolicyRedirect {
			return nil, fmt.Errorf("%w: %s", ErrDirectRedirectUnsupported, assessment.Reason)
		}
		return &StreamDecision{
			Mode:           ModeProxy,
			Reason:         "smart auto fallback to proxy pass",
			FallbackReason: assessment.Reason,
		}, nil
	}

	jar, _ := cookiejar.New(nil)
	visited := make(map[string]struct{}, m.cfg.MaxRedirectHops+2)
	currURL := initial.URL
	currSameOrig := initial.SameOrigin
	originSetCookie := false
	maxHops := m.cfg.MaxRedirectHops
	if maxHops <= 0 {
		maxHops = 6
	}

	for hop := 0; hop <= maxHops; hop++ {
		canon := currURL.String()
		if _, seen := visited[canon]; seen {
			return nil, ErrRedirectLoop
		}
		visited[canon] = struct{}{}

		resp, _, err := m.upClient.DoStreamHop(ctx, req.CallContext, req.Method, currURL, currSameOrig, req.ClientHeaders, jar)
		if err != nil {
			return nil, err
		}

		if currSameOrig && len(resp.Header.Values("Set-Cookie")) > 0 {
			originSetCookie = true
		}

		if IsRedirectStatus(resp.StatusCode) {
			loc := strings.TrimSpace(resp.Header.Get("Location"))
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
			_ = resp.Body.Close()

			if loc == "" {
				if effMode == PolicyRedirect {
					return nil, fmt.Errorf("%w: upstream returned HTTP %d without Location header", ErrDirectRedirectUnsupported, resp.StatusCode)
				}
				return &StreamDecision{
					Mode:           ModeProxy,
					Reason:         "smart auto fallback to proxy pass",
					FallbackReason: fmt.Sprintf("upstream returned HTTP %d without Location header", resp.StatusCode),
					RedirectHops:   hop,
				}, nil
			}
			if hop == maxHops {
				if effMode == PolicyAuto {
					return &StreamDecision{
						Mode:           ModeProxy,
						Reason:         "smart auto fallback to proxy pass",
						FallbackReason: ErrTooManyRedirects.Error(),
						RedirectHops:   hop,
					}, nil
				}
				return nil, ErrTooManyRedirects
			}

			nextURL, resolveErr := resolveRedirectLocation(currURL, originURL, loc)
			if resolveErr != nil {
				if effMode == PolicyRedirect {
					return nil, fmt.Errorf("%w: %v", ErrDirectRedirectUnsupported, resolveErr)
				}
				return &StreamDecision{
					Mode:           ModeProxy,
					Reason:         "smart auto fallback to proxy pass",
					FallbackReason: resolveErr.Error(),
					RedirectHops:   hop + 1,
				}, nil
			}
			if _, seen := visited[nextURL.String()]; seen {
				return nil, ErrRedirectLoop
			}

			nextSameOrig := upstream.IsSameOriginForCredentials(originURL, nextURL)
			assessment := InspectRedirectURLWithOptions(
				originURL,
				nextURL,
				nextSameOrig,
				req.CallContext.AccessToken,
				req.CallContext.Password,
				req.CallContext.ExtraStreamHeaders,
				originSetCookie,
				allowTokenRedirect,
			)

			// If this hop leaves the upstream origin to a safe CDN URL (or is a safe self-signed
			// direct URL), verify public-IP SSRF and redirect the player immediately — 0 video bytes!
			if assessment.Safe {
				if ssrfErr := m.checkClientRedirectHostSSRF(ctx, req.CallContext.Upstream, nextURL.Hostname()); ssrfErr != nil {
					assessment.Safe = false
					assessment.Reason = "redirect target blocked by public SSRF guard"
				}
			}
			if assessment.Safe {
				if assessment.ContainsLongTermCred {
					if ok, incompatReason := m.checkTokenRedirectClientCompat(ctx, originURL, req, nextURL); !ok {
						if effMode == PolicyRedirect || effMode == PolicyDirect {
							return nil, fmt.Errorf("%w: %s", ErrDirectRedirectUnsupported, incompatReason)
						}
						return &StreamDecision{
							Mode:           ModeProxy,
							Reason:         "smart auto fallback to proxy pass",
							FallbackReason: incompatReason,
							RedirectHops:   hop + 1,
						}, nil
					}
				}
				mode := ModeDirect
				reason := fmt.Sprintf("authorized direct redirect (HTTP %d, hops=%d)", resp.StatusCode, hop+1)
				if assessment.IsCDNRedirect {
					mode = ModeCDNRedirect
					reason = fmt.Sprintf("authorized CDN redirect (HTTP %d, hops=%d)", resp.StatusCode, hop+1)
				}
				return &StreamDecision{
					Mode:               mode,
					RedirectURL:        nextURL.String(),
					RedactedURL:        RedactURL(nextURL, req.CallContext.AccessToken, req.CallContext.Password),
					RedirectStatusCode: ClientRedirectStatusCode(resp.StatusCode),
					Reason:             reason,
					RedirectHops:       hop + 1,
				}, nil
			}

			// Not safe to expose directly to client. Follow internally (same-origin
			// /play/video gates AND credentialed CDN hops) in case a later hop is a
			// short-lived signed URL the player can use. Login/web UI is never followed.
			if !assessment.IsLoginRedirect {
				currURL = nextURL
				currSameOrig = nextSameOrig
				continue
			}

			// Cross-origin unsafe redirect (or login redirect): NEVER expose to client!
			if effMode == PolicyRedirect {
				return nil, fmt.Errorf("%w: %s", ErrDirectRedirectUnsupported, assessment.Reason)
			}
			return &StreamDecision{
				Mode:           ModeProxy,
				Reason:         "smart auto fallback to proxy pass",
				FallbackReason: assessment.Reason,
				RedirectHops:   hop + 1,
			}, nil
		}

		// Non-redirect response (200/206/304/416 or 4xx/5xx error).
		switch resp.StatusCode {
		case http.StatusOK, http.StatusPartialContent:
			// Never fabricate an origin-direct redirect from a HEAD response: some upstreams
			// (such as UHD) answer HEAD with HTTP 200 on origin while answering GET with a 302
			// to CDN. Serve HEAD metadata directly without poisoning session redirect bindings.
			if req.Method == http.MethodHead {
				if effMode == PolicyRedirect && !allowTokenRedirect {
					_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
					_ = resp.Body.Close()
					return nil, fmt.Errorf("%w: upstream served HTTP %d directly without redirect", ErrDirectRedirectUnsupported, resp.StatusCode)
				}
				return &StreamDecision{
					Mode:           ModeProxy,
					OpenResponse:   resp,
					Reason:         fmt.Sprintf("upstream served HEAD directly (HTTP %d)", resp.StatusCode),
					FallbackReason: "HEAD request served directly without origin redirect",
					RedirectHops:   hop,
				}, nil
			}
			if effMode == PolicyRedirect && !allowTokenRedirect {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
				_ = resp.Body.Close()
				return nil, fmt.Errorf("%w: upstream served HTTP %d directly without redirect", ErrDirectRedirectUnsupported, resp.StatusCode)
			}
			if effMode == PolicyAuto || effMode == PolicyDirect || (effMode == PolicyRedirect && allowTokenRedirect) {
				if direct, fallbackReason := m.tryOriginDirect(ctx, originURL, req, currURL, resp.StatusCode); direct != nil {
					direct.RedirectHops = hop
					direct.Reason = fmt.Sprintf("%s (upstream redirect hops=%d)", direct.Reason, hop)
					_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
					_ = resp.Body.Close()
					return direct, nil
				} else {
					if effMode == PolicyRedirect {
						_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
						_ = resp.Body.Close()
						return nil, fmt.Errorf("%w: %s", ErrDirectRedirectUnsupported, fallbackReason)
					}
					return &StreamDecision{
						Mode:           ModeProxy,
						OpenResponse:   resp,
						Reason:         fmt.Sprintf("upstream served media directly (HTTP %d)", resp.StatusCode),
						FallbackReason: fallbackReason,
						RedirectHops:   hop,
					}, nil
				}
			}
			return &StreamDecision{
				Mode:           ModeProxy,
				OpenResponse:   resp,
				Reason:         fmt.Sprintf("upstream served media directly (HTTP %d)", resp.StatusCode),
				FallbackReason: "no safe redirect URL offered by upstream",
				RedirectHops:   hop,
			}, nil
		case http.StatusNotModified, http.StatusRequestedRangeNotSatisfiable:
			if effMode == PolicyRedirect {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
				_ = resp.Body.Close()
				return nil, fmt.Errorf("%w: upstream served HTTP %d directly without redirect", ErrDirectRedirectUnsupported, resp.StatusCode)
			}
			return &StreamDecision{
				Mode:           ModeProxy,
				OpenResponse:   resp,
				Reason:         fmt.Sprintf("upstream served media directly (HTTP %d)", resp.StatusCode),
				FallbackReason: "no safe redirect URL offered by upstream",
				RedirectHops:   hop,
			}, nil
		default:
			snippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxDrainBytes))
			_ = resp.Body.Close()
			classified := upstream.ClassifyHTTPResponse(resp.StatusCode, string(snippet), resp.Header)
			// Followed an unsafe cross-origin hop that did not yield a client-safe URL.
			// Keep Smart Auto on Proxy Pass instead of failing the stream.
			if hop > 0 && !currSameOrig && effMode != PolicyRedirect {
				return &StreamDecision{
					Mode:           ModeProxy,
					Reason:         "smart auto fallback to proxy pass",
					FallbackReason: classified.Error(),
					RedirectHops:   hop,
				}, nil
			}
			return nil, classified
		}
	}

	return nil, ErrTooManyRedirects
}

func (m *Manager) checkClientRedirectHostSSRF(ctx context.Context, up storage.Upstream, host string) error {
	if m != nil && m.allowPrivateRedirectTargets {
		return m.upClient.CheckHostSSRF(ctx, up, host, true)
	}
	return m.upClient.CheckHostSSRF(ctx, up, host, false)
}

// CheckClientRedirectHost re-validates that rawURL's target host passes public-only SSRF rules
// right before emitting a cached redirect Location header.
func (m *Manager) CheckClientRedirectHost(ctx context.Context, up storage.Upstream, rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Hostname() == "" {
		return errors.New("invalid cached redirect URL")
	}
	return m.checkClientRedirectHostSSRF(ctx, up, u.Hostname())
}

// RecordUpstreamSuccess persists the most recent successful playback transport mode on upstreamID.
func (m *Manager) RecordUpstreamSuccess(ctx context.Context, upstreamID, mode, fallbackReason string) {
	if m == nil || m.store == nil || upstreamID == "" || mode == "" {
		return
	}
	_ = m.store.UpdateUpstreamLastSuccessTransport(ctx, upstreamID, mode, fallbackReason)
}

// SetAllowPrivateRedirectTargetsForTest enables redirecting to private/loopback httptest servers
// exclusively inside automated unit/integration tests.
func (m *Manager) SetAllowPrivateRedirectTargetsForTest(allow bool) {
	if m != nil {
		m.allowPrivateRedirectTargets = allow
	}
}

func resolveRedirectLocation(currentURL, originURL *url.URL, rawLocation string) (*url.URL, error) {
	loc := strings.TrimSpace(rawLocation)
	if loc == "" {
		return nil, errors.New("empty redirect Location")
	}
	ref, err := url.Parse(loc)
	if err != nil {
		return nil, errors.New("invalid redirect Location URL")
	}
	resolved := currentURL.ResolveReference(ref)
	resolved.Fragment = ""

	scheme := strings.ToLower(strings.TrimSpace(resolved.Scheme))
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("disallowed redirect scheme %q", resolved.Scheme)
	}
	if strings.TrimSpace(resolved.Hostname()) == "" {
		return nil, errors.New("redirect target missing hostname")
	}

	// Same-host reverse-proxy quirk (e.g. https://origin -> http://origin:80/play/video):
	// upgrade back to the origin's HTTPS scheme before checking safety.
	if originURL != nil &&
		strings.EqualFold(originURL.Scheme, "https") &&
		scheme == "http" &&
		strings.EqualFold(originURL.Hostname(), resolved.Hostname()) &&
		(resolved.Port() == "" || resolved.Port() == "80") {
		resolved.Scheme = "https"
		resolved.Host = originURL.Host
	}
	return resolved, nil
}
