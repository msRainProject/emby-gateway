package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestClassifyHTTPResponse_AllCategories(t *testing.T) {
	t.Parallel()

	futureDate := time.Now().UTC().Add(30 * time.Second).Format(http.TimeFormat)

	tests := []struct {
		name           string
		statusCode     int
		body           string
		headers        http.Header
		wantCategory   ErrorCategory
		wantMinRetry   time.Duration
		wantMaxRetry   time.Duration
		wantMsgContain string
	}{
		{
			name:         "401 generic auth failed",
			statusCode:   http.StatusUnauthorized,
			body:         "Invalid username or password",
			wantCategory: CategoryAuthFailed,
		},
		{
			name:           "401 token expired via body",
			statusCode:     http.StatusUnauthorized,
			body:           `{"Message":"Access token has expired"}`,
			wantCategory:   CategoryTokenExpired,
			wantMsgContain: "Access token has expired",
		},
		{
			name:         "401 token invalid via header",
			statusCode:   http.StatusUnauthorized,
			headers:      http.Header{"X-Emby-Error": {"Invalid Token"}},
			wantCategory: CategoryTokenExpired,
		},
		{
			name:         "401 device unauthorized via body",
			statusCode:   http.StatusUnauthorized,
			body:         "Device not authorized for this account",
			wantCategory: CategoryDeviceUnauthorized,
		},
		{
			name:         "401 device unauthorized via header",
			statusCode:   http.StatusUnauthorized,
			headers:      http.Header{"X-Emby-Device-Unauthorized": {"true"}},
			wantCategory: CategoryDeviceUnauthorized,
		},
		{
			name:         "403 device unauthorized via body",
			statusCode:   http.StatusForbidden,
			body:         "Unauthorized device ID",
			wantCategory: CategoryDeviceUnauthorized,
		},
		{
			name:         "403 device unauthorized via header",
			statusCode:   http.StatusForbidden,
			body:         "Forbidden",
			headers:      http.Header{"X-Emby-Device-Unauthorized": {"true"}},
			wantCategory: CategoryDeviceUnauthorized,
		},
		{
			name:         "403 quota exceeded stream limit",
			statusCode:   http.StatusForbidden,
			body:         "Maximum concurrent stream limit reached",
			wantCategory: CategoryQuotaExceeded,
		},
		{
			name:         "403 quota exceeded session limit",
			statusCode:   http.StatusForbidden,
			body:         "Active session limit exceeded",
			wantCategory: CategoryQuotaExceeded,
		},
		{
			name:         "403 quota exceeded keyword quota",
			statusCode:   http.StatusForbidden,
			body:         "User playback quota reached",
			wantCategory: CategoryQuotaExceeded,
		},
		{
			name:         "403 ip policy rejected forbidden ip",
			statusCode:   http.StatusForbidden,
			body:         "Forbidden IP address",
			wantCategory: CategoryIPPolicyRejected,
		},
		{
			name:         "403 ip policy rejected blocked ip",
			statusCode:   http.StatusForbidden,
			body:         "Your client IP is blocked",
			wantCategory: CategoryIPPolicyRejected,
		},
		{
			name:         "403 ip policy rejected geo/region/country",
			statusCode:   http.StatusForbidden,
			body:         "Access denied for your country/region by geo policy",
			wantCategory: CategoryIPPolicyRejected,
		},
		{
			name:           "403 empty CDN stream denial is IP policy",
			statusCode:     http.StatusForbidden,
			body:           "",
			headers:        http.Header{"X-Cdn-Node": {"JP"}, "X-Cache-Status": {"BYPASS"}},
			wantCategory:   CategoryIPPolicyRejected,
			wantMsgContain: "CDN refused the media stream",
		},

		{
			name:         "403 generic forbidden without false ip substring match",
			statusCode:   http.StatusForbidden,
			body:         "Invalid description or script membership",
			wantCategory: CategoryAuthFailed,
		},
		{
			name:         "429 rate limited with Retry-After seconds",
			statusCode:   http.StatusTooManyRequests,
			body:         "Too many requests, slow down",
			headers:      http.Header{"Retry-After": {"45"}},
			wantCategory: CategoryRateLimited,
			wantMinRetry: 45 * time.Second,
			wantMaxRetry: 45 * time.Second,
		},
		{
			name:         "429 rate limited with Retry-After HTTP date",
			statusCode:   http.StatusTooManyRequests,
			body:         "Rate limited",
			headers:      http.Header{"Retry-After": {futureDate}},
			wantCategory: CategoryRateLimited,
			wantMinRetry: 20 * time.Second,
			wantMaxRetry: 35 * time.Second,
		},
		{
			name:         "429 quota exceeded concurrent sessions",
			statusCode:   http.StatusTooManyRequests,
			body:         "Too many concurrent stream sessions active",
			headers:      http.Header{"Retry-After": {"10"}},
			wantCategory: CategoryQuotaExceeded,
			wantMinRetry: 10 * time.Second,
			wantMaxRetry: 10 * time.Second,
		},
		{
			name:         "404 not found",
			statusCode:   http.StatusNotFound,
			body:         "Item not found",
			wantCategory: CategoryNotFound,
		},
		{
			name:         "500 internal server error",
			statusCode:   http.StatusInternalServerError,
			body:         "Internal Server Error",
			wantCategory: CategoryUpstreamServer,
		},
		{
			name:         "502 bad gateway",
			statusCode:   http.StatusBadGateway,
			body:         "Bad Gateway",
			wantCategory: CategoryUpstreamServer,
		},
		{
			name:         "503 service unavailable",
			statusCode:   http.StatusServiceUnavailable,
			body:         "Service Unavailable",
			wantCategory: CategoryUpstreamServer,
		},
		{
			name:         "400 unknown",
			statusCode:   http.StatusBadRequest,
			body:         "Malformed parameter",
			wantCategory: CategoryUnknown,
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ue := ClassifyHTTPResponse(tc.statusCode, tc.body, tc.headers)
			if ue == nil {
				t.Fatalf("ClassifyHTTPResponse returned nil")
			}
			if ue.Category != tc.wantCategory {
				t.Errorf("Category = %q, want %q (msg=%q)", ue.Category, tc.wantCategory, ue.Message)
			}
			if ue.StatusCode != tc.statusCode {
				t.Errorf("StatusCode = %d, want %d", ue.StatusCode, tc.statusCode)
			}
			if tc.wantMinRetry > 0 {
				if ue.RetryAfter < tc.wantMinRetry || ue.RetryAfter > tc.wantMaxRetry {
					t.Errorf("RetryAfter = %v, want between %v and %v", ue.RetryAfter, tc.wantMinRetry, tc.wantMaxRetry)
				}
			}
			if tc.wantMsgContain != "" && !strings.Contains(ue.Message, tc.wantMsgContain) {
				t.Errorf("Message = %q, want substring %q", ue.Message, tc.wantMsgContain)
			}
			if CategoryOf(ue) != tc.wantCategory {
				t.Errorf("CategoryOf(ue) = %q, want %q", CategoryOf(ue), tc.wantCategory)
			}
			if !strings.Contains(ue.Error(), string(tc.wantCategory)) {
				t.Errorf("Error() = %q, want category %q", ue.Error(), tc.wantCategory)
			}
		})
	}
}

