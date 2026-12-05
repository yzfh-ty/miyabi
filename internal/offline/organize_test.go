package offline

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/domain/download"
	"github.com/ppxb/miyabi/internal/drive"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/ent/movie"
	"github.com/ppxb/miyabi/internal/ent/offlinedownload"
	"github.com/ppxb/miyabi/internal/pan"
)

func stagingFixture(t *testing.T) (*Service, *panStub, map[string]pan.File, domain.LibrarySource, map[string][]download.OrganizeFile) {
	t.Helper()
	s, client, files, _ := cloudOfflineFixture(t)
	for i, id := range []string{"41", "42"} {
		entry := files[id]
		entry.ParentID, entry.Name, entry.Complete = "10", fmt.Sprintf("ABP-001 part%d.mp4", i+1), true
		files[id] = entry
	}
	source, _, err := s.drive.Mount(t.Context(), "100")
	if err != nil {
		t.Fatal(err)
	}
	plans, err := s.drive.PlanStagingOrganize(t.Context(), source)
	if err != nil || len(plans["ABP-001"]) != 2 {
		t.Fatalf("staging plans = %+v, %v", plans, err)
	}
	if err := database.SaveSetting(t.Context(), s.database, stagingCheckpointKey("100"), stagingCheckpoint{Source: source, Plans: plans}); err != nil {
		t.Fatal(err)
	}
	return s, client, files, source, plans
}

func TestCancelledDownloadStagingIsNotOrganized(t *testing.T) {
	for _, known := range []bool{true, false} {
		t.Run(map[bool]string{true: "known output", false: "missing output ID"}[known], func(t *testing.T) {
			ctx := t.Context()
			s, client, files, moves := cloudOfflineFixture(t)
			item, err := s.AddForAccount(ctx, "100", "ABP-001", offlineHashA)
			if err != nil {
				t.Fatal(err)
			}
			original := s.database.OfflineDownload.GetX(ctx, item.TaskID)
			for _, id := range []string{"41", "42"} {
				video := files[id]
				video.Name, video.UploadTime = "ABP-001-"+id+".mp4", original.CreatedAt.Unix()
				files[id] = video
			}
			remote := pan.OfflineTask{Hash: offlineHashA, Status: pan.OfflineStatusRunning, DirectoryID: "10"}
			originalParent := "30"
			if known {
				state := *original.Recovery
				state.Attempts = nil // Existing database rows can predate attempts.
				s.database.OfflineDownload.UpdateOneID(item.TaskID).SetRecovery(&state).ExecX(ctx)
				remote.FileID, originalParent = "31", "32"
				files["31"] = pan.File{ID: "31", ParentID: "30", Name: "cancelled output", IsDirectory: true}
				files["32"] = pan.File{ID: "32", ParentID: "31", Name: "nested videos", IsDirectory: true}
				for _, id := range []string{"41", "42", "43", "44"} {
					entry := files[id]
					entry.ParentID = originalParent
					files[id] = entry
				}
			}
			client.offlineTasks = func(context.Context, string, int) (pan.OfflinePage, error) {
				return pan.OfflinePage{PageCount: 1, Tasks: []pan.OfflineTask{remote}}, nil
			}
			client.removeOffline = func(context.Context, string, string) error { return nil }
			if cancelled, err := s.Cancel(ctx, item.TaskID); err != nil || cancelled.Status != "cancelled" {
				t.Fatalf("cancel: %v %v", cancelled.Status, err)
			}
			if known {
				state := s.database.OfflineDownload.GetX(ctx, item.TaskID).Recovery
				if state.Attempts[0].OutputID != "31" {
					t.Fatal("cancel did not persist the remote folder ID")
				}
			}
			source, _, err := s.drive.Mount(ctx, "100")
			if err != nil {
				t.Fatal(err)
			}
			checkpoint := stagingCheckpoint{Source: source, Plans: map[string][]download.OrganizeFile{
				"ABP-001": {{ID: "41", Name: "ABP-001.mp4", ParentID: originalParent, ContainerID: "30"}},
			}, PendingCleanup: []string{"30"}}
			if err := s.saveStagingCheckpoint(ctx, checkpoint); err != nil {
				t.Fatal(err)
			}
			if err := s.OrganizeStaging(ctx); err != nil {
				t.Fatal(err)
			}
			if *moves != 0 || s.database.File.Query().CountX(ctx) != 0 || files["41"].ParentID != originalParent {
				t.Fatalf("cancelled output was moved or indexed: moves=%d, index=%d, parent=%s", *moves, s.database.File.Query().CountX(ctx), files["41"].ParentID)
			}
			files["99"] = pan.File{ID: "99", ParentID: "10", Name: "ABP-001.mp4", Size: domain.MinVideoSize, Complete: true, UploadTime: time.Now().Add(time.Minute).Unix()}
			if err := s.OrganizeStaging(ctx); err != nil {
				t.Fatal(err)
			}
			indexed := s.database.File.Query().AllX(ctx)
			if len(indexed) != 1 || indexed[0].FileID != "99" || indexed[0].Name != "ABP-001.mp4" || files["41"].ParentID != originalParent {
				t.Fatal("later upload was not organized separately from cancelled output")
			}
		})
	}
}

func TestStagingPartialConflictIndexesSuccessfulPartAndContinuesDiscovery(t *testing.T) {
	s, _, files, source, plans := stagingFixture(t)
	entry := files["42"]
	entry.ParentID = "30" // The user moved this part out of the staging root.
	files["42"] = entry
	remaining, err := s.resumeStagingPlans(t.Context(), stagingCheckpoint{Source: source, Plans: plans})
	if !domain.IsKind(err, domain.KindConflict) || len(remaining.Plans) != 0 {
		t.Fatalf("partial conflict = %+v, %v", remaining, err)
	}
	indexed := s.database.File.Query().AllX(t.Context())
	if len(indexed) != 1 || indexed[0].FileID != "41" || indexed[0].Name != "ABP-001-cd1.mp4" || files["42"].ParentID != "30" {
		t.Fatalf("partial success lost or renumbered: %+v", indexed)
	}
	if checkpoint, found, err := database.LoadSetting[stagingCheckpoint](t.Context(), s.database, stagingCheckpointKey("100")); err != nil || !found || len(checkpoint.Plans) != 0 || len(checkpoint.Rejected["ABP-001"]) != 1 {
		t.Fatalf("conflict checkpoint = %+v found=%t err=%v", checkpoint, found, err)
	}
	// Restore the old conflicting checkpoint to exercise recovery and discovery
	// in the same scheduler pass.
	if err := database.SaveSetting(t.Context(), s.database, stagingCheckpointKey("100"), stagingCheckpoint{Source: source, Plans: plans}); err != nil {
		t.Fatal(err)
	}
	files["60"] = pan.File{ID: "60", ParentID: "10", Name: "ABP-002.mp4", Size: domain.MinVideoSize, Complete: true}
	if err := s.OrganizeStaging(t.Context()); !domain.IsKind(err, domain.KindConflict) {
		t.Fatalf("permanent error was swallowed: %v", err)
	}
	if s.database.File.Query().CountX(t.Context()) != 2 || files["60"].Name != "ABP-002.mp4" || files["60"].ParentID == "10" {
		t.Fatal("permanent conflict blocked another movie")
	}
	// Organizing enqueues scrape tasks for each newly indexed movie (ABP-001, ABP-002)
	// without scheduling any extra scan task beyond the fixture's original scan.
	if got := s.database.Task.Query().CountX(t.Context()); got != 3 {
		t.Fatalf("unexpected task count after organizing: got %d, want 3 (1 fixture scan + 2 movie scrapes)", got)
	}
}

