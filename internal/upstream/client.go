package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"time"

	"relay/internal/clientip"
	"relay/internal/storage"
)

const (
	maxErrorBodyBytes    = 8 * 1024
	maxJSONResponseBytes = 32 * 1024 * 1024
)

// CallContext carries per-request upstream configuration, user-isolated credentials,
// deterministic device authorization identity, and resolved client IP metadata.
type CallContext struct {
	Upstream           storage.Upstream
	Account            storage.UpstreamAccount
	AccessToken        string
	Password           string
	DeviceAuth         *storage.DeviceAuthorization
	ClientIP           clientip.Info
	ExtraStreamHeaders http.Header
}

// PublicInfo represents Emby's /System/Info/Public DTO.
type PublicInfo struct {
	ServerName   string `json:"ServerName"`
	Version      string `json:"Version"`
	ID           string `json:"Id"`
	LocalAddress string `json:"LocalAddress"`
	WanAddress   string `json:"WanAddress"`
}

// AuthResponse represents Emby's /Users/AuthenticateByName response DTO.
type AuthResponse struct {
	AccessToken string `json:"AccessToken"`
	ServerID    string `json:"ServerId"`
	User        struct {
		ID   string `json:"Id"`
		Name string `json:"Name"`
	} `json:"User"`
}

type transportSlotKey struct {
	upstreamID string
	streaming  bool
}

type transportConfig struct {
	allowPrivateJSON string
	outboundProxyURL string
	connectTimeoutMS int
	requestTimeoutMS int
}

type cachedTransport struct {
	cfg   transportConfig
	tr    *http.Transport
	guard *SSRFGuard
}

// Client executes SSRF-guarded control-plane JSON requests and long-lived streaming requests
// against authorized upstream Emby servers.
type Client struct {
	logger     *slog.Logger
	mu         sync.RWMutex
	transports map[transportSlotKey]*cachedTransport
}

// NewClient constructs a new upstream Emby Client.
func NewClient(logger *slog.Logger) *Client {
	if logger == nil {
		logger = slog.Default()
	}
	return &Client{
		logger:     logger,
		transports: make(map[transportSlotKey]*cachedTransport),
	}
}

// Close closes idle connections on all cached upstream transports.
func (c *Client) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, entry := range c.transports {
		entry.tr.CloseIdleConnections()
		delete(c.transports, k)
	}
}

// BuildEmbyAuthHeader constructs a valid Emby MediaBrowser authorization header
// bound to deviceAuth's stable per-(user, device, upstream_account) identity.
func BuildEmbyAuthHeader(deviceAuth *storage.DeviceAuthorization, token string) string {
	clientName := "Relay"
	deviceName := "Relay Gateway"
	deviceID := "relay-gateway-default"
	version := "1.0.0"

	if deviceAuth != nil {
		if v := strings.TrimSpace(deviceAuth.UpstreamClientName); v != "" {
			clientName = v
		}
		if v := strings.TrimSpace(deviceAuth.UpstreamDeviceName); v != "" {
			deviceName = v
		}
		if v := strings.TrimSpace(deviceAuth.UpstreamDeviceID); v != "" {
			deviceID = v
		}
		if v := strings.TrimSpace(deviceAuth.UpstreamClientVersion); v != "" {
			version = v
		}
	}

	var b strings.Builder
	b.WriteString("MediaBrowser ")
	fmt.Fprintf(&b, `Client="%s", Device="%s", DeviceId="%s", Version="%s"`,
		sanitizeHeaderParam(clientName),
		sanitizeHeaderParam(deviceName),
		sanitizeHeaderParam(deviceID),
		sanitizeHeaderParam(version),
	)
	if tok := strings.TrimSpace(token); tok != "" {
		fmt.Fprintf(&b, `, Token="%s"`, sanitizeHeaderParam(tok))
	}
	return b.String()
}

func (c *Client) getTransport(up storage.Upstream, streaming bool) (*http.Transport, *SSRFGuard, bool, error) {
	if up.ID == "" {
		tr, guard, err := BuildTransport(up, streaming)
		if err != nil {
			return nil, nil, false, err
		}
		tr.DisableKeepAlives = true
		return tr, guard, false, nil
	}

	slot := transportSlotKey{upstreamID: up.ID, streaming: streaming}
	cfg := transportConfig{
		allowPrivateJSON: up.AllowPrivateCIDRsJSON,
		outboundProxyURL: up.OutboundProxyURL,
		connectTimeoutMS: up.ConnectTimeoutMS,
		requestTimeoutMS: up.RequestTimeoutMS,
	}

	c.mu.RLock()
	if existing, ok := c.transports[slot]; ok && existing.cfg == cfg {
		c.mu.RUnlock()
		return existing.tr, existing.guard, true, nil
	}
	c.mu.RUnlock()

	tr, guard, err := BuildTransport(up, streaming)
	if err != nil {
		return nil, nil, false, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.transports[slot]; ok && existing.cfg == cfg {
		tr.CloseIdleConnections()
		return existing.tr, existing.guard, true, nil
	}
	if old, ok := c.transports[slot]; ok {
		old.tr.CloseIdleConnections()
	}
	c.transports[slot] = &cachedTransport{
		cfg:   cfg,
		tr:    tr,
		guard: guard,
	}
	return tr, guard, true, nil
}

// DoJSON executes a control-plane JSON HTTP call against an upstream Emby server.
// It returns response headers, the canonical forwarded client IP (if any), and any classified error.
func (c *Client) DoJSON(ctx context.Context, cc CallContext, method, apiPath string, query url.Values, reqBody any, out any) (http.Header, string, error) {
	targetURL, err := buildUpstreamURL(cc.Upstream.BaseURL, apiPath, query)
	if err != nil {
		return nil, "", &UpstreamError{
			Category: CategoryNetwork,
			Message:  err.Error(),
			Err:      err,
		}
	}

	tr, guard, cached, err := c.getTransport(cc.Upstream, false)
	if err != nil {
		return nil, "", ClassifyTransportError(err)
	}
	if !cached {
		defer tr.CloseIdleConnections()
	}

	var bodyReader io.Reader
	hasBody := false
	if reqBody != nil {
		switch v := reqBody.(type) {
		case []byte:
			if len(v) > 0 {
				bodyReader = bytes.NewReader(v)
				hasBody = true
			}
		case json.RawMessage:
			if len(v) > 0 {
				bodyReader = bytes.NewReader(v)
				hasBody = true
			}
		default:
			encoded, marshalErr := json.Marshal(v)
			if marshalErr != nil {
				return nil, "", fmt.Errorf("encode upstream request body: %w", marshalErr)
			}
			bodyReader = bytes.NewReader(encoded)
			hasBody = true
		}
	}

	reqTimeout := time.Duration(cc.Upstream.RequestTimeoutMS) * time.Millisecond
	if reqTimeout <= 0 {
		reqTimeout = 30 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, reqTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, method, targetURL.String(), bodyReader)
	if err != nil {
		return nil, "", ClassifyTransportError(err)
	}

	req.Header.Set("Accept", "application/json")
	if hasBody {
		req.Header.Set("Content-Type", "application/json")
	}

	deviceAuth := resolveDeviceAuth(cc)
	if err := applyCustomHeaders(req.Header, cc.Upstream.CustomHeadersJSON); err != nil {
		return nil, "", &UpstreamError{
			Category: CategoryUnknown,
			Message:  err.Error(),
			Err:      err,
		}
	}
	if strings.TrimSpace(req.Header.Get("User-Agent")) == "" {
		req.Header.Set("User-Agent", buildUserAgent(deviceAuth))
	}

	forwardedIP, _ := clientip.ApplyUpstreamForwardHeaders(req.Header, cc.ClientIP, clientip.ForwardPolicy{
		Mode:          cc.Upstream.ClientIPMode,
		ForwardRealIP: cc.Upstream.ForwardRealIP,
	})

	applyEmbyAuthHeaders(req.Header, deviceAuth, cc.AccessToken)

	httpClient := &http.Client{
		Transport:     tr,
		CheckRedirect: SafeCheckRedirect(guard, targetURL.Host),
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, forwardedIP, ClassifyTransportError(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		return resp.Header, forwardedIP, ClassifyHTTPResponse(resp.StatusCode, string(snippet), resp.Header)
	}

	if out == nil || resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return resp.Header, forwardedIP, nil
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONResponseBytes+1))
	if err != nil {
		return resp.Header, forwardedIP, ClassifyTransportError(err)
	}
	if len(data) > maxJSONResponseBytes {
		return resp.Header, forwardedIP, &UpstreamError{
			Category:   CategoryUpstreamServer,
			StatusCode: resp.StatusCode,
			Message:    "upstream JSON response exceeded maximum allowed size",
		}
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return resp.Header, forwardedIP, nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return resp.Header, forwardedIP, &UpstreamError{
			Category:   CategoryUpstreamServer,
			StatusCode: resp.StatusCode,
			Message:    fmt.Sprintf("invalid JSON from upstream: %v", err),
			Err:        err,
		}
	}
	return resp.Header, forwardedIP, nil
}

