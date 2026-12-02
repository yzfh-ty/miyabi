package scan

import (
	"context"
	"path/filepath"
	"strings"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/ppxb/miyabi/internal/codeid"
	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/ent/file"
	"github.com/ppxb/miyabi/internal/ent/movie"
	"github.com/ppxb/miyabi/internal/ent/task"
	"github.com/ppxb/miyabi/internal/library/scrape"
	"github.com/ppxb/miyabi/internal/nfo"
	"github.com/ppxb/miyabi/internal/source"
	"github.com/ppxb/miyabi/internal/tasks"
)

// RescrapeMovie queues a fresh metadata workflow for the indexed files of one movie.
// A supplied code persists the user's correction before the recoverable job starts.
func (s *Scanner) RescrapeMovie(ctx context.Context, id int, code string) (*ent.Task, error) {
	if code != "" && !codeid.Valid(code) {
		return nil, domain.E(domain.KindInvalid, "请输入有效的影片番号", nil)
	}
	code = codeid.Normalize(code)
	movieSource, err := s.movieSource(ctx, id)
	if err != nil {
		return nil, err
	}
	var parent *ent.Task
	runTx := func(target domain.LibrarySource) error {
		if err := s.tasksSvc.Queue().Lock(ctx); err != nil {
			return err
		}
		defer s.tasksSvc.Queue().Unlock()
		return s.withScrapePolicy(ctx, func() error {
			return ent.WithTx(ctx, s.db, func(tx *ent.Tx) error {
				var txErr error
				parent, txErr = s.enqueueRescrapeMovieTx(ctx, tx, target, id, code)
				return txErr
			})
		})
	}
	if movieSource.AccountID == domain.LocalAccountID {
		err = runTx(movieSource)
	} else {
		sess, openErr := s.driveSvc.OpenSource(ctx, movieSource)
		if openErr != nil {
			return nil, openErr
		}
		// Mount callbacks enqueue with the source lock held. Keep the same order,
		// and acquire the queue before opening a database write transaction.
		err = sess.WithSource(ctx, func() error {
			return runTx(sess.Source())
		})
	}
	if err != nil {
		return nil, err
	}
	s.tasksSvc.NotifyLibraryChanged()
	s.tasksSvc.WakePool()
	return parent, nil
}

func (s *Scanner) enqueueRescrapeMovieTx(ctx context.Context, tx *ent.Tx, target domain.LibrarySource, id int, code string) (*ent.Task, error) {
	allowed, err := source.CanScrape(ctx, tx.Client(), target)
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, domain.E(domain.KindInvalid, "该存储源未开启刮削，请在设置 → 源管理中开启", nil)
	}
	filePred := database.LibraryFiles(target)
	if target.AccountID == domain.LocalAccountID {
		filePred = database.LocalFiles(target.Directory.ID)
	}
	record, err := tx.Movie.Query().Where(movie.IDEQ(id), movie.HasFilesWith(filePred)).Only(ctx)
	if ent.IsNotFound(err) {
		return nil, domain.E(domain.KindNotFound, "当前挂载目录中未找到该影片的媒体文件", nil)
	}
	if err != nil {
		return nil, err
	}
	correcting := code != "" && code != record.Code
	policy := ManualScrapePolicy
	if correcting {
		policy = ConflictScrapePolicy
	}
	plan, err := PlanScrapes(ctx, tx, []ScrapeJob{{
		MovieID: id, Rebuild: true, Source: target,
	}}, policy)
	if err != nil {
		return nil, err
	}
	if active, reused := plan.Reused[id]; reused {
		return tx.Task.Get(ctx, active.ScanTaskID)
	}
	busy, err := tx.Task.Query().Where(task.TypeEQ(tasks.KindScan.String()),
		task.StatusIn(task.StatusQueued, task.StatusRunning), func(q *sql.Selector) {
			q.Where(sqljson.ValueEQ(task.FieldPayload, target.AccountID, sqljson.Path("source", "account_id")))
			q.Where(sqljson.ValueEQ(task.FieldPayload, target.Directory.ID, sqljson.Path("source", "directory", "id")))
		}).Exist(ctx)
	if err != nil {
		return nil, err
	}
	if busy {
		return nil, domain.E(domain.KindConflict, "媒体库正在扫描，请完成后再操作", nil)
	}
	if correcting {
		matches, err := MatchMovies(ctx, tx, []string{code})
		if err != nil {
			return nil, err
		}
		if other := matches[code]; other != 0 && other != id {
			return nil, domain.E(domain.KindConflict, "该番号已存在于媒体库，请检查后重试", nil)
		}
		if err := scrape.SaveMovieMetadata(ctx, tx, id, nfo.Movie{Code: code}); err != nil {
			return nil, err
		}
		update := tx.Movie.UpdateOneID(id).SetManualCode(code).ClearCover().ClearPoster().SetFanarts([]string{})
		if record.MetadataSnapshot != nil {
			snapshot := *record.MetadataSnapshot
			if snapshot.Code == "" {
				snapshot.Code = record.Code
			}
			update.SetMetadataSnapshot(&snapshot)
		}
		record, err = update.Save(ctx)
		if err != nil {
			return nil, err
		}
	} else if err := tx.Movie.UpdateOneID(id).SetScrapeStatus(movie.ScrapeStatusPending).Exec(ctx); err != nil {
		return nil, err
	}
	body, err := tasks.EncodePayload(domain.ScanPayload{
		MovieID: id, Code: record.Code, Rebuild: true, Source: target,
		Scan: domain.ScanProgress{Stage: "done", Movies: 1, CurrentPath: target.Directory.Path},
	})
	if err != nil {
		return nil, err
	}
	parent, err := tx.Task.Create().SetType(tasks.KindScan.String()).SetStatus(task.StatusDone).SetPayload(body).Save(ctx)
	if err != nil {
		return nil, err
	}
	create, err := NewScrapeTask(tx, ScrapeJob{
		Rebuild: true, Source: target, ScanTaskID: parent.ID, MovieID: id,
		Code: record.Code, ManualCode: record.ManualCode,
	})
	if err != nil {
		return nil, err
	}
	if err := create.Exec(ctx); err != nil {
		return nil, err
	}
	return parent, nil
}

