package export

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/ent/file"
	"github.com/ppxb/miyabi/internal/ent/movie"
	"github.com/ppxb/miyabi/internal/ent/subtitle"
)

// moveExportDirectory is retryable across a process exit between a rename and the DB commit.
// Never merge an existing destination or follow symlinks beneath the export root.
func moveExportDirectory(root, oldRel, newRel string) error {
	for _, rel := range []string{oldRel, newRel} {
		if !filepath.IsLocal(rel) || rel == "." {
			return fmt.Errorf("invalid export path %q", rel)
		}
		p := root
		for _, part := range strings.Split(rel, string(filepath.Separator)) {
			p = filepath.Join(p, part)
			info, err := os.Lstat(p)
			if errors.Is(err, os.ErrNotExist) {
				break
			}
			if err != nil {
				return err
			}
			if !info.IsDir() {
				return fmt.Errorf("export path is not a directory: %s", p)
			}
		}
	}
	old, dest := filepath.Join(root, oldRel), filepath.Join(root, newRel)
	if _, err := os.Lstat(old); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if _, err := os.Lstat(dest); err == nil {
		return fmt.Errorf("导出目录已存在，无法合并 %s", dest)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
		return err
	}
	return os.Rename(old, dest)
}

func relocateSubtitlePaths(ctx context.Context, db *ent.Client, old, new string) error {
	prefix := old + string(filepath.Separator)
	rows, err := db.Subtitle.Query().Where(subtitle.StoragePathHasPrefix(prefix)).All(ctx)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if strings.HasPrefix(row.StoragePath, prefix) {
			if err := row.Update().SetStoragePath(filepath.Join(new, strings.TrimPrefix(row.StoragePath, prefix))).Exec(ctx); err != nil {
				return err
			}
		}
	}
	return nil
}

