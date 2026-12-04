package controllers_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"lechat-backend/internal/api/controllers"
	"lechat-backend/internal/constant"
	"lechat-backend/internal/database/models"
	"lechat-backend/internal/interfaces"
	"lechat-backend/internal/services"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/websocket"
)

const (
	hubPrimarySession = "88888888-8888-8888-8888-888888888888"
	hubLinkedSession  = "99999999-9999-9999-9999-999999999999"
)

func readQueued(t *testing.T, client *services.RealtimeClient) map[string]interface{} {
	t.Helper()
	select {
	case payload := <-client.SendQueue():
		var event map[string]interface{}
		if err := json.Unmarshal(payload, &event); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return event
	case <-time.After(time.Second):
		t.Fatal("no event queued")
		return nil
	}
}

func assertNothingQueued(t *testing.T, name string, client *services.RealtimeClient) {
	t.Helper()
	select {
	case payload := <-client.SendQueue():
		t.Errorf("%s received %s", name, payload)
	default:
	}
}

func isRevoked(client *services.RealtimeClient) bool {
	select {
	case <-client.Revoked():
		return true
	default:
		return false
	}
}

func TestRealtimeHubRegisterWithoutSessionIsPrimary(t *testing.T) {
	hub := services.NewRealtimeHub()
	legacy := hub.Register(42)
	if legacy.SessionID() != "" || legacy.SessionKind() != models.SessionKindPrimary {
		t.Errorf("legacy socket = %q/%q", legacy.SessionID(), legacy.SessionKind())
	}
}

