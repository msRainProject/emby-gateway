package session

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"relay/internal/quota"
	"relay/internal/storage"
	"relay/internal/userstate"
)

var (
	ErrSessionNotFound         = errors.New("playback session not found")
	ErrSessionForbidden        = errors.New("playback session belongs to another user or device")
	ErrSessionInactive         = errors.New("playback session is no longer active")
	ErrSessionAffinityMismatch = errors.New("playback session media affinity mismatch")
)

// Manager enforces playback session creation, per-user & per-device ownership, media affinity,
// active stream cancellation leases, heartbeat/progress updates, playback history recording,
// and explicit termination.
type Manager struct {
	store     *storage.Store
	quota     *quota.Manager
	userState *userstate.Service

	leaseMu sync.RWMutex
	leases  map[string]map[uint64]context.CancelFunc
	nextID  atomic.Uint64

	streamURLMu     sync.RWMutex
	upstreamStreams map[string]upstreamStreamBind
}

type upstreamStreamBind struct {
	URL                string
	Headers            http.Header
	RedirectURL        string
	RedirectStatusCode int
	RedirectMode       string
	RedirectReason     string
	RedirectRequestKey string
	RedirectExpiresAt  time.Time
}

// RedirectBinding represents a short-lived in-memory verified 302/307 redirect bound to a session.
type RedirectBinding struct {
	URL        string
	StatusCode int
	Mode       string
	Reason     string
	RequestKey string
	ExpiresAt  time.Time
}

// NewManager creates a session Manager backed by storage and quota Manager.
func NewManager(store *storage.Store, qm *quota.Manager) *Manager {
	m := &Manager{
		store:           store,
		quota:           qm,
		leases:          make(map[string]map[uint64]context.CancelFunc),
		upstreamStreams: make(map[string]upstreamStreamBind),
	}
	if qm != nil {
		qm.SetLeaseProvider(m)
	}
	return m
}

// SetUserStateService binds the authoritative local UserState service for recording
// per-user watch history, completion thresholds, and multi-device conflict resolution.
func (m *Manager) SetUserStateService(us *userstate.Service) {
	if m != nil {
		m.userState = us
	}
}

func (m *Manager) resolveSessionEditionTag(ctx context.Context, sess *storage.PlaybackSession) string {
	if m == nil || m.store == nil || sess == nil || sess.VirtualMediaSourceID == "" {
		return ""
	}
	ms, err := m.store.GetMediaSourceByID(ctx, sess.VirtualMediaSourceID)
	if err != nil || ms == nil {
		return ""
	}
	return ms.EditionTag
}

// SetUpstreamStreamURL binds an ephemeral in-memory upstream DirectStreamUrl to sessionID.
// It is never persisted to SQLite so upstream query tokens never touch disk.
func (m *Manager) SetUpstreamStreamURL(sessionID, rawURL string) {
	m.SetUpstreamStreamBinding(sessionID, rawURL, nil)
}

// SetUpstreamStreamBinding binds an ephemeral DirectStreamUrl and optional
// RequiredHttpHeaders for sessionID. Neither is persisted to SQLite.
func (m *Manager) SetUpstreamStreamBinding(sessionID, rawURL string, headers http.Header) {
	if m == nil || sessionID == "" {
		return
	}
	trimmed := strings.TrimSpace(rawURL)
	var cloned http.Header
	if len(headers) > 0 {
		cloned = headers.Clone()
	}
	m.streamURLMu.Lock()
	defer m.streamURLMu.Unlock()
	if trimmed == "" && len(cloned) == 0 {
		delete(m.upstreamStreams, sessionID)
		return
	}
	if m.upstreamStreams == nil {
		m.upstreamStreams = make(map[string]upstreamStreamBind)
	}
	cur := m.upstreamStreams[sessionID]
	cur.URL = trimmed
	cur.Headers = cloned
	m.upstreamStreams[sessionID] = cur
}

