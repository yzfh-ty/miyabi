package tasks

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/ent/movie"
	"github.com/ppxb/miyabi/internal/ent/task"
)

func TestRemoveRunningScanInterruptsWorker(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store, err := database.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	registry := NewRegistry()
	svc := NewService(store.Client, registry)
	started, stopped, next := make(chan struct{}), make(chan struct{}), make(chan struct{})
	first := store.Client.Task.Create().SetType("scan").SaveX(ctx)
	registry.Register(NewHandler(KindScan, func(run context.Context, job Job) error {
		if job.ID != first.ID {
			close(next)
			return nil
		}
		close(started)
		<-run.Done()
		close(stopped)
		return run.Err()
	}, nil))
	pool := NewPool(svc.Queue(), svc, registry, []Kind{KindScan}, 1, slog.New(slog.NewTextHandler(io.Discard, nil)))
	done := make(chan error, 1)
	go func() { done <- pool.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	wait := func(ch chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(3 * time.Second):
			t.Fatal("worker did not respond")
		}
	}
	wait(started)
	second := store.Client.Task.Create().SetType("scan").SetRetryAt(time.Now().Add(time.Hour)).SaveX(ctx)
	store.Client.Task.Create().SetType("scan").SaveX(ctx)
	ids, err := svc.Queue().RemoveScans(ctx, []int{first.ID, second.ID}, true)
	if err != nil || len(ids) != 1 || ids[0] != second.ID {
		t.Fatalf("clear queued: %v %v", ids, err)
	}
	ids, err = svc.Queue().RemoveScans(ctx, []int{first.ID}, false)
	if err != nil || len(ids) != 1 {
		t.Fatal(ids, err)
	}
	wait(stopped)
	wait(next)
	if store.Client.Task.GetX(ctx, first.ID).Type != TrashedScan {
		t.Fatal("finish revived removed task")
	}
}

func TestRemoveScanPreservesSharedWorkAndOffline(t *testing.T) {
	ctx := t.Context()
	store, err := database.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	q := NewService(store.Client, NewRegistry()).Queue()
	db := store.Client.Task
	owner := db.Create().SetType("scan").SetStatus(task.StatusDone).SaveX(ctx)
	body := []byte(fmt.Sprintf(`{"scan_task_id":%d}`, owner.ID))
	shared := db.Create().SetType("scrape").SetPayload(body).SaveX(ctx)
	private := db.Create().SetType("scrape").SetPayload(body).SaveX(ctx)
	dependent := db.Create().SetType("scan").SetStatus(task.StatusDone).SetPayload([]byte(fmt.Sprintf(`{"reused_tasks":[%d]}`, shared.ID))).SaveX(ctx)
	offline := db.Create().SetType("scan").SetPayload([]byte(`{"offline_task_id":7}`)).SaveX(ctx)
	ids, err := q.RemoveScans(ctx, []int{owner.ID, offline.ID}, false)
	if err != nil || len(ids) != 1 {
		t.Fatal(ids, err)
	}
	if db.GetX(ctx, shared.ID).Type != "scrape" || db.GetX(ctx, private.ID).Type != TrashedScrape || db.GetX(ctx, offline.ID).Type != "scan" {
		t.Fatal("ownership mismatch")
	}
	if _, err := q.RemoveScans(ctx, []int{dependent.ID}, false); err != nil || db.GetX(ctx, shared.ID).Type != TrashedScrape {
		t.Fatal("orphaned scrape", err)
	}
}

func TestCancelUnsharedScrapeLeavesMovieRetryable(t *testing.T) {
	ctx := t.Context()
	store, err := database.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	q := NewService(store.Client, NewRegistry()).Queue()
	db := store.Client
	parent := db.Task.Create().SetType("scan").SetStatus(task.StatusDone).SaveX(ctx)
	other := db.Task.Create().SetType("scan").SetStatus(task.StatusDone).SaveX(ctx)
	for _, tc := range []struct {
		code         string
		before, want movie.ScrapeStatus
		other        bool
	}{
		{"TEST-001", movie.ScrapeStatusPending, movie.ScrapeStatusFailed, false},
		{"TEST-002", movie.ScrapeStatusDone, movie.ScrapeStatusDone, false},
		{"TEST-003", movie.ScrapeStatusPending, movie.ScrapeStatusPending, true},
	} {
		film := db.Movie.Create().SetCode(tc.code).SetScrapeStatus(tc.before).SaveX(ctx)
		create := func(owner int) {
			db.Task.Create().SetType("scrape").SetPayload([]byte(fmt.Sprintf(`{"scan_task_id":%d,"movie_id":%d}`, owner, film.ID))).ExecX(ctx)
		}
		create(parent.ID)
		if tc.other {
			create(other.ID)
		}
		if _, err := q.RemoveScans(ctx, []int{parent.ID}, false); err != nil {
			t.Fatal(err)
		}
		if got := db.Movie.GetX(ctx, film.ID).ScrapeStatus; got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.code, got, tc.want)
		}
		parent = db.Task.Create().SetType("scan").SetStatus(task.StatusDone).SaveX(ctx)
	}
}
