package export

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/ppxb/miyabi/internal/atomicfile"
	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/ent/setting"
	"github.com/ppxb/miyabi/internal/nfo"
	"github.com/ppxb/miyabi/internal/pan"
)

func generatedExportName(name, stem string) bool {
	if name == "poster.jpg" || name == "fanart.jpg" || name == "movie.nfo" ||
		name == stem+".nfo" || name == stem+".strm" {
		return true
	}
	if !strings.HasPrefix(name, stem+"-cd") || !strings.HasSuffix(name, ".strm") {
		return false
	}
	digits := strings.TrimSuffix(strings.TrimPrefix(name, stem+"-cd"), ".strm")
	if digits == "" || digits[0] == '0' {
		return false
	}
	for _, char := range digits {
		if char < '0' || char > '9' {
			return false
		}
	}
	return true
}

func hasMiyabiMarker(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	body, err := io.ReadAll(io.LimitReader(f, 4<<20))
	if err != nil {
		return false, err
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".nfo":
		if filepath.Base(path) == "movie.nfo" {
			return IsGeneratedFolderNFO(body), nil
		}
		return bytes.Contains(body, []byte("<miyabi_")), nil
	case ".strm":
		return ParseSTRMFileID(string(body)) != "", nil
	default:
		return false, nil
	}
}

