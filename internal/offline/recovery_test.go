package offline

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/domain/download"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/ent/offlinedownload"
	"github.com/ppxb/miyabi/internal/magnet"
	"github.com/ppxb/miyabi/internal/pan"
)

type recoveryRig struct {
	t      *testing.T
	s      *Service
	client *panStub
	now    time.Time
	remote map[string]pan.OfflineTask
	events []string
	cfg    download.Config
}

func newRecoveryRig(t *testing.T) *recoveryRig {
	s, client := offlineAddFixture(t)
	r := &recoveryRig{t: t, s: s, client: client, now: time.Now(), remote: make(map[string]pan.OfflineTask), cfg: download.DefaultConfig()}
	s.policy.zeroProgressTimeout, s.policy.stalledTimeout, s.policy.completionGrace = time.Minute, time.Minute, 2*time.Minute
	s.now = func() time.Time { return r.now }
	r.saveConfig(magnet.DefaultPreferences())
	client.addOffline = func(_ context.Context, _, uri, directory string) (string, error) {
		hash := strings.TrimPrefix(uri, "magnet:?xt=urn:btih:")
		r.events = append(r.events, "add:"+hash)
		r.remote[hash] = pan.OfflineTask{Hash: hash, Status: 1, Progress: 21, RawProgress: 21.05, DirectoryID: directory}
		return hash, nil
	}
	client.offlineTasks = func(context.Context, string, int) (pan.OfflinePage, error) {
		page := pan.OfflinePage{PageCount: 1}
		for _, remote := range r.remote {
			page.Tasks = append(page.Tasks, remote)
		}
		return page, nil
	}
	client.removeOffline = func(_ context.Context, _, hash string) error {
		r.events = append(r.events, "remove:"+hash)
		delete(r.remote, hash)
		return nil
	}
	return r
}

func (r *recoveryRig) saveConfig(prefs magnet.Preferences) {
	r.t.Helper()
	if err := database.SaveSetting(r.t.Context(), r.s.database, "subscription.config", struct {
		Download    download.Config    `json:"download"`
		Preferences magnet.Preferences `json:"preferences"`
	}{r.cfg, prefs}); err != nil {
		r.t.Fatal(err)
	}
}

func (r *recoveryRig) add(hash string) *ent.OfflineDownload {
	r.t.Helper()
	result, err := r.s.AddForAccount(r.t.Context(), "100", "fixture-movie", hash)
	if err != nil {
		r.t.Fatal(err)
	}
	r.poll(0)
	return r.s.database.OfflineDownload.GetX(r.t.Context(), result.TaskID)
}

func (r *recoveryRig) poll(elapsed time.Duration) {
	r.t.Helper()
	r.now = r.now.Add(elapsed)
	if err := r.s.Sync(r.t.Context()); err != nil {
		r.t.Fatal(err)
	}
}

func TestRecoverySwitchesSeriallyAndPreservesTaskIdentity(t *testing.T) {
	r := newRecoveryRig(t)
	original := r.add(offlineHashA)
	add := r.client.addOffline
	sawCheckpoint := false
	failFirstReplacement := true
	r.client.addOffline = func(ctx context.Context, token, uri, dir string) (string, error) {
		hash := strings.TrimPrefix(uri, "magnet:?xt=urn:btih:")
		if hash == offlineHashB {
			pending := r.s.database.OfflineDownload.GetX(ctx, original.ID)
			if currentHash(pending) != offlineHashB || pending.Recovery.Action != actionSubmit || !pending.Recovery.SubmissionStarted || len(r.remote) != 0 {
				t.Fatalf("replacement was not checkpointed before submission: %+v, %+v", pending, r.remote)
			}
			sawCheckpoint = true
			if failFirstReplacement {
				failFirstReplacement = false
				return "", context.DeadlineExceeded
			}
		}
		return add(ctx, token, uri, dir)
	}
	r.poll(30 * time.Second)
	r.now = r.now.Add(30 * time.Second)
	if err := r.s.Sync(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected injected replacement failure, got %v", err)
	}
	if !sawCheckpoint {
		t.Fatal("replacement did not attempt submission in the same cycle")
	}
	pending := r.s.database.OfflineDownload.GetX(t.Context(), original.ID)
	if currentHash(pending) != offlineHashB || pending.Recovery.Action != actionSubmit || len(r.remote) != 0 {
		t.Fatalf("replacement checkpoint lost after failed submission: %+v, %+v", pending, r.remote)
	}
	if !slices.Equal(r.events, []string{"add:" + offlineHashA, "remove:" + offlineHashA}) {
		t.Fatal(r.events)
	}
	// Restart between cancellation checkpoint and replacement submission.
	r.s = New(r.s.database, r.s.catalogue, r.s.drive, r.s.tasks, r.s.library, r.s.metadata, r.s.submitTimeout)
	r.s.now = func() time.Time { return r.now }
	r.now = pending.Recovery.RetryAt
	r.poll(0)
	current := r.s.database.OfflineDownload.GetX(t.Context(), original.ID)
	if currentHash(current) != offlineHashB || current.Recovery.Action != "" || len(current.Recovery.Attempts) != 2 || len(r.remote) != 1 {
		t.Fatalf("restart failed to resume replacement: %+v", current)
	}
	if !slices.Equal(r.events, []string{"add:" + offlineHashA, "remove:" + offlineHashA, "add:" + offlineHashB}) {
		t.Fatal(r.events)
	}
	sess, err := r.s.drive.OpenSource(t.Context(), firstMountedSource(t, r.s.drive))
	if err != nil {
		t.Fatal(err)
	}
	if err := updateTestTask(r.s, t.Context(), sess, original, pan.OfflineTask{Status: 2, FileID: "old-output"}); err != nil {
		t.Fatal(err)
	}
	if got := r.s.database.OfflineDownload.GetX(t.Context(), original.ID); got.ScanTaskID != 0 || got.Status != offlinedownload.StatusRunning {
		t.Fatalf("stale completion changed replacement: %+v", got)
	}
}

