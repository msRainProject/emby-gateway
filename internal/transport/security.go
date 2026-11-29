package transport

import (
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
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
	Reason               string
}

var longTermCredQueryKeys = map[string]struct{}{
	"api_key":              {},
	"api-key":              {},
	"apikey":               {},
	"x-emby-token":         {},
	"x-mediabrowser-token": {},
	"password":             {},
	"pw":                   {},
	"passwd":               {},
	"secret":               {},
	"client_secret":        {},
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

	// Reject any URL containing the upstream account's long-term AccessToken or Password
	// across raw URL, multi-decoded Path, query keys, and query values.
	if containsAnySecret(targetURL.String(), accessToken, password) ||
		containsAnySecret(targetURL.EscapedPath(), accessToken, password) ||
		containsAnySecret(targetURL.Path, accessToken, password) ||
		containsAnySecret(targetURL.RawQuery, accessToken, password) {
		out.ContainsLongTermCred = true
		out.Reason = "redirect URL exposes upstream long-term credential"
		return out
	}

	// Inspect query parameters for long-term credential keys and temporary signature indicators.
	q := targetURL.Query()
	hasStrongSig := false
	hasExpiryParam := false
	for k, vals := range q {
		if containsAnySecret(k, accessToken, password) {
			out.ContainsLongTermCred = true
			out.Reason = "redirect query parameter name exposes upstream credential"
			return out
		}
		lk := strings.ToLower(strings.TrimSpace(k))
		if _, forbidden := longTermCredQueryKeys[lk]; forbidden {
			out.ContainsLongTermCred = true
			out.Reason = fmt.Sprintf("redirect URL contains sensitive query parameter %q", k)
			return out
		}
		// Reject generic access_token on the upstream origin (long-term Emby credential).
		if sameOrigin && (lk == "access_token" || lk == "accesstoken") {
			out.ContainsLongTermCred = true
			out.Reason = fmt.Sprintf("same-origin redirect contains %q", k)
			return out
		}
		for _, v := range vals {
			if containsAnySecret(v, accessToken, password) {
				out.ContainsLongTermCred = true
				out.Reason = "redirect query parameter contains upstream credential"
				return out
			}
		}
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

	// Same-origin redirects require a self-contained temporary signature + expiry and must not
	// rely on origin Set-Cookie sessions (which Relay cannot transfer to the player via 302).
	if sameOrigin {
		if originSetCookie {
			out.RequiresAuthHeader = true
			out.Reason = "same-origin redirect depends on upstream session cookie"
			return out
		}
		if !out.HasTempSignature {
			out.RequiresAuthHeader = true
			out.Reason = "same-origin redirect lacks self-contained temporary signature with expiry"
			return out
		}
	}

	out.Safe = true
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
func ClientRedirectStatusCode(upstreamStatus int) int {
	switch upstreamStatus {
	case http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return http.StatusTemporaryRedirect
	default:
		return http.StatusFound
	}
}
