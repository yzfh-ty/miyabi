package api

import (
	"context"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/ppxb/miyabi/internal/library"
)

type LocalScheduleManager interface {
	Config(context.Context) (library.LocalScanSchedule, error)
	Update(context.Context, library.LocalScanSchedule) error
}

func localScheduleGet(s LocalScheduleManager) gin.HandlerFunc {
	return func(c *gin.Context) { cfg, err := s.Config(c.Request.Context()); respond(c, cfg, err) }
}
func localSchedulePut(s LocalScheduleManager) gin.HandlerFunc {
	return func(c *gin.Context) {
		cfg, ok := bindJSON[library.LocalScanSchedule](c)
		if !ok {
			return
		}
		err := s.Update(c.Request.Context(), cfg)
		respond(c, cfg, err)
	}
}

// Keep old bookmarks working; settings now live in the normal data settings page.
func localSchedulePage(c *gin.Context) { c.Redirect(http.StatusTemporaryRedirect, "/settings/data") }
