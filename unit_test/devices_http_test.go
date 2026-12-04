package controllers_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"lechat-backend/internal/api/controllers"
	"lechat-backend/internal/api/routes"
	"lechat-backend/internal/constant"
	"lechat-backend/internal/database/models"

	"github.com/gin-gonic/gin"
)

const (
	phoneSessionID   = "11111111-1111-4111-8111-111111111111"
	browserSessionID = "22222222-2222-4222-8222-222222222222"
)

func devicesRouter(claims *models.JwtClaims, sessions *sessionServiceStub) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	routes.DeviceRoutes(router, &jwtStub{claims: claims}, controllers.NewDeviceController(sessions))
	return router
}

func callDevices(router *gin.Engine, method, path string, withToken bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if withToken {
		req.Header.Set("Authorization", "Bearer token")
	}
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)
	return recorder
}

func claimsFor(sessionID, kind string) *models.JwtClaims {
	return &models.JwtClaims{UserId: 42, TokenType: models.TokenTypeAccess, SessionId: sessionID, SessionKind: kind}
}

func TestListDevices(t *testing.T) {
	seen := time.Date(2026, 12, 3, 9, 30, 0, 0, time.UTC)
	sessions := &sessionServiceStub{devices: []models.UserSession{
		{ID: phoneSessionID, Kind: models.SessionKindPrimary, DeviceName: "Perangkat Android", Platform: "android", LastSeenAt: seen, CreatedAt: seen},
		{ID: browserSessionID, Kind: models.SessionKindLinked, DeviceName: "Chrome di Windows", Platform: "web", LastSeenAt: seen, CreatedAt: seen},
	}}
	// Any session may list, a linked one included.
	recorder := callDevices(devicesRouter(claimsFor(browserSessionID, models.SessionKindLinked), sessions), http.MethodGet, "/api/v1/devices", true)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.String()
	if strings.Contains(body, "created_ip") || strings.Contains(body, "user_agent") {
		t.Errorf("device list leaks request data: %s", body)
	}
	devices := responseList(t, recorder)
	if len(devices) != 2 || sessions.listUserID != 42 {
		t.Fatalf("devices = %#v", devices)
	}
	phone, browser := devices[0], devices[1]
	if phone["session_id"] != phoneSessionID || phone["kind"] != "primary" || phone["current"] != false || phone["last_seen_at"] != "2026-12-03T09:30:00Z" {
		t.Errorf("phone = %#v", phone)
	}
	if browser["session_id"] != browserSessionID || browser["device_name"] != "Chrome di Windows" || browser["platform"] != "web" || browser["current"] != true {
		t.Errorf("browser = %#v", browser)
	}
}

