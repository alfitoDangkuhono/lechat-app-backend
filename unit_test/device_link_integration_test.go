package controllers_test

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"lechat-backend/internal/api/controllers"
	"lechat-backend/internal/api/routes"
	"lechat-backend/internal/database/dto"
	"lechat-backend/internal/database/models"
	"lechat-backend/internal/repository"
	"lechat-backend/internal/services"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func p256PublicKey(t *testing.T) string {
	t.Helper()
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(key.PublicKey().Bytes())
}

// TestDeviceLinkFlowAgainstDatabase runs a whole QR link over HTTP with the
// real services and a migrated PostgreSQL database (skipped unless
// LECHAT_TEST_DATABASE_URL is set): the browser long-polls, the phone scans
// and approves, several consumes race and only one gets tokens, the new
// session is linked and works, the phone hears device.linked, and the
// bundle is gone from the database.
func TestDeviceLinkFlowAgainstDatabase(t *testing.T) {
	dsn := os.Getenv("LECHAT_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("LECHAT_TEST_DATABASE_URL is not set")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	identity := p256PublicKey(t)
	user := models.Users{Username: "qr-link", Email: "qr-link@example.invalid", Password: "x", Phone: "0000000000", PublicKey: &identity}
	if err := db.Create(&user).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	t.Cleanup(func() {
		db.Exec("DELETE FROM device_links WHERE user_id = ?", user.Id)
		db.Exec("DELETE FROM users WHERE id = ?", user.Id)
	})

	sessionRepository := repository.NewSessionRepository(db)
	guard := services.NewSessionGuard(sessionRepository)
	jwtService := services.NewJwtService(repository.NewTokenRevocationRepository(db), guard)
	hub := services.NewRealtimeHub()
	notifier := services.NewRealtimeSessionNotifier(hub)
	sessionService := services.NewSessionService(sessionRepository, guard, notifier)
	linkService := services.NewDeviceLinkService(repository.NewDeviceLinkRepository(db), services.NewLinkNotifier(), notifier)

	phone, err := sessionService.Start(t.Context(), uint(user.Id), models.SessionKindPrimary, dto.SessionDevice{Platform: "android"})
	if err != nil {
		t.Fatalf("phone session: %v", err)
	}
	phoneToken, err := jwtService.GenerateToken(models.TokenSubject{
		UserID: uint(user.Id), Username: user.Username, Email: user.Email,
		SessionID: phone.ID, SessionKind: phone.Kind,
	}, false)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}

	gin.SetMode(gin.TestMode)
	router := gin.New()
	routes.Routes(router, controllers.NewAuthenticationController(&authenticationStub{}, jwtService, sessionService), jwtService)
	routes.DeviceLinkRoutes(router, jwtService, controllers.NewDeviceLinkController(linkService, jwtService, sessionService))
	router.GET("/api/v1/ws", controllers.NewRealtimeController(realtimeChatStub{}, jwtService, guard, hub, []string{"http://localhost"}).Serve)
	server := httptest.NewServer(router)
	defer server.Close()

	call := func(method, path, body string, headers map[string]string) (int, map[string]interface{}) {
		req, _ := http.NewRequest(method, server.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", chromeWindowsUA)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Errorf("%s %s: %v", method, path, err)
			return 0, nil
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		var envelope struct {
			Data map[string]interface{} `json:"data"`
		}
		_ = json.Unmarshal(raw, &envelope)
		return resp.StatusCode, envelope.Data
	}
	asPhone := map[string]string{"Authorization": "Bearer " + phoneToken}

	conn, _, err := websocket.DefaultDialer.Dial("ws"+server.URL[len("http"):]+"/api/v1/ws", http.Header{
		"Origin":        []string{"http://localhost"},
		"Authorization": []string{"Bearer " + phoneToken},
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

	// Browser creates the link and starts waiting.
	code, created := call(http.MethodPost, "/api/v1/device-links", `{"platform":"web"}`, nil)
	if code != http.StatusCreated {
		t.Fatalf("create: %d %#v", code, created)
	}
	linkID, _ := created["link_id"].(string)
	pollToken, _ := created["poll_token"].(string)
	asBrowser := map[string]string{"X-Link-Token": pollToken}

	longPoll := make(chan map[string]interface{}, 1)
	go func() {
		_, data := call(http.MethodGet, "/api/v1/device-links/"+linkID+"/status?wait=25", "", asBrowser)
		longPoll <- data
	}()
	time.Sleep(200 * time.Millisecond) // let the long-poll subscribe

	code, scanned := call(http.MethodPost, "/api/v1/device-links/"+linkID+"/scan", "", asPhone)
	if code != http.StatusOK || scanned["device_name"] != "Chrome di Windows" {
		t.Fatalf("scan: %d %#v", code, scanned)
	}
	select {
	case data := <-longPoll:
		if data["status"] != models.DeviceLinkScanned {
			t.Fatalf("long-poll woke with %#v", data)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("long-poll did not wake on scan")
	}

	ciphertext := base64.StdEncoding.EncodeToString(make([]byte, 300))
	approve := fmt.Sprintf(`{"identity_public_key":%q,"phone_ephemeral_public_key":%q,"ciphertext":%q,"iv":%q}`,
		identity, p256PublicKey(t), ciphertext, base64.StdEncoding.EncodeToString(make([]byte, 12)))
	if code, data := call(http.MethodPost, "/api/v1/device-links/"+linkID+"/approve", approve, asPhone); code != http.StatusOK {
		t.Fatalf("approve: %d %#v", code, data)
	}

	// Several consumes race; the row lock lets exactly one through.
	const racers = 4
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		codes    = map[int]int{}
		consumed map[string]interface{}
	)
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, data := call(http.MethodPost, "/api/v1/device-links/"+linkID+"/consume", "", asBrowser)
			mu.Lock()
			defer mu.Unlock()
			codes[code]++
			if code == http.StatusOK {
				consumed = data
			}
		}()
	}
	wg.Wait()
	if codes[http.StatusOK] != 1 || codes[http.StatusConflict] != racers-1 {
		t.Fatalf("consume results = %v, want one 200 and the rest 409", codes)
	}
	if consumed["ciphertext"] != ciphertext {
		t.Errorf("consume did not return the bundle: %#v", consumed)
	}
	linkedToken, _ := consumed["token"].(string)
	linkedSessionID, _ := consumed["session_id"].(string)

	var stored models.DeviceLink
	if err := db.Take(&stored, "id = ?", linkID).Error; err != nil {
		t.Fatalf("read link: %v", err)
	}
	if stored.Status != models.DeviceLinkConsumed || stored.BundleCiphertext != nil || stored.BundleIV != nil || stored.PhoneEphemeralPublicKey != nil {
		t.Errorf("consumed link still holds key material: %#v", stored)
	}
	if stored.LinkedSessionID == nil || *stored.LinkedSessionID != linkedSessionID || stored.ApproverSessionID == nil || *stored.ApproverSessionID != phone.ID {
		t.Errorf("link sessions = linked %v approver %v", stored.LinkedSessionID, stored.ApproverSessionID)
	}
	var session models.UserSession
	if err := db.Take(&session, "id = ?", linkedSessionID).Error; err != nil || session.Kind != models.SessionKindLinked || session.UserID != uint(user.Id) {
		t.Fatalf("linked session = %#v, %v", session, err)
	}

	code, check := call(http.MethodGet, "/api/v1/sessions/check-session", "", map[string]string{"Authorization": "Bearer " + linkedToken})
	if sessionInfo, _ := check["session"].(map[string]interface{}); code != http.StatusOK || sessionInfo["kind"] != models.SessionKindLinked {
		t.Errorf("linked token check-session: %d %#v", code, check)
	}
	// A linked session may not link further devices.
	if code, _ := call(http.MethodPost, "/api/v1/device-links/"+linkID+"/scan", "", map[string]string{"Authorization": "Bearer " + linkedToken}); code != http.StatusForbidden {
		t.Errorf("scan from linked session: %d", code)
	}

	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if err := conn.ReadJSON(&event); err != nil || event["type"] != "device.linked" {
		t.Fatalf("phone did not hear device.linked: %v %#v", err, event)
	}
	if data, _ := event["data"].(map[string]interface{}); data["session_id"] != linkedSessionID || data["platform"] != models.SessionPlatformWeb {
		t.Errorf("device.linked data = %#v", event["data"])
	}
}
