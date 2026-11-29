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

// SetDownloadOnly persists the mode and invalidates prior media sessions while
// holding the same lock that protects their publication transactions.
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
	if err := d.commit.Lock(ctx); err != nil {
		return err
	}
	defer d.commit.Unlock()
	current, err := d.DownloadOnly(ctx, id)
	if err != nil {
		return err
	}
	if current == enabled {
		return nil
	}
	if err := ent.WithTx(ctx, d.database, func(tx *ent.Tx) error {
		return database.SaveSetting(ctx, tx.Client(), "pan.download_only."+id, enabled)
	}); err != nil {
		return err
	}
	d.bumpAccountAuthorization(id)
	return nil
}

// OpenLibrarySource atomically checks the account's processing mode and captures
// its authorization version. Original offline operations keep using OpenSource.
func (d *Drive) OpenLibrarySource(ctx context.Context, source domain.LibrarySource) (Session, error) {
	if err := d.commit.Lock(ctx); err != nil {
		return nil, err
	}
	defer d.commit.Unlock()
	only, err := d.DownloadOnly(ctx, source.AccountID)
	if err != nil {
		return nil, err
	}
	if only {
		return nil, ErrSourceChanged
	}
	return d.OpenSource(ctx, source)
}