func TestRecoveryDoesNotMistakeFractionalProgressForAStall(t *testing.T) {
	r := newRecoveryRig(t)
	record := r.add(offlineHashA)
	for range 5 {
		remote := r.remote[offlineHashA]
		remote.RawProgress += 0.01
		r.remote[offlineHashA] = remote
		r.poll(30 * time.Second)
	}
	current := r.s.database.OfflineDownload.GetX(t.Context(), record.ID)
	if current.Progress != 21 || current.Recovery.Stalled || len(r.events) != 1 {
		t.Fatalf("slow download was replaced: %+v, %v", current, r.events)
	}
}

func TestRecoveryObservationsExcludeOutagesAndMissingProgress(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(map[bool]string{false: "outage", true: "missing progress"}[missing], func(t *testing.T) {
			r := newRecoveryRig(t)
			record := r.add(offlineHashA)
			r.poll(30 * time.Second)
			if missing {
				remote := r.remote[offlineHashA]
				remote.ProgressUnknown = true
				remote.Progress = 0
				remote.RawProgress = 0
				r.remote[offlineHashA] = remote
				r.poll(time.Minute)
			} else {
				listing := r.client.offlineTasks
				r.client.offlineTasks = func(context.Context, string, int) (pan.OfflinePage, error) {
					return pan.OfflinePage{}, context.DeadlineExceeded
				}
				r.now = r.now.Add(10 * time.Minute)
				if err := r.s.Sync(t.Context()); err == nil {
					t.Fatal("missing listing error")
				}
				r.client.offlineTasks = listing
				r.poll(0)
			}
			current := r.s.database.OfflineDownload.GetX(t.Context(), record.ID)
			if current.Progress != 21 || len(r.events) != 1 || current.Recovery.Stalled {
				t.Fatalf("observation gap caused replacement: %+v", current)
			}
		})
	}
}

func TestRecoveryHonorsQueueAndCompletionGrace(t *testing.T) {
	for _, queued := range []bool{true, false} {
		t.Run(map[bool]string{true: "queued", false: "near completion"}[queued], func(t *testing.T) {
			r := newRecoveryRig(t)
			record := r.add(offlineHashA)
			remote := r.remote[offlineHashA]
			if queued {
				remote.Status, remote.Progress, remote.RawProgress = 0, 0, 0
			} else {
				remote.Progress, remote.RawProgress = 99, 99.2
			}
			r.remote[offlineHashA] = remote
			r.poll(0)
			r.poll(30 * time.Second)
			r.poll(30 * time.Second)
			if got := r.s.database.OfflineDownload.GetX(t.Context(), record.ID); got.Hash != offlineHashA || len(r.events) != 1 {
				t.Fatalf("premature switch: %+v", got)
			}
			if !queued {
				r.poll(30 * time.Second)
				r.poll(30 * time.Second)
				if !slices.Equal(r.events, []string{"add:" + offlineHashA, "remove:" + offlineHashA, "add:" + offlineHashB}) {
					t.Fatal("completion grace never expired", r.events)
				}
			}
		})
	}
}

func TestRecoveryExhaustionPreservesCurrentDownloadAndPreferences(t *testing.T) {
	for _, limit := range []bool{false, true} {
		t.Run(map[bool]string{false: "required subtitle", true: "attempt limit"}[limit], func(t *testing.T) {
			r := newRecoveryRig(t)
			prefs := magnet.DefaultPreferences()
			if limit {
				r.s.policy.maxAttempts = 1
			} else {
				prefs.Subtitle = magnet.PreferenceRequired
			}
			r.saveConfig(prefs)
			record := r.add(offlineHashA)
			// Changing preferences later must not silently weaken this task.
			r.saveConfig(magnet.DefaultPreferences())
			r.poll(30 * time.Second)
			r.poll(30 * time.Second)
			current := r.s.database.OfflineDownload.GetX(t.Context(), record.ID)
			if !current.Recovery.Exhausted || len(r.events) != 1 || current.Status != offlinedownload.StatusRunning {
				t.Fatalf("exhaustion removed the remaining download: %+v", current)
			}
			r.poll(time.Minute)
			if len(r.events) != 1 {
				t.Fatal(r.events)
			}
		})
	}
}

func TestCancelOnlyAffectsSelectedTaskAndIsIdempotent(t *testing.T) {
	r := newRecoveryRig(t)
	first := r.add(offlineHashA)
	other := r.add(offlineHashB)
	for range 2 {
		result, err := r.s.Cancel(t.Context(), first.ID)
		if err != nil || result.Status != "cancelled" || result.CanCancel {
			t.Fatalf("cancel: %+v, %v", result, err)
		}
	}
	r.poll(30 * time.Second)
	if len(r.remote) != 1 || r.remote[offlineHashB].Hash == "" || r.s.database.OfflineDownload.GetX(t.Context(), other.ID).Status != offlinedownload.StatusRunning {
		t.Fatal("cancel affected another task")
	}
	if !slices.Equal(r.events, []string{"add:" + offlineHashA, "add:" + offlineHashB, "remove:" + offlineHashA}) {
		t.Fatal(r.events)
	}
}

