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
	"github.com/ppxb/miyabi/internal/ent/movie"
	"github.com/ppxb/miyabi/internal/ent/task"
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
	svc := life.New(f.store.Client, client, logger, f.driveService.Mounts, f.driveService.OpenSource, f.library.EnqueueEventScan)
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
	svc := life.New(f.store.Client, client, logger, f.driveService.Mounts, f.driveService.OpenSource, f.library.EnqueueEventScan)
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
	// The mount batch includes all 52 uploads. The other mount's task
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
		t.Fatal("one queued batch should cover both changed directories")
	}
}

func TestLifeMonitorLoginAndBackoff(t *testing.T) {
	ctx := t.Context()
	f := newPipelineFixture(t)
	id := f.source.AccountID
	client := &lifeProvider{accountID: "different"}
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	svc := life.New(f.store.Client, client, logger, f.driveService.Mounts, f.driveService.OpenSource, f.library.EnqueueEventScan)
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
	svc = life.New(f.store.Client, client, logger, f.driveService.Mounts, f.driveService.OpenSource, f.library.EnqueueEventScan)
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
	enqueue := func(ctx context.Context, tx *ent.Tx, source domain.LibrarySource, changes *domain.ScanChanges) (int, bool, error) {
		id, reused, err := f.library.EnqueueEventScan(ctx, tx, source, changes)
		if err == nil && len(changes.Folders) == 2 {
			return 0, false, failure
		}
		return id, reused, err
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
	svc = life.New(f.store.Client, client, logger, f.driveService.Mounts, f.driveService.OpenSource, f.library.EnqueueEventScan)
	if err := svc.Poll(ctx); err != nil || len(client.cursors) != 2 || client.cursors[0] != client.cursors[1] {
		t.Fatalf("failed batch lost: %v", err)
	}
	authorizeLife(t, svc, client.accountID)
	if err := svc.Poll(ctx); err != nil || len(client.cursors) != 3 || client.cursors[2].ID != 2 || len(f.tasksOfType(t, tasks.KindScan.String())) != 1 {
		t.Fatalf("cursor or dedup: %v", err)
	}
	for _, job := range f.tasksOfType(t, "scan") {
		if strings.Count(logs.String(), fmt.Sprintf(`"scan_task":%d,"changes":2`, job.ID)) != 2 {
			t.Fatal("missing original or reused scan ID")
		}
	}
	if !strings.Contains(logs.String(), `"queued":0,"reused":1`) {
		t.Fatal("missing reuse summary")
	}
}

func importedEvents(t *testing.T) (*pipelineFixture, *lifeProvider, *life.Service) {
	t.Helper()
	f := newPipelineFixture(t)
	f.library = library.New(f.store.Client, f.driveService, f.tasks, f.images, library.Options{ExportManager: export.NewManager(export.Config{EmbyDir: f.embyDir, PublicURL: "http://127.0.0.1:8080"})})
	f.driveService.SetMountListener(nil)
	f.drive.addDirectory("30", "0", "Imported")
	if _, err := f.driveService.SetLibraryMounts(t.Context(), f.source.AccountID, []string{"30"}, "30"); err != nil {
		t.Fatal(err)
	}
	client := &lifeProvider{accountID: f.source.AccountID}
	svc := life.New(f.store.Client, client, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), f.driveService.Mounts, f.driveService.OpenSource, f.library.EnqueueEventScan)
	return f, client, svc
}

func TestOrdinaryScanSkipsThumbnailDirectories(t *testing.T) {
	f := newPipelineFixture(t)
	ctx := t.Context()
	f.drive.addDirectory("11", "10", ".@__thumb")
	f.drive.addFile("101", "11", "ABP-123.mp4", 2<<30, []byte("preview"))
	if _, err := f.library.StartTraversal(ctx, false); err != nil {
		t.Fatal(err)
	}
	if jobs := f.runQueue(t); len(jobs) != 1 || f.tasksOfType(t, "scan")[0].Status != "done" || f.store.Client.File.Query().ExistX(ctx) {
		t.Fatal("ordinary scan failed or indexed thumbnail cache")
	}
}

