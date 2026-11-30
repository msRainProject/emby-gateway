package transport

import (
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"relay/internal/storage"
)

// RedactURL produces a log-safe URL summary containing scheme, host, sanitized path, and sorted
// query key names ONLY — never query parameter values, tokens, passwords, or signed CDN signatures.
func RedactURL(u *url.URL, secrets ...string) string {
	if u == nil {
		return ""
	}
	keys := make([]string, 0, len(u.Query()))
	for k := range u.Query() {
		if containsAnySecret(k, secrets...) {
			keys = append(keys, "<redacted>")
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	safePath := SanitizePathForDiagnostics(u.Path, false, secrets...)
	base := fmt.Sprintf("%s://%s%s", strings.ToLower(u.Scheme), u.Host, safePath)
	if len(keys) == 0 {
		return base
	}
	return base + "?keys=" + strings.Join(keys, ",")
}

// SanitizePathForDiagnostics returns a safe path string for logs and diagnostic tables.
// When containsCred is true or any decoded variant contains a known secret, it returns "/<redacted>".
func SanitizePathForDiagnostics(rawPath string, containsCred bool, secrets ...string) string {
	if containsCred {
		return "/<redacted>"
	}
	if containsAnySecret(rawPath, secrets...) {
		return "/<redacted>"
	}
	return rawPath
}

func decodeVariants(s string) []string {
	out := []string{s}
	cur := s
	for i := 0; i < 2; i++ {
		if unesc, err := url.PathUnescape(cur); err == nil && unesc != cur {
			out = append(out, unesc)
			cur = unesc
		} else {
			break
		}
	}
	cur = s
	for i := 0; i < 2; i++ {
		if unesc, err := url.QueryUnescape(cur); err == nil && unesc != cur {
			out = append(out, unesc)
			cur = unesc
		} else {
			break
		}
	}
	return out
}

func containsAnySecret(s string, secrets ...string) bool {
	if s == "" || len(secrets) == 0 {
		return false
	}
	variants := decodeVariants(s)
	for _, rawSecret := range secrets {
		sec := strings.TrimSpace(rawSecret)
		if len(sec) < 4 {
			continue
		}
		qEsc := url.QueryEscape(sec)
		pEsc := url.PathEscape(sec)
		for _, v := range variants {
			if strings.Contains(v, sec) || strings.Contains(v, qEsc) || strings.Contains(v, pEsc) {
				return true
			}
		}
	}
	return false
}

// URLSafetyAssessment describes whether a candidate redirect target URL is safe to hand
// directly to an Emby client via HTTP 302/307 without leaking credentials or internal hosts.
type URLSafetyAssessment struct {
	Safe                 bool
	IsCDNRedirect        bool
	ContainsLongTermCred bool
	RequiresAuthHeader   bool
	IsLoginRedirect      bool
	IsHTTPSDowngrade     bool
	HasTempSignature     bool
	NeedsUnauthProbe     bool
	Reason               string
}

var tokenCredQueryKeys = map[string]struct{}{
	"api_key":              {},
	"api-key":              {},
	"apikey":               {},
	"x-emby-token":         {},
	"x-mediabrowser-token": {},
}

var passwordCredQueryKeys = map[string]struct{}{
	"password":      {},
	"pw":            {},
	"passwd":        {},
	"secret":        {},
	"client_secret": {},
}

// CanAllowTokenRedirect reports whether an upstream explicitly opted in to passing through
// token-carrying 302 redirect URLs (default is strictly false). Passwords, userinfo, HTTPS
// downgrades, login redirects, extra auth headers, and private IPs remain strictly forbidden.
func CanAllowTokenRedirect(up storage.Upstream, _ storage.UpstreamAccount) bool {
	return up.AllowTokenRedirect
}

var strongSignatureQueryKeys = []string{
	"sign", "sig", "signature", "x-amz-signature", "x-oss-signature", "x-cos-signature",
	"q-signature", "hdnts", "hmac", "auth_key", "wssecret", "txsecret",
}

var expiryQueryKeys = map[string]struct{}{
	"expires":       {},
	"expire":        {},
	"exp":           {},
	"x-oss-expires": {},
	"x-amz-expires": {},
	"e":             {},
	"t":             {},
	"wstime":        {},
	"txtime":        {},
}

var sensitiveExtraHeaders = map[string]struct{}{
	"authorization":        {},
	"x-emby-authorization": {},
	"x-emby-token":         {},
	"x-mediabrowser-token": {},
	"cookie":               {},
	"proxy-authorization":  {},
	"x-api-key":            {},
}

var loginPathFragments = []string{
	"/login", "/signin", "/sign-in", "/auth/login", "/web/index.html",
	"/sso/", "/oauth/", "/oauth2/", "/account/login", "/users/authenticate",
}

// RequiresExtraAuthHeaders reports whether PlaybackInfo RequiredHttpHeaders contains
// credentials or origin-bound headers that cannot be passed through a standard 302/307 redirect.
func RequiresExtraAuthHeaders(extra http.Header) (bool, string) {
	if len(extra) == 0 {
		return false, ""
	}
	for name, vals := range extra {
		if len(vals) == 0 {
			continue
		}
		lower := strings.ToLower(strings.TrimSpace(name))
		if _, sensitive := sensitiveExtraHeaders[lower]; sensitive {
			return true, fmt.Sprintf("requires extra auth header %q", name)
		}
		// Non-standard headers (other than User-Agent / Accept) cannot be guaranteed across players on 302.
		if lower != "user-agent" && lower != "accept" && lower != "accept-language" {
			return true, fmt.Sprintf("requires custom HTTP header %q incompatible with 302 redirect", name)
		}
	}
	return false, ""
}

// InspectRedirectURL classifies a candidate redirect target URL and enforces strict security
// invariants against long-term credential exposure, login redirects, HTTPS downgrades, and
// internal/non-HTTP targets.
func InspectRedirectURL(
	originURL *url.URL,
	targetURL *url.URL,
	sameOrigin bool,
	accessToken string,
	password string,
	extraHeaders http.Header,
	originSetCookie bool,
) URLSafetyAssessment {
	return InspectRedirectURLWithOptions(originURL, targetURL, sameOrigin, accessToken, password, extraHeaders, originSetCookie, false)
}

// InspectRedirectURLWithOptions evaluates redirect URL safety with an optional per-upstream
// personal opt-in (allowTokenRedirect) that permits AccessToken/api_key query parameters on
// non-shared accounts while still strictly forbidding passwords, userinfo, HTTPS downgrades,
// login redirects, extra auth headers, and same-origin cookie sessions.
func InspectRedirectURLWithOptions(
	originURL *url.URL,
	targetURL *url.URL,
	sameOrigin bool,
	accessToken string,
	password string,
	extraHeaders http.Header,
	originSetCookie bool,
	allowTokenRedirect bool,
) URLSafetyAssessment {
	out := URLSafetyAssessment{
		IsCDNRedirect: !sameOrigin,
	}
	if targetURL == nil {
		out.Reason = "redirect target URL is empty"
		return out
	}

	scheme := strings.ToLower(strings.TrimSpace(targetURL.Scheme))
	if scheme != "http" && scheme != "https" {
		out.Reason = fmt.Sprintf("disallowed redirect scheme %q", targetURL.Scheme)
		return out
	}
	if strings.TrimSpace(targetURL.Hostname()) == "" {
		out.Reason = "redirect target missing hostname"
		return out
	}
	if targetURL.User != nil {
		out.ContainsLongTermCred = true
		out.Reason = "redirect URL contains embedded userinfo credentials"
		return out
	}

	// Refuse HTTPS -> HTTP downgrade to cross-origin targets.
	if originURL != nil && strings.EqualFold(originURL.Scheme, "https") && scheme != "https" {
		out.IsHTTPSDowngrade = true
		out.Reason = "refusing HTTPS to HTTP redirect downgrade"
		return out
	}

	// Reject login / web UI redirects.
	lowerPath := strings.ToLower(targetURL.Path)
	for _, frag := range loginPathFragments {
		if strings.Contains(lowerPath, frag) {
			out.IsLoginRedirect = true
			out.Reason = "redirect target appears to be a login or web UI page"
			return out
		}
	}

	// Passwords and secrets are ALWAYS strictly forbidden regardless of allowTokenRedirect.
	q := targetURL.Query()
	for k, vals := range q {
		if containsAnySecret(k, "", password) {
			out.ContainsLongTermCred = true
			out.Reason = "redirect query parameter name exposes upstream credential"
			return out
		}
		lk := strings.ToLower(strings.TrimSpace(k))
		if _, isPwKey := passwordCredQueryKeys[lk]; isPwKey {
			out.ContainsLongTermCred = true
			out.Reason = fmt.Sprintf("redirect URL contains sensitive query parameter %q", k)
			return out
		}
		for _, v := range vals {
			if containsAnySecret(v, "", password) {
				out.ContainsLongTermCred = true
				out.Reason = fmt.Sprintf("redirect query %q contains upstream AccessToken/password", k)
				return out
			}
		}
	}
	if containsAnySecret(targetURL.String(), "", password) ||
		containsAnySecret(targetURL.EscapedPath(), "", password) ||
		containsAnySecret(targetURL.Path, "", password) ||
		containsAnySecret(targetURL.RawQuery, "", password) {
		out.ContainsLongTermCred = true
		out.Reason = "redirect URL exposes upstream long-term credential"
		return out
	}

	// Inspect AccessToken / token query parameters. When allowTokenRedirect is false (default),
	// reject immediately; when true (personal/non-shared opt-in), record ContainsLongTermCred
	// for log/path redaction and continue evaluating remaining safety checks.
	hasTokenInQuery := false
	tokenBlockReason := ""
	for k, vals := range q {
		if containsAnySecret(k, accessToken, "") {
			out.ContainsLongTermCred = true
			if tokenBlockReason == "" {
				tokenBlockReason = "redirect query parameter name exposes upstream credential"
			}
		}
		for _, v := range vals {
			if containsAnySecret(v, accessToken, "") {
				out.ContainsLongTermCred = true
				hasTokenInQuery = true
				if tokenBlockReason == "" {
					tokenBlockReason = fmt.Sprintf("redirect query %q contains upstream AccessToken/password", k)
				}
			}
		}
		lk := strings.ToLower(strings.TrimSpace(k))
		if _, isTokKey := tokenCredQueryKeys[lk]; isTokKey {
			out.ContainsLongTermCred = true
			hasTokenInQuery = true
			if tokenBlockReason == "" {
				tokenBlockReason = fmt.Sprintf("redirect URL contains sensitive query parameter %q", k)
			}
		}
		if sameOrigin && (lk == "access_token" || lk == "accesstoken") {
			out.ContainsLongTermCred = true
			hasTokenInQuery = true
			if tokenBlockReason == "" {
				tokenBlockReason = fmt.Sprintf("same-origin redirect contains %q", k)
			}
		}
	}
	if !out.ContainsLongTermCred && (containsAnySecret(targetURL.String(), accessToken, "") ||
		containsAnySecret(targetURL.EscapedPath(), accessToken, "") ||
		containsAnySecret(targetURL.Path, accessToken, "") ||
		containsAnySecret(targetURL.RawQuery, accessToken, "")) {
		out.ContainsLongTermCred = true
		if tokenBlockReason == "" {
			tokenBlockReason = "redirect URL exposes upstream long-term credential"
		}
	}
	if out.ContainsLongTermCred && !allowTokenRedirect {
		out.Reason = tokenBlockReason
		return out
	}

	// Inspect remaining query keys for temporary signatures.
	hasStrongSig := false
	hasExpiryParam := false
	for k := range q {
		lk := strings.ToLower(strings.TrimSpace(k))
		for _, sigKey := range strongSignatureQueryKeys {
			if lk == sigKey {
				hasStrongSig = true
				break
			}
		}
		if _, isExp := expiryQueryKeys[lk]; isExp {
			hasExpiryParam = true
		}
	}
	out.HasTempSignature = hasStrongSig && hasExpiryParam

	// Check extra required headers from PlaybackInfo.
	if reqAuth, why := RequiresExtraAuthHeaders(extraHeaders); reqAuth {
		out.RequiresAuthHeader = true
		out.Reason = why
		return out
	}

	// Same-origin redirects require a self-contained temporary signature + expiry (or opted-in token
	// query auth) and must not rely on origin Set-Cookie sessions (which Relay cannot transfer via 302).
	if sameOrigin {
		if originSetCookie {
			out.RequiresAuthHeader = true
			out.Reason = "same-origin redirect depends on upstream session cookie"
			return out
		}
		if !out.HasTempSignature && !(allowTokenRedirect && hasTokenInQuery) {
			out.RequiresAuthHeader = true
			out.Reason = "same-origin redirect lacks self-contained temporary signature with expiry"
			return out
		}
	}

	out.Safe = true
	if out.ContainsLongTermCred && allowTokenRedirect {
		out.Reason = "allowed by personal allow_token_redirect opt-in"
	}
	return out
}

// InferRedirectBindingTTL calculates a safe short-lived in-memory redirect binding TTL bounded
// by any explicit expiry timestamp in targetURL minus a 15-second clock-skew buffer.
// Returns 0 when the signed URL is already near expiry (< 5s remaining) so it is never cached.
func InferRedirectBindingTTL(targetURL *url.URL, maxTTL time.Duration) time.Duration {
	if maxTTL <= 0 {
		maxTTL = 60 * time.Second
	}
	if targetURL == nil {
		return 0
	}
	const skew = 15 * time.Second
	const minUsable = 5 * time.Second
	now := time.Now().UTC()

	q := targetURL.Query()
	for k, vals := range q {
		if len(vals) == 0 {
			continue
		}
		lk := strings.ToLower(strings.TrimSpace(k))
		raw := strings.TrimSpace(vals[0])
		if raw == "" {
			continue
		}
		switch lk {
		case "expires", "expire", "exp", "x-oss-expires", "e":
			if ts, err := strconv.ParseInt(raw, 10, 64); err == nil && ts > 1_000_000_000 {
				if ts > 10_000_000_000 {
					ts /= 1000 // milliseconds
				}
				rem := time.Until(time.Unix(ts, 0).UTC()) - skew
				if rem < minUsable {
					return 0
				}
				if rem > maxTTL {
					return maxTTL
				}
				return rem
			}
		case "x-amz-expires":
			if secs, err := strconv.ParseInt(raw, 10, 64); err == nil && secs > 0 {
				rem := time.Duration(secs)*time.Second - skew
				if amzDate := strings.TrimSpace(q.Get("X-Amz-Date")); amzDate != "" {
					if issued, err := time.Parse("20060102T150405Z", amzDate); err == nil {
						rem = issued.Add(time.Duration(secs)*time.Second).Sub(now) - skew
					}
				}
				if rem < minUsable {
					return 0
				}
				if rem > maxTTL {
					return maxTTL
				}
				return rem
			}
		}
	}

	// Unknown expiry lifetime: use a conservative short cap (<= 30s).
	if maxTTL > 30*time.Second {
		return 30 * time.Second
	}
	return maxTTL
}

// IsRedirectStatus reports whether statusCode is an HTTP redirect (301, 302, 303, 307, 308).
func IsRedirectStatus(statusCode int) bool {
	switch statusCode {
	case http.StatusMovedPermanently,
		http.StatusFound,
		http.StatusSeeOther,
		http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect:
		return true
	default:
		return false
	}
}

// ClientRedirectStatusCode maps upstream redirect codes to safe player-compatible 302/307 codes.
// Permanent redirects (301/308) are normalized to 302 Found so media players do not cache
// short-lived signed CDN URLs permanently or stumble on strict 307/308 handling for GET/HEAD streams.
func ClientRedirectStatusCode(upstreamStatus int) int {
	switch upstreamStatus {
	case http.StatusTemporaryRedirect:
		return http.StatusTemporaryRedirect
	default:
		return http.StatusFound
	}
}

var clientForwardedAuthHeaderOrder = []string{
	"X-Emby-Token",
	"X-MediaBrowser-Token",
	"X-Emby-Authorization",
	"Authorization",
}

// ClientAuthHeaderNames returns the canonical names of Emby authentication headers present on an
// incoming client stream request. HTTP media engines (FFmpeg/libavformat, mpv, KSPlayer, URLSession
// for custom X-* headers) commonly forward these headers onto HTTP 302/307 redirect targets, where
// Relay's token can conflict with upstream token-checking endpoints.
func ClientAuthHeaderNames(headers http.Header) []string {
	if len(headers) == 0 {
		return nil
	}
	var out []string
	for _, name := range clientForwardedAuthHeaderOrder {
		if strings.TrimSpace(headers.Get(name)) != "" {
			out = append(out, name)
		}
	}
	return out
}

// ClientAuthHeaderSignature returns a stable comma-joined list of Emby auth header names present
// on an incoming client request (values are never included).
func ClientAuthHeaderSignature(headers http.Header) string {
	names := ClientAuthHeaderNames(headers)
	if len(names) == 0 {
		return ""
	}
	return strings.Join(names, ",")
}

// NormalizeClientUAFamily collapses a raw client User-Agent into a coarse player-engine family
// label suitable for cache and redirect-binding keys without storing raw UA strings.
func NormalizeClientUAFamily(rawUA string) string {
	ua := strings.ToLower(strings.TrimSpace(rawUA))
	if ua == "" {
		return ""
	}
	switch {
	case strings.Contains(ua, "applecoremedia"):
		return "applecoremedia"
	case strings.Contains(ua, "lavf"):
		return "lavf"
	case strings.Contains(ua, "senplayer"):
		return "senplayer"
	case strings.Contains(ua, "infuse"):
		return "infuse"
	case strings.Contains(ua, "vidhub"):
		return "vidhub"
	case strings.Contains(ua, "fileball"):
		return "fileball"
	case strings.Contains(ua, "mpv"):
		return "mpv"
	case strings.Contains(ua, "vlc"):
		return "vlc"
	case strings.Contains(ua, "exoplayer") || strings.Contains(ua, "androidxmedia3"):
		return "exoplayer"
	case strings.Contains(ua, "emby"):
		return "emby"
	case strings.Contains(ua, "jellyfin"):
		return "jellyfin"
	case strings.Contains(ua, "mozilla"):
		return "browser"
	default:
		if idx := strings.IndexAny(ua, "/ "); idx > 0 {
			ua = ua[:idx]
		}
		if len(ua) > 32 {
			ua = ua[:32]
		}
		return ua
	}
}

// StripClientUnsafeQuery returns a copy of u with long-term credential query parameters removed.
// The original URL is not modified. Nil in → nil out.
func StripClientUnsafeQuery(u *url.URL, accessToken, password string) *url.URL {
	if u == nil {
		return nil
	}
	cloned := *u
	q := u.Query()
	changed := false
	for k, vals := range q {
		lk := strings.ToLower(strings.TrimSpace(k))
		_, isTok := tokenCredQueryKeys[lk]
		_, isPw := passwordCredQueryKeys[lk]
		if isTok || isPw {
			q.Del(k)
			changed = true
			continue
		}
		if containsAnySecret(k, accessToken, password) {
			q.Del(k)
			changed = true
			continue
		}
		keep := vals[:0]
		for _, v := range vals {
			if containsAnySecret(v, accessToken, password) {
				changed = true
				continue
			}
			keep = append(keep, v)
		}
		if len(keep) == 0 {
			q.Del(k)
			changed = true
		} else if len(keep) != len(vals) {
			q[k] = keep
			changed = true
		}
	}
	if !changed && cloned.User == nil {
		return &cloned
	}
	cloned.User = nil
	cloned.RawQuery = q.Encode()
	return &cloned
}

// InferURLExpiry returns the soonest absolute expiry encoded in a signed URL, if any.
func InferURLExpiry(targetURL *url.URL) *time.Time {
	if targetURL == nil {
		return nil
	}
	now := time.Now().UTC()
	q := targetURL.Query()
	var soonest *time.Time
	consider := func(ts time.Time) {
		if ts.IsZero() || !ts.After(now) {
			return
		}
		if soonest == nil || ts.Before(*soonest) {
			t := ts.UTC()
			soonest = &t
		}
	}
	for k, vals := range q {
		if len(vals) == 0 {
			continue
		}
		lk := strings.ToLower(strings.TrimSpace(k))
		raw := strings.TrimSpace(vals[0])
		if raw == "" {
			continue
		}
		switch lk {
		case "expires", "expire", "exp", "x-oss-expires", "e":
			if ts, err := strconv.ParseInt(raw, 10, 64); err == nil && ts > 1_000_000_000 {
				if ts > 10_000_000_000 {
					ts /= 1000
				}
				consider(time.Unix(ts, 0).UTC())
			}
		case "x-amz-expires":
			if secs, err := strconv.ParseInt(raw, 10, 64); err == nil && secs > 0 {
				exp := now.Add(time.Duration(secs) * time.Second)
				if amzDate := strings.TrimSpace(q.Get("X-Amz-Date")); amzDate != "" {
					if issued, err := time.Parse("20060102T150405Z", amzDate); err == nil {
						exp = issued.Add(time.Duration(secs) * time.Second)
					}
				}
				consider(exp)
			}
		}
	}
	return soonest
}

// AssessOriginDirectHandoff classifies a (usually same-origin) stream URL for client 302 after
// long-term credentials have been stripped. Unsigned origin URLs are never auto-safe: the caller
// must prove an unauthenticated Range GET returns 206/200 from this URL. CDN signed URLs that
// already pass InspectRedirectURL are Safe without a probe.
func AssessOriginDirectHandoff(
	originURL *url.URL,
	targetURL *url.URL,
	accessToken string,
	password string,
	extraHeaders http.Header,
) URLSafetyAssessment {
	if targetURL == nil {
		return URLSafetyAssessment{Reason: "origin direct target URL is empty"}
	}
	sameOrigin := false
	if originURL != nil && strings.EqualFold(originURL.Scheme, targetURL.Scheme) &&
		strings.EqualFold(canonicalHost(originURL), canonicalHost(targetURL)) {
		sameOrigin = true
	}
	out := InspectRedirectURL(originURL, targetURL, sameOrigin, accessToken, password, extraHeaders, false)
	if out.Safe {
		return out
	}
	if out.ContainsLongTermCred || out.IsLoginRedirect || out.IsHTTPSDowngrade {
		return out
	}
	if !sameOrigin {
		return out
	}
	if reqAuth, why := RequiresExtraAuthHeaders(extraHeaders); reqAuth {
		out.RequiresAuthHeader = true
		out.Reason = why
		return out
	}
	out.NeedsUnauthProbe = true
	out.Safe = false
	out.RequiresAuthHeader = false
	out.Reason = "origin stream has no signed CDN URL; unauthenticated Range proof required"
	return out
}

func canonicalHost(u *url.URL) string {
	if u == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(u.Host))
}
