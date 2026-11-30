package cache

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultCacheTTL   = 30 * time.Second
	defaultMaxEntries = 4096
)

type entry struct {
	key       string
	value     any
	expiresAt time.Time
}

type flight struct {
	done        chan struct{}
	cancel      context.CancelFunc
	val         any
	err         error
	waiters     int
	finished    bool
	canceled    bool
	invalidated bool
}

// Cache is a thread-safe bounded TTL cache with per-user key scoping and
// built-in singleflight request coalescing.
type Cache struct {
	defaultTTL time.Duration
	maxEntries int
	now        func() time.Time

	// Lock hierarchy: always acquire flightMu before mu, never the reverse.
	flightMu sync.Mutex
	flights  map[string]*flight

	mu      sync.RWMutex
	entries map[string]*list.Element
	order   *list.List // front = newest, back = oldest
	gen     atomic.Uint64
}

// New constructs a bounded TTL cache. Non-positive defaultTTL or maxEntries
// fall back to safe defaults so entries always expire and memory stays bounded.
func New(defaultTTL time.Duration, maxEntries int) *Cache {
	if defaultTTL <= 0 {
		defaultTTL = defaultCacheTTL
	}
	if maxEntries <= 0 {
		maxEntries = defaultMaxEntries
	}
	return &Cache{
		defaultTTL: defaultTTL,
		maxEntries: maxEntries,
		now:        time.Now,
		flights:    make(map[string]*flight),
		entries:    make(map[string]*list.Element),
		order:      list.New(),
	}
}

// BuildUserKey builds a strictly user-scoped cache key in the format
// "u:<userID>:<namespace>:<key>" to prevent cross-user cache leaks.
func BuildUserKey(userID, namespace, key string) string {
	return "u:" + userID + ":" + namespace + ":" + key
}

// Get retrieves a non-expired value from the cache.
func (c *Cache) Get(key string) (any, bool) {
	now := c.now()

	c.mu.RLock()
	elem, ok := c.entries[key]
	if !ok {
		c.mu.RUnlock()
		return nil, false
	}
	ent := elem.Value.(*entry)
	if !now.Before(ent.expiresAt) {
		c.mu.RUnlock()
		// Clean up expired entry under write lock after double-checking.
		c.mu.Lock()
		if curElem, exists := c.entries[key]; exists {
			curEnt := curElem.Value.(*entry)
			if !c.now().Before(curEnt.expiresAt) {
				c.order.Remove(curElem)
				delete(c.entries, key)
			}
		}
		c.mu.Unlock()
		return nil, false
	}
	val := ent.value
	c.mu.RUnlock()
	return val, true
}

// Set stores a value in the cache. If ttl <= 0, the cache's defaultTTL is used.
// When the cache is at capacity, expired entries are evicted first, followed by
// the oldest remaining entries.
func (c *Cache) Set(key string, val any, ttl time.Duration) {
	c.flightMu.Lock()
	if f, ok := c.flights[key]; ok {
		f.invalidated = true
		delete(c.flights, key)
	}
	c.setEntry(key, val, ttl)
	c.flightMu.Unlock()
}

// setEntry writes into the underlying map/list under c.mu.
func (c *Cache) setEntry(key string, val any, ttl time.Duration) {
	if ttl <= 0 {
		ttl = c.defaultTTL
	}
	now := c.now()
	expiresAt := now.Add(ttl)

	c.mu.Lock()
	defer c.mu.Unlock()

	if elem, ok := c.entries[key]; ok {
		ent := elem.Value.(*entry)
		ent.value = val
		ent.expiresAt = expiresAt
		c.order.MoveToFront(elem)
		return
	}

	if len(c.entries) >= c.maxEntries {
		c.evictExpiredLocked(now)
		for len(c.entries) >= c.maxEntries {
			oldest := c.order.Back()
			if oldest == nil {
				break
			}
			ent := oldest.Value.(*entry)
			c.order.Remove(oldest)
			delete(c.entries, ent.key)
		}
	}

	elem := c.order.PushFront(&entry{
		key:       key,
		value:     val,
		expiresAt: expiresAt,
	})
	c.entries[key] = elem
}

func (c *Cache) evictExpiredLocked(now time.Time) {
	for elem := c.order.Back(); elem != nil; {
		prev := elem.Prev()
		ent := elem.Value.(*entry)
		if !now.Before(ent.expiresAt) {
			c.order.Remove(elem)
			delete(c.entries, ent.key)
		}
		elem = prev
	}
}

// Generation returns the monotonically increasing invalidation epoch of the cache.
// Background loaders can snapshot this value before starting and call SetIfGeneration
// so stale results are never written after a permission/account/library invalidation.
func (c *Cache) Generation() uint64 {
	return c.gen.Load()
}