func TestScanSkipsThumbnailDirectoriesAndRetiresOnlyOrphans(t *testing.T) {
	ctx := t.Context()
	f, client, svc := importedEvents(t)
	f.drive.addDirectory("31", "30", ".@__thumb")
	f.drive.addDirectory("32", "31", "nested")
	f.drive.addDirectory("33", "30", ".@__thumb-other")
	f.drive.addFile("301", "32", "Movie.mp4", 1, []byte("x"))
	f.drive.addFile("302", "31", "poster.jpg", 1, []byte("x"))
	f.drive.addFile("303", "33", "Main.mp4", 1, []byte("v"))
	db := f.store.Client
	orphan := db.Movie.Create().SetCode("AAA-001").SaveX(ctx)
	shared := db.Movie.Create().SetCode("BBB-002").SaveX(ctx)
	other := db.Movie.Create().SetCode("CCC-003").SaveX(ctx)
	db.File.Create().SetAccountID(f.source.AccountID).SetRootID("30").SetParentID("34").
		SetFileID("305").SetMovieID(other.ID).SetName("Other.mp4").SetSize(1).
		SetPath("/Imported/.@__THUMB/Other.mp4").ExecX(ctx)
	for id, owner := range map[string]int{"301": orphan.ID, "304": shared.ID} {
		db.File.Create().SetAccountID(f.source.AccountID).SetRootID("30").SetParentID("32").
			SetFileID(id).SetMovieID(owner).SetName(id + ".mp4").SetSize(1).
			SetPath("/Imported/.@__thumb/nested/" + id + ".mp4").ExecX(ctx)
	}
	db.File.Create().SetAccountID(f.source.AccountID).SetRootID("30").SetParentID("33").
		SetFileID("303").SetMovieID(shared.ID).SetName("Main.mp4").SetSize(1).
		SetPath("/Imported/.@__thumb-other/Main.mp4").ExecX(ctx)
	// Large removals still require three consistent complete scans.
	for i := range 3 {
		if _, err := f.library.StartTraversal(ctx, false); err != nil {
			t.Fatal(err)
		}
		f.runQueue(t)
		if i < 2 && db.File.Query().CountX(ctx) != 4 {
			t.Fatal("stale thumbnails were retired before cleanup was confirmed")
		}
	}
	remaining := db.File.Query().WithMovie().OnlyX(ctx)
	if remaining.FileID != "303" || remaining.Edges.Movie == nil || remaining.Edges.Movie.ID != shared.ID {
		t.Fatal("incorrect associations after thumbnail cleanup")
	}
	if db.Movie.Query().CountX(ctx) != 2 || !db.Movie.Query().Where(movie.IDEQ(other.ID)).ExistX(ctx) {
		t.Fatal("orphan cleanup must only apply to the exact thumbnail directory name")
	}
	client.events = []pan.LifeEvent{{Type: 2, FileID: "301", ParentID: "32", FileName: "Movie.mp4"}}
	authorizeLife(t, svc, client.accountID)
	if err := svc.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	f.runQueue(t)
	if _, err := os.Stat(filepath.Join(f.embyDir, "Imported", ".@__thumb")); !os.IsNotExist(err) || db.File.Query().CountX(ctx) != 1 {
		t.Fatal("thumbnail cache imported after event")
	}
}

