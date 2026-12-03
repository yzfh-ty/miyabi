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

func (c *cookieFixture) Account(_ context.Context, cookie string) (pan.Account, error) {
	if cookie == "session=expired" {
		return pan.Account{}, pan.ErrUnauthorized
	}
	return pan.Account{ID: "42", Name: "Fixture"}, nil
}
func (c *cookieFixture) List(_ context.Context, cookie, id string, offset, limit int) (pan.FilePage, error) {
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
	d.cookieClient = fixture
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

func TestCookieOnlyMountedOperations(t *testing.T) {
	ctx := t.Context()
	d, client, src := organizeDriveFixture(t)
	d.cookieClient = client
	// Remove bearer credentials from the fixture and leave the same mounted account.
	if err := d.saveAccountTokens(ctx, src.AccountID, pan.Tokens{}); err != nil {
		t.Fatal(err)
	}
	const cookie = "fixture=mounted"
	if _, err := d.LoginCookie(ctx, cookie, src.AccountID); err != nil {
		t.Fatal(err)
	}
	d.providers[Provider115] = &stubClient{}
	check := func(v string) {
		t.Helper()
		if v != cookie {
			t.Fatal("incorrect account credential")
		}
	}
	client.addOffline = func(_ context.Context, v, uri, dir string) (string, error) {
		check(v)
		if dir != "10" {
			t.Fatal("unexpected offline destination")
		}
		return "hash", nil
	}
	client.offlineTasks = func(_ context.Context, v string, _ int) (pan.OfflinePage, error) {
		check(v)
		return pan.OfflinePage{Tasks: []pan.OfflineTask{{FileID: "30", Hash: "hash", Status: pan.OfflineStatusDone}}}, nil
	}
	client.removeOffline = func(_ context.Context, v, _ string) error { check(v); return nil }
	client.downloadURL = func(_ context.Context, v, pc string) (string, error) {
		check(v)
		return "https://fixture.invalid/" + pc, nil
	}
	sess, err := d.OpenSource(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = sess.List(ctx, "20", 0); err != nil {
		t.Fatal(err)
	}
	if _, err = sess.Read(ctx, "sidecar", 1024); err != nil {
		t.Fatal(err)
	}
	if _, err = sess.AddOffline(ctx, "magnet:?xt=urn:btih:fixture"); err != nil {
		t.Fatal(err)
	}
	tasks, err := sess.OfflineTasks(ctx, 1)
	if err != nil || len(tasks.Tasks) != 1 {
		t.Fatal("task sync failed", err)
	}
	plan, err := d.PlanOrganizeOffline(ctx, src, tasks.Tasks[0].FileID, "20", "ABP-001")
	if err != nil {
		t.Fatal(err)
	}
	files, err := d.OrganizeOffline(ctx, src, "20", "ABP-001", plan)
	if err != nil || len(files) != 2 {
		t.Fatal("organize failed", err)
	}
	media, err := d.ResolveMedia(ctx, sess, src.AccountID, files[0].ID, "", "Player")
	if err != nil || media.DownloadURL != "https://fixture.invalid/"+files[0].PickCode {
		t.Fatal("indexed media lookup failed", err)
	}
	if err = sess.RemoveOffline(ctx, "hash"); err != nil {
		t.Fatal(err)
	}
	if _, err = d.LoginCookie(ctx, "fixture=updated", src.AccountID); err != nil {
		t.Fatal(err)
	}
	if _, err = sess.DownloadURL(ctx, "old", "Player"); !errors.Is(err, ErrSourceChanged) {
		t.Fatal("stale cookie session remained usable")
	}
}