// SetRedirectBinding caches a short-lived verified redirect target in memory for sessionID.
// Never persisted to SQLite so short-lived CDN signatures never touch disk.
func (m *Manager) SetRedirectBinding(sessionID string, b RedirectBinding) {
	if m == nil || sessionID == "" || strings.TrimSpace(b.URL) == "" {
		return
	}
	m.streamURLMu.Lock()
	defer m.streamURLMu.Unlock()
	if m.upstreamStreams == nil {
		m.upstreamStreams = make(map[string]upstreamStreamBind)
	}
	cur := m.upstreamStreams[sessionID]
	cur.RedirectURL = strings.TrimSpace(b.URL)
	cur.RedirectStatusCode = b.StatusCode
	cur.RedirectMode = b.Mode
	cur.RedirectReason = b.Reason
	cur.RedirectRequestKey = b.RequestKey
	cur.RedirectExpiresAt = b.ExpiresAt
	m.upstreamStreams[sessionID] = cur
}

// GetRedirectBinding returns the active in-memory redirect binding for sessionID if not expired.
func (m *Manager) GetRedirectBinding(sessionID string) (RedirectBinding, bool) {
	if m == nil || sessionID == "" {
		return RedirectBinding{}, false
	}
	m.streamURLMu.RLock()
	cur, ok := m.upstreamStreams[sessionID]
	m.streamURLMu.RUnlock()
	if !ok || cur.RedirectURL == "" {
		return RedirectBinding{}, false
	}
	if !cur.RedirectExpiresAt.IsZero() && time.Now().UTC().After(cur.RedirectExpiresAt) {
		m.streamURLMu.Lock()
		if latest, exists := m.upstreamStreams[sessionID]; exists &&
			!latest.RedirectExpiresAt.IsZero() && time.Now().UTC().After(latest.RedirectExpiresAt) {
			latest.RedirectURL = ""
			latest.RedirectStatusCode = 0
			latest.RedirectMode = ""
			latest.RedirectReason = ""
			latest.RedirectRequestKey = ""
			latest.RedirectExpiresAt = time.Time{}
			m.upstreamStreams[sessionID] = latest
		}
		m.streamURLMu.Unlock()
		return RedirectBinding{}, false
	}
	return RedirectBinding{
		URL:        cur.RedirectURL,
		StatusCode: cur.RedirectStatusCode,
		Mode:       cur.RedirectMode,
		Reason:     cur.RedirectReason,
		RequestKey: cur.RedirectRequestKey,
		ExpiresAt:  cur.RedirectExpiresAt,
	}, true
}

// RecordTransportDecision records the resolved transport mode (direct | cdn_redirect | proxy),
// transport reason, optional fallback reason, and refreshes the session's active heartbeat.
func (m *Manager) RecordTransportDecision(ctx context.Context, sessionID, mode, transportReason, fallbackReason, relayOutboundIP string) error {
	if m == nil || m.store == nil || sessionID == "" {
		return nil
	}
	return m.store.UpdateSessionTransport(ctx, sessionID, mode, transportReason, fallbackReason, relayOutboundIP)
}

// UpstreamStreamURL returns the in-memory upstream DirectStreamUrl bound to sessionID, if any.
func (m *Manager) UpstreamStreamURL(sessionID string) string {
	if m == nil || sessionID == "" {
		return ""
	}
	m.streamURLMu.RLock()
	defer m.streamURLMu.RUnlock()
	return m.upstreamStreams[sessionID].URL
}

// UpstreamStreamHeaders returns a clone of in-memory RequiredHttpHeaders for sessionID.
func (m *Manager) UpstreamStreamHeaders(sessionID string) http.Header {
	if m == nil || sessionID == "" {
		return nil
	}
	m.streamURLMu.RLock()
	defer m.streamURLMu.RUnlock()
	if m.upstreamStreams[sessionID].Headers == nil {
		return nil
	}
	return m.upstreamStreams[sessionID].Headers.Clone()
}

func (m *Manager) deleteUpstreamStreamURL(sessionID string) {
	if m == nil || sessionID == "" {
		return
	}
	m.streamURLMu.Lock()
	delete(m.upstreamStreams, sessionID)
	m.streamURLMu.Unlock()
}

