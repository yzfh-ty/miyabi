package pan

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
)

func (c *Client) encryptedRequest(ctx context.Context, cookie, endpoint, ua string, payload map[string]string, target any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	var out struct {
		Data string `json:"data"`
	}
	if err = c.cookieRequest(ctx, cookie, endpoint, url.Values{"data": {encodeCookiePayload(body)}}, ua, &out); err != nil {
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
	if uid := cookieUserID(cookie); uid != "" {
		payload["user_id"] = uid
	}
	return payload
}

func (c *Client) DownloadURL(ctx context.Context, cookie, pc, ua string) (string, error) {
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

func (c *Client) ReadMetadata(ctx context.Context, cookie, pc string, limit int64) ([]byte, error) {
	ua := c.apiUserAgent(ctx)
	address, err := c.DownloadURL(ctx, cookie, pc, ua)
	if err != nil {
		return nil, err
	}
	return c.readSignedMetadataWithUA(ctx, address, ua, limit)
}

func (c *Client) PlayURL(ctx context.Context, cookie, pc, ua string) ([]PlaySource, error) {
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

// MetadataLinks returns the URLs 115 supplied, keyed by file ID even if the server reorders them.
func (c *Client) MetadataLinks(ctx context.Context, cookie string, picks []string) (map[string]string, error) {
	var out map[string]struct {
		URL json.RawMessage `json:"url"`
	}
	payload := map[string]string{"pickcode": strings.Join(picks, ",")}
	if uid := cookieUserID(cookie); uid != "" {
		payload["user_id"] = uid
	}
	if err := c.encryptedRequest(ctx, cookie, apiURL+"/app/chrome/downurl", MediaUserAgent, payload, &out); err != nil {
		return nil, err
	}
	links := make(map[string]string, len(out))
	for id, item := range out {
		var link struct {
			URL string `json:"url"`
		}
		if json.Unmarshal(item.URL, &link) == nil && link.URL != "" {
			links[id] = link.URL
		}
	}
	return links, nil
}

func (c *Client) ReadMetadataLink(ctx context.Context, address string, limit int64) ([]byte, error) {
	return c.readSignedMetadata(ctx, address, limit)
}
