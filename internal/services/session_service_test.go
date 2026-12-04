package services

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"lechat-backend/internal/constant"
	"lechat-backend/internal/database/dto"
	"lechat-backend/internal/database/models"
)

type sessionStoreStub struct {
	created []models.UserSession
	err     error

	active      map[string]uint // session id -> owner; absent means revoked or unknown
	activeErr   error
	activeCalls int
	touched     []string
	touchedAt   []time.Time
	touchErr    error

	revokeCalls  []revokeCall
	revokeResult []models.UserSession
	revokeErr    error

	listed     []models.UserSession
	found      map[string]models.UserSession // FindActive: id -> session
	findErr    error
	findCalls  int
	findUserID uint
}

func (s *sessionStoreStub) ListActive(ctx context.Context, userID uint) ([]models.UserSession, error) {
	return s.listed, nil
}

func (s *sessionStoreStub) FindActive(ctx context.Context, userID uint, sessionID string) (models.UserSession, bool, error) {
	s.findCalls++
	s.findUserID = userID
	if s.findErr != nil {
		return models.UserSession{}, false, s.findErr
	}
	session, ok := s.found[sessionID]
	if !ok || session.UserID != userID {
		return models.UserSession{}, false, nil
	}
	return session, true, nil
}

type revokeCall struct {
	userID        uint
	sessionID     string
	includeLinked bool
	reason        string
}

func (s *sessionStoreStub) IsActive(ctx context.Context, sessionID string, userID uint) (bool, error) {
	s.activeCalls++
	if s.activeErr != nil {
		return false, s.activeErr
	}
	owner, ok := s.active[sessionID]
	return ok && owner == userID, nil
}

func (s *sessionStoreStub) RevokeForUser(ctx context.Context, userID uint, sessionID string, includeLinked bool, reason string) ([]models.UserSession, error) {
	s.revokeCalls = append(s.revokeCalls, revokeCall{userID, sessionID, includeLinked, reason})
	if s.revokeErr != nil {
		return nil, s.revokeErr
	}
	return s.revokeResult, nil
}

func (s *sessionStoreStub) Touch(ctx context.Context, sessionID string, seenAt time.Time) error {
	if s.touchErr != nil {
		return s.touchErr
	}
	s.touched = append(s.touched, sessionID)
	s.touchedAt = append(s.touchedAt, seenAt)
	return nil
}

func (s *sessionStoreStub) Create(ctx context.Context, session models.UserSession) (models.UserSession, error) {
	if s.err != nil {
		return models.UserSession{}, s.err
	}
	session.ID = "session-id"
	s.created = append(s.created, session)
	return session, nil
}

