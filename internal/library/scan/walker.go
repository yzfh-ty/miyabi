package scan

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/drive"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/ent/file"
	"github.com/ppxb/miyabi/internal/ent/movie"
	"github.com/ppxb/miyabi/internal/export"
	mediaimage "github.com/ppxb/miyabi/internal/image"
	"github.com/ppxb/miyabi/internal/pan"
	"github.com/ppxb/miyabi/internal/syncx"
	"github.com/ppxb/miyabi/internal/tasks"
)

// DefaultPacing is an optional extra delay between scan pages. Transports
// already throttle requests, so New leaves pacing disabled unless a caller
// explicitly passes this function.
func DefaultPacing(ctx context.Context) error {
	delay := 350*time.Millisecond + time.Duration(rand.N(150))*time.Millisecond
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(delay):
		return nil
	}
}

// Scanner encapsulates the dependencies required to execute library scan jobs.
type Scanner struct {
	importLock syncx.ContextLock
	driveSvc   *drive.Drive
	db         *ent.Client
	images     *mediaimage.Cache
	tasksSvc   *tasks.Service
	exportMgr  *export.Manager
	// pace optionally delays pages for callers that need extra pacing; the
	// drive transports throttle requests, so it stays nil unless provided.
	pace     func(context.Context) error
	notifier export.MediaNotifier
}

// New creates a new Scanner with the provided dependencies.
func New(driveSvc *drive.Drive, db *ent.Client, images *mediaimage.Cache, tasksSvc *tasks.Service, exportMgr *export.Manager, pace func(context.Context) error) *Scanner {
	return &Scanner{
		driveSvc:  driveSvc,
		db:        db,
		images:    images,
		tasksSvc:  tasksSvc,
		exportMgr: exportMgr,
		pace:      pace,
	}
}

func (s *Scanner) SetMediaNotifier(notifier export.MediaNotifier) {
	s.notifier = notifier
}

// Run executes a library scan job: it walks the media directories, matches NFOs
// and videos, indexes movies and files, and enqueues metadata scraping.
func (s *Scanner) Run(ctx context.Context, job tasks.Job) error {
	payload, err := tasks.DecodePayload[domain.ScanPayload](job.Payload)
	if err != nil {
		return err
	}
	if payload.OfflineTaskID != 0 && (payload.TargetID == "" || payload.Code == "") {
		return domain.E(domain.KindInvalid, "离线扫描缺少下载位置或 JavDB 影片信息", nil)
	}
	// The completion commit is durable once Stage is done; a restart only
	// retries Emby removals whose cleanup failed after that commit.
	run := scanRun{scanner: s, taskID: job.ID, payload: &payload}
	if payload.Scan.Stage == "done" {
		return run.drainRemovedExports(ctx)
	}
	sess, err := s.driveSvc.OpenSource(ctx, payload.Source)
	if err != nil {
		return err
	}
	source := sess.Source()
	payload.Source = source
	run.session = sess
	if _, found := source.PrescrapedRoot(source.Directory.ID); found {
		return run.importPrescraped(ctx)
	}
	if payload.Scan.Stage == "reconciling" {
		return run.reconcile(ctx)
	}
	// A fresh scan gets a new marker; a resumed scan reuses its marker so files
	// indexed before an interruption remain valid during reconciliation.
	isResume := payload.ScanID != ""
	if !isResume {
		payload.ScanID = uuid.NewString()
		payload.Checkpoint = ""
		payload.Scan = domain.ScanProgress{
			Stage:                 "scanning",
			CurrentPath:           source.Directory.Path,
			DirectoriesDiscovered: 1,
		}
	} else {
		payload.Scan.Stage = "scanning"
		if payload.Scan.CurrentPath == "" {
			payload.Scan.CurrentPath = source.Directory.Path
		}
	}
	if payload.TargetID != "" {
		return run.runTarget(ctx, isResume)
	}
	return run.walk(ctx, Directory{ID: source.Directory.ID, Path: source.Directory.Path}, isResume)
}

// scanRun holds mutable state for one job; none of it is shared across runs.
type scanRun struct {
	scanner     *Scanner
	session     drive.Session
	taskID      int
	payload     *domain.ScanPayload
	directories []Directory
	seen        map[string]bool
	codes       map[string]bool
	// Counters saved with the last checkpoint; chunk commits persist these so a
	// restart never double-counts work the checkpoint will replay.
	checkpointProgress *domain.ScanProgress
}

