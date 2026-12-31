package scan

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/export"
	"github.com/ppxb/miyabi/internal/pan"
)

// Track only files published by this importer. User-supplied sidecars remain in place.
type importFile struct {
	ID       string
	Size     int64
	Modified int64
	SHA1     string `json:"sha1,omitempty"`
}
type importFiles map[string]importFile

func (r *scanRun) finishImport(ctx context.Context, cfg export.Config, base, key string, old, current importFiles) error {
	if r.discoverOnly() {
		// Discovery can skip indexed subtrees. Absence is not proof of deletion.
		r.payload.CleanupDeferred = true
	} else if r.payload.Changes != nil {
		// A confirmed provider deletion must not require three full listings.
		r.payload.CleanupDeferred = false
	} else if err := r.checkCleanup(ctx); err != nil {
		return err
	}
	return r.scanner.exportMgr.WithConfig(func(active export.Config) error {
		if active != cfg {
			return errors.New("导出设置已变更")
		}
		return r.session.Commit(ctx, func(tx *ent.Tx) error {
			if !r.payload.CleanupDeferred {
				stale := r.staleFiles()
				// Limit legacy cleanup to movies linked to stale thumbnail rows.
				// Keep user state and let removeUnreferencedMovies check all mounts.
				ids, err := tx.File.Query().Where(stale, thumbnailFile).QueryMovie().Where(withoutUserState()).IDs(ctx)
				if err != nil {
					return err
				}
				if _, err := tx.File.Delete().Where(stale).Exec(ctx); err != nil {
					return err
				}
				if _, _, err := removeUnreferencedMovies(ctx, tx, ids); err != nil {
					return err
				}
			}
			for rel, record := range old {
				if _, ok := current[rel]; ok {
					continue
				}
				if r.payload.CleanupDeferred {
					current[rel] = record
					continue
				}
				if !filepath.IsLocal(rel) {
					return fmt.Errorf("无效导出路径 %q", rel)
				}
				name := filepath.Join(cfg.EmbyDir, base, rel)
				real, err := filepath.EvalSymlinks(name)
				if errors.Is(err, os.ErrNotExist) {
					if r.scanner.notifier != nil {
						if err := r.scanner.notifier.NotifyUpdatedTx(ctx, tx, filepath.Dir(name)); err != nil {
							return err
						}
					}
					continue
				}
				if err != nil {
					return err
				}
				root, err := filepath.EvalSymlinks(filepath.Join(cfg.EmbyDir, base))
				if err != nil {
					return err
				}
				if real != filepath.Join(root, rel) {
					continue
				}
				info, err := os.Lstat(real)
				if err != nil {
					return err
				}
				if !info.Mode().IsRegular() || info.Size() != record.Size || info.ModTime().UnixNano() != record.Modified {
					continue
				}
				if record.SHA1 != "" {
					data, err := os.ReadFile(real)
					if err != nil {
						return err
					}
					if !strings.EqualFold(pan.SHA1(data), record.SHA1) {
						continue
					}
				}
				trash := filepath.Join(filepath.Dir(cfg.EmbyDir), ".miyabi-trash", r.payload.ScanID, base, rel)
				if err := os.MkdirAll(filepath.Dir(trash), 0755); err != nil {
					return err
				}
				if err := os.Rename(real, trash); errors.Is(err, syscall.EXDEV) {
					// A bind-mounted export can live on a different filesystem from
					// the data directory. Keep the same atomic move inside that mount.
					relTrash := filepath.Join(".miyabi-trash", r.payload.ScanID, filepath.Dir(rel))
					if err := prepareImportDir(root, relTrash); err != nil {
						return err
					}
					if err := os.Rename(real, filepath.Join(root, relTrash, filepath.Base(rel)+".trash")); err != nil {
						return err
					}
				} else if err != nil {
					return err
				}
				if r.scanner.notifier != nil {
					if err := r.scanner.notifier.NotifyUpdatedTx(ctx, tx, filepath.Dir(name)); err != nil {
						return err
					}
				}
			}
			if err := r.saveFolderPaths(ctx, tx); err != nil {
				return err
			}
			return database.SaveSetting(ctx, tx.Client(), key, current)
		})
	})
}
func importName(name, id string, stems map[string]int) string {
	stem := strings.TrimSuffix(name, filepath.Ext(name))
	if stems[strings.ToLower(stem)] > 1 {
		return name + "." + id + ".strm"
	}
	return stem + ".strm"
}
