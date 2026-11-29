package scheduler

import (
	"errors"
	"fmt"
	"sort"

	"relay/internal/storage"
)

const (
	ModeAuto      = "auto"
	ModeSelect    = "select"
	ModeFallback  = "fallback"
	ModeQuality   = "quality"
	ModeLatency   = "latency"
	ModeBandwidth = "bandwidth"
)

var ErrNoEligibleSource = errors.New("no eligible playback source available")

type Candidate struct {
	Authorized             storage.AuthorizedUpstream
	UpstreamItemID         string
	DeviceAuth             *storage.DeviceAuthorization
	ActiveUpstreamSessions int
	ActiveAccountSessions  int
	Bitrate                int64
	Height                 int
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
}

// Select evaluates all candidates enforcing hard authorization, device, health, and quota constraints,
// then ranks eligible sources according to policy and returns an explainable Decision.
func Select(policy Policy, candidates []Candidate) (Decision, error) {
	mode := policy.Mode
	if mode == "" {
		mode = ModeAuto
	}
	decision := Decision{
		Mode:        mode,
		Evaluations: make([]Evaluation, 0, len(candidates)),
	}

	type scoredCandidate struct {
		cand  Candidate
		score float64
		eval  Evaluation
	}
	eligible := make([]scoredCandidate, 0, len(candidates))

	for _, c := range candidates {
		ev := Evaluation{
			UpstreamID:   c.Authorized.Upstream.ID,
			UpstreamName: c.Authorized.Upstream.Name,
			AccountID:    c.Authorized.Account.ID,
		}

		// Hard constraints (never overridable by score):
		switch {
		case !c.Authorized.Permission.Enabled || !c.Authorized.Permission.CanPlayback:
			ev.ExcludedReason = "user lacks playback permission on upstream"
		case policy.RequireDownload && !c.Authorized.Permission.CanDownload:
			ev.ExcludedReason = "user lacks download permission on upstream"
		case !c.Authorized.Upstream.Enabled:
			ev.ExcludedReason = "upstream is disabled"
		case !c.Authorized.Account.Enabled || c.Authorized.Account.Status == "disabled":
			ev.ExcludedReason = "upstream account is disabled"
		case c.Authorized.Account.Status == "auth_failed" || c.Authorized.Account.Status == "token_expired":
			ev.ExcludedReason = fmt.Sprintf("upstream account auth status: %s", c.Authorized.Account.Status)
		case c.DeviceAuth != nil && (c.DeviceAuth.Status == "unauthorized" || c.DeviceAuth.Status == "revoked"):
			ev.ExcludedReason = fmt.Sprintf("device authorization status: %s", c.DeviceAuth.Status)
		case c.Authorized.Health.Status == "offline":
			ev.ExcludedReason = "upstream health status is offline"
		case c.Authorized.Upstream.MaxPlaybackSessions > 0 && c.ActiveUpstreamSessions >= c.Authorized.Upstream.MaxPlaybackSessions:
			ev.ExcludedReason = fmt.Sprintf("upstream playback quota full (%d/%d)", c.ActiveUpstreamSessions, c.Authorized.Upstream.MaxPlaybackSessions)
		case c.Authorized.Account.MaxPlaybackSessions > 0 && c.ActiveAccountSessions >= c.Authorized.Account.MaxPlaybackSessions:
			ev.ExcludedReason = fmt.Sprintf("upstream account playback quota full (%d/%d)", c.ActiveAccountSessions, c.Authorized.Account.MaxPlaybackSessions)
		case mode == ModeSelect && policy.SelectedUpstreamID != "" && c.Authorized.Upstream.ID != policy.SelectedUpstreamID:
			ev.ExcludedReason = "not selected by manual select policy"
		default:
			ev.Eligible = true
			score, breakdown := computeScore(mode, c)
			ev.Score = score
			ev.Breakdown = breakdown
			eligible = append(eligible, scoredCandidate{cand: c, score: score, eval: ev})
		}
		decision.Evaluations = append(decision.Evaluations, ev)
	}

	if len(eligible) == 0 {
		decision.Reason = "all candidates excluded by hard constraints"
		return decision, ErrNoEligibleSource
	}

	sort.SliceStable(eligible, func(i, j int) bool {
		if eligible[i].score != eligible[j].score {
			return eligible[i].score > eligible[j].score
		}
		return eligible[i].cand.Authorized.Upstream.Priority < eligible[j].cand.Authorized.Upstream.Priority
	})

	chosen := eligible[0].cand
	decision.Selected = &chosen
	decision.Reason = fmt.Sprintf("selected %s (mode=%s, score=%.2f, priority=%d, latency=%dms)",
		chosen.Authorized.Upstream.Name, mode, eligible[0].score, chosen.Authorized.Upstream.Priority, chosen.Authorized.Health.LatencyMS)
	return decision, nil
}

func computeScore(mode string, c Candidate) (float64, map[string]float64) {
	// Normalize priority (lower number = higher priority)
	prioScore := float64(1000-c.Authorized.Upstream.Priority) / 10.0
	if prioScore < 0 {
		prioScore = 0
	}

	// Latency score (lower ms = higher score)
	latMS := c.Authorized.Health.LatencyMS
	if latMS <= 0 {
		latMS = 100
	}
	latScore := 100.0 / (1.0 + float64(latMS)/100.0)

	// Remaining quota headroom score
	quotaScore := 50.0
	if c.Authorized.Account.MaxPlaybackSessions > 0 {
		rem := c.Authorized.Account.MaxPlaybackSessions - c.ActiveAccountSessions
		quotaScore = 100.0 * float64(rem) / float64(c.Authorized.Account.MaxPlaybackSessions)
	}

	// Health bonus
	healthScore := 60.0
	switch c.Authorized.Health.Status {
	case "online":
		healthScore = 100.0
	case "degraded":
		healthScore = 30.0
	}

	// Quality score from resolution/bitrate (neutral 50.0 when resolution has not been probed yet
	// so unprobed upstreams are not penalized against probed 1080p upstreams).
	qualScore := 50.0
	if c.Height > 0 {
		qualScore = float64(c.Height) / 21.6 // 2160p -> 100
		if qualScore > 100 {
			qualScore = 100
		}
	}

	// Transport efficiency bonus: prefer verified authorized direct/CDN redirect sources to save
	// gateway bandwidth without ever overriding hard authorization, health, quota, or explicit priority.
	transportScoreAuto := 0.0
	transportScoreBW := 0.0
	if c.DirectRedirectEligible {
		switch c.DirectRedirectStatus {
		case "supported":
			transportScoreAuto = 25.0
			transportScoreBW = 120.0
		case "conditional":
			transportScoreAuto = 8.0
			transportScoreBW = 40.0
		}
	}

	var total float64
	var appliedTransport float64
	switch mode {
	case ModeFallback:
		total = prioScore*10 + healthScore
	case ModeLatency:
		total = latScore*5 + healthScore*2 + prioScore
	case ModeQuality:
		total = qualScore*5 + healthScore*2 + prioScore
	case ModeBandwidth:
		appliedTransport = transportScoreBW
		total = quotaScore*4 + latScore*2 + healthScore + transportScoreBW
	default: // auto / select
		appliedTransport = transportScoreAuto
		total = prioScore*2 + healthScore*2 + latScore*1.5 + quotaScore*1.5 + qualScore + transportScoreAuto
	}

	return total, map[string]float64{
		"priority":  prioScore,
		"health":    healthScore,
		"latency":   latScore,
		"quota":     quotaScore,
		"quality":   qualScore,
		"transport": appliedTransport,
	}
}
