package pan

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/netx"
	"golang.org/x/time/rate"
)

const (
	qrcodeURL = "https://qrcodeapi.115.com"
	apiURL    = "https://proapi.115.com"
)

type Client struct {
	http             *resty.Client
	media            *http.Client
	ua               dynamicUAState
	pathCache        dirPathCache
	lifeFallback     webFallbackState
	listFallback     webFallbackState
	lifePageCooldown time.Duration
	now              func() time.Time
}

const (
	webFallbackPro405Threshold = 3
	webFallbackDuration        = 24 * time.Hour
	fallbackSaveTimeout        = 5 * time.Second
)

// FallbackSnapshot persists the 115 proapi/webapi 405 circuit-breaker state across restarts.
type FallbackSnapshot struct {
	Pro405Count      int   `json:"pro_405_count"`
	WebFallbackUntil int64 `json:"web_fallback_until,omitempty"`
}

// FallbackStore loads and persists named 405 circuit-breaker snapshots.
type FallbackStore interface {
	Load(ctx context.Context, name string) (FallbackSnapshot, bool, error)
	Save(ctx context.Context, name string, snap FallbackSnapshot) error
}

type webFallbackState struct {
	mu        sync.Mutex
	persistMu sync.Mutex
	name      string
	store     FallbackStore
	pro405    int
	webUntil  time.Time
}

// SetFallbackStore attaches persistent storage for 405 circuit-breaker state and
// restores any active windows previously saved.
func (client *Client) SetFallbackStore(ctx context.Context, store FallbackStore) {
	if store == nil {
		return
	}
	client.lifeFallback.attach(ctx, "life", store)
	client.listFallback.attach(ctx, "list", store)
}

func (s *webFallbackState) attach(ctx context.Context, name string, store FallbackStore) {
	snap, found, err := store.Load(ctx, name)
	if err != nil {
		slog.WarnContext(ctx, "load 115 fallback state failed", "name", name, "error", err)
	}
	s.mu.Lock()
	s.name = name
	s.store = store
	if err == nil && found {
		s.pro405 = max(snap.Pro405Count, 0)
		if snap.WebFallbackUntil > 0 {
			s.webUntil = time.Unix(snap.WebFallbackUntil, 0)
		} else {
			s.webUntil = time.Time{}
		}
	}
	s.mu.Unlock()
}

// persistLatest serializes DB writes and re-reads the newest in-memory snapshot
// under persistMu so concurrent state changes never overwrite newer state with older snapshots.
func (s *webFallbackState) persistLatest() {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	s.mu.Lock()
	store, name, snap := s.store, s.name, s.snapshotLocked()
	s.mu.Unlock()
	if store == nil || name == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), fallbackSaveTimeout)
	defer cancel()
	if err := store.Save(ctx, name, snap); err != nil {
		slog.Warn("save 115 fallback state failed", "name", name, "error", err)
	}
}

func (s *webFallbackState) snapshotLocked() FallbackSnapshot {
	var until int64
	if !s.webUntil.IsZero() {
		until = s.webUntil.Unix()
	}
	return FallbackSnapshot{Pro405Count: s.pro405, WebFallbackUntil: until}
}

func (s *webFallbackState) useWeb(now time.Time) bool {
	s.mu.Lock()
	if s.webUntil.IsZero() {
		s.mu.Unlock()
		return false
	}
	if now.Before(s.webUntil) {
		s.mu.Unlock()
		return true
	}
	s.webUntil = time.Time{}
	s.mu.Unlock()
	s.persistLatest()
	return false
}

func (s *webFallbackState) resetPro405() {
	s.mu.Lock()
	if s.pro405 == 0 {
		s.mu.Unlock()
		return
	}
	s.pro405 = 0
	s.mu.Unlock()
	s.persistLatest()
}

func (s *webFallbackState) clearWeb() {
	s.mu.Lock()
	if s.pro405 == 0 && s.webUntil.IsZero() {
		s.mu.Unlock()
		return
	}
	s.pro405 = 0
	s.webUntil = time.Time{}
	s.mu.Unlock()
	s.persistLatest()
}

func (s *webFallbackState) tripWeb(now time.Time) {
	s.mu.Lock()
	s.pro405 = 0
	s.webUntil = now.Add(webFallbackDuration)
	s.mu.Unlock()
	s.persistLatest()
}

