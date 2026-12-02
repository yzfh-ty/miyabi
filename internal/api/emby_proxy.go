package api

import (
	"context"

	"github.com/gin-gonic/gin"
	"github.com/ppxb/miyabi/internal/embyproxy"
)

// EmbyProxyManager defines the contract for reading and updating the built-in
// Emby 302 reverse proxy settings and runtime listener.
type EmbyProxyManager interface {
	Status(context.Context) (embyproxy.Status, error)
	Update(context.Context, embyproxy.Settings) (embyproxy.Status, error)
}

func embyProxyStatusHandler(manager EmbyProxyManager) gin.HandlerFunc {
	return func(c *gin.Context) {
		status, err := manager.Status(c.Request.Context())
		respond(c, status, err)
	}
}

func embyProxyUpdateHandler(manager EmbyProxyManager) gin.HandlerFunc {
	return func(c *gin.Context) {
		cfg, ok := bindJSON[embyproxy.Settings](c)
		if !ok {
			return
		}
		status, err := manager.Update(c.Request.Context(), cfg)
		respond(c, status, err)
	}
}
