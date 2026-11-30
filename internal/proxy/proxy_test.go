package proxy_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"relay/internal/config"
	"relay/internal/metrics"
	"relay/internal/proxy"
	"relay/internal/quota"
	"relay/internal/session"
	"relay/internal/storage"
	"relay/internal/transport"
	"relay/internal/upstream"
	"relay/migrations"
)

type proxyFixture struct {
	store     *storage.Store
	qm        *quota.Manager
	sm        *session.Manager
	collector *metrics.Collector
	upClient  *upstream.Client
	streamer  *proxy.Streamer
	userID    string
	deviceID  string
	up        storage.Upstream
	acc       storage.UpstreamAccount
	itemID    string
	msID      string
}

func setupProxyFixture(t *testing.T, baseURL string) *proxyFixture {
	t.Helper()
	ctx := context.Background()

	dbPath := filepath.Join(t.TempDir(), "relay-proxy-test.db")
	store, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if err := store.Migrate(ctx, migrations.FS); err != nil {
		t.Fatalf("store.Migrate: %v", err)
	}

	user := &storage.User{
		Username:              "alice",
		DisplayName:           "Alice",
		PasswordHash:          "hash-alice",
		Role:                  "user",
		Enabled:               true,
		MaxConcurrentSessions: 5,
		MaxDevices:            10,
	}
	if err := store.CreateUser(ctx, user); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	dev, err := store.UpsertDevice(ctx, &storage.Device{
		UserID:         user.ID,
		ClientDeviceID: "alice-infuse-1",
		DeviceName:     "Alice Apple TV",
		ClientName:     "Infuse",
		ClientVersion:  "8.0",
	})
	if err != nil {
		t.Fatalf("UpsertDevice: %v", err)
	}

	up := &storage.Upstream{
		Name:                  "local-test-emby",
		BaseURL:               baseURL,
		Enabled:               true,
		AllowPrivateCIDRsJSON: `["127.0.0.0/8","::1/128"]`,
		MaxPlaybackSessions:   5,
		ConnectTimeoutMS:      5000,
		RequestTimeoutMS:      5000,
	}
	if err := store.CreateUpstream(ctx, up); err != nil {
		t.Fatalf("CreateUpstream: %v", err)
	}

	acc := &storage.UpstreamAccount{
		UpstreamID:          up.ID,
		Label:               "alice-upstream",
		AuthMode:            "user_binding",
		OwnerUserID:         &user.ID,
		UpstreamUserID:      "up-user-1",
		UpstreamUsername:    "alice_up",
		Enabled:             true,
		MaxPlaybackSessions: 5,
	}
	if err := store.CreateUpstreamAccount(ctx, acc, nil); err != nil {
		t.Fatalf("CreateUpstreamAccount: %v", err)
	}

	itemID, err := store.ResolveOrCreateVirtualItem(ctx, up.ID, "up-item-42", "lib-1", &storage.VirtualItem{
		ItemType:     "Movie",
		Title:        "Test Movie",
		RuntimeTicks: 10_000_000,
	})
	if err != nil {
		t.Fatalf("ResolveOrCreateVirtualItem: %v", err)
	}

	ms, err := store.UpsertMediaSource(ctx, &storage.MediaSourceRecord{
		VirtualItemID:         itemID,
		UpstreamID:            up.ID,
		UpstreamItemID:        "up-item-42",
		UpstreamMediaSourceID: "up-ms-99",
		Container:             "mkv",
	})
	if err != nil {
		t.Fatalf("UpsertMediaSource: %v", err)
	}

	collector := metrics.NewCollector(store, time.Minute)
	qm := quota.NewManager(store, collector, 3*time.Minute)
	sm := session.NewManager(store, qm)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	upClient := upstream.NewClient(logger)
	t.Cleanup(func() { upClient.Close() })

	streamer := proxy.NewStreamer(upClient, sm, collector, logger)

	return &proxyFixture{
		store:     store,
		qm:        qm,
		sm:        sm,
		collector: collector,
		upClient:  upClient,
		streamer:  streamer,
		userID:    user.ID,
		deviceID:  dev.ID,
		up:        *up,
		acc:       *acc,
		itemID:    itemID,
		msID:      ms.ID,
	}
}

func (f *proxyFixture) createSession(t *testing.T, upstreamPlaySessionID string) *storage.PlaybackSession {
	t.Helper()
	sess, err := f.sm.CreateBoundSession(context.Background(), &storage.PlaybackSession{
		UserID:                f.userID,
		DeviceID:              f.deviceID,
		VirtualItemID:         f.itemID,
		VirtualMediaSourceID:  f.msID,
		UpstreamID:            f.up.ID,
		UpstreamAccountID:     f.acc.ID,
		UpstreamItemID:        "up-item-42",
		UpstreamMediaSourceID: "up-ms-99",
		UpstreamPlaySessionID: upstreamPlaySessionID,
		StreamContainer:       "mkv",
		ItemTitle:             "Test Movie",
		RuntimeTicks:          10_000_000,
	})
	if err != nil {
		t.Fatalf("CreateBoundSession: %v", err)
	}
	return sess
}

func (f *proxyFixture) callContext() upstream.CallContext {
	return upstream.CallContext{
		Upstream:    f.up,
		Account:     f.acc,
		AccessToken: "upstream-secret-token",
		DeviceAuth: &storage.DeviceAuthorization{
			UpstreamClientName:    "Relay",
			UpstreamDeviceName:    "AppleTV",
			UpstreamDeviceID:      "dev-hash-123",
			UpstreamClientVersion: "1.0.0",
		},
	}
}

func deterministicPayload(size int) []byte {
	data := make([]byte, size)
	for i := range data {
		data[i] = byte((i*31 + 17) & 0xff)
	}
	return data
}

func queryTotalTraffic(t *testing.T, store *storage.Store) (bytesOut, requests int64) {
	t.Helper()
	err := store.Reader().QueryRowContext(context.Background(),
		`SELECT COALESCE(SUM(bytes_out), 0), COALESCE(SUM(requests_count), 0) FROM traffic_records`,
	).Scan(&bytesOut, &requests)
	if err != nil {
		t.Fatalf("query traffic_records: %v", err)
	}
	return bytesOut, requests
}

