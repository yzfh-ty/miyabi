package scan

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"github.com/ppxb/miyabi/internal/atomicfile"
	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/drive"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/ent/file"
	"github.com/ppxb/miyabi/internal/export"
	"github.com/ppxb/miyabi/internal/pan"
)

func sidecarKind(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".nfo":
		return "NFO"
	case ".jpg", ".jpeg", ".png", ".webp":
		if strings.Contains(strings.ToLower(name), "fanart") || strings.Contains(strings.ToLower(name), "backdrop") {
			return "背景图"
		}
		return "图片"
	case ".srt", ".ass", ".ssa", ".vtt", ".sub", ".idx", ".sup":
		return "字幕"
	}
	return ""
}

func hasSidecar(video, kind string, videoCount int, entries []pan.File) bool {
	stem := strings.ToLower(strings.TrimSuffix(video, filepath.Ext(video)))
	for _, entry := range entries {
		if sidecarKind(entry.Name) != kind {
			continue
		}
		name := strings.ToLower(strings.TrimSuffix(entry.Name, filepath.Ext(entry.Name)))
		if name == stem || strings.HasPrefix(name, stem+".") || strings.HasPrefix(name, stem+"-") {
			return true
		}
		switch kind {
		case "图片", "背景图":
			return true
		case "NFO":
			if name == "movie" || videoCount == 1 {
				return true
			}
		case "字幕":
			if videoCount == 1 {
				return true
			}
		}
	}
	return false
}

func safeComponent(name string) bool {
	return filepath.IsLocal(name) && name != "." && !strings.ContainsAny(name, "/\\\x00")
}

func manifestKey(source domain.LibrarySource, root string) string {
	return "pan.import.files." + filepath.Join("已刮削", source.AccountID, source.Directory.ID) + "." + root
}

func (r *scanRun) discoverOnly() bool {
	p := r.payload
	return p.Incremental && !p.Rebuild && p.TargetID == "" && p.Changes == nil
}

