package life

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/drive"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/pan"
	"github.com/ppxb/miyabi/internal/syncx"
)

const settingsKey = "monitor.115.life"
const DefaultMinutes = 5

type Account struct {
	AccountID string `json:"account_id"`
	Enabled   bool   `json:"enabled"`
	Mounts    int    `json:"mounts"`
	LastCheck int64  `json:"last_check,omitempty"`
	RetryAt   int64  `json:"retry_at,omitempty"`
	Error     string `json:"error,omitempty"`
}

type Status struct {
	Minutes  int       `json:"minutes"`
	Accounts []Account `json:"accounts"`
}

type subscription struct {
	NeedsRepair bool
	Cookie      string
	Cursor      pan.LifeCursor
	LastCheck   int64
	RetryAt     int64
	Error       string
}

type config struct {
	Minutes  int
	Accounts map[string]subscription
}

type qrSession struct {
	id         string
	expires    time.Time
	login      *pan.Login
	authorized bool
	polling    sync.Mutex
}

type provider interface {
	BeginLifeLogin(context.Context) (*pan.Login, string, error)
	LoginStatus(context.Context, *pan.Login) (pan.LoginState, error)
	ExchangeLifeCookie(context.Context, *pan.Login) (string, error)
	LifeAccount(context.Context, string) (pan.Account, error)
	EnableLife(context.Context, string) error
	LifeEvents(context.Context, string, pan.LifeCursor) ([]pan.LifeEvent, error)
}

type Service struct {
	db       *ent.Client
	logger   *slog.Logger
	client   provider
	sources  func(context.Context) ([]domain.LibrarySource, error)
	open     func(context.Context, domain.LibrarySource) (drive.Session, error)
	enqueue  func(context.Context, *ent.Tx, domain.LibrarySource, *domain.ScanChanges) (int, bool, error)
	pollLock syncx.ContextLock
	mu       sync.Mutex
	sessions map[string]*qrSession
	wake     chan struct{}
}

func New(db *ent.Client, client provider, logger *slog.Logger,
	sources func(context.Context) ([]domain.LibrarySource, error),
	open func(context.Context, domain.LibrarySource) (drive.Session, error),
	enqueue func(context.Context, *ent.Tx, domain.LibrarySource, *domain.ScanChanges) (int, bool, error),
) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		logger:   logger.With("type", "115 事件监控"),
		db:       db,
		client:   client,
		sources:  sources,
		open:     open,
		enqueue:  enqueue,
		sessions: make(map[string]*qrSession),
		wake:     make(chan struct{}, 1),
	}
}

func (s *Service) load(ctx context.Context) (config, error) {
	cfg, _, err := database.LoadSetting[config](ctx, s.db, settingsKey)
	if cfg.Minutes < 1 {
		cfg.Minutes = DefaultMinutes
	}
	if cfg.Accounts == nil {
		cfg.Accounts = make(map[string]subscription)
	}
	return cfg, err
}

