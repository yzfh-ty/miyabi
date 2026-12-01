package drive

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ppxb/miyabi/internal/codeid"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/domain/download"
	"github.com/ppxb/miyabi/internal/export"
	"github.com/ppxb/miyabi/internal/pan"
)

var ErrNoOrganizeVideos = domain.E(domain.KindInvalid, "下载结果中没有达到 100 MiB 的视频，文件保留在暂存目录", nil)

type organizeClient interface {
	Client
	Move(context.Context, string, string, string) error
	Rename(context.Context, string, string, string) error
	CreateDirectory(context.Context, string, string, string) (pan.Directory, error)
}

// PlanStagingOrganize groups every qualifying top-level video currently inside
// the staging directory by its catalogue number and returns a move plan per
// code without changing the cloud. Callers persist the plan before applying it
// so a partially completed organization can be resumed.
func (d *Drive) PlanStagingOrganize(ctx context.Context, source domain.LibrarySource) (map[string][]download.OrganizeFile, error) {
	if source.DownloadDirectory == nil || source.DownloadDirectory.ID == source.Directory.ID {
		return nil, ErrSourceChanged
	}
	if err := d.ValidateOrganizeTarget(ctx, source.AccountID, source.Directory.ID); err != nil {
		return nil, err
	}
	sess, _, err := d.organizeSession(ctx, source)
	if err != nil {
		return nil, err
	}

	staging := source.DownloadSource()
	grouped, err := d.collectStagingVideos(ctx, sess, source, staging.Directory.ID)
	if err != nil {
		return nil, err
	}

	plans := make(map[string][]download.OrganizeFile, len(grouped))
	for code, videos := range grouped {
		plan := make([]download.OrganizeFile, len(videos))
		for i, video := range export.NamedVideos(code, videos) {
			plan[i] = download.OrganizeFile{ID: video.ID, Name: video.Name, ParentID: staging.Directory.ID}
		}
		plans[code] = plan
	}
	return plans, nil
}

