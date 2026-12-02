package pan

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestMoveUsesOpenAPIFields(t *testing.T) {
	client := New()
	defer client.Close()
	client.http.SetTransport(offlineRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/open/ufile/move" || r.Method != "POST" {
			t.Fatal(r.Method, r.URL.Path)
		}
		r.ParseForm()
		if r.Form.Get("file_ids") != "12" || r.Form.Get("to_cid") != "34" {
			t.Fatal(r.Form)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"state":true,"code":0}`)), Request: r}, nil
	}))
	if err := client.Move(t.Context(), "fixture", "12", "34"); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteUsesOpenAPIFields(t *testing.T) {
	client := New()
	defer client.Close()
	client.http.SetTransport(offlineRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/open/ufile/delete" || r.Method != "POST" {
			t.Fatal(r.Method, r.URL.Path)
		}
		r.ParseForm()
		if r.Form.Get("file_ids") != "12,13" || r.Form.Get("parent_id") != "10" {
			t.Fatal(r.Form)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"state":true,"code":0}`)), Request: r}, nil
	}))
	if err := client.Delete(t.Context(), "fixture", "10", "12", "13"); err != nil {
		t.Fatal(err)
	}
}
