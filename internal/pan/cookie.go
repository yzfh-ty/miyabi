package pan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ppxb/miyabi/internal/domain"
)

var errNaturalSortRequired = errors.New("115 directory requires natural-sort endpoint")

// Cookie requests share the 115 rate limiter, but never use a shared cookie jar.
func (client *Client) cookieGET(ctx context.Context, cookie, endpoint string, target any) error {
	return client.cookieRequest(ctx, cookie, endpoint, nil, client.apiUserAgent(ctx), target)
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
		return domain.E(domain.KindUpstream, fmt.Sprintf("115 响应格式异常 (%s %s%s)", method, req.URL.Hostname(), req.URL.EscapedPath()), nil)
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return domain.E(domain.KindUpstream, fmt.Sprintf("115 响应格式异常 (%s %s%s)", method, req.URL.Hostname(), req.URL.EscapedPath()), nil)
	}
	if string(envelope.State) != "true" && string(envelope.State) != "1" {
		if strings.Contains(envelope.Error, "请先登录") {
			return ErrUnauthorized
		}
		if strings.Contains(envelope.Error, "文件上传不完整") {
			return ErrIncompleteUpload
		}
		for _, code := range []json.Number{envelope.Errno, envelope.ErrNoAlt, envelope.Code} {
			switch code.String() {
			case "99", "401", "990001":
				return ErrUnauthorized
			case "770004":
				return domain.E(domain.KindRateLimited, "115 请求过于频繁，请稍后重试", nil)
			case "10008":
				return ErrOfflineExists
			case "20018", "20009", "90008", "800001":
				return ErrNotFound
			case "20130827":
				return errNaturalSortRequired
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

func (client *Client) Account(ctx context.Context, cookie string) (Account, error) {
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

func (client *Client) List(ctx context.Context, cookie, directoryID string, offset, limit int) (FilePage, error) {
	params := url.Values{"aid": {"1"}, "cid": {directoryID}, "offset": {strconv.Itoa(offset)}, "limit": {strconv.Itoa(limit)}, "show_dir": {"1"}, "count_folders": {"1"}, "cur": {"1"}, "o": {"file_name"}, "asc": {"1"}, "custom_order": {"2"}}
	page, err := client.listWithParams(ctx, cookie, directoryID, params, offset, limit, false, true)
	if err == nil && len(page.Path) > 0 {
		client.pathCache.put(cookieScope(cookie), page.Path, client.nowTime())
	}
	return page, err
}

// ListLatest lists the most recently created entries in directoryID (o=user_ptime&asc=0),
// used to locate a freshly copied temporary playback file (matching p115strmhelper).
func (client *Client) ListLatest(ctx context.Context, cookie, directoryID string, limit int) (FilePage, error) {
	params := url.Values{"aid": {"1"}, "cid": {directoryID}, "offset": {"0"}, "limit": {strconv.Itoa(limit)}, "show_dir": {"1"}, "count_folders": {"1"}, "cur": {"1"}, "o": {"user_ptime"}, "asc": {"0"}, "custom_order": {"2"}}
	return client.listWithParams(ctx, cookie, directoryID, params, 0, limit, false, false)
}

// ListFlat recursively lists all descendant directories (dirsOnly=true, show_dir=1&cur=0&nf=1)
// or all descendant files (dirsOnly=false, show_dir=0&cur=0) under directoryID in flat pages.
func (client *Client) ListFlat(ctx context.Context, cookie, directoryID string, offset, limit int, dirsOnly bool) (FilePage, error) {
	params := url.Values{"aid": {"1"}, "cid": {directoryID}, "offset": {strconv.Itoa(offset)}, "limit": {strconv.Itoa(limit)}, "cur": {"0"}, "o": {"file_name"}, "asc": {"1"}, "custom_order": {"2"}}
	if dirsOnly {
		params.Set("show_dir", "1")
		params.Set("count_folders", "1")
		params.Set("nf", "1")
	} else {
		params.Set("show_dir", "0")
		params.Set("count_folders", "0")
	}
	return client.listWithParams(ctx, cookie, directoryID, params, offset, limit, true, false)
}

func (client *Client) listWithParams(ctx context.Context, cookie, directoryID string, params url.Values, offset, limit int, flat, allowNatural bool) (FilePage, error) {
	useWeb := client.listFallback.useWeb(client.nowTime())
	if useWeb {
		page, err := client.listWebPage(ctx, cookie, directoryID, params, offset, flat)
		if err == nil {
			return page, nil
		}
		if allowNatural && offset == 0 && errors.Is(err, errNaturalSortRequired) {
			return client.listNaturalPage(ctx, cookie, directoryID, params, limit)
		}
		if offset != 0 || !isHTTPStatus(err, http.StatusMethodNotAllowed) {
			return FilePage{}, err
		}
		page, err = client.listProPage(ctx, cookie, directoryID, params, offset, flat)
		if err == nil {
			client.listFallback.clearWeb()
			return page, nil
		}
		if !allowNatural || !isHTTPStatus(err, http.StatusMethodNotAllowed) {
			return FilePage{}, err
		}
		return client.listNaturalPage(ctx, cookie, directoryID, params, limit)
	}
	page, err := client.listProPage(ctx, cookie, directoryID, params, offset, flat)
	if err == nil {
		client.listFallback.resetPro405()
		return page, nil
	}
	if offset != 0 || !isHTTPStatus(err, http.StatusMethodNotAllowed) {
		return FilePage{}, err
	}
	page, err = client.listWebPage(ctx, cookie, directoryID, params, offset, flat)
	if err == nil {
		// If more pages remain in a real multi-page listing (limit != 1), switch
		// to webapi immediately so subsequent offset > 0 pages stay on the same
		// endpoint and sort order; path probes (limit == 1) use the 3-strike count.
		if page.HasMore && limit != 1 {
			client.listFallback.tripWeb(client.nowTime())
		} else {
			client.listFallback.recordPro405(client.nowTime())
		}
		return page, nil
	}
	if !allowNatural || (!isHTTPStatus(err, http.StatusMethodNotAllowed) && !errors.Is(err, errNaturalSortRequired)) {
		return FilePage{}, err
	}
	return client.listNaturalPage(ctx, cookie, directoryID, params, limit)
}

func (client *Client) listProPage(ctx context.Context, cookie, directoryID string, params url.Values, offset int, flat bool) (FilePage, error) {
	var result fileListWire
	if err := client.cookieGET(ctx, cookie, apiURL+"/ios/2.0/ufile/files?"+params.Encode(), &result); err != nil {
		return FilePage{}, err
	}
	if result.Count == "" || strings.HasPrefix(result.Count.String(), "-") || result.Data == nil {
		return FilePage{}, errors.New("invalid 115 file page")
	}
	for _, entry := range result.Data {
		if entry.ID == "" || entry.ParentID == "" || (!flat && entry.ParentID != directoryID) {
			return FilePage{}, errors.New("invalid 115 directory entry")
		}
	}
	return result.page(directoryID, offset)
}

type cookieFilePageWire struct {
	CID   json.Number `json:"cid"`
	Count json.Number `json:"count"`
	Path  []struct {
		ID   json.Number `json:"cid"`
		Name string      `json:"name"`
	} `json:"path"`
	Data []cookieFile `json:"data"`
}

func (client *Client) listWebPage(ctx context.Context, cookie, dirID string, params url.Values, offset int, flat bool) (FilePage, error) {
	var result cookieFilePageWire
	if err := client.cookieGET(ctx, cookie, cookieFilesURL+"/files?"+params.Encode(), &result); err != nil {
		return FilePage{}, err
	}
	return result.page(dirID, offset, flat, "invalid 115 web file page")
}

// A blocked App/Web listing can use the natural-sort endpoint for a complete page.
// Never blend partial pages from endpoints with different ordering.
// A one-entry request is used to inspect the directory path, not walk pages.
func (client *Client) listNaturalPage(ctx context.Context, cookie, dirID string, params url.Values, limit int) (FilePage, error) {
	var result cookieFilePageWire
	if err := client.cookieGET(ctx, cookie, "https://aps.115.com/natsort/files.php?"+params.Encode(), &result); err != nil {
		return FilePage{}, err
	}
	page, err := result.page(dirID, 0, false, "invalid 115 natural-sort page")
	if err != nil {
		return FilePage{}, err
	}
	if len(page.Files) != page.Total && (limit != 1 || len(page.Files) != 1) {
		return FilePage{}, domain.E(domain.KindUpstream, "115 自然排序接口未返回完整目录", nil)
	}
	return page, nil
}

func (result cookieFilePageWire) page(dirID string, offset int, flat bool, errLabel string) (FilePage, error) {
	total, err := strconv.Atoi(result.Count.String())
	if err != nil || total < 0 || offset+len(result.Data) > total || result.Data == nil || result.CID.String() != dirID || len(result.Path) == 0 || result.Path[len(result.Path)-1].ID.String() != dirID {
		return FilePage{}, errors.New(errLabel)
	}
	page := FilePage{Total: total, HasMore: offset+len(result.Data) < total, Files: make([]File, 0, len(result.Data)), Path: make([]Directory, 0, len(result.Path))}
	for _, dir := range result.Path {
		page.Path = append(page.Path, Directory{ID: dir.ID.String(), Name: dir.Name})
	}
	for _, entry := range result.Data {
		file, err := entry.file()
		if err != nil {
			return FilePage{}, err
		}
		if !flat && file.ParentID != dirID {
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
