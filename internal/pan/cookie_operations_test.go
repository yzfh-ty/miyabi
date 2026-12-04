package pan

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
)

// Emulate the upstream side with an ephemeral RSA key. The real service's
// private key is neither needed nor available to the test.
func cookieReply(t *testing.T, key *rsa.PrivateKey, jsonText string) string {
	t.Helper()
	seed := []byte("response-fixture!")[:16]
	mask := make([]byte, 12)
	for i := range mask {
		mask[i] = (seed[i] + cookieResponseTable[i]) ^ cookieResponseTable[11-i]
	}
	data := []byte(jsonText)
	cookieXOR(data, cookieZeroSeedMask)
	slices.Reverse(data)
	cookieXOR(data, mask)
	data = append(slices.Clone(seed), data...)
	var out []byte
	for len(data) > 0 {
		n := min(len(data), 117)
		block := bytes.Repeat([]byte{255}, 128)
		block[0] = 0
		block[1] = 1
		block[127-n] = 0
		copy(block[128-n:], data[:n])
		x := new(big.Int).SetBytes(block)
		x.Exp(x, key.D, key.N)
		out = append(out, x.FillBytes(block)...)
		data = data[n:]
	}
	return base64.StdEncoding.EncodeToString(out)
}

func TestCookieMediaAndOfflineProtocol(t *testing.T) {
	// The RSA parameters are shared by the wire encoder and decoder. This test
	// runs serially and restores the real public modulus before returning.
	key, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	previous := cookieRSAModulus
	cookieRSAModulus = key.N
	t.Cleanup(func() { cookieRSAModulus = previous })
	client := New()
	defer client.Close()
	c := client
	const cookie = "UID=42_fixture"
	ctx := t.Context()
	client.http.SetTransport(offlineRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Cookie") != cookie || r.Header.Get("Authorization") != "" {
			t.Fatal("wrong authorization on cookie request")
		}
		var response string
		switch r.URL.Host + r.URL.Path {
		case "proapi.115.com/app/chrome/downurl", "proapi.115.com/android/2.0/ufile/download", "proapi.115.com/android/2.0/video/play", "clouddownload.115.com/lixianssp/":
			if r.Method != "POST" {
				t.Fatal("expected POST")
			}
			cipher, err := base64.StdEncoding.DecodeString(r.FormValue("data"))
			if err != nil || len(cipher) == 0 || len(cipher)%128 != 0 {
				t.Fatal("invalid encoded form")
			}
			var body []byte
			for len(cipher) > 0 {
				block, err := rsa.DecryptPKCS1v15(rand.Reader, key, cipher[:128])
				if err != nil {
					t.Fatal(err)
				}
				body = append(body, block...)
				cipher = cipher[128:]
			}
			body = body[16:]
			cookieXOR(body, cookieRequestMask)
			slices.Reverse(body)
			cookieXOR(body, cookieZeroSeedMask)
			var params map[string]string
			if err = json.Unmarshal(body, &params); err != nil {
				t.Fatal(err)
			}
			var data string
			switch r.URL.Path {
			case "/app/chrome/downurl":
				if params["pickcode"] != "one,two,three" {
					t.Fatal("incorrect batch parameters")
				}
				data = `{"3":{"url":{"url":"https://fixture.invalid/three"}},"1":{"url":{"url":"https://fixture.invalid/one"}}}`
			case "/android/2.0/ufile/download":
				if params["pick_code"] != "pick" || params["user_id"] != "42" || (r.UserAgent() != "Player" && r.UserAgent() != MediaUserAgent) {
					t.Fatal("incorrect download parameters")
				}
				data = `{"url":"https://fixture.invalid/video"}`
			case "/android/2.0/video/play":
				if params["pickcode"] != "pick" || r.UserAgent() != "Player" {
					t.Fatal("incorrect video parameters")
				}
				data = `{"video_url":[{"url":"https://fixture.invalid/list.m3u8","height":720,"definition":2}]}`
			default:
				if params["wp_path_id"] != "10" || params["url[0]"] != "magnet:?xt=urn:btih:test" || params["ac"] != "add_task_urls" {
					t.Fatal("incorrect offline payload")
				}
				data = `{"state":true,"result":[{"state":true,"info_hash":"test"}]}`
			}
			response = `{"state":true,"data":"` + cookieReply(t, key, data) + `"}`
		case "clouddownload.115.com/web/":
			if r.Method == "POST" {
				if r.PostFormValue("ac") == "restart" {
					if r.PostFormValue("info_hash") != "test" {
						t.Fatal("wrong restart hash")
					}
					response = `{"state":true}`
					break
				}
				if r.FormValue("flag") != "0" || r.FormValue("hash[0]") != "test" || r.FormValue("ac") != "task_del" {
					t.Fatal("incorrect task removal")
				}
				response = `{"state":true}`
			} else {
				if r.URL.Query().Get("page") != "2" || r.URL.Query().Get("ac") != "task_lists" {
					t.Fatal("incorrect offline page")
				}
				response = `{"state":true,"page_count":2,"tasks":[{"status":"2","percentDone":100,"delete_file_id":30,"wp_path_id":"10","info_hash":"test"},{"status":1,"available_actions":["retry"],"percentDone":"4.5"},{"status":3,"delete_file_id":"","file_id":"","wp_path_id":""}]}`
			}
		default:
			t.Fatal("unexpected upstream")
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(response)), Request: r}, nil
	}))
	client.media.Transport = offlineRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" || r.UserAgent() != MediaUserAgent {
			t.Fatal("incorrect CDN headers")
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("metadata"))}, nil
	})
	if u, e := c.DownloadURL(ctx, cookie, "pick", "Player"); e != nil || u != "https://fixture.invalid/video" {
		t.Fatal("download URL", e)
	}
	if body, e := c.ReadMetadata(ctx, cookie, "pick", 8); e != nil || string(body) != "metadata" {
		t.Fatal("sidecar", e)
	}
	if sources, e := c.PlayURL(ctx, cookie, "pick", "Player"); e != nil || len(sources) != 1 || sources[0].Height != 720 {
		t.Fatal("rendition", e)
	}
	if hash, e := c.AddOffline(ctx, cookie, "magnet:?xt=urn:btih:test", "10"); e != nil || hash != "test" {
		t.Fatal("offline add", e)
	}
	page, e := c.OfflineTasks(ctx, cookie, 2)
	if e != nil || len(page.Tasks) != 3 || page.Tasks[0].FileID != "30" || page.Tasks[0].DirectoryID != "10" || page.Tasks[1].Status != OfflineStatusFailed || page.Tasks[2].Status != OfflineStatusRunning || page.Tasks[2].DirectoryID != "" || page.Tasks[2].FileID != "" {
		t.Fatal("offline page", e)
	}
	if !page.Tasks[1].CanRestart || page.Tasks[0].CanRestart {
		t.Fatal("incorrect restart capability")
	}
	if err := c.RestartOffline(ctx, cookie, "test"); err != nil {
		t.Fatal(err)
	}
	links, err := c.MetadataLinks(ctx, cookie, []string{"one", "two", "three"})
	if err != nil || len(links) != 2 || links["1"] != "https://fixture.invalid/one" || links["3"] != "https://fixture.invalid/three" {
		t.Fatal("batch link mapping failed", err)
	}
	if e = c.RemoveOffline(ctx, cookie, "test"); e != nil {
		t.Fatal(e)
	}
}