func (r *scanRun) savePage(ctx context.Context, directoryPath string, videos []Video, prepare func([]Video) []Video) error {
	return r.session.Commit(ctx, func(tx *ent.Tx) error {
		return r.processPageTx(ctx, tx, directoryPath, videos, prepare)
	})
}

func (r *scanRun) reconcile(ctx context.Context) error {
	// Cover jobs acquire artwork protection before export configuration and
	// source protection; keep the same order while restoring cached exports.
	if r.scanner.images != nil {
		if err := r.scanner.images.LockArtwork(ctx); err != nil {
			return err
		}
		defer r.scanner.images.UnlockArtwork()
	}
	return r.scanner.exportMgr.WithConfig(func(expCfg export.Config) error {
		// Export repair, artwork checks and directory cleanup are long I/O.
		// Keep them outside the drive commit lock so other accounts' writes and
		// task claims do not wait behind this scan.
		if err := r.checkCleanup(ctx); err != nil {
			return err
		}
		if err := r.cleanupReassignedExports(ctx, expCfg); err != nil {
			return err
		}
		reusable, err := r.prepareReconcile(ctx, expCfg)
		if err != nil {
			return err
		}
		if err := r.withCommit(ctx, func(tx *ent.Tx) error {
			return r.reconcileCleanupTx(ctx, tx)
		}); err != nil {
			return err
		}
		// Each page commits on its own, so a restart replans the remaining pages
		// and reuses the jobs already created by earlier ones.
		r.payload.ReusedTasks = nil
		for after := 0; ; {
			next := 0
			if err := r.withCommit(ctx, func(tx *ent.Tx) error {
				var err error
				next, _, err = r.reconcileEnqueueTx(ctx, tx, reusable, after)
				return err
			}); err != nil {
				return err
			}
			if next == 0 {
				break
			}
			after = next
		}
		if err := r.withCommit(ctx, func(tx *ent.Tx) error {
			return r.reconcileFinishTx(ctx, tx, expCfg)
		}); err != nil {
			return err
		}
		// Emby removals are durable in the payload until this succeeds.
		return r.cleanupPendingExports(ctx, expCfg)
	})
}

// withCommit bounds one database transaction. The source lock verifies the
// mount and the queue lock keeps enqueue decisions consistent with other
// writers; neither is held during export or cleanup I/O.
func (r *scanRun) withCommit(ctx context.Context, fn func(*ent.Tx) error) error {
	commit := func() error {
		if r.scanner.tasksSvc != nil {
			if err := r.scanner.tasksSvc.Queue().Lock(ctx); err != nil {
				return err
			}
			defer r.scanner.tasksSvc.Queue().Unlock()
		}
		return ent.WithTx(ctx, r.scanner.db, fn)
	}
	if r.session != nil {
		return r.session.WithSource(ctx, commit)
	}
	return commit()
}

func (r *scanRun) runTarget(ctx context.Context, isResume bool) error {
	info, err := drive.SourceInfo(ctx, r.session, r.payload.TargetID)
	if err != nil {
		return fmt.Errorf("read completed download: %w", err)
	}
	if r.payload.OfflineTaskID != 0 && info.ID == r.payload.Source.Directory.ID {
		return domain.E(domain.KindConflict, "网盘返回的是媒体根目录，无法确定本次下载的影片文件", nil)
	}
	r.payload.TargetPath = drive.FilePath(info.Path, info.Name)
	r.payload.TargetFile = !info.IsDirectory
	if r.payload.TargetFile {
		if !domain.IsVideo(info.Name) {
			return domain.E(domain.KindInvalid, "网盘下载结果不是视频文件", nil)
		}
		videos := []Video{IdentifyVideo(info.File)}
		if r.payload.OfflineTaskID != 0 {
			videos[0].Code = r.payload.Code
		}
		if err := applyKnownCodes(ctx, r.scanner.db, r.payload.Source.AccountID, videos, r.payload.OfflineTaskID == 0); err != nil {
			return err
		}
		if err := resolveTargetNFO(ctx, r.session, videos); err != nil {
			return err
		}
		r.payload.Scan.FilesScanned, r.payload.Scan.VideoFiles = 1, 1
		if err := r.savePage(ctx, path.Dir(r.payload.TargetPath), videos, func(videos []Video) []Video {
			if videos[0].Code != "" {
				r.payload.Scan.MatchedFiles, r.payload.Scan.Movies = 1, 1
			} else {
				r.payload.Scan.UnmatchedFiles = 1
			}
			return videos
		}); err != nil {
			return err
		}
		return r.reconcile(ctx)
	}
	return r.walk(ctx, Directory{ID: info.ID, Path: r.payload.TargetPath}, isResume)
}

