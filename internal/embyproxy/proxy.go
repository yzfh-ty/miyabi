// Package embyproxy implements a lightweight Emby reverse proxy that intercepts
// .strm playback and responds with direct 302 redirects to 115/Guangya CDN URLs
// (resolved in-process through Miyabi's STRM relay using the client's User-Agent)
// or external HTTP .strm URLs, keeping media traffic off both Emby and Miyabi.
package embyproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/emby"
	"github.com/ppxb/miyabi/internal/export"
)

var (
	videoStreamPattern        = regexp.MustCompile(`(?i)^(?:/emby)?/Videos/([^/]+)/(?:stream|original)(?:\.[^/?]+)?$`)
	videoStreamSubpathPattern = regexp.MustCompile(`(?i)^(?:/emby)?/Videos/([^/]+)/stream/(.+)$`)
	itemDownloadPattern       = regexp.MustCompile(`(?i)^(?:/emby)?/Items/([^/]+)/Download$`)
	playbackInfoPattern       = regexp.MustCompile(`(?i)^(?:/emby)?/Items/([^/]+)/PlaybackInfo$`)
	baseHTMLPlayerPattern     = regexp.MustCompile(`(?i)^/web/modules/htmlvideoplayer/basehtmlplayer\.js$`)
	numericIDPattern          = regexp.MustCompile(`^\d+$`)
)

// ConfigProvider returns the current Emby integration settings.
type ConfigProvider func(context.Context) (emby.Config, error)

// STRMRelay resolves Miyabi file IDs to short-lived direct cloud media URLs.
type STRMRelay interface {
	StreamURL(ctx context.Context, fileID, userAgent string) (string, error)
}

// Behavior controls optional response-rewriting features of the Emby proxy.
type Behavior struct {
	ForceDirect bool
	DisableCORS bool
}

// Options configures an Emby reverse proxy instance.
type Options struct {
	Config ConfigProvider
	Relay  STRMRelay
	Logger *slog.Logger
	// Behavior optionally provides dynamic toggles; when nil both default to true.
	Behavior func() Behavior
	// Transport optionally overrides the HTTP transport used to talk to Emby (primarily for tests).
	Transport http.RoundTripper
}

// Proxy serves as an Emby reverse proxy with in-process 302 STRM redirection.
type Proxy struct {
	config     ConfigProvider
	relay      STRMRelay
	logger     *slog.Logger
	behavior   func() Behavior
	transport  http.RoundTripper
	httpClient *http.Client
	items      *itemCache
	now        func() time.Time

	proxyMu       sync.RWMutex
	cachedBaseURL string
	reverseProxy  *httputil.ReverseProxy
}

// New constructs a new Emby reverse proxy.
func New(opts Options) *Proxy {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	transport := opts.Transport
	if transport == nil {
		// Disable HTTP/2 upgrades toward Emby so WebSocket 101 handshakes
		// (/embywebsocket) pass through httputil.ReverseProxy reliably.
		transport = &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   15 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     false,
			MaxIdleConns:          100,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		}
	}
	return &Proxy{
		config:     opts.Config,
		relay:      opts.Relay,
		logger:     logger,
		behavior:   opts.Behavior,
		transport:  transport,
		httpClient: &http.Client{Transport: transport, Timeout: embyQueryTimeout},
		items:      newItemCache(),
		now:        time.Now,
	}
}

func (p *Proxy) currentBehavior() Behavior {
	if p.behavior != nil {
		return p.behavior()
	}
	return Behavior{ForceDirect: true, DisableCORS: true}
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	cfg, err := p.loadConfig(r.Context())
	if err != nil {
		p.logger.WarnContext(r.Context(), "load emby proxy config failed", "error", err)
		writeProxyError(w, http.StatusServiceUnavailable, "无法读取 Emby 配置")
		return
	}
	if cfg.ServerURL == "" {
		writeProxyError(w, http.StatusServiceUnavailable, "尚未在 Miyabi 设置中配置 Emby 服务器地址")
		return
	}
	targetURL, err := url.Parse(cfg.ServerURL)
	if err != nil || targetURL.Scheme == "" || targetURL.Host == "" {
		writeProxyError(w, http.StatusServiceUnavailable, "Emby 服务器地址配置无效")
		return
	}

	path := r.URL.Path

	// Normalize /videos/{id}/stream/{extra} to /videos/{id}/stream preserving query params.
	if match := videoStreamSubpathPattern.FindStringSubmatch(path); len(match) == 3 {
		redirectTo := "/videos/" + match[1] + "/stream"
		if r.URL.RawQuery != "" {
			redirectTo += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, redirectTo, http.StatusFound)
		return
	}

	// Intercept video stream and download requests for 302 redirection.
	if match := videoStreamPattern.FindStringSubmatch(path); len(match) == 2 {
		p.handleVideoStream(w, r, cfg, targetURL, match[1])
		return
	}
	if match := itemDownloadPattern.FindStringSubmatch(path); len(match) == 2 {
		p.handleVideoStream(w, r, cfg, targetURL, match[1])
		return
	}

	beh := p.currentBehavior()

	// Rewrite PlaybackInfo for .strm items to force DirectPlay and disable transcoding.
	if beh.ForceDirect {
		if match := playbackInfoPattern.FindStringSubmatch(path); len(match) == 2 {
			p.handlePlaybackInfo(w, r, cfg, targetURL, match[1])
			return
		}
	}

	// Patch Emby Web HTML5 player so <video> does not send crossorigin="anonymous" to 115 CDN.
	if beh.DisableCORS && baseHTMLPlayerPattern.MatchString(path) {
		p.handleBaseHTMLPlayer(w, r, targetURL)
		return
	}

	p.upstreamProxy(targetURL).ServeHTTP(w, r)
}