func TestListDevicesEdgeCases(t *testing.T) {
	// No active session left: an empty array, not null.
	recorder := callDevices(devicesRouter(claimsFor(phoneSessionID, models.SessionKindPrimary), &sessionServiceStub{}), http.MethodGet, "/api/v1/devices", true)
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"data":[]`) {
		t.Errorf("empty list: %d %s", recorder.Code, recorder.Body.String())
	}

	// A token from before sessions existed matches no session.
	sessions := &sessionServiceStub{devices: []models.UserSession{{ID: phoneSessionID, Kind: models.SessionKindPrimary}}}
	recorder = callDevices(devicesRouter(claimsFor("", ""), sessions), http.MethodGet, "/api/v1/devices", true)
	if devices := responseList(t, recorder); len(devices) != 1 || devices[0]["current"] != false {
		t.Errorf("legacy token: %s", recorder.Body.String())
	}

	if recorder := callDevices(devicesRouter(nil, &sessionServiceStub{}), http.MethodGet, "/api/v1/devices", false); recorder.Code != http.StatusUnauthorized {
		t.Errorf("without token: %d", recorder.Code)
	}

	sessions = &sessionServiceStub{devicesErr: errors.New("connection refused")}
	recorder = callDevices(devicesRouter(claimsFor(phoneSessionID, models.SessionKindPrimary), sessions), http.MethodGet, "/api/v1/devices", true)
	if recorder.Code != http.StatusInternalServerError || messageOf(t, recorder) != "internal server error" {
		t.Errorf("store error: %d %s", recorder.Code, recorder.Body.String())
	}
}

func TestRemoveDevice(t *testing.T) {
	sessions := &sessionServiceStub{}
	router := devicesRouter(claimsFor(phoneSessionID, models.SessionKindPrimary), sessions)

	recorder := callDevices(router, http.MethodDelete, "/api/v1/devices/"+strings.ToUpper(browserSessionID), true)
	if recorder.Code != http.StatusOK || responseData(t, recorder)["revoked"] != true {
		t.Fatalf("remove: %d %s", recorder.Code, recorder.Body.String())
	}
	if sessions.removeCalls != 1 || sessions.removeUserID != 42 || sessions.removeSessionID != browserSessionID {
		t.Errorf("service got %#v", sessions)
	}

	if recorder := callDevices(router, http.MethodDelete, "/api/v1/devices/not-a-uuid", true); recorder.Code != http.StatusNotFound || messageOf(t, recorder) != "device not found" {
		t.Errorf("malformed id: %d %s", recorder.Code, recorder.Body.String())
	}
	if sessions.removeCalls != 1 {
		t.Error("a malformed id must not reach the service")
	}

	for _, tt := range []struct {
		err  error
		code int
	}{
		{constant.ErrDeviceNotFound, http.StatusNotFound},
		{constant.ErrCannotRevokePrimary, http.StatusForbidden},
		{errors.New("connection refused"), http.StatusInternalServerError},
	} {
		sessions.removeErr = tt.err
		recorder := callDevices(router, http.MethodDelete, "/api/v1/devices/"+browserSessionID, true)
		if recorder.Code != tt.code {
			t.Errorf("%v: status %d, want %d", tt.err, recorder.Code, tt.code)
		}
		if tt.code == http.StatusForbidden && messageOf(t, recorder) != "use logout to end a primary session" {
			t.Errorf("primary message = %q", messageOf(t, recorder))
		}
	}
}

func TestRemoveLinkedDevices(t *testing.T) {
	sessions := &sessionServiceStub{removeLinkedCount: 3}
	recorder := callDevices(devicesRouter(claimsFor(phoneSessionID, models.SessionKindPrimary), sessions), http.MethodDelete, "/api/v1/devices/linked", true)

	if recorder.Code != http.StatusOK || responseData(t, recorder)["revoked"] != float64(3) {
		t.Fatalf("remove linked: %d %s", recorder.Code, recorder.Body.String())
	}
	if sessions.removeLinkedCalls != 1 || sessions.removeCalls != 0 || sessions.removeUserID != 42 {
		t.Errorf("/devices/linked must reach RemoveLinkedDevices only: %#v", sessions)
	}
}

func TestRemoveDevicesNeedsPrimarySession(t *testing.T) {
	for _, path := range []string{"/api/v1/devices/linked", "/api/v1/devices/" + phoneSessionID} {
		sessions := &sessionServiceStub{}
		recorder := callDevices(devicesRouter(claimsFor(browserSessionID, models.SessionKindLinked), sessions), http.MethodDelete, path, true)
		if recorder.Code != http.StatusForbidden || messageOf(t, recorder) != "only primary device can sign out other devices" {
			t.Errorf("%s from linked session: %d %s", path, recorder.Code, recorder.Body.String())
		}
		if sessions.removeCalls+sessions.removeLinkedCalls != 0 {
			t.Errorf("%s: a linked session must not reach the service", path)
		}
	}
}

func responseList(t *testing.T, recorder *httptest.ResponseRecorder) []map[string]interface{} {
	t.Helper()
	var envelope struct {
		Data []map[string]interface{} `json:"data"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode %s: %v", recorder.Body.String(), err)
	}
	return envelope.Data
}
