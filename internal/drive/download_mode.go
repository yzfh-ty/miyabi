package drive

import (
	"context"
	"fmt"

	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/ent"
)

func (d *Drive) DownloadOnly(ctx context.Context, id string) (bool, error) {
	value, _, err := database.LoadSetting[bool](ctx, d.database, "pan.download_only."+id)
	return value, err
}

// SetDownloadOnly must precede selecting a staging mount. Queued scans also
// check this persisted mode before they can read or scrape the account.
func (d *Drive) SetDownloadOnly(ctx context.Context, id string, enabled bool) error {
	if id == "" {
		return domain.E(domain.KindInvalid, "请选择 115 账号", nil)
	}
	session, err := d.accountSessionFor(ctx, id)
	if err != nil {
		return err
	}
	if session.provider != Provider115 {
		return fmt.Errorf("download-only mode requires a 115 account")
	}
	return d.Commit(ctx, func(tx *ent.Tx) error {
		return database.SaveSetting(ctx, tx.Client(), "pan.download_only."+id, enabled)
	})
}