func TestServeVideoStream_GetAndHeadAndHeaderSanitization(t *testing.T) {
	media := deterministicPayload(200 * 1024) // > 3 chunks of 64 KiB
	modTime := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)

	var (
		mu         sync.Mutex
		gotPaths   []string
		gotQueries []string
		gotMethods []string
		gotTokens  []string
	)

	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotPaths = append(gotPaths, r.URL.Path)
		gotQueries = append(gotQueries, r.URL.RawQuery)
		gotMethods = append(gotMethods, r.Method)
		gotTokens = append(gotTokens, r.Header.Get("X-Emby-Token"))
		mu.Unlock()

		// Sensitive headers that Relay MUST strip before forwarding to client.
		w.Header().Set("Server", "Emby/4.8.10")
		w.Header().Set("Set-Cookie", "upstream_sid=secret")
		w.Header().Set("X-Emby-Server", "internal-node-1")
		w.Header().Set("X-Emby-Token", "leaked-upstream-token")

		// Safe headers that Relay MUST preserve.
		w.Header().Set("Content-Type", "video/x-matroska")
		w.Header().Set("ETag", `"movie-42-etag"`)
		w.Header().Set("Cache-Control", "private, max-age=60")
		w.Header().Set("Content-Disposition", `inline; filename="movie.mkv"`)

		http.ServeContent(w, r, "movie.mkv", modTime, bytes.NewReader(media))
	}))
	defer upSrv.Close()

	fix := setupProxyFixture(t, upSrv.URL)
	sess := fix.createSession(t, "up-play-sess-7")
	cc := fix.callContext()

	// 1. Full GET with container + mixed safe & forbidden query params.
	req := httptest.NewRequest(http.MethodGet,
		"/Videos/virt-1/stream.mkv?AudioStreamIndex=1&subtitleStreamIndex=2&StartTimeTicks=5000&Tag=v1&api_key=relay-secret&X-Emby-Token=relay-tok&PlaySessionId=relay-sess-should-not-leak&MediaSourceId=client-ms&Evil=1",
		nil,
	)
	req.Header.Set("X-Emby-Token", "client-relay-token")
	rec := httptest.NewRecorder()
	fix.streamer.ServeVideoStream(rec, req, sess, cc, "mkv")

	res := rec.Result()
	defer res.Body.Close()

	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d, want 200; body=%s", res.StatusCode, rec.Body.String())
	}
	if !bytes.Equal(rec.Body.Bytes(), media) {
		t.Fatalf("GET body mismatch: got %d bytes, want %d bytes", rec.Body.Len(), len(media))
	}
	if got := res.Header.Get("Content-Type"); got != "video/x-matroska" {
		t.Fatalf("Content-Type = %q, want video/x-matroska", got)
	}
	if got := res.Header.Get("Content-Length"); got != strconv.Itoa(len(media)) {
		t.Fatalf("Content-Length = %q, want %d", got, len(media))
	}
	if got := res.Header.Get("Accept-Ranges"); got != "bytes" {
		t.Fatalf("Accept-Ranges = %q, want bytes", got)
	}
	if got := res.Header.Get("ETag"); got != `"movie-42-etag"` {
		t.Fatalf("ETag = %q", got)
	}
	if got := res.Header.Get("Cache-Control"); got != "private, no-store" {
		t.Fatalf("Cache-Control = %q, want private, no-store", got)
	}
	if got := res.Header.Get("Content-Disposition"); got != `inline; filename="movie.mkv"` {
		t.Fatalf("Content-Disposition = %q", got)
	}
	if res.Header.Get("Last-Modified") == "" {
		t.Fatalf("expected Last-Modified header to be preserved")
	}

	// Verify stripped upstream headers.
	for _, forbidden := range []string{"Server", "Set-Cookie", "X-Emby-Server", "X-Emby-Token"} {
		if v := res.Header.Get(forbidden); v != "" {
			t.Fatalf("expected header %q to be stripped, got %q", forbidden, v)
		}
	}

	// 2. HEAD without container.
	headReq := httptest.NewRequest(http.MethodHead, "/Videos/virt-1/stream", nil)
	headRec := httptest.NewRecorder()
	fix.streamer.ServeVideoStream(headRec, headReq, sess, cc, "")
	headRes := headRec.Result()
	defer headRes.Body.Close()

	if headRes.StatusCode != http.StatusOK {
		t.Fatalf("HEAD status = %d, want 200", headRes.StatusCode)
	}
	if headRec.Body.Len() != 0 {
		t.Fatalf("HEAD must have empty body, got %d bytes", headRec.Body.Len())
	}
	if got := headRes.Header.Get("Content-Length"); got != strconv.Itoa(len(media)) {
		t.Fatalf("HEAD Content-Length = %q, want %d", got, len(media))
	}
	if got := headRes.Header.Get("Accept-Ranges"); got != "bytes" {
		t.Fatalf("HEAD Accept-Ranges = %q, want bytes", got)
	}

	// 3. Conditional GET -> 304 Not Modified.
	condReq := httptest.NewRequest(http.MethodGet, "/Videos/virt-1/stream.mkv", nil)
	condReq.Header.Set("If-None-Match", `"movie-42-etag"`)
	condRec := httptest.NewRecorder()
	fix.streamer.ServeVideoStream(condRec, condReq, sess, cc, "mkv")
	if condRec.Code != http.StatusNotModified {
		t.Fatalf("304 status = %d, want 304", condRec.Code)
	}
	if condRec.Body.Len() != 0 {
		t.Fatalf("304 must have empty body, got %d bytes", condRec.Body.Len())
	}

	// 4. Unsupported HTTP method -> 405 Method Not Allowed.
	postReq := httptest.NewRequest(http.MethodPost, "/Videos/virt-1/stream.mkv", nil)
	postRec := httptest.NewRecorder()
	fix.streamer.ServeVideoStream(postRec, postReq, sess, cc, "mkv")
	if postRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d, want 405", postRec.Code)
	}
	if got := postRec.Header().Get("Allow"); got != "GET, HEAD" {
		t.Fatalf("Allow header = %q, want GET, HEAD", got)
	}

	// Verify exact upstream paths, queries, and upstream token isolation.
	mu.Lock()
	defer mu.Unlock()
	if len(gotPaths) != 3 {
		t.Fatalf("expected 3 upstream calls, got %d", len(gotPaths))
	}
	if gotPaths[0] != "/emby/Videos/up-item-42/stream.mkv" {
		t.Fatalf("upstream path[0] = %q, want /emby/Videos/up-item-42/stream.mkv", gotPaths[0])
	}
	if gotPaths[1] != "/emby/Videos/up-item-42/stream" {
		t.Fatalf("upstream path[1] = %q, want /emby/Videos/up-item-42/stream", gotPaths[1])
	}
	if gotMethods[1] != http.MethodHead {
		t.Fatalf("upstream method[1] = %q, want HEAD", gotMethods[1])
	}
	if gotTokens[0] != "upstream-secret-token" {
		t.Fatalf("upstream X-Emby-Token = %q, want upstream-secret-token", gotTokens[0])
	}

	q0, err := url.ParseQuery(gotQueries[0])
	if err != nil {
		t.Fatalf("ParseQuery(%q): %v", gotQueries[0], err)
	}
	wantQuery := map[string]string{
		"Static":              "true",
		"MediaSourceId":       "up-ms-99",
		"PlaySessionId":       "up-play-sess-7",
		"AudioStreamIndex":    "1",
		"SubtitleStreamIndex": "2",
		"StartTimeTicks":      "5000",
		"Tag":                 "v1",
	}
	for k, want := range wantQuery {
		if got := q0.Get(k); got != want {
			t.Fatalf("upstream query[%q] = %q, want %q (raw=%s)", k, got, want, gotQueries[0])
		}
	}
	for _, blocked := range []string{"api_key", "X-Emby-Token", "Evil"} {
		if q0.Has(blocked) {
			t.Fatalf("forbidden query param %q leaked to upstream (raw=%s)", blocked, gotQueries[0])
		}
	}

	// Verify connection tracking returned to 0 and session/metrics persisted bytes.
	if got := fix.collector.SessionHTTPConns(sess.ID); got != 0 {
		t.Fatalf("SessionHTTPConns = %d, want 0", got)
	}
	if err := fix.collector.Flush(context.Background()); err != nil {
		t.Fatalf("collector.Flush: %v", err)
	}
	bytesOut, reqCount := queryTotalTraffic(t, fix.store)
	if bytesOut != int64(len(media)) {
		t.Fatalf("traffic bytes_out = %d, want %d", bytesOut, len(media))
	}
	if reqCount != 3 {
		t.Fatalf("traffic requests_count = %d, want 3", reqCount)
	}

	updatedSess, err := fix.store.GetPlaybackSession(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("GetPlaybackSession: %v", err)
	}
	if updatedSess.State != "active" || updatedSess.BytesSent != int64(len(media)) {
		t.Fatalf("session state=%q bytes_sent=%d, want active/%d", updatedSess.State, updatedSess.BytesSent, len(media))
	}
}

