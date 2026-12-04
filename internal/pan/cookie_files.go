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
	err := c.cookieRequest(ctx, cookie, cookieFilesURL+"/files/add", url.Values{"pid": {parent}, "cname": {name}}, MediaUserAgent, &out)
	if err != nil {
		return Directory{}, err
	}
	if out.ID == "" || out.ID == "0" {
		return Directory{}, errors.New("115 did not return created directory ID")
	}
	return Directory{ID: out.ID.String(), Name: name}, nil
}
func (c *Client) Move(ctx context.Context, cookie, id, target string) error {
	form := url.Values{"ids": {id}, "to_cid": {target}}
	if uid := cookieUserID(cookie); uid != "" {
		form.Set("user_id", uid)
	}
	return c.cookieRequest(ctx, cookie, apiURL+"/android/files/move", form, MediaUserAgent, nil)
}
func (c *Client) Rename(ctx context.Context, cookie, id, name string) error {
	return c.cookieRequest(ctx, cookie, apiURL+"/android/files/batch_rename", url.Values{"files_new_name[" + id + "]": {name}}, MediaUserAgent, nil)
}
func (c *Client) Delete(ctx context.Context, cookie, parent string, ids ...string) error {
	if len(ids) == 0 {
		return nil
	}
	form := url.Values{"pid": {parent}}
	for i, id := range ids {
		form.Set("fid["+strconv.Itoa(i)+"]", id)
	}
	err := c.cookieRequest(ctx, cookie, cookieFilesURL+"/rb/delete", form, MediaUserAgent, nil)
	var response *domain.HTTPError
	if !errors.As(err, &response) || response.StatusCode != http.StatusMethodNotAllowed {
		return err
	}
	// A 405 rejects the Web request before it can mutate anything. An
	// unexpected body or timeout may arrive after the action took effect.
	uid := cookieUserID(cookie)
	if uid == "" {
		return err
	}
	return c.cookieRequest(ctx, cookie, apiURL+"/android/rb/delete", url.Values{"user_id": {uid}, "file_ids": {strings.Join(ids, ",")}}, MediaUserAgent, nil)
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
