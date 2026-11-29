package scrape

import (
	"errors"
	"testing"

	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/ent/movie"
	"github.com/ppxb/miyabi/internal/tasks"
)

func TestQueuedScrapeHonorsCurrentDisabledSource(t *testing.T) {
	ctx := t.Context()
	store, err := database.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	film := store.Client.Movie.Create().SetCode("TEST-001").SaveX(ctx)
	src := domain.LibrarySource{AccountID: "cloud", Directory: domain.LibraryDirectory{ID: "root"}}
	store.Client.File.Create().SetFileID("video").SetName("TEST-001.mp4").SetSize(1 << 30).
		SetAccountID(src.AccountID).SetRootID(src.Directory.ID).SetMovieID(film.ID).ExecX(ctx)
	store.Client.StorageSource.Create().SetID("cloud").SetKind("115").SetName("Cloud").SetEnabled(true).
		SetConfig(map[string]string{"account_id": src.AccountID, "scrape_enabled": "false"}).ExecX(ctx)
	encoded, err := tasks.EncodePayload(MetadataPayload{Source: src, MovieID: film.ID, Code: film.Code})
	if err != nil {
		t.Fatal(err)
	}
	job := tasks.Job{ID: 1, Payload: encoded}
	service := New(store.Client, nil, nil, nil, nil, Dependencies{})
	if err := service.Scrape(ctx, job); err != nil {
		t.Fatalf("disabled job called an external service: %v", err)
	}
	if err := ent.WithTx(ctx, store.Client, func(tx *ent.Tx) error {
		_, err := service.Finished(ctx, tx, job, errors.New("previous attempt failed"))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := store.Client.Movie.GetX(ctx, film.ID).ScrapeStatus; got != movie.ScrapeStatusPending {
		t.Fatalf("disabled job changed metadata status: %s", got)
	}
}
