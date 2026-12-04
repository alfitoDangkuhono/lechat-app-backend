package controllers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"lechat-backend/config"
	"lechat-backend/internal/api/controllers"
	"lechat-backend/internal/api/middleware"
	"lechat-backend/internal/api/routes"
	"lechat-backend/internal/constant"
	"lechat-backend/internal/database/dto"
	"lechat-backend/internal/database/models"
	"lechat-backend/internal/interfaces"
	"lechat-backend/internal/services"
	"lechat-backend/utils"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
)

const chromeWindowsUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

func authRequest(method, path, body, authorization, userAgent string, auth *authenticationStub, jwtService *jwtStub, sessions *sessionServiceStub) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	routes.Routes(router, controllers.NewAuthenticationController(auth, jwtService, sessions), jwtService)

	var reader *bytes.Buffer
	if body != "" {
		reader = bytes.NewBufferString(body)
	} else {
		reader = &bytes.Buffer{}
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "203.0.113.7:51234"
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	if userAgent != "" {
		req.Header.Set("User-Agent", userAgent)
	}
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)
	return recorder
}

func responseData(t *testing.T, recorder *httptest.ResponseRecorder) map[string]interface{} {
	t.Helper()
	var response utils.Response
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	data, ok := response.Data.(map[string]interface{})
	if !ok {
		t.Fatalf("expected response data object, got %s", recorder.Body.String())
	}
	return data
}

func TestLoginStartsPrimarySessionAndSignsItIntoTokens(t *testing.T) {
	auth := &authenticationStub{login: dto.LoginDto{Id: 42, Username: "jane", Email: "jane@example.com"}}
	jwtService := &jwtStub{}
	sessions := &sessionServiceStub{session: models.UserSession{ID: "11111111-1111-1111-1111-111111111111"}}

	recorder := authRequest(http.MethodPost, "/api/v1/sessions",
		`{"email":"jane@example.com","password":"secret1","device_name":"Xiaomi 13","platform":"android"}`,
		"", "Dart/3.5 (dart:io)", auth, jwtService, sessions)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d: %s", http.StatusOK, recorder.Code, recorder.Body.String())
	}
	if data := responseData(t, recorder); data["session_id"] != "11111111-1111-1111-1111-111111111111" {
		t.Errorf("session_id = %v", data["session_id"])
	}
	if sessions.calls != 1 || sessions.userID != 42 || sessions.kind != models.SessionKindPrimary {
		t.Fatalf("unexpected session start: %#v", sessions)
	}
	want := dto.SessionDevice{Name: "Xiaomi 13", Platform: "android", UserAgent: "Dart/3.5 (dart:io)", IP: "203.0.113.7"}
	if sessions.device != want {
		t.Errorf("device = %#v, want %#v", sessions.device, want)
	}
	if len(jwtService.subjects) != 2 {
		t.Fatalf("expected access and refresh token, got %d", len(jwtService.subjects))
	}
	for _, subject := range jwtService.subjects {
		if subject.SessionID != "11111111-1111-1111-1111-111111111111" || subject.SessionKind != models.SessionKindPrimary || subject.UserID != 42 {
			t.Errorf("token subject = %#v", subject)
		}
	}
}

func TestLoginWithoutDeviceFieldsPassesUserAgent(t *testing.T) {
	auth := &authenticationStub{login: dto.LoginDto{Id: 42}}
	sessions := &sessionServiceStub{}

	recorder := authRequest(http.MethodPost, "/api/v1/sessions",
		`{"email":"jane@example.com","password":"secret1"}`, "", chromeWindowsUA, auth, &jwtStub{}, sessions)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d: %s", http.StatusOK, recorder.Code, recorder.Body.String())
	}
	if sessions.device.Name != "" || sessions.device.Platform != "" || sessions.device.UserAgent != chromeWindowsUA {
		t.Errorf("device = %#v", sessions.device)
	}
}

func TestLoginFailsWithoutTokensWhenSessionCannotStart(t *testing.T) {
	auth := &authenticationStub{login: dto.LoginDto{Id: 42}}
	jwtService := &jwtStub{}
	sessions := &sessionServiceStub{err: errors.New("database unavailable")}

	recorder := authRequest(http.MethodPost, "/api/v1/sessions",
		`{"email":"jane@example.com","password":"secret1"}`, "", "", auth, jwtService, sessions)

	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("expected status %d, got %d: %s", http.StatusInternalServerError, recorder.Code, recorder.Body.String())
	}
	if jwtService.calls != 0 {
		t.Errorf("no token may be issued without a session, got %d", jwtService.calls)
	}
	if bytes.Contains(recorder.Body.Bytes(), []byte("database unavailable")) {
		t.Errorf("internal error leaked: %s", recorder.Body.String())
	}
}