func TestCompletionWinsOverCancelAndSwitch(t *testing.T) {
	for _, cancel := range []bool{true, false} {
		t.Run(map[bool]string{true: "cancel", false: "switch"}[cancel], func(t *testing.T) {
			s, client, _, moves := cloudOfflineFixture(t)
			baseline := s.database.Task.Query().CountX(t.Context())
			record, err := s.AddForAccount(t.Context(), "100", "ABP-001", offlineHashA)
			if err != nil {
				t.Fatal(err)
			}
			client.offlineTasks = func(context.Context, string, int) (pan.OfflinePage, error) {
				return pan.OfflinePage{PageCount: 1, Tasks: []pan.OfflineTask{{Hash: offlineHashA, Status: pan.OfflineStatusDone, FileID: "30"}}}, nil
			}
			client.removeOffline = func(context.Context, string, string) error {
				t.Error("completed task was removed")
				return nil
			}
			client.addOffline = func(context.Context, string, string, string) (string, error) {
				t.Error("completed task submitted a replacement")
				return offlineHashB, nil
			}
			var result domain.OfflineSubmission
			if cancel {
				result, err = s.Cancel(t.Context(), record.TaskID)
			} else {
				result, err = s.TryNext(t.Context(), record.TaskID)
			}
			if err != nil || result.Phase != "organizing" || result.Progress != 100 || result.ScanTaskID != 0 || result.CanSwitch {
				t.Fatalf("completion lost: %+v, %v", result, err)
			}
			if err := s.Sync(t.Context()); err != nil {
				t.Fatal(err)
			}
			current := s.database.OfflineDownload.GetX(t.Context(), record.TaskID)
			if current.Status != offlinedownload.StatusDone || *moves != 3 || s.database.Task.Query().CountX(t.Context()) != baseline+1 {
				t.Fatalf("completion did not organize independently: %+v moves=%d", current, *moves)
			}
		})
	}
}

func TestFailedCancellationNeverSubmitsReplacement(t *testing.T) {
	r := newRecoveryRig(t)
	record := r.add(offlineHashA)
	failure := errors.New("fixture removal failed")
	r.client.removeOffline = func(context.Context, string, string) error { return failure }
	if _, err := r.s.TryNext(t.Context(), record.ID); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	current := r.s.database.OfflineDownload.GetX(t.Context(), record.ID)
	if current.Hash != offlineHashA || current.Recovery.Action != actionSwitch || len(r.events) != 1 {
		t.Fatalf("failed removal advanced candidate: %+v", current)
	}
	r.poll(30 * time.Second)
	if len(r.events) != 1 {
		t.Fatal(r.events)
	}
	// Cancellation may succeed remotely while its response is lost. A later
	// complete listing resolves the checkpoint before submitting the replacement.
	delete(r.remote, offlineHashA)
	add := r.client.addOffline
	r.client.addOffline = func(ctx context.Context, token, uri, dir string) (string, error) {
		pending := r.s.database.OfflineDownload.GetX(ctx, record.ID)
		if currentHash(pending) != offlineHashB || pending.Recovery.Action != actionSubmit || len(r.remote) != 0 {
			t.Fatalf("replacement submitted before cancellation checkpoint: %+v, %+v", pending, r.remote)
		}
		return add(ctx, token, uri, dir)
	}
	r.now = current.Recovery.RetryAt
	r.poll(0)
	if !slices.Equal(r.events, []string{"add:" + offlineHashA, "add:" + offlineHashB}) {
		t.Fatal(r.events)
	}
}

func TestSubmissionTimeoutRecoversWithoutAnotherAdd(t *testing.T) {
	r := newRecoveryRig(t)
	add := r.client.addOffline
	r.client.addOffline = func(ctx context.Context, token, uri, dir string) (string, error) {
		_, _ = add(ctx, token, uri, dir)
		return "", context.DeadlineExceeded
	}
	if _, err := r.s.AddForAccount(t.Context(), "100", "fixture-movie", offlineHashA); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	record := r.s.database.OfflineDownload.Query().OnlyX(t.Context())
	if record.Recovery.Action != actionSubmit || !record.Recovery.SubmissionStarted {
		t.Fatalf("submission intent lost: %+v", record)
	}
	r.s = New(r.s.database, r.s.catalogue, r.s.drive, r.s.tasks, r.s.library, r.s.metadata, r.s.submitTimeout)
	r.s.now = func() time.Time { return r.now }
	r.now = record.Recovery.RetryAt
	r.poll(0)
	current := r.s.database.OfflineDownload.GetX(t.Context(), record.ID)
	if current.Recovery.Action != "" || current.InfoHash != offlineHashA || len(r.events) != 1 || len(current.Recovery.Attempts) != 1 {
		t.Fatalf("timeout duplicated submission: %+v, %v", current, r.events)
	}
}

