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
			if r.URL.Path != "/ios/2.0/ufile/files" || q.Get("cid") != "20" || q.Get("offset") != "100" || q.Get("limit") != "100" {
				t.Fatal("wrong listing request")
			}
		default:
			t.Fatal("unexpected upstream")
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}))
	body = `{"state":1,"data":{"user_id":"9007199254740993","user_name":"fixture"}}`
	a, err := client.Account(t.Context(), cookie)
	if err != nil || a.ID != "9007199254740993" || a.Name != "fixture" {
		t.Fatal("profile decoding failed", err)
	}
	body = `{"state":1,"cid":"20","count":"105","path":[{"cid":0,"name":"根目录"},{"cid":"20","name":"媒体"}],"data":[{"fid":"30","pid":"20","fc":"0","fn":"子目录"},{"fid":"40","pid":"20","fc":"1","fn":"电影","fs":"42","pc":"pick","sha1":"sha","fta":1,"upt":"1234"}]}`
	page, err := client.List(t.Context(), cookie, "20", 100, 100)
	if err != nil || !page.HasMore || page.Total != 105 || len(page.Files) != 2 || !page.Files[0].IsDirectory || page.Files[0].ID != "30" || page.Files[1].IsDirectory || !page.Files[1].Complete || page.Files[1].UploadTime != 1234 || page.Files[1].Size != 42 || page.Files[1].PickCode != "pick" || len(page.Path) != 2 {
		t.Fatal("file page mapping failed", err)
	}
	body = `{"state":1,"cid":"20","count":-1,"path":[{"cid":"20"}],"data":[]}`
	if _, err = client.List(t.Context(), cookie, "20", 100, 100); err == nil {
		t.Fatal("accepted negative count")
	}
	body = `{"state":true,"cid":"20","count":1,"path":[{"cid":"20"}],"data":[{"fid":"40","pid":"99","fc":"1"}]}`
	if _, err = client.List(t.Context(), cookie, "20", 100, 100); err == nil {
		t.Fatal("accepted entry outside requested directory")
	}
	body = `{"state":true,"count":0,"path":[{"cid":0}],"data":[]}`
	if _, err = client.List(t.Context(), cookie, "20", 100, 100); err == nil {
		t.Fatal("accepted wrong directory")
	}
	body = `{"state":false,"error":"请先登录,后操作！","data":null}`
	if _, err = client.Account(t.Context(), cookie); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("expected expired cookie")
	}
	body = `{"state":false,"errno":99,"data":[]}`
	if _, err = client.List(t.Context(), cookie, "20", 100, 100); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("expected listing authorization failure")
	}
}