// resumeDirectories decodes the directories left by an interrupted scan. An
// unreadable checkpoint restarts the walk from the source root instead of
// resuming a partially decoded list that would skip directories.
func resumeDirectories(ctx context.Context, checkpoint string) []Directory {
	if checkpoint == "" {
		return nil
	}
	var directories []Directory
	if err := json.Unmarshal([]byte(checkpoint), &directories); err != nil {
		slog.WarnContext(ctx, "restarting scan from an unreadable checkpoint", "error", err)
		return nil
	}
	return directories
}

// checkpointEvery bounds how often a walk persists its resume point. A restart
// re-indexes at most this many directories, and indexing the same directory
// twice is already handled by the scan marker.
const checkpointEvery = 25

// saveCheckpoint persists the directories remaining from next so a restart
// resumes there instead of at the source root. The counters are snapshotted
// here too: chunk commits keep rewriting the payload while later directories
// are indexed, and their counters must match the checkpoint they carry.
func (r *scanRun) saveCheckpoint(ctx context.Context, next int) error {
	data, err := json.Marshal(r.directories[next:])
	if err != nil {
		return fmt.Errorf("encode scan checkpoint: %w", err)
	}
	r.payload.Checkpoint = string(data)
	progress := r.payload.Scan
	r.checkpointProgress = &progress
	return ReportScan(ctx, r.scanner.db.Task, r.taskID, *r.payload, r.scanner.tasksSvc)
}

// checkpoint yields to a pause. It prefers the queue's cached flag, so walking
// every directory does not issue a settings query per directory.
func (r *scanRun) checkpoint(ctx context.Context) error {
	if r.scanner.tasksSvc != nil {
		return r.scanner.tasksSvc.Checkpoint(ctx)
	}
	return tasks.Checkpoint(ctx, r.scanner.db)
}

var errFlatFallback = errors.New("fallback to recursive directory walk")

func (r *scanRun) walk(ctx context.Context, start Directory, isResume bool) error {
	r.seen = make(map[string]bool)
	r.directories = resumeDirectories(ctx, r.payload.Checkpoint)
	for _, d := range r.directories {
		r.seen[d.ID] = true
	}
	if len(r.directories) == 0 {
		r.directories = []Directory{start}
		r.seen[start.ID] = true
	}
	r.codes = make(map[string]bool)
	if isResume {
		existing, err := r.scanner.db.Movie.Query().Where(movie.HasFilesWith(file.ScanIDEQ(r.payload.ScanID))).Select(movie.FieldCode).Strings(ctx)
		if err != nil {
			return fmt.Errorf("load indexed movie codes: %w", err)
		}
		for _, code := range existing {
			r.codes[code] = true
		}
	}
	if !isResume && r.payload.Checkpoint == "" {
		if flat, ok := r.session.(drive.FlatLister); ok {
			err := r.walkFlat(ctx, flat, start)
			if err == nil {
				return r.finishWalk(ctx)
			}
			if !errors.Is(err, drive.ErrFlatListUnsupported) && !errors.Is(err, errFlatFallback) {
				return err
			}
			// Reset scan progress and fall back cleanly to recursive BFS walk.
			r.seen = map[string]bool{start.ID: true}
			r.directories = []Directory{start}
			r.codes = make(map[string]bool)
			r.payload.Scan = domain.ScanProgress{
				Stage:                 "scanning",
				CurrentPath:           start.Path,
				DirectoriesDiscovered: 1,
			}
		}
	}
	for next := 0; next < len(r.directories); next++ {
		directory := r.directories[next]
		r.payload.Scan.CurrentPath = directory.Path
		// Pause checks are cheap and run for every directory; progress writes
		// are throttled because the payload grows with the remaining list.
		if err := r.checkpoint(ctx); err != nil {
			// Persist the exact resume point before yielding to the pause.
			if saveErr := r.saveCheckpoint(ctx, next); saveErr != nil {
				return errors.Join(err, saveErr)
			}
			return err
		}
		if next%checkpointEvery == 0 {
			if err := r.saveCheckpoint(ctx, next); err != nil {
				return err
			}
		}
		if err := r.indexDirectory(ctx, directory); err != nil {
			return err
		}
	}
	return r.finishWalk(ctx)
}

