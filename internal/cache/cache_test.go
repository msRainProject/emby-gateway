package cache

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBuildUserKeyAndIsolation(t *testing.T) {
	k1 := BuildUserKey("user-1", "items", "latest")
	k2 := BuildUserKey("user-2", "items", "latest")
	k3 := BuildUserKey("user-10", "items", "latest")

	if k1 != "u:user-1:items:latest" {
		t.Fatalf("unexpected key format: %q", k1)
	}
	if k1 == k2 {
		t.Fatalf("expected distinct keys for different users")
	}

	c := New(time.Minute, 16)
	c.Set(k1, "secret-user-1", 0)
	c.Set(k2, "secret-user-2", 0)
	c.Set(k3, "secret-user-10", 0)

	if v, ok := c.Get(k1); !ok || v != "secret-user-1" {
		t.Fatalf("expected user-1 value, got %v, %v", v, ok)
	}
	if v, ok := c.Get(k2); !ok || v != "secret-user-2" {
		t.Fatalf("expected user-2 value, got %v, %v", v, ok)
	}

	// Invalidating user-1 must NOT affect user-10 or user-2.
	c.InvalidateUser("user-1")

	if _, ok := c.Get(k1); ok {
		t.Fatalf("expected user-1 key to be invalidated")
	}
	if v, ok := c.Get(k2); !ok || v != "secret-user-2" {
		t.Fatalf("expected user-2 key to remain, got %v, %v", v, ok)
	}
	if v, ok := c.Get(k3); !ok || v != "secret-user-10" {
		t.Fatalf("expected user-10 key to remain, got %v, %v", v, ok)
	}
}

func TestSetGetTTLExpiration(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	c := New(10*time.Second, 10)
	c.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	// Default TTL (ttl <= 0)
	c.Set("k-default", "v1", 0)
	// Explicit shorter TTL
	c.Set("k-short", "v2", 3*time.Second)
	// Nil value is cacheable
	c.Set("k-nil", nil, 5*time.Second)

	if v, ok := c.Get("k-nil"); !ok || v != nil {
		t.Fatalf("expected cached nil value, got %v, %v", v, ok)
	}

	advance(3 * time.Second)
	if _, ok := c.Get("k-short"); ok {
		t.Fatalf("expected k-short to expire at 3s")
	}
	if v, ok := c.Get("k-default"); !ok || v != "v1" {
		t.Fatalf("expected k-default to still be valid at 3s, got %v, %v", v, ok)
	}

	advance(7 * time.Second)
	if _, ok := c.Get("k-default"); ok {
		t.Fatalf("expected k-default to expire at 10s")
	}
}

func TestEvictionExpiredFirstThenOldest(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	c := New(time.Minute, 3)
	c.now = func() time.Time { return now }

	c.Set("k1", 1, 60*time.Second) // oldest live
	c.Set("k2", 2, 5*time.Second)  // expires soon
	c.Set("k3", 3, 60*time.Second)

	// Advance past k2 expiry, then insert k4: k2 should be evicted instead of k1.
	now = now.Add(10 * time.Second)
	c.Set("k4", 4, 60*time.Second)

	if _, ok := c.Get("k2"); ok {
		t.Fatalf("expected expired k2 to be evicted")
	}
	for _, k := range []string{"k1", "k3", "k4"} {
		if _, ok := c.Get(k); !ok {
			t.Fatalf("expected live key %s to remain after expired eviction", k)
		}
	}

	// Refresh k1 so k3 becomes the oldest live key.
	c.Set("k1", 10, 60*time.Second)

	// Insert k5 at capacity: k3 (oldest) should be evicted.
	c.Set("k5", 5, 60*time.Second)
	if _, ok := c.Get("k3"); ok {
		t.Fatalf("expected oldest live key k3 to be evicted")
	}
	if v, ok := c.Get("k1"); !ok || v != 10 {
		t.Fatalf("expected refreshed k1=10 to remain, got %v, %v", v, ok)
	}
	if _, ok := c.Get("k4"); !ok {
		t.Fatalf("expected k4 to remain")
	}
	if _, ok := c.Get("k5"); !ok {
		t.Fatalf("expected k5 to remain")
	}
}

