package metrics

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"relay/internal/storage"
)

const (
	defaultFlushInterval  = 5 * time.Second
	defaultSampleInterval = time.Second
	subscriberBufferSize  = 8
	periodicFlushTimeout  = 5 * time.Second
	finalFlushTimeout     = 5 * time.Second
)

// TrafficKey identifies a traffic aggregation dimension for minute-level
// SQLite persistence.
type TrafficKey struct {
	UserID            string
	UpstreamID        string
	UpstreamAccountID string
}

// Snapshot represents a point-in-time live telemetry sample broadcast to SSE
// subscribers and dashboard endpoints.
type Snapshot struct {
	CurrentInBPS          int64            `json:"current_in_bps"`
	CurrentOutBPS         int64            `json:"current_out_bps"`
	ActiveHTTPConnections int64            `json:"active_http_connections"`
	SessionConnections    map[string]int64 `json:"session_connections"`
	Timestamp             time.Time        `json:"timestamp"`
}

type bucketKey struct {
	bucketStart int64 // UTC Unix timestamp truncated to the minute
	key         TrafficKey
}

type trafficDelta struct {
	bytesIn     int64
	bytesOut    int64
	requests    int64
	peakBPS     int64
	secBytesIn  int64
	secBytesOut int64
}

// Collector aggregates high-frequency proxy traffic in memory, flushes minute
// buckets in batches to SQLite, tracks per-session and total active HTTP
// connections, and broadcasts live telemetry snapshots to subscribers.
type Collector struct {
	store          *storage.Store
	flushInterval  time.Duration
	sampleInterval time.Duration
	now            func() time.Time

	windowBytesIn  atomic.Int64
	windowBytesOut atomic.Int64
	currentInBPS   atomic.Int64
	currentOutBPS  atomic.Int64

	// Lock hierarchy: flushMu -> mu (never the reverse).
	flushMu sync.Mutex
	mu      sync.Mutex
	pending map[bucketKey]*trafficDelta

	connMu            sync.RWMutex
	totalHTTPConns    atomic.Int64
	unscopedHTTPConns int64
	sessionConns      map[string]int64

	subMu       sync.RWMutex
	nextSubID   uint64
	subscribers map[uint64]chan Snapshot

	startOnce sync.Once
	done      chan struct{}
}

// NewCollector creates a Collector backed by store. If flushInterval <= 0,
// a default 5-second batch flush interval is used.
func NewCollector(store *storage.Store, flushInterval time.Duration) *Collector {
	if flushInterval <= 0 {
		flushInterval = defaultFlushInterval
	}
	return &Collector{
		store:          store,
		flushInterval:  flushInterval,
		sampleInterval: defaultSampleInterval,
		now:            time.Now,
		pending:        make(map[bucketKey]*trafficDelta),
		sessionConns:   make(map[string]int64),
		subscribers:    make(map[uint64]chan Snapshot),
		done:           make(chan struct{}),
	}
}

// RecordBytes records inbound/outbound bytes and optional request count into
// in-memory minute buckets and the 1-second rolling BPS counters without ever
// touching SQLite on the hot streaming path.
func (c *Collector) RecordBytes(key TrafficKey, bytesIn, bytesOut int64, isRequest bool) {
	if bytesIn < 0 {
		bytesIn = 0
	}
	if bytesOut < 0 {
		bytesOut = 0
	}
	if bytesIn == 0 && bytesOut == 0 && !isRequest {
		return
	}

	if bytesIn > 0 {
		c.windowBytesIn.Add(bytesIn)
	}
	if bytesOut > 0 {
		c.windowBytesOut.Add(bytesOut)
	}

	bk := bucketKey{
		bucketStart: c.now().UTC().Truncate(time.Minute).Unix(),
		key:         key,
	}

	c.mu.Lock()
	d, ok := c.pending[bk]
	if !ok {
		d = &trafficDelta{}
		c.pending[bk] = d
	}
	d.bytesIn += bytesIn
	d.bytesOut += bytesOut
	if isRequest {
		d.requests++
	}
	d.secBytesIn += bytesIn
	d.secBytesOut += bytesOut

	maxSecBytes := d.secBytesIn
	if d.secBytesOut > maxSecBytes {
		maxSecBytes = d.secBytesOut
	}
	curBPS := maxSecBytes * 8
	if curBPS > d.peakBPS {
		d.peakBPS = curBPS
	}
	c.mu.Unlock()
}

