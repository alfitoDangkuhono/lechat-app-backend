package controllers

import (
	"errors"
	"net/http"

	"lechat-backend/internal/api/middleware"
	"lechat-backend/internal/constant"
	"lechat-backend/internal/database/models"
	"lechat-backend/internal/helpers"
	"lechat-backend/internal/interfaces"
	"lechat-backend/internal/request"
	"lechat-backend/internal/services"
	"lechat-backend/utils"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// UserBroadcaster delivers a realtime event to every live socket of the given
// users (implemented by services.RealtimeHub).
type UserBroadcaster interface {
	BroadcastUsers(userIDs []uint, event interface{}) error
}

type AvatarController struct {
	avatarService interfaces.IAvatarService
	broadcaster   UserBroadcaster
}

// avatarUpdatedEvent tells peers to re-fetch a user's avatar via
// POST /users/avatars. It deliberately carries no URL.
type avatarUpdatedEvent struct {
	Type   string `json:"type"`
	UserID uint   `json:"user_id"`
}

// NewAvatarController wires the avatar endpoints. broadcaster may be nil, in
// which case no user.avatar_updated event is sent.
func NewAvatarController(avatarService interfaces.IAvatarService, broadcaster UserBroadcaster) *AvatarController {
	return &AvatarController{avatarService: avatarService, broadcaster: broadcaster}
}

func (c *AvatarController) PresignUpload(ctx *gin.Context) {
	userID, ok := authenticatedUserID(ctx)
	if !ok {
		utils.ErrorResponse(ctx, http.StatusUnauthorized, constant.ErrInvalidToken, nil)
		return
	}

	var req request.AvatarUploadURLRequest
	if err := ctx.ShouldBindJSON(&req); err != nil {
		helpers.CustomValidationInput(ctx, err)
		return
	}

	result, err := c.avatarService.CreateUploadURL(ctx.Request.Context(), userID, req.ContentType)
	if err != nil {
		if errors.Is(err, services.ErrUnsupportedAvatarContentType) {
			utils.ErrorResponse(ctx, http.StatusBadRequest, services.ErrUnsupportedAvatarContentType, nil)
			return
		}
		if errors.Is(err, gorm.ErrRecordNotFound) {
			utils.ErrorResponse(ctx, http.StatusNotFound, constant.ErrNotFoundData, nil)
			return
		}
		utils.ErrorResponse(ctx, http.StatusInternalServerError, constant.ErrInternalServer, nil)
		return
	}

	// There is no upload-confirm endpoint yet (B8), so peers are notified as
	// soon as the new object key is stored.
	c.notifyAvatarUpdated(ctx, userID)

	utils.SuccessResponse(ctx, http.StatusOK, result)
}

// PresignPeerDownloads handles POST /users/avatars: signed GET URLs for the
// avatars of many users at once. Users the caller may not see, users without
// an avatar and unknown ids all get avatar_url: null, indistinguishably.
func (c *AvatarController) PresignPeerDownloads(ctx *gin.Context) {
	userID, ok := authenticatedUserID(ctx)
	if !ok {
		utils.ErrorResponse(ctx, http.StatusUnauthorized, constant.ErrInvalidToken, nil)
		return
	}

	var req request.PeerAvatarURLsRequest
	if err := ctx.ShouldBindJSON(&req); err != nil {
		helpers.CustomValidationInput(ctx, err)
		return
	}

	result, err := c.avatarService.CreatePeerDownloadURLs(ctx.Request.Context(), userID, req.UserIDs)
	if err != nil {
		if errors.Is(err, services.ErrInvalidPeerAvatarIDs) {
			utils.ErrorResponse(ctx, http.StatusBadRequest, services.ErrInvalidPeerAvatarIDs, nil)
			return
		}
		utils.ErrorResponse(ctx, http.StatusInternalServerError, constant.ErrInternalServer, nil)
		return
	}

	utils.SuccessResponse(ctx, http.StatusOK, result)
}

// notifyAvatarUpdated sends user.avatar_updated to the uploader's own sockets
// (other devices) and to every online peer allowed to see the avatar.
// Best-effort: failures never affect the HTTP response.
func (c *AvatarController) notifyAvatarUpdated(ctx *gin.Context, userID uint) {
	if c.broadcaster == nil {
		return
	}
	audience, err := c.avatarService.AvatarAudience(ctx.Request.Context(), userID)
	if err != nil {
		audience = nil
	}
	recipients := append(audience, userID)
	_ = c.broadcaster.BroadcastUsers(recipients, avatarUpdatedEvent{
		Type:   "user.avatar_updated",
		UserID: userID,
	})
}

func (c *AvatarController) PresignDownload(ctx *gin.Context) {
	userID, ok := authenticatedUserID(ctx)
	if !ok {
		utils.ErrorResponse(ctx, http.StatusUnauthorized, constant.ErrInvalidToken, nil)
		return
	}

	result, err := c.avatarService.CreateDownloadURL(ctx.Request.Context(), userID)
	if err != nil {
		if errors.Is(err, services.ErrAvatarNotFound) || errors.Is(err, gorm.ErrRecordNotFound) {
			utils.ErrorResponse(ctx, http.StatusNotFound, constant.ErrNotFoundData, nil)
			return
		}
		utils.ErrorResponse(ctx, http.StatusInternalServerError, constant.ErrInternalServer, nil)
		return
	}

	utils.SuccessResponse(ctx, http.StatusOK, result)
}

func authenticatedUserID(ctx *gin.Context) (uint, bool) {
	claimsValue, exists := ctx.Get(middleware.AuthenticatedClaimsKey)
	claims, ok := claimsValue.(*models.JwtClaims)
	if !exists || !ok || claims == nil || claims.UserId == 0 {
		return 0, false
	}
	return claims.UserId, true
}
