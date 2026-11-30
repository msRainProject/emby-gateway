package quota_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"relay/internal/quota"
	"relay/internal/storage"
	"relay/migrations"
)

type mockConnTracker struct {
	mu    sync.RWMutex
	conns map[string]int64
}

func newMockConnTracker() *mockConnTracker {
	return &mockConnTracker{
		conns: make(map[string]int64),
	}
}

func (m *mockConnTracker) Set(sessionID string, count int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if count <= 0 {
		delete(m.conns, sessionID)
		return
	}
	m.conns[sessionID] = count
}

func (m *mockConnTracker) SessionHTTPConns(sessionID string) int64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.conns[sessionID]
}

func (m *mockConnTracker) TotalHTTPConns() int64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var total int64
	for _, n := range m.conns {
		total += n
	}
	return total
}

type testFixture struct {
	t                 *testing.T
	seq               atomic.Int64
	store             *storage.Store
	userID            string
	deviceID          string
	upstreamID        string
	upstreamAccountID string
	virtualItemID     string
	mediaSourceID     string
}

func setupFixture(t *testing.T, userLimit, upstreamLimit, accountLimit int) *testFixture {
	t.Helper()
	ctx := context.Background()

	dbPath := filepath.Join(t.TempDir(), "relay-quota-test.db")
	store, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if err := store.Migrate(ctx, migrations.FS); err != nil {
		t.Fatalf("store.Migrate: %v", err)
	}

	u := &storage.User{
		Username:              "alice",
		DisplayName:           "Alice",
		PasswordHash:          "hash",
		Role:                  "user",
		Enabled:               true,
		MaxConcurrentSessions: userLimit,
		MaxDevices:            10,
	}
	if err := store.CreateUser(ctx, u); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	dev, err := store.UpsertDevice(ctx, &storage.Device{
		UserID:         u.ID,
		ClientDeviceID: "dev-client-1",
		DeviceName:     "Apple TV",
		ClientName:     "Infuse",
		ClientVersion:  "8.0",
	})
	if err != nil {
		t.Fatalf("UpsertDevice: %v", err)
	}

	up := &storage.Upstream{
		Name:                "upstream-1",
		BaseURL:             "https://emby.example.com",
		Enabled:             true,
		MaxPlaybackSessions: upstreamLimit,
	}
	if err := store.CreateUpstream(ctx, up); err != nil {
		t.Fatalf("CreateUpstream: %v", err)
	}

	acc := &storage.UpstreamAccount{
		UpstreamID:          up.ID,
		Label:               "alice-acc",
		AuthMode:            "user_binding",
		OwnerUserID:         &u.ID,
		UpstreamUsername:    "alice_up",
		Enabled:             true,
		MaxPlaybackSessions: accountLimit,
	}
	if err := store.CreateUpstreamAccount(ctx, acc, nil); err != nil {
		t.Fatalf("CreateUpstreamAccount: %v", err)
	}

	vid, err := store.ResolveOrCreateVirtualItem(ctx, up.ID, "up-item-1", "lib-1", &storage.VirtualItem{
		ItemType:     "Movie",
		Title:        "Test Movie",
		RuntimeTicks: 10_000_000,
	})
	if err != nil {
		t.Fatalf("ResolveOrCreateVirtualItem: %v", err)
	}

	ms, err := store.UpsertMediaSource(ctx, &storage.MediaSourceRecord{
		VirtualItemID:         vid,
		UpstreamID:            up.ID,
		UpstreamItemID:        "up-item-1",
		UpstreamMediaSourceID: "up-ms-1",
		Container:             "mkv",
	})
	if err != nil {
		t.Fatalf("UpsertMediaSource: %v", err)
	}

	return &testFixture{
		t:                 t,
		store:             store,
		userID:            u.ID,
		deviceID:          dev.ID,
		upstreamID:        up.ID,
		upstreamAccountID: acc.ID,
		virtualItemID:     vid,
		mediaSourceID:     ms.ID,
	}
}

