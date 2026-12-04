package pan

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/ppxb/miyabi/internal/netx"
)

func TestFileListDecodesNumericAndStringCountsAndSizes(t *testing.T) {
	for _, test := range []struct {
		name           string
		body           string
		wantTotal      int
		wantSize       int64
		wantUploadTime int64
	}{
		{
			name:           "numeric count and size",
			body:           `{"state":true,"code":0,"cid":"123","count":42,"data":[{"fid":"f1","pid":"123","fn":"movie.mp4","fc":"1","fs":1048576,"pc":"pick1","sha1":"abc","upt":1794900979}],"path":[{"cid":"123","name":"media"}]}`,
			wantTotal:      42,
			wantSize:       1048576,
			wantUploadTime: 1794900979,
		},
		{
			name:           "string count and size",
			body:           `{"state":true,"code":0,"cid":"123","count":"99","data":[{"fid":"f2","pid":"123","fn":"movie2.mp4","fc":"1","fs":"2097152","pc":"pick2","sha1":"def","upt":"1794900100"}],"path":[{"cid":"123","name":"media"}]}`,
			wantTotal:      99,
			wantSize:       2097152,
			wantUploadTime: 1794900100,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := New()
			defer client.Close()
			client.http.SetTransport(offlineRoundTrip(func(request *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(test.body)),
					Request:    request,
				}, nil
			}))

			page, err := client.List(t.Context(), "token", "123", 0, 10)
			if err != nil {
				t.Fatalf("List error = %v", err)
			}
			if page.Total != test.wantTotal {
				t.Errorf("Total = %d, want %d", page.Total, test.wantTotal)
			}
			if len(page.Files) != 1 || page.Files[0].Size != test.wantSize {
				t.Errorf("File size = %d, want %d", page.Files[0].Size, test.wantSize)
			}
			if len(page.Files) != 1 || page.Files[0].UploadTime != test.wantUploadTime {
				t.Errorf("File upload time = %d, want %d", page.Files[0].UploadTime, test.wantUploadTime)
			}
		})
	}
}

func TestFileListDecodesCompletionStatus(t *testing.T) {
	body := `{"state":true,"code":0,"cid":"123","count":5,"data":[` +
		`{"fid":"done","pid":"123","fn":"done.mp4","fc":"1","fs":1048576,"pc":"p1","sha1":"a","upt":1794900979,"fta":1},` +
		`{"fid":"writing","pid":"123","fn":"writing.mp4","fc":"1","fs":1048576,"pc":"p2","sha1":"b","upt":1794900980,"fta":0},` +
		`{"fid":"pending","pid":"123","fn":"pending.mp4","fc":"1","fs":1048576,"pc":"p3","sha1":"c","upt":1794900980,"fta":2},` +
		`{"fid":"missing","pid":"123","fn":"missing.mp4","fc":"1","fs":1048576,"pc":"p4","sha1":"d","upt":1794900980},` +
		`{"fid":"null","pid":"123","fn":"null.mp4","fc":"1","fs":1048576,"pc":"p5","sha1":"e","upt":1794900980,"fta":null}` +
		`],"path":[{"cid":"123","name":"media"}]}`
	client := New()
	defer client.Close()
	client.http.SetTransport(offlineRoundTrip(func(request *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    request,
		}, nil
	}))

	page, err := client.List(t.Context(), "token", "123", 0, 10)
	if err != nil {
		t.Fatalf("List error = %v", err)
	}
	if len(page.Files) != 5 {
		t.Fatalf("files = %d, want 5", len(page.Files))
	}
	if !page.Files[0].Complete {
		t.Errorf("fta=1 file should be complete")
	}
	for _, entry := range page.Files[1:] {
		if entry.Complete {
			t.Errorf("%s file should be incomplete", entry.ID)
		}
	}
}

func TestClientRetryPolicy(t *testing.T) {
	t.Run("POST does not retry on network error", func(t *testing.T) {
		client := New()
		defer client.Close()

		var calls int
		transport := client.http.GetClient().Transport.(*netx.ThrottleTransport)
		transport.Base = offlineRoundTrip(func(*http.Request) (*http.Response, error) {
			calls++
			return nil, io.ErrUnexpectedEOF
		})

		err := client.Move(t.Context(), "fixture=auth", "41", "20")
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if calls != 1 {
			t.Fatalf("expected POST to not retry on error (calls = %d, want 1)", calls)
		}
	})

	t.Run("GET retries on network error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			client := New()
			defer client.Close()

			var calls int
			transport := client.http.GetClient().Transport.(*netx.ThrottleTransport)
			transport.Base = offlineRoundTrip(func(request *http.Request) (*http.Response, error) {
				calls++
				if calls < 3 {
					return nil, io.ErrUnexpectedEOF
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"state":true,"code":0,"cid":"1","count":0,"data":[],"path":[{"cid":"1","name":"root"}]}`)),
					Request:    request,
				}, nil
			})

			_, err := client.List(t.Context(), "token", "1", 0, 10)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if calls != 3 {
				t.Fatalf("expected GET to retry (calls = %d, want 3)", calls)
			}
		})
	})

	t.Run("POST retries on 429", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			client := New()
			defer client.Close()

			var calls int
			transport := client.http.GetClient().Transport.(*netx.ThrottleTransport)
			transport.Base = offlineRoundTrip(func(request *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return &http.Response{
						StatusCode: http.StatusTooManyRequests,
						Header:     http.Header{"Retry-After": {"0"}},
						Body:       io.NopCloser(strings.NewReader(`too many requests`)),
						Request:    request,
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"state":true}`)),
					Request:    request,
				}, nil
			})

			err := client.Move(t.Context(), "fixture=auth", "41", "20")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if calls != 2 {
				t.Fatalf("expected POST to retry on 429 (calls = %d, want 2)", calls)
			}
		})
	})
}
