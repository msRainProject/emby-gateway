package transport_test

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"relay/internal/transport"
)

func TestStripClientUnsafeQueryRemovesCredentialsAndKeepsPlaybackFields(t *testing.T) {
	const accessToken = "upstream-access-token"
	const password = "upstream-password"
	original, err := url.Parse("https://user:pass@emby.example/Videos/1/stream?api_key=admin-key&customAuth=prefix-upstream-access-token-suffix&custom=public&custom=upstream-password&MediaSourceId=ms-1&PlaySessionId=ps-1&Static=true&sign=temporary-signature&expires=1900000000")
	if err != nil {
		t.Fatal(err)
	}

	stripped := transport.StripClientUnsafeQuery(original, accessToken, password)
	if stripped == nil {
		t.Fatal("StripClientUnsafeQuery returned nil for a non-nil URL")
	}
	if stripped.User != nil {
		t.Errorf("userinfo was retained in client URL: %q", stripped.User)
	}
	query := stripped.Query()
	for _, key := range []string{"api_key", "customAuth"} {
		if _, exists := query[key]; exists {
			t.Errorf("unsafe query parameter %q was retained: %q", key, stripped.String())
		}
	}
	if got := query["custom"]; len(got) != 1 || got[0] != "public" {
		t.Errorf("token-valued entry was not removed while preserving the safe value: %q", got)
	}
	for key, want := range map[string]string{
		"MediaSourceId": "ms-1",
		"PlaySessionId": "ps-1",
		"Static":        "true",
		"sign":          "temporary-signature",
		"expires":       "1900000000",
	} {
		if got := query.Get(key); got != want {
			t.Errorf("query parameter %q = %q, want %q", key, got, want)
		}
	}
	for _, secret := range []string{accessToken, password, "admin-key", "user:pass"} {
		if strings.Contains(stripped.String(), secret) {
			t.Errorf("client URL still contains credential %q: %q", secret, stripped.String())
		}
	}
	if original.User == nil || original.Query().Get("api_key") != "admin-key" {
		t.Error("StripClientUnsafeQuery modified the original URL")
	}
}

func TestAssessOriginDirectHandoffRequiresUnauthenticatedProbe(t *testing.T) {
	origin, err := url.Parse("https://emby.example")
	if err != nil {
		t.Fatal(err)
	}
	target, err := url.Parse("https://emby.example/Videos/id/stream?Static=true&MediaSourceId=x")
	if err != nil {
		t.Fatal(err)
	}

	got := transport.AssessOriginDirectHandoff(origin, target, "known-access-token", "known-password", nil)
	if !got.NeedsUnauthProbe {
		t.Errorf("unsigned same-origin stream did not require an unauthenticated probe: %+v", got)
	}
	if got.Safe {
		t.Errorf("unsigned same-origin stream was marked safe without a probe: %+v", got)
	}
	if got.ContainsLongTermCred {
		t.Errorf("credential-free stream was classified as containing a long-term credential: %+v", got)
	}
}

func TestAssessOriginDirectHandoffRejectsAccessTokenRemainingAfterStrip(t *testing.T) {
	origin, err := url.Parse("https://emby.example")
	if err != nil {
		t.Fatal(err)
	}
	target, err := url.Parse("https://emby.example/Videos/id/stream?Static=true&AccessToken=unrecognized-upstream-token")
	if err != nil {
		t.Fatal(err)
	}

	stripped := transport.StripClientUnsafeQuery(target, "known-access-token", "known-password")
	if got := stripped.Query().Get("AccessToken"); got != "unrecognized-upstream-token" {
		t.Fatalf("test setup expected AccessToken to remain after stripping, got %q", got)
	}
	assessment := transport.AssessOriginDirectHandoff(origin, stripped, "known-access-token", "known-password", nil)
	if !assessment.ContainsLongTermCred {
		t.Errorf("remaining AccessToken was not classified as a long-term credential: %+v", assessment)
	}
	if assessment.Safe {
		t.Errorf("URL containing AccessToken was marked safe for a client redirect: %+v", assessment)
	}
}

func TestInferURLExpiryUnixExpires(t *testing.T) {
	want := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	target, err := url.Parse("https://cdn.example/video?expires=" + strconv.FormatInt(want.Unix(), 10))
	if err != nil {
		t.Fatal(err)
	}

	got := transport.InferURLExpiry(target)
	if got == nil {
		t.Fatal("InferURLExpiry did not recognize the unix expires parameter")
	}
	if !got.Equal(want) {
		t.Errorf("InferURLExpiry = %s, want %s", got, want)
	}
}

func TestRequiresExtraAuthHeadersBlocksOriginRedirect(t *testing.T) {
	extraHeaders := http.Header{}
	extraHeaders.Set("X-Emby-Token", "session-secret")
	if requires, _ := transport.RequiresExtraAuthHeaders(extraHeaders); !requires {
		t.Fatal("RequiresExtraAuthHeaders did not require an auth-header relay")
	}

	origin, err := url.Parse("https://emby.example")
	if err != nil {
		t.Fatal(err)
	}
	target, err := url.Parse("https://emby.example/Videos/id/stream?Static=true&MediaSourceId=x")
	if err != nil {
		t.Fatal(err)
	}
	assessment := transport.AssessOriginDirectHandoff(origin, target, "known-access-token", "known-password", extraHeaders)
	if assessment.Safe || !assessment.RequiresAuthHeader || assessment.NeedsUnauthProbe {
		t.Errorf("origin redirect was not blocked for its required auth header: %+v", assessment)
	}
}
