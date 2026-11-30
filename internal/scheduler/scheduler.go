package scheduler

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"relay/internal/config"
	"relay/internal/storage"
)

const (
	// Primary scheduling modes.
	ModeBalanced     = "balanced"
	ModeQualityFirst = "quality_first"
	ModeSpeedFirst   = "speed_first"
	ModePrimaryFirst = "primary_first"

	// Backward-compatible mode aliases and legacy modes.
	ModeAuto      = "auto"      // aliases to ModeBalanced
	ModeQuality   = "quality"   // aliases to ModeQualityFirst
	ModeLatency   = "latency"   // aliases to ModeSpeedFirst
	ModeSelect    = "select"
	ModeFallback  = "fallback"
	ModeBandwidth = "bandwidth"
)

const primaryFirstBonus = 25.0

var ErrNoEligibleSource = errors.New("no eligible playback source available")

// NormalizeMode maps mode aliases and whitespace/case variants onto canonical scheduling modes.
func NormalizeMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", ModeAuto, ModeBalanced:
		return ModeBalanced
	case ModeQuality, ModeQualityFirst:
		return ModeQualityFirst
	case ModeLatency, ModeSpeedFirst:
		return ModeSpeedFirst
	case ModePrimaryFirst:
		return ModePrimaryFirst
	case ModeSelect:
		return ModeSelect
	case ModeFallback:
		return ModeFallback
	case ModeBandwidth:
		return ModeBandwidth
	default:
		return ModeBalanced
	}
}

// DefaultWeights returns the default 5-factor balanced weights (sum=100).
func DefaultWeights() config.SchedulerWeights {
	return config.SchedulerWeights{
		Quality:       30,
		Compatibility: 25,
		Latency:       15,
		Stability:     20,
		Bandwidth:     10,
	}
}

type Candidate struct {
	Authorized             storage.AuthorizedUpstream
	UpstreamItemID         string
	DeviceAuth             *storage.DeviceAuthorization
	ActiveUpstreamSessions int
	ActiveAccountSessions  int
	Bitrate                int64
	Height                 int
	Width                  int
	Container              string
	VideoCodec             string
	HDRFormat              string
	AudioCodec             string
	AudioTracks            int
	SubtitleCount          int
	SupportsDirectPlay     *bool  // nil = unknown (do not falsely penalize), false = no direct play
	Incompatible           bool   // true -> hard-exclude if client cannot play & no legal compat path
	APILatencyMS           *int64 // nil = unknown
	TTFBMS                 *int64 // nil = unknown; media connection TTFB distinct from API latency
	PlaybackSuccessCount   int
	PlaybackFailureCount   int
	DirectRedirectEligible bool
	DirectRedirectStatus   string // supported | conditional | unsupported | unknown | failed
}

type Evaluation struct {
	UpstreamID     string             `json:"upstream_id"`
	UpstreamName   string             `json:"upstream_name"`
	AccountID      string             `json:"account_id"`
	Eligible       bool               `json:"eligible"`
	ExcludedReason string             `json:"excluded_reason,omitempty"`
	Score          float64            `json:"score"`
	Breakdown      map[string]float64 `json:"breakdown,omitempty"`
}

type Decision struct {
	Mode        string       `json:"mode"`
	Selected    *Candidate   `json:"-"`
	Reason      string       `json:"reason"`
	Evaluations []Evaluation `json:"evaluations"`
}

type Policy struct {
	Mode               string
	SelectedUpstreamID string
	RequireDownload    bool
	Weights            config.SchedulerWeights
}