func TestLoginRejectsTooLongDeviceName(t *testing.T) {
	auth := &authenticationStub{}
	sessions := &sessionServiceStub{}
	body := `{"email":"jane@example.com","password":"secret1","device_name":"` + strings.Repeat("x", 121) + `"}`

	recorder := authRequest(http.MethodPost, "/api/v1/sessions", body, "", "", auth, &jwtStub{}, sessions)

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("expected status %d, got %d: %s", http.StatusBadRequest, recorder.Code, recorder.Body.String())
	}
	if auth.loginCalls != 0 || sessions.calls != 0 {
		t.Errorf("invalid request must stop before login: login=%d sessions=%d", auth.loginCalls, sessions.calls)
	}
}

func TestRegisterStartsPrimarySession(t *testing.T) {
	auth := &authenticationStub{user: models.Users{Id: 42, Username: "jane", Email: "jane@example.com"}}
	jwtService := &jwtStub{}
	sessions := &sessionServiceStub{}

	recorder := authRequest(http.MethodPost, "/api/v1/registers",
		`{"username":"jane","email":"jane@example.com","password":"secret1","phone":"08123456789","platform":"ios"}`,
		"", "", auth, jwtService, sessions)

	if recorder.Code != http.StatusCreated {
		t.Fatalf("expected status %d, got %d: %s", http.StatusCreated, recorder.Code, recorder.Body.String())
	}
	if data := responseData(t, recorder); data["session_id"] != "session-1" {
		t.Errorf("session_id = %v", data["session_id"])
	}
	if sessions.calls != 1 || sessions.userID != 42 || sessions.kind != models.SessionKindPrimary || sessions.device.Platform != "ios" {
		t.Errorf("unexpected session start: %#v", sessions)
	}
	if jwtService.subjects[0].SessionID != "session-1" || jwtService.subjects[1].SessionID != "session-1" {
		t.Errorf("tokens must carry the session: %#v", jwtService.subjects)
	}
}

func TestRegisterFailsWithoutTokensWhenSessionCannotStart(t *testing.T) {
	auth := &authenticationStub{user: models.Users{Id: 42}}
	jwtService := &jwtStub{}
	sessions := &sessionServiceStub{err: errors.New("database unavailable")}

	recorder := authRequest(http.MethodPost, "/api/v1/registers",
		`{"username":"jane","email":"jane@example.com","password":"secret1","phone":"08123456789"}`,
		"", "", auth, jwtService, sessions)

	if recorder.Code != http.StatusInternalServerError || jwtService.calls != 0 {
		t.Fatalf("expected 500 without tokens, got %d with %d tokens", recorder.Code, jwtService.calls)
	}
}

func refreshClaims(sessionID, kind string) *models.JwtClaims {
	return &models.JwtClaims{
		UserId:      42,
		Username:    "jane",
		Email:       "jane@example.com",
		TokenType:   models.TokenTypeRefresh,
		SessionId:   sessionID,
		SessionKind: kind,
		RegisteredClaims: jwt.RegisteredClaims{
			ID:        "refresh-id",
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
	}
}

func TestRefreshKeepsSessionOfToken(t *testing.T) {
	jwtService := &jwtStub{claims: refreshClaims("22222222-2222-2222-2222-222222222222", models.SessionKindLinked)}
	sessions := &sessionServiceStub{}

	recorder := authRequest(http.MethodPost, "/api/v1/sessions/refresh", "", "Bearer old-refresh", "", &authenticationStub{}, jwtService, sessions)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d: %s", http.StatusOK, recorder.Code, recorder.Body.String())
	}
	if sessions.calls != 0 {
		t.Errorf("refresh of a session token must not start a session, got %d", sessions.calls)
	}
	for _, subject := range jwtService.subjects {
		if subject.SessionID != "22222222-2222-2222-2222-222222222222" || subject.SessionKind != models.SessionKindLinked {
			t.Errorf("token subject = %#v", subject)
		}
	}
	if data := responseData(t, recorder); data["session_id"] != "22222222-2222-2222-2222-222222222222" {
		t.Errorf("session_id = %v", data["session_id"])
	}
	if jwtService.revokeCalls != 1 || jwtService.revokedID != "refresh-id" {
		t.Errorf("old refresh token must be rotated out: %#v", jwtService)
	}
}

