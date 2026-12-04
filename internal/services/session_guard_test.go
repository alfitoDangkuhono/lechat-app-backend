package services

import (
	"context"
	"errors"
	"testing"
	"time"
)

const (
	guardSessionA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	guardSessionB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
)

type fakeClock struct{ now time.Time }

func (c *fakeClock) Now() time.Time          { return c.now }
func (c *fakeClock) Advance(d time.Duration) { c.now = c.now.Add(d) }

func newTestGuard(store *sessionStoreStub) (*SessionGuard, *fakeClock) {
	clock := &fakeClock{now: time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)}
	guard := NewSessionGuard(store)
	guard.now = clock.Now
	guard.runAsync = func(f func()) { f() }
	return guard, clock
}

func mustActive(t *testing.T, guard *SessionGuard, sessionID string, userID uint, want bool) {
	t.Helper()
	got, err := guard.IsSessionActive(context.Background(), sessionID, userID)
	if err != nil {
		t.Fatalf("IsSessionActive: %v", err)
	}
	if got != want {
		t.Fatalf("IsSessionActive(%s, %d) = %v, want %v", sessionID, userID, got, want)
	}
}

func TestSessionGuardRejectsMalformedSessionWithoutQuery(t *testing.T) {
	store := &sessionStoreStub{active: map[string]uint{}}
	guard, _ := newTestGuard(store)

	for _, id := range []string{"", "not-a-uuid", "AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA' OR 1=1"} {
		mustActive(t, guard, id, 42, false)
	}
	mustActive(t, guard, guardSessionA, 0, false)
	if store.activeCalls != 0 {
		t.Errorf("malformed input must not reach the store, got %d calls", store.activeCalls)
	}
}

func TestSessionGuardCachesActiveSessionForTTL(t *testing.T) {
	store := &sessionStoreStub{active: map[string]uint{guardSessionA: 42}}
	guard, clock := newTestGuard(store)

	mustActive(t, guard, guardSessionA, 42, true)
	clock.Advance(sessionActiveCacheTTL - time.Second)
	mustActive(t, guard, guardSessionA, 42, true)
	if store.activeCalls != 1 {
		t.Fatalf("within the TTL the store must be queried once, got %d", store.activeCalls)
	}

	// Revoked by another process: seen once the entry is older than the TTL.
	delete(store.active, guardSessionA)
	clock.Advance(2 * time.Second)
	mustActive(t, guard, guardSessionA, 42, false)
	if store.activeCalls != 2 {
		t.Fatalf("expired entry must be re-checked, got %d calls", store.activeCalls)
	}
}

func TestSessionGuardCachesRevokedSessionPermanently(t *testing.T) {
	store := &sessionStoreStub{active: map[string]uint{}}
	guard, clock := newTestGuard(store)

	mustActive(t, guard, guardSessionA, 42, false)
	clock.Advance(24 * time.Hour)
	mustActive(t, guard, guardSessionA, 42, false)
	if store.activeCalls != 1 {
		t.Errorf("a revoked session must not be re-queried, got %d calls", store.activeCalls)
	}
}

func TestSessionGuardMarkSessionRevokedTakesEffectImmediately(t *testing.T) {
	store := &sessionStoreStub{active: map[string]uint{guardSessionA: 42, guardSessionB: 42}}
	guard, _ := newTestGuard(store)

	mustActive(t, guard, guardSessionA, 42, true)
	guard.MarkSessionRevoked(guardSessionA)
	mustActive(t, guard, guardSessionA, 42, false)

	// Never cached before the revoke.
	guard.MarkSessionRevoked(guardSessionB)
	mustActive(t, guard, guardSessionB, 42, false)

	if store.activeCalls != 1 {
		t.Errorf("revoked sessions must be answered from the cache, got %d calls", store.activeCalls)
	}
}

type revokingStore struct {
	*sessionStoreStub
	guard *SessionGuard
}

func (s *revokingStore) IsActive(ctx context.Context, sessionID string, userID uint) (bool, error) {
	// A revoke commits while this query is in flight.
	s.guard.MarkSessionRevoked(sessionID)
	return true, nil
}

