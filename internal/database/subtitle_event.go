package database

import (
	"context"
	"fmt"
	"time"

	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/ent/setting"
)

// QueueSubtitleEvent commits acquisition intent with the library change. The
// caller supplies its transaction client, so a crash cannot separate the two.
func QueueSubtitleEvent(ctx context.Context, db *ent.Client, id int, rebuild bool) error {
	if !rebuild {
		previous, _, err := LoadSetting[struct {
			CheckedAt time.Time `json:"checked_at"`
		}](ctx, db, fmt.Sprintf("subtitle.auto.%d", id))
		if err != nil {
			return err
		}
		if !previous.CheckedAt.IsZero() {
			return nil
		}
		exists, err := db.Setting.Query().Where(setting.Key(fmt.Sprintf("subtitle.pending.%d", id))).Exist(ctx)
		if err != nil || exists {
			return err
		}
	}
	return SaveSetting(ctx, db, fmt.Sprintf("subtitle.pending.%d", id), time.Now().UnixNano())
}
