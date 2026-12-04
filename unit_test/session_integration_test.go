package controllers_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"lechat-backend/internal/api/controllers"
	"lechat-backend/internal/api/routes"
	"lechat-backend/internal/database/dto"
	"lechat-backend/internal/database/models"
	"lechat-backend/internal/repository"
	"lechat-backend/internal/services"
	"lechat-backend/utils"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// TestSessionLifecycleAgainstDatabase wires the real JWT service, session
// guard, session service and repository to a migrated PostgreSQL database
// named by LECHAT_TEST_DATABASE_URL (skipped when unset): login starts a
// session, its token works, and once the session is revoked the access and
// refresh tokens are both refused.
func TestSessionLifecycleAgainstDatabase(t *testing.T) {
	dsn := os.Getenv("LECHAT_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("LECHAT_TEST_DATABASE_URL is not set")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	user := models.Users{Username: "lifecycle", Email: "lifecycle@example.invalid", Password: "x", Phone: "0000000000"}
	if err := db.Create(&user).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	t.Cleanup(func() { db.Exec("DELETE FROM users WHERE id = ?", user.Id) })

	sessionRepository := repository.NewSessionRepository(db)
	guard := services.NewSessionGuard(sessionRepository)
	jwtService := services.NewJwtService(repository.NewTokenRevocationRepository(db), guard)
	auth := &authenticationStub{login: dto.LoginDto{Id: uint(user.Id), Username: user.Username, Email: user.Email}}

	gin.SetMode(gin.TestMode)
	router := gin.New()
	routes.Routes(router, controllers.NewAuthenticationController(auth, jwtService, services.NewSessionService(sessionRepository, guard, nil)), jwtService)
	do := func(method, path, body, bearer string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", chromeWindowsUA)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, req)
		return recorder
	}

	login := do(http.MethodPost, "/api/v1/sessions", `{"email":"lifecycle@example.invalid","password":"secret1"}`, "")
	if login.Code != http.StatusOK {
		t.Fatalf("login: %d %s", login.Code, login.Body.String())
	}
	data := responseData(t, login)
	accessToken, _ := data["token"].(string)
	refreshToken, _ := data["refresh_token"].(string)
	sessionID, _ := data["session_id"].(string)

	var stored models.UserSession
	if err := db.Take(&stored, "id = ?", sessionID).Error; err != nil {
		t.Fatalf("session not stored: %v", err)
	}
	if stored.Kind != models.SessionKindPrimary || stored.DeviceName != "Chrome di Windows" || stored.Platform != models.SessionPlatformWeb {
		t.Errorf("stored session = %#v", stored)
	}

	if got := do(http.MethodGet, "/api/v1/sessions/check-session", "", accessToken); got.Code != http.StatusOK {
		t.Fatalf("check-session before revoke: %d %s", got.Code, got.Body.String())
	}

	if err := db.Exec("UPDATE user_sessions SET revoked_at = now(), revoked_reason = 'removed_by_primary' WHERE id = ?", sessionID).Error; err != nil {
		t.Fatalf("revoke: %v", err)
	}
	guard.MarkSessionRevoked(sessionID)

	for _, tc := range []struct{ method, path, token string }{
		{http.MethodGet, "/api/v1/sessions/check-session", accessToken},
		{http.MethodPost, "/api/v1/sessions/refresh", refreshToken},
	} {
		got := do(tc.method, tc.path, "", tc.token)
		var response utils.Response
		_ = json.Unmarshal(got.Body.Bytes(), &response)
		if got.Code != http.StatusUnauthorized || response.Message != "session revoked" {
			t.Errorf("%s after revoke: %d %s", tc.path, got.Code, got.Body.String())
		}
	}

	// Logout ends the refresh token as well (it used to stay valid for 24h).
	second := do(http.MethodPost, "/api/v1/sessions", `{"email":"lifecycle@example.invalid","password":"secret1"}`, "")
	secondData := responseData(t, second)
	secondAccess, _ := secondData["token"].(string)
	secondRefresh, _ := secondData["refresh_token"].(string)
	if got := do(http.MethodDelete, "/api/v1/sessions", "", secondAccess); got.Code != http.StatusOK {
		t.Fatalf("logout: %d %s", got.Code, got.Body.String())
	}
	if got := do(http.MethodPost, "/api/v1/sessions/refresh", "", secondRefresh); got.Code != http.StatusUnauthorized {
		t.Errorf("refresh after logout: %d %s", got.Code, got.Body.String())
	}
	var reason string
	db.Raw("SELECT revoked_reason FROM user_sessions WHERE id = ?", secondData["session_id"]).Scan(&reason)
	if reason != models.SessionRevokedLogout {
		t.Errorf("revoked_reason = %q, want logout", reason)
	}

	// A fresh guard (another process) reads the revoke from the database.
	otherProcess := services.NewJwtService(repository.NewTokenRevocationRepository(db), services.NewSessionGuard(sessionRepository))
	if _, err := otherProcess.ValidateToken(t.Context(), accessToken); err == nil {
		t.Error("revoked session must be refused by a process with a cold cache")
	}
}

// TestLogoutClosesLinkedSocketsAgainstDatabase: the phone logs out with
// include_linked; the browser's socket gets session.revoked and closes with
// 4001, using the real services and database.
func TestLogoutClosesLinkedSocketsAgainstDatabase(t *testing.T) {
	dsn := os.Getenv("LECHAT_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("LECHAT_TEST_DATABASE_URL is not set")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	user := models.Users{Username: "ws-logout", Email: "ws-logout@example.invalid", Password: "x", Phone: "0000000000"}
	if err := db.Create(&user).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	t.Cleanup(func() { db.Exec("DELETE FROM users WHERE id = ?", user.Id) })

	sessionRepository := repository.NewSessionRepository(db)
	guard := services.NewSessionGuard(sessionRepository)
	jwtService := services.NewJwtService(repository.NewTokenRevocationRepository(db), guard)
	hub := services.NewRealtimeHub()
	sessionService := services.NewSessionService(sessionRepository, guard, services.NewRealtimeSessionNotifier(hub))

	phone, err := sessionService.Start(t.Context(), uint(user.Id), models.SessionKindPrimary, dto.SessionDevice{Platform: "android"})
	if err != nil {
		t.Fatalf("phone session: %v", err)
	}
	browser, err := sessionService.Start(t.Context(), uint(user.Id), models.SessionKindLinked, dto.SessionDevice{Platform: "web"})
	if err != nil {
		t.Fatalf("browser session: %v", err)
	}
	sign := func(session models.UserSession) string {
		token, err := jwtService.GenerateToken(models.TokenSubject{
			UserID: uint(user.Id), Username: user.Username, Email: user.Email,
			SessionID: session.ID, SessionKind: session.Kind,
		}, false)
		if err != nil {
			t.Fatalf("sign: %v", err)
		}
		return token
	}
	phoneToken, browserToken := sign(phone), sign(browser)

	gin.SetMode(gin.TestMode)
	router := gin.New()
	routes.Routes(router, controllers.NewAuthenticationController(&authenticationStub{}, jwtService, sessionService), jwtService)
	router.GET("/api/v1/ws", controllers.NewRealtimeController(realtimeChatStub{}, jwtService, guard, hub, []string{"http://localhost"}).Serve)
	server := httptest.NewServer(router)
	defer server.Close()

	conn, _, err := websocket.DefaultDialer.Dial("ws"+server.URL[len("http"):]+"/api/v1/ws", http.Header{
		"Origin":        []string{"http://localhost"},
		"Authorization": []string{"Bearer " + browserToken},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	var event map[string]interface{}
	if err := conn.ReadJSON(&event); err != nil || event["type"] != "auth.ok" {
		t.Fatalf("auth.ok: %v %#v", err, event)
	}
	_ = conn.ReadJSON(&event) // call.group_calls

	req, _ := http.NewRequest(http.MethodDelete, server.URL+"/api/v1/sessions?include_linked=true", nil)
	req.Header.Set("Authorization", "Bearer "+phoneToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("logout: %v %v", resp, err)
	}
	resp.Body.Close()

	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if err := conn.ReadJSON(&event); err != nil || event["type"] != "session.revoked" {
		t.Fatalf("session.revoked: %v %#v", err, event)
	}
	if data, _ := event["data"].(map[string]interface{}); data["session_id"] != browser.ID || data["reason"] != "logout" {
		t.Errorf("event data = %#v", event["data"])
	}
	_, _, err = conn.ReadMessage()
	var closeErr *websocket.CloseError
	if !errors.As(err, &closeErr) || closeErr.Code != services.RealtimeCloseSessionRevoked {
		t.Fatalf("expected close 4001, got %v", err)
	}
}
