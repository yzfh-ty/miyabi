package drive

import (
	"context"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/pan"
	"testing"
)

type cookieQRFixture struct {
	*stubClient
	apps []string
}

func (f *cookieQRFixture) BeginCookieQR(context.Context) (*pan.Login, error) {
	return &pan.Login{QRContent: "https://115.com/scan/dg-fixture"}, nil
}
func (f *cookieQRFixture) ExchangeCookie(_ context.Context, _ *pan.Login, app string) (string, error) {
	f.apps = append(f.apps, app)
	return "fixture=account", nil
}
func TestCookieQRBindsConfirmedClientAndExpectedAccount(t *testing.T) {
	ctx := t.Context()
	d := newTestDrive(t, &stubClient{})
	f := &cookieQRFixture{stubClient: &stubClient{}}
	d.client = f
	d.providers[Provider115] = &cookieFixture{stubClient: &stubClient{}}
	begin := func(app, expected string) LoginSession {
		t.Helper()
		s, err := d.BeginCookieLogin(ctx, app, expected)
		if err != nil || s.QRCodeURL == "" {
			t.Fatal("cookie QR not issued", err)
		}
		return s
	}
	old := begin("web", "")
	current := begin("ipad", "42")
	if s, err := d.CookieLoginStatus(ctx, old.ID); err != nil || s.State != pan.LoginExpired {
		t.Fatal("replaced login still active")
	}
	for i := 0; i < 2; i++ {
		s, err := d.CookieLoginStatus(ctx, current.ID)
		if err != nil || s.State != pan.LoginAuthorized || s.AccountID != "42" {
			t.Fatal("confirmed login lost identity", err)
		}
	}
	if len(f.apps) != 1 || f.apps[0] != "ipad" {
		t.Fatal("wrong client or repeated exchange")
	}
	record, err := d.accountRecord(ctx, "42")
	if err != nil || record.Cookie == "" || record.Tokens.AccessToken != "" {
		t.Fatal("incorrect credential stored")
	}
	wrong := begin("android", "99")
	if _, err = d.CookieLoginStatus(ctx, wrong.ID); !domain.IsKind(err, domain.KindConflict) {
		t.Fatal("accepted wrong account")
	}
}