func TestRealtimeHubSendUserPrimarySkipsLinkedAndOtherUsers(t *testing.T) {
	hub := services.NewRealtimeHub()
	primary := hub.RegisterSession(42, hubPrimarySession, models.SessionKindPrimary)
	legacy := hub.Register(42)
	linked := hub.RegisterSession(42, hubLinkedSession, models.SessionKindLinked)
	otherUser := hub.RegisterSession(7, "", models.SessionKindPrimary)

	if err := hub.SendUserPrimary(42, map[string]string{"type": "device.linked"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	if readQueued(t, primary)["type"] != "device.linked" || readQueued(t, legacy)["type"] != "device.linked" {
		t.Fatal("primary sockets must receive the event")
	}
	assertNothingQueued(t, "linked socket", linked)
	assertNothingQueued(t, "other user", otherUser)
}

func TestRealtimeHubCloseSessionQueuesEventThenRevokesOnlyThatSession(t *testing.T) {
	hub := services.NewRealtimeHub()
	linkedA := hub.RegisterSession(42, hubLinkedSession, models.SessionKindLinked)
	linkedB := hub.RegisterSession(42, hubLinkedSession, models.SessionKindLinked) // second tab
	primary := hub.RegisterSession(42, hubPrimarySession, models.SessionKindPrimary)
	legacy := hub.Register(42)

	closed, err := hub.CloseSession(hubLinkedSession, map[string]string{"type": "session.revoked"})
	if err != nil || closed != 2 {
		t.Fatalf("closed = %d, %v; want 2", closed, err)
	}
	for name, client := range map[string]*services.RealtimeClient{"tab A": linkedA, "tab B": linkedB} {
		if !isRevoked(client) {
			t.Errorf("%s must be revoked", name)
		}
		if readQueued(t, client)["type"] != "session.revoked" {
			t.Errorf("%s must get the event before closing", name)
		}
	}
	if isRevoked(primary) || isRevoked(legacy) {
		t.Error("other sessions must stay open")
	}

	if closed, _ := hub.CloseSession("", map[string]string{"type": "session.revoked"}); closed != 0 || isRevoked(legacy) {
		t.Error("an empty session id must not match legacy sockets")
	}
}

func TestRealtimeHubCloseSessionRevokesSocketWithFullQueue(t *testing.T) {
	hub := services.NewRealtimeHub()
	client := hub.RegisterSession(42, hubLinkedSession, models.SessionKindLinked)
	for i := 0; i < 64; i++ {
		hub.Send(client, map[string]int{"n": i})
	}

	if closed, _ := hub.CloseSession(hubLinkedSession, map[string]string{"type": "session.revoked"}); closed != 1 {
		t.Fatalf("closed = %d, want 1", closed)
	}
	if !isRevoked(client) {
		t.Error("a socket with a full queue must still be closed")
	}
}

func TestRealtimeSessionNotifierSessionsRevoked(t *testing.T) {
	hub := services.NewRealtimeHub()
	primary := hub.RegisterSession(42, hubPrimarySession, models.SessionKindPrimary)
	linked := hub.RegisterSession(42, hubLinkedSession, models.SessionKindLinked)

	services.NewRealtimeSessionNotifier(hub).SessionsRevoked(42, models.SessionRevokedByPrimary, []models.UserSession{
		{ID: hubLinkedSession, Kind: models.SessionKindLinked},
	})

	revoked := readQueued(t, linked)
	data, _ := revoked["data"].(map[string]interface{})
	if revoked["type"] != "session.revoked" || data["session_id"] != hubLinkedSession || data["reason"] != "removed_by_primary" {
		t.Errorf("linked socket got %#v", revoked)
	}
	if !isRevoked(linked) {
		t.Error("linked socket must be closed")
	}

	removed := readQueued(t, primary)
	data, _ = removed["data"].(map[string]interface{})
	if removed["type"] != "device.removed" || data["session_id"] != hubLinkedSession || data["reason"] != "removed_by_primary" {
		t.Errorf("primary socket got %#v", removed)
	}
	if isRevoked(primary) {
		t.Error("primary socket must stay open")
	}
}

func TestRealtimeSessionNotifierPrimaryRevokeSendsNoDeviceRemoved(t *testing.T) {
	hub := services.NewRealtimeHub()
	primary := hub.RegisterSession(42, hubPrimarySession, models.SessionKindPrimary)
	otherPrimary := hub.Register(42)

	services.NewRealtimeSessionNotifier(hub).SessionsRevoked(42, models.SessionRevokedLogout, []models.UserSession{
		{ID: hubPrimarySession, Kind: models.SessionKindPrimary},
	})

	if readQueued(t, primary)["type"] != "session.revoked" || !isRevoked(primary) {
		t.Error("revoked primary socket must get session.revoked and close")
	}
	assertNothingQueued(t, "other primary socket", otherPrimary)
}

func TestRealtimeSessionNotifierDeviceLinked(t *testing.T) {
	hub := services.NewRealtimeHub()
	primary := hub.RegisterSession(42, hubPrimarySession, models.SessionKindPrimary)
	linked := hub.RegisterSession(42, hubLinkedSession, models.SessionKindLinked)
	createdAt := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

	services.NewRealtimeSessionNotifier(hub).DeviceLinked(42, models.UserSession{
		ID: "new-session", DeviceName: "Chrome di Windows", Platform: "web", CreatedAt: createdAt,
	})

	event := readQueued(t, primary)
	data, _ := event["data"].(map[string]interface{})
	if event["type"] != "device.linked" || data["session_id"] != "new-session" || data["device_name"] != "Chrome di Windows" ||
		data["platform"] != "web" || data["created_at"] != "2026-12-03T09:00:00Z" {
		t.Errorf("event = %#v", event)
	}
	assertNothingQueued(t, "linked socket", linked)
}

// --- WebSocket end to end -------------------------------------------------

type sessionRealtimeJWTStub struct {
	interfaces.IJwtInterface
	claims *models.JwtClaims
	err    error
}

func (s sessionRealtimeJWTStub) ValidateToken(context.Context, string) (*models.JwtClaims, error) {
	return s.claims, s.err
}

func sessionClaims(sessionID, kind string) *models.JwtClaims {
	return &models.JwtClaims{
		UserId:      42,
		TokenType:   models.TokenTypeAccess,
		SessionId:   sessionID,
		SessionKind: kind,
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute)),
		},
	}
}

func startRealtimeServer(t *testing.T, jwtService interfaces.IJwtInterface, hub *services.RealtimeHub) string {
	return startRealtimeServerWith(t, jwtService, &sessionValidatorStub{active: true}, hub, 0)
}

// startRealtimeServerWith also sets the session validator and, when
// authPeriod is not zero, how often open sockets are re-checked.
func startRealtimeServerWith(t *testing.T, jwtService interfaces.IJwtInterface, sessions interfaces.ISessionValidator, hub *services.RealtimeHub, authPeriod time.Duration) string {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	controller := controllers.NewRealtimeController(realtimeChatStub{}, jwtService, sessions, hub, []string{"http://localhost"})
	if authPeriod != 0 {
		controller.SetAuthCheckPeriod(authPeriod)
	}
	router.GET("/api/v1/ws", controller.Serve)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	return "ws" + server.URL[len("http"):] + "/api/v1/ws"
}