// Select evaluates all candidates enforcing hard authorization, role, device, health, compatibility,
// and quota constraints, then ranks eligible sources according to policy and returns an explainable Decision.
func Select(policy Policy, candidates []Candidate) (Decision, error) {
	mode := NormalizeMode(policy.Mode)
	decision := Decision{
		Mode:        mode,
		Evaluations: make([]Evaluation, 0, len(candidates)),
	}

	type scoredCandidate struct {
		cand          Candidate
		score         float64
		eval          Evaluation
		latencyMS     int64
		latencySource string
	}
	eligible := make([]scoredCandidate, 0, len(candidates))

	for _, c := range candidates {
		ev := Evaluation{
			UpstreamID:   c.Authorized.Upstream.ID,
			UpstreamName: c.Authorized.Upstream.Name,
			AccountID:    c.Authorized.Account.ID,
		}

		// Hard exclusion constraints (never overridable by score):
		switch {
		case !c.Authorized.Permission.Enabled || !c.Authorized.Permission.CanPlayback:
			ev.ExcludedReason = "user lacks playback permission on upstream"
		case policy.RequireDownload && !c.Authorized.Permission.CanDownload:
			ev.ExcludedReason = "user lacks download permission on upstream"
		case !c.Authorized.Upstream.Enabled:
			ev.ExcludedReason = "upstream is disabled"
		case !c.Authorized.Upstream.PlaybackEnabled:
			ev.ExcludedReason = "upstream playback role is disabled"
		case !c.Authorized.Account.Enabled || c.Authorized.Account.Status == "disabled":
			ev.ExcludedReason = "upstream account is disabled"
		case c.Authorized.Account.Status == "auth_failed" || c.Authorized.Account.Status == "token_expired":
			ev.ExcludedReason = fmt.Sprintf("upstream account auth status: %s", c.Authorized.Account.Status)
		case c.DeviceAuth != nil && (c.DeviceAuth.Status == "unauthorized" || c.DeviceAuth.Status == "revoked"):
			ev.ExcludedReason = fmt.Sprintf("device authorization status: %s", c.DeviceAuth.Status)
		case c.Authorized.Health.Status == "offline":
			ev.ExcludedReason = "upstream health status is offline"
		case c.Incompatible:
			ev.ExcludedReason = "media source is incompatible with client playback capabilities"
		case c.Authorized.Upstream.MaxPlaybackSessions > 0 && c.ActiveUpstreamSessions >= c.Authorized.Upstream.MaxPlaybackSessions:
			ev.ExcludedReason = fmt.Sprintf("upstream playback quota full (%d/%d)", c.ActiveUpstreamSessions, c.Authorized.Upstream.MaxPlaybackSessions)
		case c.Authorized.Account.MaxPlaybackSessions > 0 && c.ActiveAccountSessions >= c.Authorized.Account.MaxPlaybackSessions:
			ev.ExcludedReason = fmt.Sprintf("upstream account playback quota full (%d/%d)", c.ActiveAccountSessions, c.Authorized.Account.MaxPlaybackSessions)
		case mode == ModeSelect && policy.SelectedUpstreamID != "" && c.Authorized.Upstream.ID != policy.SelectedUpstreamID:
			ev.ExcludedReason = "not selected by manual select policy"
		default:
			ev.Eligible = true
			score, breakdown, latMS, latSrc := computeScore(mode, policy.Weights, c)
			ev.Score = score
			ev.Breakdown = breakdown
			eligible = append(eligible, scoredCandidate{
				cand:          c,
				score:         score,
				eval:          ev,
				latencyMS:     latMS,
				latencySource: latSrc,
			})
		}
		decision.Evaluations = append(decision.Evaluations, ev)
	}

	if len(eligible) == 0 {
		if len(candidates) == 0 {
			decision.Reason = "no candidate playback sources available"
		} else {
			decision.Reason = "all candidates excluded by hard constraints"
		}
		return decision, ErrNoEligibleSource
	}

	sort.SliceStable(eligible, func(i, j int) bool {
		if eligible[i].score != eligible[j].score {
			return eligible[i].score > eligible[j].score
		}
		return eligible[i].cand.Authorized.Upstream.Priority < eligible[j].cand.Authorized.Upstream.Priority
	})

	winner := eligible[0]
	chosen := winner.cand
	decision.Selected = &chosen
	latDisplay := "unknown"
	if winner.latencyMS > 0 {
		latDisplay = fmt.Sprintf("%dms", winner.latencyMS)
	}
	decision.Reason = fmt.Sprintf(
		"selected %s (mode=%s, score=%.2f, quality=%.1f, compat=%.1f, latency=%.1f[%s], latency_source=%s, stability=%.1f, bandwidth=%.1f, primary_bonus=%.1f)",
		chosen.Authorized.Upstream.Name,
		mode,
		winner.score,
		winner.eval.Breakdown["quality"],
		winner.eval.Breakdown["compatibility"],
		winner.eval.Breakdown["latency"],
		latDisplay,
		winner.latencySource,
		winner.eval.Breakdown["stability"],
		winner.eval.Breakdown["bandwidth"],
		winner.eval.Breakdown["primary_bonus"],
	)
	return decision, nil
}

