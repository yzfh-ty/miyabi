package drive

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ppxb/miyabi/internal/codeid"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/domain/download"
	subtitlemeta "github.com/ppxb/miyabi/internal/domain/subtitle"
	"github.com/ppxb/miyabi/internal/ent/file"
	"github.com/ppxb/miyabi/internal/ent/movie"
	"github.com/ppxb/miyabi/internal/export"
	"github.com/ppxb/miyabi/internal/nfo"
	"github.com/ppxb/miyabi/internal/pan"
)

const maxOrganizeSubtitleBytes = 5 << 20 // 5 MiB

var ErrNoOrganizeVideos = domain.E(domain.KindInvalid, "下载结果中没有达到 100 MiB 的视频，文件保留在暂存目录", nil)

type organizeClient interface {
	accountClient
	Move(context.Context, string, string, string) error
	Rename(context.Context, string, string, string) error
	CreateDirectory(context.Context, string, string, string) (pan.Directory, error)
}

type deleteClient interface {
	Delete(ctx context.Context, token, parentID string, fileIDs ...string) error
}

type stagingEntry struct {
	file        pan.File
	containerID string
}

// PlanStagingOrganize groups qualifying completed videos currently inside the
// staging directory (including non-reserved subdirectories) by catalogue number
// and returns a move plan per code without changing the cloud. skipDirs lists
// folder IDs owned by tracked offline downloads that must not be touched here.
func (d *Drive) PlanStagingOrganize(ctx context.Context, source domain.LibrarySource, skipDirs ...map[string]bool) (map[string][]download.OrganizeFile, error) {
	var skip map[string]bool
	if len(skipDirs) > 0 {
		skip = skipDirs[0]
	}
	return d.PlanStagingOrganizeFiltered(ctx, source, skip, nil)
}

// PlanStagingOrganizeFiltered applies the exclusion after identifying the
// catalogue number, before allocating names for any remaining files.
func (d *Drive) PlanStagingOrganizeFiltered(ctx context.Context, source domain.LibrarySource, skip map[string]bool, exclude func(string, pan.File) bool, eventRoots ...map[string]bool) (map[string][]download.OrganizeFile, error) {
	if source.DownloadDirectory == nil || source.DownloadDirectory.ID == source.Directory.ID {
		return nil, ErrSourceChanged
	}
	sess, client, err := d.organizeSession(ctx, source, source.Directory.ID)
	if err != nil {
		return nil, err
	}
	if err := accountWithCredentialError(ctx, sess, func(token string) error {
		return validateOrganizePair(ctx, client, token, source.OfflineDirectory().ID, source.Directory.ID)
	}); err != nil {
		return nil, err
	}
	staging := source.DownloadSource()
	grouped, subsByParent, err := d.collectStagingVideos(ctx, sess, source, staging.Directory.ID, skip, exclude, eventRoots...)
	if err != nil {
		return nil, err
	}

	codesPerParent := make(map[string]map[string]bool)
	for code, entries := range grouped {
		for _, item := range entries {
			if codesPerParent[item.file.ParentID] == nil {
				codesPerParent[item.file.ParentID] = make(map[string]bool)
			}
			codesPerParent[item.file.ParentID][code] = true
		}
	}

	plans := make(map[string][]download.OrganizeFile, len(grouped))
	for code, entries := range grouped {
		videos := make([]pan.File, len(entries))
		metaByID := make(map[string]stagingEntry, len(entries))
		for i, item := range entries {
			videos[i] = item.file
			metaByID[item.file.ID] = item
		}
		named, err := d.namedOrganizeVideos(ctx, source, code, videos)
		if err != nil {
			return nil, err
		}
		plan := make([]download.OrganizeFile, 0, len(named))
		seenParents := make(map[string]bool)
		var candidateSubs []stagingEntry
		for _, video := range named {
			meta := metaByID[video.ID]
			plan = append(plan, download.OrganizeFile{
				ID:          video.ID,
				Name:        video.Name,
				ParentID:    meta.file.ParentID,
				ContainerID: meta.containerID,
			})
			if !seenParents[meta.file.ParentID] {
				seenParents[meta.file.ParentID] = true
				candidateSubs = append(candidateSubs, subsByParent[meta.file.ParentID]...)
			}
		}
		if len(candidateSubs) > 0 {
			subs := make([]pan.File, len(candidateSubs))
			subMeta := make(map[string]stagingEntry, len(candidateSubs))
			for i, item := range candidateSubs {
				subs[i] = item.file
				subMeta[item.file.ID] = item
			}
			// Only adopt unmatched folder-wide subtitles when this single video
			// exclusively owns a dedicated staging subdirectory (never the shared
			// staging root or a folder containing multiple movies).
			allowFolderWide := len(videos) == 1 &&
				videos[0].ParentID != staging.Directory.ID &&
				len(codesPerParent[videos[0].ParentID]) == 1
			for _, plannedSub := range planOrganizeSubtitles(videos, named, subs, allowFolderWide) {
				meta := subMeta[plannedSub.ID]
				plannedSub.ParentID = meta.file.ParentID
				plannedSub.ContainerID = meta.containerID
				plan = append(plan, plannedSub)
			}
		}
		plans[code] = plan
	}
	return plans, nil
}