func (p *Proxy) loadConfig(ctx context.Context) (emby.Config, error) {
	if p.config == nil {
		return emby.Config{}, nil
	}
	cfg, err := p.config(ctx)
	if err != nil {
		return emby.Config{}, err
	}
	cfg.ServerURL = strings.TrimRight(strings.TrimSpace(cfg.ServerURL), "/")
	return cfg, nil
}

func (p *Proxy) upstreamProxy(target *url.URL) *httputil.ReverseProxy {
	base := target.String()
	p.proxyMu.RLock()
	if p.reverseProxy != nil && p.cachedBaseURL == base {
		rp := p.reverseProxy
		p.proxyMu.RUnlock()
		return rp
	}
	p.proxyMu.RUnlock()

	p.proxyMu.Lock()
	defer p.proxyMu.Unlock()
	if p.reverseProxy != nil && p.cachedBaseURL == base {
		return p.reverseProxy
	}
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.SetXForwarded()
		},
		Transport:     p.transport,
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() != nil {
				return
			}
			p.logger.WarnContext(r.Context(), "emby proxy upstream error", "path", r.URL.Path, "error", err)
			writeProxyError(w, http.StatusBadGateway, "无法连接到上游 Emby 服务器")
		},
	}
	p.cachedBaseURL = base
	p.reverseProxy = rp
	return rp
}

func (p *Proxy) handleVideoStream(w http.ResponseWriter, r *http.Request, cfg emby.Config, target *url.URL, itemID string) {
	// Pass HEAD requests through to Emby (matching MediaWarp's convention) so
	// clients probing headers receive Emby/HEAD probe metadata without triggering
	// unnecessary 302 churn.
	if r.Method != http.MethodGet {
		p.upstreamProxy(target).ServeHTTP(w, r)
		return
	}

	mediaSourceID := queryParamFold(r.URL.Query(), "mediasourceid")
	apiKey := extractAPIKey(r, "")
	if apiKey == "" {
		// Never fall back to the configured admin API key for unauthenticated
		// requests; let upstream Emby enforce authentication.
		p.upstreamProxy(target).ServeHTTP(w, r)
		return
	}

	redirectURL, ok, err := p.resolveRedirectURL(r.Context(), cfg, itemID, mediaSourceID, apiKey, r.UserAgent(), r.Host)
	if domain.IsKind(err, domain.KindRateLimited) {
		http.Error(w, domain.PublicMessage(err), http.StatusTooManyRequests)
		return
	}
	if err != nil {
		p.logger.WarnContext(r.Context(), "resolve emby 302 redirect failed; falling back to upstream",
			"item_id", itemID, "media_source_id", mediaSourceID, "error", err)
		p.upstreamProxy(target).ServeHTTP(w, r)
		return
	}
	if !ok {
		p.upstreamProxy(target).ServeHTTP(w, r)
		return
	}

	w.Header().Set("Cache-Control", "private, no-store")
	http.Redirect(w, r, redirectURL, http.StatusFound)
}

