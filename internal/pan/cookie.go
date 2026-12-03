package pan

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ppxb/miyabi/internal/domain"
)

// Cookie requests share the 115 rate limiter, but never use a shared cookie jar.
func (client *Client) cookieGET(ctx context.Context, cookie, endpoint string, target any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Cookie", cookie)
	httpClient := http.Client{
		Transport:     client.http.GetClient().Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return ErrUnauthorized
	}
	if resp.StatusCode != http.StatusOK {
		return &domain.HTTPError{Source: "115", StatusCode: resp.StatusCode, RetryAfter: domain.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())}
	}
	var envelope struct {
		State    json.RawMessage `json:"state"`
		Error    string          `json:"error"`
		Errno    json.Number     `json:"errno"`
		Code     json.Number     `json:"code"`
		ErrNoAlt json.Number     `json:"errNo"`
	}
	var body json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return domain.E(domain.KindUpstream, "115 响应格式异常", nil)
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return domain.E(domain.KindUpstream, "115 响应格式异常", nil)
	}
	if string(envelope.State) != "true" && string(envelope.State) != "1" {
		if strings.Contains(envelope.Error, "请先登录") {
			return ErrUnauthorized
		}
		for _, code := range []json.Number{envelope.Errno, envelope.ErrNoAlt, envelope.Code} {
			if code.String() == "99" || code.String() == "401" {
				return ErrUnauthorized
			}
		}
		return domain.E(domain.KindUpstream, "115 未接受此次请求", nil)
	}
	if err := json.Unmarshal(body, target); err != nil {
		return domain.E(domain.KindUpstream, "115 响应字段异常", nil)
	}
	return nil
}

func (client *Client) CookieAccount(ctx context.Context, cookie string) (Account, error) {
	var result struct {
		Data struct {
			UserID json.Number `json:"user_id"`
			Name   string      `json:"user_name"`
			Face   string      `json:"face"`
		} `json:"data"`
	}
	if err := client.cookieGET(ctx, cookie, "https://my.115.com/?ct=ajax&ac=nav", &result); err != nil {
		return Account{}, err
	}
	id := result.Data.UserID
	if n, err := strconv.ParseUint(id.String(), 10, 64); err != nil || n == 0 {
		return Account{}, domain.E(domain.KindUpstream, "115 未返回有效账号 ID", nil)
	}
	return Account{ID: id.String(), Name: result.Data.Name, Avatar: result.Data.Face}, nil
}

func (client *Client) CookieList(ctx context.Context, cookie, directoryID string, offset, limit int) (FilePage, error) {
	params := url.Values{"aid": {"1"}, "cid": {directoryID}, "offset": {strconv.Itoa(offset)}, "limit": {strconv.Itoa(limit)}, "show_dir": {"1"}, "count_folders": {"1"}, "cur": {"1"}, "o": {"file_name"}, "asc": {"1"}, "custom_order": {"2"}}
	var result struct {
		Count json.Number `json:"count"`
		Path  []struct {
			ID   json.Number `json:"cid"`
			Name string      `json:"name"`
		} `json:"path"`
		Data []struct {
			FID      json.Number `json:"fid"`
			CID      json.Number `json:"cid"`
			PID      json.Number `json:"pid"`
			Name     string      `json:"n"`
			Size     json.Number `json:"s"`
			PickCode string      `json:"pc"`
			SHA1     string      `json:"sha"`
		} `json:"data"`
	}
	if err := client.cookieGET(ctx, cookie, "https://webapi.115.com/files?"+params.Encode(), &result); err != nil {
		return FilePage{}, err
	}
	if len(result.Path) == 0 || result.Path[len(result.Path)-1].ID.String() != directoryID {
		return FilePage{}, errors.New("115 returned a different directory than requested")
	}
	total, err := strconv.Atoi(result.Count.String())
	if err != nil || total < 0 || result.Data == nil {
		return FilePage{}, errors.New("invalid 115 file page")
	}
	page := FilePage{Files: make([]File, 0, len(result.Data)), Total: total, HasMore: offset+len(result.Data) < total}
	for _, dir := range result.Path {
		page.Path = append(page.Path, Directory{ID: dir.ID.String(), Name: dir.Name})
	}
	for _, entry := range result.Data {
		file := File{ID: entry.FID.String(), ParentID: entry.CID.String(), Name: entry.Name, PickCode: entry.PickCode, SHA1: entry.SHA1}
		if file.ID == "" {
			file.ID = entry.CID.String()
			file.ParentID = entry.PID.String()
			file.IsDirectory = true
		}
		if file.ID == "" || file.ParentID != directoryID {
			return FilePage{}, errors.New("invalid 115 directory entry")
		}
		if entry.Size != "" {
			file.Size, err = entry.Size.Int64()
			if err != nil {
				return FilePage{}, errors.New("invalid 115 file size")
			}
		}
		page.Files = append(page.Files, file)
	}
	return page, nil
}