// RecycleMovieExport moves managed exports to the same volume's recycle directory.
// In a mixed directory, only explicitly marked regular files can be attributed to Miyabi.
func RecycleMovieExport(root, code string) (bool, error) {
	if root == "" || code == "" {
		return false, nil
	}
	dir := EmbyMovieDir(root, code)
	real, err := filepath.EvalSymlinks(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	base, err := filepath.EvalSymlinks(root)
	if err != nil {
		return false, err
	}
	if real != EmbyMovieDir(base, code) {
		return false, fmt.Errorf("导出目录包含符号链接 %s", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	stem := nfo.FileStem(code)
	var marked []string
	mixed := false
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() || !generatedExportName(name, stem) {
			mixed = true
			continue
		}
		switch filepath.Ext(name) {
		case ".strm", ".nfo":
			owned, err := hasMiyabiMarker(filepath.Join(dir, name))
			if err != nil {
				return false, err
			}
			if owned {
				marked = append(marked, name)
			} else {
				mixed = true
			}
		}
	}
	if len(marked) == 0 && len(entries) > 0 {
		return false, nil
	}
	trash := filepath.Join(root, ".miyabi-trash")
	if err := ensureDirectory(trash); err != nil {
		return false, err
	}
	dest := filepath.Join(trash, uuid.NewString()+"-"+stem)
	if !mixed {
		if err := os.Rename(dir, dest); err != nil {
			return false, err
		}
		return true, recycleEmpty(root, filepath.Join(ProjectDirectory, filepath.Dir(MovieRelativeDir(code))))
	}
	if err := os.Mkdir(dest, 0755); err != nil {
		return false, err
	}
	for _, name := range marked {
		if err := os.Rename(filepath.Join(dir, name), filepath.Join(dest, name)); err != nil {
			return false, err
		}
	}
	return true, nil
}

// RecycleAccountImports consults each source's own publication manifest, leaving
// changed and user-provided files alone even when they share an export directory.
func RecycleAccountImports(ctx context.Context, tx *ent.Tx, root, account string, notifier MediaNotifier) error {
	key := "export.import-directories.v1." + root
	owners, _, err := database.LoadSetting[map[string]importLocation](ctx, tx.Client(), key)
	if err != nil {
		return err
	}
	changed := false
	for owner, location := range owners {
		who, id, ok := strings.Cut(owner, "/")
		if !ok || who != account {
			continue
		}
		if err := ValidateSourceDirectory(location.Name); err != nil {
			return err
		}
		if !filepath.IsLocal(id) || filepath.Base(id) != id || id == "." {
			return fmt.Errorf("invalid import identity")
		}
		manifestKey := "pan.import.files." + filepath.Join("已刮削", account, id) + "." + root
		marks, _, err := database.LoadSetting[map[string]struct {
			Size     int64
			Modified int64
		}](ctx, tx.Client(), manifestKey)
		if err != nil {
			return err
		}
		base := location.Name
		if location.Previous != "" {
			if _, err := os.Lstat(filepath.Join(root, base)); errors.Is(err, os.ErrNotExist) {
				base = location.Previous
			}
		}
		if !filepath.IsLocal(base) || base == "." {
			return fmt.Errorf("invalid import directory")
		}
		parents := map[string]bool{base: true}
		for rel, mark := range marks {
			if !filepath.IsLocal(rel) || rel == "." {
				return fmt.Errorf("invalid import file")
			}
			for parent := filepath.Dir(rel); parent != "."; parent = filepath.Dir(parent) {
				parents[filepath.Join(base, parent)] = true
			}
			name := filepath.Join(root, base, rel)
			info, err := os.Lstat(name)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() || info.Size() != mark.Size || info.ModTime().UnixNano() != mark.Modified {
				continue
			}
			real, err := filepath.EvalSymlinks(name)
			if err != nil {
				return err
			}
			realRoot, err := filepath.EvalSymlinks(root)
			if err != nil {
				return err
			}
			if real != filepath.Join(realRoot, base, rel) {
				continue
			}
			trash := filepath.Join(root, ".miyabi-trash")
			if err := ensureDirectory(trash); err != nil {
				return err
			}
			if err := os.Rename(name, filepath.Join(trash, uuid.NewString()+"-"+filepath.Base(name))); err != nil {
				return err
			}
		}
		dirs := make([]string, 0, len(parents))
		for dir := range parents {
			dirs = append(dirs, dir)
		}
		sort.Sort(sort.Reverse(sort.StringSlice(dirs)))
		for _, dir := range dirs {
			if err := recycleEmpty(root, dir); err != nil {
				return err
			}
		}
		if notifier != nil {
			if err := notifier.NotifyUpdatedTx(ctx, tx, filepath.Join(root, base)); err != nil {
				return err
			}
		}
		if _, err := tx.Setting.Delete().Where(setting.KeyEQ(manifestKey)).Exec(ctx); err != nil {
			return err
		}
		if _, err := os.Lstat(filepath.Join(root, base)); errors.Is(err, os.ErrNotExist) {
			delete(owners, owner)
			changed = true
		} else if err != nil {
			return err
		}
	}
	if changed {
		return database.SaveSetting(ctx, tx.Client(), key, owners)
	}
	return nil
}

// RepairSharedLinks only touches STRMs pointing at a disconnected account. If
// no surviving file is exported yet, reuse one of those managed paths for it.
func RepairSharedLinks(cfg Config, code string, removed map[string]bool, kept []pan.File) error {
	dir := EmbyMovieDir(cfg.EmbyDir, code)
	real, err := filepath.EvalSymlinks(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	root, err := filepath.EvalSymlinks(cfg.EmbyDir)
	if err != nil {
		return err
	}
	if real != EmbyMovieDir(root, code) {
		return fmt.Errorf("导出目录包含符号链接 %s", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	stem := nfo.FileStem(code)
	var stale []string
	present := map[string]bool{}
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".strm") || !generatedExportName(e.Name(), stem) {
			continue
		}
		name := filepath.Join(dir, e.Name())
		body, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		id := ParseSTRMFileID(string(body))
		if removed[id] {
			stale = append(stale, name)
		} else {
			present[id] = true
		}
	}
	sortFiles(kept)
	var missing []pan.File
	for _, f := range kept {
		if !present[f.ID] {
			missing = append(missing, f)
		}
	}
	for i, name := range stale {
		if i < len(missing) {
			if err := atomicfile.WriteFile(name, STRMContent(cfg.PublicURL, missing[i].ID, cfg.STRMToken), 0644); err != nil {
				return err
			}
			continue
		}
		trash := filepath.Join(root, ".miyabi-trash")
		if err := ensureDirectory(trash); err != nil {
			return err
		}
		if err := os.Rename(name, filepath.Join(trash, uuid.NewString()+"-"+filepath.Base(name))); err != nil {
			return err
		}
	}
	return nil
}

// RecycleRenamedFile moves an obsolete generated file off the live media path.
func RecycleRenamedFile(root, path string) error {
	actual, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	base, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || !filepath.IsLocal(rel) || actual != filepath.Join(base, rel) {
		return fmt.Errorf("无效的导出路径 %s", path)
	}
	trash := filepath.Join(root, ".miyabi-trash")
	if err := ensureDirectory(trash); err != nil {
		return err
	}
	return os.Rename(path, filepath.Join(trash, uuid.NewString()+"-"+filepath.Base(path)))
}
