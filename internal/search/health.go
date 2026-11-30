package search

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"relay/internal/upstream"
)

const (
	baseFailureCooldown       = 5 * time.Second
	maxFailureCooldown        = 60 * time.Second
	minRateLimitCooldown      = 2 * time.Second
	maxRateLimitCooldown      = 10 * time.Minute
	maxPerUpstreamConcurrency = 2
)

type upstreamHealthState struct {
	consecutiveFailures int
	cooldownUntil       time.Time
	rateLimitUntil      time.Time
	lastReason          string
	sem                 chan struct{}
}

// HealthTracker isolates unhealthy, slow, or rate-limited upstreams during federated search
// using per-upstream concurrency limits, short failure cooldowns with exponential backoff,
// and strict honoring of HTTP 429 Retry-After headers.
type HealthTracker struct {
	mu     sync.Mutex
	now    func() time.Time
	states map[string]*upstreamHealthState
}

// NewHealthTracker creates a new reactive per-upstream search health tracker.
func NewHealthTracker() *HealthTracker {
	return &HealthTracker{
		now:    time.Now,
		states: make(map[string]*upstreamHealthState),
	}
}

func (h *HealthTracker) stateLocked(upstreamID string) *upstreamHealthState {
	st, ok := h.states[upstreamID]
	if !ok {
		st = &upstreamHealthState{
			sem: make(chan struct{}, maxPerUpstreamConcurrency),
		}
		h.states[upstreamID] = st
	}
	return st
}

// Allow checks whether upstreamID is currently eligible for search queries.
// If in failure cooldown or explicit HTTP 429 Retry-After backoff, it returns false and a reason.
func (h *HealthTracker) Allow(upstreamID string) (bool, string) {
	if h == nil || upstreamID == "" {
		return true, ""
	}
	now := h.now()
	h.mu.Lock()
	defer h.mu.Unlock()

	st, ok := h.states[upstreamID]
	if !ok {
		return true, ""
	}
	if now.Before(st.rateLimitUntil) {
		rem := st.rateLimitUntil.Sub(now).Round(100 * time.Millisecond)
		if rem < 100*time.Millisecond {
			rem = 100 * time.Millisecond
		}
		return false, fmt.Sprintf("rate_limited (HTTP 429, Retry-After %s remaining)", rem)
	}
	if now.Before(st.cooldownUntil) {
		rem := st.cooldownUntil.Sub(now).Round(100 * time.Millisecond)
		if rem < 100*time.Millisecond {
			rem = 100 * time.Millisecond
		}
		return false, fmt.Sprintf("%s (cooldown %s remaining)", st.lastReason, rem)
	}
	return true, ""
}

// AcquireSlot limits concurrent search requests against a single upstream server and re-verifies
// cooldown/rate-limit eligibility right before dispatch.
func (h *HealthTracker) AcquireSlot(ctx context.Context, upstreamID string) (func(), string, error) {
	if h == nil || upstreamID == "" {
		return func() {}, "", nil
	}
	h.mu.Lock()
	sem := h.stateLocked(upstreamID).sem
	h.mu.Unlock()

	select {
	case sem <- struct{}{}:
		if ok, reason := h.Allow(upstreamID); !ok {
			<-sem
			return nil, reason, nil
		}
		return func() { <-sem }, "", nil
	case <-ctx.Done():
		return nil, "", ctx.Err()
	}
}

// RecordSuccess clears accumulated transient failure streak and cooldown for upstreamID,
// while strictly preserving any active explicit HTTP 429 Retry-After deadline set by a sibling leg.
func (h *HealthTracker) RecordSuccess(upstreamID string) {
	if h == nil || upstreamID == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if st, ok := h.states[upstreamID]; ok {
		st.consecutiveFailures = 0
		st.cooldownUntil = time.Time{}
		if !h.now().Before(st.rateLimitUntil) {
			st.rateLimitUntil = time.Time{}
			st.lastReason = ""
		}
	}
}

// RecordFailure updates per-upstream failure backoff or HTTP 429 Retry-After cooldown.
// Caller-initiated context cancellations never penalize upstream health.
func (h *HealthTracker) RecordFailure(upstreamID string, err error) {
	if h == nil || upstreamID == "" || err == nil {
		return
	}
	if errors.Is(err, context.Canceled) {
		return
	}

	now := h.now()
	h.mu.Lock()
	defer h.mu.Unlock()
	st := h.stateLocked(upstreamID)

	var ue *upstream.UpstreamError
	if errors.As(err, &ue) {
		switch ue.Category {
		case upstream.CategoryRateLimited:
			wait := ue.RetryAfter
			if wait < minRateLimitCooldown {
				wait = baseFailureCooldown
			}
			if wait > maxRateLimitCooldown {
				wait = maxRateLimitCooldown
			}
			until := now.Add(wait)
			if until.After(st.rateLimitUntil) {
				st.rateLimitUntil = until
			}
			st.consecutiveFailures++
			st.lastReason = "rate_limited (HTTP 429)"
			return
		case upstream.CategoryAuthFailed, upstream.CategoryDeviceUnauthorized, upstream.CategoryIPPolicyRejected:
			st.consecutiveFailures++
			st.cooldownUntil = now.Add(expBackoff(st.consecutiveFailures))
			st.lastReason = string(ue.Category)
			return
		case upstream.CategoryNotFound:
			return
		}
	}

	st.consecutiveFailures++
	if st.consecutiveFailures >= 2 {
		st.cooldownUntil = now.Add(expBackoff(st.consecutiveFailures - 1))
		if cat := upstream.CategoryOf(err); cat != "" {
			st.lastReason = string(cat)
		} else {
			st.lastReason = "upstream_unavailable"
		}
	}
}

// Reset clears cooldown and rate-limit state for upstreamID (or all upstreams when empty).
func (h *HealthTracker) Reset(upstreamID string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if upstreamID == "" {
		for _, st := range h.states {
			st.consecutiveFailures = 0
			st.cooldownUntil = time.Time{}
			st.rateLimitUntil = time.Time{}
			st.lastReason = ""
		}
		return
	}
	if st, ok := h.states[upstreamID]; ok {
		st.consecutiveFailures = 0
		st.cooldownUntil = time.Time{}
		st.rateLimitUntil = time.Time{}
		st.lastReason = ""
	}
}

func expBackoff(step int) time.Duration {
	if step <= 1 {
		return baseFailureCooldown
	}
	d := baseFailureCooldown
	for i := 1; i < step; i++ {
		d *= 2
		if d >= maxFailureCooldown {
			return maxFailureCooldown
		}
	}
	return d
}