func computeScore(mode string, policyWeights config.SchedulerWeights, c Candidate) (float64, map[string]float64, int64, string) {
	qualScore := computeQualityScore(c)
	compatScore := computeCompatibilityScore(c)
	latScore, latMS, latSrc := computeLatencyScore(c)
	stabScore := computeStabilityScore(c)
	bwScore := computeBandwidthScore(c)

	weights := weightsForMode(mode, policyWeights)
	weighted := (qualScore*weights.Quality +
		compatScore*weights.Compatibility +
		latScore*weights.Latency +
		stabScore*weights.Stability +
		bwScore*weights.Bandwidth) / 100.0

	primaryBonus := 0.0
	if mode == ModePrimaryFirst && c.Authorized.Upstream.PrimaryCatalog {
		primaryBonus = primaryFirstBonus
	}

	total := weighted + primaryBonus
	if mode == ModeFallback {
		prioScore := clamp(float64(1000-c.Authorized.Upstream.Priority)/10.0, 0, 100)
		total = prioScore*10.0 + weighted
	}

	breakdown := map[string]float64{
		"quality":       qualScore,
		"compatibility": compatScore,
		"latency":       latScore,
		"stability":     stabScore,
		"bandwidth":     bwScore,
		"primary_bonus": primaryBonus,
	}
	return total, breakdown, latMS, latSrc
}

func weightsForMode(mode string, policyWeights config.SchedulerWeights) config.SchedulerWeights {
	switch mode {
	case ModeQualityFirst:
		return normalizeWeights(config.SchedulerWeights{
			Quality:       55,
			Compatibility: 20,
			Latency:       5,
			Stability:     15,
			Bandwidth:     5,
		})
	case ModeSpeedFirst:
		return normalizeWeights(config.SchedulerWeights{
			Quality:       5,
			Compatibility: 15,
			Latency:       40,
			Stability:     20,
			Bandwidth:     20,
		})
	case ModeBandwidth:
		return normalizeWeights(config.SchedulerWeights{
			Quality:       5,
			Compatibility: 10,
			Latency:       20,
			Stability:     15,
			Bandwidth:     50,
		})
	case ModeFallback:
		return normalizeWeights(config.SchedulerWeights{
			Quality:       10,
			Compatibility: 15,
			Latency:       15,
			Stability:     50,
			Bandwidth:     10,
		})
	default: // ModeBalanced, ModePrimaryFirst, ModeSelect
		return normalizeWeights(policyWeights)
	}
}

func normalizeWeights(w config.SchedulerWeights) config.SchedulerWeights {
	q := sanitizeWeight(w.Quality)
	c := sanitizeWeight(w.Compatibility)
	l := sanitizeWeight(w.Latency)
	s := sanitizeWeight(w.Stability)
	b := sanitizeWeight(w.Bandwidth)

	sum := q + c + l + s + b
	if sum <= 0 {
		return DefaultWeights()
	}
	scale := 100.0 / sum
	return config.SchedulerWeights{
		Quality:       q * scale,
		Compatibility: c * scale,
		Latency:       l * scale,
		Stability:     s * scale,
		Bandwidth:     b * scale,
	}
}

func sanitizeWeight(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return v
}

func computeQualityScore(c Candidate) float64 {
	// Never treat unknown media specs as 0 or 100; return neutral 50.0.
	if c.Height <= 0 && c.Width <= 0 && c.Bitrate <= 0 {
		return 50.0
	}

	var score float64
	switch {
	case c.Height >= 4000 || c.Width >= 7000:
		score = 96.0 // 8K
	case c.Height >= 2000 || c.Width >= 3600:
		score = 82.0 // 4K (including scope aspect ratios such as 3840x1600)
	case c.Height >= 1400 || c.Width >= 2400:
		score = 70.0 // 1440p
	case c.Height >= 1000 || c.Width >= 1800:
		score = 58.0 // 1080p (including scope aspect ratios such as 1920x800)
	case c.Height >= 700 || c.Width >= 1200:
		score = 42.0 // 720p
	case c.Height > 0 || c.Width > 0:
		score = 28.0 // SD
	default:
		// Bitrate known without video dimensions: keep neutral base rather than falsely treating as SD.
		score = 50.0
	}

	// HDR format bonus.
	hdr := strings.ToLower(strings.TrimSpace(c.HDRFormat))
	switch {
	case strings.Contains(hdr, "dolby") || strings.Contains(hdr, "dovi") || hdr == "dv" || strings.Contains(hdr, "dvhe") || strings.Contains(hdr, "dvh1"):
		score += 10.0
	case strings.Contains(hdr, "hdr10+") || strings.Contains(hdr, "hdr10plus") || strings.Contains(hdr, "hdr10 plus"):
		score += 8.0
	case strings.Contains(hdr, "hdr") || strings.Contains(hdr, "hlg") || strings.Contains(hdr, "pq") || strings.Contains(hdr, "smpte2084"):
		score += 6.0
	}

	// Video codec bonus.
	vc := strings.ToLower(strings.TrimSpace(c.VideoCodec))
	switch {
	case strings.Contains(vc, "av1") || strings.Contains(vc, "av01"):
		score += 5.0
	case strings.Contains(vc, "hevc") || strings.Contains(vc, "h265") || strings.Contains(vc, "h.265") || strings.Contains(vc, "x265") || strings.Contains(vc, "hvc1") || strings.Contains(vc, "hev1"):
		score += 4.0
	case strings.Contains(vc, "h264") || strings.Contains(vc, "h.264") || strings.Contains(vc, "avc") || strings.Contains(vc, "x264"):
		score += 2.0
	}

	// Bitrate bonus (up to +5.0, reaching full bonus at 50 Mbps).
	if c.Bitrate > 0 {
		mbps := float64(c.Bitrate) / 1_000_000.0
		score += clamp(mbps/10.0, 0, 5.0)
	}

	return clamp(score, 0, 100)
}

