package embyproxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/emby"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type stubRelay struct {
	urls      map[string]string
	err       error
	lastID    string
	lastUA    string
	callCount int
}

func (s *stubRelay) StreamURL(_ context.Context, fileID, userAgent string) (string, error) {
	s.callCount++
	s.lastID = fileID
	s.lastUA = userAgent
	if s.err != nil {
		return "", s.err
	}
	u, ok := s.urls[fileID]
	if !ok {
		return "", errors.New("not found")
	}
	return u, nil
}

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json; charset=utf-8"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func textResponse(status int, contentType, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{contentType}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestEmbyProxyRedirectsMiyabiSTRMInProcessWithClientUA(t *testing.T) {
	relay := &stubRelay{
		urls: map[string]string{
			"fid-1001": "https://cdnfhnfile.115cdn.net/direct/fid-1001.mp4?k=abc",
		},
	}
	itemsQueries := 0
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/Items") {
			itemsQueries++
			return jsonResponse(http.StatusOK, `{
				"Items": [{
					"Id": "42",
					"Path": "/media/ABP/ABP-001/ABP-001.strm",
					"MediaSources": [{
						"Id": "mediasource_42",
						"ItemId": "42",
						"Protocol": "Http",
						"Path": "http://miyabi:8080/api/strm/play/fid-1001?token=secret"
					}]
				}]
			}`), nil
		}
		return textResponse(http.StatusOK, "video/mp4", "upstream-body"), nil
	})

	proxy := New(Options{
		Config: func(context.Context) (emby.Config, error) {
			return emby.Config{ServerURL: "http://emby.internal:8096", APIKey: "emby-key"}, nil
		},
		Relay:     relay,
		Transport: transport,
	})

	for _, tc := range []struct {
		name string
		path string
		ua   string
	}{
		{"emby48_stream", "/Videos/42/stream?MediaSourceId=42&Static=true&api_key=k1", "Infuse-Direct/7.8"},
		{"emby49_prefixed", "/emby/Videos/42/stream.mp4?MediaSourceId=mediasource_42&api_key=k1", "Emby/4.9 Android"},
		{"item_download", "/emby/Items/42/Download?api_key=k1", "VidHub/1.6"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://proxy.local:8091"+tc.path, nil)
			req.Header.Set("User-Agent", tc.ua)
			rec := httptest.NewRecorder()

			proxy.ServeHTTP(rec, req)

			if rec.Code != http.StatusFound {
				t.Fatalf("status = %d, want 302 (body=%s)", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("Location"); got != "https://cdnfhnfile.115cdn.net/direct/fid-1001.mp4?k=abc" {
				t.Fatalf("Location = %q", got)
			}
			if relay.lastID != "fid-1001" || relay.lastUA != tc.ua {
				t.Fatalf("relay called with id=%q ua=%q, want fid-1001 / %q", relay.lastID, relay.lastUA, tc.ua)
			}
		})
	}
	if itemsQueries != 1 {
		t.Fatalf("expected item lookup cache hit across 3 requests, got %d queries", itemsQueries)
	}
	relay.err = domain.E(domain.KindRateLimited, "upstream limit", nil)
	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/Videos/42/stream?MediaSourceId=42&api_key=k1", nil))
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Location") != "" {
		t.Fatalf("rate-limited stream status = %d, expected 429 without redirect", rec.Code)
	}
}

