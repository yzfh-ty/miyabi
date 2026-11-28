package drive

import (
	"context"
	"fmt"
	"strings"

	"github.com/ppxb/miyabi/internal/domain"
)

// ValidateOrganizeTarget checks distinct, non-overlapping cloud directories.
// The download directory is the account's existing mount, reusing offline logic.
func (d *Drive) ValidateOrganizeTarget(ctx context.Context, accountID, targetID string) error {
	sess, err := d.accountSessionFor(ctx, accountID)
	if err != nil {
		return err
	}
	if sess.provider != Provider115 {
		return domain.E(domain.KindInvalid, "整理模式目前仅支持 115", nil)
	}
	only, err := d.DownloadOnly(ctx, accountID)
	if err != nil {
		return err
	}
	if !only {
		return domain.E(domain.KindInvalid, "请先启用仅下载整理模式，再选择暂存目录", nil)
	}
	source := sess.source.Directory.ID
	if source == "" || source == "0" || targetID == source {
		return domain.E(domain.KindInvalid, "请设置独立的下载暂存目录，且目标目录必须不同", nil)
	}
	return accountWithTokenError(ctx, sess, func(token string) error {
		page, err := sess.client.List(ctx, token, targetID, 0, 1)
		if err != nil {
			return err
		}
		for _, dir := range page.Path {
			if dir.ID == source {
				return domain.E(domain.KindInvalid, "目标目录不能位于下载暂存目录内", nil)
			}
		}
		temp, err := sess.client.List(ctx, token, source, 0, 1)
		if err != nil {
			return err
		}
		for _, dir := range temp.Path {
			if dir.ID == targetID {
				return domain.E(domain.KindInvalid, "目标目录不能包含下载暂存目录", nil)
			}
		}
		return nil
	})
}
func accountWithTokenError(ctx context.Context, sess *accountSession, fn func(string) error) error {
	_, err := accountWithToken(ctx, sess, func(token string) (struct{}, error) { return struct{}{}, fn(token) })
	return err
}

// OrganizeOffline moves only the completed task's immediate child of its staging
// directory. A retry verifies the stable file ID is already in the destination.
func (d *Drive) OrganizeOffline(ctx context.Context, source domain.LibrarySource, fileID, targetID string) error {
	if err := d.ValidateOrganizeTarget(ctx, source.AccountID, targetID); err != nil {
		return err
	}
	sess, err := d.accountSessionFor(ctx, source.AccountID)
	if err != nil {
		return err
	}
	if sess.source.Directory.ID != source.Directory.ID {
		return ErrSourceChanged
	}
	sess.authVersion = d.accountAuthVersion(source.AccountID)
	sess.credVersion = d.accountCredVersion(source.AccountID)
	mover, ok := sess.client.(interface {
		Move(context.Context, string, string, string) error
	})
	if !ok {
		return fmt.Errorf("115 client does not support moving files")
	}
	return accountWithTokenError(ctx, sess, func(token string) error {
		info, err := sess.client.Info(ctx, token, fileID)
		if err != nil {
			return err
		}
		for _, dir := range info.Path {
			if dir.ID == targetID {
				return nil
			}
		}
		// Only trust an explicit immediate task folder/file, never infer an ancestor
		// that could contain unrelated downloads.
		movingID := info.ID
		if info.ParentID == targetID {
			return nil
		}
		if info.ParentID != source.Directory.ID || movingID == source.Directory.ID {
			return domain.E(domain.KindConflict, "资源不在下载暂存目录直属位置，保留原文件待确认", nil)
		}
		// Verify every page before moving: never merge or replace a same-name folder.
		for offset := 0; ; {
			page, err := sess.client.List(ctx, token, targetID, offset, 100)
			if err != nil {
				return err
			}
			for _, entry := range page.Files {
				if strings.EqualFold(entry.Name, info.Name) && entry.ID != movingID {
					return domain.E(domain.KindConflict, "目标目录存在同名文件或文件夹，未移动也未覆盖", nil)
				}
			}
			if !page.HasMore {
				break
			}
			if len(page.Files) == 0 {
				return fmt.Errorf("115 returned empty paginated directory")
			}
			offset += len(page.Files)
		}
		if err := sess.checkSource(ctx); err != nil {
			return err
		}
		if err := mover.Move(ctx, token, movingID, targetID); err != nil {
			return err
		}
		moved, err := sess.client.Info(ctx, token, movingID)
		if err != nil {
			return err
		}
		if moved.ParentID != targetID {
			return domain.E(domain.KindBusy, "115 尚未确认整理位置，将自动重试", nil)
		}
		return nil
	})
}