func computeCompatibilityScore(c Candidate) float64 {
	var score float64
	verifiedDirectPlay := false
	switch {
	case c.SupportsDirectPlay == nil:
		score = 70.0 // unknown: do not falsely penalize as DirectStream-only
	case *c.SupportsDirectPlay:
		score = 100.0
		verifiedDirectPlay = true
	default:
		score = 55.0 // DirectStream / remux only
	}

	container := strings.ToLower(strings.TrimSpace(c.Container))
	if verifiedDirectPlay {
		// Verified DirectPlay already matches client capability; only nudge down exotic disc/legacy containers.
		switch container {
		case "iso", "bdmv", "rmvb", "wmv":
			score -= 2.0
		}
		return clamp(score, 0, 100)
	}

	// Slight video codec compatibility adjustment when DirectPlay is unknown or false.
	vc := strings.ToLower(strings.TrimSpace(c.VideoCodec))
	switch {
	case strings.Contains(vc, "h264") || strings.Contains(vc, "h.264") || strings.Contains(vc, "avc") || strings.Contains(vc, "x264"):
		score += 4.0
	case strings.Contains(vc, "hevc") || strings.Contains(vc, "h265") || strings.Contains(vc, "h.265") || strings.Contains(vc, "x265"):
		score += 2.0
	case strings.Contains(vc, "vp9"):
		score += 1.0
	case strings.Contains(vc, "av1") || strings.Contains(vc, "av01"):
		score -= 3.0
	case strings.Contains(vc, "vc1") || strings.Contains(vc, "mpeg2") || strings.Contains(vc, "wmv") || strings.Contains(vc, "msmpeg4") || strings.Contains(vc, "divx") || strings.Contains(vc, "xvid"):
		score -= 5.0
	}

	// Slight audio codec compatibility adjustment.
	ac := strings.ToLower(strings.TrimSpace(c.AudioCodec))
	switch {
	case strings.Contains(ac, "aac") || strings.Contains(ac, "mp3") || strings.Contains(ac, "opus") || strings.Contains(ac, "eac3") || strings.Contains(ac, "ac3") || strings.Contains(ac, "flac"):
		score += 2.0
	case strings.Contains(ac, "truehd") || strings.Contains(ac, "dts") || strings.Contains(ac, "dca") || strings.Contains(ac, "mlp") || strings.Contains(ac, "pcm"):
		score -= 2.0
	}

	// Slight container compatibility adjustment.
	switch container {
	case "mp4", "m4v", "mov", "mkv", "matroska", "webm":
		score += 2.0
	case "avi", "wmv", "ts", "m2ts", "mpegts", "flv", "rmvb", "iso", "bdmv":
		score -= 4.0
	}

	return clamp(score, 0, 100)
}

func computeLatencyScore(c Candidate) (float64, int64, string) {
	// Prefer measured media TTFB over API RTT. Never treat 0/missing latency as 0ms; unknown returns neutral 50.0.
	if c.TTFBMS != nil && *c.TTFBMS > 0 {
		ms := *c.TTFBMS
		return clamp(100.0/(1.0+float64(ms)/300.0), 0, 100), ms, "media_ttfb"
	}
	if c.Authorized.Health.MediaTTFBMS > 0 {
		ms := int64(c.Authorized.Health.MediaTTFBMS)
		return clamp(100.0/(1.0+float64(ms)/300.0), 0, 100), ms, "health_media_ttfb"
	}

	// Dampen API-only latency toward neutral 50.0 so API RTT is never blindly equated with media transfer speed.
	const apiConfidence = 0.55
	if c.APILatencyMS != nil && *c.APILatencyMS > 0 {
		ms := *c.APILatencyMS
		raw := 100.0 / (1.0 + float64(ms)/300.0)
		return clamp(50.0+apiConfidence*(raw-50.0), 0, 100), ms, "api_latency"
	}
	if c.Authorized.Health.APILatencyMS > 0 {
		ms := int64(c.Authorized.Health.APILatencyMS)
		raw := 100.0 / (1.0 + float64(ms)/300.0)
		return clamp(50.0+apiConfidence*(raw-50.0), 0, 100), ms, "health_api_latency"
	}
	if c.Authorized.Health.LatencyMS > 0 {
		ms := int64(c.Authorized.Health.LatencyMS)
		raw := 100.0 / (1.0 + float64(ms)/300.0)
		return clamp(50.0+apiConfidence*(raw-50.0), 0, 100), ms, "health_latency"
	}
	return 50.0, 0, "unknown"
}