type fakeTimeoutError struct{}

func (fakeTimeoutError) Error() string   { return "i/o timeout" }
func (fakeTimeoutError) Timeout() bool   { return true }
func (fakeTimeoutError) Temporary() bool { return true }

func TestClassifyTransportErrorAndCategoryOf(t *testing.T) {
	t.Parallel()

	if ClassifyTransportError(nil) != nil {
		t.Fatalf("ClassifyTransportError(nil) should be nil")
	}
	if got := CategoryOf(nil); got != "" {
		t.Fatalf("CategoryOf(nil) = %q, want empty", got)
	}

	// SSRF error preserved via Unwrap
	ssrfWrapped := fmt.Errorf("dial failed: %w", ErrSSRFBlocked)
	ue := ClassifyTransportError(ssrfWrapped)
	if ue.Category != CategoryNetwork {
		t.Errorf("SSRF category = %q, want %q", ue.Category, CategoryNetwork)
	}
	if !errors.Is(ue, ErrSSRFBlocked) {
		t.Errorf("expected errors.Is(ue, ErrSSRFBlocked) == true")
	}

	// Deadline exceeded preserves timeout text and error chain
	ueTimeout := ClassifyTransportError(context.DeadlineExceeded)
	if ueTimeout.Category != CategoryNetwork {
		t.Errorf("timeout category = %q, want %q", ueTimeout.Category, CategoryNetwork)
	}
	if !strings.Contains(strings.ToLower(ueTimeout.Message), "timed out") {
		t.Errorf("timeout message = %q, want 'timed out'", ueTimeout.Message)
	}
	if !errors.Is(ueTimeout, context.DeadlineExceeded) {
		t.Errorf("expected errors.Is(ueTimeout, context.DeadlineExceeded) == true")
	}

	// net.Error timeout
	ueNetTimeout := ClassifyTransportError(fakeTimeoutError{})
	if ueNetTimeout.Category != CategoryNetwork || !strings.Contains(strings.ToLower(ueNetTimeout.Message), "timed out") {
		t.Errorf("net timeout = %+v", ueNetTimeout)
	}
	var netErr net.Error
	if !errors.As(ueNetTimeout, &netErr) || !netErr.Timeout() {
		t.Errorf("expected net.Error timeout via errors.As")
	}

	// Context canceled preserves canceled text
	ueCanceled := ClassifyTransportError(context.Canceled)
	if ueCanceled.Category != CategoryNetwork || !strings.Contains(strings.ToLower(ueCanceled.Message), "canceled") {
		t.Errorf("canceled = %+v", ueCanceled)
	}
	if !errors.Is(ueCanceled, context.Canceled) {
		t.Errorf("expected errors.Is(ueCanceled, context.Canceled) == true")
	}

	// EOF
	if got := CategoryOf(io.EOF); got != CategoryNetwork {
		t.Errorf("CategoryOf(io.EOF) = %q, want %q", got, CategoryNetwork)
	}

	// Existing UpstreamError passes through unchanged
	existing := &UpstreamError{Category: CategoryRateLimited, StatusCode: 429, Message: "slow down"}
	if got := ClassifyTransportError(fmt.Errorf("wrapped: %w", existing)); got != existing {
		t.Errorf("ClassifyTransportError did not preserve existing UpstreamError")
	}

	// Unclassified generic error
	if got := CategoryOf(errors.New("something else")); got != CategoryUnknown {
		t.Errorf("CategoryOf(generic) = %q, want %q", got, CategoryUnknown)
	}
}

