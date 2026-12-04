package middleware

import (
	"errors"
	"net/http"
	"strings"

	"lechat-backend/internal/constant"
	"lechat-backend/internal/database/models"
	"lechat-backend/internal/helpers"
	"lechat-backend/internal/interfaces"
	"lechat-backend/internal/observability"
	"lechat-backend/utils"

	"github.com/gin-gonic/gin"
)

const AuthenticatedClaimsKey = "authenticatedClaims"

func Authentication(jwt interfaces.IJwtInterface) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		claims, _, ok := validateBearerToken(ctx, jwt)
		if !ok {
			return
		}
		if claims.TokenType != "" && claims.TokenType != models.TokenTypeAccess {
			utils.ErrorResponse(ctx, http.StatusUnauthorized, constant.ErrInvalidToken, nil)
			ctx.Abort()
			return
		}

		ctx.Set(AuthenticatedClaimsKey, claims)
		observability.SetGinUser(ctx, claims.UserId)
		ctx.Next()
	}
}

func RefreshAuthentication(jwt interfaces.IJwtInterface) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		claims, _, ok := validateBearerToken(ctx, jwt)
		if !ok {
			return
		}
		if claims.TokenType != models.TokenTypeRefresh {
			utils.ErrorResponse(ctx, http.StatusUnauthorized, constant.ErrInvalidRefreshToken, nil)
			ctx.Abort()
			return
		}

		ctx.Set(AuthenticatedClaimsKey, claims)
		observability.SetGinUser(ctx, claims.UserId)
		ctx.Next()
	}
}

// RequirePrimarySession lets only requests from a primary (phone) session
// through; linked (web) sessions get 403 with forbidden as the message. Use
// it after Authentication.
func RequirePrimarySession(forbidden error) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		claimsValue, _ := ctx.Get(AuthenticatedClaimsKey)
		claims, ok := claimsValue.(*models.JwtClaims)
		if !ok || claims == nil {
			utils.ErrorResponse(ctx, http.StatusUnauthorized, constant.ErrInvalidToken, nil)
			ctx.Abort()
			return
		}
		if claims.Kind() != models.SessionKindPrimary {
			utils.ErrorResponse(ctx, http.StatusForbidden, forbidden, nil)
			ctx.Abort()
			return
		}
		ctx.Next()
	}
}

func validateBearerToken(ctx *gin.Context, jwt interfaces.IJwtInterface) (*models.JwtClaims, string, bool) {
	parts := strings.Fields(ctx.GetHeader("Authorization"))
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		utils.ErrorResponse(ctx, http.StatusUnauthorized, constant.ErrInvalidToken, nil)
		ctx.Abort()
		return nil, "", false
	}

	claims, err := jwt.ValidateToken(ctx.Request.Context(), parts[1])
	if err != nil {
		if errors.Is(err, constant.ErrTokenRevocationDB) {
			utils.ErrorResponse(ctx, http.StatusInternalServerError, constant.ErrInternalServer, nil)
		} else if errors.Is(err, constant.ErrSessionRevoked) {
			// Distinct message so clients can tell "signed out from another
			// device" apart from an expired token.
			utils.ErrorResponse(ctx, http.StatusUnauthorized, constant.ErrSessionRevoked, nil)
		} else {
			utils.ErrorResponse(ctx, http.StatusUnauthorized, constant.ErrInvalidToken, nil)
		}
		ctx.Abort()
		return nil, "", false
	}
	if claims == nil {
		utils.ErrorResponse(ctx, http.StatusUnauthorized, constant.ErrInvalidToken, nil)
		ctx.Abort()
		return nil, "", false
	}
	if claims.ID == "" {
		claims.ID = helpers.TokenRevocationID(parts[1])
	}
	return claims, parts[1], true
}
