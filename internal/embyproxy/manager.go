package embyproxy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/emby"
	"github.com/ppxb/miyabi/internal/ent"
)

const (
	SettingKey    = "emby.proxy.config"
	DefaultListen = ":8091"
)

// Settings holds persisted configuration for the built-in Emby 302 reverse proxy.
type Settings struct {
	PublishedPort int    `json:"published_port,omitempty"`
	Enabled       bool   `json:"enabled"`
	Listen        string `json:"listen"`
	ServerURL     string `json:"server_url,omitempty"`
	APIKey        string `json:"api_key,omitempty"`
	ForceDirect   *bool  `json:"force_direct,omitempty"`
	DisableCORS   *bool  `json:"disable_cors,omitempty"`
}

// Status combines persisted settings with live server runtime state.
type Status struct {
	Settings
	Running            bool   `json:"running"`
	ListenAddress      string `json:"listen_address,omitempty"`
	EffectiveServerURL string `json:"effective_server_url,omitempty"`
	LastError          string `json:"last_error,omitempty"`
}

func (s Settings) forceDirectEnabled() bool {
	return s.ForceDirect == nil || *s.ForceDirect
}

func (s Settings) disableCORSEnabled() bool {
	return s.DisableCORS == nil || *s.DisableCORS
}

func boolPtr(v bool) *bool { return &v }

// Normalize trims fields, applies defaults, and validates listen/URL syntax.
func (s *Settings) Normalize(mainListen string) error {
	if s.PublishedPort < 0 || s.PublishedPort > 65535 {
		return domain.E(domain.KindInvalid, "宿主机发布端口须在 1–65535 之间", nil)
	}
	s.Listen = strings.TrimSpace(s.Listen)
	if s.Listen == "" {
		s.Listen = DefaultListen
	}
	s.ServerURL = strings.TrimRight(strings.TrimSpace(s.ServerURL), "/")
	s.APIKey = strings.TrimSpace(s.APIKey)
	if s.ForceDirect == nil {
		s.ForceDirect = boolPtr(true)
	}
	if s.DisableCORS == nil {
		s.DisableCORS = boolPtr(true)
	}

	_, listenPort, err := net.SplitHostPort(s.Listen)
	if err == nil {
		_, err = strconv.ParseUint(listenPort, 10, 16)
	}
	if err != nil {
		return domain.E(domain.KindInvalid, fmt.Sprintf("反代监听地址格式无效: %s", s.Listen), err)
	}
	if mainListen != "" && s.Listen == mainListen {
		return domain.E(domain.KindInvalid, "反代监听地址不能与 Miyabi 主服务监听地址相同", nil)
	}
	if s.ServerURL != "" {
		u, err := url.Parse(s.ServerURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return domain.E(domain.KindInvalid, "上游 Emby 服务器地址格式不正确，需包含 http:// 或 https://", err)
		}
	}
	return nil
}

// ManagerOptions wires the runtime manager for the built-in Emby 302 reverse proxy.
type ManagerOptions struct {
	DB         *ent.Client
	MainListen string
	EnvListen  string
	EmbyConfig ConfigProvider
	Relay      STRMRelay
	Logger     *slog.Logger
	Transport  http.RoundTripper
	ListenFunc func(network, address string) (net.Listener, error)
}

// Manager persists Emby proxy settings and manages hot start/stop/rebind of its HTTP server.
type Manager struct {
	db         *ent.Client
	mainListen string
	embyConfig ConfigProvider
	logger     *slog.Logger
	listenFn   func(network, address string) (net.Listener, error)
	proxy      *Proxy

	// opMu serializes Start, Update, and Close lifecycle transitions.
	opMu sync.Mutex

	mu         sync.Mutex
	settings   Settings
	running    bool
	closed     bool
	listenAddr string
	lastError  string
	server     *http.Server
	baseCtx    context.Context
	started    bool
	wg         sync.WaitGroup
}

// NewManager loads persisted settings (or seeds from MIYABI_EMBY_PROXY_LISTEN)
// without starting the network listener until Start is called.
func NewManager(ctx context.Context, opts ManagerOptions) (*Manager, error) {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	listenFn := opts.ListenFunc
	if listenFn == nil {
		listenFn = net.Listen
	}
	envListen := strings.TrimSpace(opts.EnvListen)
	if envListen == "" {
		envListen = strings.TrimSpace(os.Getenv("MIYABI_EMBY_PROXY_LISTEN"))
	}
	initial := Settings{
		Enabled:     envListen != "",
		Listen:      envListen,
		ForceDirect: boolPtr(true),
		DisableCORS: boolPtr(true),
	}
	if initial.Listen == "" {
		initial.Listen = DefaultListen
	}
	if opts.DB != nil {
		loaded, found, err := database.LoadSetting[Settings](ctx, opts.DB, SettingKey)
		if err != nil {
			return nil, fmt.Errorf("load emby proxy setting: %w", err)
		}
		if found {
			initial = loaded
		}
	}
	if err := initial.Normalize(opts.MainListen); err != nil {
		return nil, err
	}

	m := &Manager{
		db:         opts.DB,
		mainListen: opts.MainListen,
		embyConfig: opts.EmbyConfig,
		logger:     logger,
		listenFn:   listenFn,
		settings:   initial,
	}
	m.proxy = New(Options{
		Config:    m.effectiveEmbyConfig,
		Relay:     opts.Relay,
		Logger:    logger,
		Transport: opts.Transport,
		Behavior:  m.behavior,
	})
	return m, nil
}

func (m *Manager) behavior() Behavior {
	m.mu.Lock()
	defer m.mu.Unlock()
	return Behavior{
		ForceDirect: m.settings.forceDirectEnabled(),
		DisableCORS: m.settings.disableCORSEnabled(),
	}
}

