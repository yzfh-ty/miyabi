package tasks

import (
	"context"
	"encoding/json"
	"time"

	"entgo.io/ent/dialect/sql"
	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/ent/task"
)

const cooldownPrefix = "tasks.scan.cooldown."

func AccountCooldown(ctx context.Context, db *ent.Client, account string) (time.Time, error) {
	until, _, err := database.LoadSetting[time.Time](ctx, db, cooldownPrefix+account)
	return until.Local(), err
}

// Save the deadline independently of the triggering job. New work, a restart,
// or exhausting that job's retry budget must not bypass the account cooldown.
func DeferAccount(ctx context.Context, db *ent.Client, account string, delay time.Duration) error {
	return ent.WithTx(ctx, db, func(tx *ent.Tx) error {
		current, err := AccountCooldown(ctx, tx.Client(), account)
		if err != nil {
			return err
		}
		until := time.Now().Add(delay)
		if !until.After(current) {
			return nil
		}
		if err := database.SaveSetting(ctx, tx.Client(), cooldownPrefix+account, until); err != nil {
			return err
		}
		ids, err := tx.Task.Query().Where(task.TypeIn(KindScan.String(), KindScrape.String()), task.StatusEQ(task.StatusQueued), func(s *sql.Selector) {
			s.Where(sql.ExprP(JSONExtract(s.C(task.FieldPayload), "source", "account_id")+" = ?", account))
		}).Order(ent.Asc(task.FieldID)).IDs(ctx)
		if err != nil {
			return err
		}
		// Release a few requests per second, preserving any longer per-job backoff.
		for start := 0; start < len(ids); start += 4 {
			at := until.Add(time.Duration(1+start/4) * time.Second)
			batch := ids[start:min(start+4, len(ids))]
			if _, err := tx.Task.Update().Where(task.IDIn(batch...), task.StatusEQ(task.StatusQueued), task.Or(task.RetryAtIsNil(), task.RetryAtLT(at))).SetRetryAt(at).Save(ctx); err != nil {
				return err
			}
		}
		return nil
	})
}

func (q *Queue) deferDuringCooldown(ctx context.Context, record *ent.Task) (bool, error) {
	if record.Type != KindScan.String() && record.Type != KindScrape.String() {
		return false, nil
	}
	var p struct {
		Source struct {
			Account string `json:"account_id"`
		} `json:"source"`
	}
	if json.Unmarshal(record.Payload, &p) != nil || p.Source.Account == "" {
		return false, nil
	}
	until, err := AccountCooldown(ctx, q.database, p.Source.Account)
	if err != nil || !until.After(time.Now()) {
		return false, err
	}
	_, err = q.database.Task.Update().Where(task.IDEQ(record.ID), task.StatusEQ(task.StatusQueued), task.Or(task.RetryAtIsNil(), task.RetryAtLT(until))).SetRetryAt(until).Save(ctx)
	return true, err
}