func TestServeVideoStream_Range206AndInvalidRange416OverRealHTTP(t *testing.T) {
	media := deterministicPayload(16 * 1024)
	modTime := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)

	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "movie.mp4", modTime, bytes.NewReader(media))
	}))
	defer upSrv.Close()

	fix := setupProxyFixture(t, upSrv.URL)
	sess := fix.createSession(t, "")
	cc := fix.callContext()

	// Serve through a real HTTP server so net/http validates Content-Length framing strictly.
	gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fix.streamer.ServeVideoStream(w, r, sess, cc, "mp4")
	}))
	defer gwSrv.Close()

	// 1. Valid Range: bytes=100-199 -> 206 Partial Content with exact 100 bytes.
	req206, err := http.NewRequest(http.MethodGet, gwSrv.URL+"/Videos/virt/stream.mp4", nil)
	if err != nil {
		t.Fatalf("NewRequest(206): %v", err)
	}
	req206.Header.Set("Range", "bytes=100-199")
	resp206, err := http.DefaultClient.Do(req206)
	if err != nil {
		t.Fatalf("Do(206): %v", err)
	}
	body206, err := io.ReadAll(resp206.Body)
	resp206.Body.Close()
	if err != nil {
		t.Fatalf("ReadAll(206): %v", err)
	}
	if resp206.StatusCode != http.StatusPartialContent {
		t.Fatalf("status = %d, want 206", resp206.StatusCode)
	}
	wantCR := "bytes 100-199/" + strconv.Itoa(len(media))
	if got := resp206.Header.Get("Content-Range"); got != wantCR {
		t.Fatalf("Content-Range = %q, want %q", got, wantCR)
	}
	if got := resp206.Header.Get("Content-Length"); got != "100" {
		t.Fatalf("Content-Length = %q, want 100", got)
	}
	if !bytes.Equal(body206, media[100:200]) {
		t.Fatalf("206 body bytes do not match source slice media[100:200]")
	}

	// 2. Invalid Range: bytes=9999999- -> 416 Range Not Satisfiable (no HTTP framing EOF error!).
	req416, err := http.NewRequest(http.MethodGet, gwSrv.URL+"/Videos/virt/stream.mp4", nil)
	if err != nil {
		t.Fatalf("NewRequest(416): %v", err)
	}
	req416.Header.Set("Range", "bytes=9999999-")
	resp416, err := http.DefaultClient.Do(req416)
	if err != nil {
		t.Fatalf("Do(416): %v", err)
	}
	body416, err := io.ReadAll(resp416.Body)
	resp416.Body.Close()
	if err != nil {
		t.Fatalf("ReadAll(416): %v", err)
	}
	if resp416.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("status = %d, want 416", resp416.StatusCode)
	}
	want416CR := "bytes */" + strconv.Itoa(len(media))
	if got := resp416.Header.Get("Content-Range"); got != want416CR {
		t.Fatalf("416 Content-Range = %q, want %q", got, want416CR)
	}
	if len(body416) != 0 {
		t.Fatalf("416 expected empty body, got %d bytes", len(body416))
	}

	if got := fix.collector.SessionHTTPConns(sess.ID); got != 0 {
		t.Fatalf("SessionHTTPConns = %d, want 0", got)
	}
}

func TestServeVideoStream_ConcurrentRangeConnectionsTracking(t *testing.T) {
	media := deterministicPayload(256 * 1024)
	modTime := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)

	const concurrency = 4
	arrived := make(chan struct{}, concurrency)
	release := make(chan struct{})

	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrived <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "video/x-matroska")
		http.ServeContent(w, r, "movie.mkv", modTime, bytes.NewReader(media))
	}))
	defer upSrv.Close()

	fix := setupProxyFixture(t, upSrv.URL)
	sess := fix.createSession(t, "up-play-concurrent")
	cc := fix.callContext()

	type rangeSpec struct {
		start int
		end   int
	}
	ranges := []rangeSpec{
		{0, 4095},
		{4096, 8191},
		{65536, 73727},
		{131072, 139263},
	}

	errCh := make(chan error, concurrency)
	var wg sync.WaitGroup
	for _, rg := range ranges {
		wg.Add(1)
		go func(spec rangeSpec) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/Videos/virt/stream.mkv", nil)
			req.Header.Set("Range", "bytes="+strconv.Itoa(spec.start)+"-"+strconv.Itoa(spec.end))
			rec := httptest.NewRecorder()
			fix.streamer.ServeVideoStream(rec, req, sess, cc, "mkv")
			if rec.Code != http.StatusPartialContent {
				errCh <- &testError{"unexpected status " + strconv.Itoa(rec.Code)}
				return
			}
			want := media[spec.start : spec.end+1]
			if !bytes.Equal(rec.Body.Bytes(), want) {
				errCh <- &testError{"range payload mismatch"}
				return
			}
		}(rg)
	}

	// Wait until all 4 concurrent range requests are held open in upstream.
	for i := 0; i < concurrency; i++ {
		select {
		case <-arrived:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for concurrent range request %d/%d", i+1, concurrency)
		}
	}

	if got := fix.collector.SessionHTTPConns(sess.ID); got != concurrency {
		t.Fatalf("active SessionHTTPConns = %d, want %d", got, concurrency)
	}
	if got := fix.collector.TotalHTTPConns(); got != concurrency {
		t.Fatalf("active TotalHTTPConns = %d, want %d", got, concurrency)
	}

	// Confirm quota still counts only 1 active playback session, not 4.
	summary, err := fix.qm.Summary(context.Background())
	if err != nil {
		t.Fatalf("qm.Summary: %v", err)
	}
	if summary.ActivePlaybackSessions != 1 {
		t.Fatalf("ActivePlaybackSessions = %d, want 1", summary.ActivePlaybackSessions)
	}
	if summary.ActiveHTTPConnections != concurrency {
		t.Fatalf("ActiveHTTPConnections = %d, want %d", summary.ActiveHTTPConnections, concurrency)
	}

	// Release all 4 streams and verify clean decrement back to 0.
	close(release)
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent range worker failed: %v", err)
	}

	if got := fix.collector.SessionHTTPConns(sess.ID); got != 0 {
		t.Fatalf("after completion SessionHTTPConns = %d, want 0", got)
	}
	if got := fix.collector.TotalHTTPConns(); got != 0 {
		t.Fatalf("after completion TotalHTTPConns = %d, want 0", got)
	}

	var wantBytes int64
	for _, rg := range ranges {
		wantBytes += int64(rg.end - rg.start + 1)
	}
	updatedSess, err := fix.store.GetPlaybackSession(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("GetPlaybackSession: %v", err)
	}
	if updatedSess.BytesSent != wantBytes {
		t.Fatalf("session BytesSent = %d, want %d", updatedSess.BytesSent, wantBytes)
	}
}

