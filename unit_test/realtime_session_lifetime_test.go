package controllers_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"lechat-backend/internal/database/models"
	"lechat-backend/internal/interfaces"
	"lechat-backend/internal/services"

	"github.com/gorilla/websocket"
)

// concurrentSessionValidator is safe to use from the socket's writer
// goroutine while the test reads it.
type concurrentSessionValidator struct {
	inactive atomic.Bool
	failing  atomic.Bool
	checks   atomic.Int32
	seen     atomic.Int32
}

func (v *concurrentSessionValidator) IsSessionActive(context.Context, string, uint) (bool, error) {
	v.checks.Add(1)
	if v.failing.Load() {
		return false, errors.New("database unavailable")
	}
	return !v.inactive.Load(), nil
}

func (v *concurrentSessionValidator) MarkSessionSeen(string)    { v.seen.Add(1) }
func (v *concurrentSessionValidator) MarkSessionRevoked(string) {}

// expiringJWTStub accepts the token once (at connect) and reports it
// expired from then on, like a 40-second access token on a long-lived socket.
type expiringJWTStub struct {
	interfaces.IJwtInterface
	claims *models.JwtClaims
	calls  atomic.Int32
}

func (s *expiringJWTStub) ValidateToken(context.Context, string) (*models.JwtClaims, error) {
	if s.calls.Add(1) == 1 {
		return s.claims, nil
	}
	return nil, errors.New("token has invalid claims: token is expired")
}

const lifetimeCheckPeriod = 50 * time.Millisecond

func waitUntil(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestRealtimeSessionSocketOutlivesAccessToken(t *testing.T) {
	hub := services.NewRealtimeHub()
	validator := &concurrentSessionValidator{}
	jwtService := &expiringJWTStub{claims: sessionClaims(hubPrimarySession, models.SessionKindPrimary)}
	conn := dialAndAuthenticate(t, startRealtimeServerWith(t, jwtService, validator, hub, lifetimeCheckPeriod))

	waitUntil(t, "several periodic checks", func() bool { return validator.checks.Load() >= 5 })

	if jwtService.calls.Load() != 1 {
		t.Errorf("the access token must only be checked at connect, got %d checks", jwtService.calls.Load())
	}
	if validator.seen.Load() == 0 {
		t.Error("an open socket must keep its session's last_seen_at fresh")
	}
	// Still open and delivering.
	if err := hub.SendUserPrimary(42, map[string]string{"type": "ping.test"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	var event map[string]interface{}
	if err := conn.ReadJSON(&event); err != nil || event["type"] != "ping.test" {
		t.Fatalf("socket must stay open after the access token expired: %v %#v", err, event)
	}
}

func TestRealtimeSessionSocketClosesWhenSessionRevokedElsewhere(t *testing.T) {
	hub := services.NewRealtimeHub()
	validator := &concurrentSessionValidator{}
	jwtService := &expiringJWTStub{claims: sessionClaims(hubLinkedSession, models.SessionKindLinked)}
	conn := dialAndAuthenticate(t, startRealtimeServerWith(t, jwtService, validator, hub, lifetimeCheckPeriod))

	validator.inactive.Store(true)

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _, err := conn.ReadMessage()
	var closeErr *websocket.CloseError
	if !errors.As(err, &closeErr) || closeErr.Code != services.RealtimeCloseSessionRevoked {
		t.Fatalf("expected close 4001, got %v", err)
	}
}

func TestRealtimeSessionSocketSurvivesSessionLookupFailure(t *testing.T) {
	hub := services.NewRealtimeHub()
	validator := &concurrentSessionValidator{}
	validator.failing.Store(true)
	jwtService := &expiringJWTStub{claims: sessionClaims(hubPrimarySession, models.SessionKindPrimary)}
	conn := dialAndAuthenticate(t, startRealtimeServerWith(t, jwtService, validator, hub, lifetimeCheckPeriod))

	waitUntil(t, "failed checks", func() bool { return validator.checks.Load() >= 3 })
	validator.failing.Store(false)
	validator.inactive.Store(true)

	// Kept open through the failures, closed once the check can answer.
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _, err := conn.ReadMessage()
	var closeErr *websocket.CloseError
	if !errors.As(err, &closeErr) || closeErr.Code != services.RealtimeCloseSessionRevoked {
		t.Fatalf("expected close 4001 after recovery, got %v", err)
	}
}

func TestRealtimeLegacySocketStillEndsWithItsToken(t *testing.T) {
	hub := services.NewRealtimeHub()
	validator := &concurrentSessionValidator{}
	jwtService := &expiringJWTStub{claims: sessionClaims("", "")}
	conn := dialAndAuthenticate(t, startRealtimeServerWith(t, jwtService, validator, hub, lifetimeCheckPeriod))

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _, err := conn.ReadMessage()
	var closeErr *websocket.CloseError
	if !errors.As(err, &closeErr) || closeErr.Code != websocket.ClosePolicyViolation {
		t.Fatalf("expected policy-violation close for an expired legacy token, got %v", err)
	}
	if validator.checks.Load() != 0 {
		t.Errorf("a socket without a session must not query sessions, got %d", validator.checks.Load())
	}
}
