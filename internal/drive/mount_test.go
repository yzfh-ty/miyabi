package drive

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/ppxb/miyabi/internal/database"
	"testing"

	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/pan"
)

func TestSelectAndClearDirectoryPerAccount(t *testing.T) {
	d, _ := mountedTestDrive(t)
	source, ok, err := d.Mount(t.Context(), testSource.AccountID)
	if err != nil || !ok || !source.Equal(testSource) {
		t.Fatalf("mount = %+v ok=%t err=%v", source, ok, err)
	}
	mounts, err := d.Mounts(t.Context())
	if err != nil || len(mounts) != 1 || !mounts[0].Equal(testSource) {
		t.Fatalf("mounts = %+v err=%v", mounts, err)
	}
	if err := d.ClearDirectoryForAccount(t.Context(), testSource.AccountID); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := d.Mount(t.Context(), testSource.AccountID); err != nil {
		t.Fatal(err)
	} else if ok {
		t.Fatal("clear kept the mount")
	}
	if mounts, err := d.Mounts(t.Context()); err != nil || len(mounts) != 0 {
		t.Fatalf("mounts after clear = %+v err=%v", mounts, err)
	}
}

func TestSelectDirectoryRequiresLogin(t *testing.T) {
	client := &stubClient{}
	d := newTestDrive(t, client)
	_, err := d.SelectDirectoryForAccount(t.Context(), testSource.AccountID, "10")
	if !errors.Is(err, pan.ErrUnauthorized) {
		t.Fatalf("select without login error = %v, want unauthorized", err)
	}
}

func TestSelectDirectoryForAccountIndependent(t *testing.T) {
	client := &stubClient{}
	d := newTestDrive(t, client)
	client.account = func(_ context.Context, token string) (pan.Account, error) {
		if token == "fixture=a" {
			return pan.Account{ID: "A"}, nil
		}
		return pan.Account{ID: "B"}, nil
	}
	// Log two accounts in (persist tokens into the account registry).
	for _, id := range []string{"A", "B"} {
		saveTestCookie(t, d, id, "fixture="+id)
	}
	selectTestDirectory(t, d, client, "A", domain.LibraryDirectory{ID: "10", Name: "A", Path: "/A"})
	selectTestDirectory(t, d, client, "B", domain.LibraryDirectory{ID: "20", Name: "B", Path: "/B"})
	if source, ok, err := d.Mount(t.Context(), "A"); err != nil || !ok || source.Directory.ID != "10" {
		t.Fatalf("account A mount = %+v ok=%t err=%v", source, ok, err)
	}
	if source, ok, err := d.Mount(t.Context(), "B"); err != nil || !ok || source.Directory.ID != "20" {
		t.Fatalf("account B mount = %+v ok=%t err=%v", source, ok, err)
	}
}

func TestLegacyPrescrapedSettingsAndTask(t *testing.T) {
	d, _ := mountedTestDrive(t)
	ctx := t.Context()
	const raw = `{"id":"20","name":"stage","prescraped":{"id":"30","name":"import"}}`
	if err := database.SaveSetting(ctx, d.database, "pan.download_directory."+testSource.AccountID, json.RawMessage(raw)); err != nil {
		t.Fatal(err)
	}
	source, ok, err := d.Mount(ctx, testSource.AccountID)
	if err != nil || !ok || len(source.PrescrapedDirectories) != 1 || source.PrescrapedDirectories[0].ID != "30" {
		t.Fatal("legacy binding not restored", err)
	}
	var job domain.ScanPayload
	if err := json.Unmarshal([]byte(`{"source":{"account_id":"100","directory":{"id":"30"},"prescraped_directory":{"id":"30"}}}`), &job); err != nil {
		t.Fatal(err)
	}
	if _, ok := job.Source.PrescrapedRoot("30"); !ok {
		t.Fatal("legacy task lost import mode")
	}
	if _, err := d.OpenSource(ctx, job.Source); err != nil {
		t.Fatal(err)
	}
	job.Source.PrescrapedDirectories = nil
	if _, err := d.OpenSource(ctx, job.Source); !errors.Is(err, ErrSourceChanged) {
		t.Fatal("stale primary task accepted after role change", err)
	}
}