func TestStagingPermanentNameConflictIsNotRenumberedOnNextPass(t *testing.T) {
	s, _, files, _, _ := stagingFixture(t)
	files["50"] = pan.File{ID: "50", ParentID: "20", Name: "ABP", IsDirectory: true}
	files["51"] = pan.File{ID: "51", ParentID: "50", Name: "ABP-001", IsDirectory: true}
	files["52"] = pan.File{ID: "52", ParentID: "51", Name: "ABP-001-cd2.mp4", Size: domain.MinVideoSize}
	if err := s.OrganizeStaging(t.Context()); !domain.IsKind(err, domain.KindConflict) {
		t.Fatalf("name conflict = %v", err)
	}
	files["60"] = pan.File{ID: "60", ParentID: "10", Name: "ABP-002.mp4", Size: domain.MinVideoSize, Complete: true}
	if err := s.OrganizeStaging(t.Context()); err != nil {
		t.Fatal(err)
	}
	if files["42"].ParentID != "10" || files["42"].Name != "ABP-001 part2.mp4" || files["41"].Name != "ABP-001-cd1.mp4" || files["52"].Name != "ABP-001-cd2.mp4" {
		t.Fatal("conflicting part was overwritten or rediscovered with a new name")
	}
	if s.database.File.Query().CountX(t.Context()) != 2 || files["60"].ParentID == "10" {
		t.Fatal("rejected part blocked unrelated arrivals")
	}
}

func TestStagingDeletedPartDoesNotLoseConfirmedPart(t *testing.T) {
	s, client, _, source, plans := stagingFixture(t)
	info := client.info
	client.info = func(ctx context.Context, token, id string) (pan.FileInfo, error) {
		if id == "42" {
			return pan.FileInfo{}, pan.ErrNotFound
		}
		return info(ctx, token, id)
	}
	checkpoint, err := s.resumeStagingPlans(t.Context(), stagingCheckpoint{Source: source, Plans: plans})
	if !errors.Is(err, pan.ErrNotFound) || len(checkpoint.Plans) != 0 || len(checkpoint.Rejected["ABP-001"]) != 1 {
		t.Fatalf("deleted part = %+v, %v", checkpoint, err)
	}
	indexed := s.database.File.Query().AllX(t.Context())
	if len(indexed) != 1 || indexed[0].FileID != "41" || indexed[0].Name != "ABP-001-cd1.mp4" {
		t.Fatalf("deleted part discarded success: %+v", indexed)
	}
}

func TestStagingRetryAndRestartKeepOriginalPartNames(t *testing.T) {
	for _, failure := range []string{"move_response", "final_rename", "index"} {
		t.Run(failure, func(t *testing.T) {
			s, client, files, source, plans := stagingFixture(t)
			injected := errors.New("injected staging failure")
			fail := true
			switch failure {
			case "move_response":
				move := client.move
				client.move = func(ctx context.Context, token, id, target string) error {
					if err := move(ctx, token, id, target); err != nil {
						return err
					}
					if id == "42" && fail {
						fail = false
						return injected
					}
					return nil
				}
			case "final_rename":
				rename := client.rename
				client.rename = func(ctx context.Context, token, id, name string) error {
					if id == "42" && name == "ABP-001-cd2.mp4" && fail {
						fail = false
						return injected
					}
					return rename(ctx, token, id, name)
				}
			case "index":
				s.database.Movie.Use(func(next ent.Mutator) ent.Mutator {
					return ent.MutateFunc(func(ctx context.Context, mutation ent.Mutation) (ent.Value, error) {
						if fail {
							return nil, injected
						}
						return next.Mutate(ctx, mutation)
					})
				})
			}
			if _, err := s.resumeStagingPlans(t.Context(), stagingCheckpoint{Source: source, Plans: plans}); !errors.Is(err, injected) {
				t.Fatalf("injected failure = %v", err)
			}
			checkpoint, found, err := database.LoadSetting[stagingCheckpoint](t.Context(), s.database, stagingCheckpointKey("100"))
			if err != nil || !found {
				t.Fatalf("retry checkpoint = %+v, %t, %v", checkpoint, found, err)
			}
			if failure != "index" && (len(checkpoint.Plans["ABP-001"]) != 1 || checkpoint.Plans["ABP-001"][0].Name != "ABP-001-cd2.mp4") {
				t.Fatalf("retry renamed or retained a completed part: %+v", checkpoint.Plans)
			}
			fail = false
			s = New(s.database, s.catalogue, s.drive, s.tasks, s.library, nil, s.submitTimeout)
			if err := s.OrganizeStaging(t.Context()); err != nil {
				t.Fatal(err)
			}
			if s.database.File.Query().CountX(t.Context()) != 2 || files["41"].Name != "ABP-001-cd1.mp4" || files["42"].Name != "ABP-001-cd2.mp4" {
				t.Fatal("restart lost or renumbered parts")
			}
		})
	}
}

