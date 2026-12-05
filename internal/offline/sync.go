package offline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/domain/download"
	"github.com/ppxb/miyabi/internal/drive"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/ent/offlinedownload"
	"github.com/ppxb/miyabi/internal/magnet"
	"github.com/ppxb/miyabi/internal/pan"
)

type deferredCleanup struct {
	taskID int
	fileID string
}

// Sync polls active and pending 115 offline tasks for every mounted account and
// updates their state in the database. The scheduler runs syncs serially;
// per-magnet locks coordinate with submissions.
func (service *Service) Sync(ctx context.Context) error {
	sources, err := service.drive.Mounts(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, source := range sources {
		unlock, err := service.lockStaging(ctx, source.AccountID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		cleanups, err := service.syncSource(ctx, source)
		unlock()
		service.runDeferredCleanups(ctx, source, cleanups)
		if err != nil {
			// An account that is logged out or remounted is skipped until its
			// next poll instead of failing the whole cycle.
			if errors.Is(err, drive.ErrMediaDirectoryRequired) || errors.Is(err, drive.ErrSourceChanged) || errors.Is(err, pan.ErrUnauthorized) {
				continue
			}
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (service *Service) runDeferredCleanups(ctx context.Context, source domain.LibrarySource, cleanups []deferredCleanup) {
	for _, item := range cleanups {
		if item.fileID == "" || ctx.Err() != nil {
			continue
		}
		if service.cleanupOrganizedTask(ctx, source, item.taskID) {
			return
		}
	}
}

func (service *Service) syncSource(ctx context.Context, source domain.LibrarySource) ([]deferredCleanup, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sess, err := service.drive.OpenSource(ctx, source)
	if err != nil {
		if errors.Is(err, drive.ErrMediaDirectoryRequired) {
			return nil, nil
		}
		return nil, err
	}

	// Read preferences once per account and share them with recovery instead of
	// reading the setting again there.
	cfg, prefs, err := service.config(ctx)
	if err != nil {
		return nil, err
	}
	records, err := service.database.OfflineDownload.Query().Where(
		offlinedownload.AccountIDEQ(source.AccountID),
		offlinedownload.Or(offlinedownload.StatusEQ(offlinedownload.StatusRunning),
			offlinedownload.And(offlinedownload.StatusEQ(offlinedownload.StatusFailed), offlinedownload.DirectoryIDIn(source.Directory.ID, source.OfflineDirectory().ID)),
			offlinedownload.And(offlinedownload.StatusEQ(offlinedownload.StatusDone),
				offlinedownload.DirectoryIDIn(source.Directory.ID, source.OfflineDirectory().ID), offlinedownload.ScanTaskIDEQ(0),
				offlinedownload.Or(offlinedownload.FileIDNEQ(""), offlinedownload.AwaitingLocationEQ(true))))).
		Order(ent.Desc(offlinedownload.FieldID)).All(ctx)
	if err != nil {
		return nil, fmt.Errorf("load offline tasks: %w", err)
	}
	if len(records) == 0 {
		return nil, service.recoverSource(ctx, source, cfg, prefs, &remoteTaskCache{})
	}

	var cleanups []deferredCleanup
	enqueueCleanup := func(taskID int, fileID string) {
		cleanups = append(cleanups, deferredCleanup{taskID: taskID, fileID: fileID})
	}
	now := service.now()
	wanted := make(map[string]*ent.OfflineDownload)
	seen := make(map[string]bool)
	var syncErrors []error
	for _, record := range records {
		if record.Status == offlinedownload.StatusFailed && (!cfg.AutoSwitch ||
			record.Recovery != nil && (record.Recovery.Exhausted || now.Before(record.Recovery.RestartAt) || now.Before(record.Recovery.RetryAt))) {
			continue
		}
		if record.Recovery != nil && record.Recovery.Organized {
			continue
		}
		if record.Recovery != nil && record.Recovery.Action != "" {
			continue
		}
		hash := strings.ToLower(record.Hash)
		if seen[hash] {
			continue
		}
		seen[hash] = true
		if record.FileID != "" && (record.Status == offlinedownload.StatusDone ||
			record.Recovery != nil && record.Recovery.OrganizeTargetID != "" && record.Progress >= 100) {
			if err := service.updateTaskWithCleanup(ctx, sess, record, pan.OfflineTask{Status: pan.OfflineStatusDone, FileID: record.FileID, Hash: record.InfoHash}, prefs, enqueueCleanup); err != nil {
				syncErrors = append(syncErrors, err)
			}
			continue
		}
		wanted[strings.ToLower(record.InfoHash)] = record
	}

	cache := &remoteTaskCache{}
	if len(wanted) > 0 {
		page := 0
		needComplete := false
		if err := drive.WalkOfflinePages(ctx, func(page int) (pan.OfflinePage, error) {
			return sess.OfflineTasks(ctx, page)
		}, func(remote pan.OfflinePage) (bool, error) {
			page++
			for _, download := range remote.Tasks {
				cache.record(download)
				if _, ok := wanted[strings.ToLower(download.Hash)]; ok && download.CanRestart && cfg.AutoSwitch {
					needComplete = true
				}
			}
			if page >= remote.PageCount {
				cache.markComplete()
			}
			for _, download := range remote.Tasks {
				if err := ctx.Err(); err != nil {
					return false, err
				}
				key := strings.ToLower(download.Hash)
				record, ok := wanted[key]
				if !ok {
					continue
				}
				// A task we found is never missing, even if its update fails.
				// Keep syncing other tasks and retry this one on the next poll.
				delete(wanted, key)
				if err := service.updateTaskWithCleanup(ctx, sess, record, download, prefs, enqueueCleanup); err != nil {
					if errors.Is(err, drive.ErrSourceChanged) || errors.Is(err, pan.ErrUnauthorized) {
						return false, err
					}
					syncErrors = append(syncErrors, err)
				}
			}
			return len(wanted) > 0 || needComplete, nil
		}); err != nil {
			// Do not mark unseen tasks missing after an incomplete listing.
			return cleanups, errors.Join(append(syncErrors, fmt.Errorf("sync 115 offline tasks: %w", err))...)
		}
	}

	for _, record := range wanted {
		if record.Status == offlinedownload.StatusFailed {
			continue
		}
		if err := service.markMissing(ctx, sess, record); err != nil {
			syncErrors = append(syncErrors, err)
		}
	}
	if err := service.recoverSource(ctx, source, cfg, prefs, cache); err != nil {
		syncErrors = append(syncErrors, err)
	}
	return cleanups, errors.Join(syncErrors...)
}

// currentMountFor returns the account's currently stored mount when it still
// matches the download's directory, so a targeted scan is only queued while the
// task's own source is mounted.
func (service *Service) currentMountFor(ctx context.Context, record *ent.OfflineDownload) (*domain.LibrarySource, error) {
	source, ok, err := service.drive.Mount(ctx, record.AccountID)
	if err != nil {
		return nil, err
	}
	if !ok || source.Directory.ID != record.DirectoryID {
		return nil, nil
	}
	return &source, nil
}

// updateTask applies a 115 offline remote task state to a local offline task.
// The caller has already matched the remote task to the record by info hash.
func (service *Service) updateTask(ctx context.Context, sess drive.Session, record *ent.OfflineDownload, remote pan.OfflineTask, prefs magnet.Preferences) error {
	return service.updateTaskWithCleanup(ctx, sess, record, remote, prefs, nil)
}

func (service *Service) updateTaskWithCleanup(ctx context.Context, sess drive.Session, record *ent.OfflineDownload, remote pan.OfflineTask, prefs magnet.Preferences, deferCleanup func(taskID int, fileID string)) error {
	unlock, err := service.lockTask(ctx, record.ID)
	if err != nil {
		return err
	}
	defer unlock()

	observedHash, observedInfoHash := record.Hash, record.InfoHash
	record, err = service.database.OfflineDownload.Get(ctx, record.ID)
	if err != nil {
		return err
	}
	if record.Hash != observedHash || record.InfoHash != observedInfoHash {
		return nil
	}
	if record.Status == offlinedownload.StatusCancelled || record.Status == offlinedownload.StatusFailed && (record.Recovery == nil || record.Recovery.RestartAt.IsZero()) {
		return nil
	}
	if record.Recovery != nil && record.Recovery.Action != "" {
		return nil
	}
	if record.Recovery != nil && record.Recovery.Organized {
		if !record.Recovery.StagingCleaned && record.FileID != "" && record.DirectoryID == sess.Source().OfflineDirectory().ID {
			if deferCleanup != nil {
				deferCleanup(record.ID, record.FileID)
			} else if cleanupErr := service.drive.CleanupOrganizedTask(ctx, sess.Source(), record.FileID); cleanupErr != nil {
				slog.WarnContext(ctx, "retry cleanup organized 115 staging folder", "account_id", record.AccountID, "file_id", record.FileID, "error", cleanupErr)
			} else if err := service.markStagingCleaned(ctx, record.ID); err != nil {
				slog.WarnContext(ctx, "mark organized 115 staging folder cleaned", "task_id", record.ID, "error", err)
			}
		}
		return nil
	}
	// A saved remote completion is authoritative while its location is pending.
	if record.Recovery != nil && record.Recovery.OrganizeTargetID != "" && record.Progress >= 100 &&
		(record.FileID != "" || record.Recovery.RemoteStatus == pan.OfflineStatusDone) {
		if record.FileID != "" || remote.Status != pan.OfflineStatusDone {
			remote.FileID = record.FileID
		}
		remote.Status = pan.OfflineStatusDone
	}
	plan, err := service.completedFailedOutput(ctx, sess, record, record.Recovery, remote)
	if err != nil {
		return err
	}
	if len(plan) > 0 {
		record.Recovery.OrganizeFiles = plan
		remote.Status = pan.OfflineStatusDone
	}
	// Save the completion and any stable output ID before the remote move. Restart
	// recovery can verify its location after 115 removes the completed offline task.
	var organizedFiles []pan.File
	if record.Recovery != nil && record.Recovery.OrganizeTargetID != "" && remote.Status == pan.OfflineStatusDone {
		changed := record.Status != offlinedownload.StatusRunning || record.Progress != 100 || record.FileID != remote.FileID
		record.Recovery = recovery(record, prefs)
		record.Recovery.RemoteStatus, record.Recovery.Progress = pan.OfflineStatusDone, 100
		if err := sess.CommitAccount(ctx, func(tx *ent.Tx) error {
			return service.completeTask(ctx, tx, record, remote.FileID, nil)
		}); err != nil {
			return fmt.Errorf("save completed organize location: %w", err)
		}
		if changed {
			service.tasks.NotifyOfflineChanged()
		}
		if remote.FileID == "" {
			return service.database.OfflineDownload.UpdateOneID(record.ID).SetError("115 尚未提供下载位置，等待下次检查").Exec(ctx)
		}
		if record.DirectoryID != sess.Source().OfflineDirectory().ID {
			return drive.ErrSourceChanged
		}
		if len(record.Recovery.OrganizeFiles) == 0 {
			plan, err := service.drive.PlanOrganizeOffline(ctx, sess.Source(), remote.FileID, record.Recovery.OrganizeTargetID, record.Code)
			if err != nil {
				return service.organizeFailure(ctx, record, err)
			}
			record.Recovery.OrganizeFiles = plan
			if err := sess.CommitAccount(ctx, func(tx *ent.Tx) error {
				return tx.OfflineDownload.UpdateOneID(record.ID).SetRecovery(record.Recovery).Exec(ctx)
			}); err != nil {
				return err
			}
		}
		organizedFiles, err = service.drive.OrganizeOffline(ctx, sess.Source(), record.Recovery.OrganizeTargetID, record.Code, record.Recovery.OrganizeFiles)
		if err != nil {
			return service.organizeFailure(ctx, record, err)
		}
		record.Recovery.Organized = true
	}
	notify := false
	scrapesQueued := 0
	err = sess.CommitAccount(ctx, func(tx *ent.Tx) error {
		current, err := tx.OfflineDownload.Get(ctx, record.ID)
		if err != nil {
			return err
		}
		// A remote page may have started loading before another completion
		// committed. Never regress terminal state or overwrite indexed files.
		if current.Hash != record.Hash || current.InfoHash != record.InfoHash ||
			current.Status == offlinedownload.StatusCancelled || current.Status == offlinedownload.StatusFailed && (current.Recovery == nil || current.Recovery.RestartAt.IsZero()) || current.Status == offlinedownload.StatusDone && remote.Status != pan.OfflineStatusDone {
			return nil
		}
		if current.Recovery != nil && current.Recovery.Action != "" {
			return nil
		}
		status := offlinedownload.StatusRunning
		switch remote.Status {
		case pan.OfflineStatusWaiting, pan.OfflineStatusRunning:
		case pan.OfflineStatusDone:
			if current.Status == offlinedownload.StatusDone && (current.ScanTaskID != 0 ||
				current.FileID == "" && remote.FileID == "") {
				return nil
			}
			notify = true
			var scanSource *domain.LibrarySource
			if record.Recovery != nil && record.Recovery.Organized {
				current.Recovery = record.Recovery
				n, err := service.indexOrganizedFiles(ctx, tx, current, sess.Source(), organizedFiles)
				if err != nil {
					return err
				}
				scrapesQueued = n
			} else {
				// Resolved lazily for completions instead of once per synced
				// record: the directory may have been replaced since the poll
				// began, so the current mount must be confirmed at completion.
				scanSource, err = service.currentMountFor(ctx, record)
				if err != nil {
					return err
				}
			}
			return service.completeTask(ctx, tx, current, remote.FileID, scanSource)
		case pan.OfflineStatusFailed:
			status = offlinedownload.StatusFailed
		default:
			return fmt.Errorf("115 returned unknown offline status %d", remote.Status)
		}
		state := recovery(current, prefs)
		now, progress := service.now(), rawProgress(remote)
		if remote.ProgressUnknown {
			progress, remote.Progress = state.Progress, current.Progress
		}
		reset := remote.ProgressUnknown || state.ObservedAt.IsZero() || now.Sub(state.ObservedAt) > observationGap ||
			progress != state.Progress || remote.Status != state.RemoteStatus
		if reset {
			state.ProgressAt, state.Stalled = now, false
		}
		state.ObservedAt, state.Progress, state.RemoteStatus = now, progress, remote.Status
		update := tx.OfflineDownload.UpdateOneID(current.ID).SetStatus(status).SetProgress(remote.Progress).SetRecovery(state)
		if current.Recovery != nil && progress > current.Recovery.Progress && status == offlinedownload.StatusRunning {
			state.RetryAt, state.Failures = time.Time{}, 0
			update.ClearError()
		}
		if status == offlinedownload.StatusFailed {
			update.SetError("网盘离线下载失败，请在网盘客户端查看原因")
		}
		notify = current.Status != status || current.Progress != remote.Progress || current.Recovery != nil &&
			(current.Recovery.Stalled != state.Stalled || current.Recovery.RemoteStatus != state.RemoteStatus ||
				current.Error != nil && progress > current.Recovery.Progress)
		// Nothing but the observation time changed and the persisted one is
		// still fresh: skip the write instead of rewriting every running task
		// on each sync tick. Observation is refreshed at observationRefresh so
		// recoverSource keeps trusting ProgressAt.
		if !reset && status == current.Status && remote.Progress == current.Progress &&
			current.Recovery != nil && now.Sub(current.Recovery.ObservedAt) < observationRefresh {
			return nil
		}
		return update.Exec(ctx)
	})
	if err != nil {
		return fmt.Errorf("update offline task %d: %w", record.ID, err)
	}
	if notify {
		service.tasks.NotifyOfflineChanged()
		if len(organizedFiles) > 0 {
			service.tasks.NotifyLibraryChanged()
		}
	}
	if scrapesQueued > 0 {
		service.tasks.WakePool()
	}
	if record.Recovery != nil && record.Recovery.Organized && remote.FileID != "" {
		if deferCleanup != nil {
			deferCleanup(record.ID, remote.FileID)
		} else if cleanupErr := service.drive.CleanupOrganizedTask(ctx, sess.Source(), remote.FileID); cleanupErr != nil {
			slog.WarnContext(ctx, "cleanup organized 115 staging folder", "account_id", record.AccountID, "file_id", remote.FileID, "error", cleanupErr)
		} else if err := service.markStagingCleaned(ctx, record.ID); err != nil {
			slog.WarnContext(ctx, "mark organized 115 staging folder cleaned", "task_id", record.ID, "error", err)
		}
	}
	return nil
}

// A failed task can still have complete media. Use only the output ID from
// that task in its current staging directory, never a folder name guess.
func (service *Service) completedFailedOutput(ctx context.Context, sess drive.Session, record *ent.OfflineDownload, state *download.Recovery, remote pan.OfflineTask) ([]download.OrganizeFile, error) {
	source := sess.Source()
	if remote.Status != pan.OfflineStatusFailed || remote.FileID == "" || state == nil || state.OrganizeTargetID == "" || !taskMatchesSource(record, &source) ||
		(remote.DirectoryID != "" && remote.DirectoryID != record.DirectoryID) {
		return nil, nil
	}
	plan, err := service.drive.PlanCompletedOfflineOutput(ctx, source, remote.FileID, state.OrganizeTargetID, record.Code)
	if errors.Is(err, pan.ErrNotFound) || errors.Is(err, drive.ErrNoOrganizeVideos) {
		return nil, nil
	}
	return plan, err
}

func (service *Service) markMissing(ctx context.Context, sess drive.Session, record *ent.OfflineDownload) error {
	unlock, err := service.lockTask(ctx, record.ID)
	if err != nil {
		return err
	}
	defer unlock()

	changed := false
	err = sess.CommitAccount(ctx, func(tx *ent.Tx) error {
		current, err := tx.OfflineDownload.Get(ctx, record.ID)
		if err != nil {
			return err
		}
		if current.Hash != record.Hash || current.InfoHash != record.InfoHash || current.Recovery != nil && current.Recovery.Action != "" {
			return nil
		}
		if current.Recovery != nil && current.Recovery.OrganizeTargetID != "" && current.Progress >= 100 &&
			(current.FileID != "" || current.Recovery.RemoteStatus == pan.OfflineStatusDone) {
			return nil
		}
		update := tx.OfflineDownload.UpdateOneID(current.ID)
		switch current.Status {
		case offlinedownload.StatusRunning:
			update.SetStatus(offlinedownload.StatusFailed).SetError("网盘中未找到该任务，请在网盘客户端确认下载结果")
		case offlinedownload.StatusDone:
			if !current.AwaitingLocation || current.FileID != "" || current.ScanTaskID != 0 {
				return nil
			}
			update.SetAwaitingLocation(false).SetError("网盘已完成下载，但任务记录已移除，无法获取文件位置，请扫描媒体目录确认下载结果")
		default:
			return nil
		}
		changed = true
		return update.Exec(ctx)
	})
	if err == nil && changed {
		service.tasks.NotifyOfflineChanged()
	}
	return err
}

// Completion and targeted scan creation are one transaction. Never merge into
// a running scan: it might already have passed the newly downloaded directory.
func (service *Service) completeTask(ctx context.Context, tx *ent.Tx, record *ent.OfflineDownload, fileID string, scanSource *domain.LibrarySource) error {
	if record.Status == offlinedownload.StatusDone && record.FileID != "" {
		fileID = record.FileID
	}
	if record.Recovery != nil && record.Recovery.OrganizeTargetID != "" && !record.Recovery.Organized {
		state := recovery(record, record.Recovery.Preferences)
		state.Action, state.NextHash, state.Reason = "", "", ""
		state.SubmissionStarted, state.RemovalStarted, state.Stalled, state.Exhausted = false, false, false, false
		state.RetryAt, state.Failures = time.Time{}, 0
		state.RestartAt, state.RestartAttempts = time.Time{}, 0
		state.RemoteStatus, state.Progress = pan.OfflineStatusDone, 100
		return tx.OfflineDownload.UpdateOneID(record.ID).SetStatus(offlinedownload.StatusRunning).
			SetProgress(100).SetFileID(fileID).SetAwaitingLocation(fileID == "").SetRecovery(state).ClearError().Exec(ctx)
	}
	scanID := record.ScanTaskID
	if record.Recovery != nil && record.Recovery.OrganizeTargetID != "" {
		scanSource = nil
	}
	if fileID != "" && scanID == 0 && scanSource != nil &&
		scanSource.Directory.ID == record.DirectoryID && scanSource.AccountID == record.AccountID {
		var err error
		scanID, err = service.library.EnqueueTargetedScan(ctx, tx, *scanSource, fileID, record.ID, record.Code)
		if err != nil {
			return err
		}
	}
	update := tx.OfflineDownload.UpdateOneID(record.ID).SetStatus(offlinedownload.StatusDone).
		SetProgress(100).ClearError().SetFileID(fileID).SetFileIds(record.FileIds).SetAwaitingLocation(fileID == "").SetScanTaskID(scanID)
	if record.Recovery != nil {
		state := recovery(record, record.Recovery.Preferences)
		state.Action, state.NextHash, state.Reason = "", "", ""
		if state.OrganizeTargetID != "" {
			state.Organized = true
		}
		state.Stalled, state.Exhausted = false, false
		state.RestartAt, state.RestartAttempts = time.Time{}, 0
		state.RemoteStatus, state.Progress = pan.OfflineStatusDone, 100
		update.SetRecovery(state)
	}
	return update.Exec(ctx)
}
