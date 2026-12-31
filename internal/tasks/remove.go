package tasks

import (
	"context"
	"encoding/json"
	"slices"

	"entgo.io/ent/dialect/sql"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/ent/movie"
	"github.com/ppxb/miyabi/internal/ent/task"
)

// Keep removed records out of worker recovery, retry and progress queries.
// The maintenance worker expires them with the normal task history.
const (
	TrashedScan   = "trash:scan"
	TrashedScrape = "trash:scrape"
)

func (q *Queue) interrupt(id int) {
	if cancel, ok := q.active.LoadAndDelete(id); ok {
		cancel.(context.CancelFunc)()
	}
}

// RemoveScans stops only the workflows selected by the user. Queue claims and
// child planning use the same lock, so neither can cross the removal commit.
func (q *Queue) RemoveScans(ctx context.Context, ids []int, queuedOnly bool) ([]int, error) {
	if err := q.Lock(ctx); err != nil {
		return nil, err
	}
	defer q.Unlock()
	var removed, children []int
	err := ent.WithTx(ctx, q.database, func(tx *ent.Tx) error {
		query := tx.Task.Query().Where(task.IDIn(ids...), task.TypeEQ(KindScan.String()), func(s *sql.Selector) {
			s.Where(sql.ExprP("COALESCE(" + JSONExtract(s.C(task.FieldPayload), "offline_task_id") + ",0)=0"))
			s.Where(sql.ExprP(s.C(task.FieldID) + " NOT IN (SELECT scan_task_id FROM offline_downloads WHERE scan_task_id != 0)"))
		})
		if queuedOnly {
			query.Where(task.StatusEQ(task.StatusQueued))
		}
		var err error
		removed, err = query.IDs(ctx)
		if err != nil || len(removed) == 0 {
			return err
		}
		// Include children borrowed from an already removed owner. A remaining
		// live owner or another workflow referencing the child always wins.
		selected, _ := json.Marshal(removed)
		candidates, err := tx.Task.Query().Where(task.TypeEQ(KindScrape.String()), func(s *sql.Selector) {
			parent := JSONExtract(s.C(task.FieldPayload), "scan_task_id")
			s.Where(sql.ExprP("("+parent+" IN (SELECT value FROM json_each(?)) OR "+s.C(task.FieldID)+" IN (SELECT ref.value FROM tasks p, json_each(p.payload, '$.reused_tasks') ref WHERE p.id IN (SELECT value FROM json_each(?))))", string(selected), string(selected)))
			s.Where(sql.ExprP("COALESCE(" + JSONExtract(s.C(task.FieldPayload), "offline_task_id") + ",0)=0"))
		}).IDs(ctx)
		if err != nil {
			return err
		}
		if err := archive(ctx, tx, removed, TrashedScan); err != nil {
			return err
		}
		for batch := range slices.Chunk(candidates, 500) {
			orphaned, err := tx.Task.Query().Where(task.IDIn(batch...), task.TypeEQ(KindScrape.String()), func(s *sql.Selector) {
				s.Where(sql.ExprP(JSONExtract(s.C(task.FieldPayload), "scan_task_id") + " NOT IN (SELECT id FROM tasks WHERE type='scan')"))
				s.Where(sql.ExprP(s.C(task.FieldID) + " NOT IN (SELECT child_id FROM task_reuse UNION SELECT ref.value FROM tasks p, json_each(p.payload,'$.reused_tasks') ref WHERE p.type='scan' AND p.status IN ('queued','running'))"))
			}).IDs(ctx)
			if err != nil {
				return err
			}
			if err := settleCancelledScrapes(ctx, tx, orphaned); err != nil {
				return err
			}
			if err := archive(ctx, tx, orphaned, TrashedScrape); err != nil {
				return err
			}
			children = append(children, orphaned...)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, id := range removed {
		q.interrupt(id)
	}
	for _, id := range children {
		q.interrupt(id)
	}
	if len(removed) > 0 {
		q.bus.NotifyLibraryChanged()
		q.bus.WakePool(KindScan, KindScrape)
	}
	if removed == nil {
		return []int{}, nil
	}
	return removed, nil
}

func archive(ctx context.Context, tx *ent.Tx, ids []int, kind string) error {
	for batch := range slices.Chunk(ids, 500) {
		if _, err := tx.Task.Update().Where(task.IDIn(batch...)).SetType(kind).SetStatus(task.StatusDone).ClearRetryAt().Save(ctx); err != nil {
			return err
		}
	}
	return nil
}

// Cancelled pending work remains eligible for the existing failed-movie
// retry action. Never downgrade completed metadata or a concurrent replacement.
func settleCancelledScrapes(ctx context.Context, tx *ent.Tx, ids []int) error {
	if len(ids) == 0 {
		return nil
	}
	encoded, _ := json.Marshal(ids)
	_, err := tx.Movie.Update().Where(movie.ScrapeStatusEQ(movie.ScrapeStatusPending), func(s *sql.Selector) {
		s.Where(sql.ExprP(s.C(movie.FieldID)+` IN (
     SELECT json_extract(payload,'$.movie_id') FROM tasks
     WHERE id IN (SELECT value FROM json_each(?)) AND status IN ('running','queued')
     EXCEPT
     SELECT json_extract(payload,'$.movie_id') FROM tasks
     WHERE type='scrape' AND status IN ('running','queued') AND id NOT IN (SELECT value FROM json_each(?))
    )`, string(encoded), string(encoded)))
	}).SetScrapeStatus(movie.ScrapeStatusFailed).Save(ctx)
	return err
}
