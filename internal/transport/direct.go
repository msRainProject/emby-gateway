package transport

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"relay/internal/upstream"
)

const (
	originDirectProbeMaxBytes   = 64 * 1024
	redirectCompatProbeMaxBytes = 1024
	redirectCompatProbeTimeout  = 8 * time.Second
	redirectCompatCacheTTL      = 10 * time.Minute
	redirectCompatCacheMaxSize  = 256

	// Synthetic non-secret placeholder token used ONLY to test whether a redirect target rejects
	// foreign Emby auth headers forwarded by HTTP media players across a 302/307 redirect.
	// Relay NEVER forwards any local user's real Relay token to an upstream or CDN.
	foreignAuthHeaderProbeToken = "relay-redirect-header-compat-check"
	foreignAuthHeaderProbeValue = `MediaBrowser Client="RelayCompat", Device="Probe", DeviceId="relay-compat-check", Version="1.0", Token="relay-redirect-header-compat-check"`
)

type redirectCompatEntry struct {
	compatible bool
	reason     string
	expiresAt  time.Time
}

func applyMirroredForeignAuthHeaders(dst http.Header, headerNames []string) {
	for _, name := range headerNames {
		switch name {
		case "X-Emby-Token", "X-MediaBrowser-Token":
			dst.Set(name, foreignAuthHeaderProbeToken)
		case "X-Emby-Authorization", "Authorization":
			dst.Set(name, foreignAuthHeaderProbeValue)
		}
	}
}

func buildCompatCacheKey(upstreamID, targetHost string, authHeaderNames []string, clientUA string, allowToken bool) string {
	tokFlag := "0"
	if allowToken {
		tokFlag = "1"
	}
	return strings.Join([]string{
		strings.TrimSpace(upstreamID),
		strings.ToLower(strings.TrimSpace(targetHost)),
		strings.Join(authHeaderNames, ","),
		NormalizeClientUAFamily(clientUA),
		tokFlag,
	}, "|")
}

func (m *Manager) lookupCompatCache(key string) (redirectCompatEntry, bool) {
	if m == nil || key == "" {
		return redirectCompatEntry{}, false
	}
	now := time.Now().UTC()
	m.compatMu.RLock()
	entry, ok := m.compatCache[key]
	m.compatMu.RUnlock()
	if !ok {
		return redirectCompatEntry{}, false
	}
	if now.After(entry.expiresAt) {
		m.compatMu.Lock()
		if cur, exists := m.compatCache[key]; exists && now.After(cur.expiresAt) {
			delete(m.compatCache, key)
		}
		m.compatMu.Unlock()
		return redirectCompatEntry{}, false
	}
	return entry, true
}

func (m *Manager) storeCompatCache(key string, compatible bool, reason string) {
	if m == nil || key == "" {
		return
	}
	now := time.Now().UTC()
	m.compatMu.Lock()
	defer m.compatMu.Unlock()
	if m.compatCache == nil {
		m.compatCache = make(map[string]redirectCompatEntry, 16)
	}
	if len(m.compatCache) >= redirectCompatCacheMaxSize {
		for k, v := range m.compatCache {
			if now.After(v.expiresAt) {
				delete(m.compatCache, k)
			}
		}
		if len(m.compatCache) >= redirectCompatCacheMaxSize {
			m.compatCache = make(map[string]redirectCompatEntry, 16)
		}
	}
	m.compatCache[key] = redirectCompatEntry{
		compatible: compatible,
		reason:     reason,
		expiresAt:  now.Add(redirectCompatCacheTTL),
	}
}

func (m *Manager) invalidateCompatCache(upstreamID string) {
	if m == nil || strings.TrimSpace(upstreamID) == "" {
		return
	}
	prefix := strings.TrimSpace(upstreamID) + "|"
	m.compatMu.Lock()
	for k := range m.compatCache {
		if strings.HasPrefix(k, prefix) {
			delete(m.compatCache, k)
		}
	}
	m.compatMu.Unlock()
}

