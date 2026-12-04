package routes

import (
	"lechat-backend/internal/api/controllers"
	"lechat-backend/internal/api/middleware"
	"lechat-backend/internal/constant"
	"lechat-backend/internal/interfaces"

	"github.com/gin-gonic/gin"
)

// DeviceRoutes registers the device list (any session) and signing browsers
// out (the phone only).
func DeviceRoutes(router *gin.Engine, jwt interfaces.IJwtInterface, controller *controllers.DeviceController) {
	devices := router.Group("/api/v1/devices")
	devices.Use(middleware.Authentication(jwt))
	devices.GET("", controller.List)

	phone := devices.Group("")
	phone.Use(middleware.RequirePrimarySession(constant.ErrPrimaryOnlySignOut))
	// The static route is registered before the parameter one, which also
	// validates its id, so "linked" never reaches Remove.
	phone.DELETE("/linked", controller.RemoveLinked)
	phone.DELETE("/:session_id", controller.Remove)
}