func (s *Scanner) withScrapePolicy(ctx context.Context, fn func() error) error {
	policy := s.scrapePolicy
	if policy == nil {
		policy = source.New(s.db, s.driveSvc)
	}
	return policy.WithScrapePolicy(ctx, fn)
}

// movieSource chooses a current cloud or local source opted into scraping,
// including when the same movie also has files in a source whose scraping is disabled.
func (s *Scanner) movieSource(ctx context.Context, id int) (domain.LibrarySource, error) {
	records, err := s.db.File.Query().
		Where(file.MovieIDEQ(id)).
		Select(file.FieldAccountID, file.FieldRootID, file.FieldPath).Order(file.ByID()).All(ctx)
	if err != nil {
		return domain.LibrarySource{}, err
	}
	current := false
	var localPaths []string
	for _, record := range records {
		if record.AccountID == domain.LocalAccountID {
			if record.Path != "" {
				localPaths = append(localPaths, record.Path)
			}
			continue
		}
		if s.driveSvc == nil {
			continue
		}
		mounted, ok, err := s.driveSvc.Mount(ctx, record.AccountID)
		if err != nil {
			return domain.LibrarySource{}, err
		}
		if !ok || mounted.Directory.ID != record.RootID {
			continue
		}
		current = true
		allowed, err := source.CanScrape(ctx, s.db, mounted)
		if err != nil {
			return domain.LibrarySource{}, err
		}
		if allowed {
			return mounted, nil
		}
	}
	if len(localPaths) > 0 {
		policy := s.scrapePolicy
		if policy == nil {
			policy = source.New(s.db, s.driveSvc)
		}
		scrapeSources, err := policy.ScrapeSources(ctx)
		if err != nil {
			return domain.LibrarySource{}, err
		}
		for _, src := range scrapeSources {
			if src.AccountID != domain.LocalAccountID {
				continue
			}
			for _, p := range localPaths {
				if withinLocalRoot(src.Directory.ID, p) {
					return src, nil
				}
			}
		}
		targets, err := policy.LocalTargets(ctx)
		if err != nil {
			return domain.LibrarySource{}, err
		}
		for _, target := range targets {
			root := canonicalLocalRoot(target.Path)
			for _, p := range localPaths {
				if withinLocalRoot(root, p) {
					current = true
					break
				}
			}
		}
	}
	if current {
		return domain.LibrarySource{}, domain.E(domain.KindInvalid, "该存储源未开启刮削，请在设置 → 源管理中开启", nil)
	}
	return domain.LibrarySource{}, domain.E(domain.KindNotFound, "当前挂载目录中未找到该影片的媒体文件", nil)
}

func canonicalLocalRoot(root string) string {
	abs, err := filepath.Abs(root)
	if err != nil {
		return filepath.Clean(root)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	return abs
}

func withinLocalRoot(root, target string) bool {
	if root == "" || target == "" {
		return false
	}
	rootClean := canonicalLocalRoot(root)
	targetClean := canonicalLocalRoot(target)
	rel, err := filepath.Rel(rootClean, targetClean)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}