func (m *Manager) effectiveEmbyConfig(ctx context.Context) (emby.Config, error) {
	var base emby.Config
	if m.embyConfig != nil {
		loaded, err := m.embyConfig(ctx)
		if err != nil {
			return emby.Config{}, err
		}
		base = loaded
	}
	m.mu.Lock()
	overrideURL := m.settings.ServerURL
	overrideKey := m.settings.APIKey
	m.mu.Unlock()
	if overrideURL != "" {
		base.ServerURL = overrideURL
	}
	if overrideKey != "" {
		base.APIKey = overrideKey
	}
	return base, nil
}

// Start activates the proxy listener if enabled in settings. Errors binding the
// port are logged and stored in Status.LastError instead of aborting app startup.
func (m *Manager) Start(ctx context.Context) {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.baseCtx = ctx
	m.started = true
	enabled := m.settings.Enabled
	listen := m.settings.Listen
	running := m.running
	m.mu.Unlock()
	if enabled && !running {
		if err := m.startServer(listen); err != nil {
			m.logger.ErrorContext(ctx, "start Emby 302 reverse proxy failed", "address", listen, "error", err)
		}
	}
}

// Close gracefully shuts down the proxy server if running.
func (m *Manager) Close() {
	m.opMu.Lock()
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	m.stopServer()
	m.opMu.Unlock()
	m.wg.Wait()
}

// Status returns the current persisted settings alongside live runtime state.
func (m *Manager) Status(ctx context.Context) (Status, error) {
	eff, _ := m.effectiveEmbyConfig(ctx)
	m.mu.Lock()
	defer m.mu.Unlock()
	return Status{
		Settings:           m.settings,
		Running:            m.running,
		ListenAddress:      m.listenAddr,
		EffectiveServerURL: eff.ServerURL,
		LastError:          m.lastError,
	}, nil
}

// Update validates, persists, and hot-applies Emby proxy settings.
func (m *Manager) Update(ctx context.Context, next Settings) (Status, error) {
	if err := next.Normalize(m.mainListen); err != nil {
		return Status{}, err
	}
	if next.Enabled {
		// Verify we have an Emby target URL either here or in Emby settings.
		targetURL := next.ServerURL
		if targetURL == "" && m.embyConfig != nil {
			if embyCfg, err := m.embyConfig(ctx); err == nil {
				targetURL = strings.TrimSpace(embyCfg.ServerURL)
			}
		}
		if targetURL == "" {
			return Status{}, domain.E(domain.KindInvalid, "启用反代前请填写上游 Emby 地址（或先在上方 Emby 设置中配置服务器地址）", nil)
		}
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return Status{}, domain.E(domain.KindInvalid, "Emby 反代管理器已关闭", nil)
	}
	prev := m.settings
	started := m.started
	running := m.running
	m.mu.Unlock()

	// Pre-bind a new listener before persisting or tearing down the previous
	// listener so a failed bind leaves a healthy running proxy untouched.
	var newListener net.Listener
	if started && next.Enabled && (!running || prev.Listen != next.Listen) {
		ln, err := m.listenFn("tcp", next.Listen)
		if err != nil {
			if !running {
				m.mu.Lock()
				m.lastError = err.Error()
				m.mu.Unlock()
			}
			return Status{}, domain.E(domain.KindInvalid, fmt.Sprintf("反代端口 %s 启动失败: %v", next.Listen, err), err)
		}
		newListener = ln
	}

	if m.db != nil {
		if err := database.SaveSetting(ctx, m.db, SettingKey, next); err != nil {
			if newListener != nil {
				_ = newListener.Close()
			}
			return Status{}, fmt.Errorf("save emby proxy setting: %w", err)
		}
	}

	m.mu.Lock()
	m.settings = next
	m.lastError = ""
	m.mu.Unlock()

	if started {
		if !next.Enabled {
			m.stopServer()
		} else if newListener != nil {
			m.stopServer()
			m.serveListener(next.Listen, newListener)
		}
	}
	return m.Status(ctx)
}

func (m *Manager) startServer(addr string) error {
	ln, err := m.listenFn("tcp", addr)
	if err != nil {
		m.mu.Lock()
		m.running = false
		m.listenAddr = ""
		m.lastError = err.Error()
		m.mu.Unlock()
		return err
	}
	m.serveListener(addr, ln)
	return nil
}

func (m *Manager) serveListener(addr string, ln net.Listener) {
	m.mu.Lock()
	baseCtx := m.baseCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	srv := &http.Server{
		Addr:              addr,
		Handler:           m.proxy,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return baseCtx },
	}
	m.server = srv
	m.running = true
	m.listenAddr = ln.Addr().String()
	m.lastError = ""
	m.wg.Add(1)
	m.mu.Unlock()

	m.logger.Info("Emby 302 reverse proxy started", "address", ln.Addr().String())
	go func() {
		defer m.wg.Done()
		err := srv.Serve(ln)
		m.mu.Lock()
		if m.server == srv {
			m.running = false
			m.listenAddr = ""
			m.server = nil
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				m.lastError = err.Error()
			}
		}
		m.mu.Unlock()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			m.logger.Error("Emby 302 reverse proxy stopped with error", "address", addr, "error", err)
		} else {
			m.logger.Info("Emby 302 reverse proxy stopped", "address", addr)
		}
	}()
}

func (m *Manager) stopServer() {
	m.mu.Lock()
	srv := m.server
	m.server = nil
	m.running = false
	m.listenAddr = ""
	m.mu.Unlock()
	if srv == nil {
		return
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}
