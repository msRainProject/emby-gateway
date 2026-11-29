package auth

import (
	"sync"
	"time"
)

const (
	defaultRateLimitPerMin = 15
	rateLimitWindow        = time.Minute
	rateLimitPruneTrigger  = 4096
	rateLimitMaxKeys       = 16384
)

// RateLimiter enforces a thread-safe per-key sliding 1-minute rate limit
// with periodic pruning and bounded key cardinality.
type RateLimiter struct {
	mu        sync.Mutex
	limit     int
	window    time.Duration
	entries   map[string][]time.Time
	lastPrune time.Time
	nowFunc   func() time.Time
}

// NewRateLimiter creates a sliding 1-minute window rate limiter.
// Non-positive limitPerMin values fall back to 15 attempts per minute.
func NewRateLimiter(limitPerMin int) *RateLimiter {
	if limitPerMin <= 0 {
		limitPerMin = defaultRateLimitPerMin
	}
	now := time.Now
	return &RateLimiter{
		limit:     limitPerMin,
		window:    rateLimitWindow,
		entries:   make(map[string][]time.Time),
		lastPrune: now(),
		nowFunc:   now,
	}
}

// Allow reports whether key is allowed to make another attempt within the sliding 1-minute window.
func (r *RateLimiter) Allow(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.nowFunc()
	cutoff := now.Add(-r.window)

	if now.Sub(r.lastPrune) >= r.window || (len(r.entries) >= rateLimitPruneTrigger && now.Sub(r.lastPrune) >= 5*time.Second) {
		r.pruneLocked(cutoff)
		r.lastPrune = now
	}

	if _, exists := r.entries[key]; !exists && len(r.entries) >= rateLimitMaxKeys {
		r.pruneLocked(cutoff)
		r.lastPrune = now
		if len(r.entries) >= rateLimitMaxKeys {
			r.evictOldestLocked()
		}
	}

	active := trimExpired(r.entries[key], cutoff)
	if len(active) >= r.limit {
		r.entries[key] = active
		return false
	}

	active = append(active, now)
	r.entries[key] = active
	return true
}

// Reset clears the recorded window for key (e.g., after a successful login).
func (r *RateLimiter) Reset(key string) {
	r.mu.Lock()
	delete(r.entries, key)
	r.mu.Unlock()
}

func (r *RateLimiter) pruneLocked(cutoff time.Time) {
	for k, ts := range r.entries {
		active := trimExpired(ts, cutoff)
		if len(active) == 0 {
			delete(r.entries, k)
		} else {
			r.entries[k] = active
		}
	}
}

func (r *RateLimiter) evictOldestLocked() {
	var (
		oldestKey  string
		oldestTime time.Time
		found      bool
	)
	for k, ts := range r.entries {
		if len(ts) == 0 {
			delete(r.entries, k)
			return
		}
		lastSeen := ts[len(ts)-1]
		if !found || lastSeen.Before(oldestTime) {
			oldestKey = k
			oldestTime = lastSeen
			found = true
		}
	}
	if found {
		delete(r.entries, oldestKey)
	}
}

func trimExpired(ts []time.Time, cutoff time.Time) []time.Time {
	if len(ts) == 0 {
		return ts
	}
	keep := 0
	for _, t := range ts {
		if t.After(cutoff) {
			ts[keep] = t
			keep++
		}
	}
	clear(ts[keep:])
	return ts[:keep]
}
