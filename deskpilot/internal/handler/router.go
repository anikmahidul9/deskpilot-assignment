package handler

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"deskpilot/internal/models"
	"deskpilot/internal/repository"
	"deskpilot/internal/service"
)

// Backend is the minimal contract the HTTP layer needs; it allows httptest
// suites to exercise every route without a live database or simulator.
type Backend interface {
	Ping(ctx context.Context) error
	SubmitMessage(ctx context.Context, req service.SubmitRequest) (models.Message, error)
	NotifyWorkers()
	ListMessages(ctx context.Context, status string, page, limit int) ([]models.Message, int, error)
	GetMessageDetail(ctx context.Context, id string) (models.MessageDetail, error)
	Approve(ctx context.Context, id, reviewer, reason string) error
	Reject(ctx context.Context, id, reviewer, reason string) error
	ComputeStats(ctx context.Context) (repository.Stats, error)
}

// Router wires thin HTTP handlers to the service layer.
type Router struct {
	svc Backend
	log *slog.Logger
}

func NewRouter(svc Backend, log *slog.Logger) *Router {
	return &Router{svc: svc, log: log}
}

func (r *Router) Engine() *gin.Engine {
	gin.SetMode(gin.ReleaseMode)
	e := gin.New()
	e.Use(gin.Recovery(), r.requestLogger())
	e.GET("/healthz", r.Health)
	e.POST("/messages", r.SubmitMessage)
	e.GET("/messages", r.ListMessages)
	e.GET("/messages/:id", r.GetMessage)
	e.POST("/messages/:id/approve", r.ApproveMessage)
	e.POST("/messages/:id/reject", r.RejectMessage)
	e.GET("/ai/stats", r.Stats)
	return e
}

func (r *Router) requestLogger() gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()
		r.log.Info("http_request", "method", c.Request.Method, "path", c.FullPath(),
			"status", c.Writer.Status(), "latency_ms", time.Since(start).Milliseconds())
	}
}

func (r *Router) Health(c *gin.Context) {
	if err := r.svc.Ping(c.Request.Context()); err != nil {
		c.JSON(http.StatusServiceUnavailable, errorBody("db_unavailable", "database unavailable"))
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

func errorBody(code, message string) gin.H {
	return gin.H{"error": gin.H{"code": code, "message": message}}
}

func (r *Router) writeServiceError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, service.ErrDuplicate):
		c.JSON(http.StatusConflict, errorBody("duplicate_message_id", "message_id already exists"))
	case errors.Is(err, service.ErrNotFound):
		c.JSON(http.StatusNotFound, errorBody("not_found", "message not found"))
	case errors.Is(err, service.ErrInvalidInput):
		c.JSON(http.StatusBadRequest, errorBody("invalid_input", err.Error()))
	case errors.Is(err, service.ErrConflict), errors.Is(err, service.ErrApprovalDenied):
		c.JSON(http.StatusConflict, errorBody("policy_conflict", err.Error()))
	default:
		r.log.Error("internal_error", "path", c.FullPath(), "error", err.Error())
		c.JSON(http.StatusInternalServerError, errorBody("internal_error", "internal server error"))
	}
}
