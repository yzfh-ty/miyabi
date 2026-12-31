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
	"github.com/ppxb/miyabi/internal/pan"
	"github.com/ppxb/miyabi/internal/tasks"
)

func (s *Service) Wake() <-chan struct{} { return s.wake }

const queryEvents = "查询生活事件"

type SyncResult struct {
	Checked  int `json:"checked"`
	Changed  int `json:"changed"`
	Repairs  int `json:"repairs"`
	Deferred int `json:"deferred"`
	Disabled int `json:"disabled"`
	Failed   int `json:"failed"`
}

func (s *Service) Poll(ctx context.Context) error {
	_, err := s.poll(ctx, false)
	return err
}

// SyncNow bypasses only the polling interval. Pause and account backoff apply
// to both automatic and user-initiated checks.
func (s *Service) SyncNow(ctx context.Context) (SyncResult, error) { return s.poll(ctx, true) }

func (s *Service) poll(ctx context.Context, manual bool) (SyncResult, error) {
	var result SyncResult
	if err := s.pollLock.Lock(ctx); err != nil {
		return result, err
	}
	defer s.pollLock.Unlock()
	cfg, err := s.load(ctx)
	if err != nil {
		return result, err
	}
	now := time.Now().Unix()
	if !manual {
		maps.DeleteFunc(cfg.Accounts, func(_ string, e subscription) bool {
			return e.Cookie == "" || now < e.RetryAt || now < e.LastCheck+int64(cfg.Minutes*60)
		})
		if len(cfg.Accounts) == 0 {
			return result, nil
		}
	}
	paused, err := tasks.LibraryPaused(ctx, s.db)
	if err != nil {
		return result, err
	}
	if paused {
		if manual {
			return result, domain.E(domain.KindConflict, "请先恢复媒体库任务", nil)
		}
		return result, nil
	}
	roots, err := s.mounted(ctx)
	if err != nil {
		return result, err
	}
	var failures []error
	for id, sources := range roots {
		entry := cfg.Accounts[id]
		if entry.Cookie == "" {
			result.Disabled++
			continue
		}
		until, err := tasks.AccountCooldown(ctx, s.db, id)
		if err != nil {
			return result, err
		}
		if until.After(time.Now()) || now < entry.RetryAt {
			result.Deferred++
			continue
		}
		if err := s.pollAccount(ctx, id, entry, sources, &result); err != nil {
			failures = append(failures, err)
		}
	}
	return result, errors.Join(failures...)
}