func TestSessionGuardRevokeDuringQueryWins(t *testing.T) {
	store := &revokingStore{sessionStoreStub: &sessionStoreStub{}}
	guard := NewSessionGuard(store)
	store.guard = guard

	mustActive(t, guard, guardSessionA, 42, false)
}

func TestSessionGuardDoesNotCacheStoreErrors(t *testing.T) {
	storeErr := errors.New("database unavailable")
	store := &sessionStoreStub{active: map[string]uint{guardSessionA: 42}, activeErr: storeErr}
	guard, _ := newTestGuard(store)

	if _, err := guard.IsSessionActive(context.Background(), guardSessionA, 42); !errors.Is(err, storeErr) {
		t.Fatalf("err = %v, want store error", err)
	}
	store.activeErr = nil
	mustActive(t, guard, guardSessionA, 42, true)
	if store.activeCalls != 2 {
		t.Errorf("a failed lookup must be retried, got %d calls", store.activeCalls)
	}
}

func TestSessionGuardOtherUserCannotUseOrPoisonCachedSession(t *testing.T) {
	store := &sessionStoreStub{active: map[string]uint{guardSessionA: 42}}
	guard, _ := newTestGuard(store)

	mustActive(t, guard, guardSessionA, 42, true)
	mustActive(t, guard, guardSessionA, 7, false)
	mustActive(t, guard, guardSessionA, 42, true)
	if store.activeCalls != 2 {
		t.Errorf("only the other user's lookup may query, got %d calls", store.activeCalls)
	}
}

func TestSessionGuardTouchesAtMostEveryInterval(t *testing.T) {
	store := &sessionStoreStub{active: map[string]uint{guardSessionA: 42}}
	guard, clock := newTestGuard(store)

	guard.MarkSessionSeen(guardSessionA) // not checked yet: unknown to the guard
	if len(store.touched) != 0 {
		t.Fatalf("unknown session must not be touched: %v", store.touched)
	}

	mustActive(t, guard, guardSessionA, 42, true)
	guard.MarkSessionSeen(guardSessionA)
	start := clock.Now()
	clock.Advance(time.Minute)
	guard.MarkSessionSeen(guardSessionA)
	if len(store.touched) != 1 || !store.touchedAt[0].Equal(start) {
		t.Fatalf("expected one touch at %v, got %v at %v", start, store.touched, store.touchedAt)
	}

	clock.Advance(sessionTouchInterval)
	guard.MarkSessionSeen(guardSessionA)
	if len(store.touched) != 2 {
		t.Fatalf("expected a second touch after the interval, got %v", store.touched)
	}
}

func TestSessionGuardRetriesFailedTouch(t *testing.T) {
	store := &sessionStoreStub{active: map[string]uint{guardSessionA: 42}, touchErr: errors.New("timeout")}
	guard, _ := newTestGuard(store)

	mustActive(t, guard, guardSessionA, 42, true)
	guard.MarkSessionSeen(guardSessionA)
	store.touchErr = nil
	guard.MarkSessionSeen(guardSessionA)
	if len(store.touched) != 1 {
		t.Errorf("a failed touch must be retried on the next request, got %v", store.touched)
	}
}

func TestSessionGuardDoesNotTouchRevokedSession(t *testing.T) {
	store := &sessionStoreStub{active: map[string]uint{guardSessionA: 42}}
	guard, _ := newTestGuard(store)

	mustActive(t, guard, guardSessionA, 42, true)
	guard.MarkSessionRevoked(guardSessionA)
	guard.MarkSessionSeen(guardSessionA)
	if len(store.touched) != 0 {
		t.Errorf("revoked session must not be touched: %v", store.touched)
	}
}

func TestSessionGuardSkipsTouchWhileOneIsRunning(t *testing.T) {
	store := &sessionStoreStub{active: map[string]uint{guardSessionA: 42}}
	guard, _ := newTestGuard(store)
	var pending []func()
	guard.runAsync = func(f func()) { pending = append(pending, f) }

	mustActive(t, guard, guardSessionA, 42, true)
	guard.MarkSessionSeen(guardSessionA)
	guard.MarkSessionSeen(guardSessionA)
	if len(pending) != 1 {
		t.Fatalf("only one touch may be in flight, got %d", len(pending))
	}
	pending[0]()
	if len(store.touched) != 1 {
		t.Errorf("touch did not run: %v", store.touched)
	}
}