type signalingResponseWriter struct {
	mu           sync.Mutex
	header       http.Header
	statusCode   int
	buf          bytes.Buffer
	firstChunkCh chan struct{}
	once         sync.Once
}

func newSignalingResponseWriter() *signalingResponseWriter {
	return &signalingResponseWriter{
		header:       make(http.Header),
		firstChunkCh: make(chan struct{}),
	}
}

func (w *signalingResponseWriter) Header() http.Header { return w.header }

func (w *signalingResponseWriter) WriteHeader(code int) {
	w.mu.Lock()
	w.statusCode = code
	w.mu.Unlock()
}

func (w *signalingResponseWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	n, err := w.buf.Write(p)
	w.mu.Unlock()
	if n > 0 {
		w.once.Do(func() { close(w.firstChunkCh) })
	}
	return n, err
}

func (w *signalingResponseWriter) Flush() {}

func TestServeVideoStream_ClientDisconnectAbortsUpstreamWithoutGoroutineLeak(t *testing.T) {
	const firstChunkSize = 32 * 1024
	chunk := deterministicPayload(firstChunkSize)

	var upstreamAborted atomic.Bool
	upstreamAbortedCh := make(chan struct{})

	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/x-matroska")
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write(chunk); err != nil {
			return
		}
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		// Block until client disconnects; if cancellation does not propagate, this waits 10s.
		select {
		case <-r.Context().Done():
			upstreamAborted.Store(true)
			close(upstreamAbortedCh)
		case <-time.After(10 * time.Second):
		}
	}))
	defer upSrv.Close()

	fix := setupProxyFixture(t, upSrv.URL)
	sess := fix.createSession(t, "up-play-cancel")
	cc := fix.callContext()

	// Record baseline goroutines after test server setup.
	runtime.GC()
	baseGoroutines := runtime.NumGoroutine()

	reqCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	req := httptest.NewRequest(http.MethodGet, "/Videos/virt/stream.mkv", nil).WithContext(reqCtx)
	sw := newSignalingResponseWriter()

	done := make(chan struct{})
	go func() {
		defer close(done)
		fix.streamer.ServeVideoStream(sw, req, sess, cc, "mkv")
	}()

	// Wait for the first 32 KiB chunk to arrive at the client.
	select {
	case <-sw.firstChunkCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first chunk")
	}

	// Give ServeVideoStream a brief moment to block in resp.Body.Read(buf), then cancel client ctx.
	time.Sleep(30 * time.Millisecond)
	cancel()

	// ServeVideoStream must return promptly.
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ServeVideoStream did not abort promptly after client context cancellation")
	}

	// Upstream handler must observe cancellation promptly.
	select {
	case <-upstreamAbortedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream stream handler was not aborted on client disconnect")
	}
	if !upstreamAborted.Load() {
		t.Fatal("expected upstreamAborted to be true")
	}

	if got := fix.collector.SessionHTTPConns(sess.ID); got != 0 {
		t.Fatalf("SessionHTTPConns = %d, want 0 after cancel", got)
	}

	// Final transferred bytes must still be persisted using detached context even though reqCtx was canceled.
	updatedSess, err := fix.store.GetPlaybackSession(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("GetPlaybackSession: %v", err)
	}
	if updatedSess.BytesSent != firstChunkSize {
		t.Fatalf("session BytesSent = %d, want %d after mid-stream cancel", updatedSess.BytesSent, firstChunkSize)
	}

	// Close idle connections and verify no goroutines leaked.
	fix.upClient.Close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= baseGoroutines+4 {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("possible goroutine leak: baseline=%d, final=%d", baseGoroutines, runtime.NumGoroutine())
}

func TestPathTraversalAndInputValidationRejected(t *testing.T) {
	var upstreamHits atomic.Int32
	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer upSrv.Close()

	fix := setupProxyFixture(t, upSrv.URL)
	sess := fix.createSession(t, "")
	cc := fix.callContext()

	badContainers := []string{
		"../etc/passwd",
		"mkv/foo",
		"mkv\\foo",
		".mkv",
		"mkv?Static=false",
		"mkv\r\nX-Injected: 1",
		"..",
		strings.Repeat("a", 40),
	}
	for _, c := range badContainers {
		req := httptest.NewRequest(http.MethodGet, "/Videos/virt/stream", nil)
		rec := httptest.NewRecorder()
		fix.streamer.ServeVideoStream(rec, req, sess, cc, c)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("container %q: status = %d, want 400", c, rec.Code)
		}
	}

	// Subtitle validation: bad index / format / item / mediaSource.
	subCases := []struct {
		name   string
		itemID string
		msID   string
		index  string
		format string
	}{
		{"traversal_format", "item1", "ms1", "0", "../etc/passwd"},
		{"slash_format", "item1", "ms1", "0", "srt/evil"},
		{"empty_format", "item1", "ms1", "0", ""},
		{"traversal_index", "item1", "ms1", "../0", "srt"},
		{"alpha_index", "item1", "ms1", "abc", "srt"},
		{"negative_index", "item1", "ms1", "-1", "srt"},
		{"empty_index", "item1", "ms1", "", "srt"},
		{"traversal_item", "../secret", "ms1", "0", "srt"},
		{"traversal_ms", "item1", "../secret", "0", "srt"},
	}
	for _, tc := range subCases {
		req := httptest.NewRequest(http.MethodGet, "/Videos/x/y/Subtitles/0/Stream.srt", nil)
		rec := httptest.NewRecorder()
		fix.streamer.ServeSubtitle(rec, req, fix.userID, cc, tc.itemID, tc.msID, tc.index, tc.format)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("subtitle %s: status = %d, want 400", tc.name, rec.Code)
		}
	}

	// Image validation: bad imageType / imageIndex / itemID.
	imgCases := []struct {
		name      string
		itemID    string
		imageType string
		imageIdx  string
	}{
		{"traversal_type", "item1", "../etc/passwd", ""},
		{"slash_type", "item1", "Primary/0", ""},
		{"empty_type", "item1", "", ""},
		{"traversal_idx", "item1", "Backdrop", "../0"},
		{"alpha_idx", "item1", "Backdrop", "abc"},
		{"traversal_item", "../etc/passwd", "Primary", ""},
	}
	for _, tc := range imgCases {
		req := httptest.NewRequest(http.MethodGet, "/Items/x/Images/Primary", nil)
		rec := httptest.NewRecorder()
		fix.streamer.ServeImage(rec, req, fix.userID, cc, tc.itemID, tc.imageType, tc.imageIdx)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("image %s: status = %d, want 400", tc.name, rec.Code)
		}
	}

	if hits := upstreamHits.Load(); hits != 0 {
		t.Fatalf("expected 0 upstream hits for rejected traversal inputs, got %d", hits)
	}
}

