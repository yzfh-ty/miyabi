package api

import (
	"context"

	"github.com/gin-gonic/gin"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/drive"
	"github.com/ppxb/miyabi/internal/pan"
)

type DriveManager interface {
	BeginCookieLogin(context.Context, string, string) (drive.LoginSession, error)
	LoginCookie(context.Context, string, string) (string, error)
	Accounts(context.Context) ([]drive.AccountStatus, error)
	AccountStatusFor(context.Context, string) (drive.AccountStatus, error)
	CookieLoginStatus(context.Context, string) (drive.LoginStatus, error)
	BeginGuangyaLogin(context.Context) (drive.GuangyaLoginSession, error)
	GuangyaLoginStatus(context.Context, string) (drive.LoginStatus, error)
	BeginPikPakLogin(context.Context) (drive.PikPakLoginSession, error)
	PikPakLoginStatus(context.Context, string) (drive.LoginStatus, error)
	DisconnectAccount(context.Context, string) error
	FilesFor(context.Context, string, string, int) (pan.FilePage, error)
	BindDirectories(context.Context, string, string, string, []string, *string) (domain.LibraryDirectory, error)
	ClearDirectoryForAccount(context.Context, string) error
}

type panLoginURI struct {
	ID string `uri:"id" binding:"required,uuid4"`
}

type panAccountURI struct {
	AccountID string `uri:"accountID" binding:"required"`
}

type panFilesQuery struct {
	DirectoryID string `form:"directory_id,default=0" binding:"number"`
	Page        int    `form:"page,default=1" binding:"min=1"`
}

type panDirectoryInput struct {
	ID            string   `json:"id" binding:"required,number"`
	PrescrapedIDs []string `json:"prescraped_ids,omitempty" binding:"omitempty,dive,required,number"`
	PrescrapedID  *string  `json:"prescraped_id,omitempty"`
	DownloadID    string   `json:"download_id,omitempty" binding:"omitempty,number"`
}

func panAccountsHandler(pan DriveManager) gin.HandlerFunc {
	return func(c *gin.Context) {
		accounts, err := pan.Accounts(c.Request.Context())
		if err != nil {
			c.Error(err)
			return
		}
		result := make([]panAccountStatusResponse, len(accounts))
		for i, account := range accounts {
			result[i] = accountResponse(account)
		}
		respond(c, result, nil)
	}
}

func panAccountStatusHandler(pan DriveManager) gin.HandlerFunc {
	return func(c *gin.Context) {
		uri, ok := bindURI[panAccountURI](c)
		if !ok {
			return
		}
		status, err := pan.AccountStatusFor(c.Request.Context(), uri.AccountID)
		respond(c, accountResponse(status), err)
	}
}

func panAccountFilesHandler(pan DriveManager) gin.HandlerFunc {
	return func(c *gin.Context) {
		uri, ok := bindURI[panAccountURI](c)
		if !ok {
			return
		}
		query, ok := bindQuery[panFilesQuery](c)
		if !ok {
			return
		}
		files, err := pan.FilesFor(c.Request.Context(), uri.AccountID, query.DirectoryID, query.Page)
		respond(c, filesResponse(files), err)
	}
}

func panAccountSelectDirectoryHandler(pan DriveManager) gin.HandlerFunc {
	return func(c *gin.Context) {
		uri, ok := bindURI[panAccountURI](c)
		if !ok {
			return
		}
		input, ok := bindJSON[panDirectoryInput](c)
		if !ok {
			return
		}
		directory, err := pan.BindDirectories(c.Request.Context(), uri.AccountID, input.ID, input.DownloadID, input.PrescrapedIDs, input.PrescrapedID)
		respond(c, directory, err)
	}
}

func panAccountClearDirectoryHandler(pan DriveManager) gin.HandlerFunc {
	return func(c *gin.Context) {
		uri, ok := bindURI[panAccountURI](c)
		if !ok {
			return
		}
		respond(c, nil, pan.ClearDirectoryForAccount(c.Request.Context(), uri.AccountID))
	}
}

func panAccountDisconnectHandler(pan DriveManager) gin.HandlerFunc {
	return func(c *gin.Context) {
		uri, ok := bindURI[panAccountURI](c)
		if !ok {
			return
		}
		respond(c, nil, pan.DisconnectAccount(c.Request.Context(), uri.AccountID))
	}
}

func panCookieLoginStatusHandler(pan DriveManager) gin.HandlerFunc {
	return func(c *gin.Context) {
		uri, ok := bindURI[panLoginURI](c)
		if !ok {
			return
		}
		status, err := pan.CookieLoginStatus(c.Request.Context(), uri.ID)
		respond(c, status, err)
	}
}

func panBeginGuangyaLoginHandler(pan DriveManager) gin.HandlerFunc {
	return func(c *gin.Context) {
		session, err := pan.BeginGuangyaLogin(c.Request.Context())
		respond(c, session, err)
	}
}

func panGuangyaLoginStatusHandler(pan DriveManager) gin.HandlerFunc {
	return func(c *gin.Context) {
		uri, ok := bindURI[panLoginURI](c)
		if !ok {
			return
		}
		status, err := pan.GuangyaLoginStatus(c.Request.Context(), uri.ID)
		respond(c, status, err)
	}
}

func panCookieLoginHandler(manager DriveManager) gin.HandlerFunc {
	return func(c *gin.Context) {
		input, ok := bindJSON[struct {
			Cookie    string `json:"cookie" binding:"required,max=16384"`
			AccountID string `json:"account_id"`
		}](c)
		if !ok {
			return
		}
		id, err := manager.LoginCookie(c.Request.Context(), input.Cookie, input.AccountID)
		respond(c, gin.H{"account_id": id}, err)
	}
}

func panBeginCookieLoginHandler(manager DriveManager) gin.HandlerFunc {
	return func(c *gin.Context) {
		input, ok := bindJSON[struct {
			App       string `json:"app" binding:"required"`
			AccountID string `json:"account_id"`
		}](c)
		if !ok {
			return
		}
		session, err := manager.BeginCookieLogin(c.Request.Context(), input.App, input.AccountID)
		respond(c, session, err)
	}
}

func panBeginPikPakLoginHandler(pan DriveManager) gin.HandlerFunc {
	return func(c *gin.Context) {
		session, err := pan.BeginPikPakLogin(c.Request.Context())
		respond(c, session, err)
	}
}

func panPikPakLoginStatusHandler(pan DriveManager) gin.HandlerFunc {
	return func(c *gin.Context) {
		uri, ok := bindURI[panLoginURI](c)
		if !ok {
			return
		}
		status, err := pan.PikPakLoginStatus(c.Request.Context(), uri.ID)
		respond(c, status, err)
	}
}
