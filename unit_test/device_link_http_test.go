package controllers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"lechat-backend/internal/api/controllers"
	"lechat-backend/internal/api/routes"
	"lechat-backend/internal/constant"
	"lechat-backend/internal/database/dto"
	"lechat-backend/internal/database/models"
	"lechat-backend/internal/request"
	"lechat-backend/utils"

	"github.com/gin-gonic/gin"
)

const testLinkID = "abcdefab-1234-4abc-8def-0123456789ab"

type deviceLinkServiceStub struct {
	mu sync.Mutex

	createReq    request.CreateDeviceLinkRequest
	createDevice dto.SessionDevice
	createErr    error

	statusToken string
	statusWait  int
	statusErr   error
	statusBlock chan struct{} // when set, Status waits for it to close

	scanUser uint
	scanErr  error

	approveUser    uint
	approveSession string
	approveReq     request.ApproveDeviceLinkRequest
	approveCalls   int
	approveErr     error

	rejectErr error

	consumeToken string
	consumeErr   error
}

func (s *deviceLinkServiceStub) Create(ctx context.Context, req request.CreateDeviceLinkRequest, device dto.SessionDevice) (dto.DeviceLinkCreatedDto, error) {
	s.createReq, s.createDevice = req, device
	return dto.DeviceLinkCreatedDto{LinkID: testLinkID, PollToken: "poll-token", TTLSeconds: 120}, s.createErr
}

func (s *deviceLinkServiceStub) Status(ctx context.Context, linkID, token string, wait int) (dto.DeviceLinkStatusDto, error) {
	s.mu.Lock()
	s.statusToken, s.statusWait = token, wait
	block := s.statusBlock
	s.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return dto.DeviceLinkStatusDto{}, ctx.Err()
		}
	}
	return dto.DeviceLinkStatusDto{Status: models.DeviceLinkPending}, s.statusErr
}

func (s *deviceLinkServiceStub) Scan(ctx context.Context, linkID string, userID uint) (dto.DeviceLinkScanDto, error) {
	s.scanUser = userID
	return dto.DeviceLinkScanDto{LinkID: linkID, DeviceName: "Chrome di Windows"}, s.scanErr
}

func (s *deviceLinkServiceStub) Approve(ctx context.Context, linkID string, userID uint, sessionID string, req request.ApproveDeviceLinkRequest) error {
	s.approveCalls++
	s.approveUser, s.approveSession, s.approveReq = userID, sessionID, req
	return s.approveErr
}

func (s *deviceLinkServiceStub) Reject(ctx context.Context, linkID string, userID uint) error {
	return s.rejectErr
}

func (s *deviceLinkServiceStub) Consume(ctx context.Context, linkID, token string, device dto.SessionDevice) (dto.DeviceLinkConsumed, error) {
	s.consumeToken = token
	if s.consumeErr != nil {
		return dto.DeviceLinkConsumed{}, s.consumeErr
	}
	return dto.DeviceLinkConsumed{
		Session:                 dto.SessionRef{ID: "linked-session", Kind: models.SessionKindLinked},
		User:                    dto.DeviceLinkUserDto{ID: 42, Username: "jane"},
		Email:                   "jane@example.com",
		PhoneEphemeralPublicKey: "EPHEMERAL",
		Ciphertext:              "CIPHERTEXT",
		IV:                      "IV",
	}, nil
}

type linkRouter struct {
	router   *gin.Engine
	links    *deviceLinkServiceStub
	jwt      *jwtStub
	sessions *sessionServiceStub
}

func newLinkRouter(claims *models.JwtClaims) *linkRouter {
	gin.SetMode(gin.TestMode)
	r := &linkRouter{
		router:   gin.New(),
		links:    &deviceLinkServiceStub{},
		jwt:      &jwtStub{claims: claims},
		sessions: &sessionServiceStub{},
	}
	routes.DeviceLinkRoutes(r.router, r.jwt, controllers.NewDeviceLinkController(r.links, r.jwt, r.sessions))
	return r
}

func (r *linkRouter) do(method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "203.0.113.7:4000"
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	recorder := httptest.NewRecorder()
	r.router.ServeHTTP(recorder, req)
	return recorder
}

