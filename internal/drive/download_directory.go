package drive

import (
	"context"

	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
)

// The original staging directory fields stay at the top level for existing settings.
type directoryBindings struct {
	domain.LibraryDirectory
	Prescraped *domain.LibraryDirectory `json:"prescraped,omitempty"`
}

func (d *Drive) mountedSource(ctx context.Context, mount mountRecord) (domain.LibrarySource, error) {
	source := mount.source()
	dirs, _, err := database.LoadSetting[directoryBindings](ctx, d.database, "pan.download_directory."+mount.AccountID)
	if dirs.ID != "" {
		source.DownloadDirectory = &dirs.LibraryDirectory
		source.PrescrapedDirectory = dirs.Prescraped
	}
	return source, err
}
