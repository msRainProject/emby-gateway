package transport

import (
	"net/url"
	"strings"
	"time"

	"relay/internal/storage"
)

const (
	// PolicyDirect asks Relay to 302/307 the player to a client-safe origin stream URL
	// when unauthenticated Range proof succeeds. Never put long-term tokens in Location.
	PolicyDirect = "direct"
	// PolicyRelay is the API/UI name for streaming Proxy Pass. Canonical storage value remains PolicyProxy.
	PolicyRelay = "relay"
)

// PlaybackDecision is the control-plane contract for Auto Direct.
// TargetURL is the only client-visible URL and MUST NOT contain long-term credentials.
// Sensitive fields (AccessToken, ExtraStreamHeaders, OpenResponse) stay off this struct.
type PlaybackDecision struct {
	Mode          string     `json:"mode"` // redirect | direct | relay
	TargetURL     string     `json:"target_url,omitempty"`
	Reason        string     `json:"reason"`
	UpstreamID    string     `json:"upstream_id,omitempty"`
	MediaSourceID string     `json:"media_source_id,omitempty"`
	PlaySessionID string     `json:"play_session_id,omitempty"`
	ExpiresAt     *time.Time `json:"expires_at,omitempty"`
}

// CanonicalPolicyMode maps UI aliases onto stored policy values.
// relay → proxy. Empty + allowInherit → inherit.
func CanonicalPolicyMode(raw string, allowInherit bool) (string, bool) {
	m := strings.ToLower(strings.TrimSpace(raw))
	if m == PolicyRelay {
		m = PolicyProxy
	}
	return NormalizePolicyMode(m, allowInherit)
}

// PlaybackModeFromRuntime maps observed session transport_mode onto the PlaybackDecision.Mode vocabulary.
func PlaybackModeFromRuntime(runtimeMode string) string {
	switch strings.ToLower(strings.TrimSpace(runtimeMode)) {
	case ModeCDNRedirect, "redirect":
		return "redirect"
	case ModeDirect:
		return "direct"
	default:
		return "relay"
	}
}

// ToPlaybackDecision projects a StreamDecision onto the shared contract. TargetURL is omitted
// when the decision is relay (OpenResponse / proxy pass) so clients never see origin URLs.
func (d *StreamDecision) ToPlaybackDecision(sess *storage.PlaybackSession) PlaybackDecision {
	out := PlaybackDecision{Mode: "relay", Reason: "no stream decision"}
	if d == nil {
		return out
	}
	out.Mode = PlaybackModeFromRuntime(d.Mode)
	out.Reason = strings.TrimSpace(d.Reason)
	if out.Reason == "" {
		out.Reason = strings.TrimSpace(d.FallbackReason)
	}
	if (out.Mode == "redirect" || out.Mode == "direct") && strings.TrimSpace(d.RedirectURL) != "" {
		out.TargetURL = strings.TrimSpace(d.RedirectURL)
		if parsed, err := url.Parse(d.RedirectURL); err == nil {
			out.ExpiresAt = InferURLExpiry(parsed)
		}
	}
	if sess != nil {
		out.UpstreamID = sess.UpstreamID
		out.MediaSourceID = sess.VirtualMediaSourceID
		out.PlaySessionID = sess.ID
	}
	return out
}
