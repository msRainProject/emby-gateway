package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	maxPlainErrorMessageBytes = 512
	maxHTMLErrorMessageBytes  = 200
)

var (
	reHTMLScript  = regexp.MustCompile(`(?is)<script\b[^>]*>.*?(?:</script\s*>|$)`)
	reHTMLStyle   = regexp.MustCompile(`(?is)<style\b[^>]*>.*?(?:</style\s*>|$)`)
	reHTMLComment = regexp.MustCompile(`(?s)<!--.*?(?:-->|$)`)
	reHTMLTitle   = regexp.MustCompile(`(?is)<title\b[^>]*>(.*?)</title\s*>`)
	reHTMLH1      = regexp.MustCompile(`(?is)<h1\b[^>]*>(.*?)</h1\s*>`)
	reHTMLTag     = regexp.MustCompile(`(?s)<[^>]*>|<[a-zA-Z/!][^>]*$`)
)

// ErrorCategory classifies upstream failures into Relay's 9-category taxonomy plus unknown.
type ErrorCategory string

const (
	CategoryNetwork            ErrorCategory = "network_error"
	CategoryAuthFailed         ErrorCategory = "auth_failed"
	CategoryTokenExpired       ErrorCategory = "token_expired"
	CategoryDeviceUnauthorized ErrorCategory = "device_unauthorized"
	CategoryQuotaExceeded      ErrorCategory = "quota_exceeded"
	CategoryRateLimited        ErrorCategory = "rate_limited"
	CategoryIPPolicyRejected   ErrorCategory = "ip_policy_rejected"
	CategoryUpstreamServer     ErrorCategory = "upstream_server_error"
	CategoryNotFound           ErrorCategory = "not_found"
	CategoryUnknown            ErrorCategory = "unknown"
)

// UpstreamError represents a classified error returned while communicating with an upstream Emby server.
type UpstreamError struct {
	Category   ErrorCategory `json:"category"`
	StatusCode int           `json:"status_code,omitempty"`
	Message    string        `json:"message"`
	RetryAfter time.Duration `json:"retry_after,omitempty"`
	Err        error         `json:"-"`
}

func (e *UpstreamError) Error() string {
	if e == nil {
		return "<nil>"
	}
	msg := e.Message
	if msg == "" && e.Err != nil {
		msg = e.Err.Error()
	}
	if e.StatusCode > 0 {
		if msg != "" {
			return fmt.Sprintf("upstream %s (HTTP %d): %s", e.Category, e.StatusCode, msg)
		}
		return fmt.Sprintf("upstream %s (HTTP %d)", e.Category, e.StatusCode)
	}
	if msg != "" {
		return fmt.Sprintf("upstream %s: %s", e.Category, msg)
	}
	return fmt.Sprintf("upstream %s", e.Category)
}

