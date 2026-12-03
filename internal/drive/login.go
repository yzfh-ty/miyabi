package drive

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/pan"
	"golang.org/x/sync/singleflight"
)

const loginLifetime = 10 * time.Minute

var loginPollWindow = 30 * time.Second

// qrLogin owns the QR login state machine. Its session is guarded by drive.mu;
// replacing or accepting a session also holds drive.commit so disconnects and
// credential writes cannot race with a new login.
type qrLogin struct {
	drive   *Drive
	session *loginSession
}

// LoginSession represents an active QR code login attempt.
type LoginSession struct {
	ID        string `json:"id"`
	QRCode    string `json:"qr_code,omitempty"`
	QRCodeURL string `json:"qr_code_url,omitempty"`
}

// LoginStatus represents the current state of a QR login session.
type LoginStatus struct {
	State     pan.LoginState `json:"state"`
	AccountID string         `json:"account_id,omitempty"`
}

type cookieQRClient interface {
	BeginCookieQR(context.Context) (*pan.Login, error)
	ExchangeCookie(context.Context, *pan.Login, string) (string, error)
}

type loginSession struct {
	app             string
	expectedAccount string
	id              string
	accountID       string
	login           *pan.Login
	state           pan.LoginState
	err             error
	startedAt       time.Time
	work            singleflight.Group
}

func (d *Drive) BeginLogin(ctx context.Context) (LoginSession, error) {
	return d.login.begin(ctx, "", "")
}

func (d *Drive) BeginCookieLogin(ctx context.Context, app, expectedID string) (LoginSession, error) {
	if !pan.ValidCookieApp(app) {
		return LoginSession{}, domain.E(domain.KindInvalid, "不支持的 115 登录客户端", nil)
	}
	return d.login.begin(ctx, app, expectedID)
}

func (d *Drive) LoginStatus(ctx context.Context, id string) (LoginStatus, error) {
	return d.login.status(ctx, id)
}

func (l *qrLogin) begin(ctx context.Context, app, expectedID string) (LoginSession, error) {
	d := l.drive
	if err := d.commit.Lock(ctx); err != nil {
		return LoginSession{}, err
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		d.commit.Unlock()
		return LoginSession{}, context.Canceled
	}
	session := &loginSession{app: app, expectedAccount: expectedID, id: uuid.NewString(), state: pan.LoginWaiting, startedAt: time.Now()}
	l.session = session
	d.mu.Unlock()
	d.commit.Unlock()

	var login *pan.Login
	var err error
	if app == "" {
		login, err = d.client.BeginLogin(ctx)
	} else if client, ok := d.client.(cookieQRClient); ok {
		login, err = client.BeginCookieQR(ctx)
	} else {
		err = domain.E(domain.KindInvalid, "115 客户端不支持 Cookie 扫码", nil)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if l.session != session || d.closed {
		return LoginSession{}, domain.E(domain.KindConflict, "115 登录会话已变更，请重新扫码", nil)
	}
	if err != nil {
		l.session = nil
		return LoginSession{}, fmt.Errorf("start 115 login: %w", err)
	}
	session.login = login
	if app != "" {
		return LoginSession{ID: session.id, QRCodeURL: login.QRContent}, nil
	}
	return LoginSession{
		ID: session.id, QRCode: "data:image/png;base64," + base64.StdEncoding.EncodeToString(login.QRCode),
	}, nil
}

func (l *qrLogin) status(ctx context.Context, id string) (LoginStatus, error) {
	d := l.drive
	if err := ctx.Err(); err != nil {
		return LoginStatus{}, err
	}
	d.mu.Lock()
	session := l.session
	if session == nil || session.id != id || session.login == nil && session.err == nil && session.state == pan.LoginWaiting {
		d.mu.Unlock()
		return LoginStatus{State: pan.LoginExpired}, nil
	}
	d.mu.Unlock()
	result := session.work.DoChan("status", func() (any, error) {
		done, ok := d.StartWork()
		if !ok {
			return LoginStatus{}, context.Canceled
		}
		defer done()
		return l.poll(ctx, session)
	})
	select {
	case <-ctx.Done():
		return LoginStatus{}, ctx.Err()
	case completed := <-result:
		if completed.Err != nil {
			return LoginStatus{}, completed.Err
		}
		return completed.Val.(LoginStatus), nil
	}
}

func (l *qrLogin) poll(ctx context.Context, session *loginSession) (LoginStatus, error) {
	d := l.drive
	d.mu.Lock()
	if l.session != session {
		d.mu.Unlock()
		return LoginStatus{State: pan.LoginExpired}, nil
	}
	if session.err != nil || session.state != pan.LoginWaiting && session.state != pan.LoginScanned {
		state, err, accountID := session.state, session.err, session.accountID
		d.mu.Unlock()
		return LoginStatus{State: state, AccountID: accountID}, err
	}
	if time.Since(session.startedAt) > loginLifetime {
		session.state = pan.LoginExpired
		session.login = nil
		d.mu.Unlock()
		return LoginStatus{State: pan.LoginExpired}, nil
	}
	login := session.login
	d.mu.Unlock()

	pollContext, stopPoll := context.WithTimeout(context.WithoutCancel(ctx), loginPollWindow)
	state, err := d.client.LoginStatus(pollContext, login)
	elapsed := errors.Is(pollContext.Err(), context.DeadlineExceeded)
	stopPoll()
	if err != nil {
		if !elapsed {
			return LoginStatus{}, fmt.Errorf("poll 115 login: %w", err)
		}
		state, err = pan.LoginWaiting, nil
	}
	if state == pan.LoginAuthorized {
		err = l.complete(ctx, session, login)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if l.session != session {
		return LoginStatus{State: pan.LoginExpired}, nil
	}
	if err != nil {
		session.err = err
		return LoginStatus{}, err
	}
	if state == pan.LoginWaiting && session.state == pan.LoginScanned {
		state = pan.LoginScanned
	}
	session.state = state
	if state != pan.LoginWaiting && state != pan.LoginScanned {
		session.login = nil
	}
	status := LoginStatus{State: state}
	if state == pan.LoginAuthorized {
		status.AccountID = session.accountID
	}
	return status, nil
}

func (l *qrLogin) complete(ctx context.Context, session *loginSession, login *pan.Login) error {
	d := l.drive
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), upstreamTimeout)
	defer cancel()
	d.mu.Lock()
	current := l.session == session
	d.mu.Unlock()
	if !current {
		return nil
	}
	if session.app != "" {
		cookie, err := d.client.(cookieQRClient).ExchangeCookie(ctx, login, session.app)
		if err != nil {
			return err
		}
		_, err = d.loginCookie(ctx, cookie, session.expectedAccount, session)
		return err
	}
	tokens, err := d.client.ExchangeToken(ctx, login)
	if err != nil {
		return fmt.Errorf("complete 115 login: %w", err)
	}
	return d.acceptLogin(ctx, session, tokens)
}
