package session_test

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"relay/internal/quota"
	"relay/internal/session"
	"relay/internal/storage"
	"relay/migrations"
)

type sessionFixture struct {
	store             *storage.Store
	qm                *quota.Manager
	sm                *session.Manager
	aliceID           string
	bobID             string
	aliceDeviceID     string
	upstreamID        string
	upstreamAccountID string
	itemAID           string
	itemBID           string
	msA1ID            string
	msA2ID            string
	msB1ID            string
}

func setupSessionFixture(t *testing.T, maxSessions int) *sessionFixture {
	t.Helper()
	ctx := context.Background()

	dbPath := filepath.Join(t.TempDir(), "relay-session-test.db")
	store, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if err := store.Migrate(ctx, migrations.FS); err != nil {
		t.Fatalf("store.Migrate: %v", err)
	}

	alice := &storage.User{
		Username:              "alice",
		DisplayName:           "Alice",
		PasswordHash:          "hash-a",
		Role:                  "user",
		Enabled:               true,
		MaxConcurrentSessions: maxSessions,
		MaxDevices:            10,
	}
	if err := store.CreateUser(ctx, alice); err != nil {
		t.Fatalf("CreateUser(alice): %v", err)
	}

	bob := &storage.User{
		Username:              "bob",
		DisplayName:           "Bob",
		PasswordHash:          "hash-b",
		Role:                  "user",
		Enabled:               true,
		MaxConcurrentSessions: maxSessions,
		MaxDevices:            10,
	}
	if err := store.CreateUser(ctx, bob); err != nil {
		t.Fatalf("CreateUser(bob): %v", err)
	}

	aliceDev, err := store.UpsertDevice(ctx, &storage.Device{
		UserID:         alice.ID,
		ClientDeviceID: "alice-infuse-1",
		DeviceName:     "Alice Apple TV",
		ClientName:     "Infuse",
		ClientVersion:  "8.0",
	})
	if err != nil {
		t.Fatalf("UpsertDevice: %v", err)
	}

	up := &storage.Upstream{
		Name:                "upstream-primary",
		BaseURL:             "https://emby.example.com",
		Enabled:             true,
		MaxPlaybackSessions: maxSessions,
	}
	if err := store.CreateUpstream(ctx, up); err != nil {
		t.Fatalf("CreateUpstream: %v", err)
	}

	acc := &storage.UpstreamAccount{
		UpstreamID:          up.ID,
		Label:               "alice-up-account",
		AuthMode:            "user_binding",
		OwnerUserID:         &alice.ID,
		UpstreamUsername:    "alice_up",
		Enabled:             true,
		MaxPlaybackSessions: maxSessions,
	}
	if err := store.CreateUpstreamAccount(ctx, acc, nil); err != nil {
		t.Fatalf("CreateUpstreamAccount: %v", err)
	}

	itemA, err := store.ResolveOrCreateVirtualItem(ctx, up.ID, "up-item-A", "lib-1", &storage.VirtualItem{
		ItemType:     "Movie",
		Title:        "Movie A",
		RuntimeTicks: 10_000_000,
	})
	if err != nil {
		t.Fatalf("ResolveOrCreateVirtualItem(A): %v", err)
	}
	itemB, err := store.ResolveOrCreateVirtualItem(ctx, up.ID, "up-item-B", "lib-1", &storage.VirtualItem{
		ItemType:     "Movie",
		Title:        "Movie B",
		RuntimeTicks: 20_000_000,
	})
	if err != nil {
		t.Fatalf("ResolveOrCreateVirtualItem(B): %v", err)
	}

	msA1, err := store.UpsertMediaSource(ctx, &storage.MediaSourceRecord{
		VirtualItemID:         itemA,
		UpstreamID:            up.ID,
		UpstreamItemID:        "up-item-A",
		UpstreamMediaSourceID: "up-ms-A1",
		Container:             "mkv",
	})
	if err != nil {
		t.Fatalf("UpsertMediaSource(A1): %v", err)
	}
	msA2, err := store.UpsertMediaSource(ctx, &storage.MediaSourceRecord{
		VirtualItemID:         itemA,
		UpstreamID:            up.ID,
		UpstreamItemID:        "up-item-A",
		UpstreamMediaSourceID: "up-ms-A2",
		Container:             "mp4",
	})
	if err != nil {
		t.Fatalf("UpsertMediaSource(A2): %v", err)
	}
	msB1, err := store.UpsertMediaSource(ctx, &storage.MediaSourceRecord{
		VirtualItemID:         itemB,
		UpstreamID:            up.ID,
		UpstreamItemID:        "up-item-B",
		UpstreamMediaSourceID: "up-ms-B1",
		Container:             "mkv",
	})
	if err != nil {
		t.Fatalf("UpsertMediaSource(B1): %v", err)
	}

	qm := quota.NewManager(store, nil, 3*time.Minute)
	sm := session.NewManager(store, qm)

	return &sessionFixture{
		store:             store,
		qm:                qm,
		sm:                sm,
		aliceID:           alice.ID,
		bobID:             bob.ID,
		aliceDeviceID:     aliceDev.ID,
		upstreamID:        up.ID,
		upstreamAccountID: acc.ID,
		itemAID:           itemA,
		itemBID:           itemB,
		msA1ID:            msA1.ID,
		msA2ID:            msA2.ID,
		msB1ID:            msB1.ID,
	}
}

