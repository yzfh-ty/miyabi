package javdb

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ppxb/miyabi/internal/domain"
	"golang.org/x/time/rate"
)

func TestLoginAndCategorySession(t *testing.T) {
	const token = "fixture-session"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" {
			t.Error("login cookies escaped their request")
		}
		switch r.URL.Path {
		case "/api/v1/sessions":
			http.SetCookie(w, &http.Cookie{Name: "login-side-effect", Value: "fixture", Path: "/"})
			if r.Method != "POST" || r.FormValue("username") != "tester" || r.FormValue("password") != " exact password " || r.Header.Get("jdsignature") == "" || r.Header.Get("Authorization") != "" {
				t.Error("unexpected login request")
			}
			fmt.Fprint(w, `{"success":1,"data":{"access_token":"fixture-session"}}`)
		case "/api/v2/search", "/api/v4/movies/fixture":
			if r.Header.Get("Authorization") != "Bearer "+token {
				t.Error("missing official session")
			}
			if r.URL.Path == "/api/v2/search" {
				if r.URL.Query().Get("q") == "ABP-999" {
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				if r.URL.Query().Get("q") == "SSIS-001" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				if r.URL.Query().Get("q") != "ABP-123" {
					t.Error("unexpected search query")
				}
				fmt.Fprint(w, `{"success":1,"data":{"movies":[{"id":"other","number":"ABP-124","score":"unreadable"},{"id":"fixture","number":"ABP-123"}]}}`)
			} else {
				fmt.Fprint(w, `{"success":1,"data":{"movie":{"id":"fixture","number":"ABP-123","title":"Fixture"}}}`)
			}
		case "/search":
			if r.URL.Query().Get("q") != "SSIS-001" {
				t.Error("unexpected fallback to anonymous search")
			}
			if r.Header.Get("Authorization") != "" {
				t.Error("official session escaped to anonymous search")
			}
			fmt.Fprint(w, webSearchSample)
		case "/api/v2/tags", "/api/v1/movies/tags":
			if r.Header.Get("Authorization") != "Bearer "+token {
				t.Error("missing session")
			}
			fmt.Fprint(w, `{"success":1,"data":{"tags":[],"movies":[]}}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()
	old := webBaseURL
	webBaseURL = server.URL
	t.Cleanup(func() { webBaseURL = old })
	mirrorCalls := 0
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mirrorCalls++
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("credentials sent to mirror")
		}
		fmt.Fprint(w, `{"success":1,"data":{"tags":[],"movies":[]}}`)
	}))
	defer mirror.Close()
	c, err := New(Options{DeviceUUID: "00000000-0000-4000-8000-000000000001", CachedHost: mirror.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.limiter = rate.NewLimiter(rate.Inf, 1)
	v, err := c.ExchangeLogin(t.Context(), " tester ", " exact password ")
	if err != nil || v != token {
		t.Fatalf("login: %v", err)
	}
	c.SetCategorySession(v)
	if _, err = c.Tags(t.Context(), domain.ZoneCensored); err != nil {
		t.Fatal(err)
	}
	if _, err = c.Browse(t.Context(), domain.BrowseOptions{Zone: domain.ZoneCensored, Page: 1, Limit: 20, Sort: "release", Order: "desc"}); err != nil {
		t.Fatal(err)
	}
	id, err := c.ResolveMovieID(t.Context(), "ABP-123")
	if err != nil || id != "fixture" {
		t.Fatalf("authenticated search = %q, %v", id, err)
	}
	c.webFallback.Store(true)
	detail, err := c.MovieDetail(t.Context(), id)
	if err != nil || detail.Code != "ABP-123" || detail.Title != "Fixture" {
		t.Fatalf("authenticated detail = %+v, %v", detail, err)
	}
	id, err = c.ResolveMovieID(t.Context(), "SSIS-001")
	if err != nil || id != "ZY5eq" {
		t.Fatalf("search after authentication rejection = %q, %v", id, err)
	}
	c.SetCategorySession("")
	if _, err = c.Tags(t.Context(), domain.ZoneCensored); err != nil {
		t.Fatal(err)
	}
	c.SetCategorySession(v)
	if _, err = c.ResolveMovieID(t.Context(), "ABP-999"); err == nil {
		t.Fatal("authenticated search must return the upstream rate limit")
	}
	if mirrorCalls != 1 {
		t.Fatalf("anonymous mirror calls=%d", mirrorCalls)
	}
}