func TestSSRFBlockedAndNetworkTimeoutMapping(t *testing.T) {
	var hits atomic.Int32
	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer upSrv.Close()

	fix := setupProxyFixture(t, upSrv.URL)
	sess := fix.createSession(t, "")
	cc := fix.callContext()

	// 1. Disallow private CIDRs -> SSRFGuard must block loopback upstream and return 502.
	ccBlocked := cc
	ccBlocked.Upstream.ID = "" // bypass cached transport from allowlisted fixture upstream
	ccBlocked.Upstream.AllowPrivateCIDRsJSON = ""

	req := httptest.NewRequest(http.MethodGet, "/Videos/virt/stream.mkv", nil)
	rec := httptest.NewRecorder()
	fix.streamer.ServeVideoStream(rec, req, sess, ccBlocked, "mkv")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("SSRF blocked status = %d, want 502; body=%s", rec.Code, rec.Body.String())
	}
	if hits.Load() != 0 {
		t.Fatalf("SSRF-blocked upstream should never be dialed, got %d hits", hits.Load())
	}

	// 2. Upstream timeout (context.DeadlineExceeded) -> 504 Gateway Timeout.
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer slowSrv.Close()

	ccSlow := cc
	ccSlow.Upstream.ID = ""
	ccSlow.Upstream.BaseURL = slowSrv.URL

	timeoutCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	slowReq := httptest.NewRequest(http.MethodGet, "/Videos/virt/stream.mkv", nil).WithContext(timeoutCtx)
	slowRec := httptest.NewRecorder()
	fix.streamer.ServeVideoStream(slowRec, slowReq, sess, ccSlow, "mkv")
	if slowRec.Code != http.StatusGatewayTimeout {
		t.Fatalf("timeout status = %d, want 504; body=%s", slowRec.Code, slowRec.Body.String())
	}
	if got := fix.collector.SessionHTTPConns(sess.ID); got != 0 {
		t.Fatalf("SessionHTTPConns = %d, want 0 after timeout", got)
	}
}

func TestUpstreamErrorMapping(t *testing.T) {
	cases := []struct {
		name           string
		upStatus       int
		upBody         string
		upHeaders      map[string]string
		wantStatus     int
		wantRetryAfter string
	}{
		{
			name:       "not_found",
			upStatus:   http.StatusNotFound,
			upBody:     "item missing",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "device_unauthorized",
			upStatus:   http.StatusForbidden,
			upBody:     "device is not authorized",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "ip_policy_rejected",
			upStatus:   http.StatusForbidden,
			upBody:     "forbidden ip policy violation",
			wantStatus: http.StatusForbidden,
		},
		{
			name:           "quota_exceeded",
			upStatus:       http.StatusTooManyRequests,
			upBody:         "concurrent stream limit reached",
			upHeaders:      map[string]string{"Retry-After": "30"},
			wantStatus:     http.StatusTooManyRequests,
			wantRetryAfter: "30",
		},
		{
			name:       "rate_limited",
			upStatus:   http.StatusTooManyRequests,
			upBody:     "slow down",
			wantStatus: http.StatusTooManyRequests,
		},
		{
			name:       "stream_forbidden_empty_403",
			upStatus:   http.StatusForbidden,
			upBody:     "",
			upHeaders:  map[string]string{"X-Cdn-Node": "HK", "X-Cache-Status": "BYPASS"},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "auth_failed",
			upStatus:   http.StatusUnauthorized,
			upBody:     "invalid credentials",
			wantStatus: http.StatusBadGateway,
		},
		{
			name:       "token_expired",
			upStatus:   http.StatusUnauthorized,
			upBody:     "token expired",
			wantStatus: http.StatusBadGateway,
		},
		{
			name:       "upstream_500",
			upStatus:   http.StatusInternalServerError,
			upBody:     "internal error",
			wantStatus: http.StatusBadGateway,
		},
		{
			name:       "upstream_504",
			upStatus:   http.StatusGatewayTimeout,
			upBody:     "gateway timeout",
			wantStatus: http.StatusGatewayTimeout,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for k, v := range tc.upHeaders {
					w.Header().Set(k, v)
				}
				w.WriteHeader(tc.upStatus)
				_, _ = w.Write([]byte(tc.upBody))
			}))
			defer upSrv.Close()

			fix := setupProxyFixture(t, upSrv.URL)
			sess := fix.createSession(t, "")
			cc := fix.callContext()

			req := httptest.NewRequest(http.MethodGet, "/Videos/virt/stream.mkv", nil)
			rec := httptest.NewRecorder()
			fix.streamer.ServeVideoStream(rec, req, sess, cc, "mkv")

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
				t.Fatalf("expected JSON error response, got Content-Type=%q", ct)
			}
			if tc.wantRetryAfter != "" {
				if got := rec.Header().Get("Retry-After"); got != tc.wantRetryAfter {
					t.Fatalf("Retry-After = %q, want %q", got, tc.wantRetryAfter)
				}
			}
			var payload map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
				t.Fatalf("invalid JSON error body: %v", err)
			}
			if payload["error"] == "" || payload["message"] == "" {
				t.Fatalf("expected non-empty error & message fields, got %+v", payload)
			}
			// Never leak upstream host/URL in client error responses.
			if strings.Contains(rec.Body.String(), "127.0.0.1") {
				t.Fatalf("client error leaked internal upstream address: %s", rec.Body.String())
			}
			if got := fix.collector.SessionHTTPConns(sess.ID); got != 0 {
				t.Fatalf("SessionHTTPConns = %d, want 0 after error", got)
			}
		})
	}
}

