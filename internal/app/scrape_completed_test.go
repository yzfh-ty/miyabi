package app

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/drive"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/ent/movie"
	"github.com/ppxb/miyabi/internal/ent/task"
	"github.com/ppxb/miyabi/internal/library/scrape"
	"github.com/ppxb/miyabi/internal/tasks"
)

// Re-exporting a completed movie reuses its saved metadata. A failure on the way
// must leave it completed and untouched, not pending during the job or failed after.
func TestFailedReexportKeepsCompletedMovie(t *testing.T) {
	f := newPipelineFixture(t)
	ctx := t.Context()
	f.drive.addFile("101", "10", "ABP-123.mp4", 2<<30, []byte("video"))
	f.addCatalogueMovie(fixtureDetail())
	if _, err := f.library.StartScan(ctx); err != nil {
		t.Fatal(err)
	}
	f.runQueue(t)
	film := f.store.Client.Movie.Query().OnlyX(ctx)
	if film.ScrapeStatus != movie.ScrapeStatusDone {
		t.Fatalf("initial scrape status = %v", film.ScrapeStatus)
	}

	payload, err := tasks.EncodePayload(scrape.MetadataPayload{Source: f.source, MovieID: film.ID, Code: film.Code})
	if err != nil {
		t.Fatal(err)
	}
	job := f.store.Client.Task.Create().SetType(tasks.KindScrape.String()).
		SetResourceKey(fmt.Sprintf("movie:%d", film.ID)).SetPayload(payload).SaveX(ctx)
	sawPending := false
	f.store.Client.Task.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, mutation ent.Mutation) (ent.Value, error) {
			m := mutation.(*ent.TaskMutation)
			id, _ := m.ID()
			if _, hasProgress := m.Progress(); id == job.ID && hasProgress {
				// Publication reports progress after metadata and artwork are ready.
				current := f.store.Client.Movie.GetX(ctx, film.ID)
				sawPending = current.ScrapeStatus != movie.ScrapeStatusDone
				return nil, errors.New("export interrupted")
			}
			return next.Mutate(ctx, mutation)
		})
	})
	f.runQueue(t)

	if failed := f.store.Client.Task.GetX(ctx, job.ID); failed.Status != task.StatusFailed {
		t.Fatalf("re-export task status = %v, want failed", failed.Status)
	}
	after := f.store.Client.Movie.GetX(ctx, film.ID)
	if sawPending || after.ScrapeStatus != movie.ScrapeStatusDone || !after.UpdatedAt.Equal(film.UpdatedAt) {
		t.Fatalf("completed movie changed: pending during job=%v status=%v updated %v -> %v",
			sawPending, after.ScrapeStatus, film.UpdatedAt, after.UpdatedAt)
	}
}

func TestSourceChangedScrapeCompletionLeavesMovieUntouched(t *testing.T) {
	for _, status := range []movie.ScrapeStatus{movie.ScrapeStatusPending, movie.ScrapeStatusDone} {
		t.Run(string(status), func(t *testing.T) {
			f := newPipelineFixture(t)
			ctx := t.Context()
			f.drive.addFile("101", "10", "ABP-123.mp4", 2<<30, []byte("video"))
			f.addCatalogueMovie(fixtureDetail())
			if _, err := f.library.StartScan(ctx); err != nil {
				t.Fatal(err)
			}
			f.runQueue(t)
			film := f.store.Client.Movie.Query().OnlyX(ctx)
			film = f.store.Client.Movie.UpdateOne(film).SetScrapeStatus(status).SaveX(ctx)
			payload, err := tasks.EncodePayload(scrape.MetadataPayload{
				Source: f.source, MovieID: film.ID, Code: film.Code, Rebuild: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			service := scrape.New(f.store.Client, nil, nil, nil, nil, scrape.Dependencies{})
			err = ent.WithTx(ctx, f.store.Client, func(tx *ent.Tx) error {
				change, err := service.Finished(ctx, tx, tasks.Job{Payload: payload}, fmt.Errorf("publish: %w", drive.ErrSourceChanged))
				if change != tasks.ChangeOffline {
					t.Errorf("invalidated scrape completion change = %v", change)
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			after := f.store.Client.Movie.GetX(ctx, film.ID)
			if after.ScrapeStatus != status || !after.UpdatedAt.Equal(film.UpdatedAt) {
				t.Fatalf("invalidated scrape changed movie: status=%v updated %v -> %v", after.ScrapeStatus, film.UpdatedAt, after.UpdatedAt)
			}
		})
	}
}

type modeSwitchFailureMetadata struct {
	scrape.MetadataSource
	fail func(context.Context) error
}

func (source modeSwitchFailureMetadata) Resolve(ctx context.Context, _ domain.MovieRef) (domain.MovieMetadata, error) {
	return domain.MovieMetadata{}, source.fail(ctx)
}

func (source modeSwitchFailureMetadata) Fallback(ctx context.Context, ref domain.MovieRef) (domain.MovieMetadata, error) {
	return source.Resolve(ctx, ref)
}

func TestDownloadOnlyScrapeFailureLeavesMovieUntouched(t *testing.T) {
	for _, status := range []movie.ScrapeStatus{movie.ScrapeStatusPending, movie.ScrapeStatusDone} {
		t.Run(string(status), func(t *testing.T) {
			f := newPipelineFixture(t)
			ctx := t.Context()
			f.drive.addFile("101", "10", "ABP-123.mp4", 2<<30, []byte("video"))
			f.addCatalogueMovie(fixtureDetail())
			if _, err := f.library.StartScan(ctx); err != nil {
				t.Fatal(err)
			}
			f.runQueue(t)
			film := f.store.Client.Movie.Query().OnlyX(ctx)
			film = f.store.Client.Movie.UpdateOne(film).SetScrapeStatus(status).SaveX(ctx)
			calls := 0
			metadata := modeSwitchFailureMetadata{fail: func(ctx context.Context) error {
				calls++
				if err := f.driveService.SetDownloadOnly(ctx, f.source.AccountID, true); err != nil {
					return err
				}
				return domain.E(domain.KindInvalid, "metadata source rejected the request", nil)
			}}
			f.scrape = scrape.New(f.store.Client, f.driveService, metadata, f.images, f.tasks, scrape.Dependencies{})
			f.tasks.Registry().Register(tasks.NewHandler(tasks.KindScrape, f.scrape.Scrape, f.scrape.Finished).WithRetry(domain.RetryDelay))
			payload, err := tasks.EncodePayload(scrape.MetadataPayload{
				Source: f.source, MovieID: film.ID, Code: film.Code, Rebuild: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			job := f.store.Client.Task.Create().SetType(tasks.KindScrape.String()).
				SetResourceKey(fmt.Sprintf("movie:%d", film.ID)).SetPayload(payload).SaveX(ctx)
			f.runQueue(t)
			if calls != 1 || f.store.Client.Task.GetX(ctx, job.ID).Status != task.StatusFailed {
				t.Fatal("the ordinary metadata failure did not reach the queue completion callback")
			}
			after := f.store.Client.Movie.GetX(ctx, film.ID)
			if after.ScrapeStatus != status || !after.UpdatedAt.Equal(film.UpdatedAt) {
				t.Fatalf("download-only failure changed movie: status=%v updated %v -> %v", after.ScrapeStatus, film.UpdatedAt, after.UpdatedAt)
			}
		})
	}
}
