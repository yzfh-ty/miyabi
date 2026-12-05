package pan

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strconv"
)

const cookieOfflineURL = "https://clouddownload.115.com"

func (c *Client) AddOffline(ctx context.Context, cookie, uri, dir string) (string, error) {
	const version = "36.2.28"
	var out struct {
		State  *bool       `json:"state"`
		Errno  json.Number `json:"errno"`
		Result []struct {
			State *bool       `json:"state"`
			Errno json.Number `json:"errno"`
			Hash  string      `json:"info_hash"`
		} `json:"result"`
	}
	err := c.encryptedRequest(ctx, cookie, cookieOfflineURL+"/lixianssp/", "Mozilla/5.0 115disk/"+version+" 115Browser/"+version+" 115wangpan_android/"+version, map[string]string{"ac": "add_task_urls", "url[0]": uri, "wp_path_id": dir, "app_ver": version}, &out)
	if err != nil {
		return "", err
	}
	if out.Errno == "10008" {
		return "", ErrOfflineExists
	}
	if (out.State != nil && !*out.State) || len(out.Result) != 1 {
		return "", errors.New("115 did not accept the offline task")
	}
	item := out.Result[0]
	if item.Errno == "10008" {
		return "", ErrOfflineExists
	}
	if (item.State != nil && !*item.State) || item.Hash == "" {
		return "", errors.New("115 offline task was rejected")
	}
	return item.Hash, nil
}
func (c *Client) RemoveOffline(ctx context.Context, cookie, hash string) error {
	return c.cookieRequest(ctx, cookie, cookieOfflineURL+"/web/", url.Values{"ac": {"task_del"}, "hash[0]": {hash}, "flag": {"0"}}, c.apiUserAgent(ctx), nil)
}

// Older 115 tasks can use an empty string for an unknown file or directory ID.
type offlineID string

func (id *offlineID) UnmarshalJSON(data []byte) error {
	if string(data) == `""` {
		*id = ""
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(data, &n); err != nil {
		return err
	}
	*id = offlineID(n.String())
	return nil
}

func (c *Client) OfflineTasks(ctx context.Context, cookie string, page int) (OfflinePage, error) {
	var out struct {
		PageCount json.Number `json:"page_count"`
		Tasks     []struct {
			Hash        string      `json:"info_hash"`
			Status      json.Number `json:"status"`
			Progress    json.Number `json:"percentDone"`
			Actions     []string    `json:"available_actions"`
			EntryID     offlineID   `json:"delete_file_id"`
			FileID      offlineID   `json:"file_id"`
			DirectoryID offlineID   `json:"wp_path_id"`
		} `json:"tasks"`
	}
	err := c.cookieGET(ctx, cookie, cookieOfflineURL+"/web/?ac=task_lists&page_size=30&page="+strconv.Itoa(page), &out)
	if err != nil {
		return OfflinePage{}, err
	}
	count, err := strconv.Atoi(out.PageCount.String())
	if err != nil || count < 0 {
		return OfflinePage{}, errors.New("115 returned no offline page count")
	}
	result := OfflinePage{PageCount: count}
	for _, entry := range out.Tasks {
		var status int
		switch entry.Status {
		case "0", "3":
			status = OfflineStatusRunning
		case "1", "-1":
			status = OfflineStatusFailed
		case "2":
			status = OfflineStatusDone
		default:
			return OfflinePage{}, errors.New("unknown 115 offline task status")
		}
		fileID := entry.EntryID
		if fileID == "" || fileID == "0" {
			fileID = entry.FileID
		}
		if fileID == "0" {
			fileID = ""
		}
		task, err := (offlineTaskWire{Hash: entry.Hash, Status: status, Progress: entry.Progress, FileID: string(fileID), DirectoryID: string(entry.DirectoryID)}).task()
		if err != nil {
			return OfflinePage{}, err
		}
		task.CanRestart = entry.Status == "1" && slices.Contains(entry.Actions, "retry")
		result.Tasks = append(result.Tasks, task)
	}
	return result, nil
}

func (c *Client) RestartOffline(ctx context.Context, cookie, hash string) error {
	return c.cookieRequest(ctx, cookie, cookieOfflineURL+"/web/", url.Values{"ac": {"restart"}, "info_hash": {hash}}, c.apiUserAgent(ctx), nil)
}
