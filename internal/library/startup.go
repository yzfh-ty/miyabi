package library

import (
	"context"
	"errors"
	"os"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/ent/task"
	"github.com/ppxb/miyabi/internal/tasks"
)

// InitializeScans imports a newly configured directory once. Subsequent
// changes are handled by source settings, explicit scans and the event feed.
func (s *Service) InitializeScans(ctx context.Context) error {
	var localErr error
	if s.exportMgr.Config().EmbyDir != "" {
		root, err := s.localScanRoot()
		if err == nil {
			source := domain.LibrarySource{AccountID: domain.LocalAccountID, Directory: domain.LibraryDirectory{ID: root, Name: embyLocalDirectoryName, Path: root}}
			_, localErr = s.initializeSource(ctx, source, true, false)
		} else if !os.IsNotExist(err) {
			localErr = err
		}
	}
	_, err := s.syncSources(ctx, true)
	return errors.Join(localErr, err)
}

func (s *Service) initializeSource(ctx context.Context, source domain.LibrarySource, metadataOnly, incremental bool) (bool, error) {
	key := "scan.initialized." + source.AccountID + "." + source.Directory.ID
	ready, _, err := database.LoadSetting[bool](ctx, s.database, key)
	if err != nil || ready {
		return false, err
	}
	// Adopt existing libraries on upgrade, including a pending or interrupted
	// scan. Do not widen its mode, reset its checkpoint or bypass its retry time.
	known, err := s.database.Task.Query().Where(task.TypeIn(tasks.KindScan.String(), tasks.TrashedScan), func(q *sql.Selector) {
		q.Where(sql.And(
			sqljson.ValueEQ(task.FieldPayload, source.AccountID, sqljson.Path("source", "account_id")),
			sqljson.ValueEQ(task.FieldPayload, source.Directory.ID, sqljson.Path("source", "directory", "id")),
			sql.Not(sqljson.HasKey(task.FieldPayload, sqljson.Path("movie_id"))),
			sql.Not(sqljson.HasKey(task.FieldPayload, sqljson.Path("target_id"))),
			sql.Not(sqljson.HasKey(task.FieldPayload, sqljson.Path("bulk_rescrape"))),
			sql.Not(sqljson.HasKey(task.FieldPayload, sqljson.Path("changes"))),
		))
	}).Exist(ctx)
	if err != nil {
		return false, err
	}
	if !known {
		known, err = s.database.File.Query().Where(database.LibraryFiles(source)).Exist(ctx)
		if err != nil {
			return false, err
		}
	}
	if !known {
		_, err = s.enqueueScanWith(ctx, source, false, metadataOnly, incremental, source.AccountID != domain.LocalAccountID, task.StatusQueued, task.StatusRunning)
		if err != nil {
			return false, err
		}
	}
	return !known, database.SaveSetting(ctx, s.database, key, true)
}
