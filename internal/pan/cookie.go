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

// CookieClient implements the account operations using only the supplied Cookie.
type CookieClient struct{ client *Client }

func (c *Client) CookieOperations() *CookieClient { return &CookieClient{client: c} }

// Cookie requests share the 115 rate limiter, but never use a shared cookie jar.
func (client *Client) cookieGET(ctx context.Context, cookie, endpoint string, target any) error {
	return client.cookieRequest(ctx, cookie, endpoint, nil, MediaUserAgent, target)
}

func (client *Client) cookieRequest(ctx context.Context, cookie, endpoint string, form url.Values, userAgent string, target any) error {
	method := http.MethodGet
	if form != nil {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Cookie", cookie)
	req.Header.Set("User-Agent", userAgent)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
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
			switch code.String() {
			case "99", "401", "990001":
				return ErrUnauthorized
			case "10008":
				return ErrOfflineExists
			case "20018", "20009", "90008":
				return ErrNotFound
			}
		}
		return domain.E(domain.KindUpstream, "115 未接受此次请求", nil)
	}
	if target == nil {
		return nil
	}
	if err := json.Unmarshal(body, target); err != nil {
		return domain.E(domain.KindUpstream, "115 响应字段异常", nil)
	}
	return nil
}

func (client *CookieClient) Account(ctx context.Context, cookie string) (Account, error) {
	var result struct {
		Data struct {
			UserID json.Number `json:"user_id"`
			Name   string      `json:"user_name"`
			Face   string      `json:"face"`
		} `json:"data"`
	}
	if err := client.client.cookieGET(ctx, cookie, "https://my.115.com/?ct=ajax&ac=nav", &result); err != nil {
		return Account{}, err
	}
	id := result.Data.UserID
	if n, err := strconv.ParseUint(id.String(), 10, 64); err != nil || n == 0 {
		return Account{}, domain.E(domain.KindUpstream, "115 未返回有效账号 ID", nil)
	}
	return Account{ID: id.String(), Name: result.Data.Name, Avatar: result.Data.Face}, nil
}

func (client *CookieClient) List(ctx context.Context, cookie, directoryID string, offset, limit int) (FilePage, error) {
	params := url.Values{"aid": {"1"}, "cid": {directoryID}, "offset": {strconv.Itoa(offset)}, "limit": {strconv.Itoa(limit)}, "show_dir": {"1"}, "count_folders": {"1"}, "cur": {"1"}, "o": {"file_name"}, "asc": {"1"}, "custom_order": {"2"}}
	var result struct {
		Count json.Number `json:"count"`
		Path  []struct {
			ID   json.Number `json:"cid"`
			Name string      `json:"name"`
		} `json:"path"`
		Data []cookieFile `json:"data"`
	}
	if err := client.client.cookieGET(ctx, cookie, "https://webapi.115.com/files?"+params.Encode(), &result); err != nil {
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
		file, err := entry.file()
		if err != nil {
			return FilePage{}, err
		}
		if file.ParentID != directoryID {
			return FilePage{}, errors.New("invalid 115 directory entry")
		}
		page.Files = append(page.Files, file)
	}
	return page, nil
}

type cookieFile struct {
	FID      json.Number `json:"fid"`
	CID      json.Number `json:"cid"`
	PID      json.Number `json:"pid"`
	Name     string      `json:"n"`
	Size     json.Number `json:"s"`
	PickCode string      `json:"pc"`
	SHA1     string      `json:"sha"`
	Status   json.Number `json:"sta"`
	Created  json.Number `json:"tp"`
}

func (entry cookieFile) file() (File, error) {
	file := File{ID: entry.FID.String(), ParentID: entry.CID.String(), Name: entry.Name, PickCode: entry.PickCode, SHA1: entry.SHA1, Complete: entry.Status == "1"}
	if file.ID == "" {
		file.ID = entry.CID.String()
		file.ParentID = entry.PID.String()
		file.IsDirectory = true
	}
	if file.ID == "" || file.ParentID == "" {
		return File{}, errors.New("invalid 115 directory entry")
	}
	var err error
	if entry.Size != "" {
		file.Size, err = entry.Size.Int64()
		if err != nil {
			return File{}, errors.New("invalid 115 file size")
		}
	}
	if entry.Created != "" {
		file.UploadTime, err = entry.Created.Int64()
		if err != nil {
			return File{}, errors.New("invalid 115 file timestamp")
		}
	}
	return file, nil
}
