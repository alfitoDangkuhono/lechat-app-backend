package models

import (
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type JwtClaims struct {
	UserId    uint   `json:"id"`
	Username  string `json:"username"`
	Email     string `json:"email"`
	TokenType string `json:"token_type,omitempty"`
	// SessionId is user_sessions.id. Tokens issued before sessions existed
	// have none; they are treated as a primary session until they expire.
	SessionId string `json:"sid,omitempty"`
	// SessionKind is SessionKindPrimary or SessionKindLinked; empty means
	// primary (legacy token).
	SessionKind string `json:"kind,omitempty"`
	jwt.RegisteredClaims
}

// Kind returns the session kind the token was issued for, treating tokens
// without one as primary.
func (c *JwtClaims) Kind() string {
	if c.SessionKind == "" {
		return SessionKindPrimary
	}
	return c.SessionKind
}

// TokenSubject is who and which session a token is issued for.
type TokenSubject struct {
	UserID      uint
	Username    string
	Email       string
	SessionID   string
	SessionKind string
}

const (
	TokenTypeAccess  = "access"
	TokenTypeRefresh = "refresh"
)

type RevokedToken struct {
	TokenID   string    `gorm:"primaryKey;column:token_id"`
	ExpiresAt time.Time `gorm:"column:expires_at;index"`
	CreatedAt time.Time `gorm:"column:created_at;autoCreateTime"`
}

func (RevokedToken) TableName() string {
	return "token_revocations"
}
