package drive

import (
	"context"
	"net/http"
	"strings"

	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/ent/panaccount"
	"github.com/ppxb/miyabi/internal/pan"
)

type cookieBrowser interface {
	CookieAccount(context.Context, string) (pan.Account, error)
	CookieList(context.Context, string, string, int, int) (pan.FilePage, error)
}

func (d *Drive) cookieBrowser() (cookieBrowser, error) {
	client, ok := d.client.(cookieBrowser)
	if !ok {
		return nil, domain.E(domain.KindInvalid, "115 Cookie 客户端不可用", nil)
	}
	return client, nil
}

// LoginCookie verifies the upstream identity before changing the account row.
func (d *Drive) LoginCookie(ctx context.Context, raw, expectedID string) (string, error) {
	cookie := strings.TrimSpace(raw)
	if _, err := http.ParseCookie(cookie); err != nil || cookie == "" || strings.ContainsAny(raw, "\r\n") {
		return "", domain.E(domain.KindInvalid, "请输入有效的 115 Cookie", nil)
	}
	client, err := d.cookieBrowser()
	if err != nil {
		return "", err
	}
	account, err := client.CookieAccount(ctx, cookie)
	if err != nil {
		return "", err
	}
	if expectedID != "" && expectedID != account.ID {
		return "", domain.E(domain.KindConflict, "Cookie 所属账号与当前绑定不同", nil)
	}
	if err = d.commit.Lock(ctx); err != nil {
		return "", err
	}
	defer d.commit.Unlock()
	record, err := d.accountRecord(ctx, account.ID)
	if err != nil {
		return "", err
	}
	if record.Provider != "" && record.Provider != Provider115 {
		return "", domain.E(domain.KindConflict, "账号已绑定其他网盘", nil)
	}
	err = d.database.PanAccount.Create().SetAccountID(account.ID).SetProvider(Provider115).SetCookie(cookie).OnConflictColumns(panaccount.FieldAccountID).UpdateCookie().Exec(ctx)
	if err != nil {
		return "", err
	}
	d.invalidateAccountStatus(account.ID)
	d.bumpAccountCredential(account.ID)
	d.bumpAccountAuthorization(account.ID)
	return account.ID, nil
}

func (s *accountSession) browseAccount(ctx context.Context) (pan.Account, error) {
	if s.cookie != "" {
		client, err := s.drive.cookieBrowser()
		if err != nil {
			return pan.Account{}, err
		}
		return client.CookieAccount(ctx, s.cookie)
	}
	return accountWithToken(ctx, s, func(token string) (pan.Account, error) { return s.client.Account(ctx, token) })
}

func (s *accountSession) browseFiles(ctx context.Context, id string, offset, limit int) (pan.FilePage, error) {
	if s.cookie != "" {
		client, err := s.drive.cookieBrowser()
		if err != nil {
			return pan.FilePage{}, err
		}
		return client.CookieList(ctx, s.cookie, id, offset, limit)
	}
	return accountWithToken(ctx, s, func(token string) (pan.FilePage, error) { return s.client.List(ctx, token, id, offset, limit) })
}