func TestCookieFileOperations(t *testing.T) {
	client := New()
	defer client.Close()
	c := client
	ctx := t.Context()
	const cookie = "UID=42_fixture"
	expectedHost := "webapi.115.com"
	var expectedPath string
	var expectedForm url.Values
	var body string
	client.http.SetTransport(offlineRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != expectedHost || r.URL.Path != expectedPath || r.Method != "POST" || r.Header.Get("Cookie") != cookie || r.Header.Get("Authorization") != "" {
			t.Fatal("unexpected file operation")
		}
		if err := r.ParseForm(); err != nil || r.PostForm.Encode() != expectedForm.Encode() {
			t.Fatal("incorrect file operation form")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	}))
	body = `{"state":true,"cid":"81"}`
	expectedPath = "/files/add"
	expectedForm = url.Values{"pid": {"20"}, "cname": {"folder"}}
	if dir, err := c.CreateDirectory(ctx, cookie, "20", "folder"); err != nil || dir.ID != "81" {
		t.Fatal("mkdir", err)
	}
	body = `{"state":true}`
	expectedHost = "proapi.115.com"
	expectedPath = "/android/files/move"
	expectedForm = url.Values{"to_cid": {"81"}, "ids": {"41"}, "user_id": {"42"}}
	if err := c.Move(ctx, cookie, "41", "81"); err != nil {
		t.Fatal(err)
	}
	expectedPath = "/android/files/batch_rename"
	expectedForm = url.Values{"files_new_name[41]": {"video.mkv"}}
	if err := c.Rename(ctx, cookie, "41", "video.mkv"); err != nil {
		t.Fatal(err)
	}
	expectedHost = "webapi.115.com"
	expectedPath = "/rb/delete"
	expectedForm = url.Values{"pid": {"10"}, "fid[0]": {"30"}}
	body = `{"state":false,"errno":20018}`
	if err := c.Delete(ctx, cookie, "10", "30"); !errors.Is(err, ErrNotFound) {
		t.Fatal("recycle", err)
	}
}

