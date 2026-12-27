package management

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// SetStandbyPromotion installs the service callback before routes are served.
func (h *Handler) SetStandbyPromotion(promote func()) { h.promoteStandby = promote }

// PromoteStandby enables OAuth auto-refresh on the candidate instance.
func (h *Handler) PromoteStandby(c *gin.Context) {
	if h.promoteStandby != nil {
		h.promoteStandby()
	}
	c.JSON(http.StatusOK, gin.H{"standby": false})
}
