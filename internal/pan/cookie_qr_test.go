package pan

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestCookieQRClientExchange(t *testing.T) {
	for _, tc := range []struct{ app, endpoint, ua string }{{"alipaymini", "alipaymini", MediaUserAgent}, {"android", "android", MediaUserAgent}, {"ios", "ios", "UPhone/1.0.0"}, {"ipad", "ios", "UPad/1.0.0"}, {"os_windows", "os_windows", MediaUserAgent}} {
		t.Run(tc.app, func(t *testing.T) {
			client := New()
			defer client.Close()
			calls := 0
			client.http.SetTransport(offlineRoundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				body := ""
				if r.URL.Host != "qrcodeapi.115.com" {
					t.Fatal("unexpected QR host")
				}
				switch calls {
				case 1:
					if r.Method != "GET" || r.URL.Path != "/api/1.0/web/1.0/token/" {
						t.Fatal("wrong token endpoint")
					}
					body = `{"state":1,"data":{"uid":"fixture","sign":"fixture","time":1}}`
				case 2:
					if r.Method != "POST" || r.URL.Path != "/app/1.0/"+tc.endpoint+"/1.0/login/qrcode/" || r.FormValue("account") != "fixture" || r.UserAgent() != tc.ua {
						t.Fatal("incorrect QR result request")
					}
					body = `{"state":true,"data":{"cookie":{"UID":"fixture","CID":"fixture"}}}`
				default:
					t.Fatal("unexpected exchange")
				}
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
			}))
			login, err := client.BeginCookieQR(t.Context())
			if err != nil || login.QRContent != "https://115.com/scan/dg-fixture" {
				t.Fatal("missing QR", err)
			}
			cookie, err := client.ExchangeCookie(t.Context(), login, tc.app)
			if err != nil || cookie != "CID=fixture; UID=fixture" {
				t.Fatal("failed cookie exchange")
			}
			if _, err = client.ExchangeCookie(t.Context(), login, "unlisted"); err == nil || calls != 2 {
				t.Fatal("unexpected client accepted")
			}
		})
	}
}

func TestCookieQRInvalidPollingKeyExpires(t *testing.T) {
	client := New()
	defer client.Close()
	client.http.SetTransport(offlineRoundTrip(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"state":1,"message":"key invalid"}`))}, nil
	}))
	state, err := client.LoginStatus(t.Context(), &Login{QRContent: "fixture"})
	if err != nil || state != LoginExpired {
		t.Fatal("expired QR still pending", err)
	}
}
