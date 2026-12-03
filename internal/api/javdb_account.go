package api

import (
	"context"

	"github.com/gin-gonic/gin"
)

type JavDBAccountManager interface {
	JavDBAccountName() string
	LoginJavDB(context.Context, string, string) error
	LogoutJavDB(context.Context) error
}

func registerJavDBAccount(settings *gin.RouterGroup, account JavDBAccountManager) {
	settings.GET("/javdb", func(c *gin.Context) { respond(c, gin.H{"username": account.JavDBAccountName()}, nil) })
	settings.POST("/javdb/login", func(c *gin.Context) {
		v, ok := bindJSON[struct {
			Username string `json:"username" binding:"required"`
			Password string `json:"password" binding:"required"`
		}](c)
		if !ok {
			return
		}
		respond(c, nil, account.LoginJavDB(c.Request.Context(), v.Username, v.Password))
	})
	settings.DELETE("/javdb", func(c *gin.Context) { respond(c, nil, account.LogoutJavDB(c.Request.Context())) })
}
