package pan

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/ppxb/miyabi/internal/domain"
)

// Cookie QR tokens are issued on the web endpoint. The result endpoint selects
// which client is signed in with that QR code.
func ValidCookieApp(app string) bool {
	switch app {
	case "alipaymini", "wechatmini", "web", "android", "ios", "ipad", "tv", "apple_tv", "os_windows", "os_mac", "os_linux", "harmony":
		return true
	}
	return false
}

func (client *Client) BeginCookieQR(ctx context.Context) (*Login, error) {
	data, err := authRequest[struct {
		UID    string `json:"uid"`
		Time   int64  `json:"time"`
		Sign   string `json:"sign"`
		QRCode string `json:"qrcode"`
	}](client, client.http.R().SetContext(ctx), http.MethodGet, qrcodeURL+"/api/1.0/web/1.0/token/")
	if err != nil {
		return nil, err
	}
	if data.UID == "" || data.Time == 0 || data.Sign == "" {
		return nil, errors.New("115 returned incomplete QR login fields")
	}
	if data.QRCode == "" {
		data.QRCode = "https://115.com/scan/dg-" + data.UID
	}
	return &Login{uid: data.UID, time: data.Time, sign: data.Sign, QRContent: data.QRCode}, nil
}

func (client *Client) ExchangeCookie(ctx context.Context, login *Login, app string) (string, error) {
	if !ValidCookieApp(app) {
		return "", domain.E(domain.KindInvalid, "不支持的 115 登录客户端", nil)
	}
	endpointApp := app
	ua := MediaUserAgent
	switch app {
	case "ios":
		ua = "UPhone/1.0.0"
	case "ipad":
		endpointApp = "ios"
		ua = "UPad/1.0.0"
	}
	req := client.http.R().SetContext(ctx).SetHeader("User-Agent", ua).SetFormData(map[string]string{"account": login.uid})
	response, err := client.request(req, http.MethodPost, qrcodeURL+"/app/1.0/"+endpointApp+"/1.0/login/qrcode/")
	if err != nil {
		return "", err
	}
	var result struct {
		State json.RawMessage `json:"state"`
		Data  struct {
			Cookie map[string]string `json:"cookie"`
		} `json:"data"`
	}
	if json.Unmarshal(response.Body(), &result) != nil || (string(result.State) != "1" && string(result.State) != "true") || len(result.Data.Cookie) == 0 {
		return "", domain.E(domain.KindUpstream, "115 未签发该客户端的 Cookie，请重新扫码或更换客户端", nil)
	}
	var items []string
	for name, value := range result.Data.Cookie {
		if value == "" {
			continue
		}
		pair := http.Cookie{Name: name, Value: value}
		if pair.Valid() != nil || strings.ContainsAny(value, ";\r\n") {
			return "", errors.New("invalid cookie from 115")
		}
		items = append(items, pair.String())
	}
	slices.Sort(items)
	return strings.Join(items, "; "), nil
}