func (s *webFallbackState) recordPro405(now time.Time) {
	s.mu.Lock()
	s.pro405++
	if s.pro405 >= webFallbackPro405Threshold {
		s.pro405 = 0
		s.webUntil = now.Add(webFallbackDuration)
	}
	s.mu.Unlock()
	s.persistLatest()
}

func (client *Client) nowTime() time.Time {
	if client.now != nil {
		return client.now()
	}
	return time.Now()
}

const (
	// requestTimeout bounds network I/O after throttling; media transfers only bound the
	// wait for response headers because video bodies stream for hours.
	requestTimeout = 35 * time.Second
	// requestGap paces API calls at 2 req/s to avoid tripping 115 risk control.
	requestGap = 500 * time.Millisecond
	// maxInFlight serializes API requests to avoid concurrent burst pressure on 115.
	maxInFlight = 1
	// maxInlineRetryWait caps waiting inside one request. A longer Retry-After
	// ends the request with an HTTPError hint so the task scheduler defers the
	// work instead of holding a worker.
	maxInlineRetryWait = 5 * time.Second
	// defaultLifePageCooldown mirrors p115strmhelper's 2s pause between life-event pages.
	defaultLifePageCooldown = 2 * time.Second
)

// New creates a 115 client. 115 is always reached directly: routing it through
// the upstream proxy is slower and trips risk control.
func New() *Client {
	// The transport starts the I/O timeout after shared throttling; a Client
	// timeout here would also count Retry-After waits against the I/O budget.
	httpClient := netx.NewRestyClient(nil, netx.RestyOptions{})
	httpClient.SetTransport(netx.NewThrottleTransport(netx.ThrottleOptions{
		Base:         httpClient.GetClient().Transport,
		Limiter:      rate.NewLimiter(rate.Every(requestGap), 1),
		MaxInFlight:  maxInFlight,
		Timeout:      requestTimeout,
		Retries:      2,
		RetryWait:    time.Second,
		MaxRetryWait: maxInlineRetryWait,
	}))

	mediaTransport := netx.NewTransport(nil)
	mediaTransport.ResponseHeaderTimeout = requestTimeout
	return &Client{
		http:             httpClient,
		media:            &http.Client{Transport: mediaTransport},
		lifePageCooldown: defaultLifePageCooldown,
		now:              time.Now,
	}
}

func (client *Client) Close() {
	client.http.GetClient().CloseIdleConnections()
	client.media.CloseIdleConnections()
	client.ua.mu.Lock()
	uaClient := client.ua.client
	client.ua.mu.Unlock()
	if uaClient != nil {
		uaClient.CloseIdleConnections()
	}
}

func (client *Client) request(request *resty.Request, method, endpoint string) (*resty.Response, error) {
	response, err := request.Execute(method, endpoint)
	if err != nil {
		return nil, err
	}
	if response.StatusCode() == http.StatusUnauthorized {
		return nil, ErrUnauthorized
	}
	if !response.IsSuccess() {
		return nil, &domain.HTTPError{Source: "115", StatusCode: response.StatusCode(), RetryAfter: domain.ParseRetryAfter(response.Header().Get("Retry-After"), time.Now())}
	}
	return response, nil
}

// Passport and QR polling use a numeric state; the file API uses a boolean.
type authResponse[T any] struct {
	State   int    `json:"state"`
	Code    int    `json:"code"`
	Message string `json:"message"`
	Error   string `json:"error"`
	Errno   int    `json:"errno"`
	Data    T      `json:"data"`
}

func authRequest[T any](client *Client, request *resty.Request, method, endpoint string) (T, error) {
	var result authResponse[T]
	response, err := client.request(request, method, endpoint)
	if err != nil {
		return result.Data, err
	}
	if err := json.Unmarshal(response.Body(), &result); err != nil {
		return result.Data, fmt.Errorf("decode 115 authorization response: %w", err)
	}
	if result.Error != "" {
		return result.Data, &apiError{Code: result.Errno, Message: result.Error}
	}
	if result.State != 1 || result.Code != 0 {
		return result.Data, &apiError{Code: result.Code, Message: result.Message}
	}
	return result.Data, nil
}