func TestStagingRemountBeforeIndexPreservesCheckpoint(t *testing.T) {
	s, client, files, source, plans := stagingFixture(t)
	files["70"] = pan.File{ID: "70", ParentID: "0", Name: "New media", IsDirectory: true}
	info := client.info
	remounted := false
	client.info = func(ctx context.Context, token, id string) (pan.FileInfo, error) {
		result, err := info(ctx, token, id)
		if err == nil && id == "42" && result.Name == "ABP-001-cd2.mp4" && !remounted {
			remounted = true
			if _, err := s.drive.SelectDirectoryForAccount(ctx, "100", "70", "10"); err != nil {
				return pan.FileInfo{}, err
			}
		}
		return result, err
	}
	if _, err := s.resumeStagingPlans(t.Context(), stagingCheckpoint{Source: source, Plans: plans}); !errors.Is(err, drive.ErrSourceChanged) {
		t.Fatalf("stale index = %v", err)
	}
	if !remounted || s.database.File.Query().CountX(t.Context()) != 0 || s.database.Movie.Query().CountX(t.Context()) != 0 {
		t.Fatal("stale source published files")
	}
	if _, found, err := database.LoadSetting[stagingCheckpoint](t.Context(), s.database, stagingCheckpointKey("100")); err != nil || !found {
		t.Fatalf("stale source lost checkpoint: %t %v", found, err)
	}
	if _, err := s.drive.SelectDirectoryForAccount(t.Context(), "100", "20", "10"); err != nil {
		t.Fatal(err)
	}
	if err := s.OrganizeStaging(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s.database.File.Query().CountX(t.Context()) != 2 {
		t.Fatal("restored mount did not recover index")
	}
}

func TestStagingActiveDownloadSkipsBothRecoveryAndDiscovery(t *testing.T) {
	s, client, _, _, _ := stagingFixture(t)
	s.database.OfflineDownload.Create().SetAccountID("100").SetDirectoryID("10").SetCode("ABP-009").SetHash(offlineHashA).SetInfoHash(offlineHashA).SaveX(t.Context())
	client.list = func(context.Context, string, string, int, int) (pan.FilePage, error) {
		t.Error("active download allowed a staging cloud read")
		return pan.FilePage{}, nil
	}
	if err := s.OrganizeStaging(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s.database.File.Query().CountX(t.Context()) != 0 {
		t.Fatal("active download allowed checkpoint recovery")
	}
}

func cloudOfflineFixture(t *testing.T) (*Service, *panStub, map[string]pan.File, *int) {
	t.Helper()
	s, client := offlineAddFixture(t)
	files := map[string]pan.File{
		"10": {ID: "10", ParentID: "0", Name: "Staging", IsDirectory: true},
		"20": {ID: "20", ParentID: "0", Name: "Media", IsDirectory: true},
		"30": {ID: "30", ParentID: "10", Name: "Torrent", IsDirectory: true},
		"41": {ID: "41", ParentID: "30", Name: "video2.mp4", Size: domain.MinVideoSize, PickCode: "video-a", Complete: true},
		"42": {ID: "42", ParentID: "30", Name: "video10.mp4", Size: 2 << 30, PickCode: "video-b", Complete: true},
		"43": {ID: "43", ParentID: "30", Name: "advert.mp4", Size: 2 << 20, Complete: true},
		"44": {ID: "44", ParentID: "30", Name: "video2.srt", Size: 1024, Complete: true},
	}
	var directories func(string) []pan.Directory
	directories = func(id string) []pan.Directory {
		if id == "0" || id == "" {
			return []pan.Directory{{ID: "0"}}
		}
		entry := files[id]
		return append(directories(entry.ParentID), pan.Directory{ID: id, Name: entry.Name})
	}
	client.list = func(_ context.Context, _ string, id string, offset, limit int) (pan.FilePage, error) {
		var entries []pan.File
		for _, entry := range files {
			if entry.ParentID == id {
				entries = append(entries, entry)
			}
		}
		slices.SortFunc(entries, func(a, b pan.File) int { return strings.Compare(a.Name, b.Name) })
		end := min(offset+limit, len(entries))
		return pan.FilePage{Path: directories(id), Files: entries[min(offset, end):end], Total: len(entries), HasMore: end < len(entries)}, nil
	}
	client.info = func(_ context.Context, _ string, id string) (pan.FileInfo, error) {
		entry, ok := files[id]
		if !ok {
			return pan.FileInfo{}, errors.New("missing cloud file")
		}
		return pan.FileInfo{File: entry, Path: directories(entry.ParentID)}, nil
	}
	client.rename = func(_ context.Context, _ string, id, name string) error {
		entry := files[id]
		entry.Name = name
		files[id] = entry
		return nil
	}
	next := 1000
	client.createDirectory = func(_ context.Context, _ string, parent, name string) (pan.Directory, error) {
		next++
		id := fmt.Sprint(next)
		files[id] = pan.File{ID: id, ParentID: parent, Name: name, IsDirectory: true}
		return pan.Directory{ID: id, Name: name}, nil
	}
	moves := 0
	client.move = func(_ context.Context, _ string, id, target string) error {
		entry := files[id]
		entry.ParentID = target
		files[id] = entry
		moves++
		return nil
	}
	client.deleteFiles = func(_ context.Context, _, _ string, fileIDs ...string) error {
		var removeTree func(string)
		removeTree = func(id string) {
			delete(files, id)
			for childID, entry := range files {
				if entry.ParentID == id {
					removeTree(childID)
				}
			}
		}
		for _, id := range fileIDs {
			removeTree(id)
		}
		return nil
	}
	client.addOffline = func(_ context.Context, _, magnet, target string) (string, error) {
		if target != "10" {
			t.Fatalf("download targeted the media directory: %s", target)
		}
		return offlineHashA, nil
	}
	client.offlineTasks = func(context.Context, string, int) (pan.OfflinePage, error) { return pan.OfflinePage{PageCount: 1}, nil }
	client.readMetadata = func(context.Context, string, string, int64) ([]byte, error) {
		t.Error("cloud organizing read metadata")
		return nil, errors.New("unexpected metadata")
	}
	return s, client, files, &moves
}

func TestCompletedDownloadClearsPersistedSwitchBeforeRestartOrganizing(t *testing.T) {
	s, client, _, moves := cloudOfflineFixture(t)
	item, err := s.AddForAccount(t.Context(), "100", "ABP-001", offlineHashA)
	if err != nil {
		t.Fatal(err)
	}
	record := s.database.OfflineDownload.GetX(t.Context(), item.TaskID)
	state := recovery(record, record.Recovery.Preferences)
	state.Action, state.NextHash, state.Manual = actionSwitch, offlineHashB, true
	s.database.OfflineDownload.UpdateOneID(record.ID).SetRecovery(state).ExecX(t.Context())
	client.offlineTasks = func(context.Context, string, int) (pan.OfflinePage, error) {
		return pan.OfflinePage{PageCount: 1, Tasks: []pan.OfflineTask{{Hash: offlineHashA, Status: pan.OfflineStatusDone, FileID: "30"}}}, nil
	}
	client.addOffline = func(context.Context, string, string, string) (string, error) {
		t.Error("completed original download switched to another magnet")
		return offlineHashB, nil
	}
	s = New(s.database, s.catalogue, s.drive, s.tasks, s.library, s.metadata, s.submitTimeout)
	if err := s.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	record = s.database.OfflineDownload.GetX(t.Context(), item.TaskID)
	if record.Recovery.Action != "" || record.Recovery.RemoteStatus != pan.OfflineStatusDone || record.FileID != "30" {
		t.Fatalf("restart retained the switch checkpoint: %+v", record)
	}
	client.offlineTasks = func(context.Context, string, int) (pan.OfflinePage, error) {
		return pan.OfflinePage{PageCount: 1}, nil
	}
	if err := s.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s.database.OfflineDownload.GetX(t.Context(), item.TaskID).Status != offlinedownload.StatusDone || *moves != 3 {
		t.Fatalf("completed download did not resume cloud organizing: moves=%d", *moves)
	}
}

func TestOrganizeConflictKeepsVideosAndDoesNotBlockOtherSubmission(t *testing.T) {
	s, client, files, moves := cloudOfflineFixture(t)
	item, err := s.AddForAccount(t.Context(), "100", "ABP-001", offlineHashA)
	if err != nil {
		t.Fatal(err)
	}
	files["50"] = pan.File{ID: "50", ParentID: "20", Name: "ABP", IsDirectory: true}
	files["51"] = pan.File{ID: "51", ParentID: "50", Name: "ABP-001", IsDirectory: true}
	files["52"] = pan.File{ID: "52", ParentID: "51", Name: "ABP-001-cd2.mp4", Size: 1 << 30}
	pending := s.database.OfflineDownload.Create().SetAccountID("100").SetDirectoryID("10").SetCode("ABP-002").
		SetHash(offlineHashB).SetInfoHash(offlineHashB).SetRecovery(&download.Recovery{
		OrganizeTargetID: "20", Action: actionSubmit, CurrentHash: offlineHashB,
		Attempts: []download.Attempt{{Hash: offlineHashB}},
	}).SaveX(t.Context())
	client.offlineTasks = func(context.Context, string, int) (pan.OfflinePage, error) {
		return pan.OfflinePage{PageCount: 1, Tasks: []pan.OfflineTask{{Hash: offlineHashA, Status: pan.OfflineStatusDone, FileID: "30"}}}, nil
	}
	adds := 0
	client.addOffline = func(context.Context, string, string, string) (string, error) {
		adds++
		return offlineHashB, nil
	}
	if err := s.Sync(t.Context()); !domain.IsKind(err, domain.KindConflict) {
		t.Fatalf("conflict: %v", err)
	}
	current := s.database.OfflineDownload.GetX(t.Context(), item.TaskID)
	other := s.database.OfflineDownload.GetX(t.Context(), pending.ID)
	if current.Status != offlinedownload.StatusFailed || current.Error == nil || *moves != 0 || s.database.Movie.Query().CountX(t.Context()) != 0 {
		t.Fatalf("conflicting release was moved or left retrying: %+v moves=%d", current, *moves)
	}
	if files["41"].Name != "video2.mp4" || files["42"].Name != "video10.mp4" || files["41"].ParentID != "30" || files["42"].ParentID != "30" {
		t.Fatal("a conflict changed the new download")
	}
	if adds != 1 || other.Recovery.Action != "" || other.InfoHash != offlineHashB {
		t.Fatalf("another task's submission was blocked: %+v adds=%d", other, adds)
	}
}

func TestIndexedOrganizedVideoStopsCandidateSwitch(t *testing.T) {
	s, client, _, _ := cloudOfflineFixture(t)
	item, err := s.AddForAccount(t.Context(), "100", "ABP-001", offlineHashA)
	if err != nil {
		t.Fatal(err)
	}
	film := s.database.Movie.Create().SetCode("ABP-001").SaveX(t.Context())
	s.database.File.Create().SetFileID("already-organized").SetName("ABP-001.mp4").SetSize(1 << 30).
		SetAccountID("100").SetRootID("20").SetMovieID(film.ID).ExecX(t.Context())
	client.offlineTasks = func(context.Context, string, int) (pan.OfflinePage, error) {
		return pan.OfflinePage{PageCount: 1, Tasks: []pan.OfflineTask{{Hash: offlineHashA, Status: pan.OfflineStatusRunning, Progress: 20}}}, nil
	}
	client.removeOffline = func(context.Context, string, string) error {
		t.Error("in-library movie removed its current download")
		return nil
	}
	client.addOffline = func(context.Context, string, string, string) (string, error) {
		t.Error("in-library movie submitted a replacement")
		return offlineHashB, nil
	}
	if _, err := s.TryNext(t.Context(), item.TaskID); err != nil {
		t.Fatal(err)
	}
	if !s.database.OfflineDownload.GetX(t.Context(), item.TaskID).Recovery.Exhausted {
		t.Fatal("organized media root was not checked for admission")
	}
}

func TestLegacyTasksRemainUsableAfterSelectingTwoDirectories(t *testing.T) {
	for _, action := range []string{"cancel", "switch", "complete"} {
		t.Run(action, func(t *testing.T) {
			s, record, _, oldSource := offlineFixture(t)
			client := stubOf(t, s.drive)
			staging := domain.LibraryDirectory{ID: "20", Name: "Staging", Path: "/Staging"}
			client.list = func(_ context.Context, _ string, id string, _, _ int) (pan.FilePage, error) {
				if id == staging.ID {
					return directoryPage(staging), nil
				}
				return directoryPage(oldSource.Directory), nil
			}
			if _, err := s.drive.SelectDirectoryForAccount(t.Context(), "100", oldSource.Directory.ID, staging.ID); err != nil {
				t.Fatal(err)
			}
			activity, err := s.Activity(t.Context())
			if err != nil || len(activity.Tasks) != 1 || !activity.Tasks[0].CanCancel {
				t.Fatalf("old task lost its controls: %+v %v", activity, err)
			}
			status := pan.OfflineStatusRunning
			if action == "complete" {
				status = pan.OfflineStatusDone
			}
			client.offlineTasks = func(context.Context, string, int) (pan.OfflinePage, error) {
				return pan.OfflinePage{PageCount: 1, Tasks: []pan.OfflineTask{{Hash: record.InfoHash, Status: status, Progress: 20, FileID: "old-download"}}}, nil
			}
			removed := false
			client.removeOffline = func(context.Context, string, string) error { removed = true; return nil }
			client.addOffline = func(_ context.Context, _, _ string, directoryID string) (string, error) {
				if directoryID != oldSource.Directory.ID {
					t.Fatalf("old task switched into the new staging directory: %s", directoryID)
				}
				return offlineHashA, nil
			}
			switch action {
			case "cancel":
				result, err := s.Cancel(t.Context(), record.ID)
				if err != nil || result.Status != "cancelled" || !removed {
					t.Fatalf("old cancellation: %+v %v", result, err)
				}
			case "switch":
				result, err := s.TryNext(t.Context(), record.ID)
				if err != nil || result.Hash != offlineHashA || result.DirectoryID != oldSource.Directory.ID || !removed {
					t.Fatalf("old switch: %+v %v", result, err)
				}
			case "complete":
				if err := s.Sync(t.Context()); err != nil {
					t.Fatal(err)
				}
				current := s.database.OfflineDownload.GetX(t.Context(), record.ID)
				if current.Status != offlinedownload.StatusDone || current.ScanTaskID == 0 {
					t.Fatalf("old completion lost its targeted scan: %+v", current)
				}
			}
		})
	}
}

func TestFailedOfflineDownloadUsesCompleteOutputBeforeSwitching(t *testing.T) {
	for _, mode := range []string{"complete", "switch already queued", "already on 115", "incomplete", "missing output ID"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			s, client, files, moves := cloudOfflineFixture(t)
			remote := pan.OfflineTask{Hash: offlineHashA, Status: pan.OfflineStatusFailed, FileID: "30", DirectoryID: "10"}
			client.offlineTasks = func(context.Context, string, int) (pan.OfflinePage, error) {
				return pan.OfflinePage{PageCount: 1, Tasks: []pan.OfflineTask{remote}}, nil
			}
			if mode == "already on 115" {
				client.addOffline = func(context.Context, string, string, string) (string, error) { return "", pan.ErrOfflineExists }
			}
			item, err := s.AddForAccount(ctx, "100", "ABP-001", offlineHashA)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "switch already queued" {
				original := s.database.OfflineDownload.GetX(ctx, item.TaskID)
				state := *original.Recovery
				state.Action, state.NextHash = actionSwitch, offlineHashB
				s.database.OfflineDownload.UpdateOneID(item.TaskID).SetRecovery(&state).ExecX(ctx)
			}
			if mode == "incomplete" {
				entry := files["42"]
				entry.Complete = false
				files["42"] = entry
			}
			if mode == "missing output ID" {
				remote.FileID = ""
			}
			var removed, replaced bool
			client.removeOffline = func(context.Context, string, string) error { removed = true; return nil }
			client.addOffline = func(context.Context, string, string, string) (string, error) {
				replaced = true
				return offlineHashB, nil
			}
			if err := s.Sync(ctx); err != nil {
				t.Fatal(err)
			}
			if mode == "switch already queued" {
				saved := s.database.OfflineDownload.GetX(ctx, item.TaskID)
				if *moves != 0 || saved.FileID != "30" || saved.Recovery.Action != "" || saved.Recovery.RemoteStatus != pan.OfflineStatusDone || len(saved.Recovery.OrganizeFiles) != 3 {
					t.Fatal("completion and move plan were not saved before moving")
				}
				for _, planned := range saved.Recovery.OrganizeFiles {
					if !planned.Subtitle && planned.ParentID != "30" {
						t.Fatal("move plan lost the verified staging parent")
					}
				}
				if err := s.Sync(ctx); err != nil {
					t.Fatal(err)
				}
			}
			record := s.database.OfflineDownload.GetX(ctx, item.TaskID)
			if mode == "incomplete" || mode == "missing output ID" {
				if !removed || !replaced || currentHash(record) != offlineHashB || *moves != 0 || record.Recovery.Organized {
					t.Fatal("unconfirmed output should leave files alone and switch candidates")
				}
				return
			}
			if removed || replaced || currentHash(record) != offlineHashA || len(record.Recovery.Attempts) != 1 ||
				record.Status != offlinedownload.StatusDone || !record.Recovery.Organized || !record.Recovery.StagingCleaned || len(record.FileIds) != 2 || *moves != 3 {
				t.Fatalf("expected complete original output to be organized: status=%s moves=%d", record.Status, *moves)
			}
		})
	}
}

