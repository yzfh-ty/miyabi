package life

import (
	"context"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/pan"
)

var eventNames = map[int64]string{
	1: "上传图片", 2: "上传", 5: "移动图片", 6: "移动", 14: "接收",
	17: "新建目录", 18: "复制目录", 20: "目录改名", 22: "删除", 23: "复制", 24: "文件改名",
}

// Bound log volume during bulk imports without limiting the scans themselves.
const maxEventDetails = 50

func (s *Service) logPoll(ctx context.Context, roots []domain.LibrarySource, events []pan.LifeEvent, changes targets) {
	matched := make(map[int]bool)
	queued, reused, details := 0, 0, 0
	for _, source := range roots {
		target := changes[source.Directory.ID]
		if target != nil {
			message := "扫描任务已入队"
			if target.repair {
				message = "115 事件记录存在缺口，已安排补偿扫描"
			}
			if target.reused {
				message = "已复用排队中的扫描任务"
				reused++
			} else {
				queued++
			}
			mount := logName(source.Directory.Name)
			s.logger.InfoContext(ctx, message, "mount", mount, "scan_task", target.taskID, "changes", len(target.events))
			maps.Copy(matched, target.events)
			show := min(len(target.events), max(0, maxEventDetails-details))
			details += len(target.events)
			if show == 0 {
				continue
			}
			for _, index := range slices.Sorted(maps.Keys(target.events))[:show] {
				event := events[index]
				name := event.FileName
				if name == "" {
					name = event.DirectoryName
				}
				if name == "" {
					name = "ID " + event.FileID
				}
				actionTime := ""
				if event.Time > 0 {
					actionTime = time.Unix(event.Time, 0).Format(time.RFC3339)
				}
				s.logger.InfoContext(ctx, "挂载目录发生变化", "kind", eventNames[event.Type], "mount", mount,
					"file", logName(name), "scan_task", target.taskID, "event_at", actionTime)
			}
		}
	}
	s.logger.InfoContext(ctx, "生活事件查询完成", "mounts", len(roots), "events", len(events),
		"matched", len(matched), "queued", queued, "reused", reused, "omitted", max(0, details-maxEventDetails))
}

// Only display the leaf name, never a full path or URL parameters.
func logName(name string) string {
	name, _, _ = strings.Cut(name, "?")
	if name == "" {
		return ""
	}
	return path.Base(strings.ReplaceAll(name, "\\", "/"))
}
