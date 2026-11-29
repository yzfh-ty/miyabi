package library

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/ent/movie"
	"github.com/ppxb/miyabi/internal/ent/task"
	"github.com/ppxb/miyabi/internal/tasks"
	"os"
	"path/filepath"
	"testing"
)

func TestLocalRebuildQueuesCompletedMoviesWithNFO(t *testing.T) {
	ctx := t.Context()
	root, err := canonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"ABP-123.strm": "https://example/video.mp4", "ABP-123.nfo": "<movie><num>ABP-123</num><title>Old title</title></movie>"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	store, err := database.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	enableLocalScraping(t, store.Client, root)
	svc := tasks.NewService(store.Client, tasks.NewRegistry())
	lib := New(store.Client, nil, svc, nil, Options{LocalSources: func(context.Context) ([]domain.LocalScanTarget, error) {
		return []domain.LocalScanTarget{{Path: root}}, nil
	}})
	first, err := lib.StartScan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	run := func(id int) {
		row := store.Client.Task.GetX(ctx, id)
		if err := lib.Scan(ctx, tasks.Job{ID: id, Payload: row.Payload}); err != nil {
			t.Fatal(err)
		}
		store.Client.Task.UpdateOneID(id).SetStatus(task.StatusDone).ExecX(ctx)
	}
	run(first.ID)
	film := store.Client.Movie.Query().Where(movie.CodeEQ("ABP-123")).OnlyX(ctx)
	if film.ScrapeStatus != movie.ScrapeStatusDone {
		t.Fatal("NFO not imported")
	}
	store.Client.Task.Create().SetType("scrape").SetStatus(task.StatusQueued).
		SetResourceKey("movie:" + fmt.Sprint(film.ID)).
		SetPayload(json.RawMessage(fmt.Sprintf(`{"source":{"account_id":"local","directory":{"id":%q}},"movie_id":%d,"code":"ABP-123"}`, root, film.ID))).SaveX(ctx)
	rebuild, err := lib.StartRebuild(ctx)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := tasks.DecodePayload[domain.ScanPayload](store.Client.Task.GetX(ctx, rebuild.ID).Payload)
	if err != nil || !payload.Rebuild {
		t.Fatal("rebuild flag missing")
	}
	run(rebuild.ID)
	jobs := store.Client.Task.Query().Where(task.TypeEQ("scrape")).AllX(ctx)
	if len(jobs) != 2 {
		t.Fatalf("scrape count: %d", len(jobs))
	}
	var p struct {
		Rebuild bool `json:"rebuild"`
		MovieID int  `json:"movie_id"`
	}
	decoded, err := tasks.DecodePayload[struct {
		Rebuild bool `json:"rebuild"`
		MovieID int  `json:"movie_id"`
	}](jobs[1].Payload)
	p = decoded
	if err != nil || !p.Rebuild || p.MovieID != film.ID {
		t.Fatalf("invalid scrape: %+v %v", p, err)
	}
}
