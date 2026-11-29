package drive

import (
	"context"

	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
)

func (d *Drive) downloadDirectory(ctx context.Context, id string) (*domain.LibraryDirectory, error) {
	directory, _, err := database.LoadSetting[domain.LibraryDirectory](ctx, d.database, "pan.download_directory."+id)
	if err != nil {
		return nil, err
	}
	if directory.ID == "" {
		return nil, nil
	}
	return &directory, nil
}

func (d *Drive) mountedSource(ctx context.Context, mount mountRecord) (domain.LibrarySource, error) {
	source := mount.source()
	directory, err := d.downloadDirectory(ctx, mount.AccountID)
	source.DownloadDirectory = directory
	return source, err
}