func TestEmbyProxyRedirectsExternalHTTPStrmAndPreventsLoop(t *testing.T) {
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/Items") {
			id := r.URL.Query().Get("Ids")
			if id == "99" {
				return jsonResponse(http.StatusOK, `{
					"Items": [{
						"Id": "99",
						"Path": "/media/loop.strm",
						"MediaSources": [{"Id": "99", "Protocol": "Http", "Path": "http://proxy.local:8091/Videos/99/stream"}]
					}]
				}`), nil
			}
			return jsonResponse(http.StatusOK, `{
				"Items": [{
					"Id": "88",
					"Path": "/media/ext.strm",
					"MediaSources": [{"Id": "88", "Protocol": "Http", "Path": "https://115helper.example/302/pickcode123"}]
				}]
			}`), nil
		}
		return textResponse(http.StatusOK, "video/mp4", "proxied-from-emby"), nil
	})

	proxy := New(Options{
		Config: func(context.Context) (emby.Config, error) {
			return emby.Config{ServerURL: "http://emby.internal:8096", APIKey: "emby-key"}, nil
		},
		Transport: transport,
	})

	// External HTTP .strm redirects directly when caller is authenticated.
	req := httptest.NewRequest(http.MethodGet, "http://proxy.local:8091/Videos/88/stream?MediaSourceId=88&api_key=user-tok", nil)
	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "https://115helper.example/302/pickcode123" {
		t.Fatalf("external HTTP .strm: status=%d location=%q", rec.Code, rec.Header().Get("Location"))
	}

	// Self-pointing URL must NOT 302 loop; falls back to upstream Emby.
	loopReq := httptest.NewRequest(http.MethodGet, "http://proxy.local:8091/Videos/99/stream?MediaSourceId=99&api_key=user-tok", nil)
	loopRec := httptest.NewRecorder()
	proxy.ServeHTTP(loopRec, loopReq)
	if loopRec.Code != http.StatusOK || loopRec.Body.String() != "proxied-from-emby" {
		t.Fatalf("loop guard failed: status=%d body=%q", loopRec.Code, loopRec.Body.String())
	}
}

func TestEmbyProxyReadsDiskSTRMWhenEmbyReportsFilePathAndRejectsTraversal(t *testing.T) {
	localDir := t.TempDir()
	strmPath := filepath.Join(localDir, "ABP", "ABP-001", "ABP-001.strm")
	if err := os.MkdirAll(filepath.Dir(strmPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(strmPath, []byte("http://miyabi:8080/api/strm/play/fid-disk\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.strm")
	if err := os.WriteFile(outsideFile, []byte("https://evil.example/leak\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	relay := &stubRelay{urls: map[string]string{"fid-disk": "https://cdn.115.example/disk.mp4"}}
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/Items") {
			if r.URL.Query().Get("Ids") == "200" {
				return jsonResponse(http.StatusOK, `{
					"Items": [{
						"Id": "200",
						"Path": "/media/ABP/ABP-001/ABP-001.strm",
						"MediaSources": [{"Id": "200", "Protocol": "File", "Path": "/media/ABP/ABP-001/ABP-001.strm"}]
					}]
				}`), nil
			}
			// Traversal attempt outside MediaPath / LocalDir
			payload, _ := json.Marshal(embyItemsResponse{
				Items: []embyItem{{
					ID:           "201",
					Path:         outsideFile,
					MediaSources: []embyMediaSource{{ID: "201", Protocol: "File", Path: outsideFile}},
				}},
			})
			return jsonResponse(http.StatusOK, string(payload)), nil
		}
		return textResponse(http.StatusOK, "video/mp4", "upstream-fallback"), nil
	})

	proxy := New(Options{
		Config: func(context.Context) (emby.Config, error) {
			return emby.Config{
				ServerURL: "http://emby.internal:8096",
				APIKey:    "emby-key",
				MediaPath: "/media",
				LocalDir:  localDir,
			}, nil
		},
		Relay:     relay,
		Transport: transport,
	})

	req := httptest.NewRequest(http.MethodGet, "http://proxy.local:8091/Videos/200/stream?MediaSourceId=200&api_key=user-tok", nil)
	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "https://cdn.115.example/disk.mp4" {
		t.Fatalf("disk .strm resolve: status=%d location=%q", rec.Code, rec.Header().Get("Location"))
	}

	// File outside LocalDir must NOT be read; falls back to upstream Emby.
	badReq := httptest.NewRequest(http.MethodGet, "http://proxy.local:8091/Videos/201/stream?MediaSourceId=201&api_key=user-tok", nil)
	badRec := httptest.NewRecorder()
	proxy.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusOK || badRec.Body.String() != "upstream-fallback" {
		t.Fatalf("outside root .strm was read unexpectedly: status=%d location=%q", badRec.Code, badRec.Header().Get("Location"))
	}
}

func TestEmbyProxyPassesThroughLocalMediaAndHEADRequests(t *testing.T) {
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/Items") {
			return jsonResponse(http.StatusOK, `{
				"Items": [{
					"Id": "7",
					"Path": "/nas/movies/regular.mkv",
					"MediaSources": [{"Id": "7", "Protocol": "File", "Path": "/nas/movies/regular.mkv"}]
				}]
			}`), nil
		}
		return textResponse(http.StatusOK, "video/x-matroska", "local-bytes"), nil
	})
	proxy := New(Options{
		Config: func(context.Context) (emby.Config, error) {
			return emby.Config{ServerURL: "http://emby.internal:8096", APIKey: "emby-key"}, nil
		},
		Transport: transport,
	})

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		req := httptest.NewRequest(method, "http://proxy.local:8091/Videos/7/stream?MediaSourceId=7", nil)
		rec := httptest.NewRecorder()
		proxy.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s local media: status=%d, want 200", method, rec.Code)
		}
	}
}