func TestRefreshOfLegacyTokenStartsPrimarySession(t *testing.T) {
	jwtService := &jwtStub{claims: refreshClaims("", "")}
	sessions := &sessionServiceStub{session: models.UserSession{ID: "33333333-3333-3333-3333-333333333333"}}

	recorder := authRequest(http.MethodPost, "/api/v1/sessions/refresh", "", "Bearer legacy-refresh", "Dart/3.5 (dart:io)", &authenticationStub{}, jwtService, sessions)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d: %s", http.StatusOK, recorder.Code, recorder.Body.String())
	}
	if sessions.calls != 1 || sessions.userID != 42 || sessions.kind != models.SessionKindPrimary || sessions.device.UserAgent != "Dart/3.5 (dart:io)" {
		t.Fatalf("unexpected session start: %#v", sessions)
	}
	for _, subject := range jwtService.subjects {
		if subject.SessionID != "33333333-3333-3333-3333-333333333333" || subject.SessionKind != models.SessionKindPrimary {
			t.Errorf("token subject = %#v", subject)
		}
	}
}

func TestRefreshOfLegacyTokenKeepsOldTokenWhenSessionCannotStart(t *testing.T) {
	jwtService := &jwtStub{claims: refreshClaims("", "")}
	sessions := &sessionServiceStub{err: errors.New("database unavailable")}

	recorder := authRequest(http.MethodPost, "/api/v1/sessions/refresh", "", "Bearer legacy-refresh", "", &authenticationStub{}, jwtService, sessions)

	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("expected status %d, got %d: %s", http.StatusInternalServerError, recorder.Code, recorder.Body.String())
	}
	if jwtService.calls != 0 || jwtService.revokeCalls != 0 {
		t.Errorf("failed refresh must neither issue nor revoke tokens: %#v", jwtService)
	}
}

func TestJWTServiceSignsSessionAndUsesLinkedRefreshLifetime(t *testing.T) {
	security := config.LoadConfig().SECURITY_CONFIG
	jwtService := services.NewJwtService(&tokenRevocationStoreStub{revoked: make(map[string]bool)}, &sessionValidatorStub{active: true})

	tests := []struct {
		name     string
		kind     string
		refresh  bool
		lifetime time.Duration
	}{
		{"primary access", models.SessionKindPrimary, false, time.Second * security.ExpireToken},
		{"linked access", models.SessionKindLinked, false, time.Second * security.ExpireToken},
		{"primary refresh", models.SessionKindPrimary, true, time.Hour * security.ExpireRefreshToken},
		{"linked refresh", models.SessionKindLinked, true, time.Hour * security.ExpireRefreshTokenLinked},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			token, err := jwtService.GenerateToken(models.TokenSubject{
				UserID: 42, Username: "jane", Email: "jane@example.com",
				SessionID: "44444444-4444-4444-4444-444444444444", SessionKind: tt.kind,
			}, tt.refresh)
			if err != nil {
				t.Fatalf("generate token: %v", err)
			}
			claims, err := jwtService.ValidateToken(context.Background(), token)
			if err != nil {
				t.Fatalf("validate token: %v", err)
			}
			if claims.SessionId != "44444444-4444-4444-4444-444444444444" || claims.SessionKind != tt.kind {
				t.Errorf("session claims = %q/%q", claims.SessionId, claims.SessionKind)
			}
			got := claims.ExpiresAt.Sub(claims.IssuedAt.Time)
			if got != tt.lifetime {
				t.Errorf("lifetime = %v, want %v", got, tt.lifetime)
			}
		})
	}
}

func TestLinkedRefreshLifetimeDefaultsToFourteenDays(t *testing.T) {
	t.Setenv("EXPIRE_REFRESH_TOKEN_LINKED", "")
	if got := time.Hour * config.LoadConfig().SECURITY_CONFIG.ExpireRefreshTokenLinked; got != 14*24*time.Hour {
		t.Errorf("linked refresh lifetime = %v, want 336h", got)
	}
}