func TestCancelBetweenSwitchAndSubmissionDoesNotStartNext(t *testing.T) {
	r := newRecoveryRig(t)
	record := r.add(offlineHashA)
	add := r.client.addOffline
	r.client.addOffline = func(ctx context.Context, token, uri, dir string) (string, error) {
		if strings.TrimPrefix(uri, "magnet:?xt=urn:btih:") == offlineHashB {
			return "", context.DeadlineExceeded
		}
		return add(ctx, token, uri, dir)
	}
	if _, err := r.s.TryNext(t.Context(), record.ID); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected submission failure, got %v", err)
	}
	r.client.addOffline = add
	if _, err := r.s.Cancel(t.Context(), record.ID); err != nil {
		t.Fatal(err)
	}
	r.poll(time.Minute)
	if len(r.remote) != 0 || !slices.Equal(r.events, []string{"add:" + offlineHashA, "remove:" + offlineHashA}) || r.s.database.OfflineDownload.GetX(t.Context(), record.ID).Status != offlinedownload.StatusCancelled {
		t.Fatal("cancel started next candidate", r.events)
	}
}

func TestDisablingAutoSwitchKeepsDownloadAndAllowsManualNext(t *testing.T) {
	r := newRecoveryRig(t)
	r.cfg.AutoSwitch = false
	r.saveConfig(magnet.DefaultPreferences())
	record := r.add(offlineHashA)
	r.poll(30 * time.Second)
	r.poll(30 * time.Second)
	if len(r.events) != 1 || !r.s.database.OfflineDownload.GetX(t.Context(), record.ID).Recovery.Stalled {
		t.Fatal("disabled automation changed download")
	}
	if _, err := r.s.TryNext(t.Context(), record.ID); err != nil {
		t.Fatal(err)
	}
	r.poll(30 * time.Second)
	if len(r.events) != 3 {
		t.Fatal("manual next did not run", r.events)
	}
}

