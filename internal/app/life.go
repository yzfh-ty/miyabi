package app

import (
	"context"
	"errors"
	"time"

	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/drive"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/pan"
)

func (a *App) queuePrescraped(ctx context.Context) error {
	sources, err := a.sources.LibrarySources(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, source := range sources {
		if dir := source.PrescrapedDirectory; dir != nil {
			source.Directory = *dir
			_, err := a.library.EnqueueScan(ctx, source)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
func (a *App) pollLife(ctx context.Context) error {
	sources, err := a.sources.LibrarySources(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, source := range sources {
		if (source.Provider == "" || source.Provider == drive.Provider115) && source.DownloadDirectory != nil {
			errs = append(errs, a.pollSourceLife(ctx, source))
		}
	}
	return errors.Join(errs...)
}
func (a *App) pollSourceLife(ctx context.Context, source domain.LibrarySource) error {
	sess, err := a.driveSvc.OpenSource(ctx, source)
	if err != nil {
		return err
	}
	key := "pan.life.cursor." + source.AccountID
	cursor, found, err := database.LoadSetting[pan.LifeCursor](ctx, a.store.Client, key)
	if err != nil {
		return err
	}
	if !found {
		cursor.Time = time.Now().Unix()
		return sess.Commit(ctx, func(tx *ent.Tx) error { return database.SaveSetting(ctx, tx.Client(), key, cursor) })
	}
	reader, ok := sess.(interface {
		LifeEvents(context.Context, pan.LifeCursor) ([]pan.LifeEvent, error)
	})
	if !ok {
		return nil
	}
	events, err := reader.LifeEvents(ctx, cursor)
	if err != nil || len(events) == 0 {
		return err
	}
	staging := map[string]bool{}
	imports := map[string]bool{}
	var fullImport, organized bool
	for _, event := range events {
		switch event.Type {
		case 1, 2, 5, 6, 14, 17, 18, 20, 23, 24:
		default:
			continue
		}
		if event.FileID == "" {
			continue
		}
		info, err := sess.Info(ctx, event.FileID)
		if errors.Is(err, pan.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if drive.WithinSource(info, source.DownloadSource()) {
			id := info.ID
			for i, d := range info.Path {
				if d.ID == source.OfflineDirectory().ID && i+1 < len(info.Path) {
					id = info.Path[i+1].ID
					break
				}
			}
			staging[id] = true
		}
		if dir := source.PrescrapedDirectory; dir != nil {
			target := source
			target.Directory = *dir
			if drive.WithinSource(info, target) {
				if event.Type == 20 || event.Type == 24 || event.Type == 5 || event.Type == 6 {
					fullImport = true
				}
				id := info.ParentID
				if info.IsDirectory {
					id = info.ID
				}
				imports[id] = true
			} else if event.Type == 5 || event.Type == 6 {
				fullImport = true
			}
		}
		if event.Type == 20 || event.Type == 24 {
			organized = organized || drive.WithinSource(info, source)
		}
	}
	if len(staging) > 0 {
		if err := a.offline.OrganizeStagingSource(ctx, source, staging); err != nil {
			return err
		}
	}
	return sess.Commit(ctx, func(tx *ent.Tx) error {
		if organized {
			if _, err := a.library.EnqueueTargetedScan(ctx, tx, source, source.Directory.ID, 0, ""); err != nil {
				return err
			}
		}
		if dir := source.PrescrapedDirectory; dir != nil {
			target := source
			target.Directory = *dir
			if fullImport || imports[dir.ID] {
				imports = map[string]bool{"": true}
			}
			for id := range imports {
				if _, err := a.library.EnqueueTargetedScan(ctx, tx, target, id, 0, ""); err != nil {
					return err
				}
			}
		}
		return database.SaveSetting(ctx, tx.Client(), key, events[len(events)-1].LifeCursor)
	})
}
