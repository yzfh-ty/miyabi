package pan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

const MediaUserAgent = "Miyabi/1.0"

type PlaySource struct {
	URL        string `json:"url"`
	Height     int    `json:"height"`
	Definition int    `json:"definition"`
}

func (client *Client) DownloadURL(ctx context.Context, accessToken, pickCode, userAgent string) (string, error) {
	type downloadURLWire struct {
		apiResponse
		Data json.RawMessage `json:"data"`
	}
	ua := strings.TrimSpace(userAgent)
	req := client.http.R().SetContext(ctx).SetAuthToken(accessToken).
		SetFormData(map[string]string{"pick_code": pickCode})
	if ua != "" {
		req.SetHeader("User-Agent", ua)
	} else {
		req.SetHeader("User-Agent", emptyUserAgentSentinel)
	}
	result, err := apiRequest[downloadURLWire](
		client,
		req,
		http.MethodPost,
		apiURL+"/open/ufile/downurl",
		"download URL",
	)
	if err != nil {
		return "", err
	}
	data := result.Data
	if len(data) == 0 {
		return "", ErrDownloadUnavailable
	}
	type downloadEntry struct {
		URL struct {
			URL string `json:"url"`
		} `json:"url"`
	}
	var entries []downloadEntry
	if data[0] == '[' {
		err = json.Unmarshal(data, &entries)
	} else {
		var byID map[string]downloadEntry
		err = json.Unmarshal(data, &byID)
		for _, entry := range byID {
			entries = append(entries, entry)
		}
	}
	if err != nil {
		return "", fmt.Errorf("decode 115 download URL data: %w", err)
	}
	if len(entries) == 0 {
		return "", ErrDownloadUnavailable
	}
	if len(entries) != 1 {
		return "", fmt.Errorf("115 returned no unique download URL")
	}
	address := entries[0].URL.URL
	if address == "" {
		return "", ErrDownloadUnavailable
	}
	return address, nil
}

func (client *Client) PlayURL(ctx context.Context, accessToken, pickCode, userAgent string) ([]PlaySource, error) {
	type playURLWire struct {
		apiResponse
		Data struct {
			Sources []PlaySource `json:"video_url"`
		} `json:"data"`
	}
	ua := strings.TrimSpace(userAgent)
	if ua == "" {
		ua = emptyUserAgentSentinel
	}
	result, err := apiRequest[playURLWire](
		client,
		client.http.R().SetContext(ctx).SetAuthToken(accessToken).
			SetHeader("User-Agent", ua).SetQueryParam("pick_code", pickCode),
		http.MethodGet,
		apiURL+"/open/video/play",
		"playback URLs",
	)
	if err != nil {
		return nil, err
	}
	if len(result.Data.Sources) == 0 {
		return nil, ErrTranscodeUnavailable
	}
	for _, source := range result.Data.Sources {
		if source.URL == "" || source.Height <= 0 {
			return nil, fmt.Errorf("115 returned incomplete playback source")
		}
	}
	return result.Data.Sources, nil
}

// OpenMedia streams CDN responses without the API rate limiter or OAuth headers.
// The caller owns the body, including for unsuccessful HTTP responses.
func (client *Client) OpenMedia(ctx context.Context, method, address string, headers http.Header) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, method, address, nil)
	var response *http.Response
	if err == nil {
		// An explicitly empty value suppresses net/http's default User-Agent.
		request.Header.Set("User-Agent", strings.TrimSpace(headers.Get("User-Agent")))
		request.Header.Set("Accept-Encoding", "identity")
		for _, name := range []string{"Range", "If-Range"} {
			if value := headers.Get(name); value != "" {
				request.Header.Set(name, value)
			}
		}
		response, err = client.media.Do(request)
	}
	if err != nil {
		// net/http includes signed CDN URLs in url.Error; keep only its underlying cause.
		var requestError *url.Error
		if errors.As(err, &requestError) {
			err = requestError.Err
		}
		return nil, fmt.Errorf("request 115 media: %w", err)
	}
	return response, nil
}