func TestOriginalDownloadOrganizesAndIndexesWithoutScrape(t *testing.T) {
	s, client, files, moves := cloudOfflineFixture(t)
	baseline := s.database.Task.Query().CountX(t.Context())
	item, err := s.AddForAccount(t.Context(), "100", "ABP-001", offlineHashA)
	if err != nil {
		t.Fatal(err)
	}
	client.offlineTasks = func(context.Context, string, int) (pan.OfflinePage, error) {
		return pan.OfflinePage{PageCount: 1, Tasks: []pan.OfflineTask{{Hash: offlineHashA, Status: pan.OfflineStatusDone, FileID: "30", Progress: 100}}}, nil
	}
	if err := s.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	record := s.database.OfflineDownload.GetX(t.Context(), item.TaskID)
	if record.Status != offlinedownload.StatusDone || record.ScanTaskID != 0 || !record.Recovery.Organized || len(record.FileIds) != 2 || *moves != 3 {
		t.Fatalf("cloud completion: %+v moves=%d", record, *moves)
	}
	if got := s.database.Task.Query().CountX(t.Context()) - baseline; got != 1 {
		t.Fatalf("expected organizing to queue 1 scrape/export task, got %d", got)
	}
	if s.database.Movie.Query().CountX(t.Context()) != 1 || s.database.File.Query().CountX(t.Context()) != 2 || s.database.Subtitle.Query().CountX(t.Context()) != 0 {
		t.Fatal("wrong admission records")
	}
	if files["44"].Name != "ABP-001-cd1.srt" || files["44"].ParentID != files["41"].ParentID {
		t.Fatalf("matching torrent subtitle was not organized beside video: %+v", files["44"])
	}
	if _, exists := files["30"]; exists {
		t.Fatal("emptied staging torrent folder was not cleaned up")
	}
	if _, exists := files["43"]; exists {
		t.Fatal("leftover auxiliary file inside cleaned torrent folder still exists")
	}
	source, _, _ := s.drive.Mount(t.Context(), "100")
	state, err := s.submission(t.Context(), record, &source)
	if err != nil || state.Phase != "in_library" || state.LibraryID == 0 || state.Processing {
		t.Fatalf("admission feedback: %+v %v", state, err)
	}
	for _, indexed := range s.database.File.Query().AllX(t.Context()) {
		if indexed.RootID != "20" || !strings.HasPrefix(indexed.Path, "/Media/ABP/ABP-001/") {
			t.Fatalf("wrong organized root: %+v", indexed)
		}
	}
	client.addOffline = func(context.Context, string, string, string) (string, error) {
		t.Error("an indexed copy of the same magnet was downloaded again")
		return offlineHashA, nil
	}
	repeated, err := s.AddForAccount(t.Context(), "100", "ABP-001", offlineHashA)
	if err != nil || repeated.TaskID != item.TaskID || repeated.Phase != "in_library" {
		t.Fatalf("organized magnet was not reused: %+v %v", repeated, err)
	}
}

