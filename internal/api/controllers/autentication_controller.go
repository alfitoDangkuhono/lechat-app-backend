package controllers

import (
	"errors"
	"net/http"
	"strconv"

	"lechat-backend/internal/api/middleware"
	"lechat-backend/internal/constant"
	"lechat-backend/internal/database/dto"
	"lechat-backend/internal/database/models"
	"lechat-backend/internal/helpers"
	"lechat-backend/internal/interfaces"
	"lechat-backend/internal/request"
	"lechat-backend/utils"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type AuthenticationController struct {
	iauthentication interfaces.IAuthentications
	ijwt            interfaces.IJwtInterface
	sessions        interfaces.ISessionService
	avatarService   interfaces.IAvatarService
}

func NewAuthenticationController(iauthentication interfaces.IAuthentications, ijwt interfaces.IJwtInterface, sessions interfaces.ISessionService, avatarServices ...interfaces.IAvatarService) *AuthenticationController {
	controller := &AuthenticationController{
		iauthentication: iauthentication,
		ijwt:            ijwt,
		sessions:        sessions,
	}
	if len(avatarServices) > 0 {
		controller.avatarService = avatarServices[0]
	}
	return controller
}

func (c *AuthenticationController) Register(ctx *gin.Context) {
	var request request.AddUserRequest

	if err := ctx.ShouldBindBodyWithJSON(&request); err != nil {
		helpers.CustomValidationInput(ctx, err)
		return
	}

	createdUser, err := c.iauthentication.Registration(ctx.Request.Context(), request)
	if err != nil {
		utils.ErrorResponse(ctx, 500, constant.ErrInternalServer, nil)
		return
	}

	session, err := c.sessions.Start(ctx.Request.Context(), uint(createdUser.Id), models.SessionKindPrimary,
		requestDevice(ctx, request.DeviceName, request.Platform))
	if err != nil {
		utils.ErrorResponse(ctx, 500, constant.ErrInternalServer, nil)
		return
	}

	token, refreshToken, err := c.issueTokenPair(models.TokenSubject{
		UserID:      uint(createdUser.Id),
		Username:    createdUser.Username,
		Email:       createdUser.Email,
		SessionID:   session.ID,
		SessionKind: session.Kind,
	})
	if err != nil {
		utils.ErrorResponse(ctx, 500, constant.ErrFailedCreateToken, nil)
		return
	}

	utils.SuccessResponse(ctx, 201, gin.H{
		"token":         token,
		"refresh_token": refreshToken,
		"session_id":    session.ID,
	})
}

func (c *AuthenticationController) Login(ctx *gin.Context) {

	var req request.LoginRequest

	if err := ctx.ShouldBindJSON(&req); err != nil {
		helpers.CustomValidationInput(ctx, err)
		return
	}

	login, err := c.iauthentication.CredentialLogin(ctx.Request.Context(), req.Email, req.Password)
	if err != nil {
		// Unknown email and wrong password share one status and message so
		// the endpoint cannot be used to enumerate accounts.
		if errors.Is(err, constant.ErrInvalidCredentials) {
			utils.ErrorResponse(ctx, http.StatusUnauthorized, constant.ErrInvalidCredentials, nil)
			return
		}
		utils.ErrorResponse(ctx, http.StatusInternalServerError, constant.ErrInternalServer, nil)
		return
	}

	session, err := c.sessions.Start(ctx.Request.Context(), login.Id, models.SessionKindPrimary,
		requestDevice(ctx, req.DeviceName, req.Platform))
	if err != nil {
		utils.ErrorResponse(ctx, http.StatusInternalServerError, constant.ErrInternalServer, nil)
		return
	}

	token, refreshToken, err := c.issueTokenPair(models.TokenSubject{
		UserID:      login.Id,
		Username:    login.Username,
		Email:       login.Email,
		SessionID:   session.ID,
		SessionKind: session.Kind,
	})
	if err != nil {
		utils.ErrorResponse(ctx, 500, constant.ErrFailedCreateToken, nil)
		return
	}

	utils.SuccessResponse(ctx, 200, gin.H{
		"token":         token,
		"refresh_token": refreshToken,
		"session_id":    session.ID,
	})
}

func (c *AuthenticationController) Refresh(ctx *gin.Context) {
	claimsValue, exists := ctx.Get(middleware.AuthenticatedClaimsKey)
	claims, ok := claimsValue.(*models.JwtClaims)
	if !exists || !ok || claims == nil || claims.ExpiresAt == nil {
		utils.ErrorResponse(ctx, http.StatusUnauthorized, constant.ErrInvalidRefreshToken, nil)
		return
	}

	subject := models.TokenSubject{
		UserID:      claims.UserId,
		Username:    claims.Username,
		Email:       claims.Email,
		SessionID:   claims.SessionId,
		SessionKind: claims.Kind(),
	}
	if subject.SessionID == "" {
		// A refresh token issued before sessions existed: give it a primary
		// session now so the user stays signed in across the release.
		session, err := c.sessions.Start(ctx.Request.Context(), claims.UserId, models.SessionKindPrimary,
			requestDevice(ctx, "", ""))
		if err != nil {
			utils.ErrorResponse(ctx, http.StatusInternalServerError, constant.ErrInternalServer, nil)
			return
		}
		subject.SessionID = session.ID
		subject.SessionKind = session.Kind
	}

	accessToken, refreshToken, err := c.issueTokenPair(subject)
	if err != nil {
		utils.ErrorResponse(ctx, http.StatusInternalServerError, constant.ErrFailedCreateToken, nil)
		return
	}
	if err := c.ijwt.RevokeToken(ctx.Request.Context(), claims.ID, claims.ExpiresAt.Time); err != nil {
		utils.ErrorResponse(ctx, http.StatusInternalServerError, constant.ErrInternalServer, nil)
		return
	}

	utils.SuccessResponse(ctx, http.StatusOK, gin.H{
		"token":         accessToken,
		"refresh_token": refreshToken,
		"session_id":    subject.SessionID,
	})
}

func (c *AuthenticationController) issueTokenPair(subject models.TokenSubject) (string, string, error) {
	return issueTokenPair(c.ijwt, subject)
}

// issueTokenPair signs an access and a refresh token for subject.
func issueTokenPair(jwt interfaces.IJwtInterface, subject models.TokenSubject) (string, string, error) {
	accessToken, err := jwt.GenerateToken(subject, false)
	if err != nil {
		return "", "", err
	}
	refreshToken, err := jwt.GenerateToken(subject, true)
	if err != nil {
		return "", "", err
	}
	return accessToken, refreshToken, nil
}

// requestDevice collects what the request says about the client device.
func requestDevice(ctx *gin.Context, name string, platform string) dto.SessionDevice {
	return dto.SessionDevice{
		Name:      name,
		Platform:  platform,
		UserAgent: ctx.Request.UserAgent(),
		IP:        ctx.ClientIP(),
	}
}

func (c *AuthenticationController) Logout(ctx *gin.Context) {
	claimsValue, exists := ctx.Get(middleware.AuthenticatedClaimsKey)
	claims, ok := claimsValue.(*models.JwtClaims)
	if !exists || !ok || claims == nil || claims.ExpiresAt == nil {
		utils.ErrorResponse(ctx, 401, constant.ErrInvalidToken, nil)
		return
	}

	includeLinked := false
	if raw, present := ctx.GetQuery("include_linked"); present {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			utils.ErrorResponse(ctx, http.StatusBadRequest, constant.ErrInvalidIncludeLinked, nil)
			return
		}
		includeLinked = parsed
	}
	if includeLinked && claims.Kind() != models.SessionKindPrimary {
		utils.ErrorResponse(ctx, http.StatusForbidden, constant.ErrPrimaryOnlySignOut, nil)
		return
	}

	revokedSessions := 0
	if claims.SessionId != "" || includeLinked {
		// Revoking the session ends the refresh token too, which revoking
		// only the access token's jti never did.
		revoked, err := c.sessions.Revoke(ctx.Request.Context(), claims.UserId, claims.SessionId, includeLinked, models.SessionRevokedLogout)
		if err != nil {
			utils.ErrorResponse(ctx, http.StatusInternalServerError, constant.ErrInternalServer, nil)
			return
		}
		revokedSessions = len(revoked)
	}
	if claims.SessionId == "" {
		// A token issued before sessions existed has nothing else to revoke.
		if err := c.ijwt.RevokeToken(ctx.Request.Context(), claims.ID, claims.ExpiresAt.Time); err != nil {
			utils.ErrorResponse(ctx, http.StatusInternalServerError, constant.ErrInternalServer, nil)
			return
		}
	}

	utils.SuccessResponse(ctx, http.StatusOK, gin.H{
		"logged_out":       true,
		"revoked_sessions": revokedSessions,
	})
}

