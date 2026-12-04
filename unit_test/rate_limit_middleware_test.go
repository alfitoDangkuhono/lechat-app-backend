package controllers_test

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"lechat-backend/config"
	"lechat-backend/internal/api/middleware"
	"lechat-backend/internal/database/models"
	"lechat-backend/internal/services"

	"github.com/gin-gonic/gin"
)

func rateLimitedRouter(limiter *services.KeyedRateLimiter[string], key middleware.RateLimitKey, authenticated bool) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	handlers := []gin.HandlerFunc{}
	if authenticated {
		handlers = append(handlers, middleware.Authentication(&jwtStub{claims: &models.JwtClaims{UserId: 42}}))
	}
	handlers = append(handlers, middleware.RateLimit(limiter, key), func(ctx *gin.Context) { ctx.Status(http.StatusOK) })
	router.POST("/limited/:link_id", handlers...)
	return router
}

func hit(router *gin.Engine, path, remoteAddr string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, nil)
	req.RemoteAddr = remoteAddr
	req.Header.Set("Authorization", "Bearer token")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)
	return recorder
}

func TestRateLimitByClientIPReturns429WithRetryAfter(t *testing.T) {
	router := rateLimitedRouter(services.NewKeyedRateLimiter[string](time.Minute, 2), middleware.RateLimitByClientIP, false)

	for i := 0; i < 2; i++ {
		if got := hit(router, "/limited/a", "203.0.113.7:1000"); got.Code != http.StatusOK {
			t.Fatalf("request %d: %d", i, got.Code)
		}
	}
	refused := hit(router, "/limited/a", "203.0.113.7:2000")
	if refused.Code != http.StatusTooManyRequests {
		t.Fatalf("third request: %d", refused.Code)
	}
	seconds, err := strconv.Atoi(refused.Header().Get("Retry-After"))
	if err != nil || seconds < 1 || seconds > 60 {
		t.Errorf("Retry-After = %q", refused.Header().Get("Retry-After"))
	}
	if got := hit(router, "/limited/a", "198.51.100.1:1000"); got.Code != http.StatusOK {
		t.Errorf("another IP must pass, got %d", got.Code)
	}
}

func TestRateLimitByParamCountsPerLink(t *testing.T) {
	router := rateLimitedRouter(services.NewKeyedRateLimiter[string](time.Second, 1), middleware.RateLimitByParam("link_id"), false)

	if got := hit(router, "/limited/a", "203.0.113.7:1"); got.Code != http.StatusOK {
		t.Fatalf("first: %d", got.Code)
	}
	if got := hit(router, "/limited/a", "198.51.100.1:1"); got.Code != http.StatusTooManyRequests {
		t.Fatalf("same link from another IP must be limited: %d", got.Code)
	}
	if got := hit(router, "/limited/b", "203.0.113.7:1"); got.Code != http.StatusOK {
		t.Fatalf("other link: %d", got.Code)
	}
}

func TestRateLimitByUser(t *testing.T) {
	router := rateLimitedRouter(services.NewKeyedRateLimiter[string](time.Minute, 1), middleware.RateLimitByUser, true)

	if got := hit(router, "/limited/a", "203.0.113.7:1"); got.Code != http.StatusOK {
		t.Fatalf("first: %d", got.Code)
	}
	if got := hit(router, "/limited/b", "198.51.100.1:1"); got.Code != http.StatusTooManyRequests {
		t.Fatalf("same user from elsewhere must be limited: %d", got.Code)
	}
}

func TestRateLimitByUserWithoutAuthenticationIsNotCounted(t *testing.T) {
	router := rateLimitedRouter(services.NewKeyedRateLimiter[string](time.Minute, 1), middleware.RateLimitByUser, false)
	for i := 0; i < 3; i++ {
		if got := hit(router, "/limited/a", "203.0.113.7:1"); got.Code != http.StatusOK {
			t.Fatalf("request %d: %d", i, got.Code)
		}
	}
}

func TestCORSConfigAlwaysAllowsLinkTokenAndExposesRetryAfter(t *testing.T) {
	t.Setenv("CORS_ALLOW_HEADERS", "Origin,Content-Type,Accept,Authorization")
	t.Setenv("CORS_EXPOSE_HEADERS", "Content-Length")
	cors := config.LoadConfig().CORS_CONFIG
	if !containsHeader(cors.AllowHeaders, "X-Link-Token") || !containsHeader(cors.AllowHeaders, "Authorization") {
		t.Errorf("allow headers = %v", cors.AllowHeaders)
	}
	if !containsHeader(cors.ExposeHeaders, "Retry-After") || !containsHeader(cors.ExposeHeaders, "Content-Length") {
		t.Errorf("expose headers = %v", cors.ExposeHeaders)
	}

	t.Setenv("CORS_ALLOW_HEADERS", "Authorization, x-link-token ")
	headers := config.LoadConfig().CORS_CONFIG.AllowHeaders
	if len(headers) != 2 {
		t.Errorf("already-listed header must not be duplicated: %v", headers)
	}
}

func containsHeader(headers []string, want string) bool {
	for _, header := range headers {
		if header == want {
			return true
		}
	}
	return false
}