// OpenStream opens a long-lived media/subtitle/image stream against an upstream Emby server.
// It uses the streaming transport (DisableCompression=true, no http.Client.Timeout) so cancellation
// is controlled exclusively by ctx. Caller owns resp.Body.Close() when err == nil.
func (c *Client) OpenStream(ctx context.Context, cc CallContext, method, apiPath string, query url.Values, reqHeaders http.Header) (*http.Response, string, error) {
	targetURL, err := buildUpstreamURL(cc.Upstream.BaseURL, apiPath, query)
	if err != nil {
		return nil, "", &UpstreamError{
			Category: CategoryNetwork,
			Message:  err.Error(),
			Err:      err,
		}
	}
	return c.openStreamTarget(ctx, cc, method, targetURL, targetURL.Host, true, reqHeaders)
}

// BuildStreamAPIURL builds a validated upstream Emby API stream URL from baseURL, apiPath, and query.
func BuildStreamAPIURL(baseURL, apiPath string, query url.Values) (*url.URL, error) {
	return buildUpstreamURL(baseURL, apiPath, query)
}

// IsSameOriginForCredentials reports whether target shares the exact scheme+host+port origin with base.
func IsSameOriginForCredentials(base, target *url.URL) bool {
	return isSameOriginForCredentials(base, target)
}

// ResolveStreamURL resolves a relative or absolute DirectStreamUrl against baseURL using the same
// origin-upgrade and /emby fallback rules as OpenStreamURL, without opening any network connection.
func ResolveStreamURL(baseURL, rawTarget string) (primary *url.URL, fallback *url.URL, sameOrigin bool, err error) {
	trimmed := strings.TrimSpace(rawTarget)
	if trimmed == "" {
		return nil, nil, false, errors.New("stream target URL is empty")
	}
	origBaseURL, err := ValidateUpstreamURL(baseURL)
	if err != nil {
		return nil, nil, false, err
	}
	if strings.HasPrefix(trimmed, "//") {
		trimmed = origBaseURL.Scheme + ":" + trimmed
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return nil, nil, false, fmt.Errorf("invalid stream target URL: %s", redactErrorString(err))
	}
	if parsed.Scheme != "" {
		targetURL, err := ValidateUpstreamURL(trimmed)
		if err != nil {
			return nil, nil, false, err
		}
		targetURL.Fragment = ""
		if strings.EqualFold(origBaseURL.Scheme, "https") &&
			strings.EqualFold(targetURL.Scheme, "http") &&
			strings.EqualFold(origBaseURL.Hostname(), targetURL.Hostname()) &&
			(targetURL.Port() == "" || targetURL.Port() == "80") {
			targetURL.Scheme = "https"
			targetURL.Host = hostWithoutDefaultPort(origBaseURL)
		}
		return targetURL, nil, isSameOriginForCredentials(origBaseURL, targetURL), nil
	}
	relTarget := trimmed
	if idx := strings.IndexByte(relTarget, '#'); idx >= 0 {
		relTarget = relTarget[:idx]
	}
	if isStandardEmbyRelativePath(relTarget) {
		targetURL, err := buildUpstreamURL(baseURL, relTarget, nil)
		if err != nil {
			return nil, nil, false, err
		}
		return targetURL, nil, true, nil
	}
	targetURL, err := resolveOriginRelativeURL(origBaseURL, relTarget)
	if err != nil {
		return nil, nil, false, err
	}
	fb, _ := buildUpstreamURL(baseURL, relTarget, nil)
	return targetURL, fb, true, nil
}

// CheckHostSSRF validates host against SSRF rules. When allowConfiguredPrivate is false,
// a strict public-only SSRFGuard is enforced (used before issuing client-facing 302/307 redirects).
func (c *Client) CheckHostSSRF(ctx context.Context, up storage.Upstream, host string, allowConfiguredPrivate bool) error {
	var guard *SSRFGuard
	if allowConfiguredPrivate {
		_, g, _, err := c.getTransport(up, true)
		if err != nil {
			return err
		}
		guard = g
	} else {
		guard = &SSRFGuard{}
	}
	_, err := guard.CheckHost(ctx, host)
	return err
}