func TestLifeBatchDeletesOnlyIndexedFiles(t *testing.T) {
	ctx := t.Context()
	f, client, svc := importedEvents(t)
	var removed []pan.LifeEvent
	for i := range 50 {
		id, video := fmt.Sprint(100+i), fmt.Sprint(200+i)
		f.drive.addDirectory(id, "30", id)
		f.drive.addFile(video, id, "film.mp4", 1, []byte("x"))
		client.events = append(client.events, pan.LifeEvent{Type: 17, FileID: id, ParentID: "30"})
		removed = append(removed, pan.LifeEvent{Type: 22, FileID: video, ParentID: id, FileName: "film.mp4"})
	}
	f.drive.addFile("900", "100", "keep.mp4", 1, []byte("y"))
	authorizeLife(t, svc, client.accountID)
	if err := svc.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if jobs := f.runQueue(t); len(jobs) != 1 || f.store.Client.File.Query().CountX(ctx) != 51 {
		t.Fatalf("initial batch: %d jobs", len(jobs))
	}
	stub := stubOf(t, f.driveService)
	stub.list = func(context.Context, string, string, int, int) (pan.FilePage, error) {
		t.Fatal("a confirmed file deletion listed a directory")
		return pan.FilePage{}, nil
	}
	stub.info = func(context.Context, string, string) (pan.FileInfo, error) {
		t.Fatal("a confirmed file deletion looked up a file")
		return pan.FileInfo{}, nil
	}
	for _, batch := range [][]pan.LifeEvent{removed[:20], removed[20:]} {
		client.events = batch
		authorizeLife(t, svc, client.accountID)
		if err := svc.Poll(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if jobs := f.runQueue(t); len(jobs) != 1 {
		t.Fatalf("got %d deletion jobs", len(jobs))
	}
	if got := f.store.Client.File.Query().OnlyX(ctx).FileID; got != "900" {
		t.Fatalf("retained %s", got)
	}
	if _, err := os.Stat(filepath.Join(f.embyDir, "Imported/100/keep.strm")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(f.embyDir, "Imported/100/film.strm")); !os.IsNotExist(err) {
		t.Fatal("stale export")
	}
}

func TestLifeRootRemovalDoesNotBlockMountedEvents(t *testing.T) {
	ctx := t.Context()
	f, client, svc := importedEvents(t)
	stub := stubOf(t, f.driveService)
	stub.info = func(_ context.Context, _, id string) (pan.FileInfo, error) {
		if id == "0" {
			t.Fatal("115 rejects get_info for the drive root")
		}
		return pan.FileInfo{}, pan.ErrNotFound
	}
	stub.list = func(context.Context, string, string, int, int) (pan.FilePage, error) {
		return pan.FilePage{}, pan.ErrNotFound
	}
	client.events = []pan.LifeEvent{
		{Type: 22, FileID: "41", ParentID: "0", DirectoryName: "Outside"},
		{Type: 2, FileID: "42", ParentID: "11"},
		{Type: 22, FileID: "43", ParentID: "30", DirectoryName: "Gone"},
		{Type: 2, FileID: "44", ParentID: "30", LifeCursor: pan.LifeCursor{Time: time.Now().Unix(), ID: 4}},
	}
	authorizeLife(t, svc, client.accountID)
	result, err := svc.SyncNow(ctx)
	jobs := f.tasksOfType(t, "scan")
	if err != nil || result.Checked != 1 || result.Changed != 1 || len(jobs) != 1 {
		t.Fatalf("mixed batch: %+v, %v", result, err)
	}
	payload, err := tasks.DecodePayload[domain.ScanPayload](jobs[0].Payload)
	if err != nil || payload.Changes == nil {
		t.Fatalf("missing event changes: %v", err)
	}
	changes := payload.Changes
	if _, ok := changes.Removed["43"]; !ok || len(changes.Removed) != 1 || len(changes.RemovedDirs) != 0 {
		t.Fatalf("expected only the confirmed ID removal: %+v", changes)
	}
	if len(changes.Folders) != 1 || !changes.Folders["30"].Files["44"] {
		t.Fatalf("missing upload or unrelated folder: %+v", changes.Folders)
	}
	client.events = nil
	if _, err := svc.SyncNow(ctx); err != nil || len(client.cursors) != 2 || client.cursors[1].ID != 4 {
		t.Fatalf("cursor did not advance with the queued scan: %v", err)
	}
}

func TestLifeMatchFailureRetainsCursorAndRedactsCause(t *testing.T) {
	ctx := t.Context()
	f, client, _ := importedEvents(t)
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	svc := life.New(f.store.Client, client, logger, f.driveService.Mounts, f.driveService.OpenSource, f.library.EnqueueEventScan)
	client.events = []pan.LifeEvent{
		{Type: 2, FileID: "40", ParentID: "30"},
		{Type: 6, FileID: "41", LifeCursor: pan.LifeCursor{Time: time.Now().Unix(), ID: 2}},
	}
	stub := stubOf(t, f.driveService)
	stub.info = func(context.Context, string, string) (pan.FileInfo, error) {
		return pan.FileInfo{}, &domain.HTTPError{Source: "sensitive-upstream", StatusCode: 503}
	}
	authorizeLife(t, svc, client.accountID)
	result, err := svc.SyncNow(ctx)
	if err != nil || result.Failed != 1 || len(f.tasksOfType(t, "scan")) != 0 {
		t.Fatalf("partial match committed: %+v, %v", result, err)
	}
	if strings.Contains(logs.String(), "sensitive-upstream") || !strings.Contains(logs.String(), "查询文件详情") ||
		!strings.Contains(logs.String(), `"event_type":6`) || !strings.Contains(logs.String(), `"http_status":503`) {
		t.Fatal("missing diagnostic fields or leaked upstream error")
	}
	if next, err := svc.SyncNow(ctx); err != nil || next.Deferred != 1 {
		t.Fatalf("backoff ignored: %+v %v", next, err)
	}
	authorizeLife(t, svc, client.accountID)
	client.events = nil
	if _, err := svc.SyncNow(ctx); err != nil || len(client.cursors) != 2 || client.cursors[0] != client.cursors[1] {
		t.Fatalf("lost failed batch: %v", err)
	}
}

func TestLifeRootUploadSkipsOtherFilesAndSubtrees(t *testing.T) {
	ctx := t.Context()
	f, client, svc := importedEvents(t)
	f.drive.addDirectory("11", "30", "Unrelated")
	f.drive.addFile("101", "11", "nested.mp4", 1, []byte("x"))
	f.drive.addFile("102", "30", "unrelated.mp4", 1, []byte("x"))
	f.drive.addFile("103", "30", "new.mp4", 1, []byte("x"))
	f.drive.addFile("104", "30", "new.nfo", 3, []byte("nfo"))
	client.events = []pan.LifeEvent{{Type: 2, FileID: "103", ParentID: "30", FileName: "new.mp4"}}
	authorizeLife(t, svc, client.accountID)
	if err := svc.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	f.runQueue(t)
	if got := f.store.Client.File.Query().OnlyX(ctx).FileID; got != "103" {
		t.Fatal(got)
	}
	if _, err := os.Stat(filepath.Join(f.embyDir, "Imported/new.nfo")); err != nil {
		t.Fatal(err)
	}
}

func TestLifeScanCooldownSkipsOnlyThrottledAccount(t *testing.T) {
	ctx := t.Context()
	f, client, svc := importedEvents(t)
	f.drive.addDirectory("11", "30", "Film")
	client.events = []pan.LifeEvent{{Type: 17, FileID: "11"}}
	authorizeLife(t, svc, client.accountID)
	if err := svc.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	queue := f.tasks.Queue()
	kinds := []tasks.Kind{tasks.KindScan}
	job, err := queue.Claim(ctx, kinds)
	if err != nil || job == nil {
		t.Fatal(err)
	}
	enqueue := func(account string) int {
		p, err := tasks.EncodePayload(domain.ScanPayload{Source: domain.LibrarySource{AccountID: account}})
		if err != nil {
			t.Fatal(err)
		}
		return f.store.Client.Task.Create().SetType("scan").SetPayload(p).SaveX(ctx).ID
	}
	a := enqueue(client.accountID)
	for range 3 {
		enqueue(client.accountID)
	}
	b := enqueue(client.accountID)
	stubOf(t, f.driveService).list = func(context.Context, string, string, int, int) (pan.FilePage, error) {
		return pan.FilePage{}, pan.NewRateLimitError("limited")
	}
	err = f.library.Scan(ctx, *job)
	if !domain.IsKind(err, domain.KindRateLimited) {
		t.Fatal(err)
	}
	session, openErr := f.driveService.OpenSource(ctx, domain.LibrarySource{AccountID: client.accountID, Directory: domain.LibraryDirectory{ID: "30"}})
	if openErr != nil {
		t.Fatal(openErr)
	}
	if _, readErr := session.Info(ctx, "11"); !domain.IsKind(readErr, domain.KindRateLimited) {
		t.Fatal("active reader bypassed cooldown")
	}
	if err := queue.Finish(ctx, job.ID, err); err != nil {
		t.Fatal(err)
	}
	later := enqueue(client.accountID)
	other := enqueue("another")
	newQueue := tasks.NewService(f.store.Client, tasks.NewRegistry()).Queue()
	next, err := newQueue.Claim(ctx, kinds)
	if err != nil || next == nil || next.ID != other {
		t.Fatalf("other account blocked: %v %v", next, err)
	}
	for _, id := range []int{a, b, later} {
		task := f.store.Client.Task.GetX(ctx, id)
		if task.RetryAt == nil || time.Until(*task.RetryAt) < 59*time.Minute || task.RetryCount != 0 {
			t.Fatalf("incorrect cooldown for %d", id)
		}
	}
	if !f.store.Client.Task.GetX(ctx, a).RetryAt.Before(*f.store.Client.Task.GetX(ctx, b).RetryAt) {
		t.Fatal("simultaneous retries")
	}
	authorizeLife(t, svc, client.accountID)
	if err := svc.Poll(ctx); err != nil || len(client.cursors) != 1 {
		t.Fatal("cooldown bypassed by monitor")
	}
}

func TestLifeFolderRemovalUsesSnapshotAndSurvivesRecreation(t *testing.T) {
	ctx := t.Context()
	f, client, svc := importedEvents(t)
	poll := func(event pan.LifeEvent) {
		t.Helper()
		client.events = []pan.LifeEvent{event}
		authorizeLife(t, svc, client.accountID)
		if err := svc.Poll(ctx); err != nil {
			t.Fatal(err)
		}
	}
	f.drive.addDirectory("40", "30", "Group")
	f.drive.addDirectory("41", "40", "Child")
	f.drive.addFile("80", "41", "old.mp4", 1, []byte("x"))
	f.drive.addFile("81", "41", "poster.jpg", 1, []byte("y"))
	poll(pan.LifeEvent{Type: 17, FileID: "40", ParentID: "30", DirectoryName: "Group"})
	f.runQueue(t)
	if f.store.Client.File.Query().OnlyX(ctx).FileID != "80" {
		t.Fatal("missing initial file")
	}
	f.drive.dirs = map[string]fakeDirectory{"0": {}, "30": {parentID: "0", name: "Imported"}}
	f.drive.files = map[string]pan.File{}
	poll(pan.LifeEvent{Type: 22, FileID: "40", ParentID: "30", DirectoryName: "Group"})
	f.drive.addDirectory("42", "30", "Group")
	f.drive.addFile("82", "42", "new.mp4", 1, []byte("v"))
	poll(pan.LifeEvent{Type: 17, FileID: "42", ParentID: "30", DirectoryName: "Group"})
	if jobs := f.runQueue(t); len(jobs) != 1 {
		t.Fatalf("got %d tasks", len(jobs))
	}
	if f.store.Client.File.Query().OnlyX(ctx).FileID != "82" {
		t.Fatal("wrong file retained")
	}
	for _, name := range []string{"old.strm", "poster.jpg"} {
		if _, err := os.Stat(filepath.Join(f.embyDir, "Imported/Group/Child", name)); !os.IsNotExist(err) {
			t.Fatalf("old file %s remains", name)
		}
	}
	poll(pan.LifeEvent{Type: 22, FileID: "40", ParentID: "30", DirectoryName: "Group"})
	f.runQueue(t)
	if f.store.Client.File.Query().OnlyX(ctx).FileID != "82" {
		t.Fatal("late event removed replacement")
	}
}

func TestLifeSameStemAndRunningBatch(t *testing.T) {
	ctx := t.Context()
	f, client, svc := importedEvents(t)
	f.drive.addDirectory("11", "30", "Film")
	keep := f.drive.addFile("90", "11", "Film.mp4", 1, []byte("a"))
	f.drive.addFile("91", "11", "Film.ts", 1, []byte("b"))
	client.events = []pan.LifeEvent{{Type: 17, FileID: "11"}}
	authorizeLife(t, svc, client.accountID)
	if err := svc.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	queue := f.tasks.Queue()
	job, err := queue.Claim(ctx, []tasks.Kind{tasks.KindScan})
	if err != nil || job == nil {
		t.Fatal(err)
	}
	if err := f.library.Scan(ctx, *job); err != nil {
		t.Fatal(err)
	}
	f.drive.files = map[string]pan.File{"90": keep}
	client.events = []pan.LifeEvent{{Type: 22, FileID: "91", ParentID: "11", FileName: "Film.ts"}}
	authorizeLife(t, svc, client.accountID)
	if err := svc.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if err := queue.Finish(ctx, job.ID, nil); err != nil {
		t.Fatal(err)
	}
	if jobs := f.runQueue(t); len(jobs) != 1 {
		t.Fatalf("lost concurrent change %v", len(jobs))
	}
	names, err := filepath.Glob(filepath.Join(f.embyDir, "Imported/Film/*.strm"))
	if err != nil || len(names) != 1 || filepath.Base(names[0]) != "Film.strm" {
		t.Fatalf("stale names %v", names)
	}
}

func TestLifeOrdinaryRootAndDelayedDeletion(t *testing.T) {
	ctx := t.Context()
	f := newPipelineFixture(t)
	client := &lifeProvider{accountID: f.source.AccountID}
	svc := life.New(f.store.Client, client, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), f.driveService.Mounts, f.driveService.OpenSource, f.library.EnqueueEventScan)
	f.drive.addDirectory("12", "10", "untouched")
	f.drive.addFile("99", "12", "unrelated.mp4", 10, []byte("other"))
	f.drive.addFile("90", "10", "new.mp4", 10, []byte("v"))
	f.drive.addFile("91", "10", "sibling.mp4", 10, []byte("v"))
	stubOf(t, f.driveService).list = func(context.Context, string, string, int, int) (pan.FilePage, error) {
		t.Fatal("single video change listed a directory")
		return pan.FilePage{}, nil
	}
	client.events = []pan.LifeEvent{{Type: 2, FileID: "90", ParentID: "10"}}
	authorizeLife(t, svc, client.accountID)
	if err := svc.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	f.runQueue(t)
	row := f.store.Client.File.Query().OnlyX(ctx)
	if row.FileID != "90" {
		t.Fatal("scanned unrelated files")
	}
	client.events = []pan.LifeEvent{{Type: 22, FileID: "90", ParentID: "10"}}
	authorizeLife(t, svc, client.accountID)
	if err := svc.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	row.Update().SetPath("/Movies/untouched/new.mp4").SetParentID("12").ExecX(ctx)
	f.runQueue(t)
	if f.store.Client.File.Query().CountX(ctx) != 1 {
		t.Fatal("old event removed a reindexed file")
	}
	// Pre-migration rows may have no path. The known parent ID still scopes
	// their removal and must not stall the cursor for other mounts.
	row.Update().SetPath("").ExecX(ctx)
	client.events = []pan.LifeEvent{{Type: 22, FileID: "12", ParentID: "10", DirectoryName: "untouched"}}
	authorizeLife(t, svc, client.accountID)
	if err := svc.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	f.runQueue(t)
	if f.store.Client.File.Query().CountX(ctx) != 0 {
		t.Fatal("legacy child left behind")
	}
}

func TestLifeMoveNestedFolderOutOfMount(t *testing.T) {
	ctx := t.Context()
	f, client, svc := importedEvents(t)
	f.drive.addDirectory("40", "30", "Parent")
	f.drive.addDirectory("41", "40", "Child")
	f.drive.addFile("91", "41", "Film.mp4", 1, []byte("x"))
	for _, kind := range []int64{17, 6} {
		parent := "30"
		if kind == 6 {
			parent = "0"
			f.drive.addDirectory("40", parent, "Parent")
		}
		client.events = []pan.LifeEvent{{Type: kind, FileID: "40", ParentID: parent, DirectoryName: "Parent"}}
		authorizeLife(t, svc, client.accountID)
		if err := svc.Poll(ctx); err != nil {
			t.Fatal(err)
		}
		if jobs := f.runQueue(t); len(jobs) != 1 {
			t.Fatalf("event %d: got %d jobs", kind, len(jobs))
		}
		_, err := os.Stat(filepath.Join(f.embyDir, "Imported/Parent/Child/Film.strm"))
		if kind == 17 && err != nil || kind == 6 && !os.IsNotExist(err) {
			t.Fatalf("event %d: export status %v", kind, err)
		}
	}
	if f.store.Client.File.Query().CountX(ctx) != 0 {
		t.Fatal("stale index after subtree moved out")
	}
}

func TestSyncNowTargetsOnlyChangedFolderAndRecoversGap(t *testing.T) {
	ctx := t.Context()
	f, client, svc := importedEvents(t)
	if result, err := svc.SyncNow(ctx); err != nil || result.Disabled != 1 || len(client.cursors) != 0 {
		t.Fatalf("disabled: %+v %v", result, err)
	}
	authorizeLife(t, svc, client.accountID)
	f.drive.addDirectory("31", "30", "Film")
	f.drive.addDirectory("32", "30", "Untouched")
	f.drive.addFile("303", "31", "Film.mp4", 1, []byte("v"))
	f.drive.addFile("304", "31", "Film.nfo", 3, []byte("old"))
	f.drive.addFile("305", "32", "Other.mp4", 1, []byte("v"))
	var listed []string
	stubOf(t, f.driveService).list = func(ctx context.Context, token, id string, offset, limit int) (pan.FilePage, error) {
		listed = append(listed, id)
		return f.drive.List(ctx, token, id, offset, limit)
	}
	if result, err := svc.SyncNow(ctx); err != nil || result.Checked != 1 || result.Changed != 0 || len(f.runQueue(t)) != 0 || len(listed) != 0 {
		t.Fatal("idle poll touched library", result, err)
	}
	client.events = []pan.LifeEvent{{Type: 2, FileID: "303", ParentID: "31", FileName: "Film.mp4", LifeCursor: pan.LifeCursor{Time: time.Now().Unix(), ID: 42}}}
	if result, err := svc.SyncNow(ctx); err != nil || result.Changed != 1 || result.Repairs != 0 {
		t.Fatal(result, err)
	}
	if jobs := f.runQueue(t); len(jobs) != 1 || fmt.Sprint(listed) != "[31]" {
		t.Fatalf("listed %v; jobs %d", listed, len(jobs))
	}
	if docs, err := f.library.ListTasks(ctx); err != nil || len(docs) != 1 || !docs[0].EventSync {
		t.Fatal("event workflow not identified", err)
	}
	client.events = nil
	client.err = pan.ErrLifeHistoryGap
	if result, err := svc.SyncNow(ctx); err != nil || result.Repairs != 1 || result.Changed != 0 {
		t.Fatal(result, err)
	}
	client.err = nil
	if result, err := svc.SyncNow(ctx); err != nil || result.Repairs != 0 || client.cursors[len(client.cursors)-1].ID != 0 {
		t.Fatal("gap was not reset", result, err)
	}
	if jobs := f.runQueue(t); len(jobs) != 1 || fmt.Sprint(listed) != "[31 30 31 32]" {
		t.Fatalf("repair %v", listed)
	}
	if err := f.tasks.SetLibraryPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	before := len(client.cursors)
	if _, err := svc.SyncNow(ctx); !domain.IsKind(err, domain.KindConflict) || len(client.cursors) != before {
		t.Fatal("pause bypassed", err)
	}
}

func TestPrescrapedScanPacesEveryPageAndRetry(t *testing.T) {
	ctx := t.Context()
	f, _, _ := importedEvents(t)
	var calls []string
	f.library = library.New(f.store.Client, f.driveService, f.tasks, f.images, library.Options{
		ExportManager: export.NewManager(export.Config{EmbyDir: f.embyDir, PublicURL: "http://127.0.0.1:8080"}),
		Pacing: func(context.Context) error {
			calls = append(calls, "pace")
			return nil
		},
	})
	f.drive.addFile("301", "30", "Film.mp4", 1, []byte("v"))
	f.drive.addFile("302", "30", "Film.nfo", 3, []byte("nfo"))
	retried := false
	stubOf(t, f.driveService).list = func(ctx context.Context, token, id string, offset, limit int) (pan.FilePage, error) {
		calls = append(calls, fmt.Sprint(offset))
		page, err := f.drive.List(ctx, token, id, offset, 1)
		if offset == 1 && !retried {
			page.Total++
			retried = true
		}
		return page, err
	}
	if _, err := f.library.StartTraversal(ctx, false); err != nil {
		t.Fatal(err)
	}
	f.runQueue(t)
	if fmt.Sprint(calls) != "[pace 0 pace 1 pace 0 pace 1]" || f.store.Client.File.Query().CountX(ctx) != 1 {
		t.Fatalf("unexpected page sequence or failed import: %v", calls)
	}
}

func TestPrescrapedScanHonorsPauseDuringCooldown(t *testing.T) {
	ctx := t.Context()
	f, _, _ := importedEvents(t)
	f.library = library.New(f.store.Client, f.driveService, f.tasks, f.images, library.Options{
		ExportManager: export.NewManager(export.Config{EmbyDir: f.embyDir, PublicURL: "http://127.0.0.1:8080"}),
		Pacing: func(ctx context.Context) error {
			return f.tasks.SetLibraryPaused(ctx, true)
		},
	})
	stubOf(t, f.driveService).list = func(context.Context, string, string, int, int) (pan.FilePage, error) {
		t.Fatal("requested a page after the library was paused")
		return pan.FilePage{}, nil
	}
	if _, err := f.library.StartTraversal(ctx, false); err != nil {
		t.Fatal(err)
	}
	f.runQueue(t)
	if status := f.store.Client.Task.Query().OnlyX(ctx).Status; status != task.StatusQueued {
		t.Fatalf("paused scan status = %v", status)
	}
}

func TestPrescrapedDiscoveryAndExplicitRepair(t *testing.T) {
	ctx := t.Context()
	f, client, svc := importedEvents(t)
	f.drive.addDirectory("31", "30", "Film")
	f.drive.addFile("301", "31", "Film.mp4", 1, []byte("v"))
	f.drive.addFile("302", "31", "Film.nfo", 3, []byte("one"))
	f.drive.addFile("303", "31", "poster.jpg", 3, []byte("img"))
	mounts, err := f.driveService.Mounts(ctx)
	if err != nil || len(mounts) != 1 {
		t.Fatal(err)
	}
	run := func() {
		t.Helper()
		if jobs := f.runQueue(t); len(jobs) != 1 {
			t.Fatalf("jobs %d", len(jobs))
		}
		records := f.tasksOfType(t, "scan")
		if records[len(records)-1].Status != "done" {
			t.Fatal("scan failed")
		}
	}
	if _, err := f.library.StartTraversal(ctx, false); err != nil {
		t.Fatal(err)
	}
	run()
	var listed []string
	stubOf(t, f.driveService).list = func(ctx context.Context, token, id string, offset, limit int) (pan.FilePage, error) {
		listed = append(listed, id)
		return f.drive.List(ctx, token, id, offset, limit)
	}
	f.drive.addDirectory("32", "30", "New")
	f.drive.addFile("304", "32", "Other.mp4", 1, []byte("v"))
	if _, err := f.library.EnqueueCatalogSync(ctx, mounts[0]); err != nil {
		t.Fatal(err)
	}
	run()
	if fmt.Sprint(listed) != "[30 32]" || f.store.Client.File.Query().CountX(ctx) != 2 {
		t.Fatal("discovery rescanned or pruned indexed files", listed)
	}
	dir := filepath.Join(f.embyDir, "Imported", "Film")
	check := func(name, want string) {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(data) != want {
			t.Fatalf("%s got %q: %v", name, data, err)
		}
	}
	check("Film.nfo", "one")
	authorizeLife(t, svc, client.accountID)
	client.events = []pan.LifeEvent{{Type: 2, FileID: "302", ParentID: "31", FileName: "Film.nfo", LifeCursor: pan.LifeCursor{Time: time.Now().Unix(), ID: 5}}}
	f.drive.addFile("302", "31", "Film.nfo", 3, []byte("two"))
	if _, err := svc.SyncNow(ctx); err != nil {
		t.Fatal(err)
	}
	run()
	check("Film.nfo", "two")
	if err := os.WriteFile(filepath.Join(dir, "Film.nfo"), []byte("custom"), 0644); err != nil {
		t.Fatal(err)
	}
	f.drive.addFile("302", "31", "Film.nfo", 3, []byte("new"))
	for _, name := range []string{"poster.jpg", "Film.strm"} {
		if err := os.Rename(filepath.Join(dir, name), filepath.Join(dir, name+".saved")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.library.StartTraversal(ctx, false); err != nil {
		t.Fatal(err)
	}
	run()
	check("Film.nfo", "custom")
	check("poster.jpg", "img")
	if _, err := os.Stat(filepath.Join(dir, "Film.strm")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.library.StartTraversal(ctx, true); err != nil {
		t.Fatal(err)
	}
	run()
	check("Film.nfo", "custom")
}

func TestGapRepairIgnoresStartedScansAndCannotBeNarrowed(t *testing.T) {
	ctx := t.Context()
	f, client, svc := importedEvents(t)
	authorizeLife(t, svc, client.accountID)
	first, err := f.library.StartTraversal(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	db := f.store.Client.Task
	partial, err := tasks.DecodePayload[domain.ScanPayload](db.GetX(ctx, first.ID).Payload)
	if err != nil {
		t.Fatal(err)
	}
	partial.ScanID = "interrupted"
	partial.Scan.Stage = "scanning"
	body, err := tasks.EncodePayload(partial)
	if err != nil {
		t.Fatal(err)
	}
	db.UpdateOneID(first.ID).SetPayload(body).ExecX(ctx)
	client.err = pan.ErrLifeHistoryGap
	for range 2 {
		res, err := svc.SyncNow(ctx)
		if err != nil || res.Repairs != 1 {
			t.Fatal(res, err)
		}
	}
	records := f.tasksOfType(t, "scan")
	if len(records) != 2 {
		t.Fatalf("expected prior scan and one fresh repair, got %d", len(records))
	}
	if _, err := f.library.EnqueueCatalogSync(ctx, partial.Source, task.StatusQueued); err != nil {
		t.Fatal(err)
	}
	for i, record := range records {
		after, err := tasks.DecodePayload[domain.ScanPayload](db.GetX(ctx, record.ID).Payload)
		if err != nil || !after.Recursive || after.FolderCatalog || after.Incremental || i == 0 && after.ScanID != "interrupted" {
			t.Fatalf("scan changed: %v %+v", err, after)
		}
	}
}

func TestPrescrapedDiscoveryRetriesMissingSidecars(t *testing.T) {
	ctx := t.Context()
	f, _, _ := importedEvents(t)
	f.drive.addDirectory("31", "30", "Group")
	f.drive.addDirectory("32", "31", "Film")
	f.drive.addFile("301", "32", "Film.mp4", 1, []byte("v"))
	f.drive.addFile("302", "32", "Film.nfo", 3, []byte("nfo"))
	mounts, err := f.driveService.Mounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stub := stubOf(t, f.driveService)
	stub.readMetadata = func(context.Context, string, string, int64) ([]byte, error) {
		return nil, errors.New("temporary read failure")
	}
	info, err := f.library.EnqueueCatalogSync(ctx, mounts[0], task.StatusQueued)
	if err != nil {
		t.Fatal(err)
	}
	f.runQueue(t)
	if f.store.Client.Task.GetX(ctx, info.ID).Status != task.StatusFailed {
		t.Fatal("failed download was hidden")
	}
	stub.readMetadata = f.drive.ReadMetadata
	if _, err := f.library.RetryTask(ctx, info.ID); err != nil {
		t.Fatal(err)
	}
	f.runQueue(t)
	if f.store.Client.Task.GetX(ctx, info.ID).Status != task.StatusDone {
		t.Fatal("retry failed")
	}
	data, err := os.ReadFile(filepath.Join(f.embyDir, "Imported/Group/Film/Film.nfo"))
	if err != nil || string(data) != "nfo" {
		t.Fatal("retry skipped nested sidecar", err)
	}
}

func TestMonitoredSourceSaveSkipsDiscovery(t *testing.T) {
	ctx := t.Context()
	f, client, svc := importedEvents(t)
	authorizeLife(t, svc, client.accountID)
	lib := library.New(f.store.Client, f.driveService, f.tasks, f.images, library.Options{Sources: f.driveService.Mounts, ExportManager: export.NewManager(export.Config{EmbyDir: f.embyDir, PublicURL: "http://localhost:8080"})})
	lib.SetEventMonitor(svc.MonitoredAccounts)
	if n, err := lib.StartIncrementalSync(ctx); err != nil || n != 1 {
		t.Fatal("missing initial discovery", n, err)
	}
	if n, err := lib.StartIncrementalSync(ctx); err != nil || n != 0 {
		t.Fatal("redundant discovery", n, err)
	}
	if len(f.tasksOfType(t, "scan")) != 1 {
		t.Fatal("extra task")
	}
}

func TestGapKeepsConfirmedDeletionsAndCursorAtomic(t *testing.T) {
	ctx := t.Context()
	f, client, svc := importedEvents(t)
	f.drive.addDirectory("31", "30", "Film")
	f.drive.addFile("301", "31", "Film.mp4", 1, []byte("v"))
	authorizeLife(t, svc, client.accountID)
	if _, err := f.library.StartTraversal(ctx, false); err != nil {
		t.Fatal(err)
	}
	f.runQueue(t)
	f.drive.files = map[string]pan.File{}
	client.err = pan.ErrLifeHistoryGap
	client.events = []pan.LifeEvent{{Type: 22, FileID: "301", ParentID: "31", LifeCursor: pan.LifeCursor{Time: time.Now().Unix(), ID: 45}}}
	failure := errors.New("could not enqueue repair")
	broken := life.New(f.store.Client, client, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), f.driveService.Mounts, f.driveService.OpenSource, func(ctx context.Context, tx *ent.Tx, source domain.LibrarySource, changes *domain.ScanChanges) (int, bool, error) {
		if changes == nil {
			return 0, false, failure
		}
		return f.library.EnqueueEventScan(ctx, tx, source, changes)
	})
	if _, err := broken.SyncNow(ctx); !errors.Is(err, failure) || len(f.runQueue(t)) != 0 {
		t.Fatal("partial gap was committed", err)
	}
	result, err := svc.SyncNow(ctx)
	if err != nil || result.Repairs != 1 || client.cursors[0] != client.cursors[1] {
		t.Fatal("cursor advanced before repair", result, err)
	}
	f.runQueue(t)
	if f.store.Client.File.Query().CountX(ctx) != 0 {
		t.Fatal("confirmed deletion deferred by full-scan threshold")
	}
	if _, err := os.Stat(filepath.Join(f.embyDir, "Imported/Film/Film.strm")); !os.IsNotExist(err) {
		t.Fatal("stale STRM after repair", err)
	}
	client.err = nil
	client.events = nil
	result, err = svc.SyncNow(ctx)
	if err != nil || result.Repairs != 0 || client.cursors[2].ID != 45 {
		t.Fatal("cursor not committed", result, err)
	}
}
