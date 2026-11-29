package offline

import (
	"context"
	"errors"
	"path"
	"path/filepath"

	"github.com/ppxb/miyabi/internal/codeid"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/ent/file"
	"github.com/ppxb/miyabi/internal/ent/movie"
	"github.com/ppxb/miyabi/internal/ent/offlinedownload"
	"github.com/ppxb/miyabi/internal/export"
	"github.com/ppxb/miyabi/internal/pan"
)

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
	code := codeid.Normalize(record.Code)
	film, err := tx.Movie.Query().Where(movie.CodeEQ(code)).Only(ctx)
	if ent.IsNotFound(err) {
		film, err = tx.Movie.Create().SetCode(code).Save(ctx)
	}
	if err != nil {
		return err
	}
	directory := path.Join(source.Directory.Path, filepath.ToSlash(export.EmbyMovieDir("", code)))
	record.FileIds = make([]string, len(videos))
	for i, video := range videos {
		record.FileIds[i] = video.ID
		if err := tx.File.Create().SetFileID(video.ID).SetName(video.Name).SetSize(video.Size).
			SetParentID(video.ParentID).SetPickCode(video.PickCode).SetSha1(video.SHA1).
			SetUploadTime(video.UploadTime).SetAccountID(source.AccountID).SetRootID(source.Directory.ID).
			SetPath(path.Join(directory, video.Name)).SetMovieID(film.ID).
			OnConflictColumns(file.FieldFileID).UpdateNewValues().UpdateMovieID().Exec(ctx); err != nil {
			return err
		}
	}
	return nil
}
