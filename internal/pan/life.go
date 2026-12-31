package pan

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ppxb/miyabi/internal/domain"
)

func (client *Client) lifeRequest(ctx context.Context, cookie, endpoint string, form url.Values, target any) error {
	method := http.MethodGet
	if form != nil {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Cookie", cookie)
	req.Header.Set("User-Agent", MediaUserAgent)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	hc := http.Client{
		Transport:     client.http.GetClient().Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return ErrUnauthorized
	}
	if resp.StatusCode != http.StatusOK {
		return &domain.HTTPError{Source: "115 life", StatusCode: resp.StatusCode, RetryAfter: domain.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())}
	}
	body, err := ReadBody(resp.Body)
	if err != nil {
		return err
	}
	var result struct {
		State   json.RawMessage
		Error   string
		Message string
		Errno   json.Number
		Code    json.Number
	}
	if err = json.Unmarshal(body, &result); err != nil {
		return err
	}
	if string(result.State) != "true" && string(result.State) != "1" {
		msg := result.Error + result.Message
		for _, code := range []json.Number{result.Errno, result.Code} {
			switch code.String() {
			case "99", "401", "990001":
				return ErrUnauthorized
			case "770004", "429":
				return NewRateLimitError("115 生活事件请求过于频繁")
			}
		}
		if IsRateLimitMessage(msg) {
			return NewRateLimitError("115 生活事件请求过于频繁")
		}
		if strings.Contains(msg, "登录") || invalidCredential(result.Error) {
			return ErrUnauthorized
		}
		return errors.New("115 未接受生活事件请求")
	}
	if target == nil {
		return nil
	}
	return json.Unmarshal(body, target)
}

func (client *Client) EnableLife(ctx context.Context, cookie string) error {
	form := url.Values{"locus": {"1"}, "open_life": {"1"}}
	return client.lifeRequest(ctx, cookie, "https://life.115.com/api/1.0/web/1.0/calendar/setoption", form, nil)
}

func (client *Client) LifeAccount(ctx context.Context, cookie string) (Account, error) {
	var result struct {
		Data struct {
			UserID json.Number `json:"user_id"`
			Name   string      `json:"user_name"`
			Face   string      `json:"face"`
		} `json:"data"`
	}
	if err := client.lifeRequest(ctx, cookie, "https://my.115.com/?ct=ajax&ac=nav", nil, &result); err != nil {
		return Account{}, err
	}
	id := result.Data.UserID
	if n, err := strconv.ParseUint(id.String(), 10, 64); err != nil || n == 0 {
		return Account{}, domain.E(domain.KindUpstream, "115 未返回有效账号 ID", nil)
	}
	return Account{ID: id.String(), Name: result.Data.Name, Avatar: result.Data.Face}, nil
}

// ErrLifeHistoryGap means the retained history ended before the saved cursor.
// The caller must commit a repair job together with the new cursor.
var ErrLifeHistoryGap = errors.New("115 事件历史未覆盖上次同步位置")

type LifeCursor struct {
	Time int64
	ID   int64
}

type LifeEvent struct {
	LifeCursor
	FileID        string
	FileName      string
	ParentID      string
	Type          int64
	DirectoryName string
}

func (c *Client) LifeEvents(ctx context.Context, cookie string, after LifeCursor) ([]LifeEvent, error) {
	events, err := c.fetchLifeEvents(ctx, cookie, after, false)
	var httpErr *domain.HTTPError
	if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusMethodNotAllowed && httpErr.RetryAfter == 0 {
		return c.fetchLifeEvents(ctx, cookie, after, true)
	}
	return events, err
}

func (c *Client) fetchLifeEvents(ctx context.Context, cookie string, after LifeCursor, useWeb bool) ([]LifeEvent, error) {
	baseURL := apiURL + "/ios"
	if useWeb {
		baseURL = "https://webapi.115.com"
	}
	limit := 1000
	if after.Time != 0 || after.ID != 0 {
		limit = 64
	}
	var events []LifeEvent
	seen := map[int64]bool{}
	var historyErr error
	for offset := 0; ; {
		if offset > 0 {
			timer := time.NewTimer(5 * time.Second)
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
					ID       json.Number `json:"id"`
					Time     json.Number `json:"update_time"`
					Type     json.Number `json:"type"`
					File     json.Number `json:"file_id"`
					Parent   json.Number `json:"parent_id"`
					Name     string      `json:"file_name"`
					Category json.Number `json:"file_category"`
				} `json:"list"`
			} `json:"data"`
		}
		endpoint := baseURL + "/behavior/detail?type=&limit=" + strconv.Itoa(limit) + "&offset=" + strconv.Itoa(offset)
		if err := c.lifeRequest(ctx, cookie, endpoint, nil, &reply); err != nil {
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
			if id <= 0 || ts <= 0 {
				return nil, errors.New("115 事件标识无效")
			}
			if ts < after.Time || ts == after.Time && id <= after.ID {
				finished = true
				continue
			}
			if !seen[id] {
				seen[id] = true
				event := LifeEvent{
					LifeCursor: LifeCursor{ts, id}, FileID: row.File.String(),
					FileName: row.Name, ParentID: row.Parent.String(), Type: kind,
				}
				if row.Category.String() == "0" {
					event.DirectoryName = row.Name
				}
				events = append(events, event)
			}
		}
		offset += len(reply.Data.List)
		if finished {
			break
		}
		if int64(offset) >= count {
			// A timestamp-only cursor marks the start of a new subscription.
			if after.ID != 0 {
				historyErr = ErrLifeHistoryGap
			}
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
	return events, historyErr
}