func TestSwitchKeepsHistoryVisibleAndDeduplicatesCurrentCandidate(t *testing.T) {
	r := newRecoveryRig(t)
	record := r.add(offlineHashA)
	// A newer historical row must not shadow the older task after it switches.
	r.s.database.OfflineDownload.Create().SetHash(offlineHashB).SetInfoHash(offlineHashB).
		SetCode(record.Code).SetAccountID(record.AccountID).SetDirectoryID(record.DirectoryID).
		SetStatus(offlinedownload.StatusDone).SaveX(t.Context())
	if _, err := r.s.TryNext(t.Context(), record.ID); err != nil {
		t.Fatal(err)
	}
	r.poll(30 * time.Second)
	activity, err := r.s.Activity(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(activity.Tasks, func(task domain.OfflineSubmission) bool {
		return task.TaskID == record.ID && task.Hash == offlineHashB && task.CanCancel
	}) {
		t.Fatal("switched task vanished", activity)
	}
	for _, hash := range []string{offlineHashA, offlineHashB} {
		result, err := r.s.AddForAccount(t.Context(), "100", record.Code, hash)
		if err != nil || result.TaskID != record.ID {
			t.Fatalf("candidate created duplicate: %+v, %v", result, err)
		}
	}
	if len(r.events) != 3 {
		t.Fatal(r.events)
	}
}

func TestRecoveryUsesRemoteHashToExcludeDuplicateCandidates(t *testing.T) {
	r := newRecoveryRig(t)
	add := r.client.addOffline
	r.client.addOffline = func(ctx context.Context, token, uri, dir string) (string, error) {
		_, err := add(ctx, token, uri, dir)
		remote := r.remote[offlineHashA]
		delete(r.remote, offlineHashA)
		remote.Hash = strings.ToUpper(offlineHashB)
		r.remote[offlineHashB] = remote
		return remote.Hash, err
	}
	record := r.add(offlineHashA)
	r.poll(30 * time.Second)
	r.poll(30 * time.Second)
	current := r.s.database.OfflineDownload.GetX(t.Context(), record.ID)
	if !current.Recovery.Exhausted || len(r.events) != 1 {
		t.Fatalf("same info hash counted as a replacement: %+v, %v", current, r.events)
	}
}

func TestRecoveryStopsSwitchingWhenMovieWasIndexed(t *testing.T) {
	r := newRecoveryRig(t)
	record := r.add(offlineHashA)
	film := r.s.database.Movie.Create().SetCode(record.Code).SaveX(t.Context())
	source, _, err := r.s.drive.Mount(t.Context(), record.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	r.s.database.File.Create().SetFileID("existing-video").SetName("existing.mp4").SetSize(1).
		SetAccountID(record.AccountID).SetRootID(source.Directory.ID).SetMovie(film).SaveX(t.Context())
	r.poll(30 * time.Second)
	r.poll(30 * time.Second)
	if got := r.s.database.OfflineDownload.GetX(t.Context(), record.ID); !got.Recovery.Exhausted || len(r.events) != 1 {
		t.Fatalf("indexed movie triggered replacement: %+v", got)
	}
}

func TestManualSwitchResumesAfterErrorWithAutomationDisabled(t *testing.T) {
	r := newRecoveryRig(t)
	r.cfg.AutoSwitch = false
	r.saveConfig(magnet.DefaultPreferences())
	record := r.add(offlineHashA)
	remove := r.client.removeOffline
	r.client.removeOffline = func(context.Context, string, string) error { return errors.New("fixture temporary error") }
	if _, err := r.s.TryNext(t.Context(), record.ID); err == nil {
		t.Fatal("expected removal error")
	}
	current := r.s.database.OfflineDownload.GetX(t.Context(), record.ID)
	r.client.removeOffline = remove
	r.now = current.Recovery.RetryAt
	r.poll(0)
	r.poll(30 * time.Second)
	if currentHash(r.s.database.OfflineDownload.GetX(t.Context(), record.ID)) != offlineHashB || len(r.events) != 3 {
		t.Fatal("manual recovery was disabled", r.events)
	}
}

func TestRecoveryReplacesExplicitFailureButDefersListingErrors(t *testing.T) {
	r := newRecoveryRig(t)
	record := r.add(offlineHashA)
	remote := r.remote[offlineHashA]
	remote.Status = -1
	r.remote[offlineHashA] = remote
	r.poll(30 * time.Second)
	if currentHash(r.s.database.OfflineDownload.GetX(t.Context(), record.ID)) != offlineHashB || len(r.events) != 3 {
		t.Fatal("failed task was not replaced in a single sync cycle", r.events)
	}
}

func TestSyncReusesObservedPagesAcrossRecoveryAndDuplicateHistory(t *testing.T) {
	const (
		hashC = "cccccccccccccccccccccccccccccccccccccccc"
		hashD = "dddddddddddddddddddddddddddddddddddddddd"
	)
	r := newRecoveryRig(t)
	cat := r.s.catalogue.(*stubCatalogue)
	cat.magnets["ABP-002"] = []domain.Magnet{{Hash: hashC}, {Hash: hashD}}

	first := r.add(offlineHashA)
	secondRes, err := r.s.AddForAccount(t.Context(), "100", "ABP-002", hashC)
	if err != nil {
		t.Fatal(err)
	}
	r.poll(0)
	second := r.s.database.OfflineDownload.GetX(t.Context(), secondRes.TaskID)

	// Pre-populate stale remote history for hashD on page 2 (its video is gone).
	r.remote[hashD] = pan.OfflineTask{Hash: hashD, Status: pan.OfflineStatusDone, FileID: "gone-video", DirectoryID: "10"}
	r.client.info = func(context.Context, string, string) (pan.FileInfo, error) {
		return pan.FileInfo{}, pan.ErrNotFound
	}
	add := r.client.addOffline
	existedOnce := false
	r.client.addOffline = func(ctx context.Context, token, uri, dir string) (string, error) {
		hash := strings.TrimPrefix(uri, "magnet:?xt=urn:btih:")
		if hash == hashD && !existedOnce {
			existedOnce = true
			return "", pan.ErrOfflineExists
		}
		return add(ctx, token, uri, dir)
	}

	pageCalls := 0
	r.client.offlineTasks = func(_ context.Context, _ string, page int) (pan.OfflinePage, error) {
		pageCalls++
		if page == 1 {
			var tasks []pan.OfflineTask
			if task, ok := r.remote[offlineHashA]; ok {
				tasks = append(tasks, task)
			}
			return pan.OfflinePage{PageCount: 2, Tasks: tasks}, nil
		}
		var tasks []pan.OfflineTask
		for _, h := range []string{hashC, hashD, offlineHashB} {
			if task, ok := r.remote[h]; ok {
				tasks = append(tasks, task)
			}
		}
		return pan.OfflinePage{PageCount: 2, Tasks: tasks}, nil
	}

	r.poll(30 * time.Second)
	pageCalls = 0
	r.poll(30 * time.Second)

	if pageCalls != 2 {
		t.Fatalf("expected 1 full 2-page pass across sync + recovery + duplicate history, got %d page fetches", pageCalls)
	}
	gotFirst := r.s.database.OfflineDownload.GetX(t.Context(), first.ID)
	gotSecond := r.s.database.OfflineDownload.GetX(t.Context(), second.ID)
	if currentHash(gotFirst) != offlineHashB || gotFirst.Recovery.Action != "" {
		t.Fatalf("first task did not switch in one cycle: %+v", gotFirst)
	}
	if currentHash(gotSecond) != hashD || gotSecond.Recovery.Action != "" {
		t.Fatalf("second task did not switch in one cycle: %+v", gotSecond)
	}
}

func TestSyncFallsBackWhenPartialListingMissesPendingSubmission(t *testing.T) {
	const hashC = "cccccccccccccccccccccccccccccccccccccccc"
	r := newRecoveryRig(t)
	cat := r.s.catalogue.(*stubCatalogue)
	cat.magnets["ABP-002"] = []domain.Magnet{{Hash: hashC}}

	// Task 1 is running on page 1 so syncSource stops after page 1.
	_ = r.add(offlineHashA)

	// Task 2 timed out during submission and actually exists on page 2.
	add := r.client.addOffline
	r.client.addOffline = func(ctx context.Context, token, uri, dir string) (string, error) {
		_, _ = add(ctx, token, uri, dir)
		return "", context.DeadlineExceeded
	}
	if _, err := r.s.AddForAccount(t.Context(), "100", "ABP-002", hashC); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected timeout, got %v", err)
	}
	r.client.addOffline = add
	pending := r.s.database.OfflineDownload.Query().Where(offlinedownload.HashEQ(hashC)).OnlyX(t.Context())

	pageCalls := 0
	r.client.offlineTasks = func(_ context.Context, _ string, page int) (pan.OfflinePage, error) {
		pageCalls++
		if page == 1 {
			return pan.OfflinePage{PageCount: 2, Tasks: []pan.OfflineTask{r.remote[offlineHashA]}}, nil
		}
		return pan.OfflinePage{PageCount: 2, Tasks: []pan.OfflineTask{r.remote[hashC]}}, nil
	}

	r.now = pending.Recovery.RetryAt
	r.poll(0)

	got := r.s.database.OfflineDownload.GetX(t.Context(), pending.ID)
	if got.Recovery.Action != "" || got.InfoHash != hashC {
		t.Fatalf("pending submission on page 2 was not recovered: %+v", got)
	}
	// Page 1 during sync + pages 1..2 during lookup fallback = 3 page fetches (not skipped as missing).
	if pageCalls != 3 {
		t.Fatalf("expected 3 page fetches with fallback from partial listing, got %d", pageCalls)
	}
}

func TestRecoveryDoesNotHeadOfLineBlockAcrossMultipleStalledTasks(t *testing.T) {
	const (
		hashC = "cccccccccccccccccccccccccccccccccccccccc"
		hashD = "dddddddddddddddddddddddddddddddddddddddd"
		hashE = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
		hashF = "ffffffffffffffffffffffffffffffffffffffff"
	)
	r := newRecoveryRig(t)
	cat := r.s.catalogue.(*stubCatalogue)
	cat.magnets["ABP-002"] = []domain.Magnet{{Hash: hashC}, {Hash: hashD}}
	cat.magnets["ABP-003"] = []domain.Magnet{{Hash: hashE}, {Hash: hashF}}

	first := r.add(offlineHashA)
	res2, err := r.s.AddForAccount(t.Context(), "100", "ABP-002", hashC)
	if err != nil {
		t.Fatal(err)
	}
	res3, err := r.s.AddForAccount(t.Context(), "100", "ABP-003", hashE)
	if err != nil {
		t.Fatal(err)
	}
	r.poll(0)

	// Make the first task fail removal; tasks 2 and 3 must still switch in the same cycle.
	remove := r.client.removeOffline
	removeFailure := errors.New("fixture temporary remove failure")
	r.client.removeOffline = func(ctx context.Context, token, hash string) error {
		if hash == offlineHashA {
			return removeFailure
		}
		return remove(ctx, token, hash)
	}

	r.poll(30 * time.Second)
	r.now = r.now.Add(30 * time.Second)
	if err := r.s.Sync(t.Context()); !errors.Is(err, removeFailure) {
		t.Fatalf("expected first task error to surface, got %v", err)
	}

	got1 := r.s.database.OfflineDownload.GetX(t.Context(), first.ID)
	got2 := r.s.database.OfflineDownload.GetX(t.Context(), res2.TaskID)
	got3 := r.s.database.OfflineDownload.GetX(t.Context(), res3.TaskID)
	if currentHash(got1) != offlineHashA || got1.Recovery.Action != actionSwitch {
		t.Fatalf("first task should remain pending switch retry: %+v", got1)
	}
	if currentHash(got2) != hashD || got2.Recovery.Action != "" {
		t.Fatalf("second task was blocked by first task: %+v", got2)
	}
	if currentHash(got3) != hashF || got3.Recovery.Action != "" {
		t.Fatalf("third task was blocked by first task: %+v", got3)
	}
}

func TestSyncRefreshesCompleteCacheWhenAddReportsOfflineExists(t *testing.T) {
	r := newRecoveryRig(t)
	record := r.add(offlineHashA)

	// Remote listing initially only has offlineHashA (complete 1-page snapshot).
	// When replacement hashB is submitted, 115 reports ErrOfflineExists because
	// an external task appeared after the initial listing.
	r.client.info = func(context.Context, string, string) (pan.FileInfo, error) {
		return pan.FileInfo{}, pan.ErrNotFound
	}
	add := r.client.addOffline
	existedOnce := false
	r.client.addOffline = func(ctx context.Context, token, uri, dir string) (string, error) {
		hash := strings.TrimPrefix(uri, "magnet:?xt=urn:btih:")
		if hash == offlineHashB && !existedOnce {
			existedOnce = true
			r.remote[offlineHashB] = pan.OfflineTask{Hash: strings.ToUpper(offlineHashB), Status: pan.OfflineStatusDone, FileID: "stale-video", DirectoryID: "10"}
			return "", pan.ErrOfflineExists
		}
		return add(ctx, token, uri, dir)
	}

	pageCalls := 0
	list := r.client.offlineTasks
	r.client.offlineTasks = func(ctx context.Context, token string, page int) (pan.OfflinePage, error) {
		pageCalls++
		return list(ctx, token, page)
	}

	r.poll(30 * time.Second)
	pageCalls = 0
	r.poll(30 * time.Second)

	if pageCalls != 2 {
		t.Fatalf("expected 1 initial pass + 1 forced refresh on ErrOfflineExists, got %d page fetches", pageCalls)
	}
	got := r.s.database.OfflineDownload.GetX(t.Context(), record.ID)
	if currentHash(got) != offlineHashB || got.Recovery.Action != "" {
		t.Fatalf("replacement did not recover after ErrOfflineExists cache miss: %+v", got)
	}
}

func TestRecoveryStopsSourceOnAccountAuthError(t *testing.T) {
	const (
		hashC = "cccccccccccccccccccccccccccccccccccccccc"
		hashD = "dddddddddddddddddddddddddddddddddddddddd"
	)
	r := newRecoveryRig(t)
	cat := r.s.catalogue.(*stubCatalogue)
	cat.magnets["ABP-002"] = []domain.Magnet{{Hash: hashC}, {Hash: hashD}}

	_ = r.add(offlineHashA)
	res2, err := r.s.AddForAccount(t.Context(), "100", "ABP-002", hashC)
	if err != nil {
		t.Fatal(err)
	}
	r.poll(0)

	removeCalls := 0
	r.client.removeOffline = func(_ context.Context, _, hash string) error {
		removeCalls++
		if hash != offlineHashA {
			t.Fatalf("unexpected remove for later task %s after auth error", hash)
		}
		return pan.ErrUnauthorized
	}

	r.poll(30 * time.Second)
	r.poll(30 * time.Second)
	// A remote authorization failure does not remove a Cookie account or its mount.
	// This sync pass must stop before processing the next task.
	if removeCalls != 1 {
		t.Fatalf("expected recovery to abort source on ErrUnauthorized, got %d remove calls", removeCalls)
	}
	got2 := r.s.database.OfflineDownload.GetX(t.Context(), res2.TaskID)
	if currentHash(got2) != hashC || got2.Recovery.Action != "" {
		t.Fatalf("second task should not have started after account auth failure: %+v", got2)
	}
}

func TestOriginalRestartBudgetSurvivesTimeout(t *testing.T) {
	r := newRecoveryRig(t)
	record := r.add(offlineHashA)
	remote := r.remote[offlineHashA]
	remote.Status = pan.OfflineStatusFailed
	remote.CanRestart = true
	r.remote[offlineHashA] = remote
	calls := 0
	r.client.restartOffline = func(hash string) error {
		calls++
		stored := r.s.database.OfflineDownload.GetX(t.Context(), record.ID)
		if hash != record.InfoHash || stored.Recovery.RestartAttempts != calls {
			t.Fatal("restart budget was not persisted before request")
		}
		return context.DeadlineExceeded
	}
	r.poll(time.Minute)
	if calls != 0 {
		t.Fatal("first observation restarted download")
	}
	for i := 1; i <= 3; i++ {
		r.now = r.now.Add(24 * time.Hour)
		if err := r.s.Sync(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("restart %d: %v", i, err)
		}
		remote.CanRestart = false
		r.remote[offlineHashA] = remote
		r.poll(time.Minute)
		if calls != i || len(r.events) != 1 {
			t.Fatalf("task repeated or switched during grace period %v", r.events)
		}
		remote.CanRestart = true
		r.remote[offlineHashA] = remote
	}
	r.poll(24 * time.Hour)
	if calls != 3 {
		t.Fatal("restart budget exceeded")
	}
}

func TestSyncSkipsCooldownFailedTaskWithoutPagingHistory(t *testing.T) {
	r := newRecoveryRig(t)
	record := r.add(offlineHashA)
	remote := r.remote[offlineHashA]
	remote.Status = pan.OfflineStatusFailed
	remote.CanRestart = true
	r.remote[offlineHashA] = remote

	pageCalls := 0
	r.client.offlineTasks = func(_ context.Context, _ string, page int) (pan.OfflinePage, error) {
		pageCalls++
		if page == 1 {
			return pan.OfflinePage{PageCount: 3, Tasks: []pan.OfflineTask{r.remote[offlineHashA]}}, nil
		}
		return pan.OfflinePage{PageCount: 3}, nil
	}
	restarts := 0
	r.client.restartOffline = func(string) error {
		restarts++
		return nil
	}

	// First failure observation enters 24h cooldown without restarting.
	r.poll(time.Minute)
	if restarts != 0 {
		t.Fatalf("unexpected immediate restart: %d", restarts)
	}

	// During cooldown, Sync must not fetch any offline history pages.
	pageCalls = 0
	r.poll(time.Minute)
	r.poll(time.Hour)
	if pageCalls != 0 {
		t.Fatalf("cooldown failed task triggered %d page fetches, want 0", pageCalls)
	}

	// Once cooldown elapses, Sync resumes and restarts the task.
	r.poll(23 * time.Hour)
	if restarts != 1 || pageCalls != 3 {
		t.Fatalf("after cooldown expected restart=1 pageCalls=3, got restart=%d pageCalls=%d", restarts, pageCalls)
	}
	stored := r.s.database.OfflineDownload.GetX(t.Context(), record.ID)
	if stored.Status != offlinedownload.StatusRunning || stored.Recovery.RestartAttempts != 1 {
		t.Fatalf("expected StatusRunning and RestartAttempts=1 after restart, got status=%s recovery=%+v", stored.Status, stored.Recovery)
	}

	// Immediately after restart, Sync must keep polling and observe progress
	// rather than being blinded by the 24h RestartAt cooldown.
	remote = r.remote[offlineHashA]
	remote.Status = pan.OfflineStatusRunning
	remote.Progress = 65
	remote.RawProgress = 65
	remote.CanRestart = false
	r.remote[offlineHashA] = remote
	pageCalls = 0
	r.poll(time.Minute)
	stored = r.s.database.OfflineDownload.GetX(t.Context(), record.ID)
	if pageCalls == 0 || stored.Progress != 65 {
		t.Fatalf("restarted task was skipped during cooldown: pageCalls=%d progress=%d", pageCalls, stored.Progress)
	}
}

func TestDeferActionTerminatesConflictAndExcessiveRetries(t *testing.T) {
	t.Run("conflict", func(t *testing.T) {
		r := newRecoveryRig(t)
		r.client.addOffline = func(context.Context, string, string, string) (string, error) {
			return "", pan.ErrOfflineExists
		}
		r.remote[offlineHashA] = pan.OfflineTask{Hash: offlineHashA, Status: pan.OfflineStatusRunning, DirectoryID: "other-dir"}

		if _, err := r.s.AddForAccount(t.Context(), "100", "fixture-movie", offlineHashA); !domain.IsKind(err, domain.KindConflict) {
			t.Fatalf("expected conflict error, got %v", err)
		}
		rec := r.s.database.OfflineDownload.Query().OnlyX(t.Context())
		if rec.Status != offlinedownload.StatusFailed || rec.Recovery.Action != "" || !rec.Recovery.Exhausted || !rec.Recovery.RetryAt.IsZero() {
			t.Fatalf("conflict action was not terminated: %+v %+v", rec, rec.Recovery)
		}
		pageCalls := 0
		r.client.offlineTasks = func(context.Context, string, int) (pan.OfflinePage, error) {
			pageCalls++
			return pan.OfflinePage{PageCount: 1}, nil
		}
		r.poll(2 * time.Hour)
		if pageCalls != 0 {
			t.Fatalf("terminated conflict task kept polling: %d", pageCalls)
		}
	})

	t.Run("max_failures", func(t *testing.T) {
		r := newRecoveryRig(t)
		transient := errors.New("temporary upstream failure")
		r.client.addOffline = func(context.Context, string, string, string) (string, error) {
			return "", transient
		}
		if _, err := r.s.AddForAccount(t.Context(), "100", "fixture-movie", offlineHashA); !errors.Is(err, transient) {
			t.Fatalf("expected transient error, got %v", err)
		}
		rec := r.s.database.OfflineDownload.Query().OnlyX(t.Context())
		for i := 1; i < maxActionFailures; i++ {
			if rec.Status != offlinedownload.StatusRunning || rec.Recovery.Action != actionSubmit {
				t.Fatalf("attempt %d terminated early: %+v %+v", i, rec, rec.Recovery)
			}
			r.now = rec.Recovery.RetryAt
			if err := r.s.Sync(t.Context()); !errors.Is(err, transient) {
				t.Fatalf("attempt %d: %v", i+1, err)
			}
			rec = r.s.database.OfflineDownload.GetX(t.Context(), rec.ID)
		}
		if rec.Status != offlinedownload.StatusFailed || rec.Recovery.Action != "" || !rec.Recovery.Exhausted || !rec.Recovery.RetryAt.IsZero() || rec.Recovery.Failures != 0 {
			t.Fatalf("task did not terminate cleanly after maxActionFailures: %+v %+v", rec, rec.Recovery)
		}
	})

	t.Run("cancel_never_abandoned_and_running_preserved_on_switch_abort", func(t *testing.T) {
		r := newRecoveryRig(t)
		rec := r.add(offlineHashA)
		// Stalled switch failing before removal must keep the running task alive.
		r.client.removeOffline = func(context.Context, string, string) error {
			return errors.New("temporary remove error")
		}
		delete(r.remote, offlineHashA)
		// Trigger manual switch against a missing remote task (KindConflict before removal).
		if _, err := r.s.TryNext(t.Context(), rec.ID); !domain.IsKind(err, domain.KindConflict) {
			t.Fatalf("expected conflict error, got %v", err)
		}
		got := r.s.database.OfflineDownload.GetX(t.Context(), rec.ID)
		if got.Status != offlinedownload.StatusRunning || got.Recovery.Action != "" || !got.Recovery.Exhausted || got.Recovery.Failures != 0 {
			t.Fatalf("switch abort before removal should preserve running task: %+v %+v", got, got.Recovery)
		}

		// Explicit Cancel must keep retrying past maxActionFailures rather than dropping intent.
		r.remote[offlineHashA] = pan.OfflineTask{Hash: offlineHashA, Status: pan.OfflineStatusRunning, Progress: 21, DirectoryID: "10"}
		if _, err := r.s.Cancel(t.Context(), rec.ID); err == nil {
			t.Fatal("expected cancel failure")
		}
		got = r.s.database.OfflineDownload.GetX(t.Context(), rec.ID)
		for i := 1; i <= maxActionFailures; i++ {
			r.now = got.Recovery.RetryAt
			_ = r.s.Sync(t.Context())
			got = r.s.database.OfflineDownload.GetX(t.Context(), rec.ID)
			if got.Recovery.Action != actionCancel {
				t.Fatalf("cancel action dropped at failure %d: %+v", i, got.Recovery)
			}
		}
	})
}

func TestOriginalRestartBusyErrorRestoresBudgetAndUsesShortBackoff(t *testing.T) {
	r := newRecoveryRig(t)
	record := r.add(offlineHashA)
	remote := r.remote[offlineHashA]
	remote.Status = pan.OfflineStatusFailed
	remote.CanRestart = true
	r.remote[offlineHashA] = remote

	busy := domain.E(domain.KindBusy, "115 rate limited", nil)
	calls := 0
	r.client.restartOffline = func(string) error {
		calls++
		if calls == 1 {
			return busy
		}
		return nil
	}

	r.poll(time.Minute)
	r.now = r.now.Add(24 * time.Hour)
	if err := r.s.Sync(t.Context()); !errors.Is(err, busy) {
		t.Fatalf("expected busy error, got %v", err)
	}
	stored := r.s.database.OfflineDownload.GetX(t.Context(), record.ID)
	if stored.Recovery.RestartAttempts != 0 {
		t.Fatalf("busy error consumed restart budget: %+v", stored.Recovery)
	}
	if !stored.Recovery.RestartAt.Equal(r.now.Add(5 * time.Minute)) {
		t.Fatalf("expected 5m short backoff, got %v (now=%v)", stored.Recovery.RestartAt, r.now)
	}

	r.poll(5 * time.Minute)
	stored = r.s.database.OfflineDownload.GetX(t.Context(), record.ID)
	if calls != 2 || stored.Recovery.RestartAttempts != 1 {
		t.Fatalf("short backoff retry did not succeed: calls=%d recovery=%+v", calls, stored.Recovery)
	}
}
