package handler

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// Stats handles GET /ai/stats with explicit metric definitions and denominators.
func (r *Router) Stats(c *gin.Context) {
	st, err := r.svc.ComputeStats(c.Request.Context())
	if err != nil {
		r.writeServiceError(c, err)
		return
	}
	c.JSON(http.StatusOK, st)
}