func (f *testFixture) newSession() *storage.PlaybackSession {
	f.t.Helper()
	n := f.seq.Add(1)
	ctx := context.Background()
	upItem := fmt.Sprintf("up-item-%d", n)
	vid, err := f.store.ResolveOrCreateVirtualItem(ctx, f.upstreamID, upItem, "lib-1", &storage.VirtualItem{
		ItemType:     "Movie",
		Title:        fmt.Sprintf("Test Movie %d", n),
		RuntimeTicks: 10_000_000,
	})
	if err != nil {
		f.t.Fatalf("ResolveOrCreateVirtualItem(%s): %v", upItem, err)
	}
	ms, err := f.store.UpsertMediaSource(ctx, &storage.MediaSourceRecord{
		VirtualItemID:         vid,
		UpstreamID:            f.upstreamID,
		UpstreamItemID:        upItem,
		UpstreamMediaSourceID: fmt.Sprintf("up-ms-%d", n),
		Container:             "mkv",
	})
	if err != nil {
		f.t.Fatalf("UpsertMediaSource(%s): %v", upItem, err)
	}
	return &storage.PlaybackSession{
		UserID:                f.userID,
		DeviceID:              f.deviceID,
		VirtualItemID:         vid,
		VirtualMediaSourceID:  ms.ID,
		UpstreamID:            f.upstreamID,
		UpstreamAccountID:     f.upstreamAccountID,
		UpstreamItemID:        upItem,
		UpstreamMediaSourceID: fmt.Sprintf("up-ms-%d", n),
		StreamContainer:       "mkv",
		ItemTitle:             fmt.Sprintf("Test Movie %d", n),
		RuntimeTicks:          10_000_000,
	}
}

func TestReserveConcurrentQuotaRace(t *testing.T) {
	cases := []struct {
		name          string
		userLimit     int
		upstreamLimit int
		accountLimit  int
	}{
		{name: "upstream_max_playback_sessions_2", userLimit: 20, upstreamLimit: 2, accountLimit: 20},
		{name: "account_max_playback_sessions_2", userLimit: 20, upstreamLimit: 20, accountLimit: 2},
		{name: "user_max_concurrent_sessions_2", userLimit: 2, upstreamLimit: 20, accountLimit: 20},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			fix := setupFixture(t, tc.userLimit, tc.upstreamLimit, tc.accountLimit)
			qm := quota.NewManager(fix.store, newMockConnTracker(), 3*time.Minute)

			const workers = 10
			start := make(chan struct{})
			errs := make(chan error, workers)

			var wg sync.WaitGroup
			for i := 0; i < workers; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					_, err := qm.Reserve(ctx, fix.newSession())
					errs <- err
				}()
			}

			close(start)
			wg.Wait()
			close(errs)

			var succeeded, quotaExceeded, otherErr int
			for err := range errs {
				switch {
				case err == nil:
					succeeded++
				case errors.Is(err, storage.ErrQuotaExceeded):
					quotaExceeded++
				default:
					otherErr++
					t.Errorf("unexpected error: %v", err)
				}
			}

			if succeeded != 2 {
				t.Fatalf("expected strictly 2 successful reservations, got %d (quotaExceeded=%d, other=%d)", succeeded, quotaExceeded, otherErr)
			}
			if quotaExceeded != workers-2 {
				t.Fatalf("expected strictly %d ErrQuotaExceeded failures, got %d", workers-2, quotaExceeded)
			}

			summary, err := qm.Summary(ctx)
			if err != nil {
				t.Fatalf("Summary: %v", err)
			}
			if summary.Scope != "local_tracked" {
				t.Fatalf("expected scope local_tracked, got %q", summary.Scope)
			}
			if summary.ActivePlaybackSessions != 2 {
				t.Fatalf("expected 2 active playback sessions, got %d", summary.ActivePlaybackSessions)
			}
		})
	}
}

