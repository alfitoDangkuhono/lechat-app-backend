package controllers_test

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"lechat-backend/internal/database/models"

	"github.com/golang-jwt/jwt/v5"
)

func logoutClaims(sessionID, kind string) *models.JwtClaims {
	return &models.JwtClaims{
		UserId:      42,
		TokenType:   models.TokenTypeAccess,
		SessionId:   sessionID,
		SessionKind: kind,
		RegisteredClaims: jwt.RegisteredClaims{
			ID:        "access-id",
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute)),
		},
	}
}

const logoutSessionID = "77777777-7777-7777-7777-777777777777"

func TestLogoutRevokesOwnSession(t *testing.T) {
	jwtService := &jwtStub{claims: logoutClaims(logoutSessionID, models.SessionKindPrimary)}
	sessions := &sessionServiceStub{revokeResult: []models.UserSession{{ID: logoutSessionID}}}

	recorder := authRequest(http.MethodDelete, "/api/v1/sessions", "", "Bearer token", "", &authenticationStub{}, jwtService, sessions)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d: %s", http.StatusOK, recorder.Code, recorder.Body.String())
	}
	if sessions.revokeCalls != 1 || sessions.revokeUserID != 42 || sessions.revokeSessionID != logoutSessionID ||
		sessions.revokeIncludeLinked || sessions.revokeReason != models.SessionRevokedLogout {
		t.Errorf("unexpected revoke: %#v", sessions)
	}
	data := responseData(t, recorder)
	if data["logged_out"] != true || data["revoked_sessions"] != float64(1) {
		t.Errorf("response = %#v", data)
	}
	if jwtService.revokeCalls != 0 {
		t.Errorf("a session token is ended by its session, not its jti; got %d jti revokes", jwtService.revokeCalls)
	}
}

func TestLogoutPrimaryWithIncludeLinkedRevokesLinkedSessions(t *testing.T) {
	for _, value := range []string{"true", "1"} {
		t.Run(value, func(t *testing.T) {
			jwtService := &jwtStub{claims: logoutClaims(logoutSessionID, models.SessionKindPrimary)}
			sessions := &sessionServiceStub{revokeResult: []models.UserSession{{ID: logoutSessionID}, {ID: "x"}, {ID: "y"}}}

			recorder := authRequest(http.MethodDelete, "/api/v1/sessions?include_linked="+value, "", "Bearer token", "", &authenticationStub{}, jwtService, sessions)

			if recorder.Code != http.StatusOK {
				t.Fatalf("expected status %d, got %d: %s", http.StatusOK, recorder.Code, recorder.Body.String())
			}
			if !sessions.revokeIncludeLinked || sessions.revokeSessionID != logoutSessionID {
				t.Errorf("unexpected revoke: %#v", sessions)
			}
			if data := responseData(t, recorder); data["revoked_sessions"] != float64(3) {
				t.Errorf("revoked_sessions = %v", data["revoked_sessions"])
			}
		})
	}
}

func TestLogoutIncludeLinkedFalseKeepsLinkedSessions(t *testing.T) {
	jwtService := &jwtStub{claims: logoutClaims(logoutSessionID, models.SessionKindPrimary)}
	sessions := &sessionServiceStub{}

	recorder := authRequest(http.MethodDelete, "/api/v1/sessions?include_linked=false", "", "Bearer token", "", &authenticationStub{}, jwtService, sessions)

	if recorder.Code != http.StatusOK || sessions.revokeIncludeLinked {
		t.Fatalf("status %d, includeLinked %v", recorder.Code, sessions.revokeIncludeLinked)
	}
}

