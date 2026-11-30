package services

import (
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
}

func NewAuthenticationService(AuthenticatuonRepository *repository.AuthenticationRepository) interfaces.IAuthentications {
	return &AuthenticationService{
		authenticationRepository: AuthenticatuonRepository,
	}
}

func (s *AuthenticationService) Registration(req request.AddUserRequest) (models.Users, error) {
	newUser := models.Users{
		Username: req.Username,
		Email:    req.Email,
		Password: utils.HashPassword(req.Password),
		Phone:    req.Phone,
	}
	return s.authenticationRepository.CreateUser(newUser)
}

var (
	dummyPasswordHashOnce sync.Once
	dummyPasswordHash     string
)

// CredentialLogin returns constant.ErrInvalidCredentials for both an unknown
// email and a wrong password so callers cannot enumerate accounts. Other
// errors (e.g. database failures) are returned as-is.
func (s *AuthenticationService) CredentialLogin(email string, password string) (dto.LoginDto, error) {
	login, err := s.authenticationRepository.FindEmailLogin(email)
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

func (s *AuthenticationService) GetProfile(userID uint) (dto.ProfileDto, error) {
	return s.authenticationRepository.FindProfile(userID)
}

func (s *AuthenticationService) UpdateProfile(UserId uint, req request.ProfileRequest) (dto.ProfileDto, error) {

	profile, err := s.authenticationRepository.FindProfile(UserId)
	// check if the user exists
	if err != nil {
		return dto.ProfileDto{}, errors.New("user_not_found")
	}
	// checking what is changed
	if profile.FirstName == req.FirstName && profile.LastName == req.LastName && profile.Phone == req.Phone && profile.About == req.About {
		return dto.ProfileDto{}, errors.New("no_changes_detected")
	}
	return s.authenticationRepository.UpdateProfile(UserId, req)
}

func (s *AuthenticationService) UpdatePublicKeys(userId uint, req request.UpdatePublicKeysRequest) (dto.PublicKeyDto, error) {
	if !helpers.IsValidPublicKeyP256(req.PublicKey) {
		return dto.PublicKeyDto{}, constant.ErrInvalidPublicKey
	}
	publicKeyDto, err := s.authenticationRepository.UpdatePublicKeys(userId, req)
	if err != nil {
		return dto.PublicKeyDto{}, err
	}
	return publicKeyDto, nil
}

func (s *AuthenticationService) GetUserPublicKey(userID uint) (dto.PublicKeyDto, error) {
	return s.authenticationRepository.FindPublicKeyByUserID(userID)
}
