package drive

import (
	"context"

	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/ent/file"
	"github.com/ppxb/miyabi/internal/ent/movie"
	"github.com/ppxb/miyabi/internal/ent/panaccount"
	"github.com/ppxb/miyabi/internal/ent/setting"
	"github.com/ppxb/miyabi/internal/export"
	"github.com/ppxb/miyabi/internal/pan"
)

// Move owned exports before the account removal commits. On failure the account
// remains available for retry. The caller already holds the export lock.
func (d *Drive) disconnectLibrary(ctx context.Context, account string, cfg export.Config) error {
	if err := d.commit.Lock(ctx); err != nil {
		return err
	}
	defer d.commit.Unlock()
	err := ent.WithTx(ctx, d.database, func(tx *ent.Tx) error {
		affected, err := tx.Movie.Query().Where(movie.HasFilesWith(file.AccountIDEQ(account))).Select(movie.FieldID, movie.FieldCode).WithFiles(func(q *ent.FileQuery) {
			q.Select(file.FieldID, file.FieldMovieID, file.FieldFileID, file.FieldName, file.FieldAccountID, file.FieldSize)
		}).All(ctx)
		if err != nil {
			return err
		}
		if _, err := tx.File.Delete().Where(file.AccountIDEQ(account)).Exec(ctx); err != nil {
			return err
		}
		for _, film := range affected {
			var kept []pan.File
			removed := map[string]bool{}
			for _, f := range film.Edges.Files {
				if f.AccountID == account {
					removed[f.FileID] = true
				} else {
					kept = append(kept, pan.File{ID: f.FileID, Name: f.Name, Size: f.Size})
				}
			}
			if len(kept) == 0 {
				if _, err := tx.Movie.Delete().Where(movie.IDEQ(film.ID), movie.Not(movie.HasFiles())).Exec(ctx); err != nil {
					return err
				}
			}
			if cfg.EmbyDir == "" {
				continue
			}
			if len(kept) == 0 {
				_, err = export.RecycleMovieExport(cfg.EmbyDir, film.Code)
			} else {
				err = export.RepairSharedLinks(cfg, film.Code, removed, kept)
			}
			if err != nil {
				return err
			}
			if d.exportNotifier != nil {
				if err := d.exportNotifier.NotifyUpdatedTx(ctx, tx, export.EmbyMovieDir(cfg.EmbyDir, film.Code)); err != nil {
					return err
				}
			}
		}
		if cfg.EmbyDir != "" {
			if err := export.RecycleAccountImports(ctx, tx, cfg.EmbyDir, account, d.exportNotifier); err != nil {
				return err
			}
		}
		if _, err := tx.Setting.Delete().Where(setting.KeyIn("pan.download_directory."+account, "pan.life.cursor."+account, "offline.staging_index."+account)).Exec(ctx); err != nil {
			return err
		}
		_, err = tx.PanAccount.Delete().Where(panaccount.AccountIDEQ(account)).Exec(ctx)
		return err
	})
	if err == nil {
		d.invalidateAccountStatus(account)
		d.bumpAccountCredential(account)
		d.bumpAccountAuthorization(account)
		d.bumpMountsVersion()
	}
	return err
}