func TestJwtClaimsKindTreatsLegacyTokenAsPrimary(t *testing.T) {
	if got := (&models.JwtClaims{}).Kind(); got != models.SessionKindPrimary {
		t.Errorf("Kind() = %q, want primary", got)
	}
	if got := (&models.JwtClaims{SessionKind: models.SessionKindLinked}).Kind(); got != models.SessionKindLinked {
		t.Errorf("Kind() = %q, want linked", got)
	}
}

func TestLinkedRefreshLifetimeReadsHoursFromEnv(t *testing.T) {
	t.Setenv("EXPIRE_REFRESH_TOKEN_LINKED", "48")
	if got := time.Hour * config.LoadConfig().SECURITY_CONFIG.ExpireRefreshTokenLinked; got != 48*time.Hour {
		t.Errorf("linked refresh lifetime = %v, want 48h", got)
	}
}

type sessionValidatorStub struct {
	active    bool
	err       error
	calls     int
	sessionID string
	userID    uint
	seen      []string
}

func (s *sessionValidatorStub) IsSessionActive(ctx context.Context, sessionID string, userID uint) (bool, error) {
	s.calls++
	s.sessionID = sessionID
	s.userID = userID
	return s.active, s.err
}

func (s *sessionValidatorStub) MarkSessionSeen(sessionID string) { s.seen = append(s.seen, sessionID) }

func (s *sessionValidatorStub) MarkSessionRevoked(sessionID string) {}

func signSessionToken(t *testing.T, jwtService interfaces.IJwtInterface, sessionID string) string {
	t.Helper()
	token, err := jwtService.GenerateToken(models.TokenSubject{
		UserID: 42, Username: "jane", Email: "jane@example.com",
		SessionID: sessionID, SessionKind: models.SessionKindPrimary,
	}, false)
	if err != nil {
		t.Fatalf("generate token: %v", err)
	}
	return token
}

func TestJWTServiceRejectsTokenOfRevokedSession(t *testing.T) {
	validator := &sessionValidatorStub{active: false}
	jwtService := services.NewJwtService(&tokenRevocationStoreStub{revoked: map[string]bool{}}, validator)
	token := signSessionToken(t, jwtService, "55555555-5555-5555-5555-555555555555")

	if _, err := jwtService.ValidateToken(context.Background(), token); !errors.Is(err, constant.ErrSessionRevoked) {
		t.Fatalf("err = %v, want ErrSessionRevoked", err)
	}
	if validator.sessionID != "55555555-5555-5555-5555-555555555555" || validator.userID != 42 {
		t.Errorf("validator asked about %q/%d", validator.sessionID, validator.userID)
	}
	if len(validator.seen) != 0 {
		t.Errorf("revoked session must not be marked seen: %v", validator.seen)
	}
}

func TestJWTServiceMarksActiveSessionSeen(t *testing.T) {
	validator := &sessionValidatorStub{active: true}
	jwtService := services.NewJwtService(&tokenRevocationStoreStub{revoked: map[string]bool{}}, validator)
	token := signSessionToken(t, jwtService, "55555555-5555-5555-5555-555555555555")

	if _, err := jwtService.ValidateToken(context.Background(), token); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if len(validator.seen) != 1 || validator.seen[0] != "55555555-5555-5555-5555-555555555555" {
		t.Errorf("seen = %v", validator.seen)
	}
}

func TestJWTServiceReportsSessionLookupFailureAsStoreError(t *testing.T) {
	validator := &sessionValidatorStub{err: errors.New("database unavailable")}
	jwtService := services.NewJwtService(&tokenRevocationStoreStub{revoked: map[string]bool{}}, validator)
	token := signSessionToken(t, jwtService, "55555555-5555-5555-5555-555555555555")

	if _, err := jwtService.ValidateToken(context.Background(), token); !errors.Is(err, constant.ErrTokenRevocationDB) {
		t.Fatalf("err = %v, want ErrTokenRevocationDB", err)
	}
}

func TestJWTServiceDoesNotCheckSessionOfLegacyToken(t *testing.T) {
	validator := &sessionValidatorStub{active: false}
	jwtService := services.NewJwtService(&tokenRevocationStoreStub{revoked: map[string]bool{}}, validator)
	token := signSessionToken(t, jwtService, "")

	if _, err := jwtService.ValidateToken(context.Background(), token); err != nil {
		t.Fatalf("legacy token must stay valid: %v", err)
	}
	if validator.calls != 0 {
		t.Errorf("legacy token must not query sessions, got %d", validator.calls)
	}
}

