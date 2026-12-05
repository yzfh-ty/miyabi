package pan

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/ppxb/miyabi/internal/domain"
)

const cookieFilesURL = "https://webapi.115.com"

func (c *Client) Info(ctx context.Context, cookie, id string) (FileInfo, error) {
	var result struct {
		Data []cookieFile `json:"data"`
	}
	if err := c.cookieGET(ctx, cookie, cookieFilesURL+"/files/get_info?file_id="+url.QueryEscape(id), &result); err != nil {
		return FileInfo{}, err
	}
	if len(result.Data) == 0 {
		return FileInfo{}, ErrNotFound
	}
	if len(result.Data) != 1 {
		return FileInfo{}, errors.New("unexpected 115 file info count")
	}
	file, err := result.Data[0].file()
	if err != nil {
		return FileInfo{}, err
	}
	if file.ID != id {
		return FileInfo{}, errors.New("115 returned a different file than requested")
	}
	if cached, ok := c.pathCache.get(cookieScope(cookie), file.ParentID, c.nowTime()); ok {
		return FileInfo{File: file, Path: cached}, nil
	}
	parent, err := c.List(ctx, cookie, file.ParentID, 0, 1)
	if err != nil {
		return FileInfo{}, err
	}
	return FileInfo{File: file, Path: parent.Path}, nil
}

func (c *Client) CreateDirectory(ctx context.Context, cookie, parent, name string) (Directory, error) {
	var out struct {
		ID json.Number `json:"cid"`
	}
	ua := c.apiUserAgent(ctx)
	err := c.cookieRequest(ctx, cookie, apiURL+"/ios/2.0/ufile/add_path", url.Values{"parent_id": {parent}, "path": {name}}, ua, &out)
	if isHTTPStatus(err, http.StatusMethodNotAllowed) {
		out.ID = ""
		err = c.cookieRequest(ctx, cookie, cookieFilesURL+"/files/add", url.Values{"pid": {parent}, "cname": {name}}, ua, &out)
	}
	if err != nil {
		return Directory{}, err
	}
	if out.ID == "" || out.ID == "0" {
		return Directory{}, errors.New("115 did not return created directory ID")
	}
	dir := Directory{ID: out.ID.String(), Name: name}
	c.pathCache.cacheChild(cookieScope(cookie), parent, dir, c.nowTime())
	return dir, nil
}
func (c *Client) Copy(ctx context.Context, cookie, id, target string) error {
	ua := c.apiUserAgent(ctx)
	err := c.cookieRequest(ctx, cookie, apiURL+"/ios/files/copy", url.Values{"fid": {id}, "pid": {target}}, ua, nil)
	if isHTTPStatus(err, http.StatusMethodNotAllowed) {
		err = c.cookieRequest(ctx, cookie, cookieFilesURL+"/files/copy", url.Values{"fid[0]": {id}, "pid": {target}}, ua, nil)
	}
	return err
}
func (c *Client) Move(ctx context.Context, cookie, id, target string) error {
	form := url.Values{"ids": {id}, "to_cid": {target}}
	if uid := cookieUserID(cookie); uid != "" {
		form.Set("user_id", uid)
	}
	ua := c.apiUserAgent(ctx)
	err := c.cookieRequest(ctx, cookie, apiURL+"/ios/files/move", form, ua, nil)
	if isHTTPStatus(err, http.StatusMethodNotAllowed) {
		err = c.cookieRequest(ctx, cookie, cookieFilesURL+"/files/move", url.Values{"fid[0]": {id}, "pid": {target}}, ua, nil)
	}
	c.pathCache.invalidate(cookieScope(cookie), id)
	return err
}
func (c *Client) Rename(ctx context.Context, cookie, id, name string) error {
	form := url.Values{"files_new_name[" + id + "]": {name}}
	ua := c.apiUserAgent(ctx)
	err := c.cookieRequest(ctx, cookie, apiURL+"/ios/files/batch_rename", form, ua, nil)
	if isHTTPStatus(err, http.StatusMethodNotAllowed) {
		err = c.cookieRequest(ctx, cookie, cookieFilesURL+"/files/batch_rename", form, ua, nil)
	}
	c.pathCache.invalidate(cookieScope(cookie), id)
	return err
}
func (c *Client) Delete(ctx context.Context, cookie, parent string, ids ...string) error {
	if len(ids) == 0 {
		return nil
	}
	defer c.pathCache.invalidate(cookieScope(cookie), ids...)
	ua := c.apiUserAgent(ctx)
	if uid := cookieUserID(cookie); uid != "" {
		err := c.cookieRequest(ctx, cookie, apiURL+"/ios/rb/delete", url.Values{"user_id": {uid}, "file_ids": {strings.Join(ids, ",")}}, ua, nil)
		if !isHTTPStatus(err, http.StatusMethodNotAllowed) {
			return err
		}
	}
	// A 405 rejects the App request before it can mutate anything; fall back to
	// the Web endpoint (also used directly when the cookie carries no UID).
	form := url.Values{"pid": {parent}}
	for i, id := range ids {
		form.Set("fid["+strconv.Itoa(i)+"]", id)
	}
	return c.cookieRequest(ctx, cookie, cookieFilesURL+"/rb/delete", form, ua, nil)
}

func isHTTPStatus(err error, status int) bool {
	var response *domain.HTTPError
	return errors.As(err, &response) && response.StatusCode == status
}

func cookieUserID(cookie string) string {
	req := http.Request{Header: http.Header{"Cookie": {cookie}}}
	uid, err := req.Cookie("UID")
	if err != nil {
		return ""
	}
	id, _, _ := strings.Cut(uid.Value, "_")
	return id
}