func TestCookieRecycleFallsBackOnlyOnMethodNotAllowed(t *testing.T) {
	for _, tc := range []struct {
		name, credential string
		status           int
		body             string
		fallback         bool
	}{
		{"web rejected the method", "UID=42_test", http.StatusMethodNotAllowed, "", true},
		{"no account ID", "fixture=account", http.StatusMethodNotAllowed, "", false},
		{"non-JSON success response", "UID=42_test", http.StatusOK, "<html>unexpected response</html>", false},
		{"rate limited", "UID=42_test", http.StatusTooManyRequests, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := New()
			defer client.Close()
			calls := 0
			client.http.SetTransport(offlineRoundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Method != http.MethodPost || r.Header.Get("Cookie") != tc.credential {
					t.Fatal("unexpected recycle request")
				}
				if err := r.ParseForm(); err != nil {
					t.Fatal(err)
				}
				status, body := tc.status, tc.body
				if calls == 1 {
					if r.URL.Host != "webapi.115.com" || r.URL.Path != "/rb/delete" || r.PostForm.Get("pid") != "10" || r.PostForm.Get("fid[0]") != "30" {
						t.Fatal("unexpected Web recycle endpoint or form")
					}
				} else {
					if !tc.fallback || calls != 2 || r.URL.Host != "proapi.115.com" || r.URL.Path != "/android/rb/delete" || r.PostForm.Get("file_ids") != "30" || r.PostForm.Get("user_id") != "42" {
						t.Fatal("unexpected App recycle endpoint or form")
					}
					status, body = http.StatusOK, `{"state":true}`
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
			}))
			err := client.Delete(t.Context(), tc.credential, "10", "30")
			if tc.fallback && (err != nil || calls != 2) || !tc.fallback && (err == nil || calls != 1) {
				t.Fatalf("recycle: calls=%d, err=%v", calls, err)
			}
		})
	}
}

func TestCookieFormatErrorReportsOperationWithoutQuery(t *testing.T) {
	client := New()
	defer client.Close()
	client.http.SetTransport(offlineRoundTrip(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("<html>unexpected response</html>")), Header: make(http.Header)}, nil
	}))
	_, err := client.Info(t.Context(), "fixture=account", "123456789")
	if err == nil || err.Error() != "115 响应格式异常 (GET webapi.115.com/files/get_info)" {
		t.Fatalf("unexpected format error: %v", err)
	}
}

func TestCookieFileInfoRetainsMountAncestry(t *testing.T) {
	client := New()
	defer client.Close()
	c := client
	calls := 0
	client.http.SetTransport(offlineRoundTrip(func(r *http.Request) (*http.Response, error) {
		var body string
		switch calls {
		case 0:
			if r.URL.Path != "/files/get_info" || r.URL.Query().Get("file_id") != "41" {
				t.Fatal("wrong file query")
			}
			body = `{"state":true,"data":[{"fid":"41","cid":"21","n":"video.mkv","sta":1,"pc":"p","s":4096,"tp":123}]}`
		case 1:
			if r.URL.Path != "/android/2.0/ufile/files" || r.URL.Query().Get("cid") != "21" {
				t.Fatal("wrong ancestor query")
			}
			body = `{"state":true,"cid":"21","count":1,"path":[{"cid":"0"},{"cid":"20"},{"cid":"21"}],"data":[{"fid":"41","pid":"21","fc":"1"}]}`
		case 2:
			body = `{"state":false,"errno":990001}`
		case 3:
			body = `{"state":false,"errno":800001,"error":"目录不存在"}`
		default:
			t.Fatal("unexpected request after missing directory")
		}
		calls++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	}))
	info, err := c.Info(t.Context(), "fixture=account", "41")
	if err != nil || info.ID != "41" || info.ParentID != "21" || len(info.Path) != 3 || info.Path[1].ID != "20" || !info.Complete || info.UploadTime != 123 {
		t.Fatal("incorrect indexed file info", err)
	}
	if _, err = c.Info(t.Context(), "fixture=expired", "41"); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("expired file cookie was not recognized")
	}
	if _, err = c.Info(t.Context(), "fixture=account", "21"); !errors.Is(err, ErrNotFound) {
		t.Fatal("missing directory was not recognized")
	}
}

func TestLifeResumesAtSameSecondAfterRestart(t *testing.T) {
	client := New()
	defer client.Close()
	client.http.SetTransport(offlineRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/behavior/detail" || r.URL.Query().Get("type") != "" {
			t.Fatal("unexpected life request")
		}
		body := `{"state":true,"data":{"count":4,"list":[{"id":"12","file_id":"2","update_time":101,"type":20},{"id":11,"file_id":"1","update_time":100,"type":2}]}}`
		if r.URL.Query().Get("offset") == "2" {
			body = `{"state":true,"data":{"count":4,"list":[{"id":11,"file_id":"1","update_time":100,"type":2},{"id":10,"file_id":"1","update_time":100,"type":2}]}}`
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	}))
	events, err := client.LifeEvents(t.Context(), "", LifeCursor{100, 10})
	if err != nil || len(events) != 2 || events[0].ID != 11 || events[1].ID != 12 {
		t.Fatal(events, err)
	}
	events, err = client.LifeEvents(t.Context(), "", events[1].LifeCursor)
	if err != nil || len(events) != 0 {
		t.Fatal(events, err)
	}
}
