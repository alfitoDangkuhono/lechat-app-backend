package controllers_test

import (
	"net/http"
	"testing"

	"lechat-backend/internal/database/models"
)

const testPublicKey = `{"public_key":"BEXAMPLE"}`

func TestUpdatePublicKeyRefusesLinkedSession(t *testing.T) {
	auth := &authenticationStub{}
	jwt := &jwtStub{claims: &models.JwtClaims{UserId: 7, TokenType: models.TokenTypeAccess, SessionId: "linked-session", SessionKind: models.SessionKindLinked}}

	recorder := updatePublicKeyRequest(testPublicKey, auth, jwt, "Bearer token")

	if recorder.Code != http.StatusForbidden || messageOf(t, recorder) != "linked device cannot change identity key" {
		t.Fatalf("linked session: %d %s", recorder.Code, recorder.Body.String())
	}
	if auth.updatePublicKeyCalls != 0 {
		t.Error("a linked session must not reach the key update")
	}
}

func TestUpdatePublicKeyAllowsPrimaryAndLegacySessions(t *testing.T) {
	for name, kind := range map[string]string{"primary": models.SessionKindPrimary, "legacy token without kind": ""} {
		t.Run(name, func(t *testing.T) {
			auth := &authenticationStub{}
			jwt := &jwtStub{claims: &models.JwtClaims{UserId: 7, TokenType: models.TokenTypeAccess, SessionKind: kind}}
			recorder := updatePublicKeyRequest(testPublicKey, auth, jwt, "Bearer token")
			if recorder.Code != http.StatusNoContent || auth.updatePublicKeyCalls != 1 || auth.updatePublicKeyId != 7 {
				t.Fatalf("%d %s, calls %d", recorder.Code, recorder.Body.String(), auth.updatePublicKeyCalls)
			}
		})
	}
}
