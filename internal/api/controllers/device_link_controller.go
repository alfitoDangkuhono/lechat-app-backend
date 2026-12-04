package controllers

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"lechat-backend/internal/constant"
	"lechat-backend/internal/database/dto"
	"lechat-backend/internal/database/models"
	"lechat-backend/internal/helpers"
	"lechat-backend/internal/interfaces"
	"lechat-backend/internal/request"
	"lechat-backend/internal/services"
	"lechat-backend/utils"

	"github.com/gin-gonic/gin"
)

// LinkTokenHeader carries the poll token on the public device-link
// endpoints.
const LinkTokenHeader = "X-Link-Token"

// DeviceLinkController serves QR sign-in for the web
// (docs/WEB_QR_LINK_BACKEND_CONTRACT.md §4).
type DeviceLinkController struct {
	links         interfaces.IDeviceLinkService
	jwt           interfaces.IJwtInterface
	sessions      interfaces.ISessionService
	statusLimiter *services.KeyedRateLimiter[string]
	longPolls     *services.KeyedGate[string]
}

func NewDeviceLinkController(links interfaces.IDeviceLinkService, jwt interfaces.IJwtInterface, sessions interfaces.ISessionService) *DeviceLinkController {
	return &DeviceLinkController{
		links:         links,
		jwt:           jwt,
		sessions:      sessions,
		statusLimiter: services.NewKeyedRateLimiter[string](time.Second, 1),
		longPolls:     services.NewKeyedGate[string](),
	}
}

// POST /device-links (public)
func (c *DeviceLinkController) Create(ctx *gin.Context) {
	var req request.CreateDeviceLinkRequest
	if err := ctx.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		bindError(ctx, err)
		return
	}
	created, err := c.links.Create(ctx.Request.Context(), req, requestDevice(ctx, req.DeviceName, req.Platform))
	if err != nil {
		deviceLinkError(ctx, err)
		return
	}
	utils.SuccessResponse(ctx, http.StatusCreated, created)
}

// GET /device-links/:link_id/status?wait=25 (public, X-Link-Token)
func (c *DeviceLinkController) Status(ctx *gin.Context) {
	linkID, ok := deviceLinkID(ctx)
	if !ok {
		return
	}
	wait := 0
	if raw := ctx.Query("wait"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			utils.ErrorResponse(ctx, http.StatusBadRequest, constant.ErrInvalidWait, nil)
			return
		}
		wait = parsed
	}

	if wait == 0 {
		if allowed, retryAfter := c.statusLimiter.Reserve(linkID); !allowed {
			tooManyRequests(ctx, retryAfter)
			return
		}
	} else {
		release, acquired := c.longPolls.TryAcquire(linkID)
		if !acquired {
			tooManyRequests(ctx, time.Second)
			return
		}
		defer release()
	}

	status, err := c.links.Status(ctx.Request.Context(), linkID, ctx.GetHeader(LinkTokenHeader), wait)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			// The browser went away; nobody is listening for an answer.
			ctx.Abort()
			return
		}
		deviceLinkError(ctx, err)
		return
	}
	utils.SuccessResponse(ctx, http.StatusOK, status)
}

// POST /device-links/:link_id/consume (public, X-Link-Token)
func (c *DeviceLinkController) Consume(ctx *gin.Context) {
	linkID, ok := deviceLinkID(ctx)
	if !ok {
		return
	}
	consumed, err := c.links.Consume(ctx.Request.Context(), linkID, ctx.GetHeader(LinkTokenHeader), requestDevice(ctx, "", ""))
	if err != nil {
		deviceLinkError(ctx, err)
		return
	}

	token, refreshToken, err := issueTokenPair(c.jwt, models.TokenSubject{
		UserID:      consumed.User.ID,
		Username:    consumed.User.Username,
		Email:       consumed.Email,
		SessionID:   consumed.Session.ID,
		SessionKind: models.SessionKindLinked,
	})
	if err != nil {
		// The link is spent and its bundle gone; do not leave behind a
		// session nobody holds tokens for. The browser starts over.
		_, _ = c.sessions.Revoke(context.WithoutCancel(ctx.Request.Context()), consumed.User.ID, consumed.Session.ID, false, models.SessionRevokedExpired)
		utils.ErrorResponse(ctx, http.StatusInternalServerError, constant.ErrFailedCreateToken, nil)
		return
	}

	utils.SuccessResponse(ctx, http.StatusOK, dto.DeviceLinkConsumeDto{
		Token:                   token,
		RefreshToken:            refreshToken,
		SessionID:               consumed.Session.ID,
		User:                    consumed.User,
		PhoneEphemeralPublicKey: consumed.PhoneEphemeralPublicKey,
		Ciphertext:              consumed.Ciphertext,
		IV:                      consumed.IV,
	})
}

