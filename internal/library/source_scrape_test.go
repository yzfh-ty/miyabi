package library

import (
	"path/filepath"
	"testing"

	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/ent/movie"
	"github.com/ppxb/miyabi/internal/ent/task"
	"github.com/ppxb/miyabi/internal/library/scrape"
	"github.com/ppxb/miyabi/internal/tasks"
)

func TestPendingCountRequiresConfiguredScrapeSources(t *testing.T) {
	lib, _, payload := libraryFixture(t)
	ctx := t.Context()
	db := lib.database
	cloud := db.Movie.Create().SetCode("CLOUD-001").SaveX(ctx)
	db.File.Create().SetFileID("cloud").SetName("CLOUD-001.mp4").SetSize(1 << 30).
		SetAccountID(payload.Source.AccountID).SetRootID(payload.Source.Directory.ID).SetMovieID(cloud.ID).ExecX(ctx)
	root, err := canonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for i, path := range []string{filepath.Join(root, "LOCAL-001.mp4"), filepath.Join(root+"-other", "LOCAL-002.mp4")} {
		code := []string{"LOCAL-001", "LOCAL-002"}[i]
		film := db.Movie.Create().SetCode(code).SaveX(ctx)
		db.File.Create().SetFileID(code).SetName(code + ".mp4").SetSize(1 << 30).
			SetAccountID(domain.LocalAccountID).SetRootID("local").SetPath(path).SetMovieID(film.ID).ExecX(ctx)
	}
	if got, err := lib.PendingCount(ctx); err != nil || got != 1 {
		t.Fatalf("unconfigured local files counted: %d, %v", got, err)
	}
	db.StorageSource.UpdateOneID("fixture-cloud").SetConfig(map[string]string{"account_id": payload.Source.AccountID}).ExecX(ctx)
	if got, err := lib.PendingCount(ctx); err != nil || got != 0 {
		t.Fatalf("disabled cloud scrape counted: %d, %v", got, err)
	}
	enableLocalScraping(t, db, root)
	if got, err := lib.PendingCount(ctx); err != nil || got != 1 {
		t.Fatalf("enabled local directory scope: %d, %v", got, err)
	}
	db.StorageSource.UpdateOneID("local-" + root).SetEnabled(false).ExecX(ctx)
	if got, err := lib.PendingCount(ctx); err != nil || got != 0 {
		t.Fatalf("disabled local source counted: %d, %v", got, err)
	}
	if got := db.Movie.Query().Where(movie.ScrapeStatusEQ(movie.ScrapeStatusPending)).CountX(ctx); got != 3 {
		t.Fatalf("counting changed metadata state: %d", got)
	}
}

func TestDisabledSourceCannotCreateManualRescrape(t *testing.T) {
	lib, film, payload := movieActionFixture(t)
	ctx := t.Context()
	lib.database.StorageSource.UpdateOneID("fixture-cloud").
		SetConfig(map[string]string{"account_id": payload.Source.AccountID, "scrape_enabled": "false"}).ExecX(ctx)
	if _, err := lib.RescrapeMovie(ctx, film.ID, ""); !domain.IsKind(err, domain.KindInvalid) {
		t.Fatalf("disabled manual scrape: %v", err)
	}
	if lib.database.Movie.GetX(ctx, film.ID).ScrapeStatus != movie.ScrapeStatusDone {
		t.Fatal("rejected manual scrape changed metadata status")
	}
}

func TestRetryDoesNotQueueScrapesAfterSourceIsDisabled(t *testing.T) {
	lib, parent, input := libraryFixture(t)
	ctx := t.Context()
	lib.database.Task.UpdateOneID(parent.ID).SetStatus(task.StatusDone).ExecX(ctx)
	body, err := tasks.EncodePayload(scrape.MetadataPayload{Source: input.Source, ScanTaskID: parent.ID})
	if err != nil {
		t.Fatal(err)
	}
	child := lib.database.Task.Create().SetType("scrape").SetStatus(task.StatusFailed).SetPayload(body).SaveX(ctx)
	lib.database.StorageSource.UpdateOneID("fixture-cloud").
		SetConfig(map[string]string{"account_id": input.Source.AccountID, "scrape_enabled": "false"}).ExecX(ctx)
	if _, err := lib.RetryTask(ctx, parent.ID); !domain.IsKind(err, domain.KindConflict) {
		t.Fatalf("disabled retry: %v", err)
	}
	if got := lib.database.Task.GetX(ctx, child.ID).Status; got != task.StatusFailed {
		t.Fatalf("disabled scrape requeued: %s", got)
	}
}

func TestManualRescrapeChoosesEnabledCopyOfMovie(t *testing.T) {
	lib, film, first := movieActionFixture(t)
	ctx := t.Context()
	lib.database.StorageSource.UpdateOneID("fixture-cloud").
		SetConfig(map[string]string{"account_id": first.Source.AccountID, "scrape_enabled": "false"}).ExecX(ctx)
	second := domain.LibrarySource{AccountID: "200", Directory: domain.LibraryDirectory{ID: "20", Name: "Other", Path: "/Other"}}
	// This mount is only used to resolve the movie's source; suppress the
	// automatic scan so the manual action is not blocked by an active scan.
	lib.drive.SetMountListener(nil)
	mountSource(t, lib.drive, stubOf(t, lib.drive), second)
	lib.database.StorageSource.Create().SetID("second-cloud").SetKind("115").SetName("Other").SetEnabled(true).
		SetConfig(map[string]string{"account_id": second.AccountID, "scrape_enabled": "true"}).ExecX(ctx)
	lib.database.File.Create().SetFileID("second-video").SetName(film.Code + ".mp4").SetSize(1 << 30).
		SetAccountID(second.AccountID).SetRootID(second.Directory.ID).SetMovieID(film.ID).ExecX(ctx)
	info, err := lib.RescrapeMovie(ctx, film.ID, "")
	if err != nil || info.Source.AccountID != second.AccountID || info.Source.Directory.ID != second.Directory.ID {
		t.Fatalf("manual scrape source = %+v, %v", info.Source, err)
	}
}