func (r *scanRun) finishWalk(ctx context.Context) error {
	r.payload.Checkpoint = ""
	r.payload.Scan.Stage = "reconciling"
	r.payload.Scan.CurrentPath = r.payload.Source.Directory.Path
	if err := ReportScan(ctx, r.scanner.db.Task, r.taskID, *r.payload, r.scanner.tasksSvc); err != nil {
		return err
	}
	if err := tasks.Checkpoint(ctx, r.scanner.db); err != nil {
		return err
	}
	return r.reconcile(ctx)
}

// walkFlat scans a 115 subtree in flat batches (all subdirectories via nf=1&cur=0,
// then all files via show_dir=0&cur=0) matching p115strmhelper's iter_files strategy,
// then feeds each reconstructed directory into the exact same per-directory indexer.
func (r *scanRun) walkFlat(ctx context.Context, flat drive.FlatLister, start Directory) error {
	fetchAll := func(dirsOnly bool) ([]pan.File, error) {
		var entries []pan.File
		err := drive.WalkFilePages(ctx, func(offset int) (pan.FilePage, error) {
			if err := r.checkpoint(ctx); err != nil {
				return pan.FilePage{}, err
			}
			if r.scanner.pace != nil {
				if err := r.scanner.pace(ctx); err != nil {
					return pan.FilePage{}, err
				}
			}
			page, err := flat.ListFlat(ctx, start.ID, offset, dirsOnly)
			if err != nil {
				return pan.FilePage{}, err
			}
			if r.payload.Source.Directory.ID != "0" &&
				!slices.ContainsFunc(page.Path, func(d pan.Directory) bool { return d.ID == r.payload.Source.Directory.ID }) {
				return pan.FilePage{}, domain.E(domain.KindConflict, "该文件夹已移出媒体目录，请重新扫描", nil)
			}
			return page, nil
		}, func(page pan.FilePage) (bool, error) {
			entries = append(entries, page.Files...)
			return true, nil
		})
		return entries, err
	}

	shouldFallbackFlat := func(err error) bool {
		if ctx.Err() != nil || errors.Is(err, tasks.ErrPaused) ||
			errors.Is(err, pan.ErrUnauthorized) || errors.Is(err, drive.ErrSourceChanged) ||
			errors.Is(err, drive.ErrFlatListUnsupported) || domain.IsKind(err, domain.KindConflict) {
			return false
		}
		return true
	}

	dirEntries, err := fetchAll(true)
	if err != nil {
		if shouldFallbackFlat(err) {
			slog.WarnContext(ctx, "flat directory listing failed, falling back to recursive walk", "path", start.Path, "error", err)
			return errFlatFallback
		}
		return err
	}
	type dirNode struct {
		parent string
		name   string
	}
	nodes := make(map[string]dirNode, len(dirEntries))
	for _, entry := range dirEntries {
		if !entry.IsDirectory || entry.ID == start.ID {
			continue
		}
		nodes[entry.ID] = dirNode{parent: entry.ParentID, name: entry.Name}
	}

	dirPaths := map[string]string{start.ID: start.Path}
	var resolveDir func(id string, depth int) (string, bool)
	resolveDir = func(id string, depth int) (string, bool) {
		if p, ok := dirPaths[id]; ok {
			return p, true
		}
		if depth > 64 {
			return "", false
		}
		node, ok := nodes[id]
		if !ok {
			return "", false
		}
		parentPath, ok := resolveDir(node.parent, depth+1)
		if !ok {
			return "", false
		}
		full := path.Join(parentPath, node.name)
		dirPaths[id] = full
		return full, true
	}
	for id := range nodes {
		if _, ok := resolveDir(id, 0); !ok {
			return errFlatFallback
		}
	}

	fileEntries, err := fetchAll(false)
	if err != nil {
		if shouldFallbackFlat(err) {
			slog.WarnContext(ctx, "flat file listing failed, falling back to recursive walk", "path", start.Path, "error", err)
			return errFlatFallback
		}
		return err
	}
	filesByDir := make(map[string][]pan.File, len(dirPaths))
	for _, entry := range fileEntries {
		if entry.IsDirectory {
			continue
		}
		if _, ok := dirPaths[entry.ParentID]; !ok {
			// A concurrent new directory appeared between the two flat queries.
			return errFlatFallback
		}
		filesByDir[entry.ParentID] = append(filesByDir[entry.ParentID], entry)
	}

	ordered := make([]Directory, 0, len(dirPaths))
	for id, p := range dirPaths {
		ordered = append(ordered, Directory{ID: id, Path: p})
	}
	slices.SortFunc(ordered, func(a, b Directory) int {
		if a.ID == start.ID {
			return -1
		}
		if b.ID == start.ID {
			return 1
		}
		return cmp.Or(cmp.Compare(a.Path, b.Path), cmp.Compare(a.ID, b.ID))
	})

	r.directories = ordered
	r.payload.Scan.DirectoriesDiscovered = len(ordered)
	for next, directory := range ordered {
		r.payload.Scan.CurrentPath = directory.Path
		if err := r.checkpoint(ctx); err != nil {
			if saveErr := r.saveCheckpoint(ctx, next); saveErr != nil {
				return errors.Join(err, saveErr)
			}
			return err
		}
		if next%checkpointEvery == 0 {
			if err := r.saveCheckpoint(ctx, next); err != nil {
				return err
			}
		}
		if err := r.indexDirectoryEntries(ctx, directory, filesByDir[directory.ID], false); err != nil {
			return err
		}
	}
	return nil
}