func (e *UpstreamError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// ClassifyHTTPResponse maps a non-2xx upstream HTTP status, body snippet, and headers
// to Relay's canonical upstream error taxonomy.
func ClassifyHTTPResponse(statusCode int, body string, hdr http.Header) *UpstreamError {
	msg := extractErrorMessage(statusCode, body, hdr)

	var combinedBuilder strings.Builder
	if looksLikeHTML(body) {
		combinedBuilder.WriteString(cleanHTMLFragment(stripHTMLNoise(body)))
	} else {
		combinedBuilder.WriteString(body)
	}
	if hdr != nil {
		for _, k := range []string{"X-Emby-Error", "X-Application-Error-Code", "WWW-Authenticate"} {
			if v := hdr.Get(k); v != "" {
				combinedBuilder.WriteByte(' ')
				combinedBuilder.WriteString(v)
			}
		}
	}
	lower := strings.ToLower(combinedBuilder.String())

	deviceUnauthHeader := false
	if hdr != nil {
		v := strings.ToLower(strings.TrimSpace(hdr.Get("X-Emby-Device-Unauthorized")))
		deviceUnauthHeader = v == "true" || v == "1" || v == "yes"
	}

	var retryAfter time.Duration
	if hdr != nil {
		retryAfter = parseRetryAfter(hdr.Get("Retry-After"))
	}

	category := CategoryUnknown
	switch {
	case statusCode == http.StatusUnauthorized:
		switch {
		case deviceUnauthHeader || containsAny(lower, "device"):
			category = CategoryDeviceUnauthorized
		case containsAny(lower, "expired", "token"):
			category = CategoryTokenExpired
		default:
			category = CategoryAuthFailed
		}

	case statusCode == http.StatusForbidden:
		switch {
		case deviceUnauthHeader || containsAny(lower, "device"):
			category = CategoryDeviceUnauthorized
		case containsAny(lower, "quota", "stream limit", "concurrent", "max stream", "session limit", "too many streams", "too many sessions"):
			category = CategoryQuotaExceeded
		case containsAny(lower, "forbidden ip", "blocked ip", "region", "geo", "country", "policy") || containsWord(lower, "ip"):
			category = CategoryIPPolicyRejected
		case looksLikeCDNStreamDenial(hdr) && strings.TrimSpace(body) == "":
			// Empty HTTP 403 from a CDN media gate after a valid token (UHD /play/video)
			// is an origin/IP policy denial, not a broken Relay access token.
			category = CategoryIPPolicyRejected
		default:
			category = CategoryAuthFailed
		}

	case statusCode == http.StatusTooManyRequests:
		if containsAny(lower, "quota", "concurrent", "stream limit", "max stream", "session") {
			category = CategoryQuotaExceeded
		} else {
			category = CategoryRateLimited
		}

	case statusCode == http.StatusNotFound:
		category = CategoryNotFound

	case statusCode >= 500 && statusCode <= 599:
		category = CategoryUpstreamServer
	}

	return &UpstreamError{
		Category:   category,
		StatusCode: statusCode,
		Message:    msg,
		RetryAfter: retryAfter,
	}
}

// ClassifyTransportError wraps dial, DNS, TLS, timeout, cancellation, EOF, and SSRF errors
// as CategoryNetwork while preserving the underlying error chain via Unwrap.
// Any *url.Error URLs are redacted to strip sensitive query parameters (e.g. api_key) and userinfo.
func ClassifyTransportError(err error) *UpstreamError {
	if err == nil {
		return nil
	}
	var existing *UpstreamError
	if errors.As(err, &existing) {
		return existing
	}

	safeErrStr := redactErrorString(err)
	msg := safeErrStr
	switch {
	case errors.Is(err, ErrSSRFBlocked):
		// Preserve exact SSRF guard message (with URL query redacted if wrapped in *url.Error).
	case errors.Is(err, context.Canceled):
		msg = fmt.Sprintf("upstream request canceled: %s", safeErrStr)
	case errors.Is(err, context.DeadlineExceeded):
		msg = fmt.Sprintf("upstream request timed out: %s", safeErrStr)
	default:
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			msg = fmt.Sprintf("upstream request timed out: %s", safeErrStr)
		}
	}

	return &UpstreamError{
		Category: CategoryNetwork,
		Message:  msg,
		Err:      err,
	}
}

func redactURLString(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		if idx := strings.IndexAny(raw, "?#"); idx >= 0 {
			return raw[:idx] + "?<redacted>"
		}
		return raw
	}
	u.User = nil
	u.Fragment = ""
	if u.RawQuery != "" {
		u.RawQuery = ""
		return u.String() + "?<redacted>"
	}
	return u.String()
}

func redactErrorString(err error) string {
	if err == nil {
		return ""
	}
	var uerr *url.Error
	if errors.As(err, &uerr) {
		innerMsg := ""
		if uerr.Err != nil {
			innerMsg = redactErrorString(uerr.Err)
		}
		return fmt.Sprintf("%s %q: %s", uerr.Op, redactURLString(uerr.URL), innerMsg)
	}
	return err.Error()
}

// CategoryOf extracts the ErrorCategory from err. Returns "" for nil errors.
func CategoryOf(err error) ErrorCategory {
	if err == nil {
		return ""
	}
	var ue *UpstreamError
	if errors.As(err, &ue) {
		if ue.Category != "" {
			return ue.Category
		}
		return CategoryUnknown
	}
	if errors.Is(err, ErrSSRFBlocked) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) {
		return CategoryNetwork
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return CategoryNetwork
	}
	return CategoryUnknown
}

func extractErrorMessage(statusCode int, body string, hdr http.Header) string {
	trimmed := strings.TrimSpace(body)
	if trimmed != "" {
		// Try extracting structured error message from JSON responses if present.
		if strings.HasPrefix(trimmed, "{") {
			var obj map[string]any
			if err := json.Unmarshal([]byte(trimmed), &obj); err == nil {
				for _, key := range []string{"Message", "message", "msg", "Error", "error", "ErrorMessage", "detail"} {
					if v, ok := obj[key].(string); ok && strings.TrimSpace(v) != "" {
						if summary := summarizeErrorBody(v); summary != "" {
							return summary
						}
					}
				}
			}
		}
		if summary := summarizeErrorBody(trimmed); summary != "" {
			return summary
		}
	}
	if hdr != nil {
		if v := strings.TrimSpace(hdr.Get("X-Emby-Error")); v != "" {
			return truncateSingleLine(v, maxPlainErrorMessageBytes)
		}
	}
	if statusCode == http.StatusForbidden && looksLikeCDNStreamDenial(hdr) {
		return "upstream CDN refused the media stream"
	}
	if txt := http.StatusText(statusCode); txt != "" {
		return txt
	}
	return fmt.Sprintf("HTTP %d", statusCode)
}

