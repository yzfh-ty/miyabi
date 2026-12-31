package library

import (
	"context"
	"maps"

	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/ent/task"
	"github.com/ppxb/miyabi/internal/library/scan"
	"github.com/ppxb/miyabi/internal/tasks"
)

// EnqueueEventScan runs in the same transaction as the event cursor. A running
// or checkpointed traversal may already have passed the changed directory.
func (s *Service) EnqueueEventScan(ctx context.Context, tx *ent.Tx, source domain.LibrarySource, changes *domain.ScanChanges) (int, bool, error) {
	if changes == nil {
		return s.enqueueTraversalTx(ctx, tx, source, false)
	}
	if err := scan.SnapshotRemovals(ctx, tx, source, s.exportMgr.Config().EmbyDir, changes); err != nil {
		return 0, false, err
	}
	jobs, err := tx.Task.Query().Where(task.TypeEQ(tasks.KindScan.String()), task.StatusEQ(task.StatusQueued), task.Not(task.HasScanCheckpoint())).Order(ent.Asc(task.FieldID)).All(ctx)
	if err != nil {
		return 0, false, err
	}
	for _, job := range jobs {
		p, err := tasks.DecodePayload[domain.ScanPayload](job.Payload)
		if err != nil {
			return 0, false, err
		}
		if p.Source != source || p.ScanID != "" || p.Scan.Stage != "queued" || p.OfflineTaskID != 0 || p.MovieID != 0 || p.BulkRescrape || p.MetadataOnly || p.TargetID != "" {
			continue
		}
		if p.Changes == nil {
			// A discovery job can skip the very directory named by this event.
			if len(changes.Removed) > 0 || len(changes.RemovedDirs) > 0 || len(changes.RemovedExports) > 0 || p.Incremental || (!source.Directory.Prescraped && p.FolderCatalog) {
				continue
			}
			return job.ID, true, nil
		}
		for id, folder := range p.Changes.Folders {
			changes.AddFolder(id, folder.Tree, "")
			for fileID := range folder.Files {
				changes.AddFolder(id, false, fileID)
			}
		}
		if p.Changes.Removed == nil {
			p.Changes.Removed = map[string]string{}
		}
		if p.Changes.RemovedDirs == nil {
			p.Changes.RemovedDirs = map[string]string{}
		}
		maps.Copy(p.Changes.RemovedDirs, changes.RemovedDirs)
		changes.RemovedDirs = p.Changes.RemovedDirs
		maps.Copy(p.Changes.Removed, changes.Removed)
		changes.Removed = p.Changes.Removed
		if p.Changes.RemovedExports == nil {
			p.Changes.RemovedExports = map[string]string{}
		}
		maps.Copy(p.Changes.RemovedExports, changes.RemovedExports)
		changes.RemovedExports = p.Changes.RemovedExports
		payload, err := tasks.SetPayloadField(job.Payload, "changes", changes)
		if err != nil {
			return 0, false, err
		}
		n, err := tx.Task.Update().Where(task.IDEQ(job.ID), task.StatusEQ(task.StatusQueued)).SetPayload(payload).Save(ctx)
		if err != nil {
			return 0, false, err
		}
		if n == 1 {
			return job.ID, true, nil
		}
	}
	id, err := s.enqueueTarget(ctx, tx, domain.ScanPayload{Source: source, Changes: changes, Scan: domain.ScanProgress{Stage: "queued", CurrentPath: source.Directory.Path}})
	return id, false, err
}

func (s *Service) enqueueTraversal(ctx context.Context, source domain.LibrarySource, rebuild bool) (domain.TaskInfo, error) {
	if err := s.tasks.Queue().Lock(ctx); err != nil {
		return domain.TaskInfo{}, err
	}
	defer s.tasks.Queue().Unlock()
	var info domain.TaskInfo
	err := ent.WithTx(ctx, s.database, func(tx *ent.Tx) error {
		id, _, err := s.enqueueTraversalTx(ctx, tx, source, rebuild)
		if err != nil {
			return err
		}
		record, err := tx.Task.Get(ctx, id)
		if err != nil {
			return err
		}
		info, err = scanTaskInfo(record)
		return err
	})
	return info, err
}

// Checkpoints and running jobs may already have passed a changed folder.
// A gap repair must be scheduled atomically with advancement of the cursor.
func (s *Service) enqueueTraversalTx(ctx context.Context, tx *ent.Tx, source domain.LibrarySource, rebuild bool) (int, bool, error) {
	jobs, err := tx.Task.Query().Where(task.TypeEQ(tasks.KindScan.String()), task.StatusEQ(task.StatusQueued), task.Not(task.HasScanCheckpoint())).All(ctx)
	if err != nil {
		return 0, false, err
	}
	for _, job := range jobs {
		p, err := tasks.DecodePayload[domain.ScanPayload](job.Payload)
		if err != nil {
			return 0, false, err
		}
		if p.Source == source && p.Recursive && p.ScanID == "" && p.Scan.Stage == "queued" && (!rebuild || p.Rebuild) {
			return job.ID, true, nil
		}
	}
	id, err := s.enqueueTarget(ctx, tx, domain.ScanPayload{Source: source, Recursive: true, Rebuild: rebuild, Scan: domain.ScanProgress{Stage: "queued", CurrentPath: source.Directory.Path}})
	return id, false, err
}
