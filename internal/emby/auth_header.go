package emby

import (
	"net/http"
	"net/url"
	"strings"
)

// ClientAuth captures parsed Emby client identity and token fields from headers and query params.
type ClientAuth struct {
	Client        string
	Device        string
	DeviceID      string
	Version       string
	Token         string
	UserAgent     string
	HasAuthHeader bool
}

// ParseClientAuth extracts Emby authentication metadata from X-Emby-Authorization, Authorization,
// X-Emby-Token, X-MediaBrowser-Token, and query parameters (api_key, X-Emby-Token, etc.).
func ParseClientAuth(r *http.Request) ClientAuth {
	out := ClientAuth{
		UserAgent: strings.TrimSpace(r.UserAgent()),
	}

	// 1. Parse X-Emby-Authorization and Authorization headers (MediaBrowser / Emby schemes).
	for _, hdrName := range []string{"X-Emby-Authorization", "Authorization"} {
		val := strings.TrimSpace(r.Header.Get(hdrName))
		if val == "" {
			continue
		}
		if parseMediaBrowserHeader(val, &out) {
			out.HasAuthHeader = true
		}
	}

	// 2. Explicit token headers.
	if out.Token == "" {
		for _, hdrName := range []string{"X-Emby-Token", "X-MediaBrowser-Token"} {
			if tok := strings.TrimSpace(r.Header.Get(hdrName)); tok != "" {
				out.Token = tok
				break
			}
		}
	}

	// 3. Query string fallbacks (commonly used by Infuse, VidHub, HTML5 video tags, image loaders).
	q := r.URL.Query()
	if out.Token == "" {
		for _, key := range []string{"api_key", "X-Emby-Token", "x-emby-token", "ApiKey"} {
			if tok := strings.TrimSpace(q.Get(key)); tok != "" {
				out.Token = tok
				break
			}
		}
	}
	if out.Client == "" {
		out.Client = firstNonEmpty(q.Get("X-Emby-Client"), q.Get("x-emby-client"))
	}
	if out.Device == "" {
		out.Device = firstNonEmpty(q.Get("X-Emby-Device-Name"), q.Get("x-emby-device-name"))
	}
	if out.DeviceID == "" {
		out.DeviceID = firstNonEmpty(q.Get("X-Emby-Device-Id"), q.Get("x-emby-device-id"), q.Get("DeviceId"), q.Get("deviceId"))
	}
	if out.Version == "" {
		out.Version = firstNonEmpty(q.Get("X-Emby-Client-Version"), q.Get("x-emby-client-version"))
	}

	return out
}

func parseMediaBrowserHeader(raw string, dst *ClientAuth) bool {
	lower := strings.ToLower(raw)
	var rest string
	switch {
	case strings.HasPrefix(lower, "mediabrowser "):
		rest = strings.TrimSpace(raw[len("mediabrowser "):])
	case strings.HasPrefix(lower, "emby "):
		rest = strings.TrimSpace(raw[len("emby "):])
	case strings.EqualFold(raw, "mediabrowser") || strings.EqualFold(raw, "emby"):
		return true
	default:
		return false
	}

	// Split key=value pairs respecting double-quoted values containing commas or spaces.
	i := 0
	n := len(rest)
	for i < n {
		// Skip separators and whitespace.
		for i < n && (rest[i] == ' ' || rest[i] == '\t' || rest[i] == ',') {
			i++
		}
		if i >= n {
			break
		}
		keyStart := i
		for i < n && rest[i] != '=' && rest[i] != ',' {
			i++
		}
		key := strings.TrimSpace(rest[keyStart:i])
		if i >= n || rest[i] != '=' {
			if i < n && rest[i] == ',' {
				i++
			}
			continue
		}
		i++ // skip '='
		for i < n && (rest[i] == ' ' || rest[i] == '\t') {
			i++
		}
		var val string
		if i < n && rest[i] == '"' {
			i++ // opening quote
			var sb strings.Builder
			for i < n && rest[i] != '"' {
				if rest[i] == '\\' && i+1 < n {
					i++
				}
				sb.WriteByte(rest[i])
				i++
			}
			if i < n && rest[i] == '"' {
				i++ // closing quote
			}
			val = sb.String()
		} else {
			valStart := i
			for i < n && rest[i] != ',' {
				i++
			}
			val = strings.TrimSpace(rest[valStart:i])
		}
		// Clients occasionally URL-encode device names or tokens in headers.
		if decoded, err := url.QueryUnescape(val); err == nil && strings.Contains(val, "%") {
			val = decoded
		}

		switch strings.ToLower(key) {
		case "client":
			if dst.Client == "" {
				dst.Client = val
			}
		case "device":
			if dst.Device == "" {
				dst.Device = val
			}
		case "deviceid":
			if dst.DeviceID == "" {
				dst.DeviceID = val
			}
		case "version":
			if dst.Version == "" {
				dst.Version = val
			}
		case "token":
			if dst.Token == "" {
				dst.Token = val
			}
		}
	}
	return true
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
