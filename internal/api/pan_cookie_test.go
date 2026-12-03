package api

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/ppxb/miyabi/internal/pan"
)

type cookieLoginStub struct{ DriveManager }

func (cookieLoginStub) LoginCookie(_ context.Context, cookie, id string) (string, error) {
	if cookie != "fixture="+id || id != "42" {
		return "", pan.ErrUnauthorized
	}
	return id, nil
}
func TestPanCookieLogin(t *testing.T) {
	r := guangyaLoginRouter()
	r.POST("/cookie", panCookieLoginHandler(cookieLoginStub{}))
	for _, tt := range []struct {
		body   string
		status int
	}{{`{"cookie":"fixture=42","account_id":"42"}`, http.StatusOK}, {`{"cookie":"session=expired"}`, http.StatusUnauthorized}, {`{}`, http.StatusBadRequest}} {
		resp := postJSON(r, "/cookie", tt.body)
		if resp.Code != tt.status || strings.Contains(resp.Body.String(), "session=") || strings.Contains(resp.Body.String(), "fixture=") {
			t.Fatal("unexpected login response", resp.Code)
		}
		if resp.Code == http.StatusOK && resp.Body.String() != `{"account_id":"42"}` {
			t.Fatal("unexpected account response")
		}
	}
}
