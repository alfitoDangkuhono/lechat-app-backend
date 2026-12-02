package interfaces

import (
	"context"
	"lechat-backend/internal/database/dto"
	"lechat-backend/internal/database/models"
	"lechat-backend/internal/request"
)

type IAuthentications interface {
	Registration(ctx context.Context, req request.AddUserRequest) (models.Users, error)
	CredentialLogin(ctx context.Context, email string, password string) (dto.LoginDto, error)
	GetProfile(ctx context.Context, userID uint) (dto.ProfileDto, error)
	UpdateProfile(ctx context.Context, UserId uint, req request.ProfileRequest) (dto.ProfileDto, error)
	UpdatePublicKeys(ctx context.Context, userId uint, req request.UpdatePublicKeysRequest) (dto.PublicKeyDto, error)
	GetUserPublicKey(ctx context.Context, userID uint) (dto.PublicKeyDto, error)
}