func computeStabilityScore(c Candidate) float64 {
	base := 55.0
	switch strings.ToLower(strings.TrimSpace(c.Authorized.Health.Status)) {
	case "online":
		base = 85.0
	case "degraded":
		base = 30.0
	case "unknown", "":
		base = 55.0
	default:
		base = 45.0
	}

	if c.Authorized.Health.ConsecutiveFailures > 0 {
		penalty := math.Min(45.0, float64(c.Authorized.Health.ConsecutiveFailures)*10.0)
		base = clamp(base-penalty, 0, 100)
	}

	succ := c.PlaybackSuccessCount
	fail := c.PlaybackFailureCount
	if succ <= 0 && fail <= 0 {
		succ = c.Authorized.Health.PlaybackSuccessCount
		fail = c.Authorized.Health.PlaybackFailureCount
	}
	if succ < 0 {
		succ = 0
	}
	if fail < 0 {
		fail = 0
	}
	if total := succ + fail; total > 0 {
		successScore := 100.0 * float64(succ) / float64(total)
		weight := 0.55 * float64(total) / (float64(total) + 2.0)
		base = base*(1.0-weight) + successScore*weight
	}

	return clamp(base, 0, 100)
}

func computeBandwidthScore(c Candidate) float64 {
	if c.DirectRedirectEligible {
		switch strings.ToLower(strings.TrimSpace(c.DirectRedirectStatus)) {
		case "supported":
			return 95.0
		case "conditional":
			return 78.0
		}
	}

	// Proxy path starts at neutral 55.0; unknown bandwidth is never treated as infinite.
	score := 55.0

	// Session quota headroom adjustment in [-10, +10] when limits are configured.
	hasQuota := false
	minRemRatio := 1.0
	if c.Authorized.Upstream.MaxPlaybackSessions > 0 {
		rem := c.Authorized.Upstream.MaxPlaybackSessions - c.ActiveUpstreamSessions
		if rem < 0 {
			rem = 0
		}
		minRemRatio = float64(rem) / float64(c.Authorized.Upstream.MaxPlaybackSessions)
		hasQuota = true
	}
	if c.Authorized.Account.MaxPlaybackSessions > 0 {
		rem := c.Authorized.Account.MaxPlaybackSessions - c.ActiveAccountSessions
		if rem < 0 {
			rem = 0
		}
		r := float64(rem) / float64(c.Authorized.Account.MaxPlaybackSessions)
		if !hasQuota || r < minRemRatio {
			minRemRatio = r
		}
		hasQuota = true
	}
	if hasQuota {
		score += (minRemRatio - 0.5) * 20.0
	}

	// Bitrate vs known BandwidthLimitBPS (bits/sec) when >0.
	limitBPS := effectiveBandwidthLimitBPS(c)
	if limitBPS > 0 && c.Bitrate > 0 {
		util := float64(c.Bitrate) / float64(limitBPS)
		switch {
		case util <= 0.5:
			score += 15.0
		case util <= 0.8:
			score += 15.0 - ((util-0.5)/0.3)*10.0
		case util <= 1.0:
			score += 5.0 - ((util-0.8)/0.2)*15.0
		default:
			score -= 10.0 + math.Min(35.0, (util-1.0)*25.0)
		}
	}

	return clamp(score, 0, 100)
}

func effectiveBandwidthLimitBPS(c Candidate) int64 {
	u := c.Authorized.Upstream.BandwidthLimitBPS
	a := c.Authorized.Account.BandwidthLimitBPS
	switch {
	case u > 0 && a > 0:
		if u < a {
			return u
		}
		return a
	case u > 0:
		return u
	case a > 0:
		return a
	default:
		return 0
	}
}

func clamp(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