func TestLogoutLinkedSessionCannotSignOutOtherDevices(t *testing.T) {
	jwtService := &jwtStub{claims: logoutClaims(logoutSessionID, models.SessionKindLinked)}
	sessions := &sessionServiceStub{}

	recorder := authRequest(http.MethodDelete, "/api/v1/sessions?include_linked=true", "", "Bearer token", "", &authenticationStub{}, jwtService, sessions)

	if recorder.Code != http.StatusForbidden {
		t.Fatalf("expected status %d, got %d: %s", http.StatusForbidden, recorder.Code, recorder.Body.String())
	}
	if sessions.revokeCalls != 0 || jwtService.revokeCalls != 0 {
		t.Errorf("nothing may be revoked: sessions=%d jti=%d", sessions.revokeCalls, jwtService.revokeCalls)
	}
}

func TestLogoutLinkedSessionRevokesOnlyItself(t *testing.T) {
	jwtService := &jwtStub{claims: logoutClaims(logoutSessionID, models.SessionKindLinked)}
	sessions := &sessionServiceStub{revokeResult: []models.UserSession{{ID: logoutSessionID}}}

	recorder := authRequest(http.MethodDelete, "/api/v1/sessions", "", "Bearer token", "", &authenticationStub{}, jwtService, sessions)

	if recorder.Code != http.StatusOK || sessions.revokeSessionID != logoutSessionID || sessions.revokeIncludeLinked {
		t.Fatalf("status %d, revoke %#v", recorder.Code, sessions)
	}
}

func TestLogoutRejectsInvalidIncludeLinked(t *testing.T) {
	jwtService := &jwtStub{claims: logoutClaims(logoutSessionID, models.SessionKindPrimary)}
	sessions := &sessionServiceStub{}

	recorder := authRequest(http.MethodDelete, "/api/v1/sessions?include_linked=semua", "", "Bearer token", "", &authenticationStub{}, jwtService, sessions)

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("expected status %d, got %d: %s", http.StatusBadRequest, recorder.Code, recorder.Body.String())
	}
	if sessions.revokeCalls != 0 {
		t.Errorf("nothing may be revoked for an invalid request")
	}
}

func TestLogoutReturnsErrorWhenSessionRevokeFails(t *testing.T) {
	jwtService := &jwtStub{claims: logoutClaims(logoutSessionID, models.SessionKindPrimary)}
	sessions := &sessionServiceStub{revokeErr: errors.New("database unavailable")}

	recorder := authRequest(http.MethodDelete, "/api/v1/sessions", "", "Bearer token", "", &authenticationStub{}, jwtService, sessions)

	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("expected status %d, got %d: %s", http.StatusInternalServerError, recorder.Code, recorder.Body.String())
	}
}

func TestLogoutLegacyTokenRevokesJTIOnly(t *testing.T) {
	jwtService := &jwtStub{claims: logoutClaims("", "")}
	sessions := &sessionServiceStub{}

	recorder := authRequest(http.MethodDelete, "/api/v1/sessions", "", "Bearer token", "", &authenticationStub{}, jwtService, sessions)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d: %s", http.StatusOK, recorder.Code, recorder.Body.String())
	}
	if jwtService.revokeCalls != 1 || jwtService.revokedID != "access-id" {
		t.Errorf("legacy token must have its jti revoked: %#v", jwtService)
	}
	if sessions.revokeCalls != 0 {
		t.Errorf("legacy token has no session to revoke, got %d calls", sessions.revokeCalls)
	}
}

func TestLogoutLegacyTokenWithIncludeLinkedRevokesLinkedSessions(t *testing.T) {
	jwtService := &jwtStub{claims: logoutClaims("", "")}
	sessions := &sessionServiceStub{revokeResult: []models.UserSession{{ID: "x"}}}

	recorder := authRequest(http.MethodDelete, "/api/v1/sessions?include_linked=true", "", "Bearer token", "", &authenticationStub{}, jwtService, sessions)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d: %s", http.StatusOK, recorder.Code, recorder.Body.String())
	}
	if sessions.revokeCalls != 1 || sessions.revokeSessionID != "" || !sessions.revokeIncludeLinked {
		t.Errorf("unexpected revoke: %#v", sessions)
	}
	if jwtService.revokeCalls != 1 {
		t.Errorf("legacy jti must still be revoked")
	}
}