func (f *sessionFixture) newAliceSession() *storage.PlaybackSession {
	return &storage.PlaybackSession{
		UserID:                f.aliceID,
		DeviceID:              f.aliceDeviceID,
		VirtualItemID:         f.itemAID,
		VirtualMediaSourceID:  f.msA1ID,
		UpstreamID:            f.upstreamID,
		UpstreamAccountID:     f.upstreamAccountID,
		UpstreamItemID:        "up-item-A",
		UpstreamMediaSourceID: "up-ms-A1",
		StreamContainer:       "mkv",
		ItemTitle:             "Movie A",
		RuntimeTicks:          10_000_000,
	}
}

func TestValidateStreamAccessAffinityAndCrossUserIsolation(t *testing.T) {
	ctx := context.Background()
	fix := setupSessionFixture(t, 5)

	created, err := fix.sm.CreateBoundSession(ctx, fix.newAliceSession())
	if err != nil {
		t.Fatalf("CreateBoundSession: %v", err)
	}
	if created.ID == "" || created.State != "reserved" {
		t.Fatalf("unexpected created session: id=%q state=%q", created.ID, created.State)
	}

	// 1. Exact owner + exact device + exact item + exact media source succeeds.
	got, err := fix.sm.ValidateStreamAccess(ctx, created.ID, fix.aliceID, fix.aliceDeviceID, fix.itemAID, fix.msA1ID)
	if err != nil {
		t.Fatalf("ValidateStreamAccess(valid): %v", err)
	}
	if got.ID != created.ID || got.UpstreamMediaSourceID != "up-ms-A1" {
		t.Fatalf("unexpected validated session: %+v", got)
	}

	// 1b. Different device ID of same user must fail with ErrSessionForbidden.
	if _, err := fix.sm.ValidateStreamAccess(ctx, created.ID, fix.aliceID, "other-device-id", fix.itemAID, fix.msA1ID); !errors.Is(err, session.ErrSessionForbidden) {
		t.Fatalf("expected ErrSessionForbidden for mismatched deviceID, got %v", err)
	}

	// 2. Empty optional filters succeed when provided binding matches.
	if _, err := fix.sm.ValidateStreamAccess(ctx, created.ID, fix.aliceID, fix.aliceDeviceID, "", fix.msA1ID); err != nil {
		t.Fatalf("ValidateStreamAccess(empty itemID): %v", err)
	}
	if _, err := fix.sm.ValidateStreamAccess(ctx, created.ID, fix.aliceID, fix.aliceDeviceID, fix.itemAID, ""); err != nil {
		t.Fatalf("ValidateStreamAccess(empty mediaSourceID): %v", err)
	}
	if _, err := fix.sm.ValidateStreamAccess(ctx, created.ID, fix.aliceID, "", "", ""); err != nil {
		t.Fatalf("ValidateStreamAccess(all optional empty): %v", err)
	}

	// 3. Cross-user session hijacking attempt must fail with ErrSessionForbidden.
	if _, err := fix.sm.ValidateStreamAccess(ctx, created.ID, fix.bobID, fix.aliceDeviceID, fix.itemAID, fix.msA1ID); !errors.Is(err, session.ErrSessionForbidden) {
		t.Fatalf("expected ErrSessionForbidden for bob hijacking alice session, got %v", err)
	}
	if _, err := fix.sm.ValidateStreamAccess(ctx, created.ID, "", fix.aliceDeviceID, fix.itemAID, fix.msA1ID); !errors.Is(err, session.ErrSessionForbidden) {
		t.Fatalf("expected ErrSessionForbidden for empty userID, got %v", err)
	}

	// 4. Splicing a different virtualItemID on the same PlaySessionId must fail with ErrSessionAffinityMismatch.
	if _, err := fix.sm.ValidateStreamAccess(ctx, created.ID, fix.aliceID, fix.aliceDeviceID, fix.itemBID, fix.msA1ID); !errors.Is(err, session.ErrSessionAffinityMismatch) {
		t.Fatalf("expected ErrSessionAffinityMismatch for mismatched virtualItemID, got %v", err)
	}

	// 5. Splicing a different virtualMediaSourceID (e.g., 1080p vs 4K encode) must fail with ErrSessionAffinityMismatch.
	if _, err := fix.sm.ValidateStreamAccess(ctx, created.ID, fix.aliceID, fix.aliceDeviceID, fix.itemAID, fix.msA2ID); !errors.Is(err, session.ErrSessionAffinityMismatch) {
		t.Fatalf("expected ErrSessionAffinityMismatch for mismatched virtualMediaSourceID, got %v", err)
	}

	// 6. Unknown or empty session ID returns ErrSessionNotFound.
	if _, err := fix.sm.ValidateStreamAccess(ctx, "nonexistent", fix.aliceID, fix.aliceDeviceID, fix.itemAID, fix.msA1ID); !errors.Is(err, session.ErrSessionNotFound) {
		t.Fatalf("expected ErrSessionNotFound, got %v", err)
	}
	if _, err := fix.sm.ValidateStreamAccess(ctx, "", fix.aliceID, fix.aliceDeviceID, fix.itemAID, fix.msA1ID); !errors.Is(err, session.ErrSessionNotFound) {
		t.Fatalf("expected ErrSessionNotFound for empty sessionID, got %v", err)
	}

	// 7. After termination, active stream lease is canceled and owner gets ErrSessionInactive while another user still gets ErrSessionForbidden.
	streamCtx, release := fix.sm.RegisterStream(created.ID, ctx)
	defer release()
	if err := fix.sm.Terminate(ctx, created.ID); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	if streamCtx.Err() == nil {
		t.Fatalf("expected Terminate to immediately cancel active stream lease context")
	}
	if _, err := fix.sm.ValidateStreamAccess(ctx, created.ID, fix.aliceID, fix.aliceDeviceID, fix.itemAID, fix.msA1ID); !errors.Is(err, session.ErrSessionInactive) {
		t.Fatalf("expected ErrSessionInactive after terminate, got %v", err)
	}
	if _, err := fix.sm.ValidateStreamAccess(ctx, created.ID, fix.bobID, fix.aliceDeviceID, fix.itemAID, fix.msA1ID); !errors.Is(err, session.ErrSessionForbidden) {
		t.Fatalf("expected ErrSessionForbidden for bob even on terminated session, got %v", err)
	}
}