const (
	uaChromeWindows  = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	uaEdgeWindows    = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36 Edg/131.0.0.0"
	uaFirefoxLinux   = "Mozilla/5.0 (X11; Linux x86_64; rv:133.0) Gecko/20100101 Firefox/133.0"
	uaSafariMac      = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Safari/605.1.15"
	uaSafariIPhone   = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Mobile/15E148 Safari/604.1"
	uaChromeAndroid  = "Mozilla/5.0 (Linux; Android 14; 23127PN0CG) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Mobile Safari/537.36"
	uaOperaWindows   = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36 OPR/115.0.0.0"
	uaDart           = "Dart/3.5 (dart:io)"
	uaOkHttpAndroid  = "okhttp/4.12.0 (Android 14)"
	uaChromeOSChrome = "Mozilla/5.0 (X11; CrOS x86_64 14541.0.0) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)

func TestSessionDeviceNameFromUserAgent(t *testing.T) {
	tests := []struct {
		ua   string
		want string
	}{
		{uaChromeWindows, "Chrome di Windows"},
		{uaEdgeWindows, "Edge di Windows"},
		{uaOperaWindows, "Opera di Windows"},
		{uaFirefoxLinux, "Firefox di Linux"},
		{uaSafariMac, "Safari di macOS"},
		{uaSafariIPhone, "Safari di iOS"},
		{uaChromeAndroid, "Chrome di Android"},
		{uaChromeOSChrome, "Chrome di ChromeOS"},
		{uaOkHttpAndroid, "Perangkat Android"},
		{uaDart, "Perangkat tidak dikenal"},
		{"", "Perangkat tidak dikenal"},
	}
	for _, tt := range tests {
		if got := SessionDeviceName("", tt.ua); got != tt.want {
			t.Errorf("SessionDeviceName(%q) = %q, want %q", tt.ua, got, tt.want)
		}
	}
}

func TestSessionDeviceNamePrefersCleanedClientName(t *testing.T) {
	if got := SessionDeviceName("  Xiaomi\x00 13\n ", uaChromeWindows); got != "Xiaomi 13" {
		t.Errorf("got %q, want cleaned client name", got)
	}
	if got := SessionDeviceName(" \t\n", uaChromeWindows); got != "Chrome di Windows" {
		t.Errorf("blank client name must fall back to the User-Agent, got %q", got)
	}
	long := strings.Repeat("é", 130)
	if got := SessionDeviceName(long, ""); len([]rune(got)) != 120 {
		t.Errorf("name must be cut to 120 characters, got %d", len([]rune(got)))
	}
}

func TestSessionPlatform(t *testing.T) {
	tests := []struct {
		sent string
		ua   string
		want string
	}{
		{"android", uaChromeWindows, "android"},
		{" IOS ", "", "ios"},
		{"web", uaDart, "web"},
		{"windows", uaChromeWindows, "unknown"},
		{"", uaChromeWindows, "web"},
		{"", uaChromeAndroid, "web"},
		{"", uaOkHttpAndroid, "android"},
		{"", "MyApp/1.0 (iPhone; iOS 18.1)", "ios"},
		{"", uaDart, "unknown"},
		{"", "", "unknown"},
	}
	for _, tt := range tests {
		if got := SessionPlatform(tt.sent, tt.ua); got != tt.want {
			t.Errorf("SessionPlatform(%q, %q) = %q, want %q", tt.sent, tt.ua, got, tt.want)
		}
	}
}

func TestSessionServiceStartStoresNormalizedSession(t *testing.T) {
	store := &sessionStoreStub{}
	service := NewSessionService(store, NewSessionGuard(store), nil)

	session, err := service.Start(context.Background(), 42, models.SessionKindPrimary, dto.SessionDevice{
		UserAgent: uaChromeWindows,
		IP:        "203.0.113.7",
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if session.ID != "session-id" || len(store.created) != 1 {
		t.Fatalf("session not stored: %#v", store.created)
	}
	got := store.created[0]
	if got.UserID != 42 || got.Kind != models.SessionKindPrimary || got.DeviceName != "Chrome di Windows" || got.Platform != models.SessionPlatformWeb {
		t.Errorf("unexpected session: %#v", got)
	}
	if got.CreatedIP == nil || *got.CreatedIP != "203.0.113.7" || got.UserAgent == nil || *got.UserAgent != uaChromeWindows {
		t.Errorf("ip/ua not stored: %#v", got)
	}
	if got.RevokedAt != nil || got.RevokedReason != nil {
		t.Errorf("new session must be active: %#v", got)
	}
}

func TestSessionServiceStartLeavesMissingRequestDataNull(t *testing.T) {
	store := &sessionStoreStub{}
	if _, err := NewSessionService(store, NewSessionGuard(store), nil).Start(context.Background(), 42, models.SessionKindLinked, dto.SessionDevice{}); err != nil {
		t.Fatalf("start: %v", err)
	}
	if got := store.created[0]; got.CreatedIP != nil || got.UserAgent != nil || got.DeviceName != unknownDeviceName || got.Platform != models.SessionPlatformUnknown {
		t.Errorf("unexpected session: %#v", got)
	}
}

func TestSessionServiceStartTruncatesUserAgent(t *testing.T) {
	store := &sessionStoreStub{}
	if _, err := NewSessionService(store, NewSessionGuard(store), nil).Start(context.Background(), 42, models.SessionKindPrimary, dto.SessionDevice{
		UserAgent: "Mozilla/5.0 " + strings.Repeat("x", 1000),
	}); err != nil {
		t.Fatalf("start: %v", err)
	}
	if got := len([]rune(*store.created[0].UserAgent)); got != maxUserAgentRunes {
		t.Errorf("user agent length = %d, want %d", got, maxUserAgentRunes)
	}
}

func TestSessionServiceStartRejectsInvalidInput(t *testing.T) {
	store := &sessionStoreStub{}
	service := NewSessionService(store, NewSessionGuard(store), nil)
	if _, err := service.Start(context.Background(), 0, models.SessionKindPrimary, dto.SessionDevice{}); err == nil {
		t.Error("missing user id must fail")
	}
	if _, err := service.Start(context.Background(), 42, "admin", dto.SessionDevice{}); err == nil {
		t.Error("unknown kind must fail")
	}
	if len(store.created) != 0 {
		t.Errorf("nothing may be stored for invalid input: %#v", store.created)
	}
}

func TestSessionServiceStartReturnsStoreError(t *testing.T) {
	storeErr := errors.New("database unavailable")
	_, err := NewSessionService(&sessionStoreStub{err: storeErr}, NewSessionGuard(&sessionStoreStub{}), nil).Start(context.Background(), 42, models.SessionKindPrimary, dto.SessionDevice{})
	if !errors.Is(err, storeErr) {
		t.Errorf("err = %v, want store error", err)
	}
}

func TestSessionServiceRevokeMarksRevokedSessionsInGuard(t *testing.T) {
	store := &sessionStoreStub{
		active: map[string]uint{guardSessionA: 42, guardSessionB: 42},
		revokeResult: []models.UserSession{
			{ID: guardSessionA, Kind: models.SessionKindPrimary},
			{ID: guardSessionB, Kind: models.SessionKindLinked},
		},
	}
	guard := NewSessionGuard(store)
	service := NewSessionService(store, guard, nil)

	mustActive(t, guard, guardSessionA, 42, true)
	revoked, err := service.Revoke(context.Background(), 42, guardSessionA, true, models.SessionRevokedLogout)
	if err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if len(revoked) != 2 {
		t.Fatalf("revoked = %#v", revoked)
	}
	if got := store.revokeCalls; len(got) != 1 || got[0] != (revokeCall{42, guardSessionA, true, models.SessionRevokedLogout}) {
		t.Errorf("store calls = %#v", got)
	}
	// Answered from the guard: the store still says active.
	mustActive(t, guard, guardSessionA, 42, false)
	mustActive(t, guard, guardSessionB, 42, false)
	if store.activeCalls != 1 {
		t.Errorf("revoked sessions must not be re-queried, got %d calls", store.activeCalls)
	}
}

func TestSessionServiceRevokeRejectsUnknownReason(t *testing.T) {
	store := &sessionStoreStub{}
	if _, err := NewSessionService(store, NewSessionGuard(store), nil).Revoke(context.Background(), 42, guardSessionA, false, "bored"); err == nil {
		t.Fatal("unknown reason must fail")
	}
	if len(store.revokeCalls) != 0 {
		t.Errorf("store must not be called: %#v", store.revokeCalls)
	}
}

func TestSessionServiceRevokeLeavesGuardOnStoreError(t *testing.T) {
	store := &sessionStoreStub{active: map[string]uint{guardSessionA: 42}, revokeErr: errors.New("database unavailable")}
	guard := NewSessionGuard(store)

	if _, err := NewSessionService(store, guard, nil).Revoke(context.Background(), 42, guardSessionA, false, models.SessionRevokedLogout); err == nil {
		t.Fatal("store error must be returned")
	}
	mustActive(t, guard, guardSessionA, 42, true)
}

type sessionNotifierStub struct {
	revokedCalls int
	userID       uint
	reason       string
	sessions     []models.UserSession
}

func (s *sessionNotifierStub) SessionsRevoked(userID uint, reason string, sessions []models.UserSession) {
	s.revokedCalls++
	s.userID = userID
	s.reason = reason
	s.sessions = sessions
}

func (s *sessionNotifierStub) DeviceLinked(uint, models.UserSession) {}

func TestSessionServiceRevokeNotifiesRevokedSessions(t *testing.T) {
	revoked := []models.UserSession{{ID: guardSessionB, Kind: models.SessionKindLinked}}
	store := &sessionStoreStub{revokeResult: revoked}
	notifier := &sessionNotifierStub{}

	if _, err := NewSessionService(store, NewSessionGuard(store), notifier).Revoke(context.Background(), 42, "", true, models.SessionRevokedByPrimary); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if notifier.revokedCalls != 1 || notifier.userID != 42 || notifier.reason != models.SessionRevokedByPrimary ||
		len(notifier.sessions) != 1 || notifier.sessions[0].ID != guardSessionB {
		t.Errorf("notifier = %#v", notifier)
	}
}

func TestSessionServiceRevokeDoesNotNotifyWhenNothingRevokedOrOnError(t *testing.T) {
	notifier := &sessionNotifierStub{}
	empty := &sessionStoreStub{}
	if _, err := NewSessionService(empty, NewSessionGuard(empty), notifier).Revoke(context.Background(), 42, guardSessionA, false, models.SessionRevokedLogout); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	failing := &sessionStoreStub{revokeErr: errors.New("database unavailable")}
	_, _ = NewSessionService(failing, NewSessionGuard(failing), notifier).Revoke(context.Background(), 42, guardSessionA, false, models.SessionRevokedLogout)
	if notifier.revokedCalls != 0 {
		t.Errorf("notifier must not run, got %d calls", notifier.revokedCalls)
	}
}

func TestSessionServiceRemoveDevice(t *testing.T) {
	linked := models.UserSession{ID: guardSessionB, UserID: 42, Kind: models.SessionKindLinked}
	store := &sessionStoreStub{
		active:       map[string]uint{guardSessionB: 42},
		found:        map[string]models.UserSession{guardSessionB: linked},
		revokeResult: []models.UserSession{linked},
	}
	guard := NewSessionGuard(store)
	mustActive(t, guard, guardSessionB, 42, true)
	notifier := &sessionNotifierStub{}

	if err := NewSessionService(store, guard, notifier).RemoveDevice(context.Background(), 42, guardSessionB); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if len(store.revokeCalls) != 1 || store.revokeCalls[0] != (revokeCall{42, guardSessionB, false, models.SessionRevokedByPrimary}) {
		t.Errorf("revoke calls = %#v", store.revokeCalls)
	}
	if notifier.revokedCalls != 1 || notifier.reason != models.SessionRevokedByPrimary {
		t.Errorf("notifier = %#v", notifier)
	}
	mustActive(t, guard, guardSessionB, 42, false)
}

func TestSessionServiceRemoveDeviceRefusals(t *testing.T) {
	primary := models.UserSession{ID: guardSessionA, UserID: 42, Kind: models.SessionKindPrimary}
	linked := models.UserSession{ID: guardSessionB, UserID: 42, Kind: models.SessionKindLinked}
	tests := []struct {
		name      string
		userID    uint
		sessionID string
		revoked   []models.UserSession
		want      error
	}{
		{"primary session", 42, guardSessionA, nil, constant.ErrCannotRevokePrimary},
		{"unknown session", 42, "11111111-2222-4333-8444-555555555555", nil, constant.ErrDeviceNotFound},
		{"another user's session", 7, guardSessionB, nil, constant.ErrDeviceNotFound},
		{"revoked meanwhile", 42, guardSessionB, nil, constant.ErrDeviceNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &sessionStoreStub{
				found:        map[string]models.UserSession{guardSessionA: primary, guardSessionB: linked},
				revokeResult: tt.revoked,
			}
			err := NewSessionService(store, NewSessionGuard(store), nil).RemoveDevice(context.Background(), tt.userID, tt.sessionID)
			if !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
			if tt.name != "revoked meanwhile" && len(store.revokeCalls) != 0 {
				t.Errorf("nothing may be revoked: %#v", store.revokeCalls)
			}
		})
	}
}

func TestSessionServiceRemoveLinkedDevices(t *testing.T) {
	store := &sessionStoreStub{revokeResult: []models.UserSession{
		{ID: guardSessionA, Kind: models.SessionKindLinked}, {ID: guardSessionB, Kind: models.SessionKindLinked},
	}}
	n, err := NewSessionService(store, NewSessionGuard(store), nil).RemoveLinkedDevices(context.Background(), 42)
	if err != nil || n != 2 {
		t.Fatalf("n = %d, err = %v", n, err)
	}
	if len(store.revokeCalls) != 1 || store.revokeCalls[0] != (revokeCall{42, "", true, models.SessionRevokedByPrimary}) {
		t.Errorf("revoke calls = %#v", store.revokeCalls)
	}
}
