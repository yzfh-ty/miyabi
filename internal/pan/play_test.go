package pan

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type observedMediaBody struct {
	io.Reader
	reads  int
	closed bool
}

func (body *observedMediaBody) Read(buffer []byte) (int, error) {
	body.reads++
	return body.Reader.Read(buffer)
}

func (body *observedMediaBody) Close() error {
	body.closed = true
	return nil
}

func TestOpenMediaStreamsRangeAndHeadWithoutCredentials(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		t.Run(method, func(t *testing.T) {
			client := New()
			defer client.Close()
			body := &observedMediaBody{Reader: strings.NewReader("fixture video")}
			client.media.Transport = offlineRoundTrip(func(request *http.Request) (*http.Response, error) {
				if request.Method != method || request.UserAgent() != "" || request.Header.Get("Range") != "bytes=2-5" || request.Header.Get("If-Range") != `"fixture-etag"` {
					t.Errorf("method or media headers were lost: %s %#v", request.Method, request.Header)
				}
				if request.Header.Get("Authorization") != "" || request.Header.Get("Cookie") != "" {
					t.Error("browser credentials were forwarded to the CDN")
				}
				return &http.Response{StatusCode: http.StatusPartialContent, Header: http.Header{"Content-Range": {"bytes 2-5/13"}}, Body: body, Request: request}, nil
			})
			response, err := client.OpenMedia(t.Context(), method, "https://cdn.example/video?sign=fixture", http.Header{
				"Range": {"bytes=2-5"}, "If-Range": {`"fixture-etag"`}, "Authorization": {"Bearer private"}, "Cookie": {"private=value"},
			})
			if err != nil {
				t.Fatal(err)
			}
			if body.reads != 0 || response.StatusCode != http.StatusPartialContent || response.Header.Get("Content-Range") != "bytes 2-5/13" {
				t.Fatal("OpenMedia buffered the response or lost its range status")
			}
			if client.media.Timeout != 0 {
				t.Fatal("long video transfers must not inherit the API total timeout")
			}
			response.Body.Close()
			if !body.closed {
				t.Fatal("caller could not close the upstream body")
			}
		})
	}
}

func TestMediaRequestErrorRedactsURLAndPreservesCancellation(t *testing.T) {
	client := New()
	defer client.Close()
	client.media.Transport = offlineRoundTrip(func(*http.Request) (*http.Response, error) {
		return nil, context.Canceled
	})
	_, err := client.OpenMedia(t.Context(), http.MethodGet, "https://cdn.example/video?secret=fixture", nil)
	if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "cdn.example") {
		t.Fatalf("unsafe or unrecognizable media error: %v", err)
	}
}

func TestOpenMediaPreservesEmptyUserAgentOnWire(t *testing.T) {
	for _, ua := range []string{"", "Player/1.0"} {
		t.Run(ua, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.UserAgent() != ua {
					t.Errorf("wire UA=%q want %q", r.UserAgent(), ua)
				}
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()
			client := New()
			defer client.Close()
			response, err := client.OpenMedia(t.Context(), http.MethodHead, server.URL, http.Header{"User-Agent": {ua}})
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
		})
	}
}