// collectStagingVideos traverses the staging directory and any non-reserved
// subdirectories, returning completed qualifying videos grouped by catalogue
// number together with completed subtitle files indexed by parent directory.
func (d *Drive) collectStagingVideos(ctx context.Context, sess *accountSession, source domain.LibrarySource, stagingID string, skipDirs map[string]bool, exclude func(string, pan.File) bool, eventRoots ...map[string]bool) (map[string][]stagingEntry, map[string][]stagingEntry, error) {
	staging := source.DownloadSource()
	groups := make(map[string][]stagingEntry)
	subsByParent := make(map[string][]stagingEntry)

	type dirNode struct {
		id          string
		name        string
		containerID string
	}
	queue := []dirNode{{id: stagingID}}
	visited := map[string]bool{stagingID: true}

	for next := 0; next < len(queue); next++ {
		node := queue[next]
		err := WalkFilePages(ctx, func(offset int) (pan.FilePage, error) {
			return sess.List(ctx, node.id, offset)
		}, func(page pan.FilePage) (bool, error) {
			if !slices.ContainsFunc(page.Path, func(dir pan.Directory) bool { return dir.ID == staging.Directory.ID }) {
				return false, ErrSourceChanged
			}
			for _, entry := range page.Files {
				if node.id == stagingID && len(eventRoots) > 0 && eventRoots[0] != nil && !eventRoots[0][entry.ID] && !(!entry.IsDirectory && isOrganizeSubtitle(entry)) {
					continue
				}
				if skipDirs[entry.ID] {
					continue
				}
				if entry.IsDirectory {
					if visited[entry.ID] {
						continue
					}
					visited[entry.ID] = true
					containerID := node.containerID
					if containerID == "" {
						containerID = entry.ID
					}
					queue = append(queue, dirNode{id: entry.ID, name: entry.Name, containerID: containerID})
					continue
				}
				if !entry.Complete {
					continue
				}
				if isOrganizeSubtitle(entry) {
					subsByParent[node.id] = append(subsByParent[node.id], stagingEntry{file: entry, containerID: node.containerID})
					continue
				}
				if !domain.IsVideo(entry.Name) || entry.Size < domain.MinVideoSize {
					continue
				}
				code, ok := codeid.Parse(entry.Name)
				if !ok && node.name != "" {
					code, ok = codeid.Parse(node.name)
				}
				if !ok {
					continue
				}
				normalized := codeid.Normalize(code)
				if exclude != nil && exclude(normalized, entry) {
					continue
				}
				groups[normalized] = append(groups[normalized], stagingEntry{file: entry, containerID: node.containerID})
			}
			return true, nil
		})
		if err != nil {
			return nil, nil, err
		}
	}
	return groups, subsByParent, nil
}