// probeRedirectTargetCompat verifies whether target accepts a bounded Range GET carrying the
// given synthetic foreign Emby auth headers (if any) and optional client User-Agent.
// Returns (compatible, httpStatus, reason, transientErr).
func (m *Manager) probeRedirectTargetCompat(
	ctx context.Context,
	cc upstream.CallContext,
	originURL *url.URL,
	target *url.URL,
	rangeHeader string,
	maxBytes int64,
	clientUA string,
	authHeaderNames []string,
	allowTokenRedirect bool,
) (bool, int, string, bool) {
	probeCtx, cancel := context.WithTimeout(ctx, redirectCompatProbeTimeout)
	defer cancel()

	probeHeaders := make(http.Header, 2+len(authHeaderNames))
	probeHeaders.Set("Range", rangeHeader)
	if ua := strings.TrimSpace(clientUA); ua != "" {
		probeHeaders.Set("User-Agent", ua)
	}
	applyMirroredForeignAuthHeaders(probeHeaders, authHeaderNames)

	curr := target
	visited := map[string]struct{}{curr.String(): {}}
	redirectHops := 0
	for {
		resp, err := m.upClient.DoRedirectCompatProbe(probeCtx, cc, curr, probeHeaders)
		if err != nil {
			return false, 0, fmt.Sprintf("redirect compatibility Range probe failed: %s", upstream.CategoryOf(err)), true
		}

		if IsRedirectStatus(resp.StatusCode) {
			statusCode := resp.StatusCode
			loc := strings.TrimSpace(resp.Header.Get("Location"))
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
			_ = resp.Body.Close()
			if loc == "" {
				return false, statusCode, fmt.Sprintf("redirect compatibility probe returned HTTP %d without Location", statusCode), false
			}
			if redirectHops >= 2 {
				return false, statusCode, "redirect compatibility probe exceeded 2 redirects", false
			}
			next, resErr := resolveRedirectLocation(curr, originURL, loc)
			if resErr != nil {
				return false, statusCode, fmt.Sprintf("redirect compatibility hop was invalid: %s", resErr), false
			}
			if _, seen := visited[next.String()]; seen {
				return false, statusCode, ErrRedirectLoop.Error(), false
			}
			sameOrigin := upstream.IsSameOriginForCredentials(originURL, next)
			nextAssessment := InspectRedirectURLWithOptions(originURL, next, sameOrigin, cc.AccessToken, cc.Password, nil, false, allowTokenRedirect)
			if (!allowTokenRedirect && nextAssessment.ContainsLongTermCred) || nextAssessment.IsLoginRedirect || nextAssessment.IsHTTPSDowngrade {
				return false, statusCode, nextAssessment.Reason, false
			}
			if err := m.checkClientRedirectHostSSRF(probeCtx, cc.Upstream, next.Hostname()); err != nil {
				return false, statusCode, "redirect compatibility hop blocked by public SSRF policy", false
			}
			visited[next.String()] = struct{}{}
			curr = next
			redirectHops++
			continue
		}

		statusCode := resp.StatusCode
		contentType := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxBytes))
		_ = resp.Body.Close()

		if statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden {
			if len(authHeaderNames) > 0 {
				return false, statusCode, fmt.Sprintf(
					"redirect target rejected forwarded client auth header(s) [%s] (HTTP %d); HTTP 302 cannot strip custom client headers",
					strings.Join(authHeaderNames, ", "),
					statusCode,
				), false
			}
			if allowTokenRedirect {
				if ua := NormalizeClientUAFamily(clientUA); ua != "" {
					return false, statusCode, fmt.Sprintf("redirect target rejected tokenized direct request for client UA %q (HTTP %d)", ua, statusCode), false
				}
				return false, statusCode, fmt.Sprintf("origin rejected headerless tokenized Range request (HTTP %d; requires auth headers or proxy pass)", statusCode), false
			}
			return false, statusCode, fmt.Sprintf("origin requires authentication (unauthenticated Range probe returned HTTP %d)", statusCode), false
		}
		if strings.HasPrefix(contentType, "text/html") || strings.Contains(contentType, "application/json") {
			return false, statusCode, fmt.Sprintf("redirect compatibility probe returned non-media Content-Type %q", contentType), false
		}
		if statusCode == http.StatusPartialContent || statusCode == http.StatusOK {
			return true, statusCode, "", false
		}
		return false, statusCode, fmt.Sprintf("redirect compatibility probe returned HTTP %d", statusCode), statusCode >= 500
	}
}

