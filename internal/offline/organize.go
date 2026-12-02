package offline

import (
	"context"
	"errors"
	"log/slog"
	"path"
	"path/filepath"

	"github.com/ppxb/miyabi/internal/codeid"
	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/domain/download"
	"github.com/ppxb/miyabi/internal/drive"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/ent/file"
	"github.com/ppxb/miyabi/internal/ent/movie"
	"github.com/ppxb/miyabi/internal/ent/offlinedownload"
	"github.com/ppxb/miyabi/internal/export"
	"github.com/ppxb/miyabi/internal/pan"
)

// stagingCheckpoint persists the per-code move plans before any cloud change so
// a crash between planning, moving, and indexing can be resumed. Each group is
// Successful files leave the plan only after indexing. Permanently rejected
// identities remain recorded so later discovery cannot silently renumber them.
type stagingCheckpoint struct {
	Source   domain.LibrarySource               `json:"source"`
	Plans    map[string][]download.OrganizeFile `json:"plans"`
	Rejected map[string][]download.OrganizeFile `json:"rejected,omitempty"`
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
	var errs []error
	for _, source := range sources {
		if source.DownloadDirectory == nil || source.DownloadDirectory.ID == source.Directory.ID {
			continue
		}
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
			if found && len(checkpoint.Plans) > 0 {
				checkpoint, err = s.resumeStagingPlans(ctx, checkpoint)
				if err != nil {
					errs = append(errs, err)
				}
				// Retryable or unpublished files keep their original names and
				// checkpoint. Permanent file conflicts do not block new arrivals.
				if len(checkpoint.Plans) > 0 || errors.Is(err, drive.ErrSourceChanged) || errors.Is(err, pan.ErrUnauthorized) {
					return
				}
			}
			if found && len(checkpoint.Plans) == 0 && len(checkpoint.Rejected) > 0 && !sameStagingSource(checkpoint.Source, source) {
				// Confirm source is still the active mount before discarding
				// rejections from an older mount directory.
				if _, err := s.drive.OpenSource(ctx, source); err != nil {
					if !errors.Is(err, drive.ErrSourceChanged) && !errors.Is(err, pan.ErrUnauthorized) {
						errs = append(errs, err)
					}
					return
				}
				if err := database.DeleteSetting(ctx, s.database, stagingCheckpointKey(source.AccountID)); err != nil {
					errs = append(errs, err)
					return
				}
				checkpoint = stagingCheckpoint{}
				found = false
			}
			skipDirs, err := s.reservedStagingDirIDs(ctx, source)
			if err != nil {
				errs = append(errs, err)
				return
			}
			plans, err := s.drive.PlanStagingOrganize(ctx, source, skipDirs)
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
			checkpoint = stagingCheckpoint{Source: source, Plans: plans, Rejected: checkpoint.Rejected}
			if err := database.SaveSetting(ctx, s.database, stagingCheckpointKey(source.AccountID), checkpoint); err != nil {
				errs = append(errs, err)
				return
			}
			if _, err := s.resumeStagingPlans(ctx, checkpoint); err != nil {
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
		for _, selected := range plan {
			if selected.Subtitle && videoFailed {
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
	var saveErr error
	next := stagingCheckpoint{Source: source, Plans: remaining, Rejected: rejected}
	if len(remaining) == 0 && len(rejected) == 0 {
		saveErr = database.DeleteSetting(ctx, s.database, stagingCheckpointKey(source.AccountID))
	} else {
		saveErr = database.SaveSetting(ctx, s.database, stagingCheckpointKey(source.AccountID), next)
	}
	if saveErr != nil {
		return checkpoint, errors.Join(append(errs, saveErr)...)
	}
	// Clean up emptied staging subdirectories whose files are all confirmed.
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
	for containerID := range movedContainers {
		if blockedContainers[containerID] {
			continue
		}
		if cleanupErr := s.drive.CleanupStagingContainer(ctx, source, containerID); cleanupErr != nil {
			slog.WarnContext(ctx, "cleanup periodic 115 staging folder", "account_id", source.AccountID, "container_id", containerID, "error", cleanupErr)
		}
	}
	return next, errors.Join(errs...)
}

// reservedStagingDirIDs returns cloud file/folder IDs owned by tracked offline
// downloads that have not finished organizing, so the periodic organizer does
// not interfere with running, pending, or failed offline download folders.
func (s *Service) reservedStagingDirIDs(ctx context.Context, source domain.LibrarySource) (map[string]bool, error) {
	records, err := s.database.OfflineDownload.Query().
		Where(
			offlinedownload.AccountIDEQ(source.AccountID),
			offlinedownload.FileIDNEQ(""),
			offlinedownload.StatusIn(offlinedownload.StatusRunning, offlinedownload.StatusFailed, offlinedownload.StatusDone),
		).
		Select(offlinedownload.FieldFileID, offlinedownload.FieldStatus, offlinedownload.FieldRecovery).
		All(ctx)
	if err != nil {
		return nil, err
	}
	reserved := make(map[string]bool)
	for _, rec := range records {
		if rec.Status == offlinedownload.StatusDone && rec.Recovery != nil && rec.Recovery.Organized {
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
// download. While a download is in progress its files are still being written,
// so the periodic organizer must skip the staging directory entirely.
func (s *Service) hasActiveDownloads(ctx context.Context, source domain.LibrarySource) (bool, error) {
	count, err := s.database.OfflineDownload.Query().
		Where(
			offlinedownload.AccountIDEQ(source.AccountID),
			offlinedownload.StatusEQ(offlinedownload.StatusRunning),
		).
		Count(ctx)
	return count > 0, err
}

// indexStagingFiles creates movie and file rows for the organized videos in one
// transaction per source. It mirrors the download-completion indexing path but
// has no OfflineDownload record to attach, so it writes files directly.
func (s *Service) indexStagingFiles(ctx context.Context, source domain.LibrarySource, organized map[string][]pan.File) error {
	sess, err := s.drive.OpenSource(ctx, source)
	if err != nil {
		return err
	}
	return sess.Commit(ctx, func(tx *ent.Tx) error {
		for code, videos := range organized {
			if _, err := upsertOrganizedVideos(ctx, tx, source, code, videos); err != nil {
				return err
			}
		}
		return nil
	})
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
// transaction as completion. It creates no scan, scrape, subtitle, or export job.
func (s *Service) indexOrganizedFiles(ctx context.Context, tx *ent.Tx, record *ent.OfflineDownload, source domain.LibrarySource, videos []pan.File) error {
	fileIDs, err := upsertOrganizedVideos(ctx, tx, source, record.Code, videos)
	if err != nil {
		return err
	}
	record.FileIds = fileIDs
	return nil
}

func upsertOrganizedVideos(ctx context.Context, tx *ent.Tx, source domain.LibrarySource, code string, videos []pan.File) ([]string, error) {
	normalized := codeid.Normalize(code)
	film, err := tx.Movie.Query().Where(movie.CodeEQ(normalized)).Only(ctx)
	if ent.IsNotFound(err) {
		film, err = tx.Movie.Create().SetCode(normalized).Save(ctx)
	}
	if err != nil {
		return nil, err
	}
	directory := path.Join(source.Directory.Path, filepath.ToSlash(export.EmbyMovieDir("", normalized)))
	fileIDs := make([]string, len(videos))
	for i, video := range videos {
		fileIDs[i] = video.ID
		if err := tx.File.Create().SetFileID(video.ID).SetName(video.Name).SetSize(video.Size).
			SetParentID(video.ParentID).SetPickCode(video.PickCode).SetSha1(video.SHA1).
			SetUploadTime(video.UploadTime).SetAccountID(source.AccountID).SetRootID(source.Directory.ID).
			SetPath(path.Join(directory, video.Name)).SetMovieID(film.ID).
			OnConflictColumns(file.FieldFileID).UpdateNewValues().UpdateMovieID().Exec(ctx); err != nil {
			return nil, err
		}
	}
	return fileIDs, nil
}
