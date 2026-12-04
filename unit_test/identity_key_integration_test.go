package controllers_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"lechat-backend/internal/api/controllers"
	"lechat-backend/internal/api/routes"
	"lechat-backend/internal/constant"
	"lechat-backend/internal/database/dto"
	"lechat-backend/internal/database/models"
	"lechat-backend/internal/interfaces"
	"lechat-backend/internal/repository"
	"lechat-backend/internal/request"
	"lechat-backend/internal/services"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type identityKeyEnv struct {
	db       *gorm.DB
	guard    *services.SessionGuard
	jwt      interfaces.IJwtInterface
	hub      *services.RealtimeHub
	sessions interfaces.ISessionService
	auth     interfaces.IAuthentications
	links    *services.DeviceLinkService
}

func newIdentityKeyEnv(t *testing.T) *identityKeyEnv {
	t.Helper()
	dsn := os.Getenv("LECHAT_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("LECHAT_TEST_DATABASE_URL is not set")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	sessionRepository := repository.NewSessionRepository(db)
	guard := services.NewSessionGuard(sessionRepository)
	hub := services.NewRealtimeHub()
	notifier := services.NewRealtimeSessionNotifier(hub)
	sessions := services.NewSessionService(sessionRepository, guard, notifier)
	return &identityKeyEnv{
		db:       db,
		guard:    guard,
		jwt:      services.NewJwtService(repository.NewTokenRevocationRepository(db), guard),
		hub:      hub,
		sessions: sessions,
		auth:     services.NewAuthenticationService(repository.NewAuthenticationRepository(db), sessions),
		links:    services.NewDeviceLinkService(repository.NewDeviceLinkRepository(db), services.NewLinkNotifier(), notifier),
	}
}

func (e *identityKeyEnv) user(t *testing.T, name string, key *string) models.Users {
	t.Helper()
	user := models.Users{Username: name, Email: name + "@example.invalid", Password: "x", Phone: "0000000000", PublicKey: key}
	if err := e.db.Create(&user).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	t.Cleanup(func() {
		e.db.Exec("DELETE FROM device_links WHERE user_id = ?", user.Id)
		e.db.Exec("DELETE FROM users WHERE id = ?", user.Id)
	})
	return user
}

func (e *identityKeyEnv) session(t *testing.T, user models.Users, kind string) (models.UserSession, string) {
	t.Helper()
	platform := "android"
	if kind == models.SessionKindLinked {
		platform = "web"
	}
	session, err := e.sessions.Start(t.Context(), uint(user.Id), kind, dto.SessionDevice{Platform: platform})
	if err != nil {
		t.Fatalf("start %s session: %v", kind, err)
	}
	token, err := e.jwt.GenerateToken(models.TokenSubject{
		UserID: uint(user.Id), Username: user.Username, Email: user.Email, SessionID: session.ID, SessionKind: session.Kind,
	}, false)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return session, token
}

// approvedLink takes a link through create, scan and approve with identity.
func (e *identityKeyEnv) approvedLink(t *testing.T, user models.Users, identity string) (string, string) {
	t.Helper()
	ctx := t.Context()
	created, err := e.links.Create(ctx, request.CreateDeviceLinkRequest{}, dto.SessionDevice{UserAgent: chromeWindowsUA})
	if err != nil {
		t.Fatalf("create link: %v", err)
	}
	if _, err := e.links.Scan(ctx, created.LinkID, uint(user.Id)); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if err := e.links.Approve(ctx, created.LinkID, uint(user.Id), "", request.ApproveDeviceLinkRequest{
		IdentityPublicKey:       identity,
		PhoneEphemeralPublicKey: p256PublicKey(t),
		Ciphertext:              base64.StdEncoding.EncodeToString(make([]byte, 64)),
		IV:                      base64.StdEncoding.EncodeToString(make([]byte, 12)),
	}); err != nil {
		t.Fatalf("approve: %v", err)
	}
	return created.LinkID, created.PollToken
}

func (e *identityKeyEnv) activeLinked(t *testing.T, user models.Users) int64 {
	t.Helper()
	var n int64
	e.db.Model(&models.UserSession{}).Where("user_id = ? AND kind = 'linked' AND revoked_at IS NULL", user.Id).Count(&n)
	return n
}

// TestIdentityKeyChangeAgainstDatabase: replacing the identity key revokes
// every linked session (event, close 4001, token refused), expires approved
// links and drops their bundle; the phone and other links are untouched.
// Re-uploading the same key changes nothing.
func TestIdentityKeyChangeAgainstDatabase(t *testing.T) {
	e := newIdentityKeyEnv(t)
	oldKey, newKey := p256PublicKey(t), p256PublicKey(t)
	user := e.user(t, "key-change", &oldKey)
	_, phoneToken := e.session(t, user, models.SessionKindPrimary)
	browser, browserToken := e.session(t, user, models.SessionKindLinked)
	secondBrowser, _ := e.session(t, user, models.SessionKindLinked)
	approvedID, _ := e.approvedLink(t, user, oldKey)
	scanned, err := e.links.Create(t.Context(), request.CreateDeviceLinkRequest{}, dto.SessionDevice{})
	if err != nil {
		t.Fatalf("create link: %v", err)
	}
	if _, err := e.links.Scan(t.Context(), scanned.LinkID, uint(user.Id)); err != nil {
		t.Fatalf("scan: %v", err)
	}

	gin.SetMode(gin.TestMode)
	router := gin.New()
	routes.Routes(router, controllers.NewAuthenticationController(e.auth, e.jwt, e.sessions), e.jwt)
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
	browserConn, phoneConn := dial(browserToken), dial(phoneToken)
	defer browserConn.Close()
	defer phoneConn.Close()

	call := func(method, path, body, token string) int {
		req, _ := http.NewRequest(method, server.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	keyBody := func(key string) string { return fmt.Sprintf(`{"public_key":%q}`, key) }
	keyUpdatedAt := func() time.Time {
		var at time.Time
		e.db.Raw("SELECT public_key_updated_at FROM users WHERE id = ?", user.Id).Scan(&at)
		return at
	}

	// The browser holds a copy of the key and may not replace it.
	if code := call(http.MethodPut, "/api/v1/keys/me", keyBody(newKey), browserToken); code != http.StatusForbidden {
		t.Fatalf("PUT /keys/me from linked session: %d", code)
	}

	// Re-uploading the current key is a no-op.
	before := keyUpdatedAt()
	if code := call(http.MethodPut, "/api/v1/keys/me", keyBody(oldKey), phoneToken); code != http.StatusNoContent {
		t.Fatalf("re-upload: %d", code)
	}
	if e.activeLinked(t, user) != 2 || !keyUpdatedAt().Equal(before) {
		t.Fatalf("re-upload changed something: linked %d, updated_at %v -> %v", e.activeLinked(t, user), before, keyUpdatedAt())
	}

	if code := call(http.MethodPut, "/api/v1/keys/me", keyBody(newKey), phoneToken); code != http.StatusNoContent {
		t.Fatalf("key change: %d", code)
	}

	var reasons []string
	e.db.Raw("SELECT revoked_reason FROM user_sessions WHERE id IN (?, ?)", browser.ID, secondBrowser.ID).Scan(&reasons)
	if len(reasons) != 2 || reasons[0] != models.SessionRevokedIdentityChanged || reasons[1] != models.SessionRevokedIdentityChanged {
		t.Errorf("linked sessions revoked_reason = %v", reasons)
	}
	var approved, stillScanned models.DeviceLink
	e.db.Take(&approved, "id = ?", approvedID)
	e.db.Take(&stillScanned, "id = ?", scanned.LinkID)
	if approved.Status != models.DeviceLinkExpired || approved.BundleCiphertext != nil || approved.BundleIV != nil || approved.PhoneEphemeralPublicKey != nil {
		t.Errorf("approved link = %s with bundle %v", approved.Status, approved.BundleCiphertext != nil)
	}
	if stillScanned.Status != models.DeviceLinkScanned {
		t.Errorf("scanned link = %s, want untouched", stillScanned.Status)
	}

	var event map[string]interface{}
	_ = browserConn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if err := browserConn.ReadJSON(&event); err != nil || event["type"] != "session.revoked" {
		t.Fatalf("browser session.revoked: %v %#v", err, event)
	}
	if data, _ := event["data"].(map[string]interface{}); data["session_id"] != browser.ID || data["reason"] != "identity_changed" {
		t.Errorf("session.revoked data = %#v", event["data"])
	}
	_, _, err = browserConn.ReadMessage()
	var closeErr *websocket.CloseError
	if !errors.As(err, &closeErr) || closeErr.Code != services.RealtimeCloseSessionRevoked {
		t.Fatalf("browser socket: expected close 4001, got %v", err)
	}
	_ = phoneConn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if err := phoneConn.ReadJSON(&event); err != nil || event["type"] != "device.removed" {
		t.Errorf("phone device.removed: %v %#v", err, event)
	}

	if code := call(http.MethodGet, "/api/v1/sessions/check-session", "", browserToken); code != http.StatusUnauthorized {
		t.Errorf("browser token after key change: %d", code)
	}
	if code := call(http.MethodGet, "/api/v1/sessions/check-session", "", phoneToken); code != http.StatusOK {
		t.Errorf("phone token after key change: %d", code)
	}
	// A phone still holding the old key can no longer link a browser.
	linkID, _ := func() (string, string) {
		created, _ := e.links.Create(t.Context(), request.CreateDeviceLinkRequest{}, dto.SessionDevice{})
		_, _ = e.links.Scan(t.Context(), created.LinkID, uint(user.Id))
		return created.LinkID, created.PollToken
	}()
	err = e.links.Approve(t.Context(), linkID, uint(user.Id), "", request.ApproveDeviceLinkRequest{
		IdentityPublicKey: oldKey, PhoneEphemeralPublicKey: p256PublicKey(t),
		Ciphertext: base64.StdEncoding.EncodeToString(make([]byte, 64)), IV: base64.StdEncoding.EncodeToString(make([]byte, 12)),
	})
	if !errors.Is(err, constant.ErrIdentityMismatch) {
		t.Errorf("approve with the old key: %v", err)
	}
}

// TestFirstKeyPublishKeepsLinkedSessionsAgainstDatabase: publishing a key
// where there was none replaces nothing, so no session is revoked.
func TestFirstKeyPublishKeepsLinkedSessionsAgainstDatabase(t *testing.T) {
	e := newIdentityKeyEnv(t)
	user := e.user(t, "key-first", nil)
	e.session(t, user, models.SessionKindLinked)

	if _, err := e.auth.UpdatePublicKeys(t.Context(), uint(user.Id), request.UpdatePublicKeysRequest{PublicKey: p256PublicKey(t)}); err != nil {
		t.Fatalf("first publish: %v", err)
	}
	if n := e.activeLinked(t, user); n != 1 {
		t.Errorf("active linked sessions after first publish = %d, want 1", n)
	}
}

// TestKeyChangeRacingConsumeAgainstDatabase races a key change against the
// consume of a link approved with the old key, many times. Whichever
// commits first, no browser may keep a session with the old key, and the
// lock order (users, then device_links) means neither fails with a
// deadlock.
func TestKeyChangeRacingConsumeAgainstDatabase(t *testing.T) {
	e := newIdentityKeyEnv(t)
	key := p256PublicKey(t)
	user := e.user(t, "key-race", &key)

	outcomes := map[string]int{}
	for i := 0; i < 40; i++ {
		linkID, token := e.approvedLink(t, user, key)
		next := p256PublicKey(t)

		var (
			wg         sync.WaitGroup
			consumeErr error
			keyErr     error
		)
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, consumeErr = e.links.Consume(context.Background(), linkID, token, dto.SessionDevice{})
		}()
		// Staggered so both orders happen: consume first reads the link
		// without a lock, so an undelayed key change nearly always wins.
		delay := time.Duration(i%5) * 700 * time.Microsecond
		go func() {
			defer wg.Done()
			<-start
			time.Sleep(delay)
			_, keyErr = e.auth.UpdatePublicKeys(context.Background(), uint(user.Id), request.UpdatePublicKeysRequest{PublicKey: next})
		}()
		close(start)
		wg.Wait()

		if keyErr != nil {
			t.Fatalf("round %d: key change failed: %v", i, keyErr)
		}
		switch {
		case consumeErr == nil:
			outcomes["consumed, then revoked"]++
		case errors.Is(consumeErr, constant.ErrDeviceLinkExpired):
			outcomes["expired before consume"]++
		default:
			t.Fatalf("round %d: consume failed: %v", i, consumeErr)
		}
		if n := e.activeLinked(t, user); n != 0 {
			t.Fatalf("round %d: %d linked session(s) still active with the old key", i, n)
		}
		key = next
	}
	t.Logf("outcomes: %v", outcomes)
}