func (r *scanRun) importPrescraped(ctx context.Context) error {
	if err := r.scanner.importLock.Lock(ctx); err != nil {
		return err
	}
	defer r.scanner.importLock.Unlock()
	source := r.session.Source()
	cfg := r.scanner.exportMgr.Config()
	if err := cfg.Validate(); err != nil {
		return err
	}
	if !safeComponent(source.AccountID) || !safeComponent(source.Directory.ID) {
		return errors.New("invalid media root")
	}
	base := source.Directory.Name
	if err := export.ValidateSourceDirectory(base); err != nil {
		return err
	}
	if err := r.scanner.exportMgr.WithConfig(func(active export.Config) error {
		if active != cfg {
			return errors.New("导出设置已变更")
		}
		return r.session.WithSource(ctx, func() error {
			return export.PrepareImportRoot(ctx, r.scanner.db, cfg.EmbyDir, source.AccountID, source.Directory)
		})
	}); err != nil {
		return err
	}
	r.payload.ScanID = uuid.NewString()
	key := manifestKey(source, cfg.EmbyDir)
	old, _, err := database.LoadSetting[importFiles](ctx, r.scanner.db, key)
	if err != nil {
		return err
	}
	var knownFolders map[string]string
	if r.discoverOnly() {
		knownFolders, _, err = database.LoadSetting[map[string]string](ctx, r.scanner.db, database.FolderIndexKey(source))
		if err != nil {
			return err
		}
	}
	currentFiles := importFiles{}
	dirs := []Directory{{ID: source.Directory.ID, Path: ""}}
	if r.payload.Changes != nil {
		dirs, err = r.eventDirectories(ctx)
		if err != nil {
			return err
		}
	} else if r.payload.TargetID != "" && r.payload.TargetID != source.Directory.ID {
		info, err := drive.SourceInfo(ctx, r.session, r.payload.TargetID)
		if err != nil {
			return err
		}
		// A single-file offline result needs its parent listing to find matching sidecars.
		directoryID := info.ID
		if !info.IsDirectory {
			directoryID = info.ParentID
		}
		parts := []string{}
		inside := false
		for _, node := range info.Path {
			if inside {
				if !safeComponent(node.Name) {
					return errors.New("无效的网盘目录名")
				}
				parts = append(parts, node.Name)
			}
			if node.ID == source.Directory.ID {
				inside = true
			}
		}
		if !inside || !safeComponent(info.Name) {
			return drive.ErrSourceChanged
		}
		if info.IsDirectory {
			parts = append(parts, info.Name)
		} else if len(info.Path) == 0 || info.Path[len(info.Path)-1].ID != directoryID {
			return drive.ErrSourceChanged
		}
		rel := filepath.Join(parts...)
		r.payload.TargetFile = false
		r.payload.TargetPath = filepath.ToSlash(filepath.Join(source.Directory.Path, rel))
		dirs = []Directory{{ID: directoryID, Path: rel}}
		for name, mark := range old {
			if rel != "" && !strings.HasPrefix(name, rel+string(filepath.Separator)) {
				currentFiles[name] = mark
			}
		}
	}
	seen := make(map[string]bool, len(dirs))
	for _, dir := range dirs {
		seen[dir.ID] = true
	}
	listing := r.session
	if source.Provider == drive.Provider115 && r.scanner.pace != nil {
		listing = pacedSession{Session: r.session, run: r}
	}
	var failed []error
	r.payload.Scan = domain.ScanProgress{Stage: "scanning", DirectoriesDiscovered: len(dirs)}
	for len(dirs) > 0 {
		dir := dirs[0]
		dirs = dirs[1:]
		if err := r.checkpoint(ctx); err != nil {
			return err
		}
		cloudPath := filepath.ToSlash(filepath.Join(source.Directory.Path, dir.Path))
		if thumbnailDirectory(dir.Path) {
			continue
		}
		if dir.ID != source.Directory.ID && knownFolders[dir.ID] == cloudPath && cloudPath != "" {
			r.payload.Scan.DirectoriesSkipped++
			continue
		}
		entries, err := drive.DirectoryEntries(ctx, listing, dir.ID)
		if errors.Is(err, drive.ErrDirectoryIncomplete) {
			if err := r.recordDirectoryRetry(ctx); err != nil {
				return err
			}
			entries, err = drive.DirectoryEntries(ctx, listing, dir.ID)
		}
		if err != nil {
			return err
		}
		r.rememberFolder(dir.ID, cloudPath)
		r.payload.Scan.DirectoriesScanned++
		if dir.Shallow {
			entries = changedEntries(entries, r.payload.Changes.Folders[dir.ID].Files)
		}
		var videos, sidecars []pan.File

		for _, item := range entries {
			if !safeComponent(item.Name) {
				return errors.New("网盘文件名无法映射到导出目录")
			}
			if item.IsDirectory {
				if !seen[item.ID] && !thumbnailDirectory(item.Name) {
					seen[item.ID] = true
					r.payload.Scan.DirectoriesDiscovered++
					dirs = append(dirs, Directory{ID: item.ID, Path: filepath.Join(dir.Path, item.Name)})
				}
				continue
			}
			if domain.IsVideo(item.Name) {
				videos = append(videos, item)
			} else if kind := sidecarKind(item.Name); kind != "" {
				sidecars = append(sidecars, item)
			}
		}
		if len(videos)+len(sidecars) == 0 {
			continue
		}
		local := filepath.Join(cfg.EmbyDir, base, dir.Path)
		if err := r.scanner.exportMgr.WithConfig(func(active export.Config) error {
			if active != cfg {
				return errors.New("导出设置已变更")
			}
			return prepareImportDir(cfg.EmbyDir, filepath.Join(base, dir.Path))
		}); err != nil {
			return err
		}
		for _, v := range videos {
			for _, kind := range []string{"NFO", "图片", "背景图", "字幕"} {
				if !hasSidecar(v.Name, kind, len(videos), sidecars) {
					slog.InfoContext(ctx, "网盘无对应侧车文件", "file", filepath.Join(dir.Path, v.Name), "kind", kind)
				}
			}
		}
		stems := map[string]int{}
		for _, v := range videos {
			stems[strings.ToLower(strings.TrimSuffix(v.Name, filepath.Ext(v.Name)))]++
		}
		changed := false
		var pending []pan.File
		for _, entry := range sidecars {
			info, err := os.Lstat(filepath.Join(local, entry.Name))
			if errors.Is(err, os.ErrNotExist) {
				pending = append(pending, entry)
			} else if err != nil {
				return err
			} else if previous, ok := old[filepath.Join(dir.Path, entry.Name)]; ok && info.Mode().IsRegular() {
				rel := filepath.Join(dir.Path, entry.Name)
				currentFiles[rel] = previous
				if previous.Size != info.Size() || previous.Modified != info.ModTime().UnixNano() {
					continue
				}
				if previous.SHA1 == "" {
					if info.Size() > 64<<20 || entry.SHA1 == "" {
						continue
					}
					// Legacy records only stored size and mtime. Compare with the local
					// copy once instead of downloading all artwork after an upgrade.
					content, err := os.ReadFile(filepath.Join(local, entry.Name))
					if err != nil {
						return err
					}
					if !strings.EqualFold(pan.SHA1(content), entry.SHA1) {
						continue
					}
					previous.SHA1 = entry.SHA1
					currentFiles[rel] = previous
				}
				if previous.ID != entry.ID || previous.Size != entry.Size || entry.SHA1 != "" && !strings.EqualFold(entry.SHA1, previous.SHA1) {
					pending = append(pending, entry)
				}
			} else if !info.Mode().IsRegular() {
				return errors.New("侧车文件目标不是普通文件")
			}
		}
		for _, entry := range pending {
			rel := filepath.Join(dir.Path, entry.Name)
			mark, err := r.downloadSidecar(ctx, cfg, filepath.Join(local, entry.Name), entry, currentFiles[rel])
			if err != nil {
				if pan.LimitDelay(err) > 0 {
					return err
				}
				failed = append(failed, fmt.Errorf("网盘侧车下载失败 %s: %w", rel, err))
				continue
			}
			if mark.ID != "" {
				currentFiles[rel] = mark
				changed = true
			}
		}

		err = r.scanner.exportMgr.WithConfig(func(current export.Config) error {
			if current != cfg {
				return errors.New("导出设置已变更，请重新扫描")
			}
			return r.session.Commit(ctx, func(tx *ent.Tx) error {
				for _, v := range videos {
					err := tx.File.Create().SetFileID(v.ID).SetScanID(r.payload.ScanID).
						SetRootID(source.Directory.ID).SetAccountID(source.AccountID).
						SetPickCode(v.PickCode).SetParentID(dir.ID).SetName(v.Name).
						SetPath(filepath.ToSlash(filepath.Join(source.Directory.Path, dir.Path, v.Name))).
						SetSize(v.Size).SetSha1(v.SHA1).SetUploadTime(v.UploadTime).
						OnConflictColumns(file.FieldAccountID, file.FieldFileID).UpdateNewValues().
						Update(preserveLocalImport).Exec(ctx)
					if err != nil {
						return err
					}
					name := importName(v.Name, v.ID, stems)
					if err := writeImportFile(filepath.Join(local, name), export.STRMContent(current.PublicURL, domain.FileReference(source.AccountID, v.ID), current.STRMToken)); err != nil {
						return err
					}
					info, err := os.Stat(filepath.Join(local, name))
					if err != nil {
						return err
					}
					rel := filepath.Join(dir.Path, name)
					currentFiles[rel] = importFile{ID: v.ID, Size: info.Size(), Modified: info.ModTime().UnixNano()}
					if old[rel] != currentFiles[rel] {
						changed = true
					}
				}
				if changed && r.scanner.notifier != nil {
					return r.scanner.notifier.NotifyUpdatedTx(ctx, tx, local)
				}
				return nil
			})
		})
		if err != nil {
			return err
		}
		r.payload.Scan.VideoFiles += len(videos)
	}
	if len(failed) > 0 {
		r.payload.DirectoryRetried = true
		// Do not mark an incomplete subtree discovered: its next attempt
		// must revisit all ancestors to reach the failed sidecar.
		r.folderPaths = nil
	}
	if r.payload.Changes != nil {
		retainUnchanged(old, currentFiles, r.payload.Changes)
	}
	if err := r.finishImport(ctx, cfg, base, key, old, currentFiles); err != nil {
		return err
	}
	if err := errors.Join(failed...); err != nil {
		return err
	}
	r.payload.Scan.Stage = "done"
	return ReportScan(ctx, r.scanner.db.Task, r.taskID, *r.payload, r.scanner.tasksSvc)
}

