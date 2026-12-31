package api

import (
	"context"

	"github.com/gin-gonic/gin"

	"github.com/ppxb/miyabi/internal/drive"
	"github.com/ppxb/miyabi/internal/life"
)

type LifeManager interface {
	Status(context.Context) (life.Status, error)
	SyncNow(context.Context) (life.SyncResult, error)
	SetMinutes(context.Context, int) error
	Disable(context.Context, string) error
	Begin(context.Context, string) (drive.LoginSession, error)
	LoginStatus(context.Context, string, string) (drive.LoginStatus, error)
}

func registerLifeRoutes(group *gin.RouterGroup, manager LifeManager) {
	group.GET("", func(c *gin.Context) {
		status, err := manager.Status(c.Request.Context())
		respond(c, status, err)
	})
	group.PUT("", func(c *gin.Context) {
		input, ok := bindJSON[struct {
			Minutes int `json:"minutes"`
		}](c)
		if !ok {
			return
		}
		respond(c, nil, manager.SetMinutes(c.Request.Context(), input.Minutes))
	})
	group.POST("/:accountID/login", func(c *gin.Context) {
		login, err := manager.Begin(c.Request.Context(), c.Param("accountID"))
		respond(c, login, err)
	})
	group.POST("/:accountID/login/:sessionID", func(c *gin.Context) {
		status, err := manager.LoginStatus(c.Request.Context(), c.Param("accountID"), c.Param("sessionID"))
		respond(c, status, err)
	})
	group.DELETE("/:accountID", func(c *gin.Context) {
		respond(c, nil, manager.Disable(c.Request.Context(), c.Param("accountID")))
	})
}
