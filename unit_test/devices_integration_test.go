package controllers_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"lechat-backend/internal/api/controllers"
	"lechat-backend/internal/api/routes"
	"lechat-backend/internal/database/models"
	"lechat-backend/internal/services"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

// TestDeviceManagementAgainstDatabase: the phone lists its devices, signs
// one browser out (its socket gets session.revoked and closes 4001, the
// phone gets device.removed, its token stops working), cannot sign itself
// out this way, and then signs out every remaining browser at once.
func TestDeviceManagementAgainstDatabase(t *testing.T) {
	e := newIdentityKeyEnv(t)
	user := e.user(t, "devices-e2e", nil)
	phone, phoneToken := e.session(t, user, models.SessionKindPrimary)
	first, firstToken := e.session(t, user, models.SessionKindLinked)
	second, secondToken := e.session(t, user, models.SessionKindLinked)

	gin.SetMode(gin.TestMode)
	router := gin.New()
	routes.Routes(router, controllers.NewAuthenticationController(e.auth, e.jwt, e.sessions), e.jwt)
	routes.DeviceRoutes(router, e.jwt, controllers.NewDeviceController(e.sessions))
	router.GET("/api/v1/ws", controllers.NewRealtimeController(realtimeChatStub{}, e.jwt, e.guard, e.hub, []string{"http://localhost"}).Serve)
	server := httptest.NewServer(router)
	defer server.Close()

	dial := func(token string) *websocket.Conn {
		conn, _, err := websocket.DefaultDialer.Dial("ws"+server.URL[len("http"):]+"/api/v1/ws", http.Header{
			"Origin": []string{"http://localhost"}, "Authorization": []string{"Bearer " + token},
		})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		var event map[string]interface{}
		if err := conn.ReadJSON(&event); err != nil || event["type"] != "auth.ok" {
			t.Fatalf("auth.ok: %v %#v", err, event)
		}
		_ = conn.ReadJSON(&event) // call.group_calls
		return conn
	}
	phoneConn, firstConn, secondConn := dial(phoneToken), dial(firstToken), dial(secondToken)
	defer phoneConn.Close()
	defer firstConn.Close()
	defer secondConn.Close()

	call := func(method, path, token string) (int, json.RawMessage) {
		req, _ := http.NewRequest(method, server.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		var envelope struct {
			Data json.RawMessage `json:"data"`
		}
		_ = json.Unmarshal(raw, &envelope)
		return resp.StatusCode, envelope.Data
	}
	list := func(token string) []map[string]interface{} {
		code, data := call(http.MethodGet, "/api/v1/devices", token)
		var devices []map[string]interface{}
		if code != http.StatusOK || json.Unmarshal(data, &devices) != nil {
			t.Fatalf("GET /devices: %d %s", code, data)
		}
		return devices
	}
	expectRevoked := func(conn *websocket.Conn, sessionID string) {
		t.Helper()
		var event map[string]interface{}
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		if err := conn.ReadJSON(&event); err != nil || event["type"] != "session.revoked" {
			t.Fatalf("session.revoked: %v %#v", err, event)
		}
		if data, _ := event["data"].(map[string]interface{}); data["session_id"] != sessionID || data["reason"] != models.SessionRevokedByPrimary {
			t.Errorf("session.revoked data = %#v", event["data"])
		}
		_, _, err := conn.ReadMessage()
		var closeErr *websocket.CloseError
		if !errors.As(err, &closeErr) || closeErr.Code != services.RealtimeCloseSessionRevoked {
			t.Fatalf("expected close 4001, got %v", err)
		}
	}
	expectRemoved := func(sessionID string) {
		t.Helper()
		var event map[string]interface{}
		_ = phoneConn.SetReadDeadline(time.Now().Add(3 * time.Second))
		if err := phoneConn.ReadJSON(&event); err != nil || event["type"] != "device.removed" {
			t.Fatalf("phone device.removed: %v %#v", err, event)
		}
		if data, _ := event["data"].(map[string]interface{}); data["session_id"] != sessionID {
			t.Errorf("device.removed data = %#v", event["data"])
		}
	}

	devices := list(phoneToken)
	if len(devices) != 3 || devices[0]["session_id"] != phone.ID || devices[0]["current"] != true || devices[1]["current"] != false {
		t.Fatalf("devices from the phone = %#v", devices)
	}
	// A browser sees the same list, marked from its own side.
	for _, device := range list(firstToken) {
		if (device["session_id"] == first.ID) != (device["current"] == true) {
			t.Errorf("current from the browser = %#v", device)
		}
	}

	// A browser may not sign anything out.
	if code, _ := call(http.MethodDelete, "/api/v1/devices/"+second.ID, firstToken); code != http.StatusForbidden {
		t.Errorf("DELETE from a browser: %d", code)
	}

	if code, data := call(http.MethodDelete, "/api/v1/devices/"+first.ID, phoneToken); code != http.StatusOK {
		t.Fatalf("remove first browser: %d %s", code, data)
	}
	expectRevoked(firstConn, first.ID)
	expectRemoved(first.ID)
	if code, _ := call(http.MethodGet, "/api/v1/sessions/check-session", firstToken); code != http.StatusUnauthorized {
		t.Errorf("removed browser's token: %d", code)
	}
	if code, _ := call(http.MethodDelete, "/api/v1/devices/"+first.ID, phoneToken); code != http.StatusNotFound {
		t.Errorf("removing it again: %d", code)
	}
	if code, _ := call(http.MethodDelete, "/api/v1/devices/"+phone.ID, phoneToken); code != http.StatusForbidden {
		t.Errorf("removing the phone itself: %d", code)
	}

	code, data := call(http.MethodDelete, "/api/v1/devices/linked", phoneToken)
	var result struct{ Revoked int }
	if code != http.StatusOK || json.Unmarshal(data, &result) != nil || result.Revoked != 1 {
		t.Fatalf("remove all browsers: %d %s", code, data)
	}
	expectRevoked(secondConn, second.ID)
	expectRemoved(second.ID)

	if devices := list(phoneToken); len(devices) != 1 || devices[0]["session_id"] != phone.ID {
		t.Errorf("devices after signing every browser out = %#v", devices)
	}
	if code, _ := call(http.MethodGet, "/api/v1/sessions/check-session", phoneToken); code != http.StatusOK {
		t.Errorf("phone token: %d", code)
	}
}
