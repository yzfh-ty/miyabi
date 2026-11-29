package offline

import (
	"context"
	"errors"
	"testing"

	"github.com/ppxb/miyabi/internal/domain/download"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/ent/offlinedownload"
	"github.com/ppxb/miyabi/internal/ent/task"
	"github.com/ppxb/miyabi/internal/magnet"
	"github.com/ppxb/miyabi/internal/pan"
)

func TestOrganizeCompletionNeverCreatesScan(t *testing.T) {
	service, record, _, _ := offlineFixture(t)
	record = service.database.OfflineDownload.UpdateOne(record).SetRecovery(&download.Recovery{OrganizeTargetID: "20"}).SaveX(t.Context())
	baseline := service.database.Task.Query().Where(task.TypeEQ("scan")).CountX(t.Context())
	source, _, err := service.drive.Mount(t.Context(), record.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	// Unverified completion stays running for the organizer, never enters library.
	if err := ent.WithTx(t.Context(), service.database, func(tx *ent.Tx) error { return service.completeTask(t.Context(), tx, record, "task-folder", &source) }); err != nil {
		t.Fatal(err)
	}
	current := service.database.OfflineDownload.GetX(t.Context(), record.ID)
	if current.Status != offlinedownload.StatusRunning || current.ScanTaskID != 0 {
		t.Fatal("unverified organization marked done")
	}
	record.Recovery.Organized = true
	if err := ent.WithTx(t.Context(), service.database, func(tx *ent.Tx) error { return service.completeTask(t.Context(), tx, record, "task-folder", &source) }); err != nil {
		t.Fatal(err)
	}
	current = service.database.OfflineDownload.GetX(t.Context(), record.ID)
	if current.Status != offlinedownload.StatusDone || current.ScanTaskID != 0 || !current.Recovery.Organized {
		t.Fatal("organization not completed")
	}
	if service.database.Task.Query().Where(task.TypeEQ("scan")).CountX(t.Context()) != baseline {
		t.Fatal("organization queued media scan")
	}
}

func TestCancelCompletedOrganizeStopsMove(t *testing.T) {
	service, record, _, source := offlineFixture(t)
	state := &download.Recovery{OrganizeTargetID: "20", CurrentHash: record.Hash, Action: actionCancel}
	record = service.database.OfflineDownload.UpdateOne(record).SetRecovery(state).SaveX(t.Context())
	stubOf(t, service.drive).offlineTasks = func(context.Context, string, int) (pan.OfflinePage, error) {
		return pan.OfflinePage{PageCount: 1, Tasks: []pan.OfflineTask{{Hash: record.InfoHash, Status: pan.OfflineStatusDone, FileID: "folder"}}}, nil
	}
	sess, err := service.drive.OpenSource(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.removeCurrent(t.Context(), sess, record, state, nil); err != nil {
		t.Fatal(err)
	}
	current := service.database.OfflineDownload.GetX(t.Context(), record.ID)
	if current.Status != offlinedownload.StatusCancelled || current.Recovery.Action != "" {
		t.Fatal("cancel did not stop organize")
	}
}

func TestOrganizeProjectionTerminalStatus(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     offlinedownload.Status
		progress   int
		organized  bool
		phase      string
		processing bool
	}{
		{"failed-download", offlinedownload.StatusFailed, 20, false, "failed", false},
		{"failed-organize", offlinedownload.StatusFailed, 100, false, "failed", false},
		{"cancelled-download", offlinedownload.StatusCancelled, 20, false, "cancelled", false},
		{"cancelled-organize", offlinedownload.StatusCancelled, 100, false, "cancelled", false},
		{"cancelled-final-state", offlinedownload.StatusCancelled, 100, true, "cancelled", false},
		{"downloading", offlinedownload.StatusRunning, 20, false, "downloading", true},
		{"organizing", offlinedownload.StatusRunning, 100, false, "organizing", true},
		{"organized", offlinedownload.StatusDone, 100, true, "organized", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, record, _, source := offlineFixture(t)
			record = service.database.OfflineDownload.UpdateOne(record).SetStatus(tc.status).
				SetProgress(tc.progress).SetRecovery(&download.Recovery{OrganizeTargetID: "20", Organized: tc.organized}).SaveX(t.Context())
			item, err := service.submission(t.Context(), record, &source)
			if err != nil {
				t.Fatal(err)
			}
			if item.Phase != tc.phase || item.Processing != tc.processing || item.CanCancel != tc.processing || item.CanSwitch {
				t.Fatalf("organize projection: phase=%q processing=%v cancel=%v switch=%v", item.Phase, item.Processing, item.CanCancel, item.CanSwitch)
			}
		})
	}
}

