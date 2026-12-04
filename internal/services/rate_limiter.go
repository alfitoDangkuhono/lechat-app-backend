package services

import (
	"sync"
	"time"
)

// rateLimiterMaxKeys bounds a limiter's memory. When full, expired buckets
// are swept; if that frees nothing, every bucket is dropped (all keys start
// a fresh window), which favours availability over strictness under abuse.
const rateLimiterMaxKeys = 100_000

// KeyedRateLimiter allows at most limit events per key in a fixed window
// that starts with the key's first event. Keys are a user id, a client IP,
// a device-link id, and so on. It is safe for concurrent use and is
// in-memory: each server process counts on its own.
type KeyedRateLimiter[K comparable] struct {
	mu      sync.Mutex
	window  time.Duration
	limit   int
	now     func() time.Time
	buckets map[K]*rateBucket
}

type rateBucket struct {
	count int
	reset time.Time
}

func NewKeyedRateLimiter[K comparable](window time.Duration, limit int) *KeyedRateLimiter[K] {
	return &KeyedRateLimiter[K]{
		window:  window,
		limit:   limit,
		now:     time.Now,
		buckets: make(map[K]*rateBucket),
	}
}

// Allow records an event for key and reports whether it is within the limit.
func (l *KeyedRateLimiter[K]) Allow(key K) bool {
	allowed, _ := l.Reserve(key)
	return allowed
}

// Reserve is Allow that also returns, when the event is refused, how long
// until the key's window resets (for a Retry-After header).
func (l *KeyedRateLimiter[K]) Reserve(key K) (bool, time.Duration) {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()

	bucket, ok := l.buckets[key]
	if !ok || !now.Before(bucket.reset) {
		if !ok && len(l.buckets) >= rateLimiterMaxKeys {
			l.makeRoom(now)
		}
		bucket = &rateBucket{reset: now.Add(l.window)}
		l.buckets[key] = bucket
	}
	if bucket.count >= l.limit {
		return false, bucket.reset.Sub(now)
	}
	bucket.count++
	return true, 0
}

func (l *KeyedRateLimiter[K]) makeRoom(now time.Time) {
	for key, bucket := range l.buckets {
		if !now.Before(bucket.reset) {
			delete(l.buckets, key)
		}
	}
	if len(l.buckets) >= rateLimiterMaxKeys {
		l.buckets = make(map[K]*rateBucket)
	}
}

// messageRateLimiter is the per-user limiter of chat and call actions.
type messageRateLimiter = KeyedRateLimiter[uint]

func newMessageRateLimiter(window time.Duration, limit int) *messageRateLimiter {
	return NewKeyedRateLimiter[uint](window, limit)
}

// KeyedGate admits one holder per key at a time, e.g. one long-poll per
// device link. It is safe for concurrent use.
type KeyedGate[K comparable] struct {
	mu     sync.Mutex
	active map[K]struct{}
}

func NewKeyedGate[K comparable]() *KeyedGate[K] {
	return &KeyedGate[K]{active: make(map[K]struct{})}
}

// TryAcquire takes key if no one holds it. On success the returned release
// must be called exactly when done; calling it more than once is harmless.
func (g *KeyedGate[K]) TryAcquire(key K) (release func(), ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, held := g.active[key]; held {
		return nil, false
	}
	g.active[key] = struct{}{}
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			delete(g.active, key)
			g.mu.Unlock()
		})
	}, true
}
