package interfaces

import (
	"context"
	"lechat-backend/internal/database/models"
	"time"
)

type IJwtInterface interface {
	GenerateToken(idUser uint, userName string, email string, isRefreshToken bool) (string, error)
	ValidateToken(ctx context.Context, token string) (*models.JwtClaims, error)
	RevokeToken(ctx context.Context, tokenID string, expiresAt time.Time) error
}
