package library

import (
	"context"
	"errors"
	"testing"

	"github.com/ppxb/miyabi/internal/drive"
	"github.com/ppxb/miyabi/internal/pan"
	"github.com/ppxb/miyabi/internal/tasks"
)

func TestDownloadOnlyPreventsOpeningLibraryScan(t *testing.T) {
	lib, queued, payload := libraryFixture(t)
	client := stubOf(t, lib.drive)
	client.list = func(context.Context, string, string, int, int) (pan.FilePage, error) {
		t.Error("a download-only account was read by a media scan")
		return directoryPage(payload.Source.Directory), nil
	}
	encoded, err := tasks.EncodePayload(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := lib.drive.SetDownloadOnly(t.Context(), payload.Source.AccountID, true); err != nil {
		t.Fatal(err)
	}
	// A queued scan must remain isolated even when an older entry-point check
	// already allowed it to reach the scanner.
	if err := lib.scanner.Run(t.Context(), tasks.Job{ID: queued.ID, Payload: encoded}); !errors.Is(err, drive.ErrSourceChanged) {
		t.Fatalf("download-only scanner result: %v", err)
	}
	if lib.database.File.Query().CountX(t.Context()) != 0 || lib.database.Movie.Query().CountX(t.Context()) != 0 {
		t.Fatal("a download-only scan indexed media")
	}
}

func TestDownloadOnlyStopsInflightLibraryScan(t *testing.T) {
	lib, queued, payload := libraryFixture(t)
	client := stubOf(t, lib.drive)
	ready := make(chan struct{}, 1)
	gate, release := panTestGate(t)
	client.list = func(context.Context, string, string, int, int) (pan.FilePage, error) {
		ready <- struct{}{}
		<-gate
		page := directoryPage(payload.Source.Directory)
		page.Files = []pan.File{{ID: "video", ParentID: "10", Name: "ABP-001.mp4", Size: 1 << 30}}
		return page, nil
	}
	encoded, err := tasks.EncodePayload(payload)
	if err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() { finished <- lib.Scan(t.Context(), tasks.Job{ID: queued.ID, Payload: encoded}) }()
	awaitPan(t, ready)
	if err := lib.drive.SetDownloadOnly(t.Context(), payload.Source.AccountID, true); err != nil {
		t.Fatal(err)
	}
	release()
	if err := awaitPan(t, finished); !errors.Is(err, drive.ErrSourceChanged) {
		t.Fatalf("in-flight scan survived its account mode change: %v", err)
	}
	if lib.database.File.Query().CountX(t.Context()) != 0 || lib.database.Movie.Query().CountX(t.Context()) != 0 {
		t.Fatal("a stale scan response indexed media after the mode change")
	}
}
