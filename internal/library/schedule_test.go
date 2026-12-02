package library

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/ent/task"
	"github.com/ppxb/miyabi/internal/tasks"
)

func TestLocalSchedulePersistsAndOnlyQueuesLocalSources(t *testing.T) {
	store, err := database.Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "ABP-123.strm"), []byte("https://example/video"), 0600)
	svc := tasks.NewService(store.Client, tasks.NewRegistry())
	lib := New(store.Client, nil, svc, nil, Options{LocalSources: func(context.Context) ([]domain.LocalScanTarget, error) {
		return []domain.LocalScanTarget{{Path: root}}, nil
	}, Sources: func(context.Context) ([]domain.LibrarySource, error) {
		t.Fatal("scheduled scan queried cloud sources")
		return nil, nil
	}})
	schedule := NewLocalScanScheduler(lib)
	cfg, err := schedule.Config(t.Context())
	if err != nil || !cfg.Enabled || cfg.IntervalMinutes != 30 {
		t.Fatalf("default: %+v %v", cfg, err)
	}
	if err := schedule.Update(t.Context(), LocalScanSchedule{Enabled: true, IntervalMinutes: 0}); err == nil {
		t.Fatal("invalid interval accepted")
	}
	want := LocalScanSchedule{Enabled: false, IntervalMinutes: 7}
	if err := schedule.Update(t.Context(), want); err != nil {
		t.Fatal(err)
	}
	cfg, err = NewLocalScanScheduler(lib).Config(t.Context())
	if err != nil || cfg != want {
		t.Fatalf("restart config: %+v %v", cfg, err)
	}
	if err := schedule.scan(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := schedule.scan(t.Context()); err != nil {
		t.Fatal(err)
	}
	rows := store.Client.Task.Query().Where(task.TypeEQ("scan")).AllX(t.Context())
	if len(rows) != 1 {
		t.Fatalf("overlapping scans duplicated: %d", len(rows))
	}
	payload, err := tasks.DecodePayload[domain.ScanPayload](rows[0].Payload)
	if err != nil || !payload.Incremental || payload.Source.AccountID != "local" {
		t.Fatalf("wrong scan: %+v %v", payload, err)
	}
	// Update caches the new config in memory and wakes both schedule and watch loops.
	updated := LocalScanSchedule{WatchEnabled: true, Enabled: true, IntervalMinutes: 12}
	if err := schedule.Update(t.Context(), updated); err != nil {
		t.Fatal(err)
	}
	if got, err := schedule.Config(t.Context()); err != nil || got != updated {
		t.Fatalf("cached config = %+v, %v; want %+v", got, err, updated)
	}
	select {
	case <-schedule.watchWake:
	default:
		t.Fatal("Update did not signal watchWake")
	}
}
