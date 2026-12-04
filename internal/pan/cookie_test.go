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
		case "proapi.115.com":
			q := r.URL.Query()
			if r.URL.Path != "/android/2.0/ufile/files" || q.Get("cid") != "20" || q.Get("offset") != "100" || q.Get("limit") != "100" {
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
	body = `{"state":1,"cid":"20","count":"105","path":[{"cid":0,"name":"根目录"},{"cid":"20","name":"媒体"}],"data":[{"fid":"30","pid":"20","fc":"0","fn":"子目录"},{"fid":"40","pid":"20","fc":"1","fn":"电影","fs":"42","pc":"pick","sha1":"sha","fta":1,"upt":"1234"}]}`
	page, err := client.CookieOperations().List(t.Context(), cookie, "20", 100, 100)
	if err != nil || !page.HasMore || page.Total != 105 || len(page.Files) != 2 || !page.Files[0].IsDirectory || page.Files[0].ID != "30" || page.Files[1].IsDirectory || !page.Files[1].Complete || page.Files[1].UploadTime != 1234 || page.Files[1].Size != 42 || page.Files[1].PickCode != "pick" || len(page.Path) != 2 {
		t.Fatal("file page mapping failed", err)
	}
	body = `{"state":1,"cid":"20","count":-1,"path":[{"cid":"20"}],"data":[]}`
	if _, err = client.CookieOperations().List(t.Context(), cookie, "20", 100, 100); err == nil {
		t.Fatal("accepted negative count")
	}
	body = `{"state":true,"cid":"20","count":1,"path":[{"cid":"20"}],"data":[{"fid":"40","pid":"99","fc":"1"}]}`
	if _, err = client.CookieOperations().List(t.Context(), cookie, "20", 100, 100); err == nil {
		t.Fatal("accepted entry outside requested directory")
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

func TestCookieListFallbackAfter405(t *testing.T) {
	client := New()
	defer client.Close()
	for _, test := range []struct {
		name, body    string
		offset, limit int
		ok            bool
	}{
		{"complete", `{"state":true,"cid":"20","count":1,"path":[{"cid":0},{"cid":"20"}],"data":[{"fid":"41","cid":"20","n":"video.mp4","s":123,"sha":"hash","pc":"pick","sta":1}]}`, 0, 100, true},
		{"partial", `{"state":true,"cid":"20","count":2,"path":[{"cid":"20"}],"data":[{"fid":"41","cid":"20"}]}`, 0, 100, false},
		{"wrong parent", `{"state":true,"cid":"20","count":1,"path":[{"cid":"20"}],"data":[{"fid":"41","cid":"21"}]}`, 0, 100, false},
		{"path probe", `{"state":true,"cid":"20","count":2,"path":[{"cid":"20"}],"data":[{"fid":"41","cid":"20","sta":1}]}`, 0, 1, true},
		{"subsequent page", ``, 100, 100, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			client.http.SetTransport(offlineRoundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Header.Get("Cookie") != "fixture=account" || r.Header.Get("Authorization") != "" || r.URL.Query().Get("cid") != "20" {
					t.Fatal("wrong directory request or authentication")
				}
				if calls == 1 {
					return &http.Response{StatusCode: 405, Header: make(http.Header), Body: http.NoBody}, nil
				}
				if r.URL.Host != "aps.115.com" || r.URL.Path != "/natsort/files.php" {
					t.Fatal("wrong natural-sort endpoint")
				}
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(test.body))}, nil
			}))
			page, err := client.CookieOperations().List(t.Context(), "fixture=account", "20", test.offset, test.limit)
			if test.ok && (err != nil || len(page.Files) != 1 || page.Files[0].ID != "41" || !page.Files[0].Complete || page.HasMore != (test.limit == 1)) || !test.ok && err == nil {
				t.Fatalf("unexpected result: %+v, %v", page, err)
			}
			if test.offset > 0 && calls != 1 {
				t.Fatal("mixed pagination order across endpoints")
			}
		})
	}
}