func validateDirectoryPair(staging, target pan.FilePage, stagingID, targetID string) error {
	if stagingID == "" || stagingID == "0" || stagingID == targetID || len(staging.Path) == 0 || len(target.Path) == 0 {
		return domain.E(domain.KindInvalid, "请选择不同的临时目录和整理后目录", nil)
	}
	if slices.ContainsFunc(target.Path, func(dir pan.Directory) bool { return dir.ID == stagingID }) ||
		slices.ContainsFunc(staging.Path, func(dir pan.Directory) bool { return dir.ID == targetID }) {
		return domain.E(domain.KindInvalid, "临时目录与整理后目录不能互相包含", nil)
	}
	return nil
}

func validateOrganizePair(ctx context.Context, client accountClient, token, stagingID, targetID string) error {
	page, err := client.List(ctx, token, targetID, 0, 1)
	if err != nil {
		return err
	}
	temp, err := client.List(ctx, token, stagingID, 0, 1)
	if err != nil {
		return err
	}
	return validateDirectoryPair(temp, page, stagingID, targetID)
}

// ValidateOrganizeTarget checks distinct, non-overlapping cloud directories.
// The download directory is the staging directory saved with the media mount.
func (d *Drive) ValidateOrganizeTarget(ctx context.Context, accountID, targetID string) error {
	sess, err := d.accountSessionFor(ctx, accountID)
	if err != nil {
		return err
	}
	if err := checkOrganizeSession(sess, targetID); err != nil {
		return err
	}
	return accountWithCredentialError(ctx, sess, func(token string) error {
		return validateOrganizePair(ctx, sess.client, token, sess.source.OfflineDirectory().ID, targetID)
	})
}

func checkOrganizeSession(sess *accountSession, targetID string) error {
	if sess.provider != Provider115 {
		return domain.E(domain.KindInvalid, "整理模式目前仅支持 115", nil)
	}
	if sess.source.DownloadDirectory == nil {
		return domain.E(domain.KindInvalid, "请在源管理中选择临时目录和整理后目录，原文件保留", nil)
	}
	if targetID != sess.source.Directory.ID {
		return ErrSourceChanged
	}
	return nil
}

func accountWithCredentialError(ctx context.Context, sess *accountSession, fn func(string) error) error {
	_, err := accountWithCredential(ctx, sess, func(token string) (struct{}, error) { return struct{}{}, fn(token) })
	return err
}

func (d *Drive) organizeSession(ctx context.Context, source domain.LibrarySource, targetID string) (*accountSession, organizeClient, error) {
	authVersion := d.AuthorizationVersion(source.AccountID)
	sess, err := d.accountSessionFor(ctx, source.AccountID)
	if err != nil {
		return nil, nil, err
	}
	if err := checkOrganizeSession(sess, targetID); err != nil {
		return nil, nil, err
	}
	if sess.source.Directory.ID != source.Directory.ID ||
		sess.source.OfflineDirectory().ID != source.OfflineDirectory().ID {
		return nil, nil, ErrSourceChanged
	}
	sess.authVersion = authVersion
	sess.credVersion = d.accountCredVersion(source.AccountID)
	client, ok := sess.client.(organizeClient)
	if !ok {
		return nil, nil, fmt.Errorf("115 client does not support organizing files")
	}
	return sess, client, nil
}

// PlanOrganizeOffline selects qualifying videos and matching accompanying
// subtitles inside this download's reported output. Small auxiliary videos
// remain untouched.
func (d *Drive) PlanOrganizeOffline(ctx context.Context, source domain.LibrarySource, fileID, targetID, code string) ([]download.OrganizeFile, error) {
	return d.planOrganizeOffline(ctx, source, fileID, targetID, code, false)
}

// PlanCompletedOfflineOutput requires all qualifying videos to be complete
// before trusting the output of a download that 115 reported as failed.
func (d *Drive) PlanCompletedOfflineOutput(ctx context.Context, source domain.LibrarySource, fileID, targetID, code string) ([]download.OrganizeFile, error) {
	return d.planOrganizeOffline(ctx, source, fileID, targetID, code, true)
}

