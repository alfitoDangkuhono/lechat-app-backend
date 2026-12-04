package routes

import (
	"net/http"
	"strconv"
	"time"

	"lechat-backend/internal/api/controllers"
	"lechat-backend/internal/api/middleware"
	"lechat-backend/internal/constant"
	"lechat-backend/internal/interfaces"
	"lechat-backend/internal/services"

	"github.com/gin-gonic/gin"
)

const (
	maxCreateDeviceLinkBody  = 4 * 1024
	maxApproveDeviceLinkBody = 80 * 1024
)

// DeviceLinkStatusRoute is the browser's status route, a long-poll when
// called with wait > 0.
const DeviceLinkStatusRoute = "/api/v1/device-links/:link_id/status"

// IsDeviceLinkLongPoll reports whether a request is a status long-poll, for
// observability.HTTPConfig.LongPoll: such requests take up to 25 seconds by
// design and must not be reported as slow.
func IsDeviceLinkLongPoll(c *gin.Context) bool {
	if c.FullPath() != DeviceLinkStatusRoute {
		return false
	}
	wait, err := strconv.Atoi(c.Query("wait"))
	return err == nil && wait > 0
}

// DeviceLinkRoutes registers QR sign-in. Creating, polling and consuming a
// link are public (the browser has no account yet) and protected by the
// poll token and rate limits; scanning, approving and rejecting need a
// primary (phone) session.
func DeviceLinkRoutes(router *gin.Engine, jwt interfaces.IJwtInterface, controller *controllers.DeviceLinkController) {
	createLimiter := services.NewKeyedRateLimiter[string](time.Minute, 10)
	consumeLimiter := services.NewKeyedRateLimiter[string](time.Minute, 10)
	phoneLimiter := services.NewKeyedRateLimiter[string](time.Minute, 20)

	links := router.Group("/api/v1/device-links")
	links.POST("",
		middleware.RateLimit(createLimiter, middleware.RateLimitByClientIP),
		limitBody(maxCreateDeviceLinkBody),
		controller.Create)
	// Status applies its own limits: one request a second per link, or one
	// long-poll at a time.
	links.GET("/:link_id/status", controller.Status)
	links.POST("/:link_id/consume",
		middleware.RateLimit(consumeLimiter, middleware.RateLimitByClientIP),
		controller.Consume)

	phone := links.Group("")
	phone.Use(
		middleware.Authentication(jwt),
		middleware.RequirePrimarySession(constant.ErrPrimaryOnly),
		middleware.RateLimit(phoneLimiter, middleware.RateLimitByUser),
	)
	phone.POST("/:link_id/scan", controller.Scan)
	phone.POST("/:link_id/approve", limitBody(maxApproveDeviceLinkBody), controller.Approve)
	phone.POST("/:link_id/reject", controller.Reject)
}

// limitBody caps the request body; reading past the cap fails the JSON
// binding, which the controller answers with 413.
func limitBody(limit int64) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		ctx.Request.Body = http.MaxBytesReader(ctx.Writer, ctx.Request.Body, limit)
		ctx.Next()
	}
}