// checkTokenRedirectClientCompat verifies that a token-carrying cross-origin redirect target
// (e.g. VOD endpoints carrying ?api_key= via allow_token_redirect) tolerates the Emby auth headers
// present on the incoming player request. Query-only clients (no auth headers) pass without probing.
func (m *Manager) checkTokenRedirectClientCompat(
	ctx context.Context,
	originURL *url.URL,
	req ResolveStreamRequest,
	target *url.URL,
) (bool, string) {
	authHeaderNames := ClientAuthHeaderNames(req.ClientHeaders)
	if len(authHeaderNames) == 0 || target == nil {
		return true, ""
	}
	clientUA := strings.TrimSpace(req.ClientHeaders.Get("User-Agent"))
	cacheKey := buildCompatCacheKey(req.CallContext.Upstream.ID, target.Host, authHeaderNames, clientUA, true)
	if entry, ok := m.lookupCompatCache(cacheKey); ok {
		return entry.compatible, entry.reason
	}
	ok, _, reason, transient := m.probeRedirectTargetCompat(
		ctx,
		req.CallContext,
		originURL,
		target,
		"bytes=0-1023",
		redirectCompatProbeMaxBytes,
		clientUA,
		authHeaderNames,
		true,
	)
	if !transient {
		m.storeCompatCache(cacheKey, ok, reason)
	}
	return ok, reason
}

// buildTokenOriginDirectURL prepares a same-origin stream URL for personal allow_token_redirect
// mode by removing any password/secret params and ensuring the upstream AccessToken is present
// as an api_key query parameter (so players following a 302 without auth headers can authenticate).
func buildTokenOriginDirectURL(originURL, currURL *url.URL, accessToken, password string) (*url.URL, string) {
	if originURL == nil || currURL == nil || currURL.Scheme == "" ||
		!strings.EqualFold(originURL.Scheme, currURL.Scheme) ||
		!strings.EqualFold(canonicalHost(originURL), canonicalHost(currURL)) {
		return nil, "media was served from a non-origin hop; origin-direct does not apply"
	}
	target := *currURL
	q := target.Query()
	for k, vals := range q {
		lk := strings.ToLower(strings.TrimSpace(k))
		if _, isPw := passwordCredQueryKeys[lk]; isPw || containsAnySecret(k, "", password) {
			q.Del(k)
			continue
		}
		for _, v := range vals {
			if containsAnySecret(v, "", password) {
				q.Del(k)
				break
			}
		}
	}
	hasTok := false
	for k := range q {
		if _, ok := tokenCredQueryKeys[strings.ToLower(strings.TrimSpace(k))]; ok {
			hasTok = true
			break
		}
	}
	if !hasTok && strings.TrimSpace(accessToken) != "" {
		q.Set("api_key", strings.TrimSpace(accessToken))
	}
	target.RawQuery = q.Encode()
	return &target, ""
}