func MigrateProjectRoot(ctx context.Context, db *ent.Client, root string) error {
	if root == "" {
		return nil
	}
	key := "export.project-directory.v1." + root
	_, done, err := database.LoadSetting[bool](ctx, db, key)
	if err != nil || done {
		return err
	}
	codes, err := db.Movie.Query().Select(movie.FieldCode).Strings(ctx)
	if err != nil {
		return err
	}
	return ent.WithTx(ctx, db, func(tx *ent.Tx) error {
		prefixes := map[string]bool{}
		for _, code := range codes {
			if err := ctx.Err(); err != nil {
				return err
			}
			rel := MovieRelativeDir(code)
			oldDir := filepath.Join(root, rel)
			info, err := os.Lstat(oldDir)
			if err == nil {
				if !info.IsDir() {
					continue
				}
				ok, err := ownsLegacyMovie(ctx, tx.Client(), oldDir, code)
				if err != nil {
					return err
				}
				if !ok {
					continue
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if err := moveExportDirectory(root, rel, filepath.Join(ProjectDirectory, rel)); err != nil {
				return err
			}
			prefixes[filepath.Dir(rel)] = true
			if err := relocateSubtitlePaths(ctx, tx.Client(), filepath.Join(root, rel), EmbyMovieDir(root, code)); err != nil {
				return err
			}
		}
		for prefix := range prefixes {
			if err := recycleEmpty(root, prefix); err != nil {
				return err
			}
		}
		if err := ensureDirectory(filepath.Join(root, ProjectDirectory)); err != nil {
			return err
		}
		return database.SaveSetting(ctx, tx.Client(), key, true)
	})
}

type importLocation struct {
	Name     string `json:"name"`
	Previous string `json:"previous,omitempty"`
}

// PrepareImportRoot keeps a durable intent before moving any file. The caller
// holds the export and source locks, but not an outer database transaction.
func PrepareImportRoot(ctx context.Context, db *ent.Client, root, account string, dir domain.LibraryDirectory) error {
	if err := ValidateSourceDirectory(dir.Name); err != nil {
		return err
	}
	for _, id := range []string{account, dir.ID} {
		if !filepath.IsLocal(id) || id == "." || filepath.Base(id) != id {
			return errors.New("invalid import root identity")
		}
	}
	key := "export.import-directories.v1." + root
	owners, _, err := database.LoadSetting[map[string]importLocation](ctx, db, key)
	if err != nil {
		return err
	}
	if owners == nil {
		owners = map[string]importLocation{}
	}
	id := account + "/" + dir.ID
	loc := owners[id]
	for owner, record := range owners {
		if owner != id && (strings.EqualFold(record.Name, dir.Name) || strings.EqualFold(record.Previous, dir.Name)) {
			return fmt.Errorf("导出目录 %s 已属于另一个来源", dir.Name)
		}
	}
	// Finish a previous move first, even if the source was rebound under another name.
	for {
		if loc.Previous != "" {
			if err := moveExportDirectory(root, loc.Previous, loc.Name); err != nil {
				return err
			}
			if err := ensureDirectory(filepath.Join(root, loc.Name)); err != nil {
				return err
			}
			prev := loc.Previous
			loc.Previous = ""
			owners[id] = loc
			if err := ent.WithTx(ctx, db, func(tx *ent.Tx) error {
				if err := relocateSubtitlePaths(ctx, tx.Client(), filepath.Join(root, prev), filepath.Join(root, loc.Name)); err != nil {
					return err
				}
				return database.SaveSetting(ctx, tx.Client(), key, owners)
			}); err != nil {
				return err
			}
			if strings.HasPrefix(prev, "已刮削"+string(filepath.Separator)) {
				if err := recycleEmpty(root, filepath.Dir(prev)); err != nil {
					return err
				}
				if err := recycleEmpty(root, "已刮削"); err != nil {
					return err
				}
			}
		}
		if loc.Name == dir.Name {
			return ensureDirectory(filepath.Join(root, loc.Name))
		}
		if err := recycleEmpty(root, dir.Name); err != nil {
			return err
		}
		if _, err := os.Lstat(filepath.Join(root, dir.Name)); err == nil {
			return fmt.Errorf("导出目录 %s 已存在，请先确认归属", dir.Name)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		prev := loc.Name
		if prev == "" {
			prev = filepath.Join("已刮削", account, dir.ID)
		}
		loc = importLocation{Name: dir.Name, Previous: prev}
		owners[id] = loc
		if err := database.SaveSetting(ctx, db, key, owners); err != nil {
			return err
		}
	}
}

func ensureDirectory(path string) error {
	if err := os.MkdirAll(path, 0755); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("无效的媒体目录 %s", path)
	}
	return nil
}

// Keep empty, superseded directories on the same filesystem in a hidden recycle directory.
func recycleEmpty(root, rel string) error {
	if !filepath.IsLocal(rel) || rel == "." {
		return errors.New("invalid legacy directory")
	}
	name := filepath.Join(root, rel)
	info, err := os.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return nil
	}
	real, err := filepath.EvalSymlinks(name)
	if err != nil {
		return err
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	if real != filepath.Join(realRoot, rel) {
		return fmt.Errorf("符号链接目录 %s", name)
	}
	entries, err := os.ReadDir(name)
	if err != nil || len(entries) > 0 {
		return err
	}
	trash := filepath.Join(root, ".miyabi-trash")
	if err := ensureDirectory(trash); err != nil {
		return err
	}
	return os.Rename(name, filepath.Join(trash, uuid.NewString()))
}

func ownsLegacyMovie(ctx context.Context, db *ent.Client, dir, code string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	managed := false
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 || domain.IsVideo(entry.Name()) {
			return false, nil
		}
		if entry.IsDir() || !strings.EqualFold(filepath.Ext(entry.Name()), ".strm") {
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return false, err
		}
		id := ParseSTRMFileID(string(body))
		if id == "" {
			return false, nil
		}
		ok, err := db.File.Query().Where(file.FileIDEQ(id), file.HasMovieWith(movie.CodeEQ(code))).Exist(ctx)
		if err != nil || !ok {
			return false, err
		}
		managed = true
	}
	return managed, nil
}