func TestCleanupOnBootInterruptsLeftoverSessionsAndFreesQuota(t *testing.T) {
	ctx := context.Background()
	fix := setupFixture(t, 10, 3, 10)
	qm := quota.NewManager(fix.store, nil, 3*time.Minute)

	// Create 1 already-stopped session first so we confirm it stays "stopped".
	sStopped := fix.newSession()
	if _, err := qm.Reserve(ctx, sStopped); err != nil {
		t.Fatalf("Reserve stopped session: %v", err)
	}
	if transitioned, err := qm.Release(ctx, sStopped.ID, "stopped", 1234); err != nil || !transitioned {
		t.Fatalf("Release stopped session: transitioned=%v err=%v", transitioned, err)
	}

	// Fill all 3 quota slots with reserved, active, and paused sessions.
	sReserved := fix.newSession()
	sActive := fix.newSession()
	sPaused := fix.newSession()
	for _, s := range []*storage.PlaybackSession{sReserved, sActive, sPaused} {
		if _, err := qm.Reserve(ctx, s); err != nil {
			t.Fatalf("Reserve: %v", err)
		}
	}
	if _, err := qm.Heartbeat(ctx, sActive.ID, "active", 500, 1024); err != nil {
		t.Fatalf("Heartbeat active: %v", err)
	}
	if _, err := qm.Heartbeat(ctx, sPaused.ID, "paused", 800, 2048); err != nil {
		t.Fatalf("Heartbeat paused: %v", err)
	}

	// Quota should be full now.
	if _, err := qm.Reserve(ctx, fix.newSession()); !errors.Is(err, storage.ErrQuotaExceeded) {
		t.Fatalf("expected ErrQuotaExceeded when full, got %v", err)
	}

	// Simulate process restart boot cleanup.
	cleaned, err := qm.CleanupOnBoot(ctx)
	if err != nil {
		t.Fatalf("CleanupOnBoot: %v", err)
	}
	if cleaned != 3 {
		t.Fatalf("expected 3 stale sessions cleaned on boot, got %d", cleaned)
	}

	for _, id := range []string{sReserved.ID, sActive.ID, sPaused.ID} {
		got, err := fix.store.GetPlaybackSession(ctx, id)
		if err != nil {
			t.Fatalf("GetPlaybackSession(%s): %v", id, err)
		}
		if got.State != "interrupted" {
			t.Fatalf("expected state interrupted for %s, got %q", id, got.State)
		}
		if got.EndedAt == nil {
			t.Fatalf("expected EndedAt to be set for interrupted session %s", id)
		}
	}

	gotStopped, err := fix.store.GetPlaybackSession(ctx, sStopped.ID)
	if err != nil {
		t.Fatalf("GetPlaybackSession(stopped): %v", err)
	}
	if gotStopped.State != "stopped" {
		t.Fatalf("expected previously stopped session to remain stopped, got %q", gotStopped.State)
	}

	// All 3 quota slots must now be free.
	for i := 0; i < 3; i++ {
		if _, err := qm.Reserve(ctx, fix.newSession()); err != nil {
			t.Fatalf("Reserve after boot cleanup #%d failed: %v", i+1, err)
		}
	}
}