func primaryClaims() *models.JwtClaims {
	return &models.JwtClaims{UserId: 42, TokenType: models.TokenTypeAccess, SessionId: "11111111-1111-1111-1111-111111111111", SessionKind: models.SessionKindPrimary}
}

func messageOf(t *testing.T, recorder *httptest.ResponseRecorder) string {
	t.Helper()
	var response utils.Response
	_ = json.Unmarshal(recorder.Body.Bytes(), &response)
	return response.Message
}

var bearer = map[string]string{"Authorization": "Bearer token"}

func TestDeviceLinkCreateIsPublic(t *testing.T) {
	r := newLinkRouter(nil)
	recorder := r.do(http.MethodPost, "/api/v1/device-links", `{"device_name":"Chrome di Windows","platform":"web"}`, map[string]string{"User-Agent": chromeWindowsUA})

	if recorder.Code != http.StatusCreated {
		t.Fatalf("status = %d: %s", recorder.Code, recorder.Body.String())
	}
	data := responseData(t, recorder)
	if data["link_id"] != testLinkID || data["poll_token"] != "poll-token" || data["ttl_seconds"] != float64(120) {
		t.Errorf("data = %#v", data)
	}
	if r.links.createReq.DeviceName != "Chrome di Windows" || r.links.createDevice.UserAgent != chromeWindowsUA || r.links.createDevice.IP != "203.0.113.7" {
		t.Errorf("create got %#v / %#v", r.links.createReq, r.links.createDevice)
	}
	if r.jwt.validateCall != 0 {
		t.Error("creating a link must not need a token")
	}
}

func TestDeviceLinkCreateAcceptsEmptyBody(t *testing.T) {
	r := newLinkRouter(nil)
	if recorder := r.do(http.MethodPost, "/api/v1/device-links", "", nil); recorder.Code != http.StatusCreated {
		t.Fatalf("status = %d: %s", recorder.Code, recorder.Body.String())
	}
}

func TestDeviceLinkCreateLimits(t *testing.T) {
	r := newLinkRouter(nil)
	big := `{"device_name":"` + strings.Repeat("x", 5000) + `"}`
	if recorder := r.do(http.MethodPost, "/api/v1/device-links", big, nil); recorder.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body: %d %s", recorder.Code, recorder.Body.String())
	}

	r = newLinkRouter(nil)
	for i := 0; i < 10; i++ {
		if recorder := r.do(http.MethodPost, "/api/v1/device-links", "{}", nil); recorder.Code != http.StatusCreated {
			t.Fatalf("request %d: %d", i, recorder.Code)
		}
	}
	recorder := r.do(http.MethodPost, "/api/v1/device-links", "{}", nil)
	if recorder.Code != http.StatusTooManyRequests || recorder.Header().Get("Retry-After") == "" {
		t.Errorf("11th link from one IP: %d, Retry-After %q", recorder.Code, recorder.Header().Get("Retry-After"))
	}

	r = newLinkRouter(nil)
	r.links.createErr = constant.ErrInvalidDevicePlatform
	if recorder := r.do(http.MethodPost, "/api/v1/device-links", `{"platform":"android"}`, nil); recorder.Code != http.StatusBadRequest {
		t.Errorf("non-web platform: %d", recorder.Code)
	}
}

