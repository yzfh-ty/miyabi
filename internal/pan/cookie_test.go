package pan

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestCookieAccountAndFilePage(t *testing.T) {
	client := New()
	defer client.Close()
	const cookie = "session=fixture"
	body := ""
	client.http.SetTransport(offlineRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Cookie") != cookie || r.Header.Get("Authorization") != "" {
			t.Fatal("incorrect authentication method")
		}
		switch r.URL.Host {
		case "my.115.com":
			if r.URL.Query().Get("ac") != "nav" {
				t.Fatal("wrong profile endpoint")
			}
		case "webapi.115.com":
			q := r.URL.Query()
			if r.URL.Path != "/files" || q.Get("cid") != "20" || q.Get("offset") != "100" || q.Get("limit") != "100" {
				t.Fatal("wrong listing request")
			}
		default:
			t.Fatal("unexpected upstream")
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}))
	body = `{"state":1,"data":{"user_id":"9007199254740993","user_name":"fixture"}}`
	a, err := client.CookieOperations().Account(t.Context(), cookie)
	if err != nil || a.ID != "9007199254740993" || a.Name != "fixture" {
		t.Fatal("profile decoding failed", err)
	}
	body = `{"state":true,"count":"105","path":[{"cid":0,"name":"根目录"},{"cid":"20","name":"媒体"}],"data":[{"cid":"30","pid":"20","n":"子目录"},{"fid":"40","cid":20,"n":"电影","s":"42","pc":"pick","sha":"sha","sta":1,"tp":"1234"}]}`
	page, err := client.CookieOperations().List(t.Context(), cookie, "20", 100, 100)
	if err != nil || !page.HasMore || page.Total != 105 || len(page.Files) != 2 || !page.Files[0].IsDirectory || page.Files[0].ID != "30" || page.Files[1].IsDirectory || !page.Files[1].Complete || page.Files[1].UploadTime != 1234 || page.Files[1].Size != 42 || page.Files[1].PickCode != "pick" || len(page.Path) != 2 {
		t.Fatal("file page mapping failed", err)
	}
	body = `{"state":true,"count":0,"path":[{"cid":0}],"data":[]}`
	if _, err = client.CookieOperations().List(t.Context(), cookie, "20", 100, 100); err == nil {
		t.Fatal("accepted wrong directory")
	}
	body = `{"state":false,"error":"请先登录,后操作！","data":null}`
	if _, err = client.CookieOperations().Account(t.Context(), cookie); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("expected expired cookie")
	}
	body = `{"state":false,"errno":99,"data":[]}`
	if _, err = client.CookieOperations().List(t.Context(), cookie, "20", 100, 100); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("expected listing authorization failure")
	}
}