func TestServeSubtitleAndServeImageAndServeHLSNotImplemented(t *testing.T) {
	subBody := "1\n00:00:01,000 --> 00:00:03,000\nHello from Relay\n"
	imgBody := deterministicPayload(80 * 1024) // > 64 KiB to test multi-chunk pooled copy

	var (
		mu       sync.Mutex
		requests []*http.Request
	)

	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Clone(context.Background()))
		mu.Unlock()

		w.Header().Set("Server", "Emby/4.8")
		w.Header().Set("Set-Cookie", "secret=1")
		w.Header().Set("X-Emby-Secret", "no-leak")

		if strings.HasPrefix(r.URL.Path, "/emby/Videos/") {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Cache-Control", "public, max-age=300")
			w.Header().Set("Content-Disposition", `inline; filename="sub.srt"`)
			w.Header().Set("Content-Length", strconv.Itoa(len(subBody)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(subBody))
			return
		}
		if strings.HasPrefix(r.URL.Path, "/emby/Items/") {
			w.Header().Set("Content-Type", "image/webp")
			w.Header().Set("ETag", `"img-etag-1"`)
			w.Header().Set("Last-Modified", "Sun, 01 Jun 2025 12:00:00 GMT")
			w.Header().Set("Cache-Control", "public, max-age=86400")
			w.Header().Set("Content-Disposition", `attachment; filename="should-not-copy.webp"`)
			w.Header().Set("Content-Length", strconv.Itoa(len(imgBody)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(imgBody)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer upSrv.Close()

	fix := setupProxyFixture(t, upSrv.URL)
	cc := fix.callContext()

	// 1. Subtitle proxy pass.
	subReq := httptest.NewRequest(http.MethodGet, "/Videos/v1/ms1/Subtitles/2/Stream.srt?startPositionTicks=123456&api_key=secret-key&Extra=drop", nil)
	subRec := httptest.NewRecorder()
	fix.streamer.ServeSubtitle(subRec, subReq, fix.userID, cc, "up-item-42", "up-ms-99", "2", "srt")

	if subRec.Code != http.StatusOK {
		t.Fatalf("subtitle status = %d, want 200; body=%s", subRec.Code, subRec.Body.String())
	}
	if subRec.Body.String() != subBody {
		t.Fatalf("subtitle body mismatch: got %q, want %q", subRec.Body.String(), subBody)
	}
	if got := subRec.Header().Get("Content-Type"); got != "text/plain; charset=utf-8" {
		t.Fatalf("subtitle Content-Type = %q", got)
	}
	if subRec.Header().Get("Server") != "" || subRec.Header().Get("Set-Cookie") != "" || subRec.Header().Get("X-Emby-Secret") != "" {
		t.Fatalf("subtitle response leaked stripped headers: %+v", subRec.Header())
	}

	// 2. Image proxy pass without index.
	imgReq1 := httptest.NewRequest(http.MethodGet,
		"/Items/v1/Images/Primary?maxWidth=400&MaxHeight=600&Width=400&Height=600&Quality=90&Tag=t1&Format=Webp&FillWidth=400&FillHeight=600&api_key=secret&BadParam=1",
		nil,
	)
	imgRec1 := httptest.NewRecorder()
	fix.streamer.ServeImage(imgRec1, imgReq1, fix.userID, cc, "up-item-42", "Primary", "")

	if imgRec1.Code != http.StatusOK {
		t.Fatalf("image(1) status = %d, want 200", imgRec1.Code)
	}
	if !bytes.Equal(imgRec1.Body.Bytes(), imgBody) {
		t.Fatalf("image(1) body mismatch: got %d bytes, want %d bytes", imgRec1.Body.Len(), len(imgBody))
	}
	if got := imgRec1.Header().Get("Content-Type"); got != "image/webp" {
		t.Fatalf("image Content-Type = %q", got)
	}
	if got := imgRec1.Header().Get("ETag"); got != `"img-etag-1"` {
		t.Fatalf("image ETag = %q", got)
	}
	if got := imgRec1.Header().Get("Cache-Control"); got != "private, max-age=3600" {
		t.Fatalf("image Cache-Control = %q, want private, max-age=3600", got)
	}
	if imgRec1.Header().Get("Server") != "" || imgRec1.Header().Get("Set-Cookie") != "" || imgRec1.Header().Get("Content-Disposition") != "" {
		t.Fatalf("image response leaked disallowed headers: %+v", imgRec1.Header())
	}

	// 3. Image proxy pass with index.
	imgReq2 := httptest.NewRequest(http.MethodGet, "/Items/v1/Images/Backdrop/0?MaxWidth=1920", nil)
	imgRec2 := httptest.NewRecorder()
	fix.streamer.ServeImage(imgRec2, imgReq2, fix.userID, cc, "up-item-42", "Backdrop", "0")
	if imgRec2.Code != http.StatusOK {
		t.Fatalf("image(2) status = %d, want 200", imgRec2.Code)
	}

	// Verify upstream paths and safe query forwarding.
	mu.Lock()
	if len(requests) != 3 {
		mu.Unlock()
		t.Fatalf("expected 3 upstream requests, got %d", len(requests))
	}
	rSub, rImg1, rImg2 := requests[0], requests[1], requests[2]
	mu.Unlock()

	if rSub.URL.Path != "/emby/Videos/up-item-42/up-ms-99/Subtitles/2/Stream.srt" {
		t.Fatalf("subtitle upstream path = %q", rSub.URL.Path)
	}
	if rSub.URL.Query().Get("StartPositionTicks") != "123456" {
		t.Fatalf("subtitle StartPositionTicks = %q", rSub.URL.Query().Get("StartPositionTicks"))
	}
	if rSub.URL.Query().Has("api_key") || rSub.URL.Query().Has("Extra") {
		t.Fatalf("subtitle leaked query params: %s", rSub.URL.RawQuery)
	}

	if rImg1.URL.Path != "/emby/Items/up-item-42/Images/Primary" {
		t.Fatalf("image(1) upstream path = %q", rImg1.URL.Path)
	}
	wantImgQ := map[string]string{
		"MaxWidth":   "400",
		"MaxHeight":  "600",
		"Width":      "400",
		"Height":     "600",
		"Quality":    "90",
		"Tag":        "t1",
		"Format":     "Webp",
		"FillWidth":  "400",
		"FillHeight": "600",
	}
	for k, want := range wantImgQ {
		if got := rImg1.URL.Query().Get(k); got != want {
			t.Fatalf("image(1) query[%q] = %q, want %q", k, got, want)
		}
	}
	if rImg1.URL.Query().Has("api_key") || rImg1.URL.Query().Has("BadParam") {
		t.Fatalf("image(1) leaked query params: %s", rImg1.URL.RawQuery)
	}

	if rImg2.URL.Path != "/emby/Items/up-item-42/Images/Backdrop/0" {
		t.Fatalf("image(2) upstream path = %q", rImg2.URL.Path)
	}

	// Verify metrics recorded subtitle + image bytes and HTTP connections returned to 0.
	if got := fix.collector.TotalHTTPConns(); got != 0 {
		t.Fatalf("TotalHTTPConns = %d, want 0", got)
	}
	if err := fix.collector.Flush(context.Background()); err != nil {
		t.Fatalf("collector.Flush: %v", err)
	}
	bytesOut, reqCount := queryTotalTraffic(t, fix.store)
	wantTotalBytes := int64(len(subBody) + 2*len(imgBody))
	if bytesOut != wantTotalBytes {
		t.Fatalf("traffic bytes_out = %d, want %d", bytesOut, wantTotalBytes)
	}
	if reqCount != 3 {
		t.Fatalf("traffic requests_count = %d, want 3", reqCount)
	}

	// 4. HLS 501 Not Implemented.
	hlsReq := httptest.NewRequest(http.MethodGet, "/Videos/virt/master.m3u8", nil)
	hlsRec := httptest.NewRecorder()
	fix.streamer.ServeHLSNotImplemented(hlsRec, hlsReq)

	if hlsRec.Code != http.StatusNotImplemented {
		t.Fatalf("HLS status = %d, want 501", hlsRec.Code)
	}
	if ct := hlsRec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("HLS Content-Type = %q, want application/json", ct)
	}
	var hlsPayload struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(hlsRec.Body.Bytes(), &hlsPayload); err != nil {
		t.Fatalf("HLS invalid JSON: %v", err)
	}
	if hlsPayload.Error != "not_implemented" || hlsPayload.Message != "HLS playlist rewriting is scheduled for Phase 2" {
		t.Fatalf("unexpected HLS payload: %+v", hlsPayload)
	}
}

func TestServeVideoStream_BoundURL403FallsBackToEmbyStream(t *testing.T) {
	var (
		directHits   int
		fallbackHits int
	)
	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/play/video/abc":
			directHits++
			w.WriteHeader(http.StatusForbidden)
		case "/emby/Videos/up-item-42/stream.mkv":
			fallbackHits++
			w.Header().Set("Content-Type", "video/x-matroska")
			w.Header().Set("Content-Range", "bytes 0-8/9")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("FALLBACK!"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upSrv.Close()

	fix := setupProxyFixture(t, upSrv.URL)
	sess := fix.createSession(t, "up-ps-403")
	fix.sm.SetUpstreamStreamURL(sess.ID, "/play/video/abc?api_key=k")
	cc := fix.callContext()

	req := httptest.NewRequest(http.MethodGet, "/Videos/virt/stream.mkv", nil)
	req.Header.Set("Range", "bytes=0-8")
	rec := httptest.NewRecorder()
	fix.streamer.ServeVideoStream(rec, req, sess, cc, "mkv")
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "FALLBACK!" {
		t.Fatalf("expected 206 FALLBACK!, got %d %q", rec.Code, rec.Body.String())
	}
	if directHits != 1 || fallbackHits != 1 {
		t.Fatalf("directHits=%d fallbackHits=%d, want 1 and 1", directHits, fallbackHits)
	}
}

type testError struct{ msg string }

func (e *testError) Error() string { return e.msg }

func TestServeVideoStream_SmartAutoCDNRedirectAndBindingReuse(t *testing.T) {
	var cdnHits atomic.Int32
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cdnHits.Add(1)
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("VIDEO-DATA"))
	}))
	defer cdnSrv.Close()

	var embyHits atomic.Int32
	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		embyHits.Add(1)
		w.Header().Set("Location", cdnSrv.URL+"/cdn/movie.mkv?sign=ephemeral_sig&expires=1999999999")
		w.WriteHeader(http.StatusFound)
	}))
	defer embySrv.Close()

	fix := setupProxyFixture(t, embySrv.URL)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tm := transport.NewManager(fix.store, fix.upClient, config.Default().Transport, nil, logger)
	tm.SetAllowPrivateRedirectTargetsForTest(true)
	fix.streamer.SetTransportManager(tm)

	sess := fix.createSession(t, "up-ps-redirect")
	sess.ClientName = "Infuse"
	cc := fix.callContext()
	cc.Upstream.TransportMode = transport.PolicyAuto
	cc.Upstream.AllowDirectRedirect = true

	// 1st GET Range request -> inspects upstream once and returns 302 with safe headers.
	req1 := httptest.NewRequest(http.MethodGet, "/Videos/virt/stream.mkv", nil)
	req1.Header.Set("Range", "bytes=0-65535")
	rec1 := httptest.NewRecorder()
	fix.streamer.ServeVideoStream(rec1, req1, sess, cc, "mkv")

	if rec1.Code != http.StatusFound {
		t.Fatalf("expected 302, got %d body=%s", rec1.Code, rec1.Body.String())
	}
	loc1 := rec1.Header().Get("Location")
	if !strings.HasPrefix(loc1, cdnSrv.URL+"/cdn/movie.mkv") {
		t.Fatalf("unexpected Location header: %q", loc1)
	}
	if rec1.Header().Get("Cache-Control") != "private, no-store" || rec1.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("missing security headers on 302: cc=%q rp=%q", rec1.Header().Get("Cache-Control"), rec1.Header().Get("Referrer-Policy"))
	}
	if cdnHits.Load() != 0 {
		t.Fatalf("Relay must not download CDN media bytes on 302 redirect; cdnHits=%d", cdnHits.Load())
	}
	if embyHits.Load() != 1 {
		t.Fatalf("expected 1 upstream hop, got %d", embyHits.Load())
	}

	// 2nd Range seek for the exact same PlaySessionId -> reuses in-memory redirect binding (no extra upstream hit!).
	req2 := httptest.NewRequest(http.MethodHead, "/Videos/virt/stream.mkv", nil)
	req2.Header.Set("Range", "bytes=65536-131071")
	rec2 := httptest.NewRecorder()
	fix.streamer.ServeVideoStream(rec2, req2, sess, cc, "mkv")
	if rec2.Code != http.StatusFound || rec2.Header().Get("Location") != loc1 {
		t.Fatalf("expected binding reuse 302 to %q, got %d %q", loc1, rec2.Code, rec2.Header().Get("Location"))
	}
	if embyHits.Load() != 1 {
		t.Fatalf("expected redirect binding reuse without re-querying upstream, embyHits=%d", embyHits.Load())
	}

	// Verify SQLite session recorded honest transport_mode=cdn_redirect and 0 proxied bytes.
	gotSess, err := fix.store.GetPlaybackSession(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("GetPlaybackSession: %v", err)
	}
	if gotSess.TransportMode != transport.ModeCDNRedirect || gotSess.BytesSent != 0 {
		t.Fatalf("expected cdn_redirect with 0 bytes_sent, got mode=%q bytes=%d", gotSess.TransportMode, gotSess.BytesSent)
	}
}