func TestDeviceLinkStatus(t *testing.T) {
	r := newLinkRouter(nil)
	recorder := r.do(http.MethodGet, "/api/v1/device-links/"+strings.ToUpper(testLinkID)+"/status", "", map[string]string{"X-Link-Token": "poll-token"})
	if recorder.Code != http.StatusOK || responseData(t, recorder)["status"] != "pending" {
		t.Fatalf("status: %d %s", recorder.Code, recorder.Body.String())
	}
	if r.links.statusToken != "poll-token" || r.links.statusWait != 0 {
		t.Errorf("service got token %q wait %d", r.links.statusToken, r.links.statusWait)
	}

	if recorder := r.do(http.MethodGet, "/api/v1/device-links/not-a-uuid/status", "", nil); recorder.Code != http.StatusNotFound {
		t.Errorf("malformed id: %d", recorder.Code)
	}
	for _, wait := range []string{"abc", "-1", "2.5"} {
		if recorder := r.do(http.MethodGet, "/api/v1/device-links/"+testLinkID+"/status?wait="+wait, "", nil); recorder.Code != http.StatusBadRequest {
			t.Errorf("wait=%s: %d", wait, recorder.Code)
		}
	}
	r.links.statusErr = constant.ErrDeviceLinkNotFound
	other := "abcdefab-1234-4abc-8def-0123456789ac"
	if recorder := r.do(http.MethodGet, "/api/v1/device-links/"+other+"/status", "", nil); recorder.Code != http.StatusNotFound || messageOf(t, recorder) != "device link not found" {
		t.Errorf("unknown link: %d %s", recorder.Code, recorder.Body.String())
	}
}

func TestDeviceLinkStatusShortPollLimitedPerLink(t *testing.T) {
	r := newLinkRouter(nil)
	path := "/api/v1/device-links/" + testLinkID + "/status"
	if recorder := r.do(http.MethodGet, path, "", nil); recorder.Code != http.StatusOK {
		t.Fatalf("first: %d", recorder.Code)
	}
	recorder := r.do(http.MethodGet, path, "", nil)
	if recorder.Code != http.StatusTooManyRequests || recorder.Header().Get("Retry-After") != "1" {
		t.Fatalf("second within a second: %d, Retry-After %q", recorder.Code, recorder.Header().Get("Retry-After"))
	}
	time.Sleep(1100 * time.Millisecond)
	if recorder := r.do(http.MethodGet, path, "", nil); recorder.Code != http.StatusOK {
		t.Errorf("after a second: %d", recorder.Code)
	}
}

func TestDeviceLinkStatusOneLongPollPerLink(t *testing.T) {
	r := newLinkRouter(nil)
	r.links.statusBlock = make(chan struct{})
	path := "/api/v1/device-links/" + testLinkID + "/status?wait=25"

	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- r.do(http.MethodGet, path, "", nil) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		r.links.mu.Lock()
		started := r.links.statusWait == 25
		r.links.mu.Unlock()
		if started {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("first long-poll did not start")
		}
		time.Sleep(5 * time.Millisecond)
	}

	if recorder := r.do(http.MethodGet, path, "", nil); recorder.Code != http.StatusTooManyRequests {
		t.Errorf("second concurrent long-poll: %d", recorder.Code)
	}
	close(r.links.statusBlock)
	if recorder := <-first; recorder.Code != http.StatusOK {
		t.Fatalf("first long-poll: %d", recorder.Code)
	}
	r.links.statusBlock = nil
	if recorder := r.do(http.MethodGet, path, "", nil); recorder.Code != http.StatusOK {
		t.Errorf("long-poll after the first ended: %d", recorder.Code)
	}
}

func TestDeviceLinkConsumeIssuesLinkedSessionTokens(t *testing.T) {
	r := newLinkRouter(nil)
	recorder := r.do(http.MethodPost, "/api/v1/device-links/"+testLinkID+"/consume", "", map[string]string{"X-Link-Token": "poll-token"})

	if recorder.Code != http.StatusOK {
		t.Fatalf("consume: %d %s", recorder.Code, recorder.Body.String())
	}
	data := responseData(t, recorder)
	user, _ := data["user"].(map[string]interface{})
	if data["token"] != "signed-token" || data["refresh_token"] != "refresh-token" || data["session_id"] != "linked-session" ||
		user["id"] != float64(42) || user["username"] != "jane" ||
		data["phone_ephemeral_public_key"] != "EPHEMERAL" || data["ciphertext"] != "CIPHERTEXT" || data["iv"] != "IV" {
		t.Errorf("data = %#v", data)
	}
	if _, leaked := data["email"]; leaked {
		t.Error("email must not be in the consume response")
	}
	if r.links.consumeToken != "poll-token" {
		t.Errorf("token = %q", r.links.consumeToken)
	}
	for _, subject := range r.jwt.subjects {
		if subject.SessionID != "linked-session" || subject.SessionKind != models.SessionKindLinked || subject.UserID != 42 || subject.Email != "jane@example.com" {
			t.Errorf("subject = %#v", subject)
		}
	}
}

