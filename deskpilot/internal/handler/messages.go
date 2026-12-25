package handler

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"deskpilot/internal/models"
	"deskpilot/internal/service"
)

func decodeStrict(c *gin.Context, dst any) error {
	dec := json.NewDecoder(c.Request.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err == nil {
		return service.ErrInvalidInput
	}
	return nil
}

// SubmitMessage handles POST /messages. It validates, persists and notifies the
// worker pool, returning 202 without waiting for AI processing.
func (r *Router) SubmitMessage(c *gin.Context) {
	var req service.SubmitRequest
	if err := decodeStrict(c, &req); err != nil {
		c.JSON(http.StatusBadRequest, errorBody("invalid_input", "malformed request body"))
		return
	}
	msg, err := r.svc.SubmitMessage(c.Request.Context(), req)
	if err != nil {
		r.writeServiceError(c, err)
		return
	}
	r.svc.NotifyWorkers()
	c.JSON(http.StatusAccepted, gin.H{"message_id": msg.ID, "status": msg.Status})
}

// ListMessages handles GET /messages with status/outcome filtering and pagination.
func (r *Router) ListMessages(c *gin.Context) {
	status := c.Query("status")
	if status != "" {
		switch status {
		case models.StatusQueued, models.StatusRunning, models.StatusAwaitingApproval, models.StatusTerminal:
		default:
			c.JSON(http.StatusBadRequest, errorBody("invalid_input", "unknown status filter"))
			return
		}
	}
	page, err := strconv.Atoi(c.DefaultQuery("page", "1"))
	if err != nil || page < 1 {
		c.JSON(http.StatusBadRequest, errorBody("invalid_input", "page must be a positive integer"))
		return
	}
	limit, err := strconv.Atoi(c.DefaultQuery("limit", "20"))
	if err != nil || limit < 1 || limit > 100 {
		c.JSON(http.StatusBadRequest, errorBody("invalid_input", "limit must be 1..100"))
		return
	}
	msgs, total, err := r.svc.ListMessages(c.Request.Context(), status, page, limit)
	if err != nil {
		r.writeServiceError(c, err)
		return
	}
	totalPages := (total + limit - 1) / limit
	c.JSON(http.StatusOK, gin.H{
		"data": msgs,
		"pagination": gin.H{
			"page": page, "limit": limit, "total": total, "total_pages": totalPages,
		},
	})
}

// GetMessage handles GET /messages/:id with the full audit view.
func (r *Router) GetMessage(c *gin.Context) {
	detail, err := r.svc.GetMessageDetail(c.Request.Context(), c.Param("id"))
	if err != nil {
		r.writeServiceError(c, err)
		return
	}
	c.JSON(http.StatusOK, detail)
}

type reviewRequest struct {
	Reviewer string `json:"reviewer"`
	Reason   string `json:"reason"`
}

func (r *Router) ApproveMessage(c *gin.Context) {
	var req reviewRequest
	if err := decodeStrict(c, &req); err != nil {
		c.JSON(http.StatusBadRequest, errorBody("invalid_input", "malformed request body"))
		return
	}
	if err := r.svc.Approve(c.Request.Context(), c.Param("id"), req.Reviewer, req.Reason); err != nil {
		r.writeServiceError(c, err)
		return
	}
	detail, err := r.svc.GetMessageDetail(c.Request.Context(), c.Param("id"))
	if err != nil {
		r.writeServiceError(c, err)
		return
	}
	c.JSON(http.StatusOK, detail)
}

func (r *Router) RejectMessage(c *gin.Context) {
	var req reviewRequest
	if err := decodeStrict(c, &req); err != nil {
		c.JSON(http.StatusBadRequest, errorBody("invalid_input", "malformed request body"))
		return
	}
	if err := r.svc.Reject(c.Request.Context(), c.Param("id"), req.Reviewer, req.Reason); err != nil {
		r.writeServiceError(c, err)
		return
	}
	detail, err := r.svc.GetMessageDetail(c.Request.Context(), c.Param("id"))
	if err != nil {
		r.writeServiceError(c, err)
		return
	}
	c.JSON(http.StatusOK, detail)
}
