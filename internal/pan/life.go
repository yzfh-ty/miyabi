package pan

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
)

type LifeCursor struct {
	Time int64
	ID   int64
}
type LifeEvent struct {
	LifeCursor
	FileID string
	Type   int64
}

// LifeEvents returns one polling interval in chronological order. The caller advances its cursor after handling it.
func (c *Client) LifeEvents(ctx context.Context, cookie string, after LifeCursor) ([]LifeEvent, error) {
	var events []LifeEvent
	seen := map[int64]bool{}
	for offset := 0; ; {
		var reply struct {
			Data struct {
				Count json.Number `json:"count"`
				List  []struct {
					ID   json.Number `json:"id"`
					Time json.Number `json:"update_time"`
					Type json.Number `json:"type"`
					File json.Number `json:"file_id"`
				} `json:"list"`
			} `json:"data"`
		}
		err := c.cookieGET(ctx, cookie, cookieFilesURL+"/behavior/detail?type=&limit=64&offset="+strconv.Itoa(offset), &reply)
		if err != nil {
			return nil, err
		}
		count, err := reply.Data.Count.Int64()
		if err != nil {
			return nil, err
		}
		if count < 0 {
			return nil, errors.New("115 生活事件总数无效")
		}
		finished := false
		for _, row := range reply.Data.List {
			id, e := row.ID.Int64()
			if e != nil {
				return nil, e
			}
			ts, e := row.Time.Int64()
			if e != nil {
				return nil, e
			}
			kind, e := row.Type.Int64()
			if e != nil {
				return nil, e
			}
			if ts < after.Time || ts == after.Time && id <= after.ID {
				finished = true
				continue
			}
			if !seen[id] {
				seen[id] = true
				events = append(events, LifeEvent{LifeCursor{ts, id}, row.File.String(), kind})
			}
		}
		offset += len(reply.Data.List)
		if finished || int64(offset) >= count {
			break
		}
		if len(reply.Data.List) == 0 {
			return nil, errors.New("115 生活事件分页不完整")
		}
	}
	slices.SortFunc(events, func(a, b LifeEvent) int {
		return cmp.Or(cmp.Compare(a.Time, b.Time), cmp.Compare(a.ID, b.ID))
	})
	return events, nil
}