func TestSessionLifecyclePlayingProgressTouchAndStop(t *testing.T) {
	ctx := context.Background()
	fix := setupSessionFixture(t, 1)

	sess, err := fix.sm.CreateBoundSession(ctx, fix.newAliceSession())
	if err != nil {
		t.Fatalf("CreateBoundSession: %v", err)
	}

	// Quota limit is 1, so a second bound session for a different item must fail until stopped.
	other := fix.newAliceSession()
	other.VirtualItemID = fix.itemBID
	other.VirtualMediaSourceID = fix.msB1ID
	other.UpstreamItemID = "up-item-B"
	other.UpstreamMediaSourceID = "up-ms-B1"
	other.ItemTitle = "Movie B"
	if _, err := fix.sm.CreateBoundSession(ctx, other); !errors.Is(err, storage.ErrQuotaExceeded) {
		t.Fatalf("expected storage.ErrQuotaExceeded, got %v", err)
	}

	// TouchStreamActivity marks session active and accumulates bytes without clearing position.
	if err := fix.sm.TouchStreamActivity(ctx, sess.ID, 65536); err != nil {
		t.Fatalf("TouchStreamActivity(1): %v", err)
	}

	playing, err := fix.sm.MarkPlaying(ctx, sess.ID, fix.aliceID, 1_500_000)
	if err != nil {
		t.Fatalf("MarkPlaying: %v", err)
	}
	if playing.State != "active" || playing.PositionTicks != 1_500_000 || playing.BytesSent != 65536 {
		t.Fatalf("unexpected MarkPlaying result: state=%q pos=%d bytes=%d", playing.State, playing.PositionTicks, playing.BytesSent)
	}

	// Another streaming touch must preserve PositionTicks while adding bytes.
	if err := fix.sm.TouchStreamActivity(ctx, sess.ID, 65536); err != nil {
		t.Fatalf("TouchStreamActivity(2): %v", err)
	}
	afterTouch, err := fix.store.GetPlaybackSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetPlaybackSession: %v", err)
	}
	if afterTouch.BytesSent != 131072 || afterTouch.PositionTicks != 1_500_000 {
		t.Fatalf("expected BytesSent=131072 and PositionTicks=1500000, got bytes=%d pos=%d", afterTouch.BytesSent, afterTouch.PositionTicks)
	}

	// Bob cannot mark playing, report progress, or stop Alice's session.
	if _, err := fix.sm.MarkPlaying(ctx, sess.ID, fix.bobID, 0); !errors.Is(err, session.ErrSessionForbidden) {
		t.Fatalf("expected ErrSessionForbidden on bob MarkPlaying, got %v", err)
	}
	if _, err := fix.sm.ReportProgress(ctx, sess.ID, fix.bobID, 2_000_000, true); !errors.Is(err, session.ErrSessionForbidden) {
		t.Fatalf("expected ErrSessionForbidden on bob ReportProgress, got %v", err)
	}
	if _, err := fix.sm.Stop(ctx, sess.ID, fix.bobID, 2_000_000); !errors.Is(err, session.ErrSessionForbidden) {
		t.Fatalf("expected ErrSessionForbidden on bob Stop, got %v", err)
	}

	// ReportProgress paused=true transitions to paused and records resume progress.
	paused, err := fix.sm.ReportProgress(ctx, sess.ID, fix.aliceID, 4_500_000, true)
	if err != nil {
		t.Fatalf("ReportProgress(paused): %v", err)
	}
	if paused.State != "paused" || paused.PositionTicks != 4_500_000 {
		t.Fatalf("expected paused at 4500000, got state=%q pos=%d", paused.State, paused.PositionTicks)
	}
	// Stream access remains valid while paused.
	if _, err := fix.sm.ValidateStreamAccess(ctx, sess.ID, fix.aliceID, fix.aliceDeviceID, fix.itemAID, fix.msA1ID); err != nil {
		t.Fatalf("ValidateStreamAccess while paused: %v", err)
	}

	histMid, err := fix.store.GetPlaybackHistory(ctx, fix.aliceID, fix.itemAID)
	if err != nil {
		t.Fatalf("GetPlaybackHistory(mid): %v", err)
	}
	if histMid.PositionTicks != 4_500_000 || histMid.Played || histMid.PlayCount != 0 {
		t.Fatalf("unexpected mid playback history: %+v", histMid)
	}

	// Resume playing via ReportProgress paused=false.
	resumed, err := fix.sm.ReportProgress(ctx, sess.ID, fix.aliceID, 6_000_000, false)
	if err != nil {
		t.Fatalf("ReportProgress(resumed): %v", err)
	}
	if resumed.State != "active" || resumed.PositionTicks != 6_000_000 {
		t.Fatalf("expected active at 6000000, got state=%q pos=%d", resumed.State, resumed.PositionTicks)
	}

	// Stop at 95% completion marks played=true, play_count=1, and releases quota.
	stopped, err := fix.sm.Stop(ctx, sess.ID, fix.aliceID, 9_500_000)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if stopped.State != "stopped" || stopped.PositionTicks != 9_500_000 || stopped.EndedAt == nil {
		t.Fatalf("unexpected stopped session: state=%q pos=%d ended=%v", stopped.State, stopped.PositionTicks, stopped.EndedAt)
	}

	histDone, err := fix.store.GetPlaybackHistory(ctx, fix.aliceID, fix.itemAID)
	if err != nil {
		t.Fatalf("GetPlaybackHistory(done): %v", err)
	}
	if histDone.PositionTicks != 9_500_000 || !histDone.Played || histDone.PlayCount != 1 {
		t.Fatalf("unexpected completed playback history: %+v", histDone)
	}

	// Duplicate Stop must be idempotent and must not double-increment PlayCount.
	if _, err := fix.sm.Stop(ctx, sess.ID, fix.aliceID, 9_500_000); err != nil {
		t.Fatalf("duplicate Stop: %v", err)
	}
	histAfterDup, err := fix.store.GetPlaybackHistory(ctx, fix.aliceID, fix.itemAID)
	if err != nil {
		t.Fatalf("GetPlaybackHistory(after dup): %v", err)
	}
	if histAfterDup.PlayCount != 1 {
		t.Fatalf("expected PlayCount=1 after duplicate stop, got %d", histAfterDup.PlayCount)
	}

	// Stopped session cannot be marked playing or updated via progress.
	if _, err := fix.sm.MarkPlaying(ctx, sess.ID, fix.aliceID, 0); !errors.Is(err, session.ErrSessionInactive) {
		t.Fatalf("expected ErrSessionInactive on MarkPlaying after stop, got %v", err)
	}
	if _, err := fix.sm.ReportProgress(ctx, sess.ID, fix.aliceID, 100, false); !errors.Is(err, session.ErrSessionInactive) {
		t.Fatalf("expected ErrSessionInactive on ReportProgress after stop, got %v", err)
	}

	// Quota slot is free again, so creating a new bound session succeeds.
	nextSess, err := fix.sm.CreateBoundSession(ctx, fix.newAliceSession())
	if err != nil {
		t.Fatalf("CreateBoundSession after stop: %v", err)
	}
	// Stopping with posTicks < 0 preserves last known position.
	if _, err := fix.sm.ReportProgress(ctx, nextSess.ID, fix.aliceID, 2_500_000, false); err != nil {
		t.Fatalf("ReportProgress(nextSess): %v", err)
	}
	stoppedNeg, err := fix.sm.Stop(ctx, nextSess.ID, fix.aliceID, -1)
	if err != nil {
		t.Fatalf("Stop(-1): %v", err)
	}
	if stoppedNeg.PositionTicks != 2_500_000 {
		t.Fatalf("expected preserved PositionTicks=2500000, got %d", stoppedNeg.PositionTicks)
	}
}

