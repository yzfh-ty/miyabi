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
			// Prescraped imports enumerate the tree even in catalog mode. Ordinary
			// incremental/catalog scans can skip indexed directories.
			if len(changes.Removed) > 0 || len(changes.RemovedDirs) > 0 || len(changes.RemovedExports) > 0 || (!source.Directory.Prescraped && (p.Incremental || p.FolderCatalog)) {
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