func (s *Service) pollAccount(ctx context.Context, id string, entry subscription, roots []domain.LibrarySource, result *SyncResult) error {
	started := time.Now().Unix()
	events, err := s.client.LifeEvents(ctx, entry.Cookie, entry.Cursor)
	gap := errors.Is(err, pan.ErrLifeHistoryGap) || entry.NeedsRepair && err == nil
	if err != nil && !gap {
		result.Failed++
		return s.failed(ctx, id, entry, err, queryEvents)
	}
	var session drive.Session
	var changes targets
	cursor := entry.Cursor
	if len(events) > 0 || gap {
		session, err = s.open(ctx, roots[0])
		if err != nil {
			result.Failed++
			return s.failed(ctx, id, entry, err, "打开挂载")
		}
		if gap {
			// A truncated feed cannot identify which of the account's mounts changed.
			changes = make(targets)
			mounted := make(map[string]domain.LibrarySource, len(roots))
			for _, root := range roots {
				mounted[root.Directory.ID] = root
			}
			// Preserve confirmed deletions even when the full import's mass-removal
			// guard defers cleanup. Later uploads of the same ID win.
			latest := make(map[string]int64)
			for _, e := range events {
				latest[e.FileID] = e.Type
			}
			deletions := make([]pan.LifeEvent, len(events))
			for i, e := range events {
				if e.Type == 22 && latest[e.FileID] == 22 {
					deletions[i] = e
				}
			}
			if _, err := s.previousLocations(ctx, id, deletions, mounted, changes); err != nil {
				return err
			}
			for _, root := range roots {
				if changes[root.Directory.ID] == nil {
					changes[root.Directory.ID] = &scanTarget{}
				}
				changes[root.Directory.ID].repair = true
			}
			cursor = pan.LifeCursor{Time: started}
		} else {
			changes, err = s.collect(ctx, session, roots, events)
			if err != nil {
				result.Failed++
				return s.failed(ctx, id, entry, err, "匹配挂载目录")
			}
		}
		if len(events) > 0 {
			cursor = events[len(events)-1].LifeCursor
		}
	}
	committed, err := s.commit(ctx, id, entry, cursor, session, roots, changes)
	if committed {
		result.Checked++
		if gap {
			result.Repairs += len(changes)
		} else {
			result.Changed += len(changes)
		}
		s.logPoll(ctx, roots, events, changes)
	} else if err == nil {
		result.Deferred++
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
		entry.NeedsRepair = true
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
	// Keep raw upstream messages, signed URLs and file names out of the log.
	var retry string
	if entry.RetryAt > 0 {
		retry = time.Unix(entry.RetryAt, 0).Format(time.RFC3339)
	}
	logger := s.logger.With("stage", stage, "reason", entry.Error, "retry_at", retry)
	var match *matchError
	if errors.As(cause, &match) {
		logger = logger.With("operation", match.operation, "event_type", match.eventType, "error_kind", domain.KindOf(cause).String())
	}
	if code, ok := pan.APIErrorCode(cause); ok {
		logger = logger.With("api_code", code)
	}
	if errors.As(cause, &status) {
		logger = logger.With("http_status", status.StatusCode)
	}
	logger.WarnContext(ctx, "监控查询失败")
	return nil
}

func (s *Service) commit(ctx context.Context, id string, entry subscription, cursor pan.LifeCursor,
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
	if session == nil {
		cfg.Accounts[id] = entry
		err = database.SaveSetting(ctx, s.db, settingsKey, cfg)
		return err == nil, err
	}
	entry.Cursor = cursor
	entry.NeedsRepair = false
	cfg.Accounts[id] = entry
	current, err := s.mounted(ctx)
	if err != nil || !slices.Equal(roots, current[id]) {
		return false, err
	}
	// Queue the scans and advance the cursor atomically under the mount version check.
	err = session.Commit(ctx, func(tx *ent.Tx) error {
		for _, source := range roots {
			batch := changes[source.Directory.ID]
			if batch == nil {
				continue
			}
			scope := &batch.changes
			if batch.repair {
				if len(scope.Removed) > 0 || len(scope.RemovedDirs) > 0 {
					if _, _, err := s.enqueue(ctx, tx, source, scope); err != nil {
						return err
					}
				}
				scope = nil
			}
			id, reused, err := s.enqueue(ctx, tx, source, scope)
			if err != nil {
				return err
			}
			batch.taskID, batch.reused = id, reused
		}
		return database.SaveSetting(ctx, tx.Client(), settingsKey, cfg)
	})
	return err == nil, err
}

// Keep one durable unit of work per mount, with event indexes for the log.
type scanTarget struct {
	repair  bool
	changes domain.ScanChanges
	events  map[int]bool
	taskID  int
	reused  bool
}
type targets map[string]*scanTarget

func (t targets) batch(root string, index int) *domain.ScanChanges {
	if t[root] == nil {
		t[root] = &scanTarget{events: make(map[int]bool), changes: domain.ScanChanges{Removed: make(map[string]string), RemovedDirs: make(map[string]string)}}
	}
	t[root].events[index] = true
	return &t[root].changes
}

// A monitor session belongs to the account's first mount. Validate a
// parent listing against the mount that actually owns the event.
type sessionForRoot struct {
	drive.Session
	root domain.LibrarySource
}

func (s sessionForRoot) Source() domain.LibrarySource { return s.root }

// Resolve old locations from the local index in bounded queries. For a
// deletion the cloud item can already be gone when this poll starts.
func (s *Service) previousLocations(ctx context.Context, account string, events []pan.LifeEvent, mounted map[string]domain.LibrarySource, result targets) (map[string]bool, error) {
	indexes := map[string]int{}
	for i, e := range events {
		switch e.Type {
		case 5, 6, 20, 22, 24:
			if e.FileID != "" {
				indexes[e.FileID] = i
			}
		}
	}
	matched := map[string]bool{}
	type sibling struct{ parent, stem string }
	renamed := map[sibling]*domain.ScanChanges{}
	parents := map[string]bool{}
	for ids := range slices.Chunk(slices.Collect(maps.Keys(indexes)), 400) {
		rows, err := s.db.File.Query().Where(file.AccountIDEQ(account), file.Or(file.FileIDIn(ids...), file.ParentIDIn(ids...))).
			Select(file.FieldRootID, file.FieldFileID, file.FieldPath, file.FieldIsFolder, file.FieldParentID, file.FieldName).All(ctx)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			root, ok := mounted[row.RootID]
			if !ok {
				continue
			}
			if i, ok := indexes[row.FileID]; ok && row.FileID != row.RootID {
				matched[row.FileID] = true
				batch := result.batch(row.RootID, i)
				batch.Removed[row.FileID] = row.Path
				if row.IsFolder {
					batch.RemovedDirs[row.Path] = row.FileID
				} else if root.Directory.Prescraped {
					parents[row.ParentID] = true
					renamed[sibling{row.ParentID, stem(row.Name)}] = batch
				}
			}
			if i, ok := indexes[row.ParentID]; ok && row.ParentID != row.RootID {
				matched[row.ParentID] = true
				batch := result.batch(row.RootID, i)
				batch.Removed[row.FileID] = row.Path
				batch.RemovedDirs[path.Dir(row.Path)] = row.ParentID
			}
		}
	}
	// An intermediate directory may have no directly indexed children.
	for _, source := range mounted {
		var paths map[string]string
		for id, i := range indexes {
			if matched[id] || events[i].DirectoryName == "" && events[i].Type != 20 {
				continue
			}
			if paths == nil {
				stored, _, err := database.LoadSetting[map[string]string](ctx, s.db, database.FolderIndexKey(source))
				if err != nil {
					return nil, err
				}
				if len(stored) == 0 {
					break
				}
				paths = stored
			}
			if dir := paths[id]; dir != "" && id != source.Directory.ID {
				result.batch(source.Directory.ID, i).RemovedDirs[dir] = id
				matched[id] = true
			}
		}
	}
	// Removing one of two same-stem formats changes the survivor's STRM name.
	for ids := range slices.Chunk(slices.Collect(maps.Keys(parents)), 500) {
		rows, err := s.db.File.Query().Where(file.AccountIDEQ(account), file.ParentIDIn(ids...)).Select(file.FieldFileID, file.FieldParentID, file.FieldName).All(ctx)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if batch := renamed[sibling{row.ParentID, stem(row.Name)}]; batch != nil && !matched[row.FileID] {
				batch.AddFolder(row.ParentID, false, row.FileID)
			}
		}
	}
	return matched, nil
}

