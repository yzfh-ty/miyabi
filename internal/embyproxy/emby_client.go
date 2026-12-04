package embyproxy

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/ppxb/miyabi/internal/emby"
)

const (
	itemCacheTTL     = 60 * time.Second
	maxItemCacheSize = 2048
	maxSTRMFileBytes = 4096
	maxEmbyBodyBytes = 4 << 20
	embyQueryTimeout = 10 * time.Second
)

var authTokenPattern = regexp.MustCompile(`(?i)\bToken="([^"]+)"`)

type embyItemsResponse struct {
	Items []embyItem `json:"Items"`
}

type embyItem struct {
	ID           string            `json:"Id"`
	Path         string            `json:"Path"`
	MediaSources []embyMediaSource `json:"MediaSources"`
}

type embyMediaSource struct {
	ID               string `json:"Id"`
	ItemID           string `json:"ItemId"`
	Path             string `json:"Path"`
	Protocol         string `json:"Protocol"`
	DirectStreamURL  string `json:"DirectStreamUrl"`
	IsInfiniteStream bool   `json:"IsInfiniteStream"`
	RequiresOpening  bool   `json:"RequiresOpening"`
}

type cachedEmbyItem struct {
	item      embyItem
	expiresAt time.Time
}

type itemCache struct {
	mu      sync.Mutex
	entries map[string]cachedEmbyItem
}

func newItemCache() *itemCache {
	return &itemCache{entries: make(map[string]cachedEmbyItem)}
}

func (c *itemCache) get(key string, now time.Time) (embyItem, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return embyItem{}, false
	}
	if now.After(entry.expiresAt) {
		delete(c.entries, key)
		return embyItem{}, false
	}
	return entry.item, true
}