// IncHTTPConn increments active HTTP connection counters for sessionID and the
// global total.
func (c *Collector) IncHTTPConn(sessionID string) {
	c.connMu.Lock()
	if sessionID == "" {
		c.unscopedHTTPConns++
	} else {
		c.sessionConns[sessionID]++
	}
	c.totalHTTPConns.Add(1)
	c.connMu.Unlock()
}

// DecHTTPConn decrements active HTTP connection counters for sessionID and the
// global total, flooring at 0 and removing empty session entries from the map.
func (c *Collector) DecHTTPConn(sessionID string) {
	c.connMu.Lock()
	if sessionID == "" {
		if c.unscopedHTTPConns > 0 {
			c.unscopedHTTPConns--
			if c.totalHTTPConns.Add(-1) < 0 {
				c.totalHTTPConns.Store(0)
			}
		}
	} else {
		cur := c.sessionConns[sessionID]
		if cur > 0 {
			if cur == 1 {
				delete(c.sessionConns, sessionID)
			} else {
				c.sessionConns[sessionID] = cur - 1
			}
			if c.totalHTTPConns.Add(-1) < 0 {
				c.totalHTTPConns.Store(0)
			}
		}
	}
	c.connMu.Unlock()
}

// SessionHTTPConns returns the current number of active HTTP connections bound
// to sessionID.
func (c *Collector) SessionHTTPConns(sessionID string) int64 {
	c.connMu.RLock()
	defer c.connMu.RUnlock()
	if sessionID == "" {
		return c.unscopedHTTPConns
	}
	return c.sessionConns[sessionID]
}

// TotalHTTPConns returns the total number of active HTTP connections across all
// sessions and unscoped requests.
func (c *Collector) TotalHTTPConns() int64 {
	return c.totalHTTPConns.Load()
}

// Flush drains all pending in-memory minute buckets and persists them in a
// single batch transaction via store.UpsertTrafficBatch. If persistence fails,
// drained deltas are merged back into the pending map so no bytes are lost.
func (c *Collector) Flush(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	c.flushMu.Lock()
	defer c.flushMu.Unlock()

	c.mu.Lock()
	if len(c.pending) == 0 {
		c.mu.Unlock()
		return nil
	}
	drained := c.pending
	c.pending = make(map[bucketKey]*trafficDelta)
	c.mu.Unlock()

	if c.store == nil {
		return nil
	}

	records := make([]storage.TrafficRecord, 0, len(drained))
	for bk, d := range drained {
		records = append(records, storage.TrafficRecord{
			BucketStart:       time.Unix(bk.bucketStart, 0).UTC(),
			UserID:            bk.key.UserID,
			UpstreamID:        bk.key.UpstreamID,
			UpstreamAccountID: bk.key.UpstreamAccountID,
			BytesIn:           d.bytesIn,
			BytesOut:          d.bytesOut,
			RequestsCount:     d.requests,
			PeakBPS:           d.peakBPS,
		})
	}

	if err := c.store.UpsertTrafficBatch(ctx, records); err != nil {
		c.restorePending(drained)
		return err
	}
	return nil
}

func (c *Collector) restorePending(drained map[bucketKey]*trafficDelta) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for bk, d := range drained {
		existing, ok := c.pending[bk]
		if ok {
			existing.bytesIn += d.bytesIn
			existing.bytesOut += d.bytesOut
			existing.requests += d.requests
			if d.peakBPS > existing.peakBPS {
				existing.peakBPS = d.peakBPS
			}
		} else {
			c.pending[bk] = &trafficDelta{
				bytesIn:  d.bytesIn,
				bytesOut: d.bytesOut,
				requests: d.requests,
				peakBPS:  d.peakBPS,
			}
		}
	}
}

