package middleware

import (
	"math"
	"net/http"
	"strconv"

	"lechat-backend/internal/constant"
	"lechat-backend/internal/database/models"
	"lechat-backend/internal/services"
	"lechat-backend/utils"

	"github.com/gin-gonic/gin"
)

// RateLimitKey picks what a request is counted under; returning "" lets the
// request through uncounted.
type RateLimitKey func(ctx *gin.Context) string

// RateLimit refuses a request with 429 and a Retry-After header (whole
// seconds) once its key has used up limiter's allowance.
func RateLimit(limiter *services.KeyedRateLimiter[string], key RateLimitKey) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		k := key(ctx)
		if k == "" {
			ctx.Next()
			return
		}
		allowed, retryAfter := limiter.Reserve(k)
		if !allowed {
			seconds := int(math.Ceil(retryAfter.Seconds()))
			if seconds < 1 {
				seconds = 1
			}
			ctx.Header("Retry-After", strconv.Itoa(seconds))
			utils.ErrorResponse(ctx, http.StatusTooManyRequests, constant.ErrRateLimited, nil)
			ctx.Abort()
			return
		}
		ctx.Next()
	}
}

// RateLimitByClientIP counts requests per client address (as resolved with
// the router's trusted proxies).
func RateLimitByClientIP(ctx *gin.Context) string {
	return "ip:" + ctx.ClientIP()
}

// RateLimitByUser counts requests per authenticated user; use it after
// Authentication.
func RateLimitByUser(ctx *gin.Context) string {
	claimsValue, _ := ctx.Get(AuthenticatedClaimsKey)
	claims, ok := claimsValue.(*models.JwtClaims)
	if !ok || claims == nil || claims.UserId == 0 {
		return ""
	}
	return "user:" + strconv.FormatUint(uint64(claims.UserId), 10)
}

// RateLimitByParam counts requests per value of a path parameter, e.g. a
// device-link id.
func RateLimitByParam(name string) RateLimitKey {
	return func(ctx *gin.Context) string {
		value := ctx.Param(name)
		if value == "" {
			return ""
		}
		return name + ":" + value
	}
}
