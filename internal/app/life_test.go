package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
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
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	svc := life.New(f.store.Client, client, logger, f.driveService.Mounts, f.driveService.OpenSource, f.library.EnqueueTargetedScan)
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
		{Type: 17, FileID: "11", FileName: "ABP-123"}, {Type: 2, FileID: "101", ParentID: "11", FileName: "ABP-123.mp4"},
		{Type: 2, FileID: "301", ParentID: "31", FileName: "private/Movie.mp4?hidden"}, {Type: 2, FileID: "302", ParentID: "31", FileName: "Movie.nfo"},
		{Type: 18, FileID: "40", FileName: "Outside"}, {Type: 7, FileID: "10", FileName: "Ignored", LifeCursor: pan.LifeCursor{Time: time.Now().Unix(), ID: 8}},
	}
	if err := svc.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if err := svc.Poll(ctx); err != nil || len(client.cursors) != 1 {
		t.Fatalf("interval ignored: %v", err)
	}
	for _, want := range []string{
		"监控已开启", "新建目录", "上传", "ABP-123.mp4", "Imported", "Movie.mp4", "Movie.nfo",
		`"events":6,"matched":4,"queued":2,"reused":0`,
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("missing monitor log field %q", want)
		}
	}
	for _, hidden := range []string{"fixture", "private", "hidden", "Outside", "Ignored"} {
		if strings.Contains(logs.String(), hidden) {
			t.Error("monitor logged sensitive or unrelated data")
		}
	}
	if strings.Count(logs.String(), "生活事件查询完成") != 1 {
		t.Fatal("idle scheduler ticks produced extra poll logs")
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

func TestLifeLogsEmptyPollAndBoundedRootScan(t *testing.T) {
	ctx := t.Context()
	f := newPipelineFixture(t)
	f.driveService.SetMountListener(nil)
	f.drive.addDirectory("30", "0", "Imported")
	f.drive.addDirectory("31", "30", "Separate")
	if _, err := f.driveService.SetLibraryMounts(ctx, f.source.AccountID, []string{"10", "30"}, "30"); err != nil {
		t.Fatal(err)
	}
	client := &lifeProvider{accountID: f.source.AccountID}
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	svc := life.New(f.store.Client, client, logger, f.driveService.Mounts, f.driveService.OpenSource, f.library.EnqueueTargetedScan)
	authorizeLife(t, svc, client.accountID)
	if err := svc.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), `"events":0,"matched":0,"queued":0`) {
		t.Fatal("missing empty poll summary")
	}
	f.drive.addDirectory("11", "10", "One")
	for i := range 52 {
		client.events = append(client.events, pan.LifeEvent{
			Type: 2, FileID: fmt.Sprint(100 + i), ParentID: "11", FileName: fmt.Sprintf("file-%d.mp4", i),
		})
	}
	// The root scan subsumes the first 52 uploads. The other mount's task
	// should still be visible after the file detail budget has been spent.
	client.events = append(client.events,
		pan.LifeEvent{Type: 22, FileID: "12", ParentID: "10", FileName: "old.mp4"},
		pan.LifeEvent{Type: 17, FileID: "31", FileName: "Separate"},
	)
	authorizeLife(t, svc, client.accountID)
	logs.Reset()
	if err := svc.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), `"events":54,"matched":54,"queued":2,"reused":0,"omitted":4`) ||
		strings.Count(logs.String(), "挂载目录发生变化") != 50 || !strings.Contains(logs.String(), `"changes":53`) ||
		strings.Count(logs.String(), "扫描任务已入队") != 2 || len(f.tasksOfType(t, "scan")) != 2 {
		t.Fatal("bulk event detail limit or root scan summary is incorrect")
	}
	client.events = client.events[:52]
	f.drive.addDirectory("12", "10", "Two")
	client.events = append(client.events, pan.LifeEvent{Type: 17, FileID: "12", FileName: "Two"})
	authorizeLife(t, svc, client.accountID)
	logs.Reset()
	if err := svc.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if strings.Count(logs.String(), "已复用排队中的扫描任务") != 1 || !strings.Contains(logs.String(), `"changes":53`) {
		t.Fatal("one queued root scan should cover both changed directories")
	}
}

func TestLifeMonitorLoginAndBackoff(t *testing.T) {
	ctx := t.Context()
	f := newPipelineFixture(t)
	id := f.source.AccountID
	client := &lifeProvider{accountID: "different"}
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	svc := life.New(f.store.Client, client, logger, f.driveService.Mounts, f.driveService.OpenSource, f.library.EnqueueTargetedScan)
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
	svc = life.New(f.store.Client, client, logger, f.driveService.Mounts, f.driveService.OpenSource, f.library.EnqueueTargetedScan)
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
	if !strings.Contains(logs.String(), "115 已限流") || !strings.Contains(logs.String(), "监控授权已过期") ||
		strings.Contains(logs.String(), "limited") || strings.Count(logs.String(), `"level":"WARN"`) != 2 {
		t.Fatal("expected two sanitized monitor warnings")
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
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	svc := life.New(f.store.Client, client, logger, f.driveService.Mounts, f.driveService.OpenSource, enqueue)
	authorizeLife(t, svc, client.accountID)
	if err := svc.Poll(ctx); !errors.Is(err, failure) || len(f.tasksOfType(t, "scan")) != 0 {
		t.Fatalf("partial queue: %v", err)
	}
	if strings.Contains(logs.String(), "已入队") || strings.Contains(logs.String(), "查询完成") {
		t.Fatal("reported rolled-back scan as committed")
	}
	svc = life.New(f.store.Client, client, logger, f.driveService.Mounts, f.driveService.OpenSource, f.library.EnqueueTargetedScan)
	if err := svc.Poll(ctx); err != nil || len(client.cursors) != 2 || client.cursors[0] != client.cursors[1] {
		t.Fatalf("failed batch lost: %v", err)
	}
	authorizeLife(t, svc, client.accountID)
	if err := svc.Poll(ctx); err != nil || len(client.cursors) != 3 || client.cursors[2].ID != 2 || len(f.tasksOfType(t, tasks.KindScan.String())) != 2 {
		t.Fatalf("cursor or dedup: %v", err)
	}
	for _, job := range f.tasksOfType(t, "scan") {
		if strings.Count(logs.String(), fmt.Sprintf(`"scan_task":%d,"changes":1`, job.ID)) != 2 {
			t.Fatal("missing original or reused scan ID")
		}
	}
	if !strings.Contains(logs.String(), `"queued":0,"reused":2`) {
		t.Fatal("missing reuse summary")
	}
}