func TestClassifyHTTPResponse_HTMLSanitization(t *testing.T) {
	t.Parallel()

	t.Run("cloudflare 404 html strips script and style tags cleanly", func(t *testing.T) {
		t.Parallel()
		body := `<!doctype html>
<html>
<head>
  <title>404 Not Found</title>
  <style>body { font-family: sans-serif; color: #333; }</style>
</head>
<body>
  <center><h1>404 Not Found</h1></center>
  <hr><center>cloudflare</center>
  <script defer src="https://static.cloudflareinsights.com/beacon.min.js/vcd15cbe7772f49c399c6a5babf22c1241717689176015" data-cf-beacon='{"token":"abc123"}'></script>
</body>
</html>`
		ue := ClassifyHTTPResponse(http.StatusNotFound, body, nil)
		if ue.Category != CategoryNotFound {
			t.Fatalf("Category = %q, want %q", ue.Category, CategoryNotFound)
		}
		if ue.Message != "404 Not Found" {
			t.Errorf("Message = %q, want %q", ue.Message, "404 Not Found")
		}
		for _, forbidden := range []string{"<script", "cloudflareinsights", "<style", "<html", "beacon.min.js"} {
			if strings.Contains(strings.ToLower(ue.Message), forbidden) {
				t.Errorf("Message %q should not contain %q", ue.Message, forbidden)
			}
		}
		if len(ue.Message) > 200 {
			t.Errorf("len(Message) = %d, want <= 200", len(ue.Message))
		}
	})

	t.Run("403 html classifies visible ip block without false match from script", func(t *testing.T) {
		t.Parallel()
		body := `<!DOCTYPE html><html><head><title>403 Forbidden</title></head>` +
			`<body><p>Your client IP is blocked by firewall policy.</p>` +
			`<script>window.devicePixelRatio = 2; var device = "desktop";</script></body></html>`
		ue := ClassifyHTTPResponse(http.StatusForbidden, body, nil)
		if ue.Category != CategoryIPPolicyRejected {
			t.Fatalf("Category = %q, want %q (msg=%q)", ue.Category, CategoryIPPolicyRejected, ue.Message)
		}
		if strings.Contains(strings.ToLower(ue.Message), "script") || strings.Contains(strings.ToLower(ue.Message), "device") {
			t.Errorf("Message leaked script contents: %q", ue.Message)
		}
	})

	t.Run("html without title or h1 falls back to stripped text and truncates to 200 chars", func(t *testing.T) {
		t.Parallel()
		longText := strings.Repeat("Upstream gateway error details ", 12)
		body := `<html><body><div>` + longText + `</div><style>.a{display:none}</style><script>console.log("unclosed`
		ue := ClassifyHTTPResponse(http.StatusBadGateway, body, nil)
		if ue.Category != CategoryUpstreamServer {
			t.Fatalf("Category = %q, want %q", ue.Category, CategoryUpstreamServer)
		}
		if len(ue.Message) > 200 {
			t.Errorf("len(Message) = %d, want <= 200 (%q)", len(ue.Message), ue.Message)
		}
		if !strings.HasSuffix(ue.Message, "...") {
			t.Errorf("expected truncated message to end with '...', got %q", ue.Message)
		}
		if strings.Contains(ue.Message, "<") || strings.Contains(ue.Message, "console.log") || strings.Contains(ue.Message, "display:none") {
			t.Errorf("Message leaked HTML/script/style: %q", ue.Message)
		}
	})

	t.Run("html with only script and style falls back to status text", func(t *testing.T) {
		t.Parallel()
		body := `<!doctype html><html><head><style>body{}</style><script>alert(1)</script></head><body></body></html>`
		ue := ClassifyHTTPResponse(http.StatusNotFound, body, nil)
		if ue.Category != CategoryNotFound {
			t.Fatalf("Category = %q, want %q", ue.Category, CategoryNotFound)
		}
		if ue.Message != "Not Found" {
			t.Errorf("Message = %q, want %q", ue.Message, "Not Found")
		}
	})
}