func TestDeviceLinkConsumeRevokesSessionWhenTokensFail(t *testing.T) {
	r := newLinkRouter(nil)
	r.jwt.err = errors.New("signing failed")
	recorder := r.do(http.MethodPost, "/api/v1/device-links/"+testLinkID+"/consume", "", map[string]string{"X-Link-Token": "poll-token"})

	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("consume: %d", recorder.Code)
	}
	if bytes.Contains(recorder.Body.Bytes(), []byte("CIPHERTEXT")) {
		t.Error("the bundle must not be returned without tokens")
	}
	if r.sessions.revokeCalls != 1 || r.sessions.revokeSessionID != "linked-session" || r.sessions.revokeReason != models.SessionRevokedExpired {
		t.Errorf("orphan session not revoked: %#v", r.sessions)
	}
}

func TestDeviceLinkErrorMapping(t *testing.T) {
	tests := []struct {
		err  error
		code int
	}{
		{constant.ErrDeviceLinkNotFound, http.StatusNotFound},
		{constant.ErrDeviceLinkExpired, http.StatusGone},
		{constant.ErrDeviceLinkNotApproved, http.StatusConflict},
		{constant.ErrDeviceLinkConsumed, http.StatusConflict},
		{constant.ErrDeviceLinkUnavailable, http.StatusConflict},
		{constant.ErrDeviceLinkOtherAccount, http.StatusConflict},
		{constant.ErrIdentityMismatch, http.StatusConflict},
		{constant.ErrLinkedDeviceLimit, http.StatusConflict},
		{constant.ErrInvalidIV, http.StatusBadRequest},
		{constant.ErrInvalidCiphertext, http.StatusBadRequest},
		{constant.ErrInvalidPublicKey, http.StatusBadRequest},
		{constant.ErrPayloadTooLarge, http.StatusRequestEntityTooLarge},
		{errors.New("connection refused"), http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(tt.err.Error(), func(t *testing.T) {
			r := newLinkRouter(nil)
			r.links.consumeErr = tt.err
			recorder := r.do(http.MethodPost, "/api/v1/device-links/"+testLinkID+"/consume", "", nil)
			if recorder.Code != tt.code {
				t.Fatalf("status = %d, want %d", recorder.Code, tt.code)
			}
			if tt.code == http.StatusInternalServerError {
				if messageOf(t, recorder) != "internal server error" {
					t.Errorf("internal error leaked: %s", recorder.Body.String())
				}
			} else if messageOf(t, recorder) != tt.err.Error() {
				t.Errorf("message = %q, want %q", messageOf(t, recorder), tt.err.Error())
			}
		})
	}
}

func TestDeviceLinkPhoneEndpointsNeedPrimarySession(t *testing.T) {
	for _, action := range []string{"scan", "approve", "reject"} {
		path := "/api/v1/device-links/" + testLinkID + "/" + action
		t.Run(action, func(t *testing.T) {
			if recorder := newLinkRouter(nil).do(http.MethodPost, path, "{}", nil); recorder.Code != http.StatusUnauthorized {
				t.Errorf("without token: %d", recorder.Code)
			}
			linked := &models.JwtClaims{UserId: 42, TokenType: models.TokenTypeAccess, SessionKind: models.SessionKindLinked}
			recorder := newLinkRouter(linked).do(http.MethodPost, path, "{}", bearer)
			if recorder.Code != http.StatusForbidden || messageOf(t, recorder) != "only primary device can link devices" {
				t.Errorf("linked session: %d %s", recorder.Code, recorder.Body.String())
			}
		})
	}
}

func TestDeviceLinkScanAndReject(t *testing.T) {
	r := newLinkRouter(primaryClaims())
	recorder := r.do(http.MethodPost, "/api/v1/device-links/"+testLinkID+"/scan", "", bearer)
	if recorder.Code != http.StatusOK || responseData(t, recorder)["device_name"] != "Chrome di Windows" || r.links.scanUser != 42 {
		t.Fatalf("scan: %d %s", recorder.Code, recorder.Body.String())
	}
	recorder = r.do(http.MethodPost, "/api/v1/device-links/"+testLinkID+"/reject", "", bearer)
	if recorder.Code != http.StatusOK || responseData(t, recorder)["status"] != "rejected" {
		t.Fatalf("reject: %d %s", recorder.Code, recorder.Body.String())
	}
}

func TestDeviceLinkApprove(t *testing.T) {
	r := newLinkRouter(primaryClaims())
	body := `{"identity_public_key":"ID","phone_ephemeral_public_key":"EPH","ciphertext":"CT","iv":"IV"}`
	recorder := r.do(http.MethodPost, "/api/v1/device-links/"+testLinkID+"/approve", body, bearer)
	if recorder.Code != http.StatusOK || responseData(t, recorder)["status"] != "approved" {
		t.Fatalf("approve: %d %s", recorder.Code, recorder.Body.String())
	}
	if r.links.approveUser != 42 || r.links.approveSession != "11111111-1111-1111-1111-111111111111" ||
		r.links.approveReq != (request.ApproveDeviceLinkRequest{IdentityPublicKey: "ID", PhoneEphemeralPublicKey: "EPH", Ciphertext: "CT", IV: "IV"}) {
		t.Errorf("approve got %#v", r.links)
	}

	if recorder := r.do(http.MethodPost, "/api/v1/device-links/"+testLinkID+"/approve", `{"iv":"IV"}`, bearer); recorder.Code != http.StatusBadRequest {
		t.Errorf("missing fields: %d", recorder.Code)
	}
	big := `{"identity_public_key":"ID","phone_ephemeral_public_key":"EPH","iv":"IV","ciphertext":"` + strings.Repeat("A", 90*1024) + `"}`
	calls := r.links.approveCalls
	if recorder := r.do(http.MethodPost, "/api/v1/device-links/"+testLinkID+"/approve", big, bearer); recorder.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body: %d", recorder.Code)
	}
	if r.links.approveCalls != calls {
		t.Error("an oversized body must not reach the service")
	}
}