func (c *AuthenticationController) Profile(ctx *gin.Context) {
	claimsValue, exists := ctx.Get(middleware.AuthenticatedClaimsKey)
	claims, ok := claimsValue.(*models.JwtClaims)
	if !exists || !ok || claims == nil {
		utils.ErrorResponse(ctx, http.StatusUnauthorized, constant.ErrInvalidToken, nil)
		return
	}

	profile, err := c.iauthentication.GetProfile(ctx.Request.Context(), claims.UserId)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			utils.ErrorResponse(ctx, http.StatusNotFound, constant.ErrNotFoundData, nil)
			return
		}
		utils.ErrorResponse(ctx, http.StatusInternalServerError, constant.ErrInternalServer, nil)
		return
	}

	if profile.AvatarURL != nil && *profile.AvatarURL != "" {
		if c.avatarService == nil {
			utils.ErrorResponse(ctx, http.StatusInternalServerError, constant.ErrInternalServer, nil)
			return
		}
		avatarURL, err := c.avatarService.CreateDownloadURL(ctx.Request.Context(), claims.UserId)
		if err != nil {
			utils.ErrorResponse(ctx, http.StatusInternalServerError, constant.ErrInternalServer, nil)
			return
		}
		profile.AvatarURL = &avatarURL.DownloadURL
		profile.AvatarURLExpiresIn = avatarURL.ExpiresIn
	}

	session := sessionInfo(claims)
	profile.Session = &session
	utils.SuccessResponse(ctx, http.StatusOK, profile)
}

