package pan

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/ppxb/miyabi/internal/domain"
)

func TestLifeLoginAndEventTransport(t *testing.T) {
	c := NewLifeClient()
	defer c.Close()
	ctx := t.Context()
	c.http.SetTransport(offlineRoundTrip(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("Authorization") != "" {
			t.Fatal("unexpected authorization header")
		}
		if req.URL.Host == "qrcodeapi.115.com" {
			if req.Header.Get("Cookie") != "" {
				t.Fatal("reused QR cookie")
			}
		} else if req.Header.Get("Cookie") != "fixture=monitor" {
			t.Fatal("incorrect monitor session")
		}
		var body string
		status := http.StatusOK
		switch req.URL.Path {
		case "/api/1.0/web/1.0/token/":
			body = `{"state":1,"data":{"uid":"fixture","time":1,"sign":"fixture","qrcode":"fixture"}}`
		case "/get/status/":
			body = `{"state":1,"data":{"status":2}}`
		case "/app/1.0/alipaymini/1.0/login/qrcode/":
			body = `{"state":1,"data":{"cookie":{"fixture":"monitor"}}}`
		case "/":
			body = `{"state":true,"data":{"user_id":"100"}}`
		case "/api/1.0/web/1.0/calendar/setoption":
			if req.Method != "POST" || req.FormValue("locus") != "1" || req.FormValue("open_life") != "1" {
				t.Fatal("missing life options")
			}
			body = `{"state":true}`
		case "/ios/behavior/detail":
			status = http.StatusMethodNotAllowed
		case "/behavior/detail":
			body = `{"state":true,"data":{"count":"4","list":[
 {"id":4,"update_time":"12","type":6,"file_id":"14","file_name":"Film","file_category":0},
 {"id":"3","update_time":11,"type":"2","file_id":13,"file_name":"Film.mp4","parent_id":"10"},
 {"id":3,"update_time":11,"type":2,"file_id":13},
 {"id":2,"update_time":11,"type":2,"file_id":12}]}}`
		default:
			t.Fatal("unexpected 115 request")
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Set-Cookie": {"fixture=unrelated; Path=/"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	}))
	login, code, err := c.BeginLifeLogin(ctx)
	if err != nil || code != "fixture" {
		t.Fatal("missing QR login")
	}
	if state, err := c.LoginStatus(ctx, login); err != nil || state != LoginAuthorized {
		t.Fatal("QR authorization failed")
	}
	cookie, err := c.ExchangeLifeCookie(ctx, login)
	if err != nil {
		t.Fatal("cookie exchange failed")
	}
	acct, err := c.LifeAccount(ctx, cookie)
	if err != nil || acct.ID != "100" {
		t.Fatal("account validation failed")
	}
	if err := c.EnableLife(ctx, cookie); err != nil {
		t.Fatal(err)
	}
	events, err := c.LifeEvents(ctx, cookie, LifeCursor{Time: 11, ID: 2})
	if err != nil || len(events) != 2 || events[0].ID != 3 || events[0].ParentID != "10" || events[0].FileName != "Film.mp4" || events[1].DirectoryName != "Film" {
		t.Fatalf("unexpected life batch: %+v, %v", events, err)
	}
}

func TestLifeEventFailures(t *testing.T) {
	c := NewLifeClient()
	defer c.Close()
	for _, tc := range []struct {
		body             string
		expired, limited bool
	}{
		{`{"state":false,"errNo":99}`, true, false},
		{`{"state":false,"code":"770004"}`, false, true},
		{`{"state":true,"data":{"count":5,"list":[]}}`, false, false},
	} {
		c.http.SetTransport(offlineRoundTrip(func(req *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(tc.body)), Request: req}, nil
		}))
		events, err := c.LifeEvents(t.Context(), "fixture=monitor", LifeCursor{})
		if len(events) != 0 || err == nil || errors.Is(err, ErrUnauthorized) != tc.expired || domain.IsKind(err, domain.KindRateLimited) != tc.limited {
			t.Fatalf("wrong failure classification: %v", err)
		}
	}
}