func TestDeviceLinkPhoneEndpointsRateLimitedPerUser(t *testing.T) {
	r := newLinkRouter(primaryClaims())
	path := "/api/v1/device-links/" + testLinkID + "/scan"
	for i := 0; i < 20; i++ {
		if recorder := r.do(http.MethodPost, path, "", bearer); recorder.Code != http.StatusOK {
			t.Fatalf("request %d: %d", i, recorder.Code)
		}
	}
	if recorder := r.do(http.MethodPost, path, "", bearer); recorder.Code != http.StatusTooManyRequests {
		t.Errorf("21st phone request: %d", recorder.Code)
	}
}

func TestIsDeviceLinkLongPoll(t *testing.T) {
	gin.SetMode(gin.TestMode)
	got := map[string]bool{}
	router := gin.New()
	router.Use(func(c *gin.Context) {
		got[c.Request.URL.RequestURI()] = routes.IsDeviceLinkLongPoll(c)
		c.AbortWithStatus(http.StatusNoContent)
	})
	router.GET(routes.DeviceLinkStatusRoute, func(*gin.Context) {})
	router.POST("/api/v1/device-links/:link_id/consume", func(*gin.Context) {})

	want := map[string]bool{
		"/api/v1/device-links/" + testLinkID + "/status?wait=25":  true,
		"/api/v1/device-links/" + testLinkID + "/status?wait=1":   true,
		"/api/v1/device-links/" + testLinkID + "/status?wait=0":   false,
		"/api/v1/device-links/" + testLinkID + "/status":          false,
		"/api/v1/device-links/" + testLinkID + "/status?wait=x":   false,
		"/api/v1/device-links/" + testLinkID + "/consume?wait=25": false,
	}
	for uri := range want {
		method := http.MethodGet
		if strings.Contains(uri, "/consume") {
			method = http.MethodPost
		}
		router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(method, uri, nil))
	}
	for uri, expected := range want {
		if got[uri] != expected {
			t.Errorf("%s: long-poll = %v, want %v", uri, got[uri], expected)
		}
	}
}
