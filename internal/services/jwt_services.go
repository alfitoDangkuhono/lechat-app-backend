package services

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"lechat-backend/config"
	"lechat-backend/internal/constant"
	"lechat-backend/internal/database/models"
	"lechat-backend/internal/helpers"
	IJWtInterface "lechat-backend/internal/interfaces"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type jwtService struct {
	secret          string
	issuer          string
	revocationStore IJWtInterface.ITokenRevocationStore
	sessions        IJWtInterface.ISessionValidator
}

func NewJwtService(revocationStore IJWtInterface.ITokenRevocationStore, sessions IJWtInterface.ISessionValidator) IJWtInterface.IJwtInterface {
	return &jwtService{
		secret:          config.LoadConfig().SECURITY_CONFIG.JwtSecret,
		issuer:          config.LoadConfig().SECURITY_CONFIG.IssuerSecretJwt,
		revocationStore: revocationStore,
		sessions:        sessions,
	}
}

func (s *jwtService) GenerateToken(subject models.TokenSubject, isRefreshToken bool) (string, error) {
	security := config.LoadConfig().SECURITY_CONFIG

	var timeExpire time.Duration
	switch {
	case isRefreshToken && subject.SessionKind == models.SessionKindLinked:
		timeExpire = time.Hour * security.ExpireRefreshTokenLinked
	case isRefreshToken:
		timeExpire = time.Hour * security.ExpireRefreshToken
	default:
		timeExpire = time.Second * security.ExpireToken
	}

	tokenIDBytes := make([]byte, 16)
	if _, err := rand.Read(tokenIDBytes); err != nil {
		return "", fmt.Errorf("generate token ID: %w", err)
	}

	claims := &models.JwtClaims{
		UserId:      subject.UserID,
		Username:    subject.Username,
		Email:       subject.Email,
		TokenType:   models.TokenTypeAccess,
		SessionId:   subject.SessionID,
		SessionKind: subject.SessionKind,
		RegisteredClaims: jwt.RegisteredClaims{
			ID:        hex.EncodeToString(tokenIDBytes),
			Issuer:    s.issuer,
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(timeExpire)),
		},
	}
	if isRefreshToken {
		claims.TokenType = models.TokenTypeRefresh
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return token.SignedString([]byte(s.secret))
}

func (s *jwtService) ValidateToken(ctx context.Context, tokenString string) (*models.JwtClaims, error) {

	token, err := jwt.ParseWithClaims(tokenString, &models.JwtClaims{}, func(t *jwt.Token) (interface{}, error) {
		return []byte(s.secret), nil
	}, jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}))

	if err != nil {
		return nil, err
	}
	claims, ok := token.Claims.(*models.JwtClaims)

	if !ok || !token.Valid {
		return nil, jwt.ErrSignatureInvalid
	}
	if claims.ExpiresAt == nil {
		return nil, errors.New("token is missing expiration")
	}
	tokenID := claims.ID
	if tokenID == "" {
		tokenID = helpers.TokenRevocationID(tokenString)
	}
	revoked, err := s.revocationStore.IsRevoked(ctx, tokenID)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", constant.ErrTokenRevocationDB, err)
	}
	if revoked {
		return nil, constant.ErrTokenRevoked
	}
	// Tokens issued before sessions existed carry no sid; they stay valid
	// until they expire and are treated as a primary session.
	if claims.SessionId != "" {
		active, err := s.sessions.IsSessionActive(ctx, claims.SessionId, claims.UserId)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", constant.ErrTokenRevocationDB, err)
		}
		if !active {
			return nil, constant.ErrSessionRevoked
		}
		s.sessions.MarkSessionSeen(claims.SessionId)
	}
	return claims, nil
}

func (s *jwtService) RevokeToken(ctx context.Context, tokenID string, expiresAt time.Time) error {
	if tokenID == "" || expiresAt.IsZero() {
		return errors.New("token ID and expiration are required for revocation")
	}
	return s.revocationStore.Revoke(ctx, tokenID, expiresAt)
}
