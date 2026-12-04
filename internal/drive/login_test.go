package drive

import (
	"context"
	"errors"
	"testing"

	"github.com/ppxb/miyabi/internal/pan"
)

func TestLoginStoresAccountAndReturnsID(t *testing.T) {
	client := &stubClient{}
	d := newTestDrive(t, client)
	login, err := d.BeginCookieLogin(t.Context(), "web", "")
	if err != nil {
		t.Fatal(err)
	}
	status, err := d.CookieLoginStatus(t.Context(), login.ID)
	if err != nil || status.State != pan.LoginAuthorized || status.AccountID != testSource.AccountID {
		t.Fatalf("login status = %+v err=%v", status, err)
	}
	if record, err := d.accountRecord(t.Context(), testSource.AccountID); err != nil || record.Cookie != "fixture=login" {
		t.Fatal("115 Cookie was not saved", err)
	}
}

func TestLoginRejectedDoesNotStoreAccount(t *testing.T) {
	client := &stubClient{
		account: func(_ context.Context, _ string) (pan.Account, error) {
			return pan.Account{}, errors.New("bad token")
		},
	}
	d := newTestDrive(t, client)
	login, err := d.BeginCookieLogin(t.Context(), "web", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.CookieLoginStatus(t.Context(), login.ID); err == nil {
		t.Fatal("rejected login returned no error")
	}
	if accounts, err := d.Accounts(t.Context()); err != nil || len(accounts) != 0 {
		t.Fatalf("rejected login stored account: %+v err=%v", accounts, err)
	}
}