// POST /device-links/:link_id/scan (primary session)
func (c *DeviceLinkController) Scan(ctx *gin.Context) {
	claims, ok := requireClaims(ctx)
	if !ok {
		return
	}
	linkID, ok := deviceLinkID(ctx)
	if !ok {
		return
	}
	scanned, err := c.links.Scan(ctx.Request.Context(), linkID, claims.UserId)
	if err != nil {
		deviceLinkError(ctx, err)
		return
	}
	utils.SuccessResponse(ctx, http.StatusOK, scanned)
}

// POST /device-links/:link_id/approve (primary session)
func (c *DeviceLinkController) Approve(ctx *gin.Context) {
	claims, ok := requireClaims(ctx)
	if !ok {
		return
	}
	linkID, ok := deviceLinkID(ctx)
	if !ok {
		return
	}
	var req request.ApproveDeviceLinkRequest
	if err := ctx.ShouldBindJSON(&req); err != nil {
		bindError(ctx, err)
		return
	}
	if err := c.links.Approve(ctx.Request.Context(), linkID, claims.UserId, claims.SessionId, req); err != nil {
		deviceLinkError(ctx, err)
		return
	}
	utils.SuccessResponse(ctx, http.StatusOK, gin.H{"status": models.DeviceLinkApproved})
}

// POST /device-links/:link_id/reject (primary session)
func (c *DeviceLinkController) Reject(ctx *gin.Context) {
	claims, ok := requireClaims(ctx)
	if !ok {
		return
	}
	linkID, ok := deviceLinkID(ctx)
	if !ok {
		return
	}
	if err := c.links.Reject(ctx.Request.Context(), linkID, claims.UserId); err != nil {
		deviceLinkError(ctx, err)
		return
	}
	utils.SuccessResponse(ctx, http.StatusOK, gin.H{"status": models.DeviceLinkRejected})
}

// deviceLinkID reads the link id path parameter; a malformed one is
// answered like an unknown link.
func deviceLinkID(ctx *gin.Context) (string, bool) {
	linkID := strings.ToLower(ctx.Param("link_id"))
	if !uuidPattern.MatchString(linkID) {
		utils.ErrorResponse(ctx, http.StatusNotFound, constant.ErrDeviceLinkNotFound, nil)
		return "", false
	}
	return linkID, true
}

// requireClaims is authenticatedClaims that answers 401 when there are none.
func requireClaims(ctx *gin.Context) (*models.JwtClaims, bool) {
	claims, ok := authenticatedClaims(ctx)
	if !ok {
		utils.ErrorResponse(ctx, http.StatusUnauthorized, constant.ErrInvalidToken, nil)
	}
	return claims, ok
}

func bindError(ctx *gin.Context, err error) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		utils.ErrorResponse(ctx, http.StatusRequestEntityTooLarge, constant.ErrPayloadTooLarge, nil)
		return
	}
	helpers.CustomValidationInput(ctx, err)
}

func tooManyRequests(ctx *gin.Context, retryAfter time.Duration) {
	seconds := int(math.Ceil(retryAfter.Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	ctx.Header("Retry-After", strconv.Itoa(seconds))
	utils.ErrorResponse(ctx, http.StatusTooManyRequests, constant.ErrRateLimited, nil)
}

func deviceLinkError(ctx *gin.Context, err error) {
	switch {
	case errors.Is(err, constant.ErrDeviceLinkNotFound):
		utils.ErrorResponse(ctx, http.StatusNotFound, constant.ErrDeviceLinkNotFound, nil)
	case errors.Is(err, constant.ErrDeviceLinkExpired):
		utils.ErrorResponse(ctx, http.StatusGone, constant.ErrDeviceLinkExpired, nil)
	case errors.Is(err, constant.ErrDeviceLinkNotApproved),
		errors.Is(err, constant.ErrDeviceLinkConsumed),
		errors.Is(err, constant.ErrDeviceLinkUnavailable),
		errors.Is(err, constant.ErrDeviceLinkOtherAccount),
		errors.Is(err, constant.ErrIdentityMismatch),
		errors.Is(err, constant.ErrLinkedDeviceLimit):
		utils.ErrorResponse(ctx, http.StatusConflict, err, nil)
	case errors.Is(err, constant.ErrInvalidIV),
		errors.Is(err, constant.ErrInvalidCiphertext),
		errors.Is(err, constant.ErrInvalidPublicKey),
		errors.Is(err, constant.ErrInvalidDevicePlatform):
		utils.ErrorResponse(ctx, http.StatusBadRequest, err, nil)
	case errors.Is(err, constant.ErrPayloadTooLarge):
		utils.ErrorResponse(ctx, http.StatusRequestEntityTooLarge, constant.ErrPayloadTooLarge, nil)
	default:
		// Recorded on the request span and access log. Errors reaching here
		// come from the database and never carry the bundle: queries are
		// parameterized and error texts hold no values.
		_ = ctx.Error(err)
		utils.ErrorResponse(ctx, http.StatusInternalServerError, constant.ErrInternalServer, nil)
	}
}