// DoStreamHop executes a single HTTP request on the SSRF-guarded streaming transport with
// automatic redirects DISABLED (http.ErrUseLastResponse). API clients (DoJSON) are unaffected.
// Sensitive Emby authentication headers, custom upstream headers, cookies, and forwarded IP headers
// are attached ONLY when sameOrigin is true. Caller owns resp.Body.Close() when err == nil.
func (c *Client) DoStreamHop(
	ctx context.Context,
	cc CallContext,
	method string,
	targetURL *url.URL,
	sameOrigin bool,
	reqHeaders http.Header,
	jar http.CookieJar,
) (*http.Response, string, error) {
	if targetURL == nil {
		return nil, "", &UpstreamError{Category: CategoryNetwork, Message: "stream hop target URL is nil"}
	}
	if method == "" {
		method = http.MethodGet
	}

	tr, guard, _, err := c.getTransport(cc.Upstream, true)
	if err != nil {
		return nil, "", ClassifyTransportError(err)
	}
	if _, err := guard.CheckHost(ctx, targetURL.Hostname()); err != nil {
		return nil, "", ClassifyTransportError(err)
	}

	req, err := http.NewRequestWithContext(ctx, method, targetURL.String(), nil)
	if err != nil {
		return nil, "", ClassifyTransportError(err)
	}

	deviceAuth := resolveDeviceAuth(cc)
	if sameOrigin {
		if err := applyCustomHeaders(req.Header, cc.Upstream.CustomHeadersJSON); err != nil {
			return nil, "", &UpstreamError{Category: CategoryUnknown, Message: err.Error(), Err: err}
		}
		applyEmbyAuthHeaders(req.Header, deviceAuth, cc.AccessToken)
		applySafeStreamHeaders(req.Header, cc.ExtraStreamHeaders)
	}

	// Forward only safe streaming headers from client request.
	if reqHeaders != nil {
		for _, name := range []string{"Range", "If-Range", "If-None-Match", "If-Modified-Since", "Accept"} {
			if vals := reqHeaders.Values(name); len(vals) > 0 {
				req.Header.Del(name)
				for _, v := range vals {
					if !containsCRLF(v) {
						req.Header.Add(name, v)
					}
				}
			}
		}
		// Forward sanitized client User-Agent ONLY on cross-origin requests (e.g. CDN edge probe);
		// same-origin requests must preserve the upstream's configured client_identity User-Agent!
		if !sameOrigin {
			if ua := strings.TrimSpace(reqHeaders.Get("User-Agent")); ua != "" && len(ua) <= 256 && !containsCRLF(ua) {
				if strings.TrimSpace(req.Header.Get("User-Agent")) == "" {
					req.Header.Set("User-Agent", ua)
				}
			}
		}
	}
	if strings.TrimSpace(req.Header.Get("User-Agent")) == "" {
		req.Header.Set("User-Agent", buildUserAgent(deviceAuth))
	}

	var forwardedIP string
	if sameOrigin {
		forwardedIP, _ = clientip.ApplyUpstreamForwardHeaders(req.Header, cc.ClientIP, clientip.ForwardPolicy{
			Mode:          cc.Upstream.ClientIPMode,
			ForwardRealIP: cc.Upstream.ForwardRealIP,
		})
		if strings.TrimSpace(req.Header.Get("Referer")) == "" {
			if ref := originReferer(targetURL); ref != "" {
				req.Header.Set("Referer", ref)
			}
		}
	}

	var hopJar http.CookieJar
	if sameOrigin {
		hopJar = jar
	}
	// Dedicated per-hop video client: NEVER auto-follow redirects, NO global Client.Timeout.
	httpClient := &http.Client{
		Transport: tr,
		Jar:       hopJar,
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, forwardedIP, ClassifyTransportError(err)
	}
	return resp, forwardedIP, nil
}

