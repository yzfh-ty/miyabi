package drive

import (
	"context"
	"net/http"
	"strings"

	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/ent/panaccount"
	"github.com/ppxb/miyabi/internal/pan"
)

func (d *Drive) clientFor(record accountRecord) (accountClient, error) {
	if client, ok := d.providerClient(record.Provider); ok {
		return client, nil
	}
	return nil, domain.E(domain.KindInvalid, "存储账号的来源不受支持", nil)
}

// LoginCookie verifies the upstream identity before changing the account row.
func (d *Drive) LoginCookie(ctx context.Context, raw, expectedID string) (string, error) {
	return d.loginCookie(ctx, raw, expectedID, nil)
}

func (d *Drive) loginCookie(ctx context.Context, raw, expectedID string, session *loginSession) (string, error) {
	cookie := strings.TrimSpace(raw)
	if _, err := http.ParseCookie(cookie); err != nil || cookie == "" || strings.ContainsAny(raw, "\r\n") {
		return "", domain.E(domain.KindInvalid, "请输入有效的 115 Cookie", nil)
	}
	client, err := d.clientFor(accountRecord{Provider: Provider115, Cookie: cookie})
	if err != nil {
		return "", err
	}
	account, err := client.Account(ctx, cookie)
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
	if session != nil {
		d.mu.Lock()
		current := d.login.session == session && !d.closed
		d.mu.Unlock()
		if !current {
			return "", ErrSourceChanged
		}
	}
	record, err := d.accountRecord(ctx, account.ID)
	if err != nil {
		return "", err
	}
	if record.Provider != "" && record.Provider != Provider115 {
		return "", domain.E(domain.KindConflict, "账号已绑定其他网盘", nil)
	}
	err = d.database.PanAccount.Create().SetAccountID(account.ID).SetProvider(Provider115).SetCookie(cookie).OnConflictColumns(panaccount.FieldAccountID).Update(func(u *ent.PanAccountUpsert) {
		u.UpdateCookie()
		u.SetAccessToken("")
		u.SetRefreshToken("")
		u.ClearExpiresAt()
		u.UpdateUpdatedAt()
	}).Exec(ctx)
	if err != nil {
		return "", err
	}
	d.invalidateAccountStatus(account.ID)
	d.bumpAccountCredential(account.ID)
	d.bumpAccountAuthorization(account.ID)
	if session != nil {
		d.mu.Lock()
		session.accountID = account.ID
		d.mu.Unlock()
	}
	return account.ID, nil
}

func (s *accountSession) browseAccount(ctx context.Context) (pan.Account, error) {
	return accountWithCredential(ctx, s, func(token string) (pan.Account, error) { return s.client.Account(ctx, token) })
}

func (s *accountSession) browseFiles(ctx context.Context, id string, offset, limit int) (pan.FilePage, error) {
	return accountWithCredential(ctx, s, func(token string) (pan.FilePage, error) { return s.client.List(ctx, token, id, offset, limit) })
}