func (s *Service) save(ctx context.Context, cfg config) error {
	if err := database.SaveSetting(ctx, s.db, settingsKey, cfg); err != nil {
		return err
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return nil
}

type mounts map[string][]domain.LibrarySource

func (s *Service) mounted(ctx context.Context) (mounts, error) {
	list, err := s.sources(ctx)
	if err != nil {
		return nil, err
	}
	result := make(mounts)
	for _, source := range list {
		if (source.Provider == drive.Provider115 || source.Provider == "") && source.AccountID != "" && source.AccountID != domain.LocalAccountID {
			result[source.AccountID] = append(result[source.AccountID], source)
		}
	}
	return result, nil
}

func (s *Service) MonitoredAccounts(ctx context.Context) (map[string]bool, error) {
	cfg, err := s.load(ctx)
	if err != nil {
		return nil, err
	}
	result := make(map[string]bool, len(cfg.Accounts))
	for id, entry := range cfg.Accounts {
		result[id] = entry.Cookie != ""
	}
	return result, nil
}

func (s *Service) Status(ctx context.Context) (Status, error) {
	roots, err := s.mounted(ctx)
	if err != nil {
		return Status{}, err
	}
	cfg, err := s.load(ctx)
	if err != nil {
		return Status{}, err
	}
	for id := range cfg.Accounts {
		if _, ok := roots[id]; !ok {
			roots[id] = nil
		}
	}
	result := Status{Minutes: cfg.Minutes, Accounts: []Account{}}
	for _, id := range slices.Sorted(maps.Keys(roots)) {
		entry := cfg.Accounts[id]
		result.Accounts = append(result.Accounts, Account{
			AccountID: id, Enabled: entry.Cookie != "", Mounts: len(roots[id]),
			LastCheck: entry.LastCheck, RetryAt: entry.RetryAt, Error: entry.Error,
		})
	}
	return result, nil
}

func (s *Service) SetMinutes(ctx context.Context, minutes int) error {
	if minutes < 1 || minutes > 1440 {
		return domain.E(domain.KindInvalid, "查询间隔应为 1 至 1440 分钟", nil)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg, err := s.load(ctx)
	if err != nil {
		return err
	}
	cfg.Minutes = minutes
	if err := s.save(ctx, cfg); err != nil {
		return err
	}
	s.logger.InfoContext(ctx, "查询间隔已更新", "minutes", minutes)
	return nil
}

func (s *Service) Disable(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg, err := s.load(ctx)
	if err != nil {
		return err
	}
	delete(s.sessions, id)
	_, active := cfg.Accounts[id]
	if active {
		cfg.Accounts[id] = subscription{NeedsRepair: true}
	}
	if err := s.save(ctx, cfg); err != nil {
		return err
	}
	if active {
		s.logger.InfoContext(ctx, "监控已关闭")
	}
	return nil
}

func (s *Service) Begin(ctx context.Context, id string) (drive.LoginSession, error) {
	roots, err := s.mounted(ctx)
	if err != nil {
		return drive.LoginSession{}, err
	}
	if len(roots[id]) == 0 {
		return drive.LoginSession{}, drive.ErrMediaDirectoryRequired
	}
	qr := &qrSession{id: uuid.NewString(), expires: time.Now().Add(5 * time.Minute)}
	s.mu.Lock()
	s.sessions[id] = qr
	s.mu.Unlock()
	login, content, err := s.client.BeginLifeLogin(ctx)
	if err != nil {
		return drive.LoginSession{}, domain.E(domain.KindUpstream, "无法获取 115 监控二维码，请稍后重试", nil)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions[id] != qr {
		return drive.LoginSession{}, drive.ErrSourceChanged
	}
	qr.login = login
	return drive.LoginSession{ID: qr.id, QRCodeURL: content}, nil
}

func (s *Service) LoginStatus(ctx context.Context, id, sessionID string) (drive.LoginStatus, error) {
	s.mu.Lock()
	qr := s.sessions[id]
	s.mu.Unlock()
	expired := drive.LoginStatus{State: pan.LoginExpired}
	if qr == nil || qr.id != sessionID || time.Now().After(qr.expires) {
		return expired, nil
	}
	qr.polling.Lock()
	defer qr.polling.Unlock()
	s.mu.Lock()
	current := s.sessions[id] == qr && qr.login != nil
	s.mu.Unlock()
	if !current {
		return expired, nil
	}
	if qr.authorized {
		return drive.LoginStatus{State: pan.LoginAuthorized, AccountID: id}, nil
	}
	state, err := s.client.LoginStatus(ctx, qr.login)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return drive.LoginStatus{State: pan.LoginWaiting}, nil
		}
		return drive.LoginStatus{}, domain.E(domain.KindUpstream, "无法确认扫码状态，请重新扫码", nil)
	}
	if state != pan.LoginAuthorized {
		return drive.LoginStatus{State: state}, nil
	}
	cookie, err := s.client.ExchangeLifeCookie(ctx, qr.login)
	if err != nil || cookie == "" {
		return drive.LoginStatus{}, domain.E(domain.KindUpstream, "获取监控授权失败，请重新扫码", nil)
	}
	user, err := s.client.LifeAccount(ctx, cookie)
	if err != nil {
		return drive.LoginStatus{}, domain.E(domain.KindUpstream, "无法核实 115 账号，请重新扫码", nil)
	}
	if user.ID != id {
		return drive.LoginStatus{}, domain.E(domain.KindConflict, "扫码账号与挂载账号不一致，请使用同一账号扫码", nil)
	}
	s.mu.Lock()
	current = s.sessions[id] == qr && time.Now().Before(qr.expires)
	s.mu.Unlock()
	if !current {
		return expired, nil
	}
	started := time.Now().Unix()
	if err := s.client.EnableLife(ctx, cookie); err != nil {
		return drive.LoginStatus{}, domain.E(domain.KindUpstream, "无法开启 115 生活记录，请稍后重新扫码", nil)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions[id] != qr || time.Now().After(qr.expires) {
		return expired, nil
	}
	roots, err := s.mounted(ctx)
	if err != nil {
		return drive.LoginStatus{}, err
	}
	if len(roots[id]) == 0 {
		return drive.LoginStatus{}, drive.ErrMediaDirectoryRequired
	}
	cfg, err := s.load(ctx)
	if err != nil {
		return drive.LoginStatus{}, err
	}
	entry := cfg.Accounts[id]
	if entry.Cursor.Time == 0 {
		entry.Cursor.Time = started
	}
	entry.Cookie = cookie
	entry.Error = ""
	entry.RetryAt = 0
	entry.LastCheck = 0
	cfg.Accounts[id] = entry
	if err = s.save(ctx, cfg); err != nil {
		return drive.LoginStatus{}, err
	}
	qr.authorized = true
	s.logger.InfoContext(ctx, "监控已开启", "mounts", len(roots[id]), "minutes", cfg.Minutes)
	return drive.LoginStatus{State: pan.LoginAuthorized, AccountID: id}, nil
}