func TestCreateBoundSessionReplacesSameItemReservation(t *testing.T) {
	ctx := context.Background()
	fix := setupSessionFixture(t, 1)

	first, err := fix.sm.CreateBoundSession(ctx, fix.newAliceSession())
	if err != nil {
		t.Fatalf("CreateBoundSession(first): %v", err)
	}
	second, err := fix.sm.CreateBoundSession(ctx, fix.newAliceSession())
	if err != nil {
		t.Fatalf("CreateBoundSession(second same item): %v", err)
	}
	if second.ID == first.ID {
		t.Fatalf("expected a new session id, got %q", second.ID)
	}
	got, err := fix.store.GetPlaybackSession(ctx, first.ID)
	if err != nil {
		t.Fatalf("GetPlaybackSession(first): %v", err)
	}
	if got.State != "stopped" {
		t.Fatalf("replaced session state=%q, want stopped", got.State)
	}
}

func TestTerminateAndTerminateByUser(t *testing.T) {
	ctx := context.Background()
	fix := setupSessionFixture(t, 1)

	sess, err := fix.sm.CreateBoundSession(ctx, fix.newAliceSession())
	if err != nil {
		t.Fatalf("CreateBoundSession: %v", err)
	}
	if _, err := fix.sm.MarkPlaying(ctx, sess.ID, fix.aliceID, 3_333_333); err != nil {
		t.Fatalf("MarkPlaying: %v", err)
	}

	// Bob cannot terminate Alice's session.
	if err := fix.sm.TerminateByUser(ctx, sess.ID, fix.bobID); !errors.Is(err, session.ErrSessionForbidden) {
		t.Fatalf("expected ErrSessionForbidden for bob TerminateByUser, got %v", err)
	}
	// Session must still be active.
	stillActive, err := fix.store.GetPlaybackSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetPlaybackSession: %v", err)
	}
	if stillActive.State != "active" {
		t.Fatalf("expected session to remain active after forbidden terminate, got %q", stillActive.State)
	}

	// Alice terminates her own session.
	if err := fix.sm.TerminateByUser(ctx, sess.ID, fix.aliceID); err != nil {
		t.Fatalf("TerminateByUser(alice): %v", err)
	}
	terminated, err := fix.store.GetPlaybackSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetPlaybackSession(terminated): %v", err)
	}
	if terminated.State != "terminated" || terminated.PositionTicks != 3_333_333 || terminated.EndedAt == nil {
		t.Fatalf("unexpected terminated session: state=%q pos=%d ended=%v", terminated.State, terminated.PositionTicks, terminated.EndedAt)
	}

	// Quota slot is freed; create another session and terminate via admin Terminate.
	sess2, err := fix.sm.CreateBoundSession(ctx, fix.newAliceSession())
	if err != nil {
		t.Fatalf("CreateBoundSession(2): %v", err)
	}
	if err := fix.sm.Terminate(ctx, sess2.ID); err != nil {
		t.Fatalf("Terminate(admin): %v", err)
	}
	terminated2, err := fix.store.GetPlaybackSession(ctx, sess2.ID)
	if err != nil {
		t.Fatalf("GetPlaybackSession(2): %v", err)
	}
	if terminated2.State != "terminated" {
		t.Fatalf("expected state terminated, got %q", terminated2.State)
	}

	// Missing sessions return ErrSessionNotFound.
	if err := fix.sm.Terminate(ctx, "missing"); !errors.Is(err, session.ErrSessionNotFound) {
		t.Fatalf("expected ErrSessionNotFound on Terminate(missing), got %v", err)
	}
	if err := fix.sm.Terminate(ctx, ""); !errors.Is(err, session.ErrSessionNotFound) {
		t.Fatalf("expected ErrSessionNotFound on Terminate(empty), got %v", err)
	}
	if err := fix.sm.TerminateByUser(ctx, "missing", fix.aliceID); !errors.Is(err, session.ErrSessionNotFound) {
		t.Fatalf("expected ErrSessionNotFound on TerminateByUser(missing), got %v", err)
	}
}

func TestConcurrentStreamValidationAndActivityRace(t *testing.T) {
	ctx := context.Background()
	fix := setupSessionFixture(t, 5)

	sess, err := fix.sm.CreateBoundSession(ctx, fix.newAliceSession())
	if err != nil {
		t.Fatalf("CreateBoundSession: %v", err)
	}

	const workers = 8
	start := make(chan struct{})
	errCh := make(chan error, workers*2)
	var wg sync.WaitGroup

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			if _, err := fix.sm.ValidateStreamAccess(ctx, sess.ID, fix.aliceID, fix.aliceDeviceID, fix.itemAID, fix.msA1ID); err != nil {
				errCh <- err
				return
			}
			if err := fix.sm.TouchStreamActivity(ctx, sess.ID, 65536); err != nil {
				errCh <- err
				return
			}
		}(i)
	}

	close(start)
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent stream error: %v", err)
	}

	got, err := fix.store.GetPlaybackSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetPlaybackSession: %v", err)
	}
	if got.State != "active" {
		t.Fatalf("expected active state, got %q", got.State)
	}
	if got.BytesSent != workers*65536 {
		t.Fatalf("expected BytesSent=%d, got %d", workers*65536, got.BytesSent)
	}
}
