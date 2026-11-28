package offline

import (
	"context"
	"github.com/ppxb/miyabi/internal/pan"
	"testing"

	"github.com/ppxb/miyabi/internal/domain/download"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/ent/offlinedownload"
	"github.com/ppxb/miyabi/internal/ent/task"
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