// DoRedirectCompatProbe executes a single SSRF-guarded, non-following GET probe against a
// candidate client redirect URL without attaching any upstream credentials, cookies, custom
// upstream headers, or forwarded IP headers. Only bounded Range, User-Agent, and caller-supplied
// synthetic (non-secret) Emby auth header placeholders are forwarded so Relay can honestly detect
// whether a redirect target rejects headers that HTTP players carry across HTTP 302/307 redirects.
// Caller owns resp.Body.Close() when err == nil.
func (c *Client) DoRedirectCompatProbe(
	ctx context.Context,
	cc CallContext,
	targetURL *url.URL,
	probeHeaders http.Header,
) (*http.Response, error) {
	if targetURL == nil {
		return nil, &UpstreamError{Category: CategoryNetwork, Message: "redirect compat probe target URL is nil"}
	}
	tr, guard, _, err := c.getTransport(cc.Upstream, true)
	if err != nil {
		return nil, ClassifyTransportError(err)
	}
	if _, err := guard.CheckHost(ctx, targetURL.Hostname()); err != nil {
		return nil, ClassifyTransportError(err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL.String(), nil)
	if err != nil {
		return nil, ClassifyTransportError(err)
	}

	if probeHeaders != nil {
		if rng := strings.TrimSpace(probeHeaders.Get("Range")); rng != "" && !containsCRLF(rng) {
			req.Header.Set("Range", rng)
		}
		if ua := strings.TrimSpace(probeHeaders.Get("User-Agent")); ua != "" && len(ua) <= 256 && !containsCRLF(ua) {
			req.Header.Set("User-Agent", ua)
		}
		// Only allow synthetic non-secret compatibility probe headers; strictly block any header
		// value that matches or embeds the real upstream AccessToken or Password.
		upTok := strings.TrimSpace(cc.AccessToken)
		upPw := strings.TrimSpace(cc.Password)
		for _, name := range []string{"X-Emby-Token", "X-MediaBrowser-Token", "X-Emby-Authorization", "Authorization"} {
			v := strings.TrimSpace(probeHeaders.Get(name))
			if v == "" || len(v) > 512 || containsCRLF(v) {
				continue
			}
			if (len(upTok) >= 4 && strings.Contains(v, upTok)) || (len(upPw) >= 4 && strings.Contains(v, upPw)) {
				continue
			}
			req.Header.Set(name, v)
		}
	}
	if strings.TrimSpace(req.Header.Get("User-Agent")) == "" {
		req.Header.Set("User-Agent", buildUserAgent(resolveDeviceAuth(cc)))
	}

	httpClient := &http.Client{
		Transport: tr,
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, ClassifyTransportError(err)
	}
	return resp, nil
}

// OpenStreamURL opens a long-lived stream against either a relative Emby path/query
// (resolved against cc.Upstream.BaseURL via buildUpstreamURL) or an absolute http(s):// URL
// (such as a DirectStreamUrl returned by PlaybackInfo). Absolute URLs are validated via
// ValidateUpstreamURL and dialed through the SSRF-guarded streaming transport, and Emby auth
// headers plus client IP forwarding headers are only attached when targetURL matches the
// upstream origin host without downgrading HTTPS to HTTP.
func (c *Client) OpenStreamURL(ctx context.Context, cc CallContext, method, rawTarget string, reqHeaders http.Header) (*http.Response, string, error) {
	trimmed := strings.TrimSpace(rawTarget)
	if trimmed == "" {
		return nil, "", &UpstreamError{
			Category: CategoryNetwork,
			Message:  "stream target URL is empty",
		}
	}

	origBaseURL, err := ValidateUpstreamURL(cc.Upstream.BaseURL)
	if err != nil {
		return nil, "", &UpstreamError{
			Category: CategoryNetwork,
			Message:  err.Error(),
			Err:      err,
		}
	}

	if strings.HasPrefix(trimmed, "//") {
		trimmed = origBaseURL.Scheme + ":" + trimmed
	}

	parsed, err := url.Parse(trimmed)
	if err != nil {
		return nil, "", &UpstreamError{
			Category: CategoryNetwork,
			Message:  fmt.Sprintf("invalid stream target URL: %s", redactErrorString(err)),
			Err:      err,
		}
	}

	var (
		targetURL        *url.URL
		fallbackURL      *url.URL
		sameOrigin       bool
		redirectOrigHost string
	)
	if parsed.Scheme != "" {
		targetURL, err = ValidateUpstreamURL(trimmed)
		if err != nil {
			return nil, "", &UpstreamError{
				Category: CategoryNetwork,
				Message:  err.Error(),
				Err:      err,
			}
		}
		targetURL.Fragment = ""
		// Many reverse-proxied HTTPS Emby servers emit http://<same-host>/... in DirectStreamUrl.
		// Upgrade same-host plaintext HTTP back to the upstream's HTTPS origin so credentials/api_key
		// never traverse plaintext HTTP and same-origin auth headers are preserved.
		if strings.EqualFold(origBaseURL.Scheme, "https") &&
			strings.EqualFold(targetURL.Scheme, "http") &&
			strings.EqualFold(origBaseURL.Hostname(), targetURL.Hostname()) &&
			(targetURL.Port() == "" || targetURL.Port() == "80") {
			targetURL.Scheme = "https"
			targetURL.Host = hostWithoutDefaultPort(origBaseURL)
		}
		sameOrigin = isSameOriginForCredentials(origBaseURL, targetURL)
		if sameOrigin {
			redirectOrigHost = targetURL.Host
		}
	} else {
		relTarget := trimmed
		if idx := strings.IndexByte(relTarget, '#'); idx >= 0 {
			relTarget = relTarget[:idx]
		}
		if isStandardEmbyRelativePath(relTarget) {
			targetURL, err = buildUpstreamURL(cc.Upstream.BaseURL, relTarget, nil)
		} else {
			// Custom root playback paths returned verbatim by upstream PlaybackInfo
			// (e.g., /play/video/...) should be resolved at the origin root first,
			// with a /emby fallback on 404.
			targetURL, err = resolveOriginRelativeURL(origBaseURL, relTarget)
			if err == nil {
				fallbackURL, _ = buildUpstreamURL(cc.Upstream.BaseURL, relTarget, nil)
			}
		}
		if err != nil {
			return nil, "", &UpstreamError{
				Category: CategoryNetwork,
				Message:  err.Error(),
				Err:      err,
			}
		}
		sameOrigin = true
		redirectOrigHost = targetURL.Host
	}

	resp, fwdIP, err := c.openStreamTarget(ctx, cc, method, targetURL, redirectOrigHost, sameOrigin, reqHeaders)
	if err != nil && fallbackURL != nil && ctx.Err() == nil {
		var ue *UpstreamError
		if errors.As(err, &ue) && ue.Category == CategoryNotFound {
			return c.openStreamTarget(ctx, cc, method, fallbackURL, fallbackURL.Host, true, reqHeaders)
		}
	}
	return resp, fwdIP, err
}

func isStandardEmbyRelativePath(relTarget string) bool {
	p := relTarget
	if idx := strings.IndexByte(p, '?'); idx >= 0 {
		p = p[:idx]
	}
	lower := "/" + strings.ToLower(strings.TrimLeft(p, "/"))
	switch {
	case lower == "/emby" || strings.HasPrefix(lower, "/emby/"):
		return true
	case strings.HasPrefix(lower, "/videos/"),
		strings.HasPrefix(lower, "/items/"),
		strings.HasPrefix(lower, "/audio/"),
		strings.HasPrefix(lower, "/shows/"),
		strings.HasPrefix(lower, "/users/"):
		return true
	default:
		return false
	}
}

func resolveOriginRelativeURL(base *url.URL, relTarget string) (*url.URL, error) {
	if base == nil {
		return nil, errors.New("base URL is nil")
	}
	ref, err := url.Parse(relTarget)
	if err != nil {
		return nil, err
	}
	if ref.Scheme != "" || ref.Host != "" {
		return nil, errors.New("expected relative target path")
	}
	origin := &url.URL{
		Scheme: base.Scheme,
		Host:   base.Host,
		Path:   "/",
	}
	resolved := origin.ResolveReference(ref)
	resolved.Fragment = ""
	if !strings.EqualFold(resolved.Scheme, origin.Scheme) || !strings.EqualFold(resolved.Host, origin.Host) {
		return nil, errors.New("resolved relative path escaped upstream origin")
	}
	return resolved, nil
}

func (c *Client) openStreamTarget(ctx context.Context, cc CallContext, method string, targetURL *url.URL, origHost string, sameOrigin bool, reqHeaders http.Header) (*http.Response, string, error) {
	if method == "" {
		method = http.MethodGet
	}

	tr, guard, _, err := c.getTransport(cc.Upstream, true)
	if err != nil {
		return nil, "", ClassifyTransportError(err)
	}

	req, err := http.NewRequestWithContext(ctx, method, targetURL.String(), nil)
	if err != nil {
		return nil, "", ClassifyTransportError(err)
	}

	deviceAuth := resolveDeviceAuth(cc)
	if sameOrigin {
		if err := applyCustomHeaders(req.Header, cc.Upstream.CustomHeadersJSON); err != nil {
			return nil, "", &UpstreamError{
				Category: CategoryUnknown,
				Message:  err.Error(),
				Err:      err,
			}
		}
		applyEmbyAuthHeaders(req.Header, deviceAuth, cc.AccessToken)
		applySafeStreamHeaders(req.Header, cc.ExtraStreamHeaders)
	}

	// Forward only safe client streaming headers (after RequiredHttpHeaders so Range/seek wins).
	if reqHeaders != nil {
		for _, name := range []string{"Range", "If-Range", "If-None-Match", "If-Modified-Since", "Accept"} {
			if vals := reqHeaders.Values(name); len(vals) > 0 {
				req.Header.Del(name)
				for _, v := range vals {
					if !containsCRLF(v) {
						req.Header.Add(name, v)
					}
				}
			}
		}
	}

	if strings.TrimSpace(req.Header.Get("User-Agent")) == "" {
		req.Header.Set("User-Agent", buildUserAgent(deviceAuth))
	}

	var forwardedIP string
	if sameOrigin {
		forwardedIP, _ = clientip.ApplyUpstreamForwardHeaders(req.Header, cc.ClientIP, clientip.ForwardPolicy{
			Mode:          cc.Upstream.ClientIPMode,
			ForwardRealIP: cc.Upstream.ForwardRealIP,
		})
		if strings.TrimSpace(req.Header.Get("Referer")) == "" {
			if ref := originReferer(targetURL); ref != "" {
				req.Header.Set("Referer", ref)
			}
		}
	}

	// CRITICAL: Do NOT set http.Client.Timeout on streaming requests.
	// Per-request origin-pinned cookie jar captures Set-Cookie on same-origin 302s (e.g.
	// /Videos/stream -> /play/video) while preventing domain-scoped cookies from ever leaking
	// to cross-origin CDN hosts.
	rawJar, _ := cookiejar.New(nil)
	var jar http.CookieJar
	if rawJar != nil && origHost != "" {
		jar = &originPinnedCookieJar{
			inner:          rawJar,
			origHostPort:   canonicalRedirectHostPort(targetURL.Scheme, origHost),
		}
	}
	baseCheckRedirect := SafeCheckRedirect(guard, origHost)
	var redirectTrace []string
	httpClient := &http.Client{
		Transport: tr,
		Jar:       jar,
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if r != nil && r.URL != nil {
				redirectTrace = append(redirectTrace, fmt.Sprintf("%s://%s%s?keys=%s", r.URL.Scheme, r.URL.Host, r.URL.Path, strings.Join(queryKeys(r.URL), ",")))
			}
			return baseCheckRedirect(r, via)
		},
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		if c.logger != nil && ctx.Err() == nil {
			c.logger.Warn("upstream stream dial/redirect error",
				"upstream_id", cc.Upstream.ID,
				"method", method,
				"target_host", targetURL.Host,
				"target_path", targetURL.Path,
				"query_keys", queryKeys(targetURL),
				"redirect_hops", redirectTrace,
				"user_agent", req.Header.Get("User-Agent"),
				"err", redactErrorString(err),
			)
		}
		return nil, forwardedIP, ClassifyTransportError(err)
	}

	finalHost := ""
	finalPath := ""
	if resp.Request != nil && resp.Request.URL != nil {
		finalHost = resp.Request.URL.Host
		finalPath = resp.Request.URL.Path
	}

	switch resp.StatusCode {
	case http.StatusOK,
		http.StatusPartialContent,
		http.StatusNotModified,
		http.StatusRequestedRangeNotSatisfiable:
		if c.logger != nil && !strings.Contains(targetURL.Path, "/Images/") {
			c.logger.Info("upstream stream opened",
				"upstream_id", cc.Upstream.ID,
				"method", method,
				"target_host", targetURL.Host,
				"target_path", targetURL.Path,
				"query_keys", queryKeys(targetURL),
				"final_host", finalHost,
				"redirect_hops_count", len(redirectTrace),
				"status_code", resp.StatusCode,
				"content_range", resp.Header.Get("Content-Range"),
				"user_agent", req.Header.Get("User-Agent"),
			)
		}
		return resp, forwardedIP, nil
	default:
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		_ = resp.Body.Close()
		classified := ClassifyHTTPResponse(resp.StatusCode, string(snippet), resp.Header)
		if c.logger != nil {
			c.logger.Warn("upstream stream non-2xx response",
				"upstream_id", cc.Upstream.ID,
				"method", method,
				"target_host", targetURL.Host,
				"target_path", targetURL.Path,
				"query_keys", queryKeys(targetURL),
				"final_host", finalHost,
				"final_path", finalPath,
				"redirect_hops", redirectTrace,
				"status_code", resp.StatusCode,
				"resp_server", resp.Header.Get("Server"),
				"resp_content_type", resp.Header.Get("Content-Type"),
				"resp_content_length", resp.ContentLength,
				"resp_cdn_node", resp.Header.Get("X-Cdn-Node"),
				"resp_cache_status", resp.Header.Get("X-Cache-Status"),
				"err_msg", classified.Message,
				"user_agent", req.Header.Get("User-Agent"),
			)
		}
		return nil, forwardedIP, classified
	}
}