func TestRevokedSessionGetsDistinctUnauthorizedMessage(t *testing.T) {
	tests := []struct {
		name   string
		method string
		path   string
	}{
		{"access endpoint", http.MethodGet, "/api/v1/sessions/check-session"},
		{"refresh endpoint", http.MethodPost, "/api/v1/sessions/refresh"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jwtService := &jwtStub{validateErr: constant.ErrSessionRevoked}
			recorder := authRequest(tt.method, tt.path, "", "Bearer token", "", &authenticationStub{}, jwtService, &sessionServiceStub{})

			if recorder.Code != http.StatusUnauthorized {
				t.Fatalf("expected status %d, got %d: %s", http.StatusUnauthorized, recorder.Code, recorder.Body.String())
			}
			var response utils.Response
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if response.Message != "session revoked" {
				t.Errorf("message = %q, want %q", response.Message, "session revoked")
			}
			if jwtService.calls != 0 {
				t.Errorf("no token may be issued for a revoked session")
			}
		})
	}
}

func TestCheckSessionAndProfileReportSession(t *testing.T) {
	tests := []struct {
		name     string
		claims   *models.JwtClaims
		wantID   interface{}
		wantKind string
	}{
		{"linked session", &models.JwtClaims{UserId: 42, SessionId: "66666666-6666-6666-6666-666666666666", SessionKind: models.SessionKindLinked}, "66666666-6666-6666-6666-666666666666", "linked"},
		{"legacy token", &models.JwtClaims{UserId: 42}, nil, "primary"},
	}
	for _, tt := range tests {
		for _, path := range []string{"/api/v1/sessions/check-session", "/api/v1/profile"} {
			t.Run(tt.name+" "+path, func(t *testing.T) {
				auth := &authenticationStub{profile: dto.ProfileDto{Id: 42}}
				recorder := authRequest(http.MethodGet, path, "", "Bearer token", "", auth, &jwtStub{claims: tt.claims}, &sessionServiceStub{})
				if recorder.Code != http.StatusOK {
					t.Fatalf("expected status %d, got %d: %s", http.StatusOK, recorder.Code, recorder.Body.String())
				}
				session, ok := responseData(t, recorder)["session"].(map[string]interface{})
				if !ok {
					t.Fatalf("missing session: %s", recorder.Body.String())
				}
				if session["id"] != tt.wantID || session["kind"] != tt.wantKind {
					t.Errorf("session = %#v, want id=%v kind=%s", session, tt.wantID, tt.wantKind)
				}
				if _, present := session["id"]; !present {
					t.Errorf("id must be present (null for legacy tokens): %#v", session)
				}
			})
		}
	}
}

func TestRequirePrimarySession(t *testing.T) {
	forbidden := errors.New("only primary device can link devices")
	tests := []struct {
		name   string
		claims *models.JwtClaims
		want   int
	}{
		{"primary", &models.JwtClaims{UserId: 42, SessionKind: models.SessionKindPrimary}, http.StatusOK},
		{"legacy token", &models.JwtClaims{UserId: 42}, http.StatusOK},
		{"linked", &models.JwtClaims{UserId: 42, SessionKind: models.SessionKindLinked}, http.StatusForbidden},
		{"unknown kind", &models.JwtClaims{UserId: 42, SessionKind: "admin"}, http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			router := gin.New()
			reached := false
			router.POST("/guarded",
				middleware.Authentication(&jwtStub{claims: tt.claims}),
				middleware.RequirePrimarySession(forbidden),
				func(ctx *gin.Context) { reached = true; ctx.Status(http.StatusOK) })

			req := httptest.NewRequest(http.MethodPost, "/guarded", nil)
			req.Header.Set("Authorization", "Bearer token")
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, req)

			if recorder.Code != tt.want {
				t.Fatalf("status = %d, want %d: %s", recorder.Code, tt.want, recorder.Body.String())
			}
			if reached != (tt.want == http.StatusOK) {
				t.Errorf("handler reached = %v", reached)
			}
			if tt.want == http.StatusForbidden && !bytes.Contains(recorder.Body.Bytes(), []byte(forbidden.Error())) {
				t.Errorf("body = %s", recorder.Body.String())
			}
		})
	}
}

func TestRequirePrimarySessionWithoutAuthenticationIsUnauthorized(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/guarded", middleware.RequirePrimarySession(constant.ErrPrimaryOnly), func(ctx *gin.Context) { ctx.Status(http.StatusOK) })

	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/guarded", nil))
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", recorder.Code)
	}
}
