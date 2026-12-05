package javdb

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	http "github.com/bogdanfinn/fhttp"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/netx"
)

// ExchangeLogin exchanges credentials only with the official site. Do not send
// passwords or account tokens to the mirrors discovered by the route selector.
func (c *Client) ExchangeLogin(ctx context.Context, username, password string) (string, error) {
	username = strings.TrimSpace(username)
	if username == "" || password == "" {
		return "", domain.E(domain.KindInvalid, "请填写 JavDB 用户名和密码", nil)
	}
	if err := c.limiter.Wait(ctx); err != nil {
		return "", err
	}
	form := url.Values{"username": {username}, "password": {password}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, webBaseURL+"/api/v1/sessions?"+publicParams(c.options.DeviceUUID).Encode(), strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("content-type", "application/x-www-form-urlencoded")
	req.Header.Set("accept-language", defaultLanguage)
	req.Header.Set("jdsignature", signature(time.Now().Unix()))
	req.Header.Set("user-agent", userAgent)
	// Keep login cookies out of the shared anonymous client, even after logout.
	loginClient, err := netx.NewFingerprintClient(netx.FingerprintOptions{Timeout: c.options.Timeout, Proxy: c.proxyURL()})
	if err != nil {
		return "", err
	}
	defer loginClient.CloseIdleConnections()
	resp, err := loginClient.Do(req)
	if err != nil {
		return "", &networkError{err: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", &HTTPError{StatusCode: resp.StatusCode}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes+1))
	if err != nil {
		return "", &networkError{err: err}
	}
	if len(body) > maxResponseBodyBytes {
		return "", errors.New("JavDB login response too large")
	}
	var result struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err = decodeEnvelope(body, &result); err != nil {
		var rejection *APIError
		if errors.As(err, &rejection) {
			return "", domain.E(domain.KindInvalid, "JavDB 未接受登录，请检查账号或在官网确认账户状态", nil)
		}
		return "", domain.E(domain.KindUpstream, "JavDB 登录响应无法识别", nil)
	}
	token := result.Token
	if token == "" {
		token = result.AccessToken
	}
	if token == "" {
		return "", domain.E(domain.KindUpstream, "JavDB 未返回登录会话", nil)
	}
	return token, nil
}

func (c *Client) SetCategorySession(token string) { c.categorySession.Store(token) }

func (c *Client) categoryJSON(ctx context.Context, path string, params url.Values, dst any) error {
	token, _ := c.categorySession.Load().(string)
	if token == "" {
		return c.getJSON(ctx, path, params, dst)
	}
	return c.accountJSON(ctx, path, params, dst, token)
}

func (c *Client) accountJSON(ctx context.Context, path string, params url.Values, dst any, token string) error {
	if err := c.waitRequest(ctx, time.Now().Add(maxRateLimitWait)); err != nil {
		return err
	}
	sessionClient, err := netx.NewFingerprintClient(netx.FingerprintOptions{Timeout: c.options.Timeout, Proxy: c.proxyURL()})
	if err != nil {
		return err
	}
	defer sessionClient.CloseIdleConnections()
	t, err := newTransport(webBaseURL, sessionClient, c.options)
	if err != nil {
		return err
	}
	err = t.requestJSON(ctx, path, params, dst, token)
	var upstream *HTTPError
	if errors.As(err, &upstream) && upstream.StatusCode == 429 {
		c.deferRequests(upstream.RetryAfter)
	}
	if requiresWebFallback(err) {
		return domain.E(domain.KindUpstream, "JavDB 未授权本次访问，请在设置中重新登录或确认账号权限", err)
	}
	if err != nil {
		return fmt.Errorf("get authenticated JavDB data: %w", err)
	}
	return nil
}

func (c *Client) HasAccountSession() bool {
	token, _ := c.categorySession.Load().(string)
	return token != ""
}