// tryOriginDirect considers an origin URL for client handoff after an authenticated stream
// request has already returned media. By default credentials are stripped and unauthenticated
// Range proof is required; when allow_token_redirect is opted in, api_key is preserved and
// verified with a bounded Range GET mirroring any Emby auth headers & User-Agent the client
// carries so players never hit 401/403 after following a 302.
func (m *Manager) tryOriginDirect(
	ctx context.Context,
	originURL *url.URL,
	req ResolveStreamRequest,
	currURL *url.URL,
	upstreamStatus int,
) (*StreamDecision, string) {
	cc := req.CallContext
	allowTokenRedirect := CanAllowTokenRedirect(cc.Upstream, cc.Account)

	var candidate *url.URL
	if allowTokenRedirect {
		var reason string
		candidate, reason = buildTokenOriginDirectURL(originURL, currURL, cc.AccessToken, cc.Password)
		if candidate == nil {
			return nil, reason
		}
		assessment := InspectRedirectURLWithOptions(originURL, candidate, true, cc.AccessToken, cc.Password, cc.ExtraStreamHeaders, false, true)
		if !assessment.Safe {
			return nil, assessment.Reason
		}
		if err := m.checkClientRedirectHostSSRF(ctx, cc.Upstream, candidate.Hostname()); err != nil {
			return nil, "origin direct target blocked by public SSRF policy"
		}
	} else {
		candidate = StripClientUnsafeQuery(currURL, cc.AccessToken, cc.Password)
		if candidate == nil {
			return nil, "origin direct target URL is empty"
		}
		assessment := AssessOriginDirectHandoff(
			originURL,
			candidate,
			cc.AccessToken,
			cc.Password,
			cc.ExtraStreamHeaders,
		)
		if originURL == nil || candidate.Scheme == "" ||
			!strings.EqualFold(originURL.Scheme, candidate.Scheme) ||
			!strings.EqualFold(canonicalHost(originURL), canonicalHost(candidate)) {
			return nil, "media was served from a non-origin hop; origin-direct does not apply"
		}
		if assessment.ContainsLongTermCred {
			if assessment.Reason != "" {
				return nil, assessment.Reason
			}
			return nil, "origin direct target still contains an upstream credential"
		}
		if err := m.checkClientRedirectHostSSRF(ctx, cc.Upstream, candidate.Hostname()); err != nil {
			return nil, "origin direct target blocked by public SSRF policy"
		}
		if assessment.Safe {
			mode := ModeDirect
			reason := fmt.Sprintf("authorized direct handoff of safe origin URL at stream hop (HTTP %d)", upstreamStatus)
			if assessment.IsCDNRedirect {
				mode = ModeCDNRedirect
				reason = fmt.Sprintf("authorized CDN handoff of safe URL at stream hop (HTTP %d)", upstreamStatus)
			}
			return &StreamDecision{
				Mode:               mode,
				RedirectURL:        candidate.String(),
				RedactedURL:        RedactURL(candidate, cc.AccessToken, cc.Password),
				RedirectStatusCode: http.StatusFound,
				Reason:             reason,
			}, ""
		}
		if !assessment.NeedsUnauthProbe {
			if assessment.Reason != "" {
				return nil, assessment.Reason
			}
			return nil, "origin direct handoff is not safe for the client"
		}
	}

	authHeaderNames := ClientAuthHeaderNames(req.ClientHeaders)
	clientUA := strings.TrimSpace(req.ClientHeaders.Get("User-Agent"))
	cacheKey := buildCompatCacheKey(cc.Upstream.ID, candidate.Host, authHeaderNames, clientUA, allowTokenRedirect)
	// Fast-path cached incompatibility so repeated seeks in Smart Auto avoid re-probing a known
	// auth-header/UA conflict on every Range request. Positive origin proof is always verified live
	// for the current candidate URL (except when cached as a session RedirectBinding).
	if entry, ok := m.lookupCompatCache(cacheKey); ok && !entry.compatible {
		return nil, entry.reason
	}

	ok, statusCode, reason, transient := m.probeRedirectTargetCompat(
		ctx,
		cc,
		originURL,
		candidate,
		probeRangeHeader,
		originDirectProbeMaxBytes,
		clientUA,
		authHeaderNames,
		allowTokenRedirect,
	)
	if !ok {
		if !transient {
			m.storeCompatCache(cacheKey, false, reason)
		}
		return nil, reason
	}

	decReason := fmt.Sprintf(
		"authorized direct redirect after unauthenticated Range proof (HTTP %d from Relay IP; client reachability is not verified)",
		statusCode,
	)
	if allowTokenRedirect {
		decReason = fmt.Sprintf(
			"authorized tokenized origin direct redirect via allow_token_redirect (HTTP %d from Relay IP)",
			statusCode,
		)
	}
	return &StreamDecision{
		Mode:               ModeDirect,
		RedirectURL:        candidate.String(),
		RedactedURL:        RedactURL(candidate, cc.AccessToken, cc.Password),
		RedirectStatusCode: http.StatusFound,
		Reason:             decReason,
	}, ""
}