func TestServeVideoStream_PolicyDirectBindingReuse(t *testing.T) {
	var authHits, unauthHits atomic.Int32
	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authenticated := r.Header.Get("X-Emby-Token") != "" ||
			r.Header.Get("Authorization") != "" ||
			r.Header.Get("X-Emby-Authorization") != ""
		if authenticated {
			authHits.Add(1)
		} else {
			unauthHits.Add(1)
			if got := r.Header.Get("Range"); got != "bytes=0-65535" {
				t.Errorf("unauthenticated proof Range = %q, want bytes=0-65535", got)
			}
		}
		w.Header().Set("Content-Type", "video/x-matroska")
		w.Header().Set("Content-Range", "bytes 0-10/100")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("DIRECT-DATA"))
	}))
	defer embySrv.Close()

	fix := setupProxyFixture(t, embySrv.URL)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tm := transport.NewManager(fix.store, fix.upClient, config.Default().Transport, nil, logger)
	tm.SetAllowPrivateRedirectTargetsForTest(true)
	fix.streamer.SetTransportManager(tm)

	sess := fix.createSession(t, "up-ps-direct")
	sess.ClientName = "Infuse"
	cc := fix.callContext()
	cc.Upstream.TransportMode = transport.PolicyDirect
	cc.Upstream.AllowDirectRedirect = true

	// The first Range request performs the authenticated stream request and unauthenticated proof.
	req1 := httptest.NewRequest(http.MethodGet, "/Videos/virt/stream.mkv", nil)
	req1.Header.Set("Range", "bytes=0-65535")
	rec1 := httptest.NewRecorder()
	fix.streamer.ServeVideoStream(rec1, req1, sess, cc, "mkv")
	if rec1.Code != http.StatusFound {
		t.Fatalf("expected direct 302, got %d body=%s", rec1.Code, rec1.Body.String())
	}
	loc1 := rec1.Header().Get("Location")
	if !strings.Contains(loc1, "/Videos/") || !strings.HasPrefix(loc1, embySrv.URL) {
		t.Fatalf("unexpected direct Location header: %q", loc1)
	}
	if authHits.Load() != 1 || unauthHits.Load() != 1 {
		t.Fatalf("expected one authenticated request and one unauthenticated proof, auth=%d unauth=%d", authHits.Load(), unauthHits.Load())
	}

	// A second seek in the same session reuses the verified direct binding.
	req2 := httptest.NewRequest(http.MethodHead, "/Videos/virt/stream.mkv", nil)
	req2.Header.Set("Range", "bytes=65536-131071")
	rec2 := httptest.NewRecorder()
	fix.streamer.ServeVideoStream(rec2, req2, sess, cc, "mkv")
	if rec2.Code != http.StatusFound || rec2.Header().Get("Location") != loc1 {
		t.Fatalf("expected binding reuse 302 to %q, got %d %q", loc1, rec2.Code, rec2.Header().Get("Location"))
	}
	if authHits.Load() != 1 || unauthHits.Load() != 1 {
		t.Fatalf("expected direct binding reuse without another origin request, auth=%d unauth=%d", authHits.Load(), unauthHits.Load())
	}

	gotSess, err := fix.store.GetPlaybackSession(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("GetPlaybackSession: %v", err)
	}
	if gotSess.TransportMode != transport.ModeDirect || gotSess.BytesSent != 0 {
		t.Fatalf("expected direct mode with 0 bytes_sent, got mode=%q bytes=%d", gotSess.TransportMode, gotSess.BytesSent)
	}
}

