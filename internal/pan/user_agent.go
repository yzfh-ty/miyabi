package pan

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ppxb/miyabi/internal/netx"
)

const (
	appVersionURL          = "https://appversion.115.com/1.0/web/1.0/api/getMultiVer"
	dynamicUACacheTTL      = time.Hour
	dynamicUAFailRetryTTL  = 5 * time.Minute
	dynamicUAFetchTimeout  = 5 * time.Second
	dynamicUAMaxBodyBytes  = 1 << 20
	fallbackUDownVersion   = "38.0.2"
	fallbackWangpanVersion = "36.2.20"
)

var dynamicIOSVersions = []string{
	"15_0", "15_1", "15_2", "15_3", "15_4", "15_5", "15_6", "15_7", "15_8",
	"16_0", "16_1", "16_2", "16_3", "16_4", "16_5", "16_6", "16_7",
	"17_0", "17_1", "17_2", "17_3", "17_4", "17_5",
	"18_0", "18_1",
}

type dynamicUAState struct {
	mu      sync.Mutex
	fetchMu sync.Mutex
	client  *http.Client
	url     string
	cached  string
	expires time.Time
}

// EnableDynamicUA enables hourly fetching of the latest 115 iOS App versions
// from appversion.115.com, matching p115strmhelper's UserAgentUtils.generate_u115_ios.
func (client *Client) EnableDynamicUA() {
	client.ua.mu.Lock()
	if client.ua.client == nil {
		client.ua.client = &http.Client{
			Transport: netx.NewTransport(nil),
			Timeout:   dynamicUAFetchTimeout,
		}
	}
	if client.ua.url == "" {
		client.ua.url = appVersionURL
	}
	client.ua.mu.Unlock()
}

func (client *Client) apiUserAgent(ctx context.Context) string {
	now := client.nowTime()
	client.ua.mu.Lock()
	httpClient := client.ua.client
	endpoint := client.ua.url
	if httpClient == nil {
		client.ua.mu.Unlock()
		return MediaUserAgent
	}
	if client.ua.cached != "" && now.Before(client.ua.expires) {
		ua := client.ua.cached
		client.ua.mu.Unlock()
		return ua
	}
	client.ua.mu.Unlock()

	client.ua.fetchMu.Lock()
	defer client.ua.fetchMu.Unlock()

	now = client.nowTime()
	client.ua.mu.Lock()
	if client.ua.cached != "" && now.Before(client.ua.expires) {
		ua := client.ua.cached
		client.ua.mu.Unlock()
		return ua
	}
	httpClient = client.ua.client
	endpoint = client.ua.url
	client.ua.mu.Unlock()
	if httpClient == nil {
		return MediaUserAgent
	}

	udownVer, wangpanVer, ok := fetch115IOSVersions(ctx, httpClient, endpoint)
	client.ua.mu.Lock()
	var ua string
	ttl := dynamicUACacheTTL
	if ok {
		ua = format115IOSUserAgent(udownVer, wangpanVer)
	} else {
		ttl = dynamicUAFailRetryTTL
		if client.ua.cached != "" {
			ua = client.ua.cached
		} else {
			ua = format115IOSUserAgent(udownVer, wangpanVer)
		}
	}
	client.ua.cached = ua
	client.ua.expires = client.nowTime().Add(ttl)
	client.ua.mu.Unlock()
	return ua
}

func fetch115IOSVersions(ctx context.Context, httpClient *http.Client, endpoint string) (udownVer, wangpanVer string, ok bool) {
	udownVer, wangpanVer = fallbackUDownVersion, fallbackWangpanVersion
	if endpoint == "" {
		return udownVer, wangpanVer, false
	}
	fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dynamicUAFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return udownVer, wangpanVer, false
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return udownVer, wangpanVer, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return udownVer, wangpanVer, false
	}
	var payload struct {
		State json.RawMessage `json:"state"`
		Data  map[string]struct {
			VersionCode string `json:"version_code"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, dynamicUAMaxBodyBytes)).Decode(&payload); err != nil {
		return udownVer, wangpanVer, false
	}
	if string(payload.State) != "true" && string(payload.State) != "1" {
		return udownVer, wangpanVer, false
	}
	gotAny := false
	if v := strings.TrimSpace(payload.Data["iOS-iPhone"].VersionCode); v != "" {
		udownVer = v
		gotAny = true
	}
	if v := strings.TrimSpace(payload.Data["115wangpan_iOS"].VersionCode); v != "" {
		wangpanVer = v
		gotAny = true
	}
	return udownVer, wangpanVer, gotAny
}

func format115IOSUserAgent(udownVer, wangpanVer string) string {
	buildNum := 15 + rand.N(7) // 15..21
	buildLetter := "ABCDE"[rand.N(5)]
	buildTail := 100 + rand.N(900) // 100..999
	osVer := dynamicIOSVersions[rand.N(len(dynamicIOSVersions))]
	clientTag := "115wangpan_ios/" + wangpanVer
	if rand.N(2) == 1 {
		clientTag = "UDown/" + udownVer
	}
	return fmt.Sprintf(
		"Mozilla/5.0 (iPhone; CPU iPhone OS %s like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/%d%c%d %s",
		osVer, buildNum, buildLetter, buildTail, clientTag,
	)
}