func TestReapIdleRespectsActiveHTTPConnections(t *testing.T) {
	ctx := context.Background()
	fix := setupFixture(t, 10, 10, 10)
	conns := newMockConnTracker()
	qm := quota.NewManager(fix.store, conns, 2*time.Minute)

	sStaleIdle := fix.newSession()
	sStaleStreaming := fix.newSession()
	sFreshIdle := fix.newSession()
	for _, s := range []*storage.PlaybackSession{sStaleIdle, sStaleStreaming, sFreshIdle} {
		if _, err := qm.Reserve(ctx, s); err != nil {
			t.Fatalf("Reserve: %v", err)
		}
	}
	if _, err := qm.Heartbeat(ctx, sStaleStreaming.ID, "active", 42000, 4096); err != nil {
		t.Fatalf("Heartbeat streaming session: %v", err)
	}

	// Simulate both sStaleIdle and sStaleStreaming having no Emby progress ticks for 5 minutes.
	oldTime := time.Now().UTC().Add(-5 * time.Minute)
	if _, err := fix.store.Writer().ExecContext(ctx,
		`UPDATE playback_sessions SET last_heartbeat_at = ? WHERE id IN (?, ?)`,
		oldTime, sStaleIdle.ID, sStaleStreaming.ID,
	); err != nil {
		t.Fatalf("backdate heartbeat: %v", err)
	}

	// sStaleStreaming still has 2 live HTTP Range connections open!
	conns.Set(sStaleStreaming.ID, 2)

	reaped, err := qm.ReapIdle(ctx)
	if err != nil {
		t.Fatalf("ReapIdle: %v", err)
	}
	if reaped != 1 {
		t.Fatalf("expected exactly 1 expired session, got %d", reaped)
	}

	gotIdle, err := fix.store.GetPlaybackSession(ctx, sStaleIdle.ID)
	if err != nil {
		t.Fatalf("GetPlaybackSession(sStaleIdle): %v", err)
	}
	if gotIdle.State != "expired" || gotIdle.EndedAt == nil {
		t.Fatalf("expected sStaleIdle to be expired with EndedAt set, got state=%q ended=%v", gotIdle.State, gotIdle.EndedAt)
	}

	gotStreaming, err := fix.store.GetPlaybackSession(ctx, sStaleStreaming.ID)
	if err != nil {
		t.Fatalf("GetPlaybackSession(sStaleStreaming): %v", err)
	}
	if gotStreaming.State != "active" || gotStreaming.EndedAt != nil {
		t.Fatalf("expected sStaleStreaming to stay active with HTTP conns > 0, got state=%q ended=%v", gotStreaming.State, gotStreaming.EndedAt)
	}
	if gotStreaming.PositionTicks != 42000 {
		t.Fatalf("expected PositionTicks preserved as 42000, got %d", gotStreaming.PositionTicks)
	}
	if !gotStreaming.LastHeartbeatAt.After(time.Now().UTC().Add(-30 * time.Second)) {
		t.Fatalf("expected sStaleStreaming heartbeat to be refreshed, got %v", gotStreaming.LastHeartbeatAt)
	}

	gotFresh, err := fix.store.GetPlaybackSession(ctx, sFreshIdle.ID)
	if err != nil {
		t.Fatalf("GetPlaybackSession(sFreshIdle): %v", err)
	}
	if gotFresh.State != "reserved" || gotFresh.EndedAt != nil {
		t.Fatalf("expected sFreshIdle to remain live, got state=%q ended=%v", gotFresh.State, gotFresh.EndedAt)
	}

	// Once HTTP connections close and session becomes stale again, ReapIdle should expire it.
	conns.Set(sStaleStreaming.ID, 0)
	if _, err := fix.store.Writer().ExecContext(ctx,
		`UPDATE playback_sessions SET last_heartbeat_at = ? WHERE id = ?`,
		oldTime, sStaleStreaming.ID,
	); err != nil {
		t.Fatalf("backdate sStaleStreaming: %v", err)
	}

	reaped2, err := qm.ReapIdle(ctx)
	if err != nil {
		t.Fatalf("ReapIdle(2): %v", err)
	}
	if reaped2 != 1 {
		t.Fatalf("expected sStaleStreaming to expire once HTTP conns dropped to 0, got reaped=%d", reaped2)
	}

	gotStreamingAfter, err := fix.store.GetPlaybackSession(ctx, sStaleStreaming.ID)
	if err != nil {
		t.Fatalf("GetPlaybackSession(sStaleStreaming after): %v", err)
	}
	if gotStreamingAfter.State != "expired" {
		t.Fatalf("expected expired state, got %q", gotStreamingAfter.State)
	}
}

