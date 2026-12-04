package drive

import (
	"context"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/ent/panaccount"
	"github.com/ppxb/miyabi/internal/export"
	"strings"

	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
)

// The original staging directory fields stay at the top level for existing settings.
type directoryBindings struct {
	domain.LibraryDirectory
	PrescrapedDirectories []domain.LibraryDirectory `json:"prescraped_directories,omitempty"`
	Prescraped            *domain.LibraryDirectory  `json:"prescraped,omitempty"`
}

func (d *Drive) mountedSource(ctx context.Context, mount mountRecord) (domain.LibrarySource, error) {
	source := mount.source()
	dirs, _, err := database.LoadSetting[directoryBindings](ctx, d.database, "pan.download_directory."+mount.AccountID)
	if dirs.ID != "" {
		source.DownloadDirectory = &dirs.LibraryDirectory
		source.PrescrapedDirectories = dirs.PrescrapedDirectories
		if dirs.PrescrapedDirectories == nil && dirs.Prescraped != nil {
			source.PrescrapedDirectories = []domain.LibraryDirectory{*dirs.Prescraped}
		}
	}
	return source, err
}

func checkSourceNames(ctx context.Context, db *ent.Client, account string, roots []domain.LibraryDirectory) error {
	if len(roots) == 0 {
		return nil
	}
	names := map[string]bool{}
	for _, root := range roots {
		if err := export.ValidateSourceDirectory(root.Name); err != nil {
			return domain.E(domain.KindInvalid, err.Error(), nil)
		}
		name := strings.ToLower(root.Name)
		if names[name] {
			return domain.E(domain.KindConflict, "已刮削目录重名："+root.Name, nil)
		}
		names[name] = true
	}
	ids, err := db.PanAccount.Query().Where(panaccount.AccountIDNEQ(account), panaccount.DirectoryIDNEQ("")).Select(panaccount.FieldAccountID).Strings(ctx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		binding, _, err := database.LoadSetting[directoryBindings](ctx, db, "pan.download_directory."+id)
		if err != nil {
			return err
		}
		others := binding.PrescrapedDirectories
		if others == nil && binding.Prescraped != nil {
			others = []domain.LibraryDirectory{*binding.Prescraped}
		}
		for _, other := range others {
			if names[strings.ToLower(other.Name)] {
				return domain.E(domain.KindConflict, "另一账号已使用导出目录："+other.Name, nil)
			}
		}
	}
	return nil
}