func (d *Drive) planOrganizeOffline(ctx context.Context, source domain.LibrarySource, fileID, targetID, code string, requireComplete bool) ([]download.OrganizeFile, error) {
	sess, client, err := d.organizeSession(ctx, source, targetID)
	if err != nil {
		return nil, err
	}
	return accountWithCredential(ctx, sess, func(token string) ([]download.OrganizeFile, error) {
		if err := validateOrganizePair(ctx, client, token, sess.source.OfflineDirectory().ID, targetID); err != nil {
			return nil, err
		}
		info, err := client.Info(ctx, token, fileID)
		if err != nil {
			return nil, err
		}
		staging := source.DownloadSource()
		if info.ID == staging.Directory.ID || !WithinSource(info, staging) {
			return nil, domain.E(domain.KindConflict, "下载结果不在临时目录中，保留原文件", nil)
		}
		var videos []pan.File
		var subtitles []pan.File
		queue := []pan.File{info.File}
		for next := 0; next < len(queue); next++ {
			entry := queue[next]
			if !entry.IsDirectory {
				if domain.IsVideo(entry.Name) && entry.Size >= domain.MinVideoSize {
					if requireComplete && !entry.Complete {
						return nil, nil
					}
					videos = append(videos, entry)
				} else if (!requireComplete || entry.Complete) && isOrganizeSubtitle(entry) {
					subtitles = append(subtitles, entry)
				}
				continue
			}
			if err := WalkFilePages(ctx, func(offset int) (pan.FilePage, error) {
				return client.List(ctx, token, entry.ID, offset, panListPageLimit)
			}, func(page pan.FilePage) (bool, error) {
				if !slices.ContainsFunc(page.Path, func(dir pan.Directory) bool { return dir.ID == staging.Directory.ID }) {
					return false, ErrSourceChanged
				}
				queue = append(queue, page.Files...)
				return true, nil
			}); err != nil {
				return nil, err
			}
		}
		if len(videos) == 0 {
			return nil, ErrNoOrganizeVideos
		}
		named, err := d.namedOrganizeVideos(ctx, source, code, videos)
		if err != nil {
			return nil, err
		}
		plan := make([]download.OrganizeFile, 0, len(named)+len(subtitles))
		for _, video := range named {
			planned := download.OrganizeFile{ID: video.ID, Name: video.Name}
			if requireComplete {
				planned.ParentID = video.ParentID
			}
			plan = append(plan, planned)
		}
		plan = append(plan, planOrganizeSubtitles(videos, named, subtitles, info.IsDirectory && len(videos) == 1)...)
		if err := sess.checkSource(); err != nil {
			return nil, err
		}
		return plan, nil
	})
}