// Snapshot returns a copy of the latest live traffic and HTTP connection stats.
func (c *Collector) Snapshot() Snapshot {
	c.connMu.RLock()
	sessionCopy := make(map[string]int64, len(c.sessionConns))
	for k, v := range c.sessionConns {
		sessionCopy[k] = v
	}
	totalConns := c.totalHTTPConns.Load()
	c.connMu.RUnlock()

	return Snapshot{
		CurrentInBPS:          c.currentInBPS.Load(),
		CurrentOutBPS:         c.currentOutBPS.Load(),
		ActiveHTTPConnections: totalConns,
		SessionConnections:    sessionCopy,
		Timestamp:             c.now().UTC(),
	}
}

// Subscribe registers a live Snapshot listener with a buffered channel of size
// 8 and returns the receive channel plus an idempotent unsubscribe callback.
func (c *Collector) Subscribe() (<-chan Snapshot, func()) {
	ch := make(chan Snapshot, subscriberBufferSize)

	c.subMu.Lock()
	c.nextSubID++
	id := c.nextSubID
	c.subscribers[id] = ch
	c.subMu.Unlock()

	var once sync.Once
	unsubscribe := func() {
		once.Do(func() {
			c.subMu.Lock()
			if sub, ok := c.subscribers[id]; ok {
				delete(c.subscribers, id)
				close(sub)
			}
			c.subMu.Unlock()
		})
	}
	return ch, unsubscribe
}

// Start launches the background telemetry loop that updates 1-second rolling
// BPS counters, broadcasts Snapshot frames to subscribers, periodically flushes
// aggregated traffic buckets to SQLite, and performs a final flush on shutdown.
func (c *Collector) Start(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	c.startOnce.Do(func() {
		go c.run(ctx)
	})
}

func (c *Collector) run(ctx context.Context) {
	defer close(c.done)

	sampleTicker := time.NewTicker(c.sampleInterval)
	defer sampleTicker.Stop()

	flushTicker := time.NewTicker(c.flushInterval)
	defer flushTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			flushCtx, cancel := context.WithTimeout(context.Background(), finalFlushTimeout)
			_ = c.Flush(flushCtx)
			cancel()
			return
		case <-sampleTicker.C:
			c.sampleTick()
		case <-flushTicker.C:
			flushCtx, cancel := context.WithTimeout(ctx, periodicFlushTimeout)
			_ = c.Flush(flushCtx)
			cancel()
		}
	}
}

func (c *Collector) sampleTick() {
	inBytes := c.windowBytesIn.Swap(0)
	outBytes := c.windowBytesOut.Swap(0)

	var inBPS, outBPS int64
	if c.sampleInterval == time.Second {
		inBPS = inBytes * 8
		outBPS = outBytes * 8
	} else {
		secs := c.sampleInterval.Seconds()
		if secs <= 0 {
			secs = 1
		}
		inBPS = int64(float64(inBytes*8) / secs)
		outBPS = int64(float64(outBytes*8) / secs)
	}

	c.currentInBPS.Store(inBPS)
	c.currentOutBPS.Store(outBPS)

	c.mu.Lock()
	for _, d := range c.pending {
		d.secBytesIn = 0
		d.secBytesOut = 0
	}
	c.mu.Unlock()

	c.broadcast(c.Snapshot())
}

func (c *Collector) broadcast(snap Snapshot) {
	c.subMu.RLock()
	defer c.subMu.RUnlock()

	for _, ch := range c.subscribers {
		copySnap := cloneSnapshot(snap)
		select {
		case ch <- copySnap:
		default:
			// Drop the oldest stale frame so slow subscribers never block
			// telemetry or streaming goroutines.
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- copySnap:
			default:
			}
		}
	}
}

func cloneSnapshot(s Snapshot) Snapshot {
	copied := make(map[string]int64, len(s.SessionConnections))
	for k, v := range s.SessionConnections {
		copied[k] = v
	}
	s.SessionConnections = copied
	return s
}
