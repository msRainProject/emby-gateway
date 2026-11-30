package quota

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"relay/internal/storage"
)

const (
	// ScopeLocalTracked identifies quota metrics derived strictly from Relay's
	// local tracking rather than upstream-reported Emby server state.
	ScopeLocalTracked = "local_tracked"

	defaultIdleTimeout         = 3 * time.Minute
	defaultReservedIdleTimeout = 45 * time.Second
	defaultOnlineWindow        = 5 * time.Minute
	defaultReaperInterval      = 30 * time.Second
)

// ConnTracker reports live streaming HTTP connections tracked by the data-plane proxy.
type ConnTracker interface {
	SessionHTTPConns(sessionID string) int64
	TotalHTTPConns() int64
}

// LeaseProvider reports playback session IDs that currently hold active stream leases.
type LeaseProvider interface {
	ActiveLeasedSessionIDs() []string
}

// Summary describes locally tracked device, playback session, and HTTP connection counts.
type Summary struct {
	Scope                  string `json:"scope"`
	RegisteredDevices      int    `json:"registered_devices"`
	OnlineDevices          int    `json:"online_devices"`
	ActivePlaybackSessions int    `json:"active_playback_sessions"`
	ActiveHTTPConnections  int64  `json:"active_http_connections"`
}

// Manager coordinates atomic SQLite playback quota reservations, heartbeats,
// boot recovery, idle session reaping, and local-tracked quota summaries.
type Manager struct {
	store        *storage.Store
	conns        ConnTracker
	idleTimeout  time.Duration
	onlineWindow time.Duration

	mu            sync.RWMutex
	leaseProvider LeaseProvider
}

// NewManager creates a quota Manager with default 3m idleTimeout and 5m onlineWindow.
func NewManager(store *storage.Store, conns ConnTracker, idleTimeout time.Duration) *Manager {
	if idleTimeout <= 0 {
		idleTimeout = defaultIdleTimeout
	}
	return &Manager{
		store:        store,
		conns:        conns,
		idleTimeout:  idleTimeout,
		onlineWindow: defaultOnlineWindow,
	}
}

// SetLeaseProvider registers an active stream lease provider so ReapIdle atomically
// excludes sessions with active streaming leases.
func (m *Manager) SetLeaseProvider(lp LeaseProvider) {
	m.mu.Lock()
	m.leaseProvider = lp
	m.mu.Unlock()
}

// Reserve atomically checks user, upstream, and upstream account concurrency quotas
// and inserts the playback session in SQLite. Same (user, device, item) live sessions
// are replaced first; their IDs are returned so the caller can cancel stream leases.
func (m *Manager) Reserve(ctx context.Context, sess *storage.PlaybackSession) ([]string, error) {
	if sess == nil {
		return nil, errors.New("playback session is nil")
	}
	return m.store.ReservePlaybackSession(ctx, sess)
}

// Heartbeat updates a live playback session's state, position ticks, transferred bytes,
// and heartbeat timestamp. Returns whether a live session row was actually updated.
func (m *Manager) Heartbeat(ctx context.Context, sessionID, state string, posTicks, addBytes int64) (bool, error) {
	if addBytes < 0 {
		addBytes = 0
	}
	return m.store.UpdateSessionHeartbeat(ctx, sessionID, state, posTicks, addBytes)
}

// Release transitions a live playback session to finalState (defaulting to "stopped")
// and frees its concurrency quota slot. Returns whether this call performed the transition.
func (m *Manager) Release(ctx context.Context, sessionID, finalState string, posTicks int64) (bool, error) {
	if finalState == "" {
		finalState = "stopped"
	}
	return m.store.EndPlaybackSession(ctx, sessionID, finalState, posTicks)
}

// CleanupOnBoot marks leftover live playback sessions from a prior process lifecycle
// as "interrupted" so stale rows do not permanently occupy quota.
func (m *Manager) CleanupOnBoot(ctx context.Context) (int64, error) {
	return m.store.CleanupStaleSessionsOnBoot(ctx)
}

// ReapIdle expires live playback sessions whose last heartbeat is older than idleTimeout,
// while refreshing and atomically excluding sessions with active HTTP connections or leases.
func (m *Manager) ReapIdle(ctx context.Context) (int64, error) {
	now := time.Now().UTC()
	cutoff := now.Add(-m.idleTimeout)
	reservedTimeout := defaultReservedIdleTimeout
	if m.idleTimeout < reservedTimeout {
		reservedTimeout = m.idleTimeout
	}
	reservedCutoff := now.Add(-reservedTimeout)

	protectedSet := make(map[string]struct{})
	if m.conns != nil {
		active, err := m.store.ListPlaybackSessions(ctx, true, "", 0)
		if err != nil {
			return 0, err
		}
		for _, sess := range active {
			if m.conns.SessionHTTPConns(sess.ID) > 0 {
				protectedSet[sess.ID] = struct{}{}
			}
		}
	}

	m.mu.RLock()
	lp := m.leaseProvider
	m.mu.RUnlock()
	if lp != nil {
		for _, id := range lp.ActiveLeasedSessionIDs() {
			if id != "" {
				protectedSet[id] = struct{}{}
			}
		}
	}

	protectedIDs := make([]string, 0, len(protectedSet))
	for id := range protectedSet {
		protectedIDs = append(protectedIDs, id)
		if _, err := m.store.UpdateSessionHeartbeat(ctx, id, "", -1, 0); err != nil {
			return 0, err
		}
	}

	// Re-collect leases immediately before expiry to close the race window.
	if lp != nil {
		for _, id := range lp.ActiveLeasedSessionIDs() {
			if id != "" {
				if _, exists := protectedSet[id]; !exists {
					protectedSet[id] = struct{}{}
					protectedIDs = append(protectedIDs, id)
				}
			}
		}
	}

	return m.store.ExpireIdleSessionsWithReservedCutoff(ctx, cutoff, reservedCutoff, protectedIDs)
}

// StartReaper starts a background ticker that periodically invokes ReapIdle until ctx is cancelled.
func (m *Manager) StartReaper(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = defaultReaperInterval
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if ctx.Err() != nil {
					return
				}
				if _, err := m.ReapIdle(ctx); err != nil && ctx.Err() == nil {
					slog.Warn("quota idle session reaper error", "err", err)
				}
			}
		}
	}()
}

// Summary returns locally tracked device, active playback session, and HTTP connection counts.
// Scope is always "local_tracked" to distinguish local state from upstream-reported quotas.
func (m *Manager) Summary(ctx context.Context) (Summary, error) {
	snap, err := m.store.GetQuotaCounts(ctx, time.Now().UTC().Add(-m.onlineWindow))
	if err != nil {
		return Summary{}, err
	}
	var activeConns int64
	if m.conns != nil {
		activeConns = m.conns.TotalHTTPConns()
		if activeConns < 0 {
			activeConns = 0
		}
	}
	return Summary{
		Scope:                  ScopeLocalTracked,
		RegisteredDevices:      snap.RegisteredDevices,
		OnlineDevices:          snap.OnlineDevices,
		ActivePlaybackSessions: snap.ActivePlaybackSession,
		ActiveHTTPConnections:  activeConns,
	}, nil
}