func (p *Proxy) resolveRedirectURL(ctx context.Context, cfg emby.Config, itemID, mediaSourceID, apiKey, userAgent, proxyHost string) (string, bool, error) {
	item, found, err := p.lookupItemForStream(ctx, cfg, itemID, mediaSourceID, apiKey)
	if err != nil || !found {
		return "", false, err
	}

	source, ok := selectMediaSource(item, mediaSourceID)
	rawTarget := ""
	if ok {
		rawTarget = strings.TrimSpace(source.Path)
	}
	// If Emby exposes the .strm disk path rather than its HTTP content, read it from disk.
	if rawTarget == "" || strings.HasSuffix(strings.ToLower(rawTarget), ".strm") {
		strmDiskPath := rawTarget
		if strmDiskPath == "" {
			strmDiskPath = item.Path
		}
		if content, readOK := p.readSTRMTarget(cfg, strmDiskPath); readOK {
			rawTarget = content
		}
	}

	// Only intercept items backed by a .strm file or an explicit HTTP/Miyabi media path.
	isSTRMItem := strings.HasSuffix(strings.ToLower(strings.TrimSpace(item.Path)), ".strm")
	if !isSTRMItem && export.ParseSTRMFileID(rawTarget) == "" && !(ok && strings.EqualFold(source.Protocol, "Http")) {
		return "", false, nil
	}

	// Priority 1: Miyabi-managed 115/Guangya .strm -> resolve fresh CDN URL in-process
	// using the client's exact User-Agent. Skip local: file IDs so Emby handles local playback.
	if fileID := export.ParseSTRMFileID(rawTarget); fileID != "" {
		if strings.HasPrefix(fileID, domain.LocalFileIDPrefix) || p.relay == nil {
			return "", false, nil
		}
		streamURL, err := p.relay.StreamURL(ctx, fileID, userAgent)
		if err != nil {
			return "", false, fmt.Errorf("resolve strm file %s: %w", fileID, err)
		}
		streamURL = strings.TrimSpace(streamURL)
		if streamURL == "" {
			return "", false, nil
		}
		return streamURL, true, nil
	}

	// Priority 2: Generic HTTPStrm URL (e.g. 115helper or external HTTP .strm).
	parsed, err := url.Parse(rawTarget)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", false, nil
	}
	// Guard against self-redirect loops.
	if proxyHost != "" && strings.EqualFold(parsed.Host, proxyHost) {
		return "", false, nil
	}
	return parsed.String(), true, nil
}

func (p *Proxy) lookupItemForStream(ctx context.Context, cfg emby.Config, itemID, mediaSourceID, apiKey string) (embyItem, bool, error) {
	// Emby 4.9+ prefixes MediaSourceId with "mediasource_". Try the stripped
	// MediaSourceId first when numeric (handles multi-version items), then fall
	// back to the path itemID.
	stripped := strings.TrimPrefix(mediaSourceID, "mediasource_")
	if stripped != "" && stripped != itemID && numericIDPattern.MatchString(stripped) {
		if item, ok, err := p.queryEmbyItem(ctx, cfg, stripped, apiKey); err == nil && ok {
			return item, true, nil
		}
	}
	return p.queryEmbyItem(ctx, cfg, itemID, apiKey)
}

func selectMediaSource(item embyItem, mediaSourceID string) (embyMediaSource, bool) {
	if len(item.MediaSources) == 0 {
		return embyMediaSource{}, false
	}
	if mediaSourceID != "" {
		stripped := strings.TrimPrefix(mediaSourceID, "mediasource_")
		for _, src := range item.MediaSources {
			if src.ID == mediaSourceID || strings.TrimPrefix(src.ID, "mediasource_") == stripped {
				return src, true
			}
		}
	}
	return item.MediaSources[0], true
}

func (p *Proxy) handlePlaybackInfo(w http.ResponseWriter, r *http.Request, cfg emby.Config, target *url.URL, pathItemID string) {
	apiKey := extractAPIKey(r, "")
	authPair := extractAuthQueryPair("", r)

	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.SetXForwarded()
			// Request uncompressed JSON so ModifyResponse can edit cleanly.
			pr.Out.Header.Del("Accept-Encoding")
		},
		Transport: p.transport,
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode != http.StatusOK {
				return nil
			}
			if !strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "application/json") {
				return nil
			}
			body, err := io.ReadAll(io.LimitReader(resp.Body, maxEmbyBodyBytes))
			_ = resp.Body.Close()
			if err != nil {
				return err
			}
			modified, changed := p.rewritePlaybackInfo(r.Context(), cfg, pathItemID, apiKey, authPair, body)
			if !changed {
				resp.Body = io.NopCloser(bytes.NewReader(body))
				resp.ContentLength = int64(len(body))
				resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
				return nil
			}
			resp.Header.Del("Content-Encoding")
			resp.Header.Set("Content-Type", "application/json; charset=utf-8")
			resp.Header.Set("Content-Length", strconv.Itoa(len(modified)))
			resp.ContentLength = int64(len(modified))
			resp.Body = io.NopCloser(bytes.NewReader(modified))
			return nil
		},
		ErrorHandler: p.upstreamProxy(target).ErrorHandler,
	}
	rp.ServeHTTP(w, r)
}

