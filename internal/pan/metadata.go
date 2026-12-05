package pan

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/ppxb/miyabi/internal/domain"
)

type FileInfo struct {
	File
	Path []Directory
}

func (client *Client) readSignedMetadata(ctx context.Context, downloadURL string, limit int64) ([]byte, error) {
	return client.readSignedMetadataWithUA(ctx, downloadURL, MediaUserAgent, limit)
}

func (client *Client) readSignedMetadataWithUA(ctx context.Context, downloadURL, userAgent string, limit int64) ([]byte, error) {
	// Optional NFO failures fall back to filename identification, so retain bounded
	// retries here instead of relying on the scan task to retry the download.
	for attempt := 0; ; attempt++ {
		body, err := client.readMetadataURL(ctx, downloadURL, userAgent, limit)
		delay, retry := domain.RetryDelay(err)
		if !retry || attempt == 3 || ctx.Err() != nil {
			return body, err
		}
		timer := time.NewTimer(max(delay, time.Second<<attempt))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func (client *Client) readMetadataURL(ctx context.Context, address, userAgent string, limit int64) ([]byte, error) {
	// Video streams have no total timeout; sidecars must bound headers and body.
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	download, err := client.OpenMedia(ctx, http.MethodGet, address, http.Header{"User-Agent": {userAgent}})
	if err != nil {
		return nil, err
	}
	defer download.Body.Close()
	if download.StatusCode < 200 || download.StatusCode >= 300 {
		return nil, &domain.HTTPError{Source: "115 metadata", StatusCode: download.StatusCode, RetryAfter: domain.ParseRetryAfter(download.Header.Get("Retry-After"), time.Now())}
	}
	body, err := io.ReadAll(io.LimitReader(download.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("115 metadata exceeds %d bytes", limit)
	}
	return body, nil
}