func (c *AuthenticationController) CheckSession(ctx *gin.Context) {
	claimsValue, exists := ctx.Get(middleware.AuthenticatedClaimsKey)
	claims, ok := claimsValue.(*models.JwtClaims)
	if !exists || !ok || claims == nil {
		utils.ErrorResponse(ctx, http.StatusUnauthorized, constant.ErrInvalidToken, nil)
		return
	}

	utils.SuccessResponse(ctx, http.StatusOK, gin.H{
		"authenticated": true,
		"user": gin.H{
			"id":       claims.UserId,
			"username": claims.Username,
			"email":    claims.Email,
		},
		"expires_at": claims.ExpiresAt,
		"session":    sessionInfo(claims),
	})
}

func sessionInfo(claims *models.JwtClaims) dto.SessionInfoDto {
	info := dto.SessionInfoDto{Kind: claims.Kind()}
	if claims.SessionId != "" {
		id := claims.SessionId
		info.ID = &id
	}
	return info
}

func (c *AuthenticationController) UpdateProfile(ctx *gin.Context) {
	claimsValue, exists := ctx.Get(middleware.AuthenticatedClaimsKey)
	claims, ok := claimsValue.(*models.JwtClaims)
	if !exists || !ok || claims == nil {
		utils.ErrorResponse(ctx, http.StatusUnauthorized, constant.ErrInvalidToken, nil)
		return
	}

	var req request.ProfileRequest
	if err := ctx.ShouldBindJSON(&req); err != nil {
		helpers.CustomValidationInput(ctx, err)
		return
	}

	profile, err := c.iauthentication.UpdateProfile(ctx.Request.Context(), claims.UserId, req)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			utils.ErrorResponse(ctx, http.StatusNotFound, constant.ErrNotFoundData, nil)
			return
		}
		utils.ErrorResponse(ctx, http.StatusInternalServerError, constant.ErrInternalServer, nil)
		return
	}

	utils.SuccessResponse(ctx, http.StatusOK, profile)
}

func (c *AuthenticationController) UpdatePublicKeys(ctx *gin.Context) {
	claimsValue, exists := ctx.Get(middleware.AuthenticatedClaimsKey)

	claims, ok := claimsValue.(*models.JwtClaims)

	if !exists || !ok || claims == nil {
		utils.ErrorResponse(ctx, http.StatusUnauthorized, constant.ErrInvalidToken, nil)
		return
	}

	var req request.UpdatePublicKeysRequest
	if err := ctx.ShouldBindJSON(&req); err != nil {
		helpers.CustomValidationInput(ctx, err)
		return
	}

	publicKeys, err := c.iauthentication.UpdatePublicKeys(ctx.Request.Context(), claims.UserId, req)
	if err != nil {
		if errors.Is(err, constant.ErrInvalidPublicKey) {
			utils.ErrorResponse(ctx, http.StatusBadRequest, constant.ErrInvalidPublicKey, nil)
			return
		}
		if errors.Is(err, constant.ErrNotRecordUpdate) {
			utils.ErrorResponse(ctx, http.StatusNotFound, errors.New("data not update because not found data"), nil)
			return
		}
		utils.ErrorResponse(ctx, http.StatusInternalServerError, constant.ErrInternalServer, nil)
		return
	}

	_ = publicKeys
	ctx.Status(http.StatusNoContent)
}

func (c *AuthenticationController) GetUserPublicKey(ctx *gin.Context) {
	targetID, err := strconv.ParseUint(ctx.Param("user_id"), 10, 64)
	if err != nil || targetID == 0 || uint64(uint(targetID)) != targetID {
		utils.ErrorResponse(ctx, http.StatusBadRequest, errors.New("invalid user id"), nil)
		return
	}

	publicKey, err := c.iauthentication.GetUserPublicKey(ctx.Request.Context(), uint(targetID))
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			utils.ErrorResponse(ctx, http.StatusNotFound, constant.ErrNotFoundData, nil)
			return
		}
		utils.ErrorResponse(ctx, http.StatusInternalServerError, constant.ErrInternalServer, nil)
		return
	}

	utils.SuccessResponse(ctx, http.StatusOK, publicKey)
}
