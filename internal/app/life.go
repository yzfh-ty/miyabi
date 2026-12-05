package app

import (
	"context"
	"errors"
	"time"

	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/drive"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/ent/file"
	"github.com/ppxb/miyabi/internal/pan"
)

func (a *App) queuePrescraped(ctx context.Context) error {
	sources, err := a.sources.LibrarySources(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, source := range sources {
		for _, dir := range source.PrescrapedDirectories {
			source.Directory = dir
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
	imports := map[string]map[string]bool{}
	infoCache := map[string]pan.FileInfo{}
	missingCache := map[string]bool{}
	var organized bool
	for _, event := range events {
		switch event.Type {
		case 1, 2, 5, 6, 14, 17, 18, 20, 23, 24:
		default:
			continue
		}
		if event.FileID == "" {
			continue
		}
		if missingCache[event.FileID] {
			continue
		}
		info, cached := infoCache[event.FileID]
		if !cached {
			info, err = sess.Info(ctx, event.FileID)
			if errors.Is(err, pan.ErrNotFound) {
				missingCache[event.FileID] = true
				continue
			}
			if err != nil {
				return err
			}
			infoCache[event.FileID] = info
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
		moved := event.Type == 5 || event.Type == 6
		oldRoot := ""
		if moved && !info.IsDirectory && domain.IsVideo(info.Name) && len(source.PrescrapedDirectories) > 0 {
			old, err := a.store.Client.File.Query().Where(file.AccountIDEQ(source.AccountID), file.FileIDEQ(info.ID)).Select(file.FieldRootID).First(ctx)
			if err != nil && !ent.IsNotFound(err) {
				return err
			}
			if old != nil {
				oldRoot = old.RootID
			}
		}
		for _, dir := range source.PrescrapedDirectories {
			target := source
			target.Directory = dir
			inside := drive.WithinSource(info, target)
			// The event gives the destination. Only videos have a durable old-root index.
			previous := moved && (oldRoot == dir.ID || oldRoot == "" && (info.IsDirectory || !domain.IsVideo(info.Name)))
			if !inside && !previous {
				continue
			}
			if imports[dir.ID] == nil {
				imports[dir.ID] = map[string]bool{}
			}
			targets := imports[dir.ID]
			if moved || event.Type == 20 || event.Type == 24 {
				targets[dir.ID] = true
				continue
			}
			id := info.ParentID
			if info.IsDirectory {
				id = info.ID
			}
			targets[id] = true
		}

		if event.Type == 20 || event.Type == 24 {
			organized = organized || drive.WithinSource(info, source)
		}
	}
	var organizeErr error
	if len(staging) > 0 {
		// Advance the life cursor even if immediate staging organization fails:
		// the periodic OrganizeStaging worker retries staging folders independently,
		// so holding the cursor would replay the same life batch every minute.
		organizeErr = a.offline.OrganizeStagingSource(ctx, source, staging)
	}
	commitErr := sess.Commit(ctx, func(tx *ent.Tx) error {
		if organized {
			if _, err := a.library.EnqueueTargetedScan(ctx, tx, source, source.Directory.ID, 0, ""); err != nil {
				return err
			}
		}
		for _, dir := range source.PrescrapedDirectories {
			target := source
			target.Directory = dir
			targets := imports[dir.ID]
			if targets[dir.ID] {
				targets = map[string]bool{"": true}
			}
			for id := range targets {
				if _, err := a.library.EnqueueTargetedScan(ctx, tx, target, id, 0, ""); err != nil {
					return err
				}
			}
		}
		return database.SaveSetting(ctx, tx.Client(), key, events[len(events)-1].LifeCursor)
	})
	return errors.Join(commitErr, organizeErr)
}