// The same cloud video can acquire a different STRM name when a sibling
// shares its stem. Invalidate the NFO link only if the source itself moved.
func preserveLocalImport(u *ent.FileUpsert) {
	const sameSource = "CASE WHEN " + file.FieldRootID + " = excluded." + file.FieldRootID +
		" AND " + file.FieldPath + " = excluded." + file.FieldPath + " THEN "
	u.Set(file.FieldMovieID, sql.Expr(sameSource+file.FieldMovieID+" END"))
	u.Set(file.FieldSidecarSignature, sql.Expr(sameSource+file.FieldSidecarSignature+" ELSE '' END"))
}

func (r *scanRun) downloadSidecar(ctx context.Context, cfg export.Config, name string, item pan.File, previous importFile) (mark importFile, err error) {
	body, err := r.session.Read(ctx, item.PickCode, 64<<20)
	if err != nil {
		return mark, err
	}
	if int64(len(body)) != item.Size || item.SHA1 != "" && !strings.EqualFold(pan.SHA1(body), item.SHA1) {
		return mark, errors.New("侧车文件校验失败")
	}
	err = r.scanner.exportMgr.WithConfig(func(active export.Config) error {
		if active != cfg {
			return errors.New("导出设置已变更")
		}
		return r.session.WithSource(ctx, func() error {
			// Recheck ownership after the network read. Preserve local edits.
			before, statErr := os.Lstat(name)
			if statErr == nil {
				if !before.Mode().IsRegular() || previous.ID == "" || before.Size() != previous.Size || before.ModTime().UnixNano() != previous.Modified {
					return nil
				}
				local, err := os.ReadFile(name)
				if err != nil {
					return err
				}
				if !strings.EqualFold(pan.SHA1(local), previous.SHA1) {
					return nil
				}
			} else if !errors.Is(statErr, os.ErrNotExist) {
				return statErr
			}
			if err := writeImportFile(name, body); err != nil {
				return err
			}
			info, err := os.Lstat(name)
			if err != nil {
				return err
			}
			mark = importFile{ID: item.ID, Size: info.Size(), Modified: info.ModTime().UnixNano(), SHA1: pan.SHA1(body)}
			return nil
		})
	})
	return mark, err
}

func prepareImportDir(root, rel string) error {
	if err := os.MkdirAll(root, 0755); err != nil {
		return err
	}
	p := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		p = filepath.Join(p, part)
		if err := os.Mkdir(p, 0755); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("无效的导出目录 %s", p)
		}
	}
	return nil
}

func writeImportFile(path string, body []byte) error {
	info, err := os.Lstat(path)
	if err == nil {
		if !info.Mode().IsRegular() {
			return errors.New("导出目标不是普通文件")
		}
		old, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.Equal(old, body) {
			return nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return atomicfile.WriteFile(path, body, 0644)
}
