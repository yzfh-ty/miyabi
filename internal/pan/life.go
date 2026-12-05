package pan

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"time"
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
// Matches p115strmhelper: prefers proapi (/ios/behavior/detail) with bidirectional 405 fallback to webapi
// and switches to webapi for 24h after 3 consecutive proapi 405 responses.
func (c *Client) LifeEvents(ctx context.Context, cookie string, after LifeCursor) ([]LifeEvent, error) {
	useWeb := c.lifeFallback.useWeb(c.nowTime())
	events, err := c.fetchLifeEvents(ctx, cookie, after, useWeb)
	if err == nil {
		if !useWeb {
			c.lifeFallback.resetPro405()
		}
		return events, nil
	}
	if !isHTTPStatus(err, http.StatusMethodNotAllowed) {
		return nil, err
	}
	if useWeb {
		events, err = c.fetchLifeEvents(ctx, cookie, after, false)
		if err != nil {
			return nil, err
		}
		c.lifeFallback.clearWeb()
		return events, nil
	}
	events, err = c.fetchLifeEvents(ctx, cookie, after, true)
	if err != nil {
		return nil, err
	}
	c.lifeFallback.recordPro405(c.nowTime())
	return events, nil
}

func (c *Client) fetchLifeEvents(ctx context.Context, cookie string, after LifeCursor, useWeb bool) ([]LifeEvent, error) {
	baseURL := apiURL + "/ios"
	if useWeb {
		baseURL = cookieFilesURL
	}
	limit := 1000
	if after.Time != 0 || after.ID != 0 {
		limit = 64
	}
	var events []LifeEvent
	seen := map[int64]bool{}
	for offset := 0; ; {
		if offset > 0 && c.lifePageCooldown > 0 {
			timer := time.NewTimer(c.lifePageCooldown)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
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
		endpoint := baseURL + "/behavior/detail?type=&limit=" + strconv.Itoa(limit) + "&offset=" + strconv.Itoa(offset)
		if err := c.cookieGET(ctx, cookie, endpoint, &reply); err != nil {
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
		limit = 1000
	}
	slices.SortFunc(events, func(a, b LifeEvent) int {
		return cmp.Or(cmp.Compare(a.Time, b.Time), cmp.Compare(a.ID, b.ID))
	})
	var mutated []string
	for _, ev := range events {
		switch ev.Type {
		case 5, 6, 20, 22, 24:
			if ev.FileID != "" {
				mutated = append(mutated, ev.FileID)
			}
		}
	}
	if len(mutated) > 0 {
		c.pathCache.invalidate(cookieScope(cookie), mutated...)
	}
	return events, nil
}
