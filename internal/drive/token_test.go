package drive

import (
	"github.com/ppxb/miyabi/internal/ent/panaccount"
	"testing"
	"time"
)

func TestLegacy115CredentialsAreClearedWithoutRemovingMount(t *testing.T) {
	ctx := t.Context()
	d := newTestDrive(t, &stubClient{})
	for _, provider := range []string{"", Provider115, ProviderGuangya} {
		id := "fixture-" + provider
		if err := d.database.PanAccount.Create().SetAccountID(id).SetProvider(provider).SetAccessToken("fixture-access").SetRefreshToken("fixture-refresh").SetExpiresAt(time.Now()).SetDirectoryID("10").Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := clearLegacy115Tokens(ctx, d.database); err != nil {
		t.Fatal(err)
	}
	for _, provider := range []string{"", Provider115, ProviderGuangya} {
		row, err := d.database.PanAccount.Query().Where(panaccount.AccountID("fixture-" + provider)).Only(ctx)
		if err != nil || row.DirectoryID != "10" {
			t.Fatal("lost mount", err)
		}
		if provider == ProviderGuangya {
			if row.AccessToken == "" || row.RefreshToken == "" || row.ExpiresAt.IsZero() {
				t.Fatal("Guangya credentials affected")
			}
		} else if row.AccessToken != "" || row.RefreshToken != "" || !row.ExpiresAt.IsZero() {
			t.Fatal("legacy credentials retained")
		}
	}
}
