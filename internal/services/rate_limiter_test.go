package services

import (
	"strconv"
	"sync"
	"testing"
	"time"
)

func newTestLimiter(window time.Duration, limit int) (*KeyedRateLimiter[string], *fakeClock) {
	clock := &fakeClock{now: time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)}
	limiter := NewKeyedRateLimiter[string](window, limit)
	limiter.now = clock.Now
	return limiter, clock
}

func TestKeyedRateLimiterLimitsPerKeyPerWindow(t *testing.T) {
	limiter, clock := newTestLimiter(time.Minute, 2)

	if !limiter.Allow("ip:1") || !limiter.Allow("ip:1") {
		t.Fatal("first two events must pass")
	}
	clock.Advance(20 * time.Second)
	allowed, retryAfter := limiter.Reserve("ip:1")
	if allowed || retryAfter != 40*time.Second {
		t.Fatalf("third event = %v, retry after %v; want refused, 40s", allowed, retryAfter)
	}
	if !limiter.Allow("ip:2") {
		t.Fatal("another key has its own allowance")
	}
	clock.Advance(40 * time.Second)
	if !limiter.Allow("ip:1") {
		t.Fatal("a new window must start once the old one ends")
	}
}

func TestKeyedRateLimiterRefusalsDoNotExtendWindow(t *testing.T) {
	limiter, clock := newTestLimiter(time.Minute, 1)
	limiter.Allow("k")
	for i := 0; i < 5; i++ {
		clock.Advance(10 * time.Second)
		limiter.Allow("k")
	}
	clock.Advance(10 * time.Second)
	if !limiter.Allow("k") {
		t.Fatal("refused events must not push the reset back")
	}
}

func TestKeyedRateLimiterSweepsExpiredKeysWhenFull(t *testing.T) {
	limiter, clock := newTestLimiter(time.Minute, 1)
	for i := 0; i < rateLimiterMaxKeys; i++ {
		limiter.buckets["old-"+strconv.Itoa(i)] = &rateBucket{count: 1, reset: clock.Now().Add(-time.Second)}
	}
	limiter.Allow("live")
	limiter.Allow("live") // refused, but must stay counted after the sweep
	if len(limiter.buckets) != 1 {
		t.Fatalf("expired buckets must be swept, %d left", len(limiter.buckets))
	}
	if limiter.Allow("live") {
		t.Fatal("the live key must keep its count")
	}
}

func TestKeyedGateAdmitsOneHolderPerKey(t *testing.T) {
	gate := NewKeyedGate[string]()

	release, ok := gate.TryAcquire("link-1")
	if !ok {
		t.Fatal("first acquire must succeed")
	}
	if _, ok := gate.TryAcquire("link-1"); ok {
		t.Fatal("second holder must be refused")
	}
	otherRelease, ok := gate.TryAcquire("link-2")
	if !ok {
		t.Fatal("another key is independent")
	}
	otherRelease()

	release()
	release() // harmless
	again, ok := gate.TryAcquire("link-1")
	if !ok {
		t.Fatal("key must be free after release")
	}
	again()
}

func TestKeyedGateConcurrentAcquire(t *testing.T) {
	gate := NewKeyedGate[string]()
	var wg sync.WaitGroup
	var mu sync.Mutex
	winners := 0
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, ok := gate.TryAcquire("link"); ok {
				mu.Lock()
				winners++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if winners != 1 {
		t.Fatalf("winners = %d, want 1", winners)
	}
}
