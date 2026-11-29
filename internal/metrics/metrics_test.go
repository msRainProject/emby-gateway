package metrics

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"relay/internal/storage"
	"relay/migrations"
)

func openTestStore(t *testing.T) *storage.Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "metrics_test.db")
	store, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("open test store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if err := store.Migrate(context.Background(), migrations.FS); err != nil {
		t.Fatalf("migrate test store: %v", err)
	}
	return store
}

type trafficRow struct {
	BucketStart       time.Time
	UserID            string
	UpstreamID        string
	UpstreamAccountID string
	BytesIn           int64
	BytesOut          int64
	RequestsCount     int64
	PeakBPS           int64
}

func queryAllTrafficRows(t *testing.T, store *storage.Store) []trafficRow {
	t.Helper()
	rows, err := store.Reader().QueryContext(context.Background(), `
		SELECT bucket_start, user_id, upstream_id, upstream_account_id, bytes_in, bytes_out, requests_count, peak_bps
		FROM traffic_records
		ORDER BY bucket_start ASC, user_id ASC, upstream_id ASC, upstream_account_id ASC`)
	if err != nil {
		t.Fatalf("query traffic_records: %v", err)
	}
	defer rows.Close()

	var out []trafficRow
	for rows.Next() {
		var r trafficRow
		if err := rows.Scan(
			&r.BucketStart, &r.UserID, &r.UpstreamID, &r.UpstreamAccountID,
			&r.BytesIn, &r.BytesOut, &r.RequestsCount, &r.PeakBPS,
		); err != nil {
			t.Fatalf("scan traffic_records: %v", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows err: %v", err)
	}
	return out
}

func TestSnapshotJSONTags(t *testing.T) {
	c := NewCollector(nil, time.Second)
	c.IncHTTPConn("sess-1")
	c.IncHTTPConn("sess-1")
	c.RecordBytes(TrafficKey{UserID: "u1"}, 100, 250, true)
	c.sampleTick()

	snap := c.Snapshot()
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}

	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal snapshot json: %v", err)
	}

	expectedKeys := []string{
		"current_in_bps",
		"current_out_bps",
		"active_http_connections",
		"session_connections",
		"timestamp",
	}
	for _, k := range expectedKeys {
		if _, ok := decoded[k]; !ok {
			t.Fatalf("missing expected json key %q in %s", k, string(raw))
		}
	}
	if int64(decoded["current_in_bps"].(float64)) != 800 {
		t.Fatalf("expected current_in_bps=800, got %v", decoded["current_in_bps"])
	}
	if int64(decoded["current_out_bps"].(float64)) != 2000 {
		t.Fatalf("expected current_out_bps=2000, got %v", decoded["current_out_bps"])
	}
	if int64(decoded["active_http_connections"].(float64)) != 2 {
		t.Fatalf("expected active_http_connections=2, got %v", decoded["active_http_connections"])
	}
}

