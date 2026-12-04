package services

import (
	"context"
	"regexp"
	"sync"
	"time"

	"lechat-backend/internal/interfaces"
)

const (
	// sessionActiveCacheTTL bounds how long this process trusts that a
	// session is still active. A revoke made here is seen at once (see
	// MarkSessionRevoked); one made by another process within this long.
	sessionActiveCacheTTL = 30 * time.Second
	// sessionTouchInterval is the least time between two last_seen_at
	// writes for one session.
	sessionTouchInterval   = 5 * time.Minute
	sessionTouchTimeout    = 5 * time.Second
	sessionCacheMaxEntries = 100_000
)

var sessionIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// SessionGuard checks session revocation for every authenticated request
// without a database query each time. Active sessions are cached briefly;
// revoked ones are cached until the cache is reset, since a revoke is final.
type SessionGuard struct {
	store    interfaces.ISessionStore
	now      func() time.Time
	runAsync func(func())

	mu      sync.Mutex
	entries map[string]*sessionCacheEntry
}

type sessionCacheEntry struct {
	userID    uint
	active    bool
	checkedAt time.Time
	touchedAt time.Time
	touching  bool
}

func NewSessionGuard(store interfaces.ISessionStore) *SessionGuard {
	return &SessionGuard{
		store:    store,
		now:      time.Now,
		runAsync: func(f func()) { go f() },
		entries:  make(map[string]*sessionCacheEntry),
	}
}

func (g *SessionGuard) IsSessionActive(ctx context.Context, sessionID string, userID uint) (bool, error) {
	if !sessionIDPattern.MatchString(sessionID) || userID == 0 {
		return false, nil
	}

	g.mu.Lock()
	if entry, ok := g.entries[sessionID]; ok {
		if !entry.active {
			g.mu.Unlock()
			return false, nil
		}
		if entry.userID == userID && g.now().Sub(entry.checkedAt) < sessionActiveCacheTTL {
			g.mu.Unlock()
			return true, nil
		}
	}
	g.mu.Unlock()

	active, err := g.store.IsActive(ctx, sessionID, userID)
	if err != nil {
		return false, err
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	entry, ok := g.entries[sessionID]
	switch {
	case ok && !entry.active:
		// Revoked while the query ran; the revoke wins.
		return false, nil
	case ok && entry.userID != userID:
		// Not the session's owner: answer, but do not let this caller's
		// result replace the owner's entry.
		return active, nil
	case ok:
		entry.active = active
		entry.checkedAt = g.now()
	default:
		if len(g.entries) >= sessionCacheMaxEntries {
			g.entries = make(map[string]*sessionCacheEntry)
		}
		g.entries[sessionID] = &sessionCacheEntry{userID: userID, active: active, checkedAt: g.now()}
	}
	return active, nil
}

func (g *SessionGuard) MarkSessionSeen(sessionID string) {
	g.mu.Lock()
	entry, ok := g.entries[sessionID]
	now := g.now()
	if !ok || !entry.active || entry.touching || now.Sub(entry.touchedAt) < sessionTouchInterval {
		g.mu.Unlock()
		return
	}
	entry.touching = true
	g.mu.Unlock()

	g.runAsync(func() {
		ctx, cancel := context.WithTimeout(context.Background(), sessionTouchTimeout)
		defer cancel()
		err := g.store.Touch(ctx, sessionID, now)

		g.mu.Lock()
		defer g.mu.Unlock()
		entry.touching = false
		if err == nil {
			entry.touchedAt = now
		}
	})
}

func (g *SessionGuard) MarkSessionRevoked(sessionID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if entry, ok := g.entries[sessionID]; ok {
		entry.active = false
		entry.checkedAt = g.now()
		return
	}
	if len(g.entries) >= sessionCacheMaxEntries {
		g.entries = make(map[string]*sessionCacheEntry)
	}
	g.entries[sessionID] = &sessionCacheEntry{active: false, checkedAt: g.now()}
}