func (r *scanRun) indexDirectory(ctx context.Context, directory Directory) error {
	read := func() ([]pan.File, error) {
		var entries []pan.File
		err := drive.WalkFilePages(ctx, func(offset int) (pan.FilePage, error) {
			if r.scanner.pace != nil {
				if err := r.scanner.pace(ctx); err != nil {
					return pan.FilePage{}, err
				}
			}
			page, err := r.session.List(ctx, directory.ID, offset)
			if err != nil {
				return pan.FilePage{}, err
			}
			if r.payload.Source.Directory.ID != "0" &&
				!slices.ContainsFunc(page.Path, func(d pan.Directory) bool { return d.ID == r.payload.Source.Directory.ID }) {
				return pan.FilePage{}, domain.E(domain.KindConflict, "该文件夹已移出媒体目录，请重新扫描", nil)
			}
			return page, nil
		}, func(page pan.FilePage) (bool, error) {
			entries = append(entries, page.Files...)
			return true, nil
		})
		return entries, err
	}
	entries, err := read()
	if errors.Is(err, drive.ErrDirectoryIncomplete) {
		if err := r.recordDirectoryRetry(ctx); err != nil {
			return err
		}
		entries, err = read()
	}
	if err != nil {
		return fmt.Errorf("scan %s: %w", directory.Path, err)
	}
	return r.indexDirectoryEntries(ctx, directory, entries, true)
}

func (r *scanRun) indexDirectoryEntries(ctx context.Context, directory Directory, entries []pan.File, discoverSubdirs bool) error {
	var directoryVideos []Video
	var sidecars []pan.File
	for _, entry := range entries {
		if r.seen[entry.ID] {
			continue
		}
		r.seen[entry.ID] = true
		if entry.IsDirectory {
			if discoverSubdirs {
				r.directories = append(r.directories, Directory{ID: entry.ID, Path: path.Join(directory.Path, entry.Name)})
				r.payload.Scan.DirectoriesDiscovered++
			}
			continue
		}
		r.payload.Scan.FilesScanned++
		if strings.EqualFold(path.Ext(entry.Name), ".nfo") {
			sidecars = append(sidecars, entry)
		}
		if !domain.IsVideo(entry.Name) {
			continue
		}
		r.payload.Scan.VideoFiles++
		directoryVideos = append(directoryVideos, IdentifyVideo(entry))
	}
	r.payload.Scan.DirectoriesScanned++

	if err := resolveDirectoryParts(ctx, r.scanner.db, r.payload.Source.AccountID, directory.Path, directoryVideos, sidecars); err != nil {
		return err
	}
	// Apply single-NFO tolerance matching to establish standard catalogue identity.
	if len(sidecars) > 0 {
		if err := applyKnownCodes(ctx, r.scanner.db, r.payload.Source.AccountID, directoryVideos, r.payload.OfflineTaskID == 0); err != nil {
			return err
		}
	}
	if err := ResolveNFOCodes(ctx, r.session, sidecars, directoryVideos); err != nil {
		return err
	}

	// Save directory videos in chunks of 100.
	for startIdx := 0; startIdx < len(directoryVideos); startIdx += 100 {
		chunk := directoryVideos[startIdx:min(startIdx+100, len(directoryVideos))]
		if err := r.savePage(ctx, directory.Path, chunk, func(identified []Video) []Video {
			for _, video := range identified {
				if video.Code != "" {
					r.payload.Scan.MatchedFiles++
					r.codes[video.Code] = true
				} else {
					r.payload.Scan.UnmatchedFiles++
				}
			}

			r.payload.Scan.Movies = len(r.codes)
			return identified
		}); err != nil {
			return err
		}
	}
	return nil
}
