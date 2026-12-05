package offline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"path/filepath"
	"slices"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"

	"github.com/ppxb/miyabi/internal/codeid"
	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/domain/download"
	"github.com/ppxb/miyabi/internal/drive"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/ent/file"
	"github.com/ppxb/miyabi/internal/ent/movie"
	"github.com/ppxb/miyabi/internal/ent/offlinedownload"
	"github.com/ppxb/miyabi/internal/ent/setting"
	"github.com/ppxb/miyabi/internal/export"
	"github.com/ppxb/miyabi/internal/pan"
)

// stagingCheckpoint persists the per-code move plans before any cloud change so
// a crash between planning, moving, and indexing can be resumed. Each group is
// Successful files leave the plan only after indexing. Permanently rejected
// identities remain recorded so later discovery cannot silently renumber them.
type stagingCheckpoint struct {
	Source         domain.LibrarySource               `json:"source"`
	Plans          map[string][]download.OrganizeFile `json:"plans"`
	Rejected       map[string][]download.OrganizeFile `json:"rejected,omitempty"`
	PendingCleanup []string                           `json:"pending_cleanup,omitempty"`
}

func stagingCheckpointKey(accountID string) string {
	return "offline.staging_index." + accountID
}

func sameStagingSource(a, b domain.LibrarySource) bool {
	return a.AccountID == b.AccountID &&
		a.Directory.ID == b.Directory.ID &&
		a.OfflineDirectory().ID == b.OfflineDirectory().ID
}

// organizeStagingSources scans each mounted 115 source's staging directory and
// organizes any qualifying videos that were placed there outside a tracked
// offline download. It indexes the moved files directly so a later scrape or
// library refresh sees them without scheduling an automatic scan.
func (s *Service) organizeStagingSources(ctx context.Context) error {
	sources, err := s.stagingSources(ctx)
	if err != nil {
		return err
	}
	return s.organizeSources(ctx, sources, nil)
}

func (s *Service) OrganizeStagingSource(ctx context.Context, source domain.LibrarySource, roots map[string]bool) error {
	return s.organizeSources(ctx, []domain.LibrarySource{source}, roots)
}