func dialAndAuthenticate(t *testing.T, url string) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(url, http.Header{"Origin": []string{"http://localhost"}})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := conn.WriteJSON(map[string]string{"type": "auth", "token": "token"}); err != nil {
		t.Fatalf("auth: %v", err)
	}
	var event map[string]interface{}
	if err := conn.ReadJSON(&event); err != nil || event["type"] != "auth.ok" {
		t.Fatalf("auth.ok: %v %#v", err, event)
	}
	if err := conn.ReadJSON(&event); err != nil || event["type"] != "call.group_calls" {
		t.Fatalf("group calls: %v %#v", err, event)
	}
	return conn
}

func waitForSocket(t *testing.T, hub *services.RealtimeHub, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if connections, _, _ := hub.Stats(); connections == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	connections, _, _ := hub.Stats()
	t.Fatalf("connections = %d, want %d", connections, want)
}

func TestRealtimeSocketGetsSessionRevokedThenCloses4001(t *testing.T) {
	hub := services.NewRealtimeHub()
	url := startRealtimeServer(t, sessionRealtimeJWTStub{claims: sessionClaims(hubLinkedSession, models.SessionKindLinked)}, hub)
	conn := dialAndAuthenticate(t, url)

	services.NewRealtimeSessionNotifier(hub).SessionsRevoked(42, models.SessionRevokedByPrimary, []models.UserSession{
		{ID: hubLinkedSession, Kind: models.SessionKindLinked},
	})

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	var event map[string]interface{}
	if err := conn.ReadJSON(&event); err != nil {
		t.Fatalf("read session.revoked: %v", err)
	}
	data, _ := event["data"].(map[string]interface{})
	if event["type"] != "session.revoked" || data["session_id"] != hubLinkedSession || data["reason"] != "removed_by_primary" {
		t.Fatalf("event = %#v", event)
	}
	_, _, err := conn.ReadMessage()
	var closeErr *websocket.CloseError
	if !errors.As(err, &closeErr) || closeErr.Code != services.RealtimeCloseSessionRevoked || closeErr.Text != "session revoked" {
		t.Fatalf("expected close 4001, got %v", err)
	}
	waitForSocket(t, hub, 0)
}

func TestRealtimeSocketOfOtherSessionStaysOpen(t *testing.T) {
	hub := services.NewRealtimeHub()
	url := startRealtimeServer(t, sessionRealtimeJWTStub{claims: sessionClaims(hubPrimarySession, models.SessionKindPrimary)}, hub)
	conn := dialAndAuthenticate(t, url)

	services.NewRealtimeSessionNotifier(hub).SessionsRevoked(42, models.SessionRevokedByPrimary, []models.UserSession{
		{ID: hubLinkedSession, Kind: models.SessionKindLinked},
	})

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	var event map[string]interface{}
	if err := conn.ReadJSON(&event); err != nil || event["type"] != "device.removed" {
		t.Fatalf("primary socket must get device.removed and stay open: %v %#v", err, event)
	}
	if connections, _, _ := hub.Stats(); connections != 1 {
		t.Errorf("connections = %d, want 1", connections)
	}
}

func TestRealtimeConnectWithRevokedSession(t *testing.T) {
	jwtService := sessionRealtimeJWTStub{err: constant.ErrSessionRevoked}

	t.Run("bearer header", func(t *testing.T) {
		url := startRealtimeServer(t, jwtService, services.NewRealtimeHub())
		_, resp, err := websocket.DefaultDialer.Dial(url, http.Header{
			"Origin":        []string{"http://localhost"},
			"Authorization": []string{"Bearer token"},
		})
		if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expected 401, got %v %v", resp, err)
		}
		var body map[string]interface{}
		_ = json.NewDecoder(resp.Body).Decode(&body)
		if body["message"] != "session revoked" {
			t.Errorf("message = %v", body["message"])
		}
	})

	t.Run("auth frame", func(t *testing.T) {
		url := startRealtimeServer(t, jwtService, services.NewRealtimeHub())
		conn, _, err := websocket.DefaultDialer.Dial(url, http.Header{"Origin": []string{"http://localhost"}})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer conn.Close()
		_ = conn.WriteJSON(map[string]string{"type": "auth", "token": "token"})
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, _, err = conn.ReadMessage()
		var closeErr *websocket.CloseError
		if !errors.As(err, &closeErr) || closeErr.Code != services.RealtimeCloseSessionRevoked {
			t.Fatalf("expected close 4001, got %v", err)
		}
	})
}