func TestOrganizingRequiresCurrentPairAndRemoteSeparation(t *testing.T) {
	for _, legacy := range []bool{true, false} {
		t.Run(fmt.Sprintf("legacy_%t", legacy), func(t *testing.T) {
			s, _, files, moves := cloudOfflineFixture(t)
			item, err := s.AddForAccount(t.Context(), "100", "ABP-001", offlineHashA)
			if err != nil {
				t.Fatal(err)
			}
			source, _, _ := s.drive.Mount(t.Context(), "100")
			plan, err := s.drive.PlanOrganizeOffline(t.Context(), source, "30", "20", "ABP-001")
			if err != nil {
				t.Fatal(err)
			}
			record := s.database.OfflineDownload.GetX(t.Context(), item.TaskID)
			record.Recovery.RemoteStatus = pan.OfflineStatusDone
			record.Recovery.OrganizeFiles = plan
			s.database.OfflineDownload.UpdateOneID(record.ID).SetProgress(100).SetFileID("30").SetRecovery(record.Recovery).ExecX(t.Context())
			if legacy {
				s.database.PanAccount.Update().SetDirectoryID("10").SetDirectoryName("Staging").SetDirectoryPath("/Staging").ExecX(t.Context())
				if err := database.SaveSetting(t.Context(), s.database, "pan.download_directory.100", domain.LibraryDirectory{}); err != nil {
					t.Fatal(err)
				}
			} else {
				target := files["20"]
				target.ParentID = "10"
				files["20"] = target
			}
			s = New(s.database, s.catalogue, s.drive, s.tasks, s.library, s.metadata, s.submitTimeout)
			if err := s.Sync(t.Context()); !domain.IsKind(err, domain.KindInvalid) {
				t.Fatalf("invalid current pair: %v", err)
			}
			current := s.database.OfflineDownload.GetX(t.Context(), item.TaskID)
			if *moves != 0 || current.Status != offlinedownload.StatusFailed || s.database.File.Query().CountX(t.Context()) != 0 {
				t.Fatalf("changed directories moved or misindexed files: %+v moves=%d", current, *moves)
			}
		})
	}
}

func TestCloudPlanSurvivesMoveFailureAndMissingRemoteTask(t *testing.T) {
	s, client, _, moves := cloudOfflineFixture(t)
	item, err := s.AddForAccount(t.Context(), "100", "ABP-001", offlineHashA)
	if err != nil {
		t.Fatal(err)
	}
	client.offlineTasks = func(context.Context, string, int) (pan.OfflinePage, error) {
		return pan.OfflinePage{PageCount: 1, Tasks: []pan.OfflineTask{{Hash: offlineHashA, Status: pan.OfflineStatusDone, FileID: "30", Progress: 100}}}, nil
	}
	originalMove := client.move
	fail := true
	client.move = func(ctx context.Context, token, id, target string) error {
		current := s.database.OfflineDownload.GetX(t.Context(), item.TaskID)
		if len(current.Recovery.OrganizeFiles) != 3 || current.FileID != "30" || current.Progress != 100 {
			t.Error("move began before the durable file plan")
		}
		if err := originalMove(ctx, token, id, target); err != nil {
			return err
		}
		if fail {
			fail = false
			return errors.New("lost move response")
		}
		return nil
	}
	if err := s.Sync(t.Context()); err == nil {
		t.Fatal("move failure was not surfaced")
	}
	current := s.database.OfflineDownload.GetX(t.Context(), item.TaskID)
	if current.Status != offlinedownload.StatusRunning || current.Recovery.Organized || len(current.Recovery.OrganizeFiles) != 3 {
		t.Fatal("pending organization was lost")
	}
	queries := 0
	client.offlineTasks = func(context.Context, string, int) (pan.OfflinePage, error) {
		queries++
		return pan.OfflinePage{PageCount: 1}, nil
	}
	s = New(s.database, s.catalogue, s.drive, s.tasks, s.library, s.metadata, s.submitTimeout)
	if err := s.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	current = s.database.OfflineDownload.GetX(t.Context(), item.TaskID)
	if current.Status != offlinedownload.StatusDone || len(current.FileIds) != 2 || *moves != 3 || queries != 0 {
		t.Fatalf("restart: status=%s fileIDs=%d moves=%d remote queries=%d", current.Status, len(current.FileIds), *moves, queries)
	}
}