func looksLikeCDNStreamDenial(hdr http.Header) bool {
	if hdr == nil {
		return false
	}
	return strings.TrimSpace(hdr.Get("X-Cdn-Node")) != "" || strings.TrimSpace(hdr.Get("X-Cache-Status")) != ""
}

func summarizeErrorBody(body string) string {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return ""
	}
	if !looksLikeHTML(trimmed) {
		return truncateSingleLine(trimmed, maxPlainErrorMessageBytes)
	}

	cleaned := stripHTMLNoise(trimmed)

	var titleText, h1Text string
	if m := reHTMLTitle.FindStringSubmatch(cleaned); len(m) > 1 {
		titleText = cleanHTMLFragment(m[1])
	}
	if m := reHTMLH1.FindStringSubmatch(cleaned); len(m) > 1 {
		h1Text = cleanHTMLFragment(m[1])
	}

	var summary string
	switch {
	case titleText != "" && h1Text != "":
		lt, lh := strings.ToLower(titleText), strings.ToLower(h1Text)
		switch {
		case lt == lh || strings.Contains(lt, lh):
			summary = titleText
		case strings.Contains(lh, lt):
			summary = h1Text
		default:
			summary = titleText + ": " + h1Text
		}
	case titleText != "":
		summary = titleText
	case h1Text != "":
		summary = h1Text
	default:
		summary = cleanHTMLFragment(cleaned)
	}

	if summary == "" {
		return ""
	}
	return truncateSingleLine(summary, maxHTMLErrorMessageBytes)
}

func looksLikeHTML(s string) bool {
	lower := strings.ToLower(strings.TrimSpace(s))
	if lower == "" {
		return false
	}
	return containsAny(lower, "<html", "<!doctype", "<title", "<head", "<body")
}

func stripHTMLNoise(s string) string {
	out := reHTMLComment.ReplaceAllString(s, " ")
	out = reHTMLScript.ReplaceAllString(out, " ")
	out = reHTMLStyle.ReplaceAllString(out, " ")
	return out
}

func cleanHTMLFragment(s string) string {
	noTags := reHTMLTag.ReplaceAllString(s, " ")
	unescaped := html.UnescapeString(noTags)
	return strings.Join(strings.Fields(unescaped), " ")
}

func truncateSingleLine(s string, maxBytes int) string {
	fields := strings.Fields(s)
	clean := strings.Join(fields, " ")
	if maxBytes <= 0 {
		return ""
	}
	if len(clean) <= maxBytes {
		return clean
	}
	if maxBytes <= 3 {
		return trimToUTF8Bytes(clean, maxBytes)
	}
	prefix := strings.TrimRight(trimToUTF8Bytes(clean, maxBytes-3), " ")
	return prefix + "..."
}

func trimToUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := 0
	for n < len(s) {
		_, size := utf8.DecodeRuneInString(s[n:])
		if n+size > maxBytes {
			break
		}
		n += size
	}
	return s[:n]
}

func parseRetryAfter(raw string) time.Duration {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	if secs, err := strconv.Atoi(s); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(s); err == nil {
		d := time.Until(t)
		if d > 0 {
			return d.Round(time.Second)
		}
	}
	return 0
}

func containsAny(text string, needles ...string) bool {
	for _, n := range needles {
		if strings.Contains(text, n) {
			return true
		}
	}
	return false
}

// containsWord checks whether target appears as a standalone alphanumeric token in lowercased text.
// This prevents false positives like matching "ip" inside "description", "skip", or "script".
func containsWord(text, target string) bool {
	start := -1
	for i, r := range text {
		isWord := unicode.IsLetter(r) || unicode.IsDigit(r)
		if isWord {
			if start == -1 {
				start = i
			}
		} else if start != -1 {
			if text[start:i] == target {
				return true
			}
			start = -1
		}
	}
	if start != -1 && text[start:] == target {
		return true
	}
	return false
}
