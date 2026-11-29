package offline

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/domain/download"
	"github.com/ppxb/miyabi/internal/drive"
	"github.com/ppxb/miyabi/internal/ent/offlinedownload"
	"github.com/ppxb/miyabi/internal/pan"
)

func cloudOfflineFixture(t *testing.T) (*Service, *panStub, map[string]pan.File, *int) {
	t.Helper()
	s, client := offlineAddFixture(t)
	files := map[string]pan.File{
		"10": {ID: "10", ParentID: "0", Name: "Staging", IsDirectory: true},
		"20": {ID: "20", ParentID: "0", Name: "Media", IsDirectory: true},
		"30": {ID: "30", ParentID: "10", Name: "Torrent", IsDirectory: true},
		"41": {ID: "41", ParentID: "30", Name: "video2.mp4", Size: domain.MinVideoSize, PickCode: "video-a"},
		"42": {ID: "42", ParentID: "30", Name: "video10.mp4", Size: 2 << 30, PickCode: "video-b"},
		"43": {ID: "43", ParentID: "30", Name: "advert.mp4", Size: 2 << 20},
		"44": {ID: "44", ParentID: "30", Name: "video2.srt", Size: 1024},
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
	if s.database.OfflineDownload.GetX(t.Context(), item.TaskID).Status != offlinedownload.StatusDone || *moves != 2 {
		t.Fatal("completed download did not resume cloud organizing")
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
	if record.Status != offlinedownload.StatusDone || record.ScanTaskID != 0 || !record.Recovery.Organized || len(record.FileIds) != 2 || *moves != 2 {
		t.Fatalf("cloud completion: %+v moves=%d", record, *moves)
	}
	if s.database.Task.Query().CountX(t.Context()) != baseline {
		t.Fatal("organizing queued a scan/scrape/export")
	}
	if s.database.Movie.Query().CountX(t.Context()) != 1 || s.database.File.Query().CountX(t.Context()) != 2 || s.database.Subtitle.Query().CountX(t.Context()) != 0 {
		t.Fatal("wrong admission records")
	}
	if files["43"].Name != "advert.mp4" || files["43"].ParentID != "30" || files["44"].Name != "video2.srt" || files["44"].ParentID != "30" {
		t.Fatal("auxiliary files were touched")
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
		if len(current.Recovery.OrganizeFiles) != 2 || current.FileID != "30" || current.Progress != 100 {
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
	if current.Status != offlinedownload.StatusRunning || current.Recovery.Organized || len(current.Recovery.OrganizeFiles) != 2 {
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
	if current.Status != offlinedownload.StatusDone || len(current.FileIds) != 2 || *moves != 2 || queries != 0 {
		t.Fatalf("restart: status=%s moves=%d remote queries=%d", current.Status, *moves, queries)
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