// OrganizeOffline applies a persisted plan. Stable IDs allow a retry to confirm
// an already moved video without moving or renumbering it again. Only organized
// videos are returned for library file indexing; planned subtitles are moved
// alongside them on a best-effort basis without blocking video organization.
func (d *Drive) OrganizeOffline(ctx context.Context, source domain.LibrarySource, targetID, code string, plan []download.OrganizeFile) ([]pan.File, error) {
	sess, client, err := d.organizeSession(ctx, source, targetID)
	if err != nil {
		return nil, err
	}
	if source.DownloadDirectory == nil || targetID != source.Directory.ID {
		return nil, ErrSourceChanged
	}
	return accountWithCredential(ctx, sess, func(token string) ([]pan.File, error) {
		if err := validateOrganizePair(ctx, client, token, sess.source.OfflineDirectory().ID, targetID); err != nil {
			return nil, err
		}
		destination := targetID
		for _, name := range strings.Split(filepath.ToSlash(export.MovieRelativeDir(code)), "/") {
			destination, err = ensureOrganizeDirectory(ctx, client, token, destination, name)
			if err != nil {
				return nil, err
			}
		}
		destNames, err := listOrganizeNames(ctx, client, token, destination)
		if err != nil {
			return nil, err
		}
		// Check the whole video batch before changing names or locations, so an
		// existing release leaves this download's videos untouched.
		for _, selected := range plan {
			if selected.Subtitle {
				continue
			}
			if err := destNames.check(selected.ID, selected.Name); err != nil {
				return nil, err
			}
		}
		parentNames := make(map[string]organizeNameIndex)
		var result []pan.File
		isFatalSubtitleErr := func(err error) bool {
			return errors.Is(err, ErrSourceChanged) || errors.Is(err, pan.ErrUnauthorized) || ctx.Err() != nil
		}
		for _, selected := range plan {
			if err := sess.checkSource(); err != nil {
				return nil, err
			}
			info, err := client.Info(ctx, token, selected.ID)
			if err != nil {
				if selected.Subtitle && !isFatalSubtitleErr(err) {
					continue
				}
				return nil, err
			}
			if info.ParentID == destination && info.Name == selected.Name {
				destNames.add(selected.ID, selected.Name)
				if !selected.Subtitle {
					result = append(result, info.File)
				}
				continue
			}
			if selected.ParentID != "" && info.ParentID != selected.ParentID && info.ParentID != destination {
				if selected.Subtitle {
					continue
				}
				return nil, domain.E(domain.KindConflict, "待整理视频已被移出原暂存目录，保留原文件", nil)
			}
			if info.IsDirectory || (!WithinSource(info, source.DownloadSource()) && info.ParentID != destination) {
				if selected.Subtitle {
					continue
				}
				return nil, domain.E(domain.KindConflict, "待整理视频已移出任务目录，保留原文件", nil)
			}
			if err := destNames.check(selected.ID, selected.Name); err != nil {
				if selected.Subtitle {
					continue
				}
				return nil, err
			}
			temporary := ".miyabi-" + selected.ID + filepath.Ext(selected.Name)
			if info.ParentID != destination {
				// A stable temporary name avoids collisions between original part
				// names and the final names assigned to other videos in this batch.
				siblings, ok := parentNames[info.ParentID]
				if !ok {
					siblings, err = listOrganizeNames(ctx, client, token, info.ParentID)
					if err != nil {
						if selected.Subtitle && !isFatalSubtitleErr(err) {
							continue
						}
						return nil, err
					}
					parentNames[info.ParentID] = siblings
				}
				if err := siblings.check(selected.ID, temporary); err != nil {
					if selected.Subtitle {
						continue
					}
					return nil, err
				}
				if err := destNames.check(selected.ID, temporary); err != nil {
					if selected.Subtitle {
						continue
					}
					return nil, err
				}
				if info.Name != temporary {
					if err := client.Rename(ctx, token, selected.ID, temporary); err != nil {
						if selected.Subtitle && !isFatalSubtitleErr(err) {
							continue
						}
						return nil, err
					}
					siblings.remove(selected.ID, info.Name)
					siblings.add(selected.ID, temporary)
				}
				if err := client.Move(ctx, token, selected.ID, destination); err != nil {
					if selected.Subtitle && !isFatalSubtitleErr(err) {
						continue
					}
					return nil, err
				}
				siblings.remove(selected.ID, temporary)
				destNames.add(selected.ID, temporary)
			}
			if err := client.Rename(ctx, token, selected.ID, selected.Name); err != nil {
				if selected.Subtitle && !isFatalSubtitleErr(err) {
					continue
				}
				return nil, err
			}
			if info.ParentID == destination {
				destNames.remove(selected.ID, info.Name)
			} else {
				destNames.remove(selected.ID, temporary)
			}
			destNames.add(selected.ID, selected.Name)
			moved, err := client.Info(ctx, token, selected.ID)
			if err != nil {
				if selected.Subtitle && !isFatalSubtitleErr(err) {
					continue
				}
				return nil, err
			}
			if moved.ParentID != destination || moved.Name != selected.Name {
				if selected.Subtitle {
					continue
				}
				return nil, domain.E(domain.KindBusy, "115 尚未确认整理位置，将自动重试", nil)
			}
			if !selected.Subtitle {
				result = append(result, moved.File)
			}
		}
		return result, nil
	})
}

// CleanupOrganizedTask removes a completed, organized offline download's
// remaining staging folder or leftover non-qualifying file. Because 115 has
// already finished the download and its qualifying videos have been moved out,
// leftover ads, text/html spam, and nested subfolders are deleted immediately
// without being blocked by incomplete flags on junk files. It never deletes
// the staging root itself or any remaining qualifying video.
func (d *Drive) CleanupOrganizedTask(ctx context.Context, source domain.LibrarySource, taskFileID string) error {
	return d.cleanupStagingEntry(ctx, source, taskFileID, true)
}

