package pan

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
)

func (c *CookieClient) encryptedRequest(ctx context.Context, cookie, endpoint, ua string, payload map[string]string, target any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	var out struct {
		Data string `json:"data"`
	}
	if err = c.client.cookieRequest(ctx, cookie, endpoint, url.Values{"data": {encodeCookiePayload(body)}}, ua, &out); err != nil {
		return err
	}
	plain, err := decodeCookiePayload(out.Data)
	if err != nil {
		return err
	}
	if err = json.Unmarshal(plain, target); err != nil {
		return errors.New("invalid 115 encrypted response payload")
	}
	return nil
}

func videoPayload(cookie, pc string) map[string]string {
	payload := map[string]string{"pick_code": pc}
	req := http.Request{Header: http.Header{"Cookie": {cookie}}}
	if uid, err := req.Cookie("UID"); err == nil {
		payload["user_id"], _, _ = strings.Cut(uid.Value, "_")
	}
	return payload
}

func (c *CookieClient) DownloadURL(ctx context.Context, cookie, pc, ua string) (string, error) {
	var out struct {
		URL string `json:"url"`
	}
	err := c.encryptedRequest(ctx, cookie, apiURL+"/android/2.0/ufile/download", ua, videoPayload(cookie, pc), &out)
	if err != nil {
		return "", err
	}
	address, err := url.Parse(out.URL)
	if err != nil || address.Host == "" || (address.Scheme != "https" && address.Scheme != "http") {
		return "", ErrDownloadUnavailable
	}
	return out.URL, nil
}

func (c *CookieClient) ReadMetadata(ctx context.Context, cookie, pc string, limit int64) ([]byte, error) {
	address, err := c.DownloadURL(ctx, cookie, pc, MediaUserAgent)
	if err != nil {
		return nil, err
	}
	return c.client.readSignedMetadata(ctx, address, limit)
}

func (c *CookieClient) PlayURL(ctx context.Context, cookie, pc, ua string) ([]PlaySource, error) {
	var out struct {
		Sources []PlaySource `json:"video_url"`
	}
	payload := videoPayload(cookie, pc)
	payload["pickcode"] = pc
	payload["local"] = "0"
	if err := c.encryptedRequest(ctx, cookie, apiURL+"/android/2.0/video/play", ua, payload, &out); err != nil {
		return nil, err
	}
	if len(out.Sources) == 0 {
		return nil, ErrTranscodeUnavailable
	}
	for _, s := range out.Sources {
		if s.URL == "" || s.Height <= 0 {
			return nil, ErrTranscodeUnavailable
		}
	}
	return out.Sources, nil
}