func (s *Service) organizeSources(ctx context.Context, sources []domain.LibrarySource, roots map[string]bool) error {
	var errs []error
	for _, source := range sources {
		if source.DownloadDirectory == nil || source.DownloadDirectory.ID == source.Directory.ID {
			continue
		}
		// Clean up already-organized task folders without holding the account
		// staging lock or being blocked by unrelated running downloads.
		s.cleanupOrganizedTasks(ctx, source)
		unlock, err := s.lockStaging(ctx, source.AccountID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		func() {
			defer unlock()
			checkpoint, found, err := database.LoadSetting[stagingCheckpoint](ctx, s.database, stagingCheckpointKey(source.AccountID))
			if err != nil {
				errs = append(errs, err)
				return
			}
			active, err := s.hasActiveDownloads(ctx, source)
			if err != nil {
				errs = append(errs, err)
				return
			}
			if active {
				return
			}
			cancelled, err := s.cancelledStagingOutputs(ctx, source)
			if err != nil {
				errs = append(errs, err)
				return
			}
			if found && sameStagingSource(checkpoint.Source, source) && (len(checkpoint.Plans) > 0 || len(checkpoint.PendingCleanup) > 0) {
				changed, err := s.excludeCancelledStaging(ctx, source, cancelled, checkpoint.Plans, &checkpoint.PendingCleanup)
				if err == nil && changed {
					err = s.saveStagingCheckpoint(ctx, checkpoint)
				}
				if err != nil {
					errs = append(errs, err)
					return
				}
			}
			if found && len(checkpoint.Plans) > 0 {
				var resumeCancelled []*ent.OfflineDownload
				if sameStagingSource(checkpoint.Source, source) {
					resumeCancelled = cancelled
				}
				checkpoint, err = s.resumeStagingPlansWithCancelled(ctx, checkpoint, resumeCancelled)
				if err != nil {
					errs = append(errs, err)
				}
				// Retryable or unpublished files keep their original names and
				// checkpoint. Permanent file conflicts do not block new arrivals.
				if len(checkpoint.Plans) > 0 || errors.Is(err, drive.ErrSourceChanged) || errors.Is(err, pan.ErrUnauthorized) {
					return
				}
			}
			if found && len(checkpoint.Plans) == 0 && (len(checkpoint.Rejected) > 0 || len(checkpoint.PendingCleanup) > 0) && !sameStagingSource(checkpoint.Source, source) {
				// Confirm source is still the active mount before discarding
				// rejections or pending cleanups from an older mount directory.
				if _, err := s.drive.OpenSource(ctx, source); err != nil {
					if !errors.Is(err, drive.ErrSourceChanged) && !errors.Is(err, pan.ErrUnauthorized) {
						errs = append(errs, err)
					}
					return
				}
				if err := deleteSetting(ctx, s.database, stagingCheckpointKey(source.AccountID)); err != nil {
					errs = append(errs, err)
					return
				}
				checkpoint = stagingCheckpoint{}
				found = false
			}
			if found && len(checkpoint.Plans) == 0 && len(checkpoint.PendingCleanup) > 0 {
				checkpoint, err = s.drainPendingCleanups(ctx, checkpoint, cancelled)
				if err != nil {
					if errors.Is(err, drive.ErrSourceChanged) || errors.Is(err, pan.ErrUnauthorized) {
						return
					}
					errs = append(errs, err)
				}
			}
			skipDirs, err := s.reservedStagingDirIDs(ctx, source)
			if err != nil {
				errs = append(errs, err)
				return
			}
			for id := range cancelledOutputIDs(cancelled, source.OfflineDirectory().ID) {
				skipDirs[id] = true
			}
			plans, err := s.drive.PlanStagingOrganizeFiltered(ctx, source, skipDirs, func(code string, file pan.File) bool {
				return cancelledDuringUpload(cancelled, code, file.UploadTime)
			}, roots)
			if err != nil {
				if errors.Is(err, drive.ErrSourceChanged) || errors.Is(err, pan.ErrUnauthorized) {
					return
				}
				errs = append(errs, err)
				return
			}
			if len(plans) == 0 {
				return
			}
			// Rejected files keep their original identities and final names.
			// Do not generate a new single-part name for a conflicting part of
			// an earlier batch, or append new parts to that incomplete movie.
			if found && len(checkpoint.Rejected) > 0 {
				if _, err := s.drive.OpenSource(ctx, checkpoint.Source); err != nil {
					errs = append(errs, err)
					return
				}
				ignoredIDs := make(map[string]bool)
				for code, rejected := range checkpoint.Rejected {
					delete(plans, code)
					for _, selected := range rejected {
						ignoredIDs[selected.ID] = true
					}
				}
				for code, plan := range plans {
					for _, selected := range plan {
						if ignoredIDs[selected.ID] {
							delete(plans, code)
							break
						}
					}
				}
			}
			if len(plans) == 0 {
				return
			}
			checkpoint = stagingCheckpoint{Source: source, Plans: plans, Rejected: checkpoint.Rejected, PendingCleanup: checkpoint.PendingCleanup}
			if err := database.SaveSetting(ctx, s.database, stagingCheckpointKey(source.AccountID), checkpoint); err != nil {
				errs = append(errs, err)
				return
			}
			if _, err := s.resumeStagingPlansWithCancelled(ctx, checkpoint, cancelled); err != nil {
				errs = append(errs, err)
				return
			}
		}()
	}
	return errors.Join(errs...)
}

// resumeStagingPlans indexes confirmed files and separates retries from rejects.
// Persisted names are never regenerated after partial success.
func (s *Service) resumeStagingPlans(ctx context.Context, checkpoint stagingCheckpoint) (stagingCheckpoint, error) {
	return s.resumeStagingPlansWithCancelled(ctx, checkpoint, nil)
}

func (s *Service) resumeStagingPlansWithCancelled(ctx context.Context, checkpoint stagingCheckpoint, cancelled []*ent.OfflineDownload) (stagingCheckpoint, error) {
	source, plans := checkpoint.Source, checkpoint.Plans
	remaining := make(map[string][]download.OrganizeFile, len(plans))
	rejected := make(map[string][]download.OrganizeFile, len(checkpoint.Rejected))
	for code, plan := range checkpoint.Rejected {
		rejected[code] = append([]download.OrganizeFile(nil), plan...)
	}
	for code, plan := range plans {
		remaining[code] = plan
	}
	moved := make(map[string][]pan.File)
	movedContainers := make(map[string]bool)
	var errs []error
	for code, plan := range plans {
		var pending []download.OrganizeFile
		videoFailed := false
		retryableVideoFailed := false
		for _, selected := range plan {
			if selected.Subtitle && videoFailed {
				if retryableVideoFailed {
					pending = append(pending, selected)
				}
				continue
			}
			files, err := s.drive.OrganizeOffline(ctx, source, source.Directory.ID, code, []download.OrganizeFile{selected})
			if err != nil {
				if selected.Subtitle && !errors.Is(err, drive.ErrSourceChanged) && !errors.Is(err, pan.ErrUnauthorized) {
					continue
				}
				errs = append(errs, err)
				if !selected.Subtitle {
					videoFailed = true
				}
				if !permanentOrganizeError(err) || errors.Is(err, drive.ErrSourceChanged) || errors.Is(err, pan.ErrUnauthorized) {
					if !selected.Subtitle {
						retryableVideoFailed = true
					}
					pending = append(pending, selected)
				} else {
					rejected[code] = append(rejected[code], selected)
				}
				continue
			}
			if len(files) > 0 {
				moved[code] = append(moved[code], files...)
			}
			if selected.ContainerID != "" {
				movedContainers[selected.ContainerID] = true
			}
		}
		if len(pending) > 0 {
			remaining[code] = pending
		} else {
			delete(remaining, code)
		}
	}
	if len(moved) > 0 {
		if err := s.indexStagingFiles(ctx, source, moved); err != nil {
			return checkpoint, errors.Join(append(errs, err)...)
		}
		s.tasks.NotifyLibraryChanged()
	}
	// Clean up emptied staging subdirectories whose files are all confirmed.
	// Persist pending container IDs before deleting so transient 115 failures or
	// restarts retry on the next pass instead of leaving junk behind.
	blockedContainers := make(map[string]bool)
	for _, group := range remaining {
		for _, item := range group {
			if item.ContainerID != "" {
				blockedContainers[item.ContainerID] = true
			}
		}
	}
	for _, group := range rejected {
		for _, item := range group {
			if item.ContainerID != "" {
				blockedContainers[item.ContainerID] = true
			}
		}
	}
	cleanupSet := make(map[string]bool, len(checkpoint.PendingCleanup)+len(movedContainers))
	for _, containerID := range checkpoint.PendingCleanup {
		if containerID != "" && !blockedContainers[containerID] {
			cleanupSet[containerID] = true
		}
	}
	for containerID := range movedContainers {
		if containerID != "" && !blockedContainers[containerID] {
			cleanupSet[containerID] = true
		}
	}
	pendingCleanups := make([]string, 0, len(cleanupSet))
	for containerID := range cleanupSet {
		pendingCleanups = append(pendingCleanups, containerID)
	}
	slices.Sort(pendingCleanups)

	next := stagingCheckpoint{Source: source, Plans: remaining, Rejected: rejected, PendingCleanup: pendingCleanups}
	if err := s.saveStagingCheckpoint(ctx, next); err != nil {
		return checkpoint, errors.Join(append(errs, err)...)
	}
	if len(pendingCleanups) > 0 {
		drained, drainErr := s.drainPendingCleanups(ctx, next, cancelled)
		if drainErr != nil && !errors.Is(drainErr, drive.ErrSourceChanged) && !errors.Is(drainErr, pan.ErrUnauthorized) {
			slog.WarnContext(ctx, "drain periodic 115 staging cleanups", "account_id", source.AccountID, "error", drainErr)
		}
		next = drained
	}
	return next, errors.Join(errs...)
}

func (s *Service) saveStagingCheckpoint(ctx context.Context, checkpoint stagingCheckpoint) error {
	if len(checkpoint.Plans) == 0 && len(checkpoint.Rejected) == 0 && len(checkpoint.PendingCleanup) == 0 {
		return deleteSetting(ctx, s.database, stagingCheckpointKey(checkpoint.Source.AccountID))
	}
	return database.SaveSetting(ctx, s.database, stagingCheckpointKey(checkpoint.Source.AccountID), checkpoint)
}

func deleteSetting(ctx context.Context, client *ent.Client, key string) error {
	if _, err := client.Setting.Delete().Where(setting.Key(key)).Exec(ctx); err != nil {
		return fmt.Errorf("delete setting %s: %w", key, err)
	}
	return nil
}

func (s *Service) drainPendingCleanups(ctx context.Context, checkpoint stagingCheckpoint, cancelled []*ent.OfflineDownload) (stagingCheckpoint, error) {
	if len(checkpoint.PendingCleanup) == 0 {
		return checkpoint, nil
	}
	if cancelled == nil {
		var err error
		cancelled, err = s.cancelledStagingOutputs(ctx, checkpoint.Source)
		if err != nil {
			return checkpoint, err
		}
	}
	prior := len(checkpoint.PendingCleanup)
	if _, err := s.excludeCancelledStaging(ctx, checkpoint.Source, cancelled, nil, &checkpoint.PendingCleanup); err != nil {
		return checkpoint, err
	}
	var stillPending []string
	var stopErr error
	for i, containerID := range checkpoint.PendingCleanup {
		if cleanupErr := s.drive.CleanupStagingContainer(ctx, checkpoint.Source, containerID); cleanupErr != nil {
			if errors.Is(cleanupErr, drive.ErrSourceChanged) || errors.Is(cleanupErr, pan.ErrUnauthorized) {
				stillPending = append(stillPending, checkpoint.PendingCleanup[i:]...)
				stopErr = cleanupErr
				break
			}
			slog.WarnContext(ctx, "cleanup periodic 115 staging folder", "account_id", checkpoint.Source.AccountID, "container_id", containerID, "error", cleanupErr)
			stillPending = append(stillPending, containerID)
		}
	}
	next := checkpoint
	next.PendingCleanup = stillPending
	if len(stillPending) != prior {
		if err := s.saveStagingCheckpoint(ctx, next); err != nil {
			return checkpoint, errors.Join(stopErr, err)
		}
	}
	return next, stopErr
}

func (s *Service) markStagingCleaned(ctx context.Context, taskID int) error {
	rec, err := s.database.OfflineDownload.Get(ctx, taskID)
	if err != nil {
		return err
	}
	if rec.Recovery == nil || rec.Recovery.StagingCleaned {
		return nil
	}
	state := *rec.Recovery
	state.StagingCleaned = true
	return s.database.OfflineDownload.UpdateOneID(taskID).SetRecovery(&state).Exec(ctx)
}

// cleanupOrganizedTasks sweeps completed, already-organized offline downloads
// whose staging folder cleanup previously failed or predated automatic cleanup.
func (s *Service) cleanupOrganizedTasks(ctx context.Context, source domain.LibrarySource) {
	records, err := s.database.OfflineDownload.Query().
		Where(
			offlinedownload.AccountIDEQ(source.AccountID),
			offlinedownload.DirectoryIDEQ(source.OfflineDirectory().ID),
			offlinedownload.StatusEQ(offlinedownload.StatusDone),
			offlinedownload.FileIDNEQ(""),
			func(sel *sql.Selector) {
				sel.Where(sql.And(
					sqljson.ValueEQ(offlinedownload.FieldRecovery, true, sqljson.Path("organized")),
					sql.Or(
						sql.Not(sqljson.HasKey(offlinedownload.FieldRecovery, sqljson.Path("staging_cleaned"))),
						sqljson.ValueNEQ(offlinedownload.FieldRecovery, true, sqljson.Path("staging_cleaned")),
					),
				))
			},
		).
		All(ctx)
	if err != nil {
		slog.WarnContext(ctx, "list organized offline tasks for staging cleanup", "account_id", source.AccountID, "error", err)
		return
	}
	for _, rec := range records {
		if rec.Recovery == nil || !rec.Recovery.Organized || rec.Recovery.StagingCleaned {
			continue
		}
		if s.cleanupOrganizedTask(ctx, source, rec.ID) {
			return
		}
	}
}

// cleanupOrganizedTask cleans a single organized task's staging folder under
// the task lock after re-verifying its state in the database. It returns true
// when the caller should stop processing further cleanups for this source.
func (s *Service) cleanupOrganizedTask(ctx context.Context, source domain.LibrarySource, taskID int) bool {
	unlock, err := s.lockTask(ctx, taskID)
	if err != nil {
		return true
	}
	defer unlock()
	current, err := s.database.OfflineDownload.Get(ctx, taskID)
	if err != nil || current.Recovery == nil || !current.Recovery.Organized || current.Recovery.StagingCleaned ||
		current.FileID == "" || current.DirectoryID != source.OfflineDirectory().ID {
		return false
	}
	if cleanupErr := s.drive.CleanupOrganizedTask(ctx, source, current.FileID); cleanupErr != nil {
		if errors.Is(cleanupErr, drive.ErrSourceChanged) || errors.Is(cleanupErr, pan.ErrUnauthorized) {
			return true
		}
		slog.WarnContext(ctx, "cleanup organized 115 staging folder", "account_id", source.AccountID, "task_id", current.ID, "file_id", current.FileID, "error", cleanupErr)
		return false
	}
	if err := s.markStagingCleaned(ctx, current.ID); err != nil {
		slog.WarnContext(ctx, "mark organized 115 staging folder cleaned", "task_id", current.ID, "error", err)
	}
	return false
}

// 115 can omit an output ID for a task that already created a staging file.
// In that case avoid organizing a matching code uploaded during that task's
// lifetime. Later manual uploads remain eligible for ordinary staging scans.
func (s *Service) cancelledStagingOutputs(ctx context.Context, source domain.LibrarySource) ([]*ent.OfflineDownload, error) {
	records, err := s.database.OfflineDownload.Query().Where(
		offlinedownload.AccountIDEQ(source.AccountID),
		offlinedownload.DirectoryIDEQ(source.OfflineDirectory().ID),
		offlinedownload.StatusEQ(offlinedownload.StatusCancelled),
	).All(ctx)
	records = slices.DeleteFunc(records, func(record *ent.OfflineDownload) bool {
		return !taskMatchesSource(record, &source)
	})
	if err == nil && records == nil {
		records = []*ent.OfflineDownload{}
	}
	return records, err
}

func cancelledOutputIDs(records []*ent.OfflineDownload, root string) map[string]bool {
	ids := make(map[string]bool)
	for _, record := range records {
		ids[record.FileID] = true
		if record.Recovery != nil {
			for _, attempt := range record.Recovery.Attempts {
				ids[attempt.OutputID] = true
			}
		}
	}
	delete(ids, "")
	delete(ids, "0")
	delete(ids, root)
	return ids
}

func cancelledDuringUpload(records []*ent.OfflineDownload, code string, uploaded int64) bool {
	return slices.ContainsFunc(records, func(record *ent.OfflineDownload) bool {
		return code != "" && codeid.Normalize(record.Code) == code &&
			(uploaded == 0 || uploaded >= record.CreatedAt.Unix() && uploaded <= record.UpdatedAt.Unix())
	})
}

func (s *Service) excludeCancelledStaging(ctx context.Context, source domain.LibrarySource, cancelled []*ent.OfflineDownload, plans map[string][]download.OrganizeFile, cleanup *[]string) (bool, error) {
	if len(cancelled) == 0 {
		return false, nil
	}
	root := source.OfflineDirectory().ID
	blocked := cancelledOutputIDs(cancelled, root)
	var sess drive.Session
	type cachedInfo struct {
		info pan.FileInfo
		err  error
	}
	infoCache := make(map[string]cachedInfo)
	fileInfo := func(id string) (pan.FileInfo, error) {
		if cached, ok := infoCache[id]; ok {
			return cached.info, cached.err
		}
		if sess == nil {
			var err error
			sess, err = s.drive.OpenSource(ctx, source)
			if err != nil {
				return pan.FileInfo{}, err
			}
		}
		info, err := sess.Info(ctx, id)
		infoCache[id] = cachedInfo{info: info, err: err}
		return info, err
	}
	changed := false
	var pendingCleanup []string
	if cleanup != nil {
		pendingCleanup = slices.DeleteFunc(slices.Clone(*cleanup), func(id string) bool { return blocked[id] })
		changed = len(pendingCleanup) != len(*cleanup)
	}
	cleanupBlocked := make(map[string]bool)
	if len(pendingCleanup) > 0 {
		for id := range blocked {
			info, err := fileInfo(id)
			if err != nil && !errors.Is(err, pan.ErrNotFound) {
				return false, err
			}
			if err == nil && drive.WithinSource(info, source.DownloadSource()) {
				for _, parent := range info.Path {
					cleanupBlocked[parent.ID] = true
				}
			}
		}
	}
	for code, plan := range plans {
		kept := make([]download.OrganizeFile, 0, len(plan))
		for _, entry := range plan {
			protected := blocked[entry.ID] || blocked[entry.ParentID] || blocked[entry.ContainerID]
			if !protected && (len(blocked) > 0 || cancelledDuringUpload(cancelled, code, 0)) {
				info, err := fileInfo(entry.ID)
				if err != nil && !errors.Is(err, pan.ErrNotFound) {
					return false, err
				}
				if err == nil {
					protected = cancelledDuringUpload(cancelled, code, info.UploadTime) || slices.ContainsFunc(info.Path, func(parent pan.Directory) bool {
						return blocked[parent.ID]
					})
				}
			}
			if protected {
				changed = true
				if entry.ContainerID != "" && cleanup != nil {
					id := entry.ContainerID
					pendingCleanup = slices.DeleteFunc(pendingCleanup, func(candidate string) bool { return candidate == id })
				}
				continue
			}
			kept = append(kept, entry)
		}
		if len(kept) == 0 {
			delete(plans, code)
		} else {
			plans[code] = kept
		}
	}
	if cleanup != nil {
		pendingCleanup = slices.DeleteFunc(pendingCleanup, func(id string) bool { return cleanupBlocked[id] })
		changed = changed || len(pendingCleanup) != len(*cleanup)
		*cleanup = pendingCleanup
	}
	return changed, nil
}

// reservedStagingDirIDs returns cloud file/folder IDs owned by tracked offline
// downloads that have not finished organizing, so the periodic organizer does
// not interfere with running, pending, or failed offline download folders.
func (s *Service) reservedStagingDirIDs(ctx context.Context, source domain.LibrarySource) (map[string]bool, error) {
	records, err := s.database.OfflineDownload.Query().
		Where(
			offlinedownload.AccountIDEQ(source.AccountID),
			offlinedownload.FileIDNEQ(""),
			offlinedownload.Or(
				offlinedownload.StatusIn(offlinedownload.StatusRunning, offlinedownload.StatusFailed),
				offlinedownload.And(
					offlinedownload.StatusEQ(offlinedownload.StatusDone),
					func(sel *sql.Selector) {
						sel.Where(sql.Or(
							sql.IsNull(sel.C(offlinedownload.FieldRecovery)),
							sql.Not(sqljson.HasKey(offlinedownload.FieldRecovery, sqljson.Path("organized"))),
							sqljson.ValueNEQ(offlinedownload.FieldRecovery, true, sqljson.Path("organized")),
							sql.Not(sqljson.HasKey(offlinedownload.FieldRecovery, sqljson.Path("staging_cleaned"))),
							sqljson.ValueNEQ(offlinedownload.FieldRecovery, true, sqljson.Path("staging_cleaned")),
						))
					},
				),
			),
		).
		Select(offlinedownload.FieldFileID, offlinedownload.FieldStatus, offlinedownload.FieldRecovery).
		All(ctx)
	if err != nil {
		return nil, err
	}
	reserved := make(map[string]bool)
	for _, rec := range records {
		if rec.Status == offlinedownload.StatusDone && rec.Recovery != nil && rec.Recovery.Organized && rec.Recovery.StagingCleaned {
			continue
		}
		reserved[rec.FileID] = true
	}
	return reserved, nil
}

// permanentOrganizeError reports whether a file plan can never succeed and
// should leave the retry queue instead of blocking later groups. Busy, upstream, and
// network errors are retried on the next pass.
func permanentOrganizeError(err error) bool {
	return domain.IsKind(err, domain.KindConflict) ||
		domain.IsKind(err, domain.KindInvalid) ||
		domain.IsKind(err, domain.KindNotFound) ||
		domain.IsKind(err, domain.KindUnauthorized)
}

// stagingSources returns the sources eligible for periodic organization,
// preferring the configured enabled sources and falling back to all mounts.
func (s *Service) stagingSources(ctx context.Context) ([]domain.LibrarySource, error) {
	if s.enabled != nil {
		return s.enabled(ctx)
	}
	return s.drive.Mounts(ctx)
}

// hasActiveDownloads reports whether the source has any running offline
// download whose remote output location is not yet known. Running downloads
// with a known FileID are already excluded by reservedStagingDirIDs, whereas an
// unlocated download cannot be skipped selectively and must pause staging.
func (s *Service) hasActiveDownloads(ctx context.Context, source domain.LibrarySource) (bool, error) {
	count, err := s.database.OfflineDownload.Query().
		Where(
			offlinedownload.AccountIDEQ(source.AccountID),
			offlinedownload.DirectoryIDEQ(source.OfflineDirectory().ID),
			offlinedownload.StatusEQ(offlinedownload.StatusRunning),
			offlinedownload.FileIDEQ(""),
		).
		Count(ctx)
	return count > 0, err
}

// indexStagingFiles creates movie and file rows for the organized videos in one
// transaction per source. When scraping is enabled for this cloud source, pending
// movies are also enqueued for immediate metadata scraping and .strm export.
func (s *Service) indexStagingFiles(ctx context.Context, libSource domain.LibrarySource, organized map[string][]pan.File) error {
	sess, err := s.drive.OpenSource(ctx, libSource)
	if err != nil {
		return err
	}
	queued := 0
	err = sess.Commit(ctx, func(tx *ent.Tx) error {
		movies := make([]*ent.Movie, 0, len(organized))
		for code, videos := range organized {
			film, _, err := upsertOrganizedVideos(ctx, tx, libSource, code, videos)
			if err != nil {
				return err
			}
			movies = append(movies, film)
		}
		n, err := s.enqueueOrganizedScrapes(ctx, tx, libSource, movies)
		if err != nil {
			return err
		}
		queued = n
		return nil
	})
	if err == nil && queued > 0 && s.tasks != nil {
		s.tasks.WakePool()
	}
	return err
}

func (s *Service) organizeFailure(ctx context.Context, record *ent.OfflineDownload, cause error) error {
	update := s.database.OfflineDownload.UpdateOneID(record.ID).SetError(domain.PublicMessage(cause))
	if domain.IsKind(cause, domain.KindConflict) || domain.IsKind(cause, domain.KindInvalid) {
		update.SetStatus(offlinedownload.StatusFailed)
	}
	err := update.Exec(ctx)
	s.tasks.NotifyOfflineChanged()
	return errors.Join(cause, err)
}

// indexOrganizedFiles publishes the cloud files and admission state in the same
// transaction as completion and queues metadata scrape / .strm export.
func (s *Service) indexOrganizedFiles(ctx context.Context, tx *ent.Tx, record *ent.OfflineDownload, libSource domain.LibrarySource, videos []pan.File) (int, error) {
	film, fileIDs, err := upsertOrganizedVideos(ctx, tx, libSource, record.Code, videos)
	if err != nil {
		return 0, err
	}
	record.FileIds = fileIDs
	return s.enqueueOrganizedScrapes(ctx, tx, libSource, []*ent.Movie{film})
}

type organizedScraper interface {
	EnqueueOrganizedScrapes(ctx context.Context, tx *ent.Tx, source domain.LibrarySource, movies []*ent.Movie) (int, error)
}

func (s *Service) enqueueOrganizedScrapes(ctx context.Context, tx *ent.Tx, libSource domain.LibrarySource, movies []*ent.Movie) (int, error) {
	scraper, ok := s.library.(organizedScraper)
	if !ok || len(movies) == 0 {
		return 0, nil
	}
	return scraper.EnqueueOrganizedScrapes(ctx, tx, libSource, movies)
}

func upsertOrganizedVideos(ctx context.Context, tx *ent.Tx, libSource domain.LibrarySource, code string, videos []pan.File) (*ent.Movie, []string, error) {
	normalized := codeid.Normalize(code)
	film, err := tx.Movie.Query().Where(movie.CodeEQ(normalized)).Only(ctx)
	if ent.IsNotFound(err) {
		film, err = tx.Movie.Create().SetCode(normalized).Save(ctx)
	}
	if err != nil {
		return nil, nil, err
	}
	directory := path.Join(libSource.Directory.Path, filepath.ToSlash(export.MovieRelativeDir(normalized)))
	fileIDs := make([]string, len(videos))
	for i, video := range videos {
		fileIDs[i] = video.ID
		if err := tx.File.Create().SetFileID(video.ID).SetName(video.Name).SetSize(video.Size).
			SetParentID(video.ParentID).SetPickCode(video.PickCode).SetSha1(video.SHA1).
			SetUploadTime(video.UploadTime).SetAccountID(libSource.AccountID).SetRootID(libSource.Directory.ID).
			SetPath(path.Join(directory, video.Name)).SetMovieID(film.ID).
			OnConflictColumns(file.FieldFileID).UpdateNewValues().UpdateMovieID().Exec(ctx); err != nil {
			return nil, nil, err
		}
	}
	return film, fileIDs, nil
}