// RegisterStream binds an active HTTP media stream to sessionID so calling Stop or Terminate
// immediately cancels the stream context, and ReapIdle excludes the session while streaming.
func (m *Manager) RegisterStream(sessionID string, parentCtx context.Context) (context.Context, func()) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	streamCtx, cancel := context.WithCancel(parentCtx)
	if m == nil || sessionID == "" {
		return streamCtx, cancel
	}
	leaseID := m.nextID.Add(1)
	m.leaseMu.Lock()
	perSess := m.leases[sessionID]
	if perSess == nil {
		perSess = make(map[uint64]context.CancelFunc)
		m.leases[sessionID] = perSess
	}
	perSess[leaseID] = cancel
	m.leaseMu.Unlock()

	var once sync.Once
	release := func() {
		once.Do(func() {
			cancel()
			m.leaseMu.Lock()
			if ps := m.leases[sessionID]; ps != nil {
				delete(ps, leaseID)
				if len(ps) == 0 {
					delete(m.leases, sessionID)
				}
			}
			m.leaseMu.Unlock()
		})
	}
	return streamCtx, release
}

// CancelStreams cancels every active media stream bound to sessionID.
func (m *Manager) CancelStreams(sessionID string) {
	if m == nil || sessionID == "" {
		return
	}
	m.leaseMu.RLock()
	ps := m.leases[sessionID]
	cancels := make([]context.CancelFunc, 0, len(ps))
	for _, fn := range ps {
		cancels = append(cancels, fn)
	}
	m.leaseMu.RUnlock()
	for _, fn := range cancels {
		fn()
	}
}

// ActiveLeasedSessionIDs implements quota.LeaseProvider.
func (m *Manager) ActiveLeasedSessionIDs() []string {
	if m == nil {
		return nil
	}
	m.leaseMu.RLock()
	defer m.leaseMu.RUnlock()
	out := make([]string, 0, len(m.leases))
	for id, ps := range m.leases {
		if len(ps) > 0 {
			out = append(out, id)
		}
	}
	return out
}

func isLiveState(state string) bool {
	return state == "reserved" || state == "active" || state == "paused"
}

func isCompleted(posTicks, runtimeTicks int64) bool {
	if runtimeTicks <= 0 || posTicks <= 0 {
		return false
	}
	// Mark played once playback reaches at least 90% of known runtime without int64 overflow.
	return posTicks >= runtimeTicks-runtimeTicks/10
}

func (m *Manager) loadOwnedSession(ctx context.Context, sessionID, userID string) (*storage.PlaybackSession, error) {
	if sessionID == "" {
		return nil, ErrSessionNotFound
	}
	sess, err := m.store.GetPlaybackSession(ctx, sessionID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, ErrSessionNotFound
		}
		return nil, err
	}
	if userID == "" || sess.UserID != userID {
		return nil, ErrSessionForbidden
	}
	return sess, nil
}

// CreateBoundSession reserves playback quota atomically and returns the created bound session.
func (m *Manager) CreateBoundSession(ctx context.Context, sess *storage.PlaybackSession) (*storage.PlaybackSession, error) {
	if sess == nil {
		return nil, errors.New("playback session is nil")
	}
	replaced, err := m.quota.Reserve(ctx, sess)
	if err != nil {
		return nil, err
	}
	for _, id := range replaced {
		if id == "" || (sess != nil && id == sess.ID) {
			continue
		}
		m.CancelStreams(id)
		m.deleteUpstreamStreamURL(id)
	}
	return sess, nil
}

// ValidateStreamAccess verifies that sessionID exists, belongs to userID and deviceID (when bound),
// is still live, and matches the requested virtual item and media source bindings.
func (m *Manager) ValidateStreamAccess(ctx context.Context, sessionID, userID, deviceID, virtualItemID, virtualMediaSourceID string) (*storage.PlaybackSession, error) {
	sess, err := m.loadOwnedSession(ctx, sessionID, userID)
	if err != nil {
		return nil, err
	}
	if deviceID != "" && sess.DeviceID != "" && sess.DeviceID != deviceID {
		return nil, ErrSessionForbidden
	}
	if !isLiveState(sess.State) {
		m.deleteUpstreamStreamURL(sessionID)
		return nil, ErrSessionInactive
	}
	if virtualItemID != "" && sess.VirtualItemID != virtualItemID {
		return nil, ErrSessionAffinityMismatch
	}
	if virtualMediaSourceID != "" && sess.VirtualMediaSourceID != virtualMediaSourceID {
		return nil, ErrSessionAffinityMismatch
	}
	return sess, nil
}

