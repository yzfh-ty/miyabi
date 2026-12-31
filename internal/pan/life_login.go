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

// Each monitor request supplies its own credentials. Never carry cookies
// from an earlier QR login into a different account's login.
func NewLifeClient() *Client {
	client := New()
	client.http.SetCookieJar(nil)
	return client
}

func (client *Client) BeginLifeLogin(ctx context.Context) (*Login, string, error) {
	data, err := authRequest[struct {
		UID    string `json:"uid"`
		Time   int64  `json:"time"`
		Sign   string `json:"sign"`
		QRCode string `json:"qrcode"`
	}](client, client.http.R().SetContext(ctx), http.MethodGet, qrcodeURL+"/api/1.0/web/1.0/token/")
	if err != nil {
		return nil, "", err
	}
	if data.UID == "" || data.Time == 0 || data.Sign == "" {
		return nil, "", errors.New("115 returned incomplete QR login fields")
	}
	if data.QRCode == "" {
		data.QRCode = "https://115.com/scan/dg-" + data.UID
	}
	return &Login{uid: data.UID, time: data.Time, sign: data.Sign}, data.QRCode, nil
}

func (client *Client) ExchangeLifeCookie(ctx context.Context, login *Login) (string, error) {
	req := client.http.R().SetContext(ctx).SetHeader("User-Agent", MediaUserAgent).SetFormData(map[string]string{"account": login.uid})
	response, err := client.request(req, http.MethodPost, qrcodeURL+"/app/1.0/alipaymini/1.0/login/qrcode/")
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
		return "", domain.E(domain.KindUpstream, "115 未签发该客户端的 Cookie，请重新扫码", nil)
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
	if len(items) == 0 {
		return "", errors.New("115 未返回监控凭据")
	}
	slices.Sort(items)
	return strings.Join(items, "; "), nil
}