// CleanupStagingContainer removes an untracked staging subdirectory (or
// leftover non-qualifying file) after all qualifying videos inside it have been
// moved out. It never touches the staging root itself and leaves the entry
// intact if any media or partially downloaded file remains.
func (d *Drive) CleanupStagingContainer(ctx context.Context, source domain.LibrarySource, containerID string) error {
	return d.cleanupStagingEntry(ctx, source, containerID, false)
}

func (d *Drive) cleanupStagingEntry(ctx context.Context, source domain.LibrarySource, entryID string, trustTaskComplete bool) error {
	if source.DownloadDirectory == nil || entryID == "" || entryID == "0" || entryID == source.OfflineDirectory().ID {
		return nil
	}
	sess, client, err := d.organizeSession(ctx, source, source.Directory.ID)
	if err != nil {
		return err
	}
	deleter, ok := client.(deleteClient)
	if !ok {
		return nil
	}
	return accountWithCredentialError(ctx, sess, func(token string) error {
		staging := source.DownloadSource()
		if err := validateOrganizePair(ctx, client, token, staging.Directory.ID, source.Directory.ID); err != nil {
			return err
		}
		info, err := client.Info(ctx, token, entryID)
		if errors.Is(err, pan.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.ID == staging.Directory.ID || !WithinSource(info, staging) {
			return nil
		}
		shouldKeepFile := func(entry pan.File) bool {
			if trustTaskComplete {
				return domain.IsVideo(entry.Name) && entry.Size >= domain.MinVideoSize
			}
			// Manually staged folders can contain unmatched media that we
			// did not organize, including small videos and companion files.
			ext := strings.ToLower(filepath.Ext(entry.Name))
			if domain.IsMedia(entry.Name) || subtitlemeta.Format(ext) != "" {
				return true
			}
			switch ext {
			case ".mp3", ".flac", ".m4a", ".aac", ".wav", ".ogg", ".opus", ".wma", ".ape", ".part", ".tmp", ".crdownload", ".!qb", ".!ut":
				return true
			}
			return false
		}
		if !info.IsDirectory {
			if shouldKeepFile(info.File) {
				return nil
			}
		} else {
			queue := []string{info.ID}
			visited := map[string]bool{info.ID: true}
			for next := 0; next < len(queue); next++ {
				dirID := queue[next]
				keep := false
				err := WalkFilePages(ctx, func(offset int) (pan.FilePage, error) {
					return client.List(ctx, token, dirID, offset, panListPageLimit)
				}, func(page pan.FilePage) (bool, error) {
					if !slices.ContainsFunc(page.Path, func(dir pan.Directory) bool { return dir.ID == staging.Directory.ID }) {
						return false, ErrSourceChanged
					}
					for _, entry := range page.Files {
						if entry.IsDirectory {
							if !visited[entry.ID] {
								visited[entry.ID] = true
								queue = append(queue, entry.ID)
							}
							continue
						}
						if shouldKeepFile(entry) {
							keep = true
							return false, nil
						}
					}
					return true, nil
				})
				if err != nil {
					return err
				}
				if keep {
					return nil
				}
			}
		}
		if err := sess.checkSource(); err != nil {
			return err
		}
		currentMount, ok, err := d.Mount(ctx, source.AccountID)
		if err != nil {
			return err
		}
		if !ok || currentMount.DownloadDirectory == nil || currentMount.Directory.ID != source.Directory.ID || currentMount.OfflineDirectory().ID != staging.Directory.ID {
			return ErrSourceChanged
		}
		return deleter.Delete(ctx, token, info.ParentID, info.ID)
	})
}

func isOrganizeSubtitle(entry pan.File) bool {
	if entry.IsDirectory || entry.Size <= 0 || entry.Size > maxOrganizeSubtitleBytes {
		return false
	}
	return subtitlemeta.Format(filepath.Ext(entry.Name)) != ""
}

// planOrganizeSubtitles maps torrent/staging subtitle files to organized video
// stems, preserving recognized language hints. Folder-wide adoption is only
// enabled when allowFolderWide is true (a single video exclusively owns a
// dedicated subfolder); otherwise each subtitle must match a video in the same
// parent directory by exact stem or stem prefix.
func planOrganizeSubtitles(videos, namedVideos, subtitles []pan.File, allowFolderWide bool) []download.OrganizeFile {
	if len(videos) == 0 || len(subtitles) == 0 {
		return nil
	}
	targetStemByID := make(map[string]string, len(namedVideos))
	for _, v := range namedVideos {
		targetStemByID[v.ID] = trimExt(v.Name)
	}
	type stemMapping struct {
		origStem   string
		targetStem string
	}
	byParent := make(map[string][]stemMapping)
	for _, v := range videos {
		if stem := targetStemByID[v.ID]; stem != "" {
			byParent[v.ParentID] = append(byParent[v.ParentID], stemMapping{
				origStem:   strings.ToLower(trimExt(v.Name)),
				targetStem: stem,
			})
		}
	}
	for parent := range byParent {
		slices.SortFunc(byParent[parent], func(a, b stemMapping) int {
			if len(a.origStem) != len(b.origStem) {
				return len(b.origStem) - len(a.origStem) // longest prefix first
			}
			return strings.Compare(a.origStem, b.origStem)
		})
	}
	used := make(map[string]bool)
	var planned []download.OrganizeFile
	for _, sub := range subtitles {
		targetStem := ""
		subStem := strings.ToLower(trimExt(sub.Name))
		mappings := byParent[sub.ParentID]
		for _, m := range mappings {
			if subStem == m.origStem {
				targetStem = m.targetStem
				break
			}
		}
		if targetStem == "" {
			for _, m := range mappings {
				if strings.HasPrefix(subStem, m.origStem+".") {
					targetStem = m.targetStem
					break
				}
			}
		}
		if targetStem == "" && allowFolderWide && len(videos) == 1 {
			targetStem = targetStemByID[videos[0].ID]
		}
		if targetStem == "" {
			continue
		}
		ext := strings.ToLower(filepath.Ext(sub.Name))
		name := targetStem + ext
		if lang := subtitlemeta.LanguageHint(sub.Name); lang != subtitlemeta.LangUnknown {
			name = targetStem + "." + string(lang) + ext
		}
		key := strings.ToLower(name)
		if used[key] {
			continue
		}
		used[key] = true
		planned = append(planned, download.OrganizeFile{
			ID:       sub.ID,
			Name:     name,
			Subtitle: true,
		})
	}
	return planned
}

func trimExt(name string) string {
	return strings.TrimSuffix(name, filepath.Ext(name))
}

func ensureOrganizeDirectory(ctx context.Context, client organizeClient, token, parent, name string) (string, error) {
	var found string
	err := WalkFilePages(ctx, func(offset int) (pan.FilePage, error) {
		return client.List(ctx, token, parent, offset, panListPageLimit)
	}, func(page pan.FilePage) (bool, error) {
		for _, entry := range page.Files {
			if strings.EqualFold(entry.Name, name) {
				if !entry.IsDirectory {
					return false, domain.E(domain.KindConflict, "整理路径存在同名文件，保留原文件", nil)
				}
				found = entry.ID
				return false, nil
			}
		}
		return true, nil
	})
	if err != nil || found != "" {
		return found, err
	}
	directory, err := client.CreateDirectory(ctx, token, parent, name)
	return directory.ID, err
}

// organizeNameIndex caches directory entries for case-insensitive collision
// checks without dropping distinct entries whose names differ only by case.
type organizeNameIndex map[string]map[string]struct{}

func listOrganizeNames(ctx context.Context, client organizeClient, token, parent string) (organizeNameIndex, error) {
	names := make(organizeNameIndex)
	err := WalkFilePages(ctx, func(offset int) (pan.FilePage, error) {
		return client.List(ctx, token, parent, offset, panListPageLimit)
	}, func(page pan.FilePage) (bool, error) {
		for _, entry := range page.Files {
			names.add(entry.ID, entry.Name)
		}
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	return names, nil
}

func (idx organizeNameIndex) add(fileID, name string) {
	key := strings.ToLower(name)
	ids := idx[key]
	if ids == nil {
		ids = make(map[string]struct{}, 1)
		idx[key] = ids
	}
	ids[fileID] = struct{}{}
}

func (idx organizeNameIndex) remove(fileID, name string) {
	key := strings.ToLower(name)
	if ids := idx[key]; ids != nil {
		delete(ids, fileID)
		if len(ids) == 0 {
			delete(idx, key)
		}
	}
}

func (idx organizeNameIndex) check(fileID, name string) error {
	for existingID := range idx[strings.ToLower(name)] {
		if existingID != fileID {
			return domain.E(domain.KindConflict, "整理目录存在同名视频，保留文件并提示冲突", nil)
		}
	}
	return nil
}

// namedOrganizeVideos applies natural ordering and -cdN numbering matching STRM export.
func (d *Drive) namedOrganizeVideos(ctx context.Context, source domain.LibrarySource, code string, videos []pan.File) ([]pan.File, error) {
	result := slices.Clone(videos)
	slices.SortFunc(result, func(a, b pan.File) int {
		if c := naturalCompareName(a.Name, b.Name); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	stem := nfo.FileStem(code)
	used := make(map[int]bool)
	if len(result) > 1 {
		names, err := d.database.File.Query().Where(file.AccountIDEQ(source.AccountID), file.RootIDEQ(source.Directory.ID), file.HasMovieWith(movie.CodeEQ(code))).Select(file.FieldName).Strings(ctx)
		if err != nil {
			return nil, err
		}
		for _, name := range names {
			disc := domain.ExplicitDiscNumber(name, code)
			if disc == 0 {
				disc = 1
			}
			used[disc] = true
		}
	}
	// A contiguous marked batch can arrive out of order. For a fresh torrent
	// with sparse labels (e.g. part2 and part10), retain natural-order numbering.
	markers := make(map[int]bool)
	discs := make([]int, len(result))
	low, high := 100, 0
	for i, v := range result {
		n := domain.ExplicitDiscNumber(v.Name, code)
		if n != 0 {
			markers[n] = true
			low = min(low, n)
			high = max(high, n)
		}
		discs[i] = n
	}
	preserve := len(used) > 0 || len(markers) > 0 && high-low+1 == len(markers)
	if preserve {
		for _, n := range discs {
			if n != 0 {
				used[n] = true
			}
		}
	}
	next := 1
	for i := range result {
		ext := filepath.Ext(result[i].Name)
		name := stem
		n := discs[i]
		if !preserve || n == 0 {
			n = 0
			if len(result) > 1 {
				for used[next] {
					next++
				}
				n = next
				next++
			}
		}
		if n != 0 {
			name = fmt.Sprintf("%s-cd%d", stem, n)
		}
		result[i].Name = name + ext
	}
	return result, nil
}

func naturalCompareName(a, b string) int {
	aLower, bLower := strings.ToLower(a), strings.ToLower(b)
	i, j := 0, 0
	for i < len(aLower) && j < len(bLower) {
		if aLower[i] >= '0' && aLower[i] <= '9' && bLower[j] >= '0' && bLower[j] <= '9' {
			startA, startB := i, j
			for i < len(aLower) && aLower[i] >= '0' && aLower[i] <= '9' {
				i++
			}
			for j < len(bLower) && bLower[j] >= '0' && bLower[j] <= '9' {
				j++
			}
			numA := strings.TrimLeft(aLower[startA:i], "0")
			numB := strings.TrimLeft(bLower[startB:j], "0")
			if len(numA) != len(numB) {
				return cmp.Compare(len(numA), len(numB))
			}
			if c := cmp.Compare(numA, numB); c != 0 {
				return c
			}
			continue
		}
		if aLower[i] != bLower[j] {
			return cmp.Compare(aLower[i], bLower[j])
		}
		i++
		j++
	}
	return cmp.Compare(len(aLower)-i, len(bLower)-j)
}