func TestCloudDownloadWithNoQualifyingVideoDoesNotEnterLibrary(t *testing.T) {
	s, client, files, _ := cloudOfflineFixture(t)
	for _, id := range []string{"41", "42"} {
		entry := files[id]
		entry.Size = 1
		files[id] = entry
	}
	item, err := s.AddForAccount(t.Context(), "100", "ABP-001", offlineHashA)
	if err != nil {
		t.Fatal(err)
	}
	client.offlineTasks = func(context.Context, string, int) (pan.OfflinePage, error) {
		return pan.OfflinePage{PageCount: 1, Tasks: []pan.OfflineTask{{Hash: offlineHashA, Status: pan.OfflineStatusDone, FileID: "30", Progress: 100}}}, nil
	}
	if err := s.Sync(t.Context()); !errors.Is(err, drive.ErrNoOrganizeVideos) {
		t.Fatalf("empty selection: %v", err)
	}
	if s.database.OfflineDownload.GetX(t.Context(), item.TaskID).Status != offlinedownload.StatusFailed || s.database.Movie.Query().CountX(t.Context()) != 0 {
		t.Fatal("an empty selection was admitted")
	}
}

func TestOrganizeStagingSkipsWhileDownloadRunning(t *testing.T) {
	service, _, db, source := libraryBaseFixture(t)
	source.DownloadDirectory = &domain.LibraryDirectory{ID: "50", Name: "Staging", Path: "/Staging"}
	if _, err := createDownload(db, ent.OfflineDownload{
		AccountID:   source.AccountID,
		DirectoryID: source.OfflineDirectory().ID,
		Code:        "ABP-001",
		Hash:        offlineHashA,
		InfoHash:    offlineHashA,
	}).SetStatus(offlinedownload.StatusRunning).Save(t.Context()); err != nil {
		t.Fatal(err)
	}

	active, err := service.hasActiveDownloads(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	if !active {
		t.Fatal("expected active download to be detected")
	}
}

func TestStagingSourcesUsesInjectedEnabledSources(t *testing.T) {
	service, _, _, _ := libraryBaseFixture(t)
	enabled := []domain.LibrarySource{{AccountID: "enabled-only", Directory: domain.LibraryDirectory{ID: "1", Name: "Media", Path: "/Media"}}}
	service.enabled = func(context.Context) ([]domain.LibrarySource, error) { return enabled, nil }

	got, err := service.stagingSources(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].AccountID != "enabled-only" {
		t.Fatalf("staging sources = %+v, want injected enabled source", got)
	}
}

func TestStagingRemountClearsStaleRejected(t *testing.T) {
	s, _, files, source, plans := stagingFixture(t)
	// Simulate a previous mount leaving a permanent rejection with no pending plans.
	stale := stagingCheckpoint{
		Source:   source,
		Rejected: map[string][]download.OrganizeFile{"ABP-001": plans["ABP-001"][:1]},
	}
	if err := database.SaveSetting(t.Context(), s.database, stagingCheckpointKey("100"), stale); err != nil {
		t.Fatal(err)
	}
	files["70"] = pan.File{ID: "70", ParentID: "0", Name: "New media", IsDirectory: true}
	files["71"] = pan.File{ID: "71", ParentID: "0", Name: "New staging", IsDirectory: true}
	files["72"] = pan.File{ID: "72", ParentID: "71", Name: "ABP-001.mp4", Size: domain.MinVideoSize, Complete: true}
	if _, err := s.drive.SelectDirectoryForAccount(t.Context(), "100", "70", "71"); err != nil {
		t.Fatal(err)
	}
	if err := s.OrganizeStaging(t.Context()); err != nil {
		t.Fatalf("remounted directory blocked by stale rejection: %v", err)
	}
	if files["72"].ParentID == "71" || files["72"].Name != "ABP-001.mp4" {
		t.Fatalf("new mount video was not organized: %+v", files["72"])
	}
	if s.database.File.Query().CountX(t.Context()) != 1 {
		t.Fatalf("expected 1 indexed file on new mount, got %d", s.database.File.Query().CountX(t.Context()))
	}
	if _, found, err := database.LoadSetting[stagingCheckpoint](t.Context(), s.database, stagingCheckpointKey("100")); err != nil || found {
		t.Fatalf("stale checkpoint retained: found=%t err=%v", found, err)
	}
}

func TestStagingSubdirectoryOrganizesAndPreservesRemainingMedia(t *testing.T) {
	s, _, files, _ := cloudOfflineFixture(t)
	// Remove default torrent folder from fixture and create:
	// 1. An external dropped folder "80" (SSIS-888) with video + ad + subtitle.
	// 2. A failed offline download folder "30" that must stay untouched.
	files["80"] = pan.File{ID: "80", ParentID: "10", Name: "SSIS-888", IsDirectory: true}
	files["81"] = pan.File{ID: "81", ParentID: "80", Name: "main.mp4", Size: domain.MinVideoSize, Complete: true}
	files["82"] = pan.File{ID: "82", ParentID: "80", Name: "ad.mp4", Size: 1024, Complete: true}
	files["83"] = pan.File{ID: "83", ParentID: "80", Name: "main.chs.srt", Size: 512, Complete: true}
	entry41 := files["41"]
	entry41.Complete = true
	entry41.Name = "ABP-999.mp4"
	files["41"] = entry41
	s.database.OfflineDownload.Create().SetAccountID("100").SetDirectoryID("10").SetCode("ABP-999").
		SetHash(offlineHashA).SetInfoHash(offlineHashA).SetStatus(offlinedownload.StatusFailed).SetFileID("30").ExecX(t.Context())

	if err := s.OrganizeStaging(t.Context()); err != nil {
		t.Fatalf("OrganizeStaging subdir failed: %v", err)
	}
	if files["82"].ParentID != "80" {
		t.Fatal("small video was discarded or moved during manual staging cleanup")
	}
	if files["81"].Name != "SSIS-888.mp4" || files["81"].ParentID == "80" || files["81"].ParentID == "10" {
		t.Fatalf("subdir video was not organized: %+v", files["81"])
	}
	if files["83"].ParentID != files["81"].ParentID || files["83"].Name != "SSIS-888.zh-CN.srt" {
		t.Fatalf("subdir subtitle was not organized beside video: %+v", files["83"])
	}
	if files["41"].ParentID != "30" {
		t.Fatal("failed offline download folder 30 was touched by periodic staging organizer")
	}
	if s.database.File.Query().CountX(t.Context()) != 1 {
		t.Fatalf("expected only 1 indexed video file, got %d", s.database.File.Query().CountX(t.Context()))
	}
}

func TestOrganizedOfflineTaskRetriesStagingCleanupOnFailure(t *testing.T) {
	s, client, files, _ := cloudOfflineFixture(t)
	// Simulate 115 reporting fta=0 on leftover ad/txt junk inside a completed offline task.
	ad := files["43"]
	ad.Complete = false
	files["43"] = ad
	files["45"] = pan.File{ID: "45", ParentID: "30", Name: "readme.url", Size: 0, Complete: false}

	baseDelete := client.deleteFiles
	failDelete := true
	client.deleteFiles = func(ctx context.Context, token, parentID string, fileIDs ...string) error {
		if failDelete {
			return errors.New("115 rate limit")
		}
		return baseDelete(ctx, token, parentID, fileIDs...)
	}

	item, err := s.AddForAccount(t.Context(), "100", "ABP-001", offlineHashA)
	if err != nil {
		t.Fatal(err)
	}
	client.offlineTasks = func(context.Context, string, int) (pan.OfflinePage, error) {
		return pan.OfflinePage{PageCount: 1, Tasks: []pan.OfflineTask{{Hash: offlineHashA, Status: pan.OfflineStatusDone, FileID: "30", Progress: 100}}}, nil
	}
	if err := s.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	record := s.database.OfflineDownload.GetX(t.Context(), item.TaskID)
	if !record.Recovery.Organized || record.Recovery.StagingCleaned {
		t.Fatalf("expected organized=true staging_cleaned=false after delete failure: %+v", record.Recovery)
	}
	if _, exists := files["30"]; !exists {
		t.Fatal("folder 30 vanished despite simulated delete failure")
	}

	// Once 115 recovers, the periodic staging pass retries cleanup even with no new videos to move.
	failDelete = false
	if err := s.OrganizeStaging(t.Context()); err != nil {
		t.Fatalf("OrganizeStaging cleanup retry failed: %v", err)
	}
	if _, exists := files["30"]; exists {
		t.Fatal("organized offline task folder 30 was not cleaned up on retry")
	}
	if _, exists := files["43"]; exists {
		t.Fatal("leftover ad file 43 still exists after retry cleanup")
	}
	if _, exists := files["45"]; exists {
		t.Fatal("leftover spam file 45 still exists after retry cleanup")
	}
	record = s.database.OfflineDownload.GetX(t.Context(), item.TaskID)
	if !record.Recovery.StagingCleaned {
		t.Fatal("StagingCleaned was not persisted after successful retry cleanup")
	}
}

func TestPeriodicStagingCleanupRetriesFailedContainerDeletion(t *testing.T) {
	s, client, files, _ := cloudOfflineFixture(t)
	delete(files, "30")
	delete(files, "41")
	delete(files, "42")
	delete(files, "43")
	delete(files, "44")
	files["80"] = pan.File{ID: "80", ParentID: "10", Name: "SSIS-900", IsDirectory: true}
	files["81"] = pan.File{ID: "81", ParentID: "80", Name: "movie.mp4", Size: domain.MinVideoSize, Complete: true}
	files["82"] = pan.File{ID: "82", ParentID: "80", Name: "spam.txt", Size: 0, Complete: false}

	baseDelete := client.deleteFiles
	failDelete := true
	client.deleteFiles = func(ctx context.Context, token, parentID string, fileIDs ...string) error {
		if failDelete {
			return errors.New("temporary 115 delete error")
		}
		return baseDelete(ctx, token, parentID, fileIDs...)
	}

	if err := s.OrganizeStaging(t.Context()); err != nil {
		t.Fatalf("initial OrganizeStaging failed: %v", err)
	}
	if _, exists := files["80"]; !exists {
		t.Fatal("folder 80 vanished despite simulated delete failure")
	}
	cp, found, err := database.LoadSetting[stagingCheckpoint](t.Context(), s.database, stagingCheckpointKey("100"))
	if err != nil || !found || len(cp.PendingCleanup) != 1 || cp.PendingCleanup[0] != "80" {
		t.Fatalf("expected pending cleanup for 80, got found=%t cp=%+v err=%v", found, cp, err)
	}

	failDelete = false
	if err := s.OrganizeStaging(t.Context()); err != nil {
		t.Fatalf("retry OrganizeStaging failed: %v", err)
	}
	if _, exists := files["80"]; exists {
		t.Fatal("pending staging folder 80 was not deleted on retry")
	}
	if _, found, err := database.LoadSetting[stagingCheckpoint](t.Context(), s.database, stagingCheckpointKey("100")); err != nil || found {
		t.Fatalf("expected checkpoint cleared after cleanup retry, got found=%t err=%v", found, err)
	}
}

func TestOrganizedDownloadEnqueuesScrape(t *testing.T) {
	s, client, _, _ := cloudOfflineFixture(t)
	s.database.StorageSource.Create().SetID("cloud-100").SetKind("115").SetName("115 All-in-one").SetEnabled(true).
		SetConfig(map[string]string{"account_id": "100"}).ExecX(t.Context())
	baseline := s.database.Task.Query().CountX(t.Context())

	item, err := s.AddForAccount(t.Context(), "100", "ABP-001", offlineHashA)
	if err != nil {
		t.Fatal(err)
	}
	client.offlineTasks = func(context.Context, string, int) (pan.OfflinePage, error) {
		return pan.OfflinePage{PageCount: 1, Tasks: []pan.OfflineTask{{Hash: offlineHashA, Status: pan.OfflineStatusDone, FileID: "30", Progress: 100}}}, nil
	}
	if err := s.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	record := s.database.OfflineDownload.GetX(t.Context(), item.TaskID)
	if !record.Recovery.Organized || !record.Recovery.StagingCleaned {
		t.Fatalf("expected organized & cleaned: %+v", record.Recovery)
	}
	if got := s.database.Task.Query().CountX(t.Context()) - baseline; got != 1 {
		t.Fatalf("expected 1 auto-enqueued scrape task after organizing, got %d", got)
	}
}

func TestOrganizedDownloadEnqueuesScrapeForAlreadyDoneMovie(t *testing.T) {
	s, client, _, _ := cloudOfflineFixture(t)
	s.database.Movie.Create().SetCode("ABP-001").SetScrapeStatus(movie.ScrapeStatusDone).ExecX(t.Context())
	baseline := s.database.Task.Query().CountX(t.Context())

	if _, err := s.AddForAccount(t.Context(), "100", "ABP-001", offlineHashA); err != nil {
		t.Fatal(err)
	}
	client.offlineTasks = func(context.Context, string, int) (pan.OfflinePage, error) {
		return pan.OfflinePage{PageCount: 1, Tasks: []pan.OfflineTask{{Hash: offlineHashA, Status: pan.OfflineStatusDone, FileID: "30", Progress: 100}}}, nil
	}
	if err := s.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := s.database.Task.Query().CountX(t.Context()) - baseline; got != 1 {
		t.Fatalf("expected 1 re-export scrape task for already-Done movie, got %d", got)
	}
}

func TestStagingRetryPreservesCompanionSubtitle(t *testing.T) {
	s, client, files, source, _ := stagingFixture(t)
	delete(files, "41")
	delete(files, "42")
	files["70"] = pan.File{ID: "70", ParentID: "10", Name: "ABP-003", IsDirectory: true, Complete: true}
	files["71"] = pan.File{ID: "71", ParentID: "70", Name: "ABP-003.mp4", Size: domain.MinVideoSize, Complete: true}
	files["72"] = pan.File{ID: "72", ParentID: "70", Name: "ABP-003.zh-CN.srt", Size: 2048, Complete: true}

	plans, err := s.drive.PlanStagingOrganize(t.Context(), source)
	if err != nil || len(plans["ABP-003"]) != 2 {
		t.Fatalf("expected video + subtitle plan, got %+v err=%v", plans, err)
	}

	origMove := client.move
	failOnce := true
	client.move = func(ctx context.Context, token, fileID, targetID string) error {
		if failOnce && fileID == "71" {
			failOnce = false
			return domain.E(domain.KindBusy, "115 rate limit", nil)
		}
		return origMove(ctx, token, fileID, targetID)
	}

	cp, err := s.resumeStagingPlans(t.Context(), stagingCheckpoint{Source: source, Plans: plans})
	if err == nil || len(cp.Plans["ABP-003"]) != 2 {
		t.Fatalf("expected both video and companion subtitle preserved for retry, got cp=%+v err=%v", cp, err)
	}

	cp, err = s.resumeStagingPlans(t.Context(), cp)
	if err != nil || len(cp.Plans) != 0 {
		t.Fatalf("retry failed: cp=%+v err=%v", cp, err)
	}
	if files["71"].ParentID == "70" || files["72"].ParentID == "70" {
		t.Fatalf("video or companion subtitle was not moved on retry: video=%+v sub=%+v", files["71"], files["72"])
	}
	if _, exists := files["70"]; exists {
		t.Fatal("staging container should have been cleaned up after retry succeeded")
	}
}

func TestOrganizeStagingAllowsKnownFileIDRunningDownloadAndCleansOldTasks(t *testing.T) {
	s, _, files, _ := cloudOfflineFixture(t)
	// Running download with a known staging folder "30" must be skipped safely
	// without blocking manual staging uploads or cleanup of already-organized tasks.
	s.database.OfflineDownload.Create().SetAccountID("100").SetDirectoryID("10").SetCode("ABP-001").
		SetHash(offlineHashA).SetInfoHash(offlineHashA).SetStatus(offlinedownload.StatusRunning).
		SetFileID("30").ExecX(t.Context())

	// An older organized task whose staging folder "90" still needs cleanup.
	files["90"] = pan.File{ID: "90", ParentID: "10", Name: "OldTorrent", IsDirectory: true}
	files["91"] = pan.File{ID: "91", ParentID: "90", Name: "spam.txt", Size: 10, Complete: true}
	oldTask := s.database.OfflineDownload.Create().SetAccountID("100").SetDirectoryID("10").SetCode("ABP-000").
		SetHash(offlineHashB).SetInfoHash(offlineHashB).SetStatus(offlinedownload.StatusDone).
		SetFileID("90").SetRecovery(&download.Recovery{OrganizeTargetID: "20", Organized: true}).SaveX(t.Context())

	source, _, err := s.drive.Mount(t.Context(), "100")
	if err != nil {
		t.Fatal(err)
	}
	reservedBefore, err := s.reservedStagingDirIDs(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	if !reservedBefore["90"] || !reservedBefore["30"] {
		t.Fatalf("expected uncleaned organized folder 90 and running folder 30 to be reserved, got %+v", reservedBefore)
	}

	// Manually dropped staging video unrelated to "30".
	files["80"] = pan.File{ID: "80", ParentID: "10", Name: "SSIS-888", IsDirectory: true}
	files["81"] = pan.File{ID: "81", ParentID: "80", Name: "movie.mp4", Size: domain.MinVideoSize, Complete: true}

	if err := s.OrganizeStaging(t.Context()); err != nil {
		t.Fatalf("OrganizeStaging failed: %v", err)
	}
	if _, exists := files["90"]; exists {
		t.Fatal("organized task staging folder 90 was not cleaned")
	}
	if got := s.database.OfflineDownload.GetX(t.Context(), oldTask.ID); !got.Recovery.StagingCleaned {
		t.Fatal("old organized task was not marked StagingCleaned")
	}
	reservedAfter, err := s.reservedStagingDirIDs(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	if reservedAfter["90"] {
		t.Fatalf("cleaned organized folder 90 should leave reserved set: %+v", reservedAfter)
	}
	if files["81"].ParentID == "80" || files["81"].ParentID == "10" {
		t.Fatalf("manual staging video was blocked by located running download: %+v", files["81"])
	}
	if files["41"].ParentID != "30" || files["42"].ParentID != "30" {
		t.Fatal("running download folder 30 was touched during staging organization")
	}
}

func TestSyncDeferredCleanupDoesNotHoldStagingLock(t *testing.T) {
	s, client, _, _ := cloudOfflineFixture(t)
	if _, err := s.AddForAccount(t.Context(), "100", "ABP-001", offlineHashA); err != nil {
		t.Fatal(err)
	}
	client.offlineTasks = func(context.Context, string, int) (pan.OfflinePage, error) {
		return pan.OfflinePage{PageCount: 1, Tasks: []pan.OfflineTask{{Hash: offlineHashA, Status: pan.OfflineStatusDone, FileID: "30", Progress: 100}}}, nil
	}
	baseDelete := client.deleteFiles
	cleanupRan := false
	client.deleteFiles = func(ctx context.Context, token, parentID string, fileIDs ...string) error {
		cleanupRan = true
		lockCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		unlock, err := s.lockStaging(lockCtx, "100")
		if err != nil {
			t.Errorf("staging lock was still held during CleanupOrganizedTask: %v", err)
		} else {
			unlock()
		}
		return baseDelete(ctx, token, parentID, fileIDs...)
	}
	if err := s.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !cleanupRan {
		t.Fatal("expected CleanupOrganizedTask to execute")
	}
}

func TestExcludeCancelledStagingCachesAndSkipsDirectBlockedCleanup(t *testing.T) {
	s, client, files, _ := cloudOfflineFixture(t)
	source, _, err := s.drive.Mount(t.Context(), "100")
	if err != nil {
		t.Fatal(err)
	}
	cancelled := []*ent.OfflineDownload{{
		AccountID:   "100",
		DirectoryID: "10",
		Code:        "ABP-001",
		FileID:      "30",
	}}
	infoCalls := 0
	baseInfo := client.info
	client.info = func(ctx context.Context, token, id string) (pan.FileInfo, error) {
		infoCalls++
		return baseInfo(ctx, token, id)
	}
	// When the only pending cleanup ID is directly in blocked, no remote Info call is needed.
	cleanup := []string{"30"}
	changed, err := s.excludeCancelledStaging(t.Context(), source, cancelled, nil, &cleanup)
	if err != nil || !changed || len(cleanup) != 0 {
		t.Fatalf("direct blocked cleanup = changed:%t len:%d err:%v", changed, len(cleanup), err)
	}
	if infoCalls != 0 {
		t.Fatalf("expected 0 Info calls for directly blocked cleanup, got %d", infoCalls)
	}

	// Duplicate file IDs across plans must reuse cached Info responses.
	files["95"] = pan.File{ID: "95", ParentID: "10", Name: "ABP-009.mp4", Size: domain.MinVideoSize, Complete: true}
	plans := map[string][]download.OrganizeFile{
		"ABP-009": {
			{ID: "95", Name: "ABP-009-cd1.mp4", ParentID: "10"},
			{ID: "95", Name: "ABP-009-cd2.mp4", ParentID: "10"},
		},
	}
	if _, err := s.excludeCancelledStaging(t.Context(), source, cancelled, plans, nil); err != nil {
		t.Fatal(err)
	}
	if infoCalls != 1 {
		t.Fatalf("expected 1 cached Info call for duplicate ID, got %d", infoCalls)
	}
}