func TestStartReaperExpiresIdleSessionsAndStopsOnCancel(t *testing.T) {
	ctx := context.Background()
	fix := setupFixture(t, 10, 10, 10)
	conns := newMockConnTracker()
	qm := quota.NewManager(fix.store, conns, 50*time.Millisecond)

	sess := fix.newSession()
	if _, err := qm.Reserve(ctx, sess); err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if _, err := fix.store.Writer().ExecContext(ctx,
		`UPDATE playback_sessions SET last_heartbeat_at = ? WHERE id = ?`,
		time.Now().UTC().Add(-1*time.Minute), sess.ID,
	); err != nil {
		t.Fatalf("backdate heartbeat: %v", err)
	}

	reaperCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	qm.StartReaper(reaperCtx, 15*time.Millisecond)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		got, err := fix.store.GetPlaybackSession(ctx, sess.ID)
		if err != nil {
			t.Fatalf("GetPlaybackSession: %v", err)
		}
		if got.State == "expired" {
			cancel()
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for StartReaper to expire idle session")
}

func TestSummaryLocalTrackedScopeAndCounts(t *testing.T) {
	ctx := context.Background()
	fix := setupFixture(t, 10, 10, 10)
	conns := newMockConnTracker()
	qm := quota.NewManager(fix.store, conns, 0) // also tests default idleTimeout

	// Register a second device and backdate it past the 5m onlineWindow.
	offlineDev, err := fix.store.UpsertDevice(ctx, &storage.Device{
		UserID:         fix.userID,
		ClientDeviceID: "dev-client-offline",
		DeviceName:     "Old iPad",
		ClientName:     "VidHub",
		ClientVersion:  "1.0",
	})
	if err != nil {
		t.Fatalf("UpsertDevice(offline): %v", err)
	}
	if _, err := fix.store.Writer().ExecContext(ctx,
		`UPDATE devices SET last_seen_at = ? WHERE id = ?`,
		time.Now().UTC().Add(-10*time.Minute), offlineDev.ID,
	); err != nil {
		t.Fatalf("backdate device: %v", err)
	}

	// Reserve 1 playback session that opens 3 parallel HTTP Range connections.
	sess := fix.newSession()
	if _, err := qm.Reserve(ctx, sess); err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	conns.Set(sess.ID, 3)

	sum, err := qm.Summary(ctx)
	if err != nil {
		t.Fatalf("Summary: %v", err)
	}
	if sum.Scope != "local_tracked" {
		t.Fatalf("expected Scope local_tracked, got %q", sum.Scope)
	}
	if sum.RegisteredDevices != 2 {
		t.Fatalf("expected RegisteredDevices=2, got %d", sum.RegisteredDevices)
	}
	if sum.OnlineDevices != 1 {
		t.Fatalf("expected OnlineDevices=1, got %d", sum.OnlineDevices)
	}
	if sum.ActivePlaybackSessions != 1 {
		t.Fatalf("expected ActivePlaybackSessions=1, got %d", sum.ActivePlaybackSessions)
	}
	if sum.ActiveHTTPConnections != 3 {
		t.Fatalf("expected ActiveHTTPConnections=3, got %d", sum.ActiveHTTPConnections)
	}

	raw, err := json.Marshal(sum)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if decoded["scope"] != "local_tracked" {
		t.Fatalf("expected json scope=local_tracked, got %v", decoded["scope"])
	}
	if decoded["active_http_connections"] != float64(3) {
		t.Fatalf("expected json active_http_connections=3, got %v", decoded["active_http_connections"])
	}

	// Verify nil ConnTracker does not panic.
	qmNil := quota.NewManager(fix.store, nil, 0)
	sumNil, err := qmNil.Summary(ctx)
	if err != nil {
		t.Fatalf("Summary(nil conns): %v", err)
	}
	if sumNil.Scope != "local_tracked" || sumNil.ActiveHTTPConnections != 0 {
		t.Fatalf("unexpected summary with nil tracker: %+v", sumNil)
	}
}

func TestHeartbeatAndReleaseEdgeCases(t *testing.T) {
	ctx := context.Background()
	fix := setupFixture(t, 10, 10, 10)
	qm := quota.NewManager(fix.store, nil, 3*time.Minute)

	if _, err := qm.Reserve(ctx, nil); err == nil {
		t.Fatalf("expected error reserving nil session")
	}

	sess := fix.newSession()
	if _, err := qm.Reserve(ctx, sess); err != nil {
		t.Fatalf("Reserve: %v", err)
	}

	// Heartbeat with negative addBytes should clamp to 0; negative posTicks preserves position.
	if _, err := qm.Heartbeat(ctx, sess.ID, "active", 12345, 500); err != nil {
		t.Fatalf("Heartbeat 1: %v", err)
	}
	if _, err := qm.Heartbeat(ctx, sess.ID, "", -1, -999); err != nil {
		t.Fatalf("Heartbeat 2: %v", err)
	}

	got, err := fix.store.GetPlaybackSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetPlaybackSession: %v", err)
	}
	if got.State != "active" || got.PositionTicks != 12345 || got.BytesSent != 500 {
		t.Fatalf("unexpected session after heartbeats: state=%q pos=%d bytes=%d", got.State, got.PositionTicks, got.BytesSent)
	}

	// Release with empty finalState defaults to "stopped" and preserves ticks when posTicks < 0.
	if transitioned, err := qm.Release(ctx, sess.ID, "", -1); err != nil || !transitioned {
		t.Fatalf("Release: transitioned=%v err=%v", transitioned, err)
	}
	gotEnded, err := fix.store.GetPlaybackSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetPlaybackSession(ended): %v", err)
	}
	if gotEnded.State != "stopped" || gotEnded.PositionTicks != 12345 || gotEnded.EndedAt == nil {
		t.Fatalf("unexpected ended session: state=%q pos=%d ended=%v", gotEnded.State, gotEnded.PositionTicks, gotEnded.EndedAt)
	}

	// Nonexistent session release returns storage.ErrNotFound.
	if _, err := qm.Release(ctx, "missing-id", "stopped", 0); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expected storage.ErrNotFound, got %v", err)
	}
}

