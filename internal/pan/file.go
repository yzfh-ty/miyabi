package pan

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

type Directory struct {
	ID   string
	Name string
}

type File struct {
	ID          string
	ParentID    string
	Name        string
	IsDirectory bool
	Size        int64
	PickCode    string
	SHA1        string
	// Complete reports whether 115 has finished writing the file. 115 returns
	// fta=1 for a completed upload and 0/2 while it is still being written.
	Complete bool
	// GCID is the Guangya content id used by its VOD playback endpoint. It is
	// empty for 115 files.
	GCID string
	// UploadTime is the 115 upload timestamp in Unix seconds (the "upt" field).
	UploadTime int64
}

type FilePage struct {
	Files   []File
	Path    []Directory
	Total   int
	HasMore bool
}

type fileListWire struct {
	CID   json.Number `json:"cid"`
	Count json.Number `json:"count"`
	Data  []struct {
		ID       string      `json:"fid"`
		ParentID string      `json:"pid"`
		Name     string      `json:"fn"`
		Category string      `json:"fc"`
		Size     json.Number `json:"fs"`
		PickCode string      `json:"pc"`
		SHA1     string      `json:"sha1"`
		Upload   json.Number `json:"upt"`
		Status   json.Number `json:"fta"`
	} `json:"data"`
	Path []struct {
		ID   json.Number `json:"cid"`
		Name string      `json:"name"`
	} `json:"path"`
}

func (client *Client) List(ctx context.Context, accessToken, directoryID string, offset, limit int) (FilePage, error) {
	type openFileList struct {
		apiResponse
		fileListWire
	}
	result, err := apiRequest[openFileList](
		client,
		client.http.R().SetContext(ctx).SetAuthToken(accessToken).SetQueryParams(map[string]string{
			"cid": directoryID, "offset": strconv.Itoa(offset), "limit": strconv.Itoa(limit),
			"show_dir": "1", "stdir": "1", "cur": "1", "o": "file_name", "asc": "1",
		}),
		http.MethodGet,
		apiURL+"/open/ufile/files",
		"file list",
	)
	if err != nil {
		return FilePage{}, err
	}
	return result.page(directoryID, offset)
}

func (result fileListWire) page(directoryID string, offset int) (FilePage, error) {
	if result.CID.String() != directoryID || len(result.Path) == 0 || result.Path[len(result.Path)-1].ID.String() != directoryID {
		return FilePage{}, fmt.Errorf("115 returned a different directory than requested")
	}
	total, err := result.Count.Int64()
	if err != nil && result.Count != "" {
		return FilePage{}, fmt.Errorf("decode 115 file count: %w", err)
	}
	page := FilePage{
		Files: make([]File, len(result.Data)), Path: make([]Directory, len(result.Path)),
		Total: int(total), HasMore: int64(offset+len(result.Data)) < total,
	}
	for index, file := range result.Data {
		if file.Category != "0" && file.Category != "1" {
			return FilePage{}, fmt.Errorf("115 returned unknown file category %q", file.Category)
		}
		fileSize, err := file.Size.Int64()
		if err != nil && file.Size != "" {
			return FilePage{}, fmt.Errorf("decode 115 file size: %w", err)
		}
		uploadTime, err := file.Upload.Int64()
		if err != nil && file.Upload != "" {
			return FilePage{}, fmt.Errorf("decode 115 file upload time: %w", err)
		}
		status, err := file.Status.Int64()
		if err != nil && file.Status != "" {
			return FilePage{}, fmt.Errorf("decode 115 file status: %w", err)
		}
		page.Files[index] = File{
			ID: file.ID, ParentID: file.ParentID, Name: file.Name,
			IsDirectory: file.Category == "0", Size: fileSize, PickCode: file.PickCode, SHA1: file.SHA1,
			Complete: status == 1, UploadTime: uploadTime,
		}
	}
	for index, directory := range result.Path {
		page.Path[index] = Directory{ID: directory.ID.String(), Name: directory.Name}
	}
	return page, nil
}

// SHA1 computes the uppercase hexadecimal SHA-1 digest for a byte slice.
func SHA1(body []byte) string {
	sum := sha1.Sum(body)
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

// Move moves a single file or folder without renaming it.
// 115 Open API: POST /open/ufile/move (file_ids, to_cid).
func (client *Client) Move(ctx context.Context, token, fileID, targetID string) error {
	_, err := apiRequest[apiResponse](client, client.http.R().SetContext(ctx).SetAuthToken(token).SetFormData(map[string]string{"file_ids": fileID, "to_cid": targetID}), http.MethodPost, apiURL+"/open/ufile/move", "file move")
	return err
}

// CreateDirectory uses the 115 Open API folder creation endpoint.
func (client *Client) CreateDirectory(ctx context.Context, token, parentID, name string) (Directory, error) {
	type mkdirWire struct {
		apiResponse
		Data struct {
			ID   string `json:"file_id"`
			Name string `json:"file_name"`
		} `json:"data"`
	}
	result, err := apiRequest[mkdirWire](client, client.http.R().SetContext(ctx).SetAuthToken(token).
		SetFormData(map[string]string{"pid": parentID, "file_name": name}), http.MethodPost, apiURL+"/open/folder/add", "create directory")
	if err != nil {
		return Directory{}, err
	}
	if result.Data.ID == "" {
		return Directory{}, fmt.Errorf("115 did not return the created directory ID")
	}
	return Directory{ID: result.Data.ID, Name: result.Data.Name}, nil
}

// Rename changes a file name while preserving its cloud ID.
func (client *Client) Rename(ctx context.Context, token, fileID, name string) error {
	_, err := apiRequest[apiResponse](client, client.http.R().SetContext(ctx).SetAuthToken(token).
		SetFormData(map[string]string{"file_id": fileID, "file_name": name}), http.MethodPost, apiURL+"/open/ufile/update", "rename file")
	return err
}

// Delete removes one or more files or folders from 115 cloud storage.
// 115 Open API: POST /open/ufile/delete (file_ids, parent_id).
func (client *Client) Delete(ctx context.Context, token, parentID string, fileIDs ...string) error {
	if len(fileIDs) == 0 {
		return nil
	}
	form := map[string]string{"file_ids": strings.Join(fileIDs, ",")}
	if parentID != "" {
		form["parent_id"] = parentID
	}
	_, err := apiRequest[apiResponse](client, client.http.R().SetContext(ctx).SetAuthToken(token).
		SetFormData(form), http.MethodPost, apiURL+"/open/ufile/delete", "delete file")
	return err
}