func TestDeleteAndInvalidatePrefix(t *testing.T) {
	c := New(time.Minute, 16)
	c.Set("u:a:views:1", "v1", 0)
	c.Set("u:a:views:2", "v2", 0)
	c.Set("u:a:items:1", "i1", 0)
	c.Set("u:b:views:1", "bv1", 0)

	c.Delete("u:a:views:1")
	if _, ok := c.Get("u:a:views:1"); ok {
		t.Fatalf("expected deleted key to be absent")
	}
	if _, ok := c.Get("u:a:views:2"); !ok {
		t.Fatalf("expected sibling key to remain")
	}

	c.InvalidatePrefix("u:a:views:")
	if _, ok := c.Get("u:a:views:2"); ok {
		t.Fatalf("expected prefix-matched key to be removed")
	}
	if _, ok := c.Get("u:a:items:1"); !ok {
		t.Fatalf("expected non-matching namespace key to remain")
	}
	if _, ok := c.Get("u:b:views:1"); !ok {
		t.Fatalf("expected other user key to remain")
	}
}

func TestDoSingleflightCoalescing(t *testing.T) {
	c := New(time.Minute, 32)
	key := BuildUserKey("u1", "library", "movies")

	var calls atomic.Int32
	gate := make(chan struct{})
	started := make(chan struct{}, 1)

	const goroutines = 20
	var wg sync.WaitGroup
	results := make([]any, goroutines)
	errs := make([]error, goroutines)

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = c.Do(context.Background(), key, time.Minute, func(ctx context.Context) (any, error) {
				calls.Add(1)
				select {
				case started <- struct{}{}:
				default:
				}
				<-gate
				return "movie-list", nil
			})
		}(i)
	}

	<-started
	time.Sleep(20 * time.Millisecond)
	close(gate)
	wg.Wait()

	if got := calls.Load(); got != 1 {
		t.Fatalf("expected singleflight loader to run once, ran %d times", got)
	}
	for i := 0; i < goroutines; i++ {
		if errs[i] != nil {
			t.Fatalf("goroutine %d unexpected error: %v", i, errs[i])
		}
		if results[i] != "movie-list" {
			t.Fatalf("goroutine %d unexpected value: %v", i, results[i])
		}
	}

	// Subsequent call must be served from cache without calling fn again.
	val, err := c.Do(context.Background(), key, time.Minute, func(ctx context.Context) (any, error) {
		calls.Add(1)
		return "should-not-run", nil
	})
	if err != nil || val != "movie-list" {
		t.Fatalf("expected cached hit, got val=%v err=%v", val, err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected cache hit without re-running loader, calls=%d", got)
	}
}

