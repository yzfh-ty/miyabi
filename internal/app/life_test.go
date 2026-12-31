package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/export"
	"github.com/ppxb/miyabi/internal/library"
	"github.com/ppxb/miyabi/internal/life"
	"github.com/ppxb/miyabi/internal/pan"
	"github.com/ppxb/miyabi/internal/tasks"
)

type lifeProvider struct {
	enabled   bool
	accountID string
	events    []pan.LifeEvent
	cursors   []pan.LifeCursor
	err       error
}

func (p *lifeProvider) BeginLifeLogin(context.Context) (*pan.Login, string, error) {
	return &pan.Login{}, "fixture", nil
}

func (p *lifeProvider) LoginStatus(context.Context, *pan.Login) (pan.LoginState, error) {
	return pan.LoginAuthorized, nil
}

func (p *lifeProvider) ExchangeLifeCookie(context.Context, *pan.Login) (string, error) {
	return "fixture", nil
}

func (p *lifeProvider) LifeAccount(context.Context, string) (pan.Account, error) {
	return pan.Account{ID: p.accountID}, nil
}

func (p *lifeProvider) EnableLife(context.Context, string) error {
	p.enabled = true
	return nil
}

func (p *lifeProvider) LifeEvents(_ context.Context, _ string, cursor pan.LifeCursor) ([]pan.LifeEvent, error) {
	p.cursors = append(p.cursors, cursor)
	return p.events, p.err
}