// SetIfGeneration stores val only if no invalidation occurred since expectedGen.
func (c *Cache) SetIfGeneration(key string, val any, ttl time.Duration, expectedGen uint64) bool {
	c.flightMu.Lock()
	defer c.flightMu.Unlock()
	if c.gen.Load() != expectedGen {
		return false
	}
	if f, ok := c.flights[key]; ok {
		f.invalidated = true
		delete(c.flights, key)
	}
	c.setEntry(key, val, ttl)
	return true
}

// Delete removes a key from the cache and invalidates any in-flight loader for
// that key so stale data cannot be written back.
func (c *Cache) Delete(key string) {
	c.flightMu.Lock()
	c.gen.Add(1)
	if f, ok := c.flights[key]; ok {
		f.invalidated = true
		delete(c.flights, key)
	}
	c.mu.Lock()
	if elem, ok := c.entries[key]; ok {
		c.order.Remove(elem)
		delete(c.entries, key)
	}
	c.mu.Unlock()
	c.flightMu.Unlock()
}

// InvalidateUser removes all cached entries scoped to userID (prefix "u:<userID>:").
func (c *Cache) InvalidateUser(userID string) {
	c.InvalidatePrefix("u:" + userID + ":")
}

// InvalidateAll removes all cached entries and invalidates all in-flight loaders.
func (c *Cache) InvalidateAll() {
	c.InvalidatePrefix("")
}

// InvalidatePrefix removes all cached entries whose keys start with prefix and
// invalidates matching in-flight loaders.
func (c *Cache) InvalidatePrefix(prefix string) {
	c.flightMu.Lock()
	c.gen.Add(1)
	for k, f := range c.flights {
		if strings.HasPrefix(k, prefix) {
			f.invalidated = true
			delete(c.flights, k)
		}
	}
	c.mu.Lock()
	for k, elem := range c.entries {
		if strings.HasPrefix(k, prefix) {
			c.order.Remove(elem)
			delete(c.entries, k)
		}
	}
	c.mu.Unlock()
	c.flightMu.Unlock()
}

// Do returns the cached value for key if present and unexpired. Otherwise, it
// executes fn while coalescing concurrent callers for the same key via
// singleflight. Successful results are cached with ttl (or defaultTTL if <= 0).
// Waiters honor ctx cancellation without aborting the shared flight while other
// waiters remain active; if all waiters cancel, the shared flight's context is
// canceled as well.
func (c *Cache) Do(ctx context.Context, key string, ttl time.Duration, fn func(context.Context) (any, error)) (any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if val, ok := c.Get(key); ok {
		return val, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if fn == nil {
		return nil, errors.New("cache: loader function is nil")
	}

	c.flightMu.Lock()
	// Re-check cache under flightMu to close the race between Get and flight lookup.
	if val, ok := c.getReadOnly(key); ok {
		c.flightMu.Unlock()
		return val, nil
	}

	f, exists := c.flights[key]
	if exists {
		f.waiters++
		c.flightMu.Unlock()
	} else {
		flightCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		f = &flight{
			done:    make(chan struct{}),
			cancel:  cancel,
			waiters: 1,
		}
		c.flights[key] = f
		c.flightMu.Unlock()

		go c.runFlight(flightCtx, key, ttl, f, fn)
	}

	select {
	case <-f.done:
		return f.val, f.err
	case <-ctx.Done():
		c.flightMu.Lock()
		if !f.finished {
			f.waiters--
			if f.waiters <= 0 {
				f.canceled = true
				if c.flights[key] == f {
					delete(c.flights, key)
				}
				f.cancel()
			}
		}
		c.flightMu.Unlock()
		return nil, ctx.Err()
	}
}

func (c *Cache) getReadOnly(key string) (any, bool) {
	now := c.now()
	c.mu.RLock()
	elem, ok := c.entries[key]
	if !ok {
		c.mu.RUnlock()
		return nil, false
	}
	ent := elem.Value.(*entry)
	if !now.Before(ent.expiresAt) {
		c.mu.RUnlock()
		return nil, false
	}
	val := ent.value
	c.mu.RUnlock()
	return val, true
}

func (c *Cache) runFlight(flightCtx context.Context, key string, ttl time.Duration, f *flight, fn func(context.Context) (any, error)) {
	var (
		val any
		err error
	)
	defer func() {
		if r := recover(); r != nil {
			val = nil
			err = fmt.Errorf("cache loader panic: %v", r)
		}
		c.flightMu.Lock()
		f.val = val
		f.err = err
		if err == nil && !f.invalidated && !f.canceled {
			c.setEntry(key, val, ttl)
		}
		if c.flights[key] == f {
			delete(c.flights, key)
		}
		f.finished = true
		close(f.done)
		c.flightMu.Unlock()
		f.cancel()
	}()

	val, err = fn(flightCtx)
}