func TestEmbyProxyRewritesPlaybackInfoForSTRMOnly(t *testing.T) {
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/Items") {
			if r.URL.Query().Get("Ids") == "50" {
				return jsonResponse(http.StatusOK, `{"Items":[{"Id":"50","Path":"/media/ABP/ABP-001/ABP-001.strm"}]}`), nil
			}
			return jsonResponse(http.StatusOK, `{"Items":[{"Id":"51","Path":"/nas/local.mkv"}]}`), nil
		}
		if r.Header.Get("Accept-Encoding") != "" {
			t.Errorf("expected Accept-Encoding stripped on PlaybackInfo proxy request, got %q", r.Header.Get("Accept-Encoding"))
		}
		return jsonResponse(http.StatusOK, `{
			"PlaySessionId": "sess-1",
			"MediaSources": [
				{
					"Id": "mediasource_50",
					"ItemId": "50",
					"Protocol": "Http",
					"Path": "http://miyabi:8080/api/strm/play/fid-50",
					"SupportsDirectPlay": false,
					"SupportsDirectStream": false,
					"SupportsTranscoding": true,
					"TranscodingUrl": "/videos/50/master.m3u8",
					"DirectStreamUrl": "/videos/50/stream.mp4?Static=true&api_key=tok123"
				},
				{
					"Id": "51",
					"ItemId": "51",
					"Protocol": "File",
					"Path": "/nas/local.mkv",
					"SupportsDirectPlay": true,
					"SupportsTranscoding": true,
					"TranscodingUrl": "/videos/51/master.m3u8"
				},
				{
					"Id": "live-1",
					"IsInfiniteStream": true,
					"SupportsTranscoding": true,
					"TranscodingUrl": "/videos/live/master.m3u8"
				}
			]
		}`), nil
	})

	proxy := New(Options{
		Config: func(context.Context) (emby.Config, error) {
			return emby.Config{ServerURL: "http://emby.internal:8096", APIKey: "emby-key"}, nil
		},
		Transport: transport,
	})

	req := httptest.NewRequest(http.MethodPost, "http://proxy.local:8091/emby/Items/50/PlaybackInfo?api_key=tok123", strings.NewReader(`{}`))
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		PlaySessionID string           `json:"PlaySessionId"`
		MediaSources  []map[string]any `json:"MediaSources"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.PlaySessionID != "sess-1" || len(out.MediaSources) != 3 {
		t.Fatalf("unexpected playback info: %+v", out)
	}
	strmSrc := out.MediaSources[0]
	if strmSrc["SupportsDirectPlay"] != true || strmSrc["SupportsDirectStream"] != true || strmSrc["SupportsTranscoding"] != false {
		t.Fatalf("strm direct flags not rewritten: %+v", strmSrc)
	}
	if _, exists := strmSrc["TranscodingUrl"]; exists {
		t.Fatalf("TranscodingUrl not removed: %+v", strmSrc)
	}
	if got := strmSrc["DirectStreamUrl"]; got != "/Videos/50/stream?MediaSourceId=mediasource_50&Static=true&api_key=tok123" {
		t.Fatalf("DirectStreamUrl = %v", got)
	}
	// Non-STRM local file and live stream must stay untouched.
	if out.MediaSources[1]["SupportsTranscoding"] != true || out.MediaSources[1]["TranscodingUrl"] != "/videos/51/master.m3u8" {
		t.Fatalf("local media source modified unexpectedly: %+v", out.MediaSources[1])
	}
	if out.MediaSources[2]["SupportsTranscoding"] != true {
		t.Fatalf("live media source modified unexpectedly: %+v", out.MediaSources[2])
	}
}

func TestEmbyProxyPatchesBaseHTMLPlayerCORS(t *testing.T) {
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return textResponse(
			http.StatusOK,
			"application/javascript",
			`function crossOrigin(mediaSource,playMethod){return mediaSource.IsRemote&&"DirectPlay"===playMethod?null:"anonymous"}`,
		), nil
	})
	proxy := New(Options{
		Config: func(context.Context) (emby.Config, error) {
			return emby.Config{ServerURL: "http://emby.internal:8096"}, nil
		},
		Transport: transport,
	})
	req := httptest.NewRequest(http.MethodGet, "http://proxy.local:8091/web/modules/htmlvideoplayer/basehtmlplayer.js", nil)
	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "return null}") {
		t.Fatalf("basehtmlplayer.js not patched: status=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestEmbyProxyReturns503WhenEmbyUnconfigured(t *testing.T) {
	proxy := New(Options{
		Config: func(context.Context) (emby.Config, error) { return emby.Config{}, nil },
	})
	req := httptest.NewRequest(http.MethodGet, "http://proxy.local:8091/web/index.html", nil)
	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d, want 503", rec.Code)
	}
}

func TestEmbyProxyEnforcesCallerAuthAndIsolatesCachePerToken(t *testing.T) {
	relay := &stubRelay{urls: map[string]string{"fid-auth": "https://cdn.115.example/secret.mp4"}}
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		token := r.URL.Query().Get("api_key")
		if token == "" {
			token = r.Header.Get("X-Emby-Token")
		}
		if token != "valid-user-token" {
			return textResponse(http.StatusUnauthorized, "text/plain", "unauthorized"), nil
		}
		if strings.HasSuffix(r.URL.Path, "/Items") {
			return jsonResponse(http.StatusOK, `{
				"Items": [{
					"Id": "77",
					"Path": "/media/ABP/ABP-077/ABP-077.strm",
					"MediaSources": [{"Id": "77", "Protocol": "Http", "Path": "http://miyabi:8080/api/strm/play/fid-auth"}]
				}]
			}`), nil
		}
		return textResponse(http.StatusOK, "video/mp4", "upstream"), nil
	})
	proxy := New(Options{
		Config: func(context.Context) (emby.Config, error) {
			return emby.Config{ServerURL: "http://emby.internal:8096", APIKey: "admin-key-must-not-leak"}, nil
		},
		Relay:     relay,
		Transport: transport,
	})

	// 1. Authenticated user warms item cache and receives 302.
	okReq := httptest.NewRequest(http.MethodGet, "http://proxy.local:8091/Videos/77/stream?api_key=valid-user-token", nil)
	okRec := httptest.NewRecorder()
	proxy.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusFound {
		t.Fatalf("valid caller status=%d, want 302", okRec.Code)
	}

	// 2. Unauthenticated request must NOT use admin key or cached item; Emby returns 401.
	anonReq := httptest.NewRequest(http.MethodGet, "http://proxy.local:8091/Items/77/Download", nil)
	anonRec := httptest.NewRecorder()
	proxy.ServeHTTP(anonRec, anonReq)
	if anonRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated caller status=%d location=%q, want 401", anonRec.Code, anonRec.Header().Get("Location"))
	}

	// 3. Different invalid token must NOT hit valid user's cache; Emby returns 401.
	badReq := httptest.NewRequest(http.MethodGet, "http://proxy.local:8091/Videos/77/stream?api_key=forged-token", nil)
	badRec := httptest.NewRecorder()
	proxy.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("forged token status=%d location=%q, want 401", badRec.Code, badRec.Header().Get("Location"))
	}
}

func TestEmbyProxyPreservesHeaderTokenInPlaybackInfoAndSkipsLocalAndEmptyURL(t *testing.T) {
	relay := &stubRelay{urls: map[string]string{"fid-empty": ""}}
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/Items") {
			if r.URL.Query().Get("Ids") == "300" {
				return jsonResponse(http.StatusOK, `{
					"Items": [{
						"Id": "300",
						"Path": "/media/local.strm",
						"MediaSources": [{"Id": "300", "Protocol": "Http", "Path": "http://miyabi:8080/api/strm/play/local-abc"}]
					}]
				}`), nil
			}
			return jsonResponse(http.StatusOK, `{
				"Items": [{
					"Id": "301",
					"Path": "/media/empty.strm",
					"MediaSources": [{"Id": "301", "Protocol": "Http", "Path": "http://miyabi:8080/api/strm/play/fid-empty"}]
				}]
			}`), nil
		}
		if strings.HasSuffix(r.URL.Path, "/PlaybackInfo") {
			return jsonResponse(http.StatusOK, `{
				"MediaSources": [
					{
						"Id": "ms-cloud",
						"ItemId": "302",
						"Protocol": "Http",
						"Path": "http://miyabi:8080/api/strm/play/fid-cloud",
						"SupportsTranscoding": true,
						"TranscodingUrl": "/videos/302/master.m3u8"
					},
					{
						"Id": "ms-local",
						"ItemId": "300",
						"Protocol": "Http",
						"Path": "http://miyabi:8080/api/strm/play/local-abc",
						"SupportsTranscoding": true,
						"TranscodingUrl": "/videos/300/master.m3u8"
					}
				]
			}`), nil
		}
		return textResponse(http.StatusOK, "video/mp4", "upstream-fallback"), nil
	})
	proxy := New(Options{
		Config: func(context.Context) (emby.Config, error) {
			return emby.Config{ServerURL: "http://emby.internal:8096"}, nil
		},
		Relay:     relay,
		Transport: transport,
	})

	// Header-only auth token on PlaybackInfo must be carried into rewritten DirectStreamUrl,
	// while local: STRM keeps transcoding enabled.
	pbReq := httptest.NewRequest(http.MethodPost, "http://proxy.local:8091/Items/302/PlaybackInfo", strings.NewReader(`{}`))
	pbReq.Header.Set("X-Emby-Authorization", `MediaBrowser Client="Emby Web", Token="hdr-tok-9"`)
	pbRec := httptest.NewRecorder()
	proxy.ServeHTTP(pbRec, pbReq)
	var pb struct {
		MediaSources []map[string]any `json:"MediaSources"`
	}
	if err := json.Unmarshal(pbRec.Body.Bytes(), &pb); err != nil {
		t.Fatal(err)
	}
	if got := pb.MediaSources[0]["DirectStreamUrl"]; got != "/Videos/302/stream?MediaSourceId=ms-cloud&Static=true&X-Emby-Token=hdr-tok-9" {
		t.Fatalf("header token lost in DirectStreamUrl: %v", got)
	}
	if pb.MediaSources[1]["SupportsTranscoding"] != true {
		t.Fatalf("local: STRM transcoding disabled unexpectedly: %+v", pb.MediaSources[1])
	}

	// local: STRM stream must pass through to Emby without calling relay.
	localReq := httptest.NewRequest(http.MethodGet, "http://proxy.local:8091/Videos/300/stream?api_key=tok", nil)
	localRec := httptest.NewRecorder()
	proxy.ServeHTTP(localRec, localReq)
	if localRec.Code != http.StatusOK || relay.callCount != 0 {
		t.Fatalf("local: STRM status=%d relayCalls=%d, want 200 / 0", localRec.Code, relay.callCount)
	}

	// Empty stream URL from relay must NOT issue 302 loop; falls back to upstream.
	emptyReq := httptest.NewRequest(http.MethodGet, "http://proxy.local:8091/Videos/301/stream?api_key=tok", nil)
	emptyRec := httptest.NewRecorder()
	proxy.ServeHTTP(emptyRec, emptyReq)
	if emptyRec.Code != http.StatusOK || emptyRec.Body.String() != "upstream-fallback" {
		t.Fatalf("empty streamURL caused redirect: status=%d location=%q", emptyRec.Code, emptyRec.Header().Get("Location"))
	}
}

func TestEmbyProxyStripsConditionalHeadersOnBaseHTMLPlayer(t *testing.T) {
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("If-None-Match") != "" || r.Header.Get("If-Modified-Since") != "" {
			t.Errorf("conditional headers were not stripped: inm=%q ims=%q", r.Header.Get("If-None-Match"), r.Header.Get("If-Modified-Since"))
		}
		resp := textResponse(
			http.StatusOK,
			"application/javascript",
			`return mediaSource.IsRemote&&"DirectPlay"===playMethod?null:"anonymous"`,
		)
		resp.Header.Set("ETag", `"v1"`)
		return resp, nil
	})
	proxy := New(Options{
		Config: func(context.Context) (emby.Config, error) {
			return emby.Config{ServerURL: "http://emby.internal:8096"}, nil
		},
		Transport: transport,
	})
	req := httptest.NewRequest(http.MethodGet, "http://proxy.local:8091/web/modules/htmlvideoplayer/basehtmlplayer.js", nil)
	req.Header.Set("If-None-Match", `"v1"`)
	req.Header.Set("If-Modified-Since", "Wed, 21 Oct 2015 07:28:00 GMT")
	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "return null") {
		t.Fatalf("patched body missing: %d %q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("ETag") != "" || rec.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("cache headers not normalized: etag=%q cc=%q", rec.Header().Get("ETag"), rec.Header().Get("Cache-Control"))
	}
}

func TestMapWindowsEmbyPathToLocal(t *testing.T) {
	root := t.TempDir()
	for _, tc := range []struct {
		remote, media string
		ok            bool
	}{
		{`d:\MOVIES\IPX\IPX-123.strm`, `D:/Movies`, true},
		{`\\server\movies\IPX\IPX-123.strm`, `//Server/Movies`, true},
		{`D:/MoviesBackup/IPX/IPX-123.strm`, `D:/Movies`, false},
		{`D:/Movies/../IPX/IPX-123.strm`, `D:/Movies`, false},
		{`/MOVIES/IPX/IPX-123.strm`, `/movies`, false},
		{`/IPX/IPX-123.strm`, `/`, true},
	} {
		got, ok := mapEmbyPathToLocal(tc.remote, tc.media, root)
		if ok != tc.ok || ok && got != filepath.Join(root, "IPX", "IPX-123.strm") {
			t.Errorf("map %q under %q: %q, %t", tc.remote, tc.media, got, ok)
		}
	}
}