func TestReapIdleExpiresUnstartedReservedSessionsFaster(t *testing.T) {
	ctx := context.Background()
	fix := setupFixture(t, 10, 10, 10)
	conns := newMockConnTracker()
	qm := quota.NewManager(fix.store, conns, 3*time.Minute)

	sReservedZero := fix.newSession()
	sActive := fix.newSession()
	if _, err := qm.Reserve(ctx, sReservedZero); err != nil {
		t.Fatalf("Reserve sReservedZero: %v", err)
	}
	if _, err := qm.Reserve(ctx, sActive); err != nil {
		t.Fatalf("Reserve sActive: %v", err)
	}
	if _, err := qm.Heartbeat(ctx, sActive.ID, "active", 1000, 2048); err != nil {
		t.Fatalf("Heartbeat sActive: %v", err)
	}

	// Backdate both sessions to 60s ago: past the 45s reserved-0-bytes timeout, well within 3m active timeout.
	past60s := time.Now().UTC().Add(-60 * time.Second)
	if _, err := fix.store.Writer().ExecContext(ctx,
		`UPDATE playback_sessions SET last_heartbeat_at = ? WHERE id IN (?, ?)`,
		past60s, sReservedZero.ID, sActive.ID,
	); err != nil {
		t.Fatalf("backdate sessions: %v", err)
	}

	reaped, err := qm.ReapIdle(ctx)
	if err != nil {
		t.Fatalf("ReapIdle: %v", err)
	}
	if reaped != 1 {
		t.Fatalf("expected exactly 1 unstarted reserved session expired, got %d", reaped)
	}

	gotRes, _ := fix.store.GetPlaybackSession(ctx, sReservedZero.ID)
	gotAct, _ := fix.store.GetPlaybackSession(ctx, sActive.ID)
	if gotRes.State != "expired" {
		t.Fatalf("expected sReservedZero expired, got %q", gotRes.State)
	}
	if gotAct.State != "active" {
		t.Fatalf("expected sActive still active, got %q", gotAct.State)
	}
}
