package controllers

import (
	"errors"
	"net/http"
	"strings"

	"lechat-backend/internal/constant"
	"lechat-backend/internal/database/dto"
	"lechat-backend/internal/interfaces"
	"lechat-backend/utils"

	"github.com/gin-gonic/gin"
)

// DeviceController lists the account's sessions and lets the phone sign
// browsers out (docs/WEB_QR_LINK_BACKEND_CONTRACT.md §4.3).
type DeviceController struct {
	sessions interfaces.ISessionService
}

func NewDeviceController(sessions interfaces.ISessionService) *DeviceController {
	return &DeviceController{sessions: sessions}
}

// GET /devices (any session)
func (c *DeviceController) List(ctx *gin.Context) {
	claims, ok := requireClaims(ctx)
	if !ok {
		return
	}
	sessions, err := c.sessions.ListDevices(ctx.Request.Context(), claims.UserId)
	if err != nil {
		_ = ctx.Error(err)
		utils.ErrorResponse(ctx, http.StatusInternalServerError, constant.ErrInternalServer, nil)
		return
	}
	devices := make([]dto.DeviceDto, 0, len(sessions))
	for _, session := range sessions {
		devices = append(devices, dto.DeviceDto{
			SessionID:  session.ID,
			Kind:       session.Kind,
			DeviceName: session.DeviceName,
			Platform:   session.Platform,
			CreatedAt:  session.CreatedAt,
			LastSeenAt: session.LastSeenAt,
			// A token from before sessions existed has no sid: none is current.
			Current: claims.SessionId != "" && session.ID == claims.SessionId,
		})
	}
	utils.SuccessResponse(ctx, http.StatusOK, devices)
}

// DELETE /devices/:session_id (primary only)
func (c *DeviceController) Remove(ctx *gin.Context) {
	claims, ok := requireClaims(ctx)
	if !ok {
		return
	}
	sessionID := strings.ToLower(ctx.Param("session_id"))
	if !uuidPattern.MatchString(sessionID) {
		utils.ErrorResponse(ctx, http.StatusNotFound, constant.ErrDeviceNotFound, nil)
		return
	}
	err := c.sessions.RemoveDevice(ctx.Request.Context(), claims.UserId, sessionID)
	switch {
	case err == nil:
		utils.SuccessResponse(ctx, http.StatusOK, gin.H{"revoked": true})
	case errors.Is(err, constant.ErrDeviceNotFound):
		utils.ErrorResponse(ctx, http.StatusNotFound, constant.ErrDeviceNotFound, nil)
	case errors.Is(err, constant.ErrCannotRevokePrimary):
		utils.ErrorResponse(ctx, http.StatusForbidden, constant.ErrCannotRevokePrimary, nil)
	default:
		_ = ctx.Error(err)
		utils.ErrorResponse(ctx, http.StatusInternalServerError, constant.ErrInternalServer, nil)
	}
}

// DELETE /devices/linked (primary only)
func (c *DeviceController) RemoveLinked(ctx *gin.Context) {
	claims, ok := requireClaims(ctx)
	if !ok {
		return
	}
	revoked, err := c.sessions.RemoveLinkedDevices(ctx.Request.Context(), claims.UserId)
	if err != nil {
		_ = ctx.Error(err)
		utils.ErrorResponse(ctx, http.StatusInternalServerError, constant.ErrInternalServer, nil)
		return
	}
	utils.SuccessResponse(ctx, http.StatusOK, gin.H{"revoked": revoked})
}
