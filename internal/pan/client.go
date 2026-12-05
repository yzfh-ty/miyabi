package pan

import (
	"encoding/json"
	"fmt"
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
	lifeFallback     webFallbackState
	listFallback     webFallbackState
	lifePageCooldown time.Duration
	now              func() time.Time
}

const (
	webFallbackPro405Threshold = 3
	webFallbackDuration        = 24 * time.Hour
)

type webFallbackState struct {
	mu       sync.Mutex
	pro405   int
	webUntil time.Time
}

func (s *webFallbackState) useWeb(now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.webUntil.IsZero() {
		return false
	}
	if now.Before(s.webUntil) {
		return true
	}
	s.webUntil = time.Time{}
	return false
}

func (s *webFallbackState) resetPro405() {
	s.mu.Lock()
	s.pro405 = 0
	s.mu.Unlock()
}

func (s *webFallbackState) clearWeb() {
	s.mu.Lock()
	s.pro405 = 0
	s.webUntil = time.Time{}
	s.mu.Unlock()
}

func (s *webFallbackState) tripWeb(now time.Time) {
	s.mu.Lock()
	s.pro405 = 0
	s.webUntil = now.Add(webFallbackDuration)
	s.mu.Unlock()
}

func (s *webFallbackState) recordPro405(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pro405++
	if s.pro405 >= webFallbackPro405Threshold {
		s.pro405 = 0
		s.webUntil = now.Add(webFallbackDuration)
	}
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