func TestHTTPConnectionTracking(t *testing.T) {
	c := NewCollector(nil, time.Second)

	// Multiple Range requests on the same playback session.
	c.IncHTTPConn("play-1")
	c.IncHTTPConn("play-1")
	c.IncHTTPConn("play-1")
	c.IncHTTPConn("play-2")
	c.IncHTTPConn("")

	if got := c.SessionHTTPConns("play-1"); got != 3 {
		t.Fatalf("expected play-1 conns=3, got %d", got)
	}
	if got := c.SessionHTTPConns("play-2"); got != 1 {
		t.Fatalf("expected play-2 conns=1, got %d", got)
	}
	if got := c.SessionHTTPConns(""); got != 1 {
		t.Fatalf("expected unscoped conns=1, got %d", got)
	}
	if got := c.TotalHTTPConns(); got != 5 {
		t.Fatalf("expected total conns=5, got %d", got)
	}

	// Decrementing a non-existent session must not affect totals or active sessions.
	c.DecHTTPConn("does-not-exist")
	if got := c.TotalHTTPConns(); got != 5 {
		t.Fatalf("unexpected total change after unknown dec: %d", got)
	}

	// Drain play-2 to 0 -> map entry must be deleted and floor at 0.
	c.DecHTTPConn("play-2")
	c.DecHTTPConn("play-2") // extra decrement must floor at 0
	if got := c.SessionHTTPConns("play-2"); got != 0 {
		t.Fatalf("expected play-2 conns=0, got %d", got)
	}
	if got := c.TotalHTTPConns(); got != 4 {
		t.Fatalf("expected total conns=4, got %d", got)
	}

	snap := c.Snapshot()
	if _, exists := snap.SessionConnections["play-2"]; exists {
		t.Fatalf("expected play-2 to be deleted from session_connections map")
	}
	if snap.SessionConnections["play-1"] != 3 {
		t.Fatalf("expected play-1=3 in snapshot, got %d", snap.SessionConnections["play-1"])
	}

	// Mutating Snapshot map must not mutate collector state.
	snap.SessionConnections["play-1"] = 999
	snap.SessionConnections["injected"] = 42
	if got := c.SessionHTTPConns("play-1"); got != 3 {
		t.Fatalf("snapshot mutation leaked into collector: %d", got)
	}
	if got := c.SessionHTTPConns("injected"); got != 0 {
		t.Fatalf("injected key leaked into collector: %d", got)
	}

	// Drain remaining connections completely and verify floor at 0.
	c.DecHTTPConn("play-1")
	c.DecHTTPConn("play-1")
	c.DecHTTPConn("play-1")
	c.DecHTTPConn("")
	c.DecHTTPConn("") // extra
	if got := c.TotalHTTPConns(); got != 0 {
		t.Fatalf("expected total conns=0, got %d", got)
	}
	if len(c.Snapshot().SessionConnections) != 0 {
		t.Fatalf("expected empty session map, got %v", c.Snapshot().SessionConnections)
	}
}

func TestRecordBytesBatchAggregationAndFlush(t *testing.T) {
	store := openTestStore(t)
	c := NewCollector(store, time.Minute)

	baseTime := time.Date(2026, 6, 15, 10, 20, 15, 0, time.UTC)
	var clockMu sync.Mutex
	now := baseTime
	c.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	k1 := TrafficKey{UserID: "u1", UpstreamID: "up1", UpstreamAccountID: "acc1"}
	k2 := TrafficKey{UserID: "u2", UpstreamID: "up1", UpstreamAccountID: "acc2"}

	// Simulate 100 packets in minute 10:20 — must stay in memory, never writing per packet.
	for i := 0; i < 100; i++ {
		c.RecordBytes(k1, 64, 1024, i == 0)
	}
	c.RecordBytes(k2, 500, 2000, true)

	if rows := queryAllTrafficRows(t, store); len(rows) != 0 {
		t.Fatalf("expected 0 SQLite rows before Flush, got %d", len(rows))
	}

	// Advance into next minute bucket (10:21).
	clockMu.Lock()
	now = baseTime.Add(time.Minute)
	clockMu.Unlock()
	c.RecordBytes(k1, 10, 200, true)

	if err := c.Flush(context.Background()); err != nil {
		t.Fatalf("first flush failed: %v", err)
	}

	rows := queryAllTrafficRows(t, store)
	if len(rows) != 3 {
		t.Fatalf("expected 3 aggregated bucket rows, got %d: %+v", len(rows), rows)
	}

	// Row 0: 10:20 u1
	if !rows[0].BucketStart.Equal(time.Date(2026, 6, 15, 10, 20, 0, 0, time.UTC)) {
		t.Fatalf("unexpected bucket_start: %v", rows[0].BucketStart)
	}
	if rows[0].UserID != "u1" || rows[0].BytesIn != 6400 || rows[0].BytesOut != 102400 || rows[0].RequestsCount != 1 {
		t.Fatalf("unexpected row 0: %+v", rows[0])
	}
	if rows[0].PeakBPS != 102400*8 {
		t.Fatalf("expected row 0 peak_bps=%d, got %d", 102400*8, rows[0].PeakBPS)
	}

	// Row 1: 10:20 u2
	if rows[1].UserID != "u2" || rows[1].BytesIn != 500 || rows[1].BytesOut != 2000 || rows[1].RequestsCount != 1 {
		t.Fatalf("unexpected row 1: %+v", rows[1])
	}

	// Row 2: 10:21 u1
	if !rows[2].BucketStart.Equal(time.Date(2026, 6, 15, 10, 21, 0, 0, time.UTC)) || rows[2].BytesOut != 200 {
		t.Fatalf("unexpected row 2: %+v", rows[2])
	}

	// Second flush for same minute (10:21 u1) must upsert additively.
	c.RecordBytes(k1, 30, 800, true)
	if err := c.Flush(context.Background()); err != nil {
		t.Fatalf("second flush failed: %v", err)
	}

	rows = queryAllTrafficRows(t, store)
	if len(rows) != 3 {
		t.Fatalf("expected upsert into existing 3 rows, got %d", len(rows))
	}
	if rows[2].BytesIn != 40 || rows[2].BytesOut != 1000 || rows[2].RequestsCount != 2 {
		t.Fatalf("expected additive upsert on row 2, got %+v", rows[2])
	}

	totals, err := store.GetTrafficTotals(context.Background(), baseTime.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("GetTrafficTotals failed: %v", err)
	}
	if totals.TodayBytesIn != 6400+500+40 || totals.TodayBytesOut != 102400+2000+1000 {
		t.Fatalf("unexpected traffic totals: %+v", totals)
	}
}