func authorizeLife(t *testing.T, svc *life.Service, id string) {
	t.Helper()
	ctx := t.Context()
	qr, err := svc.Begin(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	status, err := svc.LoginStatus(ctx, id, qr.ID)
	if err != nil || status.State != pan.LoginAuthorized {
		t.Fatalf("authorize: %v %v", status, err)
	}
}

func TestLifeEventsExportBothMountModes(t *testing.T) {
	ctx := t.Context()
	f := newPipelineFixture(t)
	f.library = library.New(f.store.Client, f.driveService, f.tasks, f.images, library.Options{
		ExportManager: export.NewManager(export.Config{EmbyDir: f.embyDir, PublicURL: "http://127.0.0.1:8080"}),
		Pacing:        func(context.Context) error { return nil },
	})
	f.driveService.SetMountListener(nil)
	client := &lifeProvider{accountID: f.source.AccountID}
	svc := life.New(f.store.Client, client, f.driveService.Mounts, f.driveService.OpenSource, f.library.EnqueueTargetedScan)
	status, err := svc.Status(ctx)
	if err != nil || status.Minutes != 5 || len(status.Accounts) != 1 || status.Accounts[0].Enabled {
		t.Fatalf("initial: %+v %v", status, err)
	}
	authorizeLife(t, svc, client.accountID)
	// A new mount must be picked up without another login or directory selection.
	f.drive.addDirectory("30", "0", "Imported")
	if _, err := f.driveService.SetLibraryMounts(ctx, client.accountID, []string{"10", "30"}, "30"); err != nil {
		t.Fatal(err)
	}
	f.drive.addDirectory("11", "10", "ABP-123")
	f.drive.addFile("101", "11", "ABP-123.mp4", 2<<30, []byte("video"))
	f.addCatalogueMovie(fixtureDetail())
	f.drive.addDirectory("31", "30", "Film")
	f.drive.addFile("301", "31", "Movie.mp4", 1, []byte("v"))
	f.drive.addFile("302", "31", "Movie.nfo", 3, []byte("nfo"))
	f.drive.addDirectory("40", "0", "Outside")
	client.events = []pan.LifeEvent{
		{Type: 17, FileID: "11"}, {Type: 2, FileID: "101", ParentID: "11"},
		{Type: 2, FileID: "301", ParentID: "31"}, {Type: 2, FileID: "302", ParentID: "31"},
		{Type: 18, FileID: "40"}, {Type: 7, FileID: "10", LifeCursor: pan.LifeCursor{Time: time.Now().Unix(), ID: 8}},
	}
	if err := svc.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if err := svc.Poll(ctx); err != nil || len(client.cursors) != 1 {
		t.Fatalf("interval ignored: %v", err)
	}
	jobs := f.runQueue(t)
	if len(jobs) != 3 || len(f.tasksOfType(t, "scan")) != 2 || len(f.tasksOfType(t, "scrape")) != 1 {
		t.Fatalf("unexpected queue: %d jobs", len(jobs))
	}
	for _, name := range []string{"ABP/ABP-123/ABP-123.strm", "ABP/ABP-123/ABP-123.nfo", "Imported/Film/Movie.strm", "Imported/Film/Movie.nfo"} {
		data, err := os.ReadFile(filepath.Join(f.embyDir, name))
		if err != nil || len(data) == 0 || name == "Imported/Film/Movie.nfo" && string(data) != "nfo" {
			t.Errorf("export %s: %v", name, err)
		}
	}
}

func TestLifeMonitorLoginAndBackoff(t *testing.T) {
	ctx := t.Context()
	f := newPipelineFixture(t)
	id := f.source.AccountID
	client := &lifeProvider{accountID: "different"}
	svc := life.New(f.store.Client, client, f.driveService.Mounts, f.driveService.OpenSource, f.library.EnqueueTargetedScan)
	qr, err := svc.Begin(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.LoginStatus(ctx, id, qr.ID); !domain.IsKind(err, domain.KindConflict) || client.enabled {
		t.Fatal("accepted wrong account")
	}
	if svc.SetMinutes(ctx, 0) == nil || svc.SetMinutes(ctx, 1441) == nil || svc.SetMinutes(ctx, 7) != nil {
		t.Fatal("invalid interval validation")
	}
	client.accountID = id
	authorizeLife(t, svc, id)
	client.err = pan.NewRateLimitError("limited")
	if err := svc.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	svc = life.New(f.store.Client, client, f.driveService.Mounts, f.driveService.OpenSource, f.library.EnqueueTargetedScan)
	status, err := svc.Status(ctx)
	if err != nil || status.Minutes != 7 || status.Accounts[0].RetryAt <= time.Now().Unix() || !status.Accounts[0].Enabled {
		t.Fatalf("retry: %+v %v", status, err)
	}
	if err := svc.Poll(ctx); err != nil || len(client.cursors) != 1 {
		t.Fatalf("backoff ignored: %v", err)
	}
	if err := svc.Disable(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := svc.Poll(ctx); err != nil || len(client.cursors) != 1 {
		t.Fatal("polled after disable")
	}
	authorizeLife(t, svc, id)
	client.err = pan.ErrUnauthorized
	if err := svc.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	status, err = svc.Status(ctx)
	if err != nil || status.Accounts[0].Enabled || status.Accounts[0].Error == "" {
		t.Fatal("expired authorization still enabled")
	}
	if _, err := f.driveService.OpenSource(ctx, f.source); err != nil {
		t.Fatalf("monitor changed mount authorization: %v", err)
	}
}

func TestLifeCursorAndTasksCommitTogether(t *testing.T) {
	ctx := t.Context()
	f := newPipelineFixture(t)
	f.drive.addDirectory("11", "10", "One")
	f.drive.addDirectory("12", "10", "Two")
	client := &lifeProvider{accountID: f.source.AccountID, events: []pan.LifeEvent{
		{Type: 17, FileID: "11"}, {Type: 17, FileID: "12", LifeCursor: pan.LifeCursor{Time: time.Now().Unix(), ID: 2}},
	}}
	failure := errors.New("failed to enqueue")
	enqueue := func(ctx context.Context, tx *ent.Tx, source domain.LibrarySource, target string, offline int, code string) (int, error) {
		if target == "12" {
			return 0, failure
		}
		return f.library.EnqueueTargetedScan(ctx, tx, source, target, offline, code)
	}
	svc := life.New(f.store.Client, client, f.driveService.Mounts, f.driveService.OpenSource, enqueue)
	authorizeLife(t, svc, client.accountID)
	if err := svc.Poll(ctx); !errors.Is(err, failure) || len(f.tasksOfType(t, "scan")) != 0 {
		t.Fatalf("partial queue: %v", err)
	}
	svc = life.New(f.store.Client, client, f.driveService.Mounts, f.driveService.OpenSource, f.library.EnqueueTargetedScan)
	if err := svc.Poll(ctx); err != nil || len(client.cursors) != 2 || client.cursors[0] != client.cursors[1] {
		t.Fatalf("failed batch lost: %v", err)
	}
	authorizeLife(t, svc, client.accountID)
	if err := svc.Poll(ctx); err != nil || len(client.cursors) != 3 || client.cursors[2].ID != 2 || len(f.tasksOfType(t, tasks.KindScan.String())) != 2 {
		t.Fatalf("cursor or dedup: %v", err)
	}
}