// collectStagingVideos returns qualifying video files directly inside the
// staging directory grouped by parsed catalogue number. Subdirectories are not
// recursed so an in-progress 115 offline download folder is never touched by
// the periodic organizer; those folders are handled by the download's own
// completion path.
func (d *Drive) collectStagingVideos(ctx context.Context, sess *accountSession, source domain.LibrarySource, stagingID string) (map[string][]pan.File, error) {
	staging := source.DownloadSource()
	groups := make(map[string][]pan.File)
	err := WalkFilePages(ctx, func(offset int) (pan.FilePage, error) {
		return sess.List(ctx, stagingID, offset)
	}, func(page pan.FilePage) (bool, error) {
		if !slices.ContainsFunc(page.Path, func(dir pan.Directory) bool { return dir.ID == staging.Directory.ID }) {
			return false, ErrSourceChanged
		}
		for _, entry := range page.Files {
			if entry.IsDirectory {
				continue
			}
			if !domain.IsVideo(entry.Name) || entry.Size < domain.MinVideoSize || !entry.Complete {
				continue
			}
			code, ok := codeid.Parse(entry.Name)
			if !ok {
				continue
			}
			groups[codeid.Normalize(code)] = append(groups[codeid.Normalize(code)], entry)
		}
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	return groups, nil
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

// ValidateOrganizeTarget checks distinct, non-overlapping cloud directories.
// The download directory is the staging directory saved with the media mount.
func (d *Drive) ValidateOrganizeTarget(ctx context.Context, accountID, targetID string) error {
	sess, err := d.accountSessionFor(ctx, accountID)
	if err != nil {
		return err
	}
	if sess.provider != Provider115 {
		return domain.E(domain.KindInvalid, "整理模式目前仅支持 115", nil)
	}
	if sess.source.DownloadDirectory == nil {
		return domain.E(domain.KindInvalid, "请在源管理中选择临时目录和整理后目录，原文件保留", nil)
	}
	source := sess.source.OfflineDirectory().ID
	if targetID != sess.source.Directory.ID {
		return ErrSourceChanged
	}
	return accountWithTokenError(ctx, sess, func(token string) error {
		page, err := sess.client.List(ctx, token, targetID, 0, 1)
		if err != nil {
			return err
		}
		temp, err := sess.client.List(ctx, token, source, 0, 1)
		if err != nil {
			return err
		}
		return validateDirectoryPair(temp, page, source, targetID)
	})
}
func accountWithTokenError(ctx context.Context, sess *accountSession, fn func(string) error) error {
	_, err := accountWithToken(ctx, sess, func(token string) (struct{}, error) { return struct{}{}, fn(token) })
	return err
}

func (d *Drive) organizeSession(ctx context.Context, source domain.LibrarySource) (*accountSession, organizeClient, error) {
	sess, err := d.accountSessionFor(ctx, source.AccountID)
	if err != nil {
		return nil, nil, err
	}
	if sess.provider != Provider115 || sess.source.Directory.ID != source.Directory.ID ||
		sess.source.OfflineDirectory().ID != source.OfflineDirectory().ID {
		return nil, nil, ErrSourceChanged
	}
	sess.authVersion = d.accountAuthVersion(source.AccountID)
	sess.credVersion = d.accountCredVersion(source.AccountID)
	client, ok := sess.client.(organizeClient)
	if !ok {
		return nil, nil, fmt.Errorf("115 client does not support organizing files")
	}
	return sess, client, nil
}

// PlanOrganizeOffline selects only qualifying videos inside this download's
// reported output. Subtitle files and small auxiliary videos remain untouched.
func (d *Drive) PlanOrganizeOffline(ctx context.Context, source domain.LibrarySource, fileID, targetID, code string) ([]download.OrganizeFile, error) {
	if err := d.ValidateOrganizeTarget(ctx, source.AccountID, targetID); err != nil {
		return nil, err
	}
	sess, _, err := d.organizeSession(ctx, source)
	if err != nil {
		return nil, err
	}
	return accountWithToken(ctx, sess, func(token string) ([]download.OrganizeFile, error) {
		info, err := sess.client.Info(ctx, token, fileID)
		if err != nil {
			return nil, err
		}
		staging := source.DownloadSource()
		if info.ID == staging.Directory.ID || !WithinSource(info, staging) {
			return nil, domain.E(domain.KindConflict, "下载结果不在临时目录中，保留原文件", nil)
		}
		var videos []pan.File
		queue := []pan.File{info.File}
		for next := 0; next < len(queue); next++ {
			entry := queue[next]
			if !entry.IsDirectory {
				if domain.IsVideo(entry.Name) && entry.Size >= domain.MinVideoSize {
					videos = append(videos, entry)
				}
				continue
			}
			if err := WalkFilePages(ctx, func(offset int) (pan.FilePage, error) {
				return sess.client.List(ctx, token, entry.ID, offset, 100)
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
		plan := make([]download.OrganizeFile, len(videos))
		for i, video := range export.NamedVideos(code, videos) {
			plan[i] = download.OrganizeFile{ID: video.ID, Name: video.Name}
		}
		if err := sess.checkSource(ctx); err != nil {
			return nil, err
		}
		return plan, nil
	})
}

// OrganizeOffline applies a persisted plan. Stable IDs allow a retry to confirm
// an already moved video without moving or renumbering it again.
func (d *Drive) OrganizeOffline(ctx context.Context, source domain.LibrarySource, targetID, code string, plan []download.OrganizeFile) ([]pan.File, error) {
	if err := d.ValidateOrganizeTarget(ctx, source.AccountID, targetID); err != nil {
		return nil, err
	}
	sess, client, err := d.organizeSession(ctx, source)
	if err != nil {
		return nil, err
	}
	if source.DownloadDirectory == nil || targetID != source.Directory.ID {
		return nil, ErrSourceChanged
	}
	return accountWithToken(ctx, sess, func(token string) ([]pan.File, error) {
		destination := targetID
		for _, name := range strings.Split(filepath.ToSlash(export.EmbyMovieDir("", code)), "/") {
			destination, err = ensureOrganizeDirectory(ctx, client, token, destination, name)
			if err != nil {
				return nil, err
			}
		}
		// Check the whole batch before changing names or locations, so an
		// existing release leaves this download's videos untouched.
		for _, selected := range plan {
			if err := checkOrganizeName(ctx, client, token, destination, selected.ID, selected.Name); err != nil {
				return nil, err
			}
		}
		var result []pan.File
		for _, selected := range plan {
			if err := sess.checkSource(ctx); err != nil {
				return nil, err
			}
			info, err := client.Info(ctx, token, selected.ID)
			if err != nil {
				return nil, err
			}
			if info.ParentID == destination && info.Name == selected.Name {
				result = append(result, info.File)
				continue
			}
			if selected.ParentID != "" && info.ParentID != selected.ParentID && info.ParentID != destination {
				return nil, domain.E(domain.KindConflict, "待整理视频已被移出临时目录顶层，保留原文件", nil)
			}
			if info.IsDirectory || (!WithinSource(info, source.DownloadSource()) && info.ParentID != destination) {
				return nil, domain.E(domain.KindConflict, "待整理视频已移出任务目录，保留原文件", nil)
			}
			if err := checkOrganizeName(ctx, client, token, destination, selected.ID, selected.Name); err != nil {
				return nil, err
			}
			if info.ParentID != destination {
				// A stable temporary name avoids collisions between original part
				// names and the final names assigned to other videos in this batch.
				temporary := ".miyabi-" + selected.ID + filepath.Ext(selected.Name)
				if err := checkOrganizeName(ctx, client, token, info.ParentID, selected.ID, temporary); err != nil {
					return nil, err
				}
				if info.Name != temporary {
					if err := client.Rename(ctx, token, selected.ID, temporary); err != nil {
						return nil, err
					}
				}
				if err := client.Move(ctx, token, selected.ID, destination); err != nil {
					return nil, err
				}
			}
			if err := checkOrganizeName(ctx, client, token, destination, selected.ID, selected.Name); err != nil {
				return nil, err
			}
			if err := client.Rename(ctx, token, selected.ID, selected.Name); err != nil {
				return nil, err
			}
			moved, err := client.Info(ctx, token, selected.ID)
			if err != nil {
				return nil, err
			}
			if moved.ParentID != destination || moved.Name != selected.Name {
				return nil, domain.E(domain.KindBusy, "115 尚未确认整理位置，将自动重试", nil)
			}
			result = append(result, moved.File)
		}
		return result, nil
	})
}

func ensureOrganizeDirectory(ctx context.Context, client organizeClient, token, parent, name string) (string, error) {
	var found string
	err := WalkFilePages(ctx, func(offset int) (pan.FilePage, error) {
		return client.List(ctx, token, parent, offset, 100)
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

func checkOrganizeName(ctx context.Context, client organizeClient, token, parent, fileID, name string) error {
	return WalkFilePages(ctx, func(offset int) (pan.FilePage, error) {
		return client.List(ctx, token, parent, offset, 100)
	}, func(page pan.FilePage) (bool, error) {
		for _, entry := range page.Files {
			if entry.ID != fileID && strings.EqualFold(entry.Name, name) {
				return false, domain.E(domain.KindConflict, "整理目录存在同名视频，保留文件并提示冲突", nil)
			}
		}
		return true, nil
	})
}
