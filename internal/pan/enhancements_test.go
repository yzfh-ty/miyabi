package pan

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDynamicUserAgentFetchesCachesAndFallsBack(t *testing.T) {
	client := New()
	defer client.Close()

	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	client.now = func() time.Time { return now }

	calls := 0
	failFetch := false
	client.ua.client = &http.Client{
		Transport: offlineRoundTrip(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.URL.Host != "appversion.115.com" || r.URL.Path != "/1.0/web/1.0/api/getMultiVer" {
				t.Fatalf("unexpected version endpoint: %s", r.URL)
			}
			if failFetch {
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody, Header: make(http.Header)}, nil
			}
			body := `{"state":true,"data":{"iOS-iPhone":{"version_code":"99.1.0"},"115wangpan_iOS":{"version_code":"99.2.0"}}}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
		}),
	}
	client.ua.url = appVersionURL

	first := client.apiUserAgent(t.Context())
	if !strings.Contains(first, "99.1.0") && !strings.Contains(first, "99.2.0") {
		t.Fatalf("expected fetched version in UA, got %q", first)
	}
	if calls != 1 {
		t.Fatalf("calls=%d want 1", calls)
	}

	// Within 1h TTL: served from cache without refetching.
	now = now.Add(30 * time.Minute)
	if second := client.apiUserAgent(t.Context()); second != first || calls != 1 {
		t.Fatalf("expected cached UA: second=%q first=%q calls=%d", second, first, calls)
	}

	// After 1h TTL with upstream failure: keeps previous UA and retries after short 5m TTL.
	now = now.Add(31 * time.Minute)
	failFetch = true
	kept := client.apiUserAgent(t.Context())
	if calls != 2 || kept != first {
		t.Fatalf("expected previous UA kept on transient failure: kept=%q first=%q calls=%d", kept, first, calls)
	}
	// After 5m retry window expires, retries and picks up fresh versions.
	now = now.Add(dynamicUAFailRetryTTL + time.Second)
	failFetch = false
	refreshed := client.apiUserAgent(t.Context())
	if calls != 3 || (!strings.Contains(refreshed, "99.1.0") && !strings.Contains(refreshed, "99.2.0")) {
		t.Fatalf("expected retry after 5m to succeed: refreshed=%q calls=%d", refreshed, calls)
	}
}

type memoryFallbackStore struct {
	mu    sync.Mutex
	items map[string]FallbackSnapshot
}

func (s *memoryFallbackStore) Load(_ context.Context, name string) (FallbackSnapshot, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.items[name]
	return v, ok, nil
}

func (s *memoryFallbackStore) Save(_ context.Context, name string, snap FallbackSnapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.items == nil {
		s.items = make(map[string]FallbackSnapshot)
	}
	s.items[name] = snap
	return nil
}

func TestFallbackStorePersistsAcrossClientRestart(t *testing.T) {
	store := &memoryFallbackStore{}
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

	c1 := New()
	defer c1.Close()
	c1.lifePageCooldown = 0
	c1.now = func() time.Time { return now }
	c1.SetFallbackStore(t.Context(), store)
	c1.http.SetTransport(offlineRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "proapi.115.com" {
			return &http.Response{StatusCode: http.StatusMethodNotAllowed, Body: http.NoBody, Header: make(http.Header)}, nil
		}
		if r.URL.Path == "/behavior/detail" {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"state":true,"data":{"count":0,"list":[]}}`)), Header: make(http.Header)}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"state":true,"cid":"20","count":1,"path":[{"cid":"20"}],"data":[{"fid":"41","cid":"20","n":"a.mp4","sta":1}]}`)), Header: make(http.Header)}, nil
	}))

	for range 3 {
		if _, err := c1.LifeEvents(t.Context(), "UID=42_a", LifeCursor{100, 1}); err != nil {
			t.Fatal(err)
		}
		if _, err := c1.List(t.Context(), "UID=42_a", "20", 0, 100); err != nil {
			t.Fatal(err)
		}
	}

	// Simulate container restart with a brand-new Client attached to the same store.
	c2 := New()
	defer c2.Close()
	c2.lifePageCooldown = 0
	c2.now = func() time.Time { return now.Add(time.Hour) }
	c2.SetFallbackStore(t.Context(), store)
	var hosts []string
	c2.http.SetTransport(offlineRoundTrip(func(r *http.Request) (*http.Response, error) {
		hosts = append(hosts, r.URL.Host)
		if r.URL.Path == "/behavior/detail" {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"state":true,"data":{"count":0,"list":[]}}`)), Header: make(http.Header)}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"state":true,"cid":"20","count":1,"path":[{"cid":"20"}],"data":[{"fid":"41","cid":"20","n":"a.mp4","sta":1}]}`)), Header: make(http.Header)}, nil
	}))
	if _, err := c2.LifeEvents(t.Context(), "UID=42_a", LifeCursor{100, 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := c2.List(t.Context(), "UID=42_a", "20", 0, 100); err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 2 || hosts[0] != "webapi.115.com" || hosts[1] != "webapi.115.com" {
		t.Fatalf("expected restored 24h webapi window for both life and list, got hosts=%v", hosts)
	}
}

func TestDirPathCacheSkipsParentListAndInvalidatesOnMutation(t *testing.T) {
	client := New()
	defer client.Close()
	const cookie = "UID=42_fixture"
	var paths []string
	client.http.SetTransport(offlineRoundTrip(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, r.URL.Path)
		switch r.URL.Path {
		case "/files/get_info":
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"state":true,"data":[{"fid":"41","cid":"21","n":"video.mkv","sta":1,"pc":"p","s":4096,"tp":123}]}`)), Header: make(http.Header)}, nil
		case "/ios/2.0/ufile/files":
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"state":true,"cid":"21","count":1,"path":[{"cid":"0","name":"根目录"},{"cid":"20","name":"媒体"},{"cid":"21","name":"子目录"}],"data":[{"fid":"41","pid":"21","fc":"1","fn":"video.mkv"}]}`)), Header: make(http.Header)}, nil
		case "/ios/files/batch_rename":
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"state":true}`)), Header: make(http.Header)}, nil
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
			return nil, nil
		}
	}))

	// First Info call misses cache and queries List(21, 0, 1).
	info1, err := client.Info(t.Context(), cookie, "41")
	if err != nil || len(info1.Path) != 3 || info1.Path[2].ID != "21" {
		t.Fatalf("first info failed: %+v, %v", info1, err)
	}
	// Second Info call hits dirPathCache and skips List completely.
	paths = nil
	info2, err := client.Info(t.Context(), cookie, "41")
	if err != nil || len(info2.Path) != 3 || info2.Path[2].ID != "21" {
		t.Fatalf("cached info failed: %+v, %v", info2, err)
	}
	if len(paths) != 1 || paths[0] != "/files/get_info" {
		t.Fatalf("expected cached Info to skip List, got requests %v", paths)
	}

	// Renaming ancestor folder "20" invalidates descendant "21", so next Info calls List again.
	if err := client.Rename(t.Context(), cookie, "20", "新媒体"); err != nil {
		t.Fatal(err)
	}
	paths = nil
	if _, err := client.Info(t.Context(), cookie, "41"); err != nil {
		t.Fatal(err)
	}
	// LifeEvents reporting external move/rename/delete (type 20) invalidates cached path too.
	client.lifePageCooldown = 0
	client.http.SetTransport(offlineRoundTrip(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, r.URL.Path)
		switch r.URL.Path {
		case "/ios/behavior/detail":
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"state":true,"data":{"count":1,"list":[{"id":"99","file_id":"20","update_time":200,"type":20}]}}`)), Header: make(http.Header)}, nil
		case "/files/get_info":
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"state":true,"data":[{"fid":"41","cid":"21","n":"video.mkv","sta":1,"pc":"p","s":4096,"tp":123}]}`)), Header: make(http.Header)}, nil
		case "/ios/2.0/ufile/files":
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"state":true,"cid":"21","count":1,"path":[{"cid":"0","name":"根目录"},{"cid":"20","name":"外改媒体"},{"cid":"21","name":"子目录"}],"data":[{"fid":"41","pid":"21","fc":"1","fn":"video.mkv"}]}`)), Header: make(http.Header)}, nil
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
			return nil, nil
		}
	}))
	if _, err := client.LifeEvents(t.Context(), cookie, LifeCursor{100, 1}); err != nil {
		t.Fatal(err)
	}
	paths = nil
	if _, err := client.Info(t.Context(), cookie, "41"); err != nil {
		t.Fatal(err)
	}
	if len(paths) != 2 || paths[0] != "/files/get_info" || paths[1] != "/ios/2.0/ufile/files" {
		t.Fatalf("expected life event to invalidate cached ancestor path, got requests %v", paths)
	}
}

func TestListFlatCopyListLatestAndIncompleteUpload(t *testing.T) {
	client := New()
	defer client.Close()
	const cookie = "UID=42_fixture"
	var seen []string
	client.http.SetTransport(offlineRoundTrip(func(r *http.Request) (*http.Response, error) {
		seen = append(seen, r.Method+" "+r.URL.Host+r.URL.Path+"?"+r.URL.RawQuery)
		switch r.URL.Host + r.URL.Path {
		case "proapi.115.com/ios/2.0/ufile/files":
			q := r.URL.Query()
			if q.Get("cur") == "0" && q.Get("nf") == "1" {
				body := `{"state":1,"cid":"10","count":"1","path":[{"cid":"0"},{"cid":"10"}],"data":[{"fid":"20","pid":"10","fc":"0","fn":"Sub"}]}`
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
			}
			if q.Get("cur") == "0" && q.Get("show_dir") == "0" {
				// File belongs to descendant dir "20" (ParentID != "10"), which flat listing must accept.
				body := `{"state":1,"cid":"10","count":"1","path":[{"cid":"0"},{"cid":"10"}],"data":[{"fid":"30","pid":"20","fc":"1","fn":"ABC-001.mp4","fs":"100","pc":"p1","fta":1}]}`
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
			}
			if q.Get("o") == "user_ptime" && q.Get("asc") == "0" {
				body := `{"state":1,"cid":"99","count":"1","path":[{"cid":"0"},{"cid":"99"}],"data":[{"fid":"88","pid":"99","fc":"1","fn":"copy.mp4","pc":"copy-pick","fta":1}]}`
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
			}
			t.Fatalf("unexpected files query: %s", r.URL.RawQuery)
		case "proapi.115.com/ios/files/copy":
			return &http.Response{StatusCode: http.StatusMethodNotAllowed, Body: http.NoBody, Header: make(http.Header)}, nil
		case "webapi.115.com/files/copy":
			if err := r.ParseForm(); err != nil || r.PostForm.Get("fid[0]") != "30" || r.PostForm.Get("pid") != "99" {
				t.Fatalf("unexpected web copy form: %v", r.PostForm)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"state":true}`)), Header: make(http.Header)}, nil
		case "proapi.115.com/android/2.0/ufile/download":
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"state":false,"error":"文件上传不完整"}`)), Header: make(http.Header)}, nil
		default:
			t.Fatalf("unexpected request: %s%s", r.URL.Host, r.URL.Path)
		}
		return nil, nil
	}))

	dirs, err := client.ListFlat(t.Context(), cookie, "10", 0, 1000, true)
	if err != nil || len(dirs.Files) != 1 || !dirs.Files[0].IsDirectory || dirs.Files[0].ID != "20" {
		t.Fatalf("flat dirs: %+v, %v", dirs, err)
	}
	files, err := client.ListFlat(t.Context(), cookie, "10", 0, 1000, false)
	if err != nil || len(files.Files) != 1 || files.Files[0].ParentID != "20" || files.Files[0].ID != "30" {
		t.Fatalf("flat files: %+v, %v", files, err)
	}
	if err := client.Copy(t.Context(), cookie, "30", "99"); err != nil {
		t.Fatalf("copy fallback failed: %v", err)
	}
	latest, err := client.ListLatest(t.Context(), cookie, "99", 1)
	if err != nil || len(latest.Files) != 1 || latest.Files[0].PickCode != "copy-pick" {
		t.Fatalf("list latest: %+v, %v", latest, err)
	}
	if _, err := client.DownloadURL(t.Context(), cookie, "copy-pick", "Player"); !errors.Is(err, ErrIncompleteUpload) {
		t.Fatalf("expected ErrIncompleteUpload, got %v", err)
	}
}