func TestDoDoesNotCacheErrors(t *testing.T) {
	c := New(time.Minute, 16)
	key := BuildUserKey("u1", "items", "err-item")
	wantErr := errors.New("upstream 502")

	var calls atomic.Int32
	_, err := c.Do(context.Background(), key, time.Minute, func(ctx context.Context) (any, error) {
		calls.Add(1)
		return nil, wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("expected error %v, got %v", wantErr, err)
	}

	val, err := c.Do(context.Background(), key, time.Minute, func(ctx context.Context) (any, error) {
		calls.Add(1)
		return "recovered", nil
	})
	if err != nil || val != "recovered" {
		t.Fatalf("expected retry success, got val=%v err=%v", val, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 calls after error, got %d", calls.Load())
	}
}

func TestDoWaiterCancellationSemantics(t *testing.T) {
	t.Run("one waiter cancels while another continues", func(t *testing.T) {
		c := New(time.Minute, 16)
		key := BuildUserKey("u1", "items", "shared")

		fnStarted := make(chan struct{})
		releaseFn := make(chan struct{})
		var flightCanceled atomic.Bool

		ctxA, cancelA := context.WithCancel(context.Background())
		defer cancelA()

		errA := make(chan error, 1)
		go func() {
			_, err := c.Do(ctxA, key, time.Minute, func(ctx context.Context) (any, error) {
				close(fnStarted)
				select {
				case <-ctx.Done():
					flightCanceled.Store(true)
					return nil, ctx.Err()
				case <-releaseFn:
					return "ok-value", nil
				}
			})
			errA <- err
		}()

		<-fnStarted

		// Waiter B joins the same flight.
		type resB struct {
			val any
			err error
		}
		chB := make(chan resB, 1)
		go func() {
			v, err := c.Do(context.Background(), key, time.Minute, func(ctx context.Context) (any, error) {
				t.Errorf("second loader should not have been invoked")
				return nil, nil
			})
			chB <- resB{val: v, err: err}
		}()

		// Give B a moment to attach as waiter.
		time.Sleep(15 * time.Millisecond)

		// Cancel A: A must unblock with context.Canceled, while flight stays alive for B.
		cancelA()
		if err := <-errA; !errors.Is(err, context.Canceled) {
			t.Fatalf("expected waiter A to receive context.Canceled, got %v", err)
		}

		close(releaseFn)
		rb := <-chB
		if rb.err != nil || rb.val != "ok-value" {
			t.Fatalf("expected waiter B to succeed, got val=%v err=%v", rb.val, rb.err)
		}
		if flightCanceled.Load() {
			t.Fatalf("shared flight should not have been canceled while waiter B remained")
		}
		if v, ok := c.Get(key); !ok || v != "ok-value" {
			t.Fatalf("expected result to be cached, got %v, %v", v, ok)
		}
	})

	t.Run("all waiters cancel aborts flight", func(t *testing.T) {
		c := New(time.Minute, 16)
		key := BuildUserKey("u1", "items", "abort-me")

		fnStarted := make(chan struct{})
		fnCanceled := make(chan struct{})

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := c.Do(ctx, key, time.Minute, func(fctx context.Context) (any, error) {
				close(fnStarted)
				<-fctx.Done()
				close(fnCanceled)
				return nil, fctx.Err()
			})
			done <- err
		}()

		<-fnStarted
		cancel()

		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		select {
		case <-fnCanceled:
		case <-time.After(time.Second):
			t.Fatalf("expected flight context to be canceled when last waiter left")
		}
		if _, ok := c.Get(key); ok {
			t.Fatalf("canceled flight should not populate cache")
		}
	})

	t.Run("already canceled context skips loader on miss", func(t *testing.T) {
		c := New(time.Minute, 16)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		called := false
		_, err := c.Do(ctx, "u:1:ns:k", time.Minute, func(context.Context) (any, error) {
			called = true
			return "val", nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if called {
			t.Fatalf("loader must not run for pre-canceled context")
		}
	})
}

func TestInvalidateDuringInFlightPreventsStaleWrite(t *testing.T) {
	c := New(time.Minute, 16)
	key := BuildUserKey("u1", "items", "stale-check")

	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan any, 1)

	go func() {
		v, _ := c.Do(context.Background(), key, time.Minute, func(ctx context.Context) (any, error) {
			close(started)
			<-release
			return "stale-data", nil
		})
		done <- v
	}()

	<-started
	c.InvalidateUser("u1")
	close(release)

	if v := <-done; v != "stale-data" {
		t.Fatalf("expected original waiter to still receive its response, got %v", v)
	}
	if v, ok := c.Get(key); ok {
		t.Fatalf("expected invalidated in-flight result NOT to be cached, got %v", v)
	}
}

func TestDoRecoversPanic(t *testing.T) {
	c := New(time.Minute, 16)
	_, err := c.Do(context.Background(), "u:1:panic:k", time.Minute, func(ctx context.Context) (any, error) {
		panic("boom")
	})
	if err == nil {
		t.Fatalf("expected error from panicking loader")
	}
}

func TestCacheConcurrentRaceStress(t *testing.T) {
	c := New(20*time.Millisecond, 32)
	var wg sync.WaitGroup

	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			userID := fmt.Sprintf("u%d", id%4)
			for i := 0; i < 100; i++ {
				key := BuildUserKey(userID, "ns", fmt.Sprintf("k%d", i%10))
				switch i % 5 {
				case 0:
					c.Set(key, i, 15*time.Millisecond)
				case 1:
					_, _ = c.Get(key)
				case 2:
					_, _ = c.Do(context.Background(), key, 15*time.Millisecond, func(ctx context.Context) (any, error) {
						return i, nil
					})
				case 3:
					c.Delete(key)
				case 4:
					c.InvalidateUser(userID)
				}
			}
		}(g)
	}
	wg.Wait()
}
