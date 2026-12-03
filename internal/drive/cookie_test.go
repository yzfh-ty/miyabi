package drive

import (
	"context"
	"errors"
	"testing"

	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/pan"
)

type cookieFixture struct {
	*stubClient
	lastOffset int
}

func (c *cookieFixture) CookieAccount(_ context.Context, cookie string) (pan.Account, error) {
	if cookie == "session=expired" {
		return pan.Account{}, pan.ErrUnauthorized
	}
	return pan.Account{ID: "42", Name: "Fixture"}, nil
}
func (c *cookieFixture) CookieList(_ context.Context, cookie, id string, offset, limit int) (pan.FilePage, error) {
	if cookie != "session=valid" {
		return pan.FilePage{}, pan.ErrUnauthorized
	}
	c.lastOffset = offset
	return directoryPage(domain.LibraryDirectory{ID: id, Name: id, Path: "/" + id}), nil
}

func TestCookieBrowseAndReplaceCredentials(t *testing.T) {
	ctx := t.Context()
	stub := &stubClient{list: func(context.Context, string, string, int, int) (pan.FilePage, error) {
		t.Fatal("unexpected bearer listing")
		return pan.FilePage{}, nil
	}, account: func(context.Context, string) (pan.Account, error) {
		t.Fatal("unexpected bearer account lookup")
		return pan.Account{}, nil
	}}
	d := newTestDrive(t, stub)
	fixture := &cookieFixture{stubClient: stub}
	d.client = fixture
	id, err := d.LoginCookie(ctx, "session=valid", "")
	if err != nil || id != "42" {
		t.Fatal("cookie login failed", err)
	}
	if tokens := testToken(t, d, id); tokens.AccessToken != "" || tokens.RefreshToken != "" {
		t.Fatal("cookie login created tokens")
	}
	if _, err = d.FilesFor(ctx, id, "0", 2); err != nil || fixture.lastOffset != 100 {
		t.Fatal("cookie pagination failed", err)
	}
	if _, err = d.SelectDirectoryForAccount(ctx, id, "20", "10"); err != nil {
		t.Fatal(err)
	}
	if _, err = d.LoginCookie(ctx, "session=expired", id); !errors.Is(err, pan.ErrUnauthorized) {
		t.Fatal("accepted expired cookie")
	}
	if _, err = d.LoginCookie(ctx, "session=valid", "43"); !domain.IsKind(err, domain.KindConflict) {
		t.Fatal("accepted wrong account")
	}
	// Attach a cookie to a legacy token account with the existing directory pair.
	if _, err = d.database.PanAccount.Update().SetCookie("").Save(ctx); err != nil {
		t.Fatal(err)
	}
	tokens := testTokens("legacy")
	if err = d.saveAccountTokens(ctx, id, tokens); err != nil {
		t.Fatal(err)
	}
	if _, err = d.LoginCookie(ctx, "session=valid", id); err != nil {
		t.Fatal(err)
	}
	if got := testToken(t, d, id); got.AccessToken != tokens.AccessToken || got.RefreshToken != tokens.RefreshToken {
		t.Fatal("legacy credentials changed")
	}
	status, err := d.AccountStatusFor(ctx, id)
	if err != nil || !status.Connected || status.Directory == nil || status.Directory.ID != "20" || status.DownloadDirectory == nil || status.DownloadDirectory.ID != "10" {
		t.Fatal("lost directory binding", err)
	}
	accounts, err := d.Accounts(ctx)
	if err != nil || len(accounts) != 1 || !accounts[0].Connected {
		t.Fatal("cookie account missing", err)
	}
	// An explicit QR login selects bearer browsing again.
	if err = d.saveAccountTokens(ctx, id, testTokens("qr"), Provider115); err != nil {
		t.Fatal(err)
	}
	record, err := d.accountRecord(ctx, id)
	if err != nil || record.Cookie != "" || record.Directory.ID != "20" {
		t.Fatal("QR login did not restore bearer browsing", err)
	}
}
