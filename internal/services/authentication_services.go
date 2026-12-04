package services

import (
	"context"
	"errors"
	"lechat-backend/internal/constant"
	"lechat-backend/internal/database/dto"
	"lechat-backend/internal/database/models"
	"lechat-backend/internal/helpers"
	"lechat-backend/internal/interfaces"
	"lechat-backend/internal/repository"
	"lechat-backend/internal/request"
	"lechat-backend/utils"
	"sync"

	"gorm.io/gorm"
)

type AuthenticationService struct {
	authenticationRepository *repository.AuthenticationRepository
	revocations              interfaces.ISessionRevocations
}

// NewAuthenticationService builds the service. revocations finishes the
// linked-session revocations of an identity key change; it may be nil only
// where no session is ever revoked (tests).
func NewAuthenticationService(AuthenticatuonRepository *repository.AuthenticationRepository, revocations interfaces.ISessionRevocations) interfaces.IAuthentications {
	return &AuthenticationService{
		authenticationRepository: AuthenticatuonRepository,
		revocations:              revocations,
	}
}

func (s *AuthenticationService) Registration(ctx context.Context, req request.AddUserRequest) (models.Users, error) {
	newUser := models.Users{
		Username: req.Username,
		Email:    req.Email,
		Password: utils.HashPassword(req.Password),
		Phone:    req.Phone,
	}
	return s.authenticationRepository.CreateUser(ctx, newUser)
}

var (
	dummyPasswordHashOnce sync.Once
	dummyPasswordHash     string
)

// CredentialLogin returns constant.ErrInvalidCredentials for both an unknown
// email and a wrong password so callers cannot enumerate accounts. Other
// errors (e.g. database failures) are returned as-is.
func (s *AuthenticationService) CredentialLogin(ctx context.Context, email string, password string) (dto.LoginDto, error) {
	login, err := s.authenticationRepository.FindEmailLogin(ctx, email)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		// Spend the same bcrypt work as a real comparison so response timing
		// does not reveal whether the email exists.
		dummyPasswordHashOnce.Do(func() { dummyPasswordHash = utils.HashPassword("lechat-dummy-password") })
		utils.ComparePassword(dummyPasswordHash, password)
		return dto.LoginDto{}, constant.ErrInvalidCredentials
	}
	if err != nil {
		return dto.LoginDto{}, err
	}
	if !utils.ComparePassword(login.Password, password) {
		return dto.LoginDto{}, constant.ErrInvalidCredentials
	}
	return login, nil
}

func (s *AuthenticationService) GetProfile(ctx context.Context, userID uint) (dto.ProfileDto, error) {
	return s.authenticationRepository.FindProfile(ctx, userID)
}

func (s *AuthenticationService) UpdateProfile(ctx context.Context, UserId uint, req request.ProfileRequest) (dto.ProfileDto, error) {

	profile, err := s.authenticationRepository.FindProfile(ctx, UserId)
	// check if the user exists
	if err != nil {
		return dto.ProfileDto{}, errors.New("user_not_found")
	}
	// checking what is changed
	if profile.FirstName == req.FirstName && profile.LastName == req.LastName && profile.Phone == req.Phone && profile.About == req.About {
		return dto.ProfileDto{}, errors.New("no_changes_detected")
	}
	return s.authenticationRepository.UpdateProfile(ctx, UserId, req)
}

func (s *AuthenticationService) UpdatePublicKeys(ctx context.Context, userId uint, req request.UpdatePublicKeysRequest) (dto.PublicKeyDto, error) {
	if !helpers.IsValidPublicKeyP256(req.PublicKey) {
		return dto.PublicKeyDto{}, constant.ErrInvalidPublicKey
	}
	update, err := s.authenticationRepository.UpdatePublicKeys(ctx, userId, req)
	if err != nil {
		return dto.PublicKeyDto{}, err
	}
	// Committed: linked sessions held the old private key.
	if s.revocations != nil && len(update.RevokedSessions) > 0 {
		s.revocations.AfterRevoke(userId, models.SessionRevokedIdentityChanged, update.RevokedSessions)
	}
	return update.Key, nil
}

func (s *AuthenticationService) GetUserPublicKey(ctx context.Context, userID uint) (dto.PublicKeyDto, error) {
	return s.authenticationRepository.FindPublicKeyByUserID(ctx, userID)
}