func TestServeVideoStream_SmartAutoProxyFallbackNoDoubleFetch(t *testing.T) {
	var hits atomic.Int32
	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "video/x-matroska")
		w.Header().Set("Content-Range", "bytes 0-11/12")
		w.Header().Set("Content-Length", "12")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("DIRECT-BYTES"))
	}))
	defer embySrv.Close()

	fix := setupProxyFixture(t, embySrv.URL)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tm := transport.NewManager(fix.store, fix.upClient, config.Default().Transport, nil, logger)
	fix.streamer.SetTransportManager(tm)

	sess := fix.createSession(t, "up-ps-proxy-fb")
	sess.ClientName = "Infuse"
	cc := fix.callContext()
	cc.Upstream.TransportMode = transport.PolicyAuto
	cc.Upstream.AllowDirectRedirect = true

	req := httptest.NewRequest(http.MethodGet, "/Videos/virt/stream.mkv", nil)
	req.Header.Set("Range", "bytes=0-11")
	rec := httptest.NewRecorder()
	fix.streamer.ServeVideoStream(rec, req, sess, cc, "mkv")

	if rec.Code != http.StatusPartialContent || rec.Body.String() != "DIRECT-BYTES" {
		t.Fatalf("expected 206 DIRECT-BYTES, got %d %q", rec.Code, rec.Body.String())
	}
	if hits.Load() != 1 {
		t.Fatalf("expected single upstream request (no double-fetch on proxy fallback), got %d", hits.Load())
	}

	gotSess, err := fix.store.GetPlaybackSession(context.Background(), sess.ID)
	if err != nil {
		t.Fatalf("GetPlaybackSession: %v", err)
	}
	if gotSess.TransportMode != transport.ModeProxy || gotSess.FallbackReason == "" || gotSess.BytesSent != 12 {
		t.Fatalf("expected proxy fallback recorded with 12 bytes, got mode=%q fb=%q bytes=%d", gotSess.TransportMode, gotSess.FallbackReason, gotSess.BytesSent)
	}
}

func TestServeVideoStream_HeadDoesNotPoisonBindingAndAuthHeaderIsolation(t *testing.T) {
	const upToken = "UPSTREAM_BIND_TOKEN_12345"
	var cdnHits, embyGetHits atomic.Int32
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cdnHits.Add(1)
		if hdr := strings.TrimSpace(r.Header.Get("X-Emby-Token")); hdr != "" && hdr != upToken {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("invalid token"))
			return
		}
		w.Header().Set("Content-Type", "video/x-matroska")
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Range", "bytes 0-5/6")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("CDNVID"))
	}))
	defer cdnSrv.Close()

	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Type", "video/x-matroska")
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", "6")
			w.WriteHeader(http.StatusOK)
			return
		}
		embyGetHits.Add(1)
		w.Header().Set("Location", cdnSrv.URL+"/play/video/clip.mkv?api_key="+upToken)
		w.WriteHeader(http.StatusFound)
	}))
	defer embySrv.Close()

	fix := setupProxyFixture(t, embySrv.URL)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tm := transport.NewManager(fix.store, fix.upClient, config.Default().Transport, nil, logger)
	tm.SetAllowPrivateRedirectTargetsForTest(true)
	fix.streamer.SetTransportManager(tm)

	sess := fix.createSession(t, "up-ps-head-iso")
	sess.ClientName = "SenPlayer"
	cc := fix.callContext()
	cc.AccessToken = upToken
	cc.Upstream.TransportMode = transport.PolicyAuto
	cc.Upstream.AllowDirectRedirect = true
	cc.Upstream.AllowTokenRedirect = true

	// 1. Initial HEAD returns 200 metadata cleanly and MUST NOT cache a redirect binding.
	headReq := httptest.NewRequest(http.MethodHead, "/Videos/virt/stream.mkv", nil)
	headRec := httptest.NewRecorder()
	fix.streamer.ServeVideoStream(headRec, headReq, sess, cc, "mkv")
	if headRec.Code != http.StatusOK {
		t.Fatalf("HEAD status=%d, want 200", headRec.Code)
	}
	if _, hasBinding := fix.sm.GetRedirectBinding(sess.ID); hasBinding {
		t.Fatalf("HEAD must not create a session redirect binding")
	}

	// 2. Query-only GET resolves 302 to CDN and caches RedirectBinding.
	getClean := httptest.NewRequest(http.MethodGet, "/Videos/virt/stream.mkv", nil)
	getClean.Header.Set("Range", "bytes=0-5")
	recClean := httptest.NewRecorder()
	fix.streamer.ServeVideoStream(recClean, getClean, sess, cc, "mkv")
	if recClean.Code != http.StatusFound || !strings.HasPrefix(recClean.Header().Get("Location"), cdnSrv.URL) {
		t.Fatalf("expected 302 to CDN, got %d loc=%q", recClean.Code, recClean.Header().Get("Location"))
	}

	// 3. Subsequent GET carrying X-Emby-Token MUST NOT reuse the query-only binding; it detects
	//    the CDN's 401 on forwarded X-Emby-Token and falls back smoothly to Proxy Pass (206 CDNVID)!
	getHdr := httptest.NewRequest(http.MethodGet, "/Videos/virt/stream.mkv", nil)
	getHdr.Header.Set("Range", "bytes=0-5")
	getHdr.Header.Set("X-Emby-Token", "RELAY_LOCAL_USER_TOKEN_XYZ")
	recHdr := httptest.NewRecorder()
	fix.streamer.ServeVideoStream(recHdr, getHdr, sess, cc, "mkv")
	if recHdr.Code != http.StatusPartialContent || recHdr.Body.String() != "CDNVID" {
		t.Fatalf("expected seamless Proxy Pass 206 'CDNVID' when client sends X-Emby-Token, got %d body=%q", recHdr.Code, recHdr.Body.String())
	}
}