func (p *Proxy) rewritePlaybackInfo(ctx context.Context, cfg emby.Config, pathItemID, apiKey, fallbackAuthPair string, body []byte) ([]byte, bool) {
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return body, false
	}
	rawSources, ok := payload["MediaSources"].([]any)
	if !ok || len(rawSources) == 0 {
		return body, false
	}
	changed := false
	for _, entry := range rawSources {
		src, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		if boolField(src, "IsInfiniteStream") || boolField(src, "RequiresOpening") {
			continue
		}
		sourceID := stringField(src, "Id")
		if sourceID == "" {
			continue
		}
		itemID := stringField(src, "ItemId")
		if itemID == "" {
			itemID = pathItemID
		}
		if !p.isRedirectableMediaSource(ctx, cfg, itemID, sourceID, apiKey, src) {
			continue
		}

		src["SupportsDirectPlay"] = true
		src["SupportsDirectStream"] = true
		src["SupportsTranscoding"] = false
		delete(src, "TranscodingUrl")
		delete(src, "TranscodingContainer")
		delete(src, "TranscodingSubProtocol")
		delete(src, "TrancodeLiveStartIndex")
		delete(src, "TranscodeLiveStartIndex")

		existingDirect := stringField(src, "DirectStreamUrl")
		authPair := extractAuthQueryPair(existingDirect, nil)
		if authPair == "" {
			authPair = fallbackAuthPair
		}
		directURL := fmt.Sprintf("/Videos/%s/stream?MediaSourceId=%s&Static=true", url.PathEscape(itemID), url.QueryEscape(sourceID))
		if authPair != "" {
			directURL += "&" + authPair
		}
		src["DirectStreamUrl"] = directURL
		changed = true
	}
	if !changed {
		return body, false
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return body, false
	}
	return encoded, true
}

func (p *Proxy) isRedirectableMediaSource(ctx context.Context, cfg emby.Config, itemID, sourceID, apiKey string, src map[string]any) bool {
	srcPath := stringField(src, "Path")
	protocol := stringField(src, "Protocol")
	if fileID := export.ParseSTRMFileID(srcPath); fileID != "" {
		return !strings.HasPrefix(fileID, domain.LocalFileIDPrefix)
	}
	if strings.EqualFold(protocol, "Http") && (strings.HasPrefix(srcPath, "http://") || strings.HasPrefix(srcPath, "https://")) {
		return true
	}
	if strings.HasSuffix(strings.ToLower(srcPath), ".strm") {
		return p.isCloudSTRMPath(cfg, srcPath)
	}
	item, found, err := p.lookupItemForStream(ctx, cfg, itemID, sourceID, apiKey)
	if err != nil || !found {
		return false
	}
	if !strings.HasSuffix(strings.ToLower(strings.TrimSpace(item.Path)), ".strm") {
		return false
	}
	return p.isCloudSTRMPath(cfg, item.Path)
}

func (p *Proxy) isCloudSTRMPath(cfg emby.Config, strmPath string) bool {
	if content, ok := p.readSTRMTarget(cfg, strmPath); ok {
		if fileID := export.ParseSTRMFileID(content); strings.HasPrefix(fileID, domain.LocalFileIDPrefix) {
			return false
		}
	}
	return true
}

func (p *Proxy) handleBaseHTMLPlayer(w http.ResponseWriter, r *http.Request, target *url.URL) {
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.SetXForwarded()
			pr.Out.Header.Del("Accept-Encoding")
			pr.Out.Header.Del("If-None-Match")
			pr.Out.Header.Del("If-Modified-Since")
		},
		Transport: p.transport,
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode != http.StatusOK {
				return nil
			}
			body, err := io.ReadAll(io.LimitReader(resp.Body, maxEmbyBodyBytes))
			_ = resp.Body.Close()
			if err != nil {
				return err
			}
			patched := bytes.ReplaceAll(
				body,
				[]byte(`mediaSource.IsRemote&&"DirectPlay"===playMethod?null:"anonymous"`),
				[]byte("null"),
			)
			resp.Header.Del("Content-Encoding")
			resp.Header.Del("ETag")
			resp.Header.Del("Last-Modified")
			resp.Header.Set("Cache-Control", "no-cache")
			resp.Header.Set("Content-Length", strconv.Itoa(len(patched)))
			resp.ContentLength = int64(len(patched))
			resp.Body = io.NopCloser(bytes.NewReader(patched))
			return nil
		},
		ErrorHandler: p.upstreamProxy(target).ErrorHandler,
	}
	rp.ServeHTTP(w, r)
}

func stringField(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return strings.TrimSpace(v)
}

func boolField(m map[string]any, key string) bool {
	v, _ := m[key].(bool)
	return v
}

func writeProxyError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}
