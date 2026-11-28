package subtitle

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ppxb/miyabi/internal/netx"
)

// Only the fixed subtitle provider may use fake-IP DNS supplied by a LAN router.
// Untrusted offer URLs still use the generic SSRF-protected downloader.
func trustedCatURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return (host == "subtitlecat.com" || host == "www.subtitlecat.com") && strings.HasPrefix(u.Path, "/subs/") && strings.HasSuffix(strings.ToLower(u.Path), ".srt")
}
func newCatClient(proxy *netx.ProxyManager) *http.Client {
	return &http.Client{Timeout: 30 * time.Second, Transport: netx.NewTransport(proxy), CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > 3 || !trustedCatURL(req.URL.String()) {
			return fmt.Errorf("subtitle provider redirect rejected")
		}
		return nil
	}}
}
func downloadCat(ctx context.Context, client *http.Client, raw string) ([]byte, error) {
	if !trustedCatURL(raw) {
		return nil, fmt.Errorf("invalid subtitle provider URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	req.Header.Set("Referer", "https://subtitlecat.com/")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("subtitle provider HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSize+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxSize {
		return nil, fmt.Errorf("subtitle exceeds size limit")
	}
	return body, nil
}