func stem(name string) string { return strings.ToLower(strings.TrimSuffix(name, path.Ext(name))) }

type matchError struct {
	operation string
	eventType int64
	err       error
}

func (e *matchError) Error() string { return e.operation }
func (e *matchError) Unwrap() error { return e.err }

func (s *Service) collect(ctx context.Context, session drive.Session, roots []domain.LibrarySource, events []pan.LifeEvent) (targets, error) {
	result := make(targets)
	mounted := make(map[string]domain.LibrarySource)
	for _, root := range roots {
		mounted[root.Directory.ID] = root
	}
	matched, err := s.previousLocations(ctx, session.Source().AccountID, events, mounted, result)
	if err != nil {
		return nil, &matchError{operation: "查询原位置", err: err}
	}
	// Resolve a shared parent only once, even for a large multi-file upload.
	infoByID := map[string]pan.FileInfo{}
	resolve := func(id string) (pan.FileInfo, error) {
		if info, ok := infoByID[id]; ok {
			return info, nil
		}
		info, err := session.Info(ctx, id)
		if errors.Is(err, pan.ErrNotFound) {
			err = nil
			info = pan.FileInfo{}
		}
		if err == nil {
			infoByID[id] = info
		}
		return info, err
	}
	for i, event := range events {
		if eventNames[event.Type] == "" || event.FileID == "" {
			continue
		}
		isDir := event.DirectoryName != "" || event.Type == 17 || event.Type == 18 || event.Type == 20
		if event.Type == 22 && matched[event.FileID] {
			continue
		}
		id := event.FileID
		if event.Type == 22 || (!isDir && event.ParentID != "" && event.Type != 5 && event.Type != 6 && event.Type != 24) {
			id = event.ParentID
		}
		if id == "" {
			continue
		}
		owner, known := mounted[id]
		// 115 uses 0 for the drive root, which get_info rejects. A root
		// mount is already matched above, and previousLocations has kept
		// removals from the old mount even when the new parent is the root.
		if id == "0" && !known {
			continue
		}
		var info pan.FileInfo
		if !known {
			var err error
			info, err = resolve(id)
			if err != nil {
				return nil, &matchError{operation: "查询文件详情", eventType: event.Type, err: err}
			}
			if info.ID == "" {
				continue
			}
			for _, root := range roots {
				if drive.WithinSource(info, root) {
					owner = root
					known = true
					break
				}
			}
			if !known {
				continue
			}
		}
		batch := result.batch(owner.Directory.ID, i)
		if event.Type == 22 {
			batch.Removed[event.FileID] = ""
			if isDir && event.DirectoryName != "" && path.Base(event.DirectoryName) == event.DirectoryName && event.DirectoryName != "." && event.DirectoryName != ".." {
				parent := owner.Directory.Path
				if id != owner.Directory.ID {
					parent = drive.FilePath(info.Path, info.Name)
				}
				// Legacy indexes can lack a row for a folder containing only
				// subdirectories. Check its parent for a newly recreated namesake.
				children, err := drive.DirectoryEntries(ctx, sessionForRoot{Session: session, root: owner}, id)
				if errors.Is(err, pan.ErrNotFound) {
					// The parent disappeared after lookup. Keep the ID-based
					// removal, but don't remove a possible replacement by path.
					continue
				}
				if err != nil {
					return nil, &matchError{operation: "检查同名目录", eventType: event.Type, err: err}
				}
				if !slices.ContainsFunc(children, func(f pan.File) bool { return f.IsDirectory && f.Name == event.DirectoryName }) {
					batch.RemovedDirs[path.Join(parent, event.DirectoryName)] = event.FileID
				}
			}
			continue
		}
		if id == event.FileID && id != owner.Directory.ID && !info.IsDirectory {
			id = info.ParentID
		}
		if id == "" {
			continue
		}
		tree := id == event.FileID && id != owner.Directory.ID
		batch.AddFolder(id, tree, event.FileID)
	}
	return result, nil
}