func TestCookieListFallbackAfter405(t *testing.T) {
	t.Run("webapi fallback with multi-page continuity", func(t *testing.T) {
		client := New()
		defer client.Close()
		var calls []string
		client.http.SetTransport(offlineRoundTrip(func(r *http.Request) (*http.Response, error) {
			calls = append(calls, r.URL.Host+r.URL.Path)
			if r.URL.Host == "proapi.115.com" {
				return &http.Response{StatusCode: http.StatusMethodNotAllowed, Header: make(http.Header), Body: http.NoBody}, nil
			}
			if r.URL.Host != "webapi.115.com" || r.URL.Path != "/files" {
				t.Fatalf("unexpected fallback endpoint %s%s", r.URL.Host, r.URL.Path)
			}
			body := `{"state":true,"cid":"20","count":2,"path":[{"cid":0},{"cid":"20"}],"data":[{"fid":"41","cid":"20","n":"a.mp4","s":123,"sha":"hash","pc":"pick1","sta":1}]}`
			if r.URL.Query().Get("offset") == "1" {
				body = `{"state":true,"cid":"20","count":2,"path":[{"cid":0},{"cid":"20"}],"data":[{"fid":"42","cid":"20","n":"b.mp4","s":456,"sha":"hash2","pc":"pick2","sta":1}]}`
			}
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
		}))
		page0, err := client.List(t.Context(), "fixture=account", "20", 0, 2)
		if err != nil || !page0.HasMore || len(page0.Files) != 1 || page0.Files[0].ID != "41" {
			t.Fatalf("unexpected page0: %+v, %v", page0, err)
		}
		page1, err := client.List(t.Context(), "fixture=account", "20", 1, 2)
		if err != nil || page1.HasMore || len(page1.Files) != 1 || page1.Files[0].ID != "42" {
			t.Fatalf("unexpected page1: %+v, %v", page1, err)
		}
		// Page 0 fell back proapi -> webapi; page 1 stayed directly on webapi without hitting proapi.
		if len(calls) != 3 || calls[0] != "proapi.115.com/ios/2.0/ufile/files" || calls[1] != "webapi.115.com/files" || calls[2] != "webapi.115.com/files" {
			t.Fatalf("unexpected call sequence: %v", calls)
		}
	})

	t.Run("limit=1 probe does not trip 24h fallback on single 405", func(t *testing.T) {
		client := New()
		defer client.Close()
		var calls []string
		pro405 := true
		client.http.SetTransport(offlineRoundTrip(func(r *http.Request) (*http.Response, error) {
			calls = append(calls, r.URL.Host)
			if r.URL.Host == "proapi.115.com" && pro405 {
				return &http.Response{StatusCode: http.StatusMethodNotAllowed, Header: make(http.Header), Body: http.NoBody}, nil
			}
			body := `{"state":true,"cid":"20","count":5,"path":[{"cid":"20"}],"data":[{"fid":"41","cid":"20","n":"a.mp4","sta":1}]}`
			if r.URL.Host == "proapi.115.com" {
				body = `{"state":1,"cid":"20","count":"5","path":[{"cid":"20"}],"data":[{"fid":"41","pid":"20","fc":"1","fn":"a.mp4","fta":1}]}`
			}
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
		}))
		if _, err := client.List(t.Context(), "fixture=account", "20", 0, 1); err != nil {
			t.Fatal(err)
		}
		pro405 = false
		if _, err := client.List(t.Context(), "fixture=account", "20", 0, 1); err != nil {
			t.Fatal(err)
		}
		if len(calls) != 3 || calls[0] != "proapi.115.com" || calls[1] != "webapi.115.com" || calls[2] != "proapi.115.com" {
			t.Fatalf("expected second probe to still try proapi, got %v", calls)
		}
	})

	t.Run("webapi natural-sort errno 20130827 falls back to aps", func(t *testing.T) {
		client := New()
		defer client.Close()
		var hosts []string
		client.http.SetTransport(offlineRoundTrip(func(r *http.Request) (*http.Response, error) {
			hosts = append(hosts, r.URL.Host)
			switch r.URL.Host {
			case "proapi.115.com":
				return &http.Response{StatusCode: http.StatusMethodNotAllowed, Header: make(http.Header), Body: http.NoBody}, nil
			case "webapi.115.com":
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"state":false,"errNo":20130827}`))}, nil
			case "aps.115.com":
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"state":true,"cid":"20","count":1,"path":[{"cid":"20"}],"data":[{"fid":"41","cid":"20","n":"a.mp4","sta":1}]}`))}, nil
			default:
				t.Fatalf("unexpected host %s", r.URL.Host)
				return nil, nil
			}
		}))
		page, err := client.List(t.Context(), "fixture=account", "20", 0, 100)
		if err != nil || len(page.Files) != 1 || len(hosts) != 3 || hosts[2] != "aps.115.com" {
			t.Fatalf("natural-sort fallback failed: page=%+v hosts=%v err=%v", page, hosts, err)
		}
	})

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
		t.Run("aps "+test.name, func(t *testing.T) {
			client := New()
			defer client.Close()
			calls := 0
			client.http.SetTransport(offlineRoundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Header.Get("Cookie") != "fixture=account" || r.Header.Get("Authorization") != "" || r.URL.Query().Get("cid") != "20" {
					t.Fatal("wrong directory request or authentication")
				}
				if calls == 1 || (test.offset == 0 && calls == 2) {
					return &http.Response{StatusCode: 405, Header: make(http.Header), Body: http.NoBody}, nil
				}
				if r.URL.Host != "aps.115.com" || r.URL.Path != "/natsort/files.php" {
					t.Fatal("wrong natural-sort endpoint")
				}
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(test.body))}, nil
			}))
			page, err := client.List(t.Context(), "fixture=account", "20", test.offset, test.limit)
			if test.ok && (err != nil || len(page.Files) != 1 || page.Files[0].ID != "41" || !page.Files[0].Complete || page.HasMore != (test.limit == 1)) || !test.ok && err == nil {
				t.Fatalf("unexpected result: %+v, %v", page, err)
			}
			if test.offset > 0 && calls != 1 {
				t.Fatal("mixed pagination order across endpoints")
			}
		})
	}
}
