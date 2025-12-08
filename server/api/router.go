package api

import (
	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/qubitquilt/supacontrol/server/internal/auth"
	"github.com/qubitquilt/supacontrol/server/internal/db"
)

// SetupRouter configures all routes for the API
func SetupRouter(e *echo.Echo, handler *Handler, authService *auth.Service, dbClient *db.Client) {
	// Middleware (order matters!)
	e.Use(CorrelationIDMiddleware()) // Add request ID first
	e.Use(MetricsMiddleware())       // Record metrics for all requests
	e.Use(middleware.Logger())       // Log after correlation ID is set
	e.Use(middleware.Recover())      // Recover from panics
	e.Use(middleware.CORS())         // CORS headers

	// Public routes
	e.GET("/healthz", handler.HealthCheck)
	e.GET("/metrics", echo.WrapHandler(promhttp.Handler())) // Prometheus metrics endpoint
	e.POST("/api/v1/auth/login", handler.Login)

	// Authenticated routes
	api := e.Group("/api/v1")
	api.Use(AuthMiddleware(authService, dbClient))

	// Auth endpoints
	api.GET("/auth/me", handler.GetAuthMe)
	api.POST("/auth/api-keys", handler.CreateAPIKey)
	api.GET("/auth/api-keys", handler.ListAPIKeys)
	api.DELETE("/auth/api-keys/:id", handler.DeleteAPIKey)

	// Instance endpoints (require Kubernetes access)
	instanceGroup := api.Group("/instances", handler.K8sRequired)
	instanceGroup.POST("", handler.CreateInstance)
	instanceGroup.GET("", handler.ListInstances)
	instanceGroup.GET("/:name", handler.GetInstance)
	instanceGroup.DELETE("/:name", handler.DeleteInstance)

	// Instance lifecycle endpoints
	instanceGroup.POST("/:name/start", handler.StartInstance)
	instanceGroup.POST("/:name/stop", handler.StopInstance)
	instanceGroup.POST("/:name/restart", handler.RestartInstance)
	instanceGroup.GET("/:name/logs", handler.GetLogs)
}