func organizeMoveFailureFixture(t *testing.T) (*Service, *ent.OfflineDownload, *panStub, *int) {
	t.Helper()
	service, record, _, source := offlineFixture(t)
	record = service.database.OfflineDownload.UpdateOne(record).
		SetRecovery(&download.Recovery{OrganizeTargetID: "20"}).SaveX(t.Context())
	if err := service.drive.SetDownloadOnly(t.Context(), source.AccountID, true); err != nil {
		t.Fatal(err)
	}
	client := stubOf(t, service.drive)
	parent, moves := source.Directory.ID, 0
	client.list = func(_ context.Context, _ string, id string, _, _ int) (pan.FilePage, error) {
		return pan.FilePage{Path: []pan.Directory{{ID: "0"}, {ID: id}}}, nil
	}
	client.info = func(_ context.Context, _ string, id string) (pan.FileInfo, error) {
		if parent == "20" {
			return pan.FileInfo{}, errors.New("temporary move confirmation failure")
		}
		return pan.FileInfo{File: pan.File{ID: id, Name: "Original task folder", IsDirectory: true, ParentID: parent}}, nil
	}
	client.move = func(_ context.Context, _ string, id, target string) error {
		current := service.database.OfflineDownload.GetX(t.Context(), record.ID)
		if current.FileID != "task-folder" || current.Progress != 100 || current.Status != offlinedownload.StatusRunning {
			t.Error("remote move began without a durable completed-file checkpoint")
		}
		if id != "task-folder" || target != "20" {
			t.Error("organizer did not move the original task folder")
		}
		moves++
		parent = target
		return nil
	}
	sess, err := service.drive.OpenSource(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.updateTask(t.Context(), sess, record, pan.OfflineTask{Hash: record.InfoHash, Status: pan.OfflineStatusDone, FileID: "task-folder", Progress: 100}, magnet.Preferences{}); err == nil {
		t.Fatal("the simulated confirmation failure was lost")
	}
	current := service.database.OfflineDownload.GetX(t.Context(), record.ID)
	if current.FileID != "task-folder" || current.Progress != 100 || current.Recovery.Organized || current.Status != offlinedownload.StatusRunning {
		t.Fatalf("completed-file checkpoint was lost: status=%q progress=%v location=%q", current.Status, current.Progress, current.FileID)
	}
	client.info = func(_ context.Context, _ string, id string) (pan.FileInfo, error) {
		return pan.FileInfo{File: pan.File{ID: id, Name: "Original task folder", IsDirectory: true, ParentID: parent}}, nil
	}
	return service, current, client, &moves
}

func TestOrganizeCheckpointSurvivesRemoteTaskRemoval(t *testing.T) {
	service, record, client, moves := organizeMoveFailureFixture(t)
	queries := 0
	client.offlineTasks = func(context.Context, string, int) (pan.OfflinePage, error) {
		queries++
		return pan.OfflinePage{PageCount: 1}, nil
	}
	source, _, err := service.drive.Mount(t.Context(), record.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := service.drive.OpenSource(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.markMissing(t.Context(), sess, record); err != nil {
		t.Fatal(err)
	}
	if service.database.OfflineDownload.GetX(t.Context(), record.ID).Status != offlinedownload.StatusRunning {
		t.Fatal("a missing remote task invalidated a saved completed-file checkpoint")
	}
	service = New(service.database, service.catalogue, service.drive, service.tasks, service.library, service.metadata, service.submitTimeout)
	if err := service.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	current := service.database.OfflineDownload.GetX(t.Context(), record.ID)
	if current.Status != offlinedownload.StatusDone || !current.Recovery.Organized || current.ScanTaskID != 0 || *moves != 1 || queries != 0 {
		t.Fatalf("organize restart: status=%q organized=%v scans=%d moves=%d remote-queries=%d", current.Status, current.Recovery.Organized, current.ScanTaskID, *moves, queries)
	}
}

func TestOrganizeCheckpointIgnoresStaleProgress(t *testing.T) {
	service, record, _, moves := organizeMoveFailureFixture(t)
	source, _, err := service.drive.Mount(t.Context(), record.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := service.drive.OpenSource(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.updateTask(t.Context(), sess, record, pan.OfflineTask{Hash: record.InfoHash, Status: pan.OfflineStatusRunning, Progress: 10}, magnet.Preferences{}); err != nil {
		t.Fatal(err)
	}
	current := service.database.OfflineDownload.GetX(t.Context(), record.ID)
	if current.Status != offlinedownload.StatusDone || !current.Recovery.Organized || current.FileID != "task-folder" || *moves != 1 {
		t.Fatal("stale progress replaced a saved completion or repeated the move")
	}
}

func TestOrganizeAwaitingLocationIgnoresStaleState(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{{"running", pan.OfflineStatusRunning}, {"failed", pan.OfflineStatusFailed}} {
		t.Run(tc.name, func(t *testing.T) {
			service, record, _, source := offlineFixture(t)
			record = service.database.OfflineDownload.UpdateOne(record).
				SetRecovery(&download.Recovery{OrganizeTargetID: "20"}).SaveX(t.Context())
			if err := service.drive.SetDownloadOnly(t.Context(), source.AccountID, true); err != nil {
				t.Fatal(err)
			}
			sess, err := service.drive.OpenSource(t.Context(), source)
			if err != nil {
				t.Fatal(err)
			}
			client := stubOf(t, service.drive)
			parent, moves := source.Directory.ID, 0
			client.list = func(_ context.Context, _ string, id string, _, _ int) (pan.FilePage, error) {
				return pan.FilePage{Path: []pan.Directory{{ID: "0"}, {ID: id}}}, nil
			}
			client.info = func(_ context.Context, _ string, id string) (pan.FileInfo, error) {
				return pan.FileInfo{File: pan.File{ID: id, Name: "Original task folder", IsDirectory: true, ParentID: parent}}, nil
			}
			client.move = func(_ context.Context, _ string, id, target string) error {
				if id != "task-folder" || target != "20" {
					t.Error("stale state supplied an unconfirmed task folder")
				}
				moves++
				parent = target
				return nil
			}
			completed := pan.OfflineTask{Hash: record.InfoHash, Status: pan.OfflineStatusDone, Progress: 100}
			if err := service.updateTask(t.Context(), sess, record, completed, magnet.Preferences{}); err != nil {
				t.Fatal(err)
			}
			stale := pan.OfflineTask{Hash: record.InfoHash, Status: tc.status, Progress: 10, FileID: "unfinished-folder"}
			if err := service.updateTask(t.Context(), sess, record, stale, magnet.Preferences{}); err != nil {
				t.Fatal(err)
			}
			if err := service.markMissing(t.Context(), sess, record); err != nil {
				t.Fatal(err)
			}
			current := service.database.OfflineDownload.GetX(t.Context(), record.ID)
			if current.Status != offlinedownload.StatusRunning || current.Progress != 100 || current.FileID != "" ||
				!current.AwaitingLocation || current.Recovery.RemoteStatus != pan.OfflineStatusDone || moves != 0 {
				t.Fatalf("waiting location was regressed: status=%q progress=%v location=%q waiting=%v moves=%d", current.Status, current.Progress, current.FileID, current.AwaitingLocation, moves)
			}
			completed.FileID = "task-folder"
			if err := service.updateTask(t.Context(), sess, current, completed, magnet.Preferences{}); err != nil {
				t.Fatal(err)
			}
			current = service.database.OfflineDownload.GetX(t.Context(), record.ID)
			if current.Status != offlinedownload.StatusDone || !current.Recovery.Organized || current.FileID != "task-folder" ||
				current.AwaitingLocation || current.ScanTaskID != 0 || moves != 1 {
				t.Fatal("a confirmed output location did not finish the original folder move")
			}
		})
	}
}

func TestOrganizeFullProgressRequiresRemoteCompletion(t *testing.T) {
	service, record, _, source := offlineFixture(t)
	record = service.database.OfflineDownload.UpdateOne(record).SetProgress(100).
		SetRecovery(&download.Recovery{OrganizeTargetID: "20", RemoteStatus: pan.OfflineStatusRunning, Progress: 100}).SaveX(t.Context())
	sess, err := service.drive.OpenSource(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.updateTask(t.Context(), sess, record, pan.OfflineTask{Hash: record.InfoHash, Status: pan.OfflineStatusFailed}, magnet.Preferences{}); err != nil {
		t.Fatal(err)
	}
	if service.database.OfflineDownload.GetX(t.Context(), record.ID).Status != offlinedownload.StatusFailed {
		t.Fatal("100 percent progress alone was treated as a completed remote download")
	}
}