func TestFlushFailureRestoresDeltas(t *testing.T) {
	store := openTestStore(t)
	c := NewCollector(store, time.Minute)
	fixedNow := time.Date(2026, 6, 15, 14, 0, 10, 0, time.UTC)
	c.now = func() time.Time { return fixedNow }

	key := TrafficKey{UserID: "u1", UpstreamID: "up1", UpstreamAccountID: "acc1"}
	c.RecordBytes(key, 1000, 4000, true)

	// Force Flush to fail using a pre-canceled context.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Flush(canceledCtx); err == nil {
		t.Fatalf("expected Flush with canceled context to fail")
	}

	// Record more bytes after the failed flush; restored deltas must merge cleanly.
	c.RecordBytes(key, 500, 2000, true)

	// Retry Flush with a valid context.
	if err := c.Flush(context.Background()); err != nil {
		t.Fatalf("retry Flush failed: %v", err)
	}

	rows := queryAllTrafficRows(t, store)
	if len(rows) != 1 {
		t.Fatalf("expected 1 row after retry flush, got %d", len(rows))
	}
	if rows[0].BytesIn != 1500 || rows[0].BytesOut != 6000 || rows[0].RequestsCount != 2 {
		t.Fatalf("expected combined restored+new deltas (1500/6000/2), got %+v", rows[0])
	}
	if rows[0].PeakBPS != 4000*8 {
		t.Fatalf("expected preserved max peak_bps=%d, got %d", 4000*8, rows[0].PeakBPS)
	}
}

func TestSubscribeBroadcastAndSlowSubscriberDrop(t *testing.T) {
	c := NewCollector(nil, time.Minute)

	fastCh, unsubFast := c.Subscribe()
	defer unsubFast()

	slowCh, unsubSlow := c.Subscribe()
	defer unsubSlow()

	if cap(fastCh) != 8 || cap(slowCh) != 8 {
		t.Fatalf("expected subscriber buffer size 8, got fast=%d slow=%d", cap(fastCh), cap(slowCh))
	}

	// Emit 20 frames while slowCh never reads; broadcast must never block.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 1; i <= 20; i++ {
			c.RecordBytes(TrafficKey{UserID: "u1"}, int64(i*10), int64(i*100), false)
			c.sampleTick()
			snap := <-fastCh
			if snap.CurrentOutBPS != int64(i*100*8) {
				t.Errorf("frame %d: expected out_bps=%d, got %d", i, i*100*8, snap.CurrentOutBPS)
			}
		}
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("broadcast blocked on slow subscriber")
	}

	// slowCh should contain the 8 most recent frames (13..20), having dropped stale 1..12.
	if got := len(slowCh); got != 8 {
		t.Fatalf("expected 8 buffered frames in slowCh, got %d", got)
	}
	var lastOutBPS int64
	for i := 0; i < 8; i++ {
		snap := <-slowCh
		lastOutBPS = snap.CurrentOutBPS
	}
	if lastOutBPS != 20*100*8 {
		t.Fatalf("expected freshest frame out_bps=%d, got %d", 20*100*8, lastOutBPS)
	}

	// Unsubscribe must be idempotent and close the channel.
	unsubFast()
	unsubFast()
	if _, ok := <-fastCh; ok {
		t.Fatalf("expected unsubscribed channel to be closed")
	}
}