// TouchStreamActivity marks a live session "active", refreshes its heartbeat, and accumulates bytes sent.
func (m *Manager) TouchStreamActivity(ctx context.Context, sessionID string, addBytes int64) error {
	return m.RecordStreamBytes(ctx, sessionID, addBytes)
}

// RecordStreamBytes refreshes a live session's heartbeat and persists transferred bytes.
// If the session transitioned to a terminal state before stream close, the byte delta is still recorded.
func (m *Manager) RecordStreamBytes(ctx context.Context, sessionID string, addBytes int64) error {
	if sessionID == "" {
		return ErrSessionNotFound
	}
	updated, err := m.quota.Heartbeat(ctx, sessionID, "active", -1, addBytes)
	if err != nil {
		return err
	}
	if !updated && addBytes > 0 {
		return m.store.AddSessionBytes(ctx, sessionID, addBytes)
	}
	return nil
}

// MarkPlaying transitions an owned live session to "active" and updates playback position and heartbeat.
func (m *Manager) MarkPlaying(ctx context.Context, sessionID, userID string, posTicks int64) (*storage.PlaybackSession, error) {
	sess, err := m.loadOwnedSession(ctx, sessionID, userID)
	if err != nil {
		return nil, err
	}
	if !isLiveState(sess.State) {
		m.deleteUpstreamStreamURL(sessionID)
		return nil, ErrSessionInactive
	}
	updated, err := m.quota.Heartbeat(ctx, sessionID, "active", posTicks, 0)
	if err != nil {
		return nil, err
	}
	if !updated {
		return nil, ErrSessionInactive
	}
	if m.userState != nil && sess.VirtualItemID != "" {
		if _, err := m.userState.RecordPlaybackEvent(ctx, userstate.PlaybackEvent{
			UserID:        sess.UserID,
			GatewayItemID: sess.VirtualItemID,
			SessionID:     sess.ID,
			DeviceID:      sess.DeviceID,
			UpstreamID:    sess.UpstreamID,
			MediaSourceID: sess.VirtualMediaSourceID,
			EditionTag:    m.resolveSessionEditionTag(ctx, sess),
			PositionTicks: posTicks,
			RuntimeTicks:  sess.RuntimeTicks,
			EventType:     userstate.EventPlaying,
			OccurredAt:    time.Now().UTC(),
		}); err != nil {
			return nil, err
		}
	}
	return m.store.GetPlaybackSession(ctx, sessionID)
}

// ReportProgress updates an owned live session's active/paused state, playback position, and heartbeat.
func (m *Manager) ReportProgress(ctx context.Context, sessionID, userID string, posTicks int64, paused bool) (*storage.PlaybackSession, error) {
	sess, err := m.loadOwnedSession(ctx, sessionID, userID)
	if err != nil {
		return nil, err
	}
	if !isLiveState(sess.State) {
		m.deleteUpstreamStreamURL(sessionID)
		return nil, ErrSessionInactive
	}
	state := "active"
	if paused {
		state = "paused"
	}
	updated, err := m.quota.Heartbeat(ctx, sessionID, state, posTicks, 0)
	if err != nil {
		return nil, err
	}
	if !updated {
		return nil, ErrSessionInactive
	}
	if m.userState != nil && sess.VirtualItemID != "" {
		if posTicks >= 0 {
			if _, err := m.userState.RecordPlaybackEvent(ctx, userstate.PlaybackEvent{
				UserID:        sess.UserID,
				GatewayItemID: sess.VirtualItemID,
				SessionID:     sess.ID,
				DeviceID:      sess.DeviceID,
				UpstreamID:    sess.UpstreamID,
				MediaSourceID: sess.VirtualMediaSourceID,
				EditionTag:    m.resolveSessionEditionTag(ctx, sess),
				PositionTicks: posTicks,
				RuntimeTicks:  sess.RuntimeTicks,
				IsPaused:      paused,
				EventType:     userstate.EventProgress,
				OccurredAt:    time.Now().UTC(),
			}); err != nil {
				return nil, err
			}
		}
	} else if posTicks > 0 {
		played := isCompleted(posTicks, sess.RuntimeTicks)
		if err := m.store.UpsertPlaybackHistory(ctx, sess.UserID, sess.VirtualItemID, posTicks, played, false); err != nil {
			return nil, err
		}
	}
	return m.store.GetPlaybackSession(ctx, sessionID)
}