// GetPublicInfo queries GET /System/Info/Public.
func (c *Client) GetPublicInfo(ctx context.Context, cc CallContext) (*PublicInfo, error) {
	var info PublicInfo
	_, _, err := c.DoJSON(ctx, cc, http.MethodGet, "/System/Info/Public", nil, nil, &info)
	if err != nil {
		return nil, err
	}
	return &info, nil
}

// AuthenticateByName authenticates an upstream Emby account via POST /Users/AuthenticateByName.
func (c *Client) AuthenticateByName(ctx context.Context, cc CallContext, username, password string) (*AuthResponse, error) {
	loginCC := cc
	loginCC.AccessToken = ""
	payload := map[string]string{
		"Username": username,
		"Pw":       password,
	}
	var res AuthResponse
	_, _, err := c.DoJSON(ctx, loginCC, http.MethodPost, "/Users/AuthenticateByName", nil, payload, &res)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// GetSystemInfo queries GET /System/Info using the caller's upstream access token.
func (c *Client) GetSystemInfo(ctx context.Context, cc CallContext) (map[string]any, error) {
	var out map[string]any
	_, _, err := c.DoJSON(ctx, cc, http.MethodGet, "/System/Info", nil, nil, &out)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetUserViews queries GET /Users/{uid}/Views.
func (c *Client) GetUserViews(ctx context.Context, cc CallContext) (map[string]any, error) {
	uid, err := requireUpstreamUserID(cc)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	_, _, err = c.DoJSON(ctx, cc, http.MethodGet, fmt.Sprintf("/Users/%s/Views", url.PathEscape(uid)), nil, nil, &out)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetItems queries GET /Users/{uid}/Items (when userScoped is true) or GET /Items.
func (c *Client) GetItems(ctx context.Context, cc CallContext, userScoped bool, query url.Values) (map[string]any, error) {
	apiPath := "/Items"
	if userScoped {
		uid, err := requireUpstreamUserID(cc)
		if err != nil {
			return nil, err
		}
		apiPath = fmt.Sprintf("/Users/%s/Items", url.PathEscape(uid))
	}
	var out map[string]any
	_, _, err := c.DoJSON(ctx, cc, http.MethodGet, apiPath, query, nil, &out)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetItem queries GET /Users/{uid}/Items/{itemID} (or GET /Items/{itemID} if uid is empty).
func (c *Client) GetItem(ctx context.Context, cc CallContext, itemID string, query url.Values) (map[string]any, error) {
	if strings.TrimSpace(itemID) == "" {
		return nil, &UpstreamError{Category: CategoryNotFound, Message: "itemID is required"}
	}
	apiPath := fmt.Sprintf("/Items/%s", url.PathEscape(itemID))
	if uid := strings.TrimSpace(cc.Account.UpstreamUserID); uid != "" {
		apiPath = fmt.Sprintf("/Users/%s/Items/%s", url.PathEscape(uid), url.PathEscape(itemID))
	}
	var out map[string]any
	_, _, err := c.DoJSON(ctx, cc, http.MethodGet, apiPath, query, nil, &out)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetLatestItems queries GET /Users/{uid}/Items/Latest.
func (c *Client) GetLatestItems(ctx context.Context, cc CallContext, query url.Values) ([]map[string]any, error) {
	uid, err := requireUpstreamUserID(cc)
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	_, _, err = c.DoJSON(ctx, cc, http.MethodGet, fmt.Sprintf("/Users/%s/Items/Latest", url.PathEscape(uid)), query, nil, &out)
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = []map[string]any{}
	}
	return out, nil
}

// GetResumeItems queries GET /Users/{uid}/Items/Resume.
func (c *Client) GetResumeItems(ctx context.Context, cc CallContext, query url.Values) (map[string]any, error) {
	uid, err := requireUpstreamUserID(cc)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	_, _, err = c.DoJSON(ctx, cc, http.MethodGet, fmt.Sprintf("/Users/%s/Items/Resume", url.PathEscape(uid)), query, nil, &out)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetShowSeasons queries GET /Shows/{seriesID}/Seasons.
func (c *Client) GetShowSeasons(ctx context.Context, cc CallContext, seriesID string, query url.Values) (map[string]any, error) {
	if strings.TrimSpace(seriesID) == "" {
		return nil, &UpstreamError{Category: CategoryNotFound, Message: "seriesID is required"}
	}
	q := withDefaultUserID(query, cc.Account.UpstreamUserID)
	var out map[string]any
	_, _, err := c.DoJSON(ctx, cc, http.MethodGet, fmt.Sprintf("/Shows/%s/Seasons", url.PathEscape(seriesID)), q, nil, &out)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetShowEpisodes queries GET /Shows/{seriesID}/Episodes.
func (c *Client) GetShowEpisodes(ctx context.Context, cc CallContext, seriesID string, query url.Values) (map[string]any, error) {
	if strings.TrimSpace(seriesID) == "" {
		return nil, &UpstreamError{Category: CategoryNotFound, Message: "seriesID is required"}
	}
	q := withDefaultUserID(query, cc.Account.UpstreamUserID)
	var out map[string]any
	_, _, err := c.DoJSON(ctx, cc, http.MethodGet, fmt.Sprintf("/Shows/%s/Episodes", url.PathEscape(seriesID)), q, nil, &out)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetNextUp queries GET /Shows/NextUp.
func (c *Client) GetNextUp(ctx context.Context, cc CallContext, query url.Values) (map[string]any, error) {
	q := withDefaultUserID(query, cc.Account.UpstreamUserID)
	var out map[string]any
	_, _, err := c.DoJSON(ctx, cc, http.MethodGet, "/Shows/NextUp", q, nil, &out)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetSearchHints queries GET /Search/Hints.
func (c *Client) GetSearchHints(ctx context.Context, cc CallContext, query url.Values) (map[string]any, error) {
	q := withDefaultUserID(query, cc.Account.UpstreamUserID)
	var out map[string]any
	_, _, err := c.DoJSON(ctx, cc, http.MethodGet, "/Search/Hints", q, nil, &out)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetGenres queries GET /Genres.
func (c *Client) GetGenres(ctx context.Context, cc CallContext, query url.Values) (map[string]any, error) {
	q := withDefaultUserID(query, cc.Account.UpstreamUserID)
	var out map[string]any
	_, _, err := c.DoJSON(ctx, cc, http.MethodGet, "/Genres", q, nil, &out)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetGenreByName queries GET /Genres/{name}.
func (c *Client) GetGenreByName(ctx context.Context, cc CallContext, name string, query url.Values) (map[string]any, error) {
	if strings.TrimSpace(name) == "" {
		return nil, &UpstreamError{Category: CategoryNotFound, Message: "genre name is required"}
	}
	q := withDefaultUserID(query, cc.Account.UpstreamUserID)
	var out map[string]any
	_, _, err := c.DoJSON(ctx, cc, http.MethodGet, fmt.Sprintf("/Genres/%s", url.PathEscape(name)), q, nil, &out)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetPersons queries GET /Persons.
func (c *Client) GetPersons(ctx context.Context, cc CallContext, query url.Values) (map[string]any, error) {
	q := withDefaultUserID(query, cc.Account.UpstreamUserID)
	var out map[string]any
	_, _, err := c.DoJSON(ctx, cc, http.MethodGet, "/Persons", q, nil, &out)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetPersonByName queries GET /Persons/{name}.
func (c *Client) GetPersonByName(ctx context.Context, cc CallContext, name string, query url.Values) (map[string]any, error) {
	if strings.TrimSpace(name) == "" {
		return nil, &UpstreamError{Category: CategoryNotFound, Message: "person name is required"}
	}
	q := withDefaultUserID(query, cc.Account.UpstreamUserID)
	var out map[string]any
	_, _, err := c.DoJSON(ctx, cc, http.MethodGet, fmt.Sprintf("/Persons/%s", url.PathEscape(name)), q, nil, &out)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetPlaybackInfo queries POST /Items/{itemID}/PlaybackInfo (sending body if non-empty, or empty JSON {}).
func (c *Client) GetPlaybackInfo(ctx context.Context, cc CallContext, itemID string, query url.Values, body []byte) (map[string]any, error) {
	if strings.TrimSpace(itemID) == "" {
		return nil, &UpstreamError{Category: CategoryNotFound, Message: "itemID is required"}
	}
	q := withDefaultUserID(query, cc.Account.UpstreamUserID)
	reqPayload := body
	if len(bytes.TrimSpace(reqPayload)) == 0 {
		reqPayload = []byte("{}")
	}
	var out map[string]any
	_, _, err := c.DoJSON(ctx, cc, http.MethodPost, fmt.Sprintf("/Items/%s/PlaybackInfo", url.PathEscape(itemID)), q, reqPayload, &out)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ReportPlaying forwards playback status notifications to POST /Sessions/Playing{subPath}
// where subPath is "", "/Progress", or "/Stopped".
func (c *Client) ReportPlaying(ctx context.Context, cc CallContext, subPath string, payload map[string]any) error {
	cleanSub := strings.TrimSpace(subPath)
	switch strings.ToLower(cleanSub) {
	case "":
		cleanSub = ""
	case "/progress", "progress":
		cleanSub = "/Progress"
	case "/stopped", "stopped":
		cleanSub = "/Stopped"
	default:
		return fmt.Errorf("invalid ReportPlaying subPath %q", subPath)
	}
	if payload == nil {
		payload = map[string]any{}
	}
	_, _, err := c.DoJSON(ctx, cc, http.MethodPost, "/Sessions/Playing"+cleanSub, nil, payload, nil)
	return err
}

// SetFavorite sets or removes favorite status via POST/DELETE /Users/{uid}/FavoriteItems/{itemID}.
func (c *Client) SetFavorite(ctx context.Context, cc CallContext, itemID string, favorite bool) (map[string]any, error) {
	uid, err := requireUpstreamUserID(cc)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(itemID) == "" {
		return nil, &UpstreamError{Category: CategoryNotFound, Message: "itemID is required"}
	}
	method := http.MethodPost
	if !favorite {
		method = http.MethodDelete
	}
	var out map[string]any
	_, _, err = c.DoJSON(ctx, cc, method, fmt.Sprintf("/Users/%s/FavoriteItems/%s", url.PathEscape(uid), url.PathEscape(itemID)), nil, nil, &out)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// SetPlayed sets or removes played status via POST/DELETE /Users/{uid}/PlayedItems/{itemID}.
func (c *Client) SetPlayed(ctx context.Context, cc CallContext, itemID string, played bool) (map[string]any, error) {
	uid, err := requireUpstreamUserID(cc)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(itemID) == "" {
		return nil, &UpstreamError{Category: CategoryNotFound, Message: "itemID is required"}
	}
	method := http.MethodPost
	if !played {
		method = http.MethodDelete
	}
	var out map[string]any
	_, _, err = c.DoJSON(ctx, cc, method, fmt.Sprintf("/Users/%s/PlayedItems/%s", url.PathEscape(uid), url.PathEscape(itemID)), nil, nil, &out)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func requireUpstreamUserID(cc CallContext) (string, error) {
	uid := strings.TrimSpace(cc.Account.UpstreamUserID)
	if uid == "" {
		return "", &UpstreamError{
			Category: CategoryAuthFailed,
			Message:  "missing upstream_user_id on upstream account",
		}
	}
	return uid, nil
}

func withDefaultUserID(query url.Values, upstreamUserID string) url.Values {
	q := cloneQuery(query)
	if uid := strings.TrimSpace(upstreamUserID); uid != "" {
		hasUserID := false
		for k := range q {
			if strings.EqualFold(k, "UserId") {
				hasUserID = true
				break
			}
		}
		if !hasUserID {
			q.Set("UserId", uid)
		}
	}
	return q
}

func cloneQuery(q url.Values) url.Values {
	out := make(url.Values, len(q))
	for k, vals := range q {
		copied := make([]string, len(vals))
		copy(copied, vals)
		out[k] = copied
	}
	return out
}

// buildUpstreamURL constructs a validated Emby API URL against baseURL while normalizing
// the /emby prefix cleanly so /emby is never duplicated.
func buildUpstreamURL(baseURL, apiPath string, query url.Values) (*url.URL, error) {
	u, err := ValidateUpstreamURL(baseURL)
	if err != nil {
		return nil, err
	}

	rawPath := apiPath
	var embeddedQuery url.Values
	if idx := strings.IndexByte(apiPath, '?'); idx >= 0 {
		rawPath = apiPath[:idx]
		if parsedQ, parseErr := url.ParseQuery(apiPath[idx+1:]); parseErr == nil {
			embeddedQuery = parsedQ
		}
	}

	baseUnescaped := strings.TrimRight(u.Path, "/")
	baseEscaped := strings.TrimRight(u.EscapedPath(), "/")
	if len(baseUnescaped) >= 5 && strings.EqualFold(baseUnescaped[len(baseUnescaped)-5:], "/emby") {
		baseUnescaped = baseUnescaped[:len(baseUnescaped)-5]
		if len(baseEscaped) >= 5 && strings.EqualFold(baseEscaped[len(baseEscaped)-5:], "/emby") {
			baseEscaped = baseEscaped[:len(baseEscaped)-5]
		}
	}

	cleanEscaped := "/" + strings.TrimLeft(rawPath, "/")
	if strings.EqualFold(cleanEscaped, "/emby") {
		cleanEscaped = ""
	} else if len(cleanEscaped) >= 6 && strings.EqualFold(cleanEscaped[:6], "/emby/") {
		cleanEscaped = cleanEscaped[5:]
	}

	cleanUnescaped, unescapeErr := url.PathUnescape(cleanEscaped)
	if unescapeErr != nil {
		cleanUnescaped = cleanEscaped
	}

	u.Path = baseUnescaped + "/emby" + cleanUnescaped
	fullEscaped := baseEscaped + "/emby" + cleanEscaped
	u.RawPath = ""
	if u.EscapedPath() != fullEscaped {
		u.RawPath = fullEscaped
	}

	merged := u.Query()
	for k, vals := range embeddedQuery {
		merged.Del(k)
		for _, v := range vals {
			merged.Add(k, v)
		}
	}
	for k, vals := range query {
		merged.Del(k)
		for _, v := range vals {
			merged.Add(k, v)
		}
	}
	u.RawQuery = merged.Encode()
	return u, nil
}

var forbiddenCustomHeaders = map[string]struct{}{
	"host":                 {},
	"content-length":       {},
	"transfer-encoding":    {},
	"connection":           {},
	"proxy-connection":     {},
	"proxy-authorization":  {},
	"keep-alive":           {},
	"te":                   {},
	"trailer":              {},
	"upgrade":              {},
	"authorization":        {},
	"x-emby-authorization": {},
	"x-emby-token":         {},
	"x-mediabrowser-token": {},
}

func applyCustomHeaders(dst http.Header, rawJSON string) error {
	trimmed := strings.TrimSpace(rawJSON)
	if trimmed == "" || trimmed == "{}" || trimmed == "null" {
		return nil
	}
	var headers map[string]string
	if err := json.Unmarshal([]byte(trimmed), &headers); err != nil {
		return fmt.Errorf("invalid custom_headers_json: %w", err)
	}
	for k, v := range headers {
		key := strings.TrimSpace(k)
		if key == "" || containsCRLF(key) || containsCRLF(v) {
			continue
		}
		if _, blocked := forbiddenCustomHeaders[strings.ToLower(key)]; blocked {
			continue
		}
		dst.Set(key, v)
	}
	return nil
}

func applyEmbyAuthHeaders(dst http.Header, deviceAuth *storage.DeviceAuthorization, token string) {
	auth := BuildEmbyAuthHeader(deviceAuth, token)
	dst.Set("X-Emby-Authorization", auth)
	dst.Set("Authorization", auth)
	if tok := strings.TrimSpace(token); tok != "" {
		dst.Set("X-Emby-Token", tok)
	} else {
		dst.Del("X-Emby-Token")
	}
}

func resolveDeviceAuth(cc CallContext) *storage.DeviceAuthorization {
	if cc.DeviceAuth != nil {
		return cc.DeviceAuth
	}
	raw := strings.TrimSpace(cc.Upstream.ClientIdentityJSON)
	if raw == "" || raw == "{}" || raw == "null" {
		return nil
	}
	var ident struct {
		Client   string `json:"client"`
		Device   string `json:"device"`
		DeviceID string `json:"device_id"`
		Version  string `json:"version"`
	}
	if err := json.Unmarshal([]byte(raw), &ident); err != nil {
		return nil
	}
	if ident.Client == "" && ident.Device == "" && ident.DeviceID == "" && ident.Version == "" {
		return nil
	}
	return &storage.DeviceAuthorization{
		UpstreamClientName:    ident.Client,
		UpstreamDeviceName:    ident.Device,
		UpstreamDeviceID:      ident.DeviceID,
		UpstreamClientVersion: ident.Version,
	}
}

func buildUserAgent(deviceAuth *storage.DeviceAuthorization) string {
	const relayAgent = "Relay/0.1"
	if deviceAuth == nil {
		return relayAgent
	}
	clientName := sanitizeUserAgentToken(deviceAuth.UpstreamClientName)
	clientVersion := sanitizeUserAgentToken(deviceAuth.UpstreamClientVersion)
	if clientName == "" {
		return relayAgent
	}
	if strings.EqualFold(clientName, "Relay") {
		if clientVersion != "" {
			return "Relay/" + clientVersion
		}
		return relayAgent
	}
	if clientVersion != "" {
		return fmt.Sprintf("%s/%s %s", clientName, clientVersion, relayAgent)
	}
	return fmt.Sprintf("%s %s", clientName, relayAgent)
}

func sanitizeUserAgentToken(v string) string {
	var b strings.Builder
	b.Grow(len(v))
	for i := 0; i < len(v); i++ {
		ch := v[i]
		if ch < 0x20 || ch == 0x7f {
			continue
		}
		b.WriteByte(ch)
	}
	return strings.TrimSpace(b.String())
}

func applySafeStreamHeaders(dst http.Header, extra http.Header) {
	if dst == nil || extra == nil {
		return
	}
	for key, vals := range extra {
		k := strings.TrimSpace(key)
		if k == "" || containsCRLF(k) {
			continue
		}
		if _, blocked := forbiddenCustomHeaders[strings.ToLower(k)]; blocked {
			continue
		}
		dst.Del(k)
		for _, v := range vals {
			if strings.TrimSpace(v) == "" || containsCRLF(v) {
				continue
			}
			dst.Add(k, v)
		}
	}
}

func originReferer(u *url.URL) string {
	if u == nil || strings.TrimSpace(u.Scheme) == "" || strings.TrimSpace(u.Hostname()) == "" {
		return ""
	}
	return (&url.URL{Scheme: u.Scheme, Host: hostWithoutDefaultPort(u), Path: "/"}).String()
}

// IsRetryableBoundStreamError reports whether a failed DirectStreamUrl open should
// fall back to the standard /Videos/{id}/stream* candidates. 404s always retry.
// Empty/generic HTTP 403 (auth_failed / IP policy) also retry once: some upstreams
// (UHD /play/video) 403 the bound CDN URL while /Videos/stream.mkv still 302s
// with a signed cookie onto a playable path.
func IsRetryableBoundStreamError(err error) bool {
	var ue *UpstreamError
	if err == nil || !errors.As(err, &ue) || ue == nil {
		return false
	}
	if ue.Category == CategoryNotFound {
		return true
	}
	if ue.StatusCode == http.StatusForbidden &&
		(ue.Category == CategoryAuthFailed || ue.Category == CategoryIPPolicyRejected) {
		return true
	}
	return false
}

// DirectURLUsesCDNPlayPath reports whether rawTarget is an origin-custom
// /play/video media gate (UHD and similar). Those URLs 403 without the
// /Videos/stream 302 handshake, so playback should not bind them as DirectStreamUrl.
func DirectURLUsesCDNPlayPath(rawTarget string) bool {
	p := strings.TrimSpace(rawTarget)
	if p == "" {
		return false
	}
	if u, err := url.Parse(p); err == nil && strings.TrimSpace(u.Path) != "" {
		p = u.Path
	} else if idx := strings.IndexByte(p, '?'); idx >= 0 {
		p = p[:idx]
	}
	return strings.Contains(strings.ToLower(p), "/play/video")
}

func isSameOriginForCredentials(base, target *url.URL) bool {
	if base == nil || target == nil {
		return false
	}
	// Never downgrade HTTPS upstream credentials to plaintext HTTP.
	if strings.EqualFold(base.Scheme, "https") && !strings.EqualFold(target.Scheme, "https") {
		return false
	}
	return canonicalHostPort(base) == canonicalHostPort(target)
}

func canonicalHostPort(u *url.URL) string {
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" {
		if strings.EqualFold(u.Scheme, "https") {
			port = "443"
		} else if strings.EqualFold(u.Scheme, "http") {
			port = "80"
		}
	}
	return net.JoinHostPort(host, port)
}

type originPinnedCookieJar struct {
	inner        http.CookieJar
	origHostPort string
}

func (j *originPinnedCookieJar) SetCookies(u *url.URL, cookies []*http.Cookie) {
	if j == nil || j.inner == nil || u == nil || j.origHostPort == "" {
		return
	}
	if !strings.EqualFold(canonicalHostPort(u), j.origHostPort) {
		return
	}
	j.inner.SetCookies(u, cookies)
}

func (j *originPinnedCookieJar) Cookies(u *url.URL) []*http.Cookie {
	if j == nil || j.inner == nil || u == nil || j.origHostPort == "" {
		return nil
	}
	if !strings.EqualFold(canonicalHostPort(u), j.origHostPort) {
		return nil
	}
	return j.inner.Cookies(u)
}

func hostWithoutDefaultPort(u *url.URL) string {
	if u == nil {
		return ""
	}
	host := u.Hostname()
	port := u.Port()
	if port == "" || (strings.EqualFold(u.Scheme, "https") && port == "443") || (strings.EqualFold(u.Scheme, "http") && port == "80") {
		if strings.Contains(host, ":") {
			return "[" + host + "]"
		}
		return host
	}
	return net.JoinHostPort(host, port)
}

func sanitizeHeaderParam(v string) string {
	v = strings.ReplaceAll(v, "\r", "")
	v = strings.ReplaceAll(v, "\n", "")
	v = strings.ReplaceAll(v, `"`, `'`)
	return strings.TrimSpace(v)
}

func containsCRLF(s string) bool {
	return strings.ContainsAny(s, "\r\n")
}

func statusCodeOf(err error) int {
	var ue *UpstreamError
	if errors.As(err, &ue) {
		return ue.StatusCode
	}
	return 0
}

func queryKeys(u *url.URL) []string {
	if u == nil || u.RawQuery == "" {
		return nil
	}
	q := u.Query()
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	return keys
}
