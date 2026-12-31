package life

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/drive"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/ent/file"
	"github.com/ppxb/miyabi/internal/ent/task"
	"github.com/ppxb/miyabi/internal/pan"
	"github.com/ppxb/miyabi/internal/tasks"
)

func (s *Service) Wake() <-chan struct{} { return s.wake }

const queryEvents = "查询生活事件"

func (s *Service) Poll(ctx context.Context) error {
	cfg, err := s.load(ctx)
	if err != nil || len(cfg.Accounts) == 0 {
		return err
	}
	now := time.Now().Unix()
	maps.DeleteFunc(cfg.Accounts, func(_ string, entry subscription) bool {
		return entry.Cookie == "" || now < entry.RetryAt || now < entry.LastCheck+int64(cfg.Minutes*60)
	})
	if len(cfg.Accounts) == 0 {
		return nil
	}
	paused, err := tasks.LibraryPaused(ctx, s.db)
	if err != nil || paused {
		return err
	}
	roots, err := s.mounted(ctx)
	if err != nil {
		return err
	}
	var failures []error
	for id, entry := range cfg.Accounts {
		if len(roots[id]) == 0 {
			continue
		}
		if err := s.pollAccount(ctx, id, entry, roots[id]); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (s *Service) pollAccount(ctx context.Context, id string, entry subscription, roots []domain.LibrarySource) error {
	events, err := s.client.LifeEvents(ctx, entry.Cookie, entry.Cursor)
	if err != nil {
		return s.failed(ctx, id, entry, err, queryEvents)
	}
	var session drive.Session
	var changes targets
	if len(events) > 0 {
		session, err = s.open(ctx, roots[0])
		if err != nil {
			return s.failed(ctx, id, entry, err, "打开挂载")
		}
		changes, err = s.collect(ctx, session, roots, events)
		if err != nil {
			return s.failed(ctx, id, entry, err, "匹配挂载目录")
		}
	}
	committed, err := s.commit(ctx, id, entry, events, session, roots, changes)
	if committed {
		s.logPoll(ctx, roots, events, changes)
	}
	return err
}

func (s *Service) failed(ctx context.Context, id string, entry subscription, cause error, stage string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg, err := s.load(ctx)
	if err != nil || cfg.Accounts[id] != entry {
		return err
	}
	var status *domain.HTTPError
	expired := stage == queryEvents && errors.Is(cause, pan.ErrUnauthorized)
	delay, _ := domain.RetryDelay(cause)
	limited := domain.IsKind(cause, domain.KindRateLimited) || errors.As(cause, &status) && (status.StatusCode == http.StatusTooManyRequests || status.StatusCode == http.StatusMethodNotAllowed)
	switch {
	case expired:
		entry.Cookie = ""
		entry.RetryAt = 0
		entry.Error = "监控授权已过期，请重新扫码"
	case limited:
		if delay <= 0 {
			delay = pan.RateLimitCooldown
		}
		entry.Error = "115 已限流，稍后自动重试"
	case errors.Is(cause, pan.ErrUnauthorized):
		entry.Error = "请在存储源中重新登录 115 账号"
	default:
		entry.Error = "查询失败，稍后自动重试"
	}
	if !expired {
		entry.RetryAt = time.Now().Add(max(delay, time.Duration(cfg.Minutes)*time.Minute)).Unix()
	}
	cfg.Accounts[id] = entry
	if err := database.SaveSetting(ctx, s.db, settingsKey, cfg); err != nil {
		return err
	}
	// Upstream errors may contain signed URLs or credentials. Log only
	// the same classified reason shown in the monitor settings.
	var retry string
	if entry.RetryAt > 0 {
		retry = time.Unix(entry.RetryAt, 0).Format(time.RFC3339)
	}
	s.logger.WarnContext(ctx, "监控查询失败", "stage", stage, "reason", entry.Error, "retry_at", retry)
	return nil
}

func (s *Service) commit(ctx context.Context, id string, entry subscription, events []pan.LifeEvent,
	session drive.Session, roots []domain.LibrarySource, changes targets,
) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg, err := s.load(ctx)
	if err != nil || cfg.Accounts[id] != entry {
		return false, err
	}
	entry.LastCheck = time.Now().Unix()
	entry.RetryAt = 0
	entry.Error = ""
	if len(events) == 0 {
		cfg.Accounts[id] = entry
		err = database.SaveSetting(ctx, s.db, settingsKey, cfg)
		return err == nil, err
	}
	entry.Cursor = events[len(events)-1].LifeCursor
	cfg.Accounts[id] = entry
	current, err := s.mounted(ctx)
	if err != nil || !slices.Equal(roots, current[id]) {
		return false, err
	}
	// Queue the scans and advance the cursor atomically under the mount version check.
	err = session.Commit(ctx, func(tx *ent.Tx) error {
		if len(changes) > 0 {
			if err := changes.matchQueued(ctx, tx, id); err != nil {
				return err
			}
		}
		for _, source := range roots {
			group := changes[source.Directory.ID]
			for _, target := range slices.Sorted(maps.Keys(group)) {
				if group[target].reused {
					continue
				}
				taskID, err := s.enqueue(ctx, tx, source, target, 0, "")
				if err != nil {
					return err
				}
				group[target].taskID = taskID
			}
		}
		return database.SaveSetting(ctx, tx.Client(), settingsKey, cfg)
	})
	return err == nil, err
}

// Keep the event indexes behind each scan until its transaction commits.
type scanTarget struct {
	events map[int]bool
	taskID int
	reused bool
}

type targets map[string]map[string]*scanTarget

// Running or resumed scans may already have passed the changed directory.
func (t targets) matchQueued(ctx context.Context, tx *ent.Tx, account string) error {
	queued, err := tx.Task.Query().Where(
		task.TypeEQ(tasks.KindScan.String()), task.StatusEQ(task.StatusQueued),
		task.RetryCountEQ(0), task.Not(task.HasScanCheckpoint()),
	).Select(task.FieldID, task.FieldPayload).All(ctx)
	if err != nil {
		return err
	}
	for _, job := range queued {
		p, err := tasks.DecodePayload[domain.ScanPayload](job.Payload)
		if err != nil || p.Source.AccountID != account || p.ScanID != "" || p.Scan.Stage != "queued" ||
			p.OfflineTaskID != 0 || p.MovieID != 0 || p.Rebuild || p.Incremental || p.FolderCatalog || p.BulkRescrape {
			continue
		}
		root := p.Source.Directory.ID
		group := t[root]
		if len(group) == 0 {
			continue
		}
		if p.TargetID == "" {
			t.add(root, "")
		}
		if target := group[p.TargetID]; target != nil {
			target.reused, target.taskID = true, job.ID
		}
	}
	return nil
}

func (t targets) add(root, id string, indexes ...int) {
	if t[root] == nil {
		t[root] = make(map[string]*scanTarget)
	}
	group := t[root]
	if id == root || group[""] != nil {
		id = ""
	}
	if group[id] == nil {
		target := &scanTarget{events: make(map[int]bool)}
		// A root scan covers all earlier changes below the same mount.
		if id == "" {
			for _, child := range group {
				maps.Copy(target.events, child.events)
			}
			clear(group)
		}
		group[id] = target
	}
	for _, i := range indexes {
		group[id].events[i] = true
	}
}

func (s *Service) collect(ctx context.Context, session drive.Session, roots []domain.LibrarySource, events []pan.LifeEvent) (targets, error) {
	result := make(targets)
	account := session.Source().AccountID
	pending := map[string][]int{}
	for i, event := range events {
		if eventNames[event.Type] == "" || event.FileID == "" {
			continue
		}
		if event.Type == 5 || event.Type == 6 || event.Type == 22 || event.Type == 20 || event.Type == 24 {
			previous, err := s.db.File.Query().Where(
				file.AccountIDEQ(account), file.Or(file.FileIDEQ(event.FileID), file.ParentIDEQ(event.FileID)),
			).Select(file.FieldRootID, file.FieldParentID).All(ctx)
			if err != nil {
				return nil, err
			}
			for _, old := range previous {
				if old.ParentID == event.FileID {
					result.add(old.RootID, "", i)
				} else {
					result.add(old.RootID, old.ParentID, i)
				}
			}
			// A directory containing only nested folders is absent from the
			// parent ID index. Its old path still identifies candidate roots.
			if len(previous) == 0 && event.DirectoryName != "" && (event.Type == 6 || event.Type == 22) {
				oldRoots, err := s.db.File.Query().Where(
					file.AccountIDEQ(account), file.PathContains("/"+event.DirectoryName+"/"),
				).Unique(true).Select(file.FieldRootID).Strings(ctx)
				if err != nil {
					return nil, err
				}
				for _, root := range oldRoots {
					result.add(root, "", i)
				}
			}
		}
		if event.Type == 22 || event.Type == 20 || event.Type == 24 {
			if event.ParentID != "" {
				pending[event.ParentID] = append(pending[event.ParentID], i)
			}
			if event.Type == 22 || event.ParentID != "" {
				continue
			}
		}
		// Group sidecars and videos by folder. At an ordinary mount root a
		// direct upload should scan only the new video, not the entire library.
		rootUpload := slices.ContainsFunc(roots, func(source domain.LibrarySource) bool {
			return source.Directory.ID == event.ParentID && !source.Directory.Prescraped
		})
		if !rootUpload && event.DirectoryName == "" && event.ParentID != "" && (event.Type == 1 || event.Type == 2 || event.Type == 23) {
			pending[event.ParentID] = append(pending[event.ParentID], i)
		} else {
			pending[event.FileID] = append(pending[event.FileID], i)
		}
	}
	for id, indexes := range pending {
		if id == "0" {
			for _, source := range roots {
				if source.Directory.ID == id {
					result.add(id, "", indexes...)
				}
			}
			continue
		}
		info, err := session.Info(ctx, id)
		if errors.Is(err, pan.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, source := range roots {
			if !drive.WithinSource(info, source) {
				continue
			}
			target := info.ID
			if !info.IsDirectory {
				target = info.ParentID
				if target == source.Directory.ID && !source.Directory.Prescraped {
					if domain.IsVideo(info.Name) {
						target = info.ID
					} else if !strings.EqualFold(path.Ext(info.Name), ".nfo") && !domain.IsSubtitle(info.Name) {
						break
					}
				}
			}
			result.add(source.Directory.ID, target, indexes...)
			break
		}
	}
	return result, nil
}