// Stop cancels active streams, releases an owned session's quota with state "stopped", and records playback history once.
func (m *Manager) Stop(ctx context.Context, sessionID, userID string, posTicks int64) (*storage.PlaybackSession, error) {
	sess, err := m.loadOwnedSession(ctx, sessionID, userID)
	if err != nil {
		return nil, err
	}
	m.CancelStreams(sessionID)
	m.deleteUpstreamStreamURL(sessionID)
	transitioned, err := m.quota.Release(ctx, sessionID, "stopped", posTicks)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, ErrSessionNotFound
		}
		return nil, err
	}
	if transitioned {
		finalPos := posTicks
		if finalPos < 0 {
			finalPos = sess.PositionTicks
		}
		if m.userState != nil && sess.VirtualItemID != "" {
			if _, err := m.userState.RecordPlaybackEvent(ctx, userstate.PlaybackEvent{
				UserID:        sess.UserID,
				GatewayItemID: sess.VirtualItemID,
				SessionID:     sess.ID,
				DeviceID:      sess.DeviceID,
				UpstreamID:    sess.UpstreamID,
				MediaSourceID: sess.VirtualMediaSourceID,
				EditionTag:    m.resolveSessionEditionTag(ctx, sess),
				PositionTicks: finalPos,
				RuntimeTicks:  sess.RuntimeTicks,
				EventType:     userstate.EventStopped,
				OccurredAt:    time.Now().UTC(),
			}); err != nil {
				return nil, err
			}
		} else {
			played := isCompleted(finalPos, sess.RuntimeTicks)
			if err := m.store.UpsertPlaybackHistory(ctx, sess.UserID, sess.VirtualItemID, finalPos, played, played); err != nil {
				return nil, err
			}
		}
	} else if m.userState != nil && sess.VirtualItemID != "" && posTicks >= 0 {
		// Idempotent repeat Stop or Stop after idle-reap: still record final local position;
		// PlayCountedSessionID prevents duplicate play_count increments within the same session.
		if _, err := m.userState.RecordPlaybackEvent(ctx, userstate.PlaybackEvent{
			UserID:        sess.UserID,
			GatewayItemID: sess.VirtualItemID,
			SessionID:     sess.ID,
			DeviceID:      sess.DeviceID,
			UpstreamID:    sess.UpstreamID,
			MediaSourceID: sess.VirtualMediaSourceID,
			EditionTag:    m.resolveSessionEditionTag(ctx, sess),
			PositionTicks: posTicks,
			RuntimeTicks:  sess.RuntimeTicks,
			EventType:     userstate.EventStopped,
			OccurredAt:    time.Now().UTC(),
		}); err != nil {
			return nil, err
		}
	}
	return m.store.GetPlaybackSession(ctx, sessionID)
}

// Terminate cancels active streams and force-terminates a session with state "terminated".
func (m *Manager) Terminate(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return ErrSessionNotFound
	}
	m.CancelStreams(sessionID)
	m.deleteUpstreamStreamURL(sessionID)
	if _, err := m.quota.Release(ctx, sessionID, "terminated", -1); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return ErrSessionNotFound
		}
		return err
	}
	return nil
}

// TerminateByUser verifies session ownership, cancels active streams, and force-terminates the session.
func (m *Manager) TerminateByUser(ctx context.Context, sessionID, userID string) error {
	if _, err := m.loadOwnedSession(ctx, sessionID, userID); err != nil {
		return err
	}
	return m.Terminate(ctx, sessionID)
}