func TestStartPeriodicTickPeriodicFlushAndShutdownFlush(t *testing.T) {
	store := openTestStore(t)
	c := NewCollector(store, 60*time.Millisecond)
	c.sampleInterval = 40 * time.Millisecond

	ch, unsub := c.Subscribe()
	defer unsub()

	ctx, cancel := context.WithCancel(context.Background())
	c.Start(ctx)
	// Calling Start a second time must be a safe no-op.
	c.Start(ctx)

	key := TrafficKey{UserID: "u1", UpstreamID: "up1", UpstreamAccountID: "acc1"}
	c.RecordBytes(key, 1000, 2000, true)

	// Wait for at least one live Snapshot broadcast.
	var sawBPS bool
	deadline := time.After(2 * time.Second)
	for !sawBPS {
		select {
		case snap := <-ch:
			if snap.CurrentOutBPS > 0 && snap.CurrentInBPS > 0 {
				sawBPS = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for non-zero live BPS snapshot")
		}
	}

	// Wait for periodic flush to commit the first batch to SQLite.
	waitDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitDeadline) {
		if rows := queryAllTrafficRows(t, store); len(rows) > 0 && rows[0].BytesOut >= 2000 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Record trailing bytes and immediately cancel ctx; shutdown final Flush must save them!
	c.RecordBytes(key, 500, 3000, true)
	cancel()

	select {
	case <-c.done:
	case <-time.After(2 * time.Second):
		t.Fatalf("collector goroutine did not exit promptly on ctx cancel")
	}

	rows := queryAllTrafficRows(t, store)
	var totalIn, totalOut, totalReqs int64
	for _, r := range rows {
		totalIn += r.BytesIn
		totalOut += r.BytesOut
		totalReqs += r.RequestsCount
	}
	if totalIn != 1500 || totalOut != 5000 || totalReqs != 2 {
		t.Fatalf("expected final totals in=1500 out=5000 reqs=2, got in=%d out=%d reqs=%d (rows=%+v)",
			totalIn, totalOut, totalReqs, rows)
	}
}

func TestCollectorConcurrentRaceStress(t *testing.T) {
	store := openTestStore(t)
	c := NewCollector(store, 25*time.Millisecond)
	c.sampleInterval = 20 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	c.Start(ctx)

	var wg sync.WaitGroup
	for g := 0; g < 12; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			sessID := fmt.Sprintf("sess-%d", id%4)
			key := TrafficKey{
				UserID:            fmt.Sprintf("u%d", id%3),
				UpstreamID:        "up1",
				UpstreamAccountID: "acc1",
			}
			ch, unsub := c.Subscribe()
			defer unsub()

			for i := 0; i < 60; i++ {
				c.IncHTTPConn(sessID)
				c.RecordBytes(key, 128, 1024, i%5 == 0)
				_ = c.SessionHTTPConns(sessID)
				_ = c.TotalHTTPConns()
				_ = c.Snapshot()
				select {
				case <-ch:
				default:
				}
				c.DecHTTPConn(sessID)
				if i%20 == 0 {
					_ = c.Flush(context.Background())
				}
			}
		}(g)
	}

	wg.Wait()
	cancel()
	<-c.done

	if got := c.TotalHTTPConns(); got != 0 {
		t.Fatalf("expected all HTTP connections cleaned up to 0, got %d", got)
	}

	rows := queryAllTrafficRows(t, store)
	var sumIn, sumOut int64
	for _, r := range rows {
		sumIn += r.BytesIn
		sumOut += r.BytesOut
	}
	wantIn := int64(12 * 60 * 128)
	wantOut := int64(12 * 60 * 1024)
	if sumIn != wantIn || sumOut != wantOut {
		t.Fatalf("expected exact concurrent totals in=%d out=%d, got in=%d out=%d", wantIn, wantOut, sumIn, sumOut)
	}
}