func (c *itemCache) set(key string, item embyItem, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= maxItemCacheSize {
		for k, v := range c.entries {
			if now.After(v.expiresAt) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= maxItemCacheSize {
			clear(c.entries)
		}
	}
	c.entries[key] = cachedEmbyItem{item: item, expiresAt: now.Add(itemCacheTTL)}
}

// queryEmbyItem fetches Path and MediaSources for an item ID from Emby using
// the caller's token, caching hits per-token so consecutive playback/Range
// requests avoid redundant calls without sharing cache across callers.
func (p *Proxy) queryEmbyItem(ctx context.Context, cfg emby.Config, itemID, apiKey string) (embyItem, bool, error) {
	itemID = strings.TrimSpace(itemID)
	apiKey = strings.TrimSpace(apiKey)
	if itemID == "" || cfg.ServerURL == "" || apiKey == "" {
		return embyItem{}, false, nil
	}
	tokenHash := sha256.Sum256([]byte(apiKey))
	cacheKey := fmt.Sprintf("%s|%s|%x", cfg.ServerURL, itemID, tokenHash[:8])
	now := p.now()
	if item, ok := p.items.get(cacheKey, now); ok {
		return item, true, nil
	}

	endpoint, err := url.Parse(cfg.ServerURL)
	if err != nil {
		return embyItem{}, false, fmt.Errorf("parse emby server URL: %w", err)
	}
	endpoint = endpoint.JoinPath("Items")
	q := endpoint.Query()
	q.Set("Ids", itemID)
	q.Set("Limit", "1")
	q.Set("Fields", "Path,MediaSources")
	q.Set("Recursive", "true")
	q.Set("api_key", apiKey)
	endpoint.RawQuery = q.Encode()

	reqCtx, cancel := context.WithTimeout(ctx, embyQueryTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return embyItem{}, false, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Emby-Token", apiKey)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return embyItem{}, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.CopyN(io.Discard, resp.Body, 4096)
		return embyItem{}, false, fmt.Errorf("emby Items query returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxEmbyBodyBytes))
	if err != nil {
		return embyItem{}, false, err
	}
	var decoded embyItemsResponse
	if err := json.Unmarshal(body, &decoded); err != nil {
		return embyItem{}, false, fmt.Errorf("decode emby Items response: %w", err)
	}
	if len(decoded.Items) == 0 {
		return embyItem{}, false, nil
	}
	item := decoded.Items[0]
	p.items.set(cacheKey, item, p.now())
	return item, true, nil
}

// extractAPIKey reads an Emby token from query parameters or request headers,
// falling back to the configured API key.
func extractAPIKey(r *http.Request, fallback string) string {
	if r != nil {
		if token := queryParamFold(r.URL.Query(), "api_key"); token != "" {
			return token
		}
		if token := queryParamFold(r.URL.Query(), "x-emby-token"); token != "" {
			return token
		}
		if token := strings.TrimSpace(r.Header.Get("X-Emby-Token")); token != "" {
			return token
		}
		if token := strings.TrimSpace(r.Header.Get("X-MediaBrowser-Token")); token != "" {
			return token
		}
		for _, header := range []string{"X-Emby-Authorization", "Authorization"} {
			if match := authTokenPattern.FindStringSubmatch(r.Header.Get(header)); len(match) == 2 {
				if token := strings.TrimSpace(match[1]); token != "" {
					return token
				}
			}
		}
	}
	return strings.TrimSpace(fallback)
}

func queryParamFold(values url.Values, name string) string {
	for k, v := range values {
		if strings.EqualFold(k, name) && len(v) > 0 {
			if trimmed := strings.TrimSpace(v[0]); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

// extractAuthQueryPair extracts an "api_key=..." or "X-Emby-Token=..." pair
// from a DirectStreamUrl or the incoming request query so rewritten direct
// stream URLs stay authenticated.
func extractAuthQueryPair(rawURL string, r *http.Request) string {
	if rawURL != "" {
		if parsed, err := url.Parse(rawURL); err == nil {
			q := parsed.Query()
			if v := queryParamFold(q, "api_key"); v != "" {
				return "api_key=" + url.QueryEscape(v)
			}
			if v := queryParamFold(q, "x-emby-token"); v != "" {
				return "X-Emby-Token=" + url.QueryEscape(v)
			}
		}
	}
	if r != nil {
		q := r.URL.Query()
		if v := queryParamFold(q, "api_key"); v != "" {
			return "api_key=" + url.QueryEscape(v)
		}
		if v := queryParamFold(q, "x-emby-token"); v != "" {
			return "X-Emby-Token=" + url.QueryEscape(v)
		}
		if token := extractAPIKey(r, ""); token != "" {
			return "X-Emby-Token=" + url.QueryEscape(token)
		}
	}
	return ""
}

// readSTRMTarget maps an Emby .strm path back to Miyabi's Emby export directory
// and reads its first non-empty line. Paths outside cfg.LocalDir are rejected.
func (p *Proxy) readSTRMTarget(cfg emby.Config, embyPath string) (string, bool) {
	if !strings.HasSuffix(strings.ToLower(strings.TrimSpace(embyPath)), ".strm") || cfg.LocalDir == "" {
		return "", false
	}

	candidates := make([]string, 0, 2)
	if mapped, ok := mapEmbyPathToLocal(embyPath, cfg.MediaPath, cfg.LocalDir); ok {
		candidates = append(candidates, mapped)
	}
	candidates = append(candidates, filepath.FromSlash(embyPath))

	for _, candidate := range candidates {
		clean := filepath.Clean(candidate)
		if !withinRoot(clean, cfg.LocalDir) {
			continue
		}
		f, err := os.Open(clean)
		if err != nil {
			continue
		}
		raw, readErr := io.ReadAll(io.LimitReader(f, maxSTRMFileBytes))
		_ = f.Close()
		if readErr != nil {
			continue
		}
		for _, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" {
				return trimmed, true
			}
		}
	}
	return "", false
}

func mapEmbyPathToLocal(embyPath, mediaPath, localDir string) (string, bool) {
	mediaPath = strings.TrimSpace(mediaPath)
	localDir = strings.TrimSpace(localDir)
	if mediaPath == "" || localDir == "" {
		return "", false
	}
	normEmby := strings.ReplaceAll(embyPath, `\`, "/")
	normMedia := strings.ReplaceAll(mediaPath, `\`, "/")
	windows := strings.HasPrefix(normMedia, "//") || (len(normMedia) > 1 && normMedia[1] == ':')
	if !windows {
		normEmby, normMedia = embyPath, mediaPath
	}
	normMedia = strings.TrimRight(normMedia, "/")
	if len(normEmby) <= len(normMedia) || normEmby[len(normMedia)] != '/' {
		return "", false
	}
	// Windows may return a different case for the configured root. Keep the
	// spelling of the relative path for the local filesystem.
	prefix, rel := normEmby[:len(normMedia)], normEmby[len(normMedia)+1:]
	if (prefix != normMedia && !(windows && strings.EqualFold(prefix, normMedia))) || rel == "" {
		return "", false
	}
	joined := filepath.Join(localDir, filepath.FromSlash(rel))
	if !withinRoot(joined, localDir) {
		return "", false
	}
	return joined, true
}

func withinRoot(target, root string) bool {
	if root == "" {
		return false
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return false
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(absRoot, absTarget)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}
