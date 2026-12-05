package pan

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

const MediaUserAgent = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/19C512 115wangpan_ios/36.2.20"

type PlaySource struct {
	URL        string `json:"url"`
	Height     int    `json:"height"`
	Definition int    `json:"definition"`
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
