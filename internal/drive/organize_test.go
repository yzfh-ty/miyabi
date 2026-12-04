package drive

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/pan"
)

type organizeTestClient struct {
	*stubClient
	files    map[string]pan.File
	next     int
	moves    int
	failMove bool
}

func (c *organizeTestClient) directories(id string) []pan.Directory {
	if id == "0" || id == "" {
		return []pan.Directory{{ID: "0", Name: "根目录"}}
	}
	entry := c.files[id]
	return append(c.directories(entry.ParentID), pan.Directory{ID: id, Name: entry.Name})
}

func (c *organizeTestClient) Move(_ context.Context, _, id, target string) error {
	entry := c.files[id]
	entry.ParentID = target
	c.files[id] = entry
	c.moves++
	if c.failMove {
		c.failMove = false
		return errors.New("lost move response")
	}
	return nil
}

func (c *organizeTestClient) Rename(_ context.Context, _, id, name string) error {
	entry := c.files[id]
	for otherID, other := range c.files {
		if otherID != id && other.ParentID == entry.ParentID && strings.EqualFold(other.Name, name) {
			return errors.New("duplicate cloud name")
		}
	}
	entry.Name = name
	c.files[id] = entry
	return nil
}

func (c *organizeTestClient) CreateDirectory(_ context.Context, _, parent, name string) (pan.Directory, error) {
	c.next++
	id := fmt.Sprint(c.next)
	c.files[id] = pan.File{ID: id, ParentID: parent, Name: name, IsDirectory: true}
	return pan.Directory{ID: id, Name: name}, nil
}

func (c *organizeTestClient) Delete(_ context.Context, _, _ string, fileIDs ...string) error {
	var removeTree func(string)
	removeTree = func(id string) {
		delete(c.files, id)
		for childID, entry := range c.files {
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

func organizeDriveFixture(t *testing.T) (*Drive, *organizeTestClient, domain.LibrarySource) {
	t.Helper()
	store, err := database.Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	c := &organizeTestClient{stubClient: &stubClient{}, next: 1000, files: map[string]pan.File{
		"10": {ID: "10", ParentID: "0", Name: "Staging", IsDirectory: true},
		"20": {ID: "20", ParentID: "0", Name: "Media", IsDirectory: true},
		"30": {ID: "30", ParentID: "10", Name: "Downloaded torrent", IsDirectory: true},
		"41": {ID: "41", ParentID: "30", Name: "part2.mkv", Size: domain.MinVideoSize, PickCode: "video-a", Complete: true},
		"42": {ID: "42", ParentID: "30", Name: "part10.mp4", Size: 2 << 30, PickCode: "video-b", Complete: true},
		"43": {ID: "43", ParentID: "30", Name: "ad.mp4", Size: domain.MinVideoSize - 1, Complete: true},
		"44": {ID: "44", ParentID: "30", Name: "part2.ass", Size: 1024, Complete: true},
	}}
	c.account = func(context.Context, string) (pan.Account, error) { return pan.Account{ID: "100"}, nil }
	c.info = func(_ context.Context, _ string, id string) (pan.FileInfo, error) {
		entry, ok := c.files[id]
		if !ok {
			return pan.FileInfo{}, errors.New("file not found")
		}
		return pan.FileInfo{File: entry, Path: c.directories(entry.ParentID)}, nil
	}
	c.list = func(_ context.Context, _ string, id string, offset, limit int) (pan.FilePage, error) {
		var files []pan.File
		for _, entry := range c.files {
			if entry.ParentID == id {
				files = append(files, entry)
			}
		}
		slices.SortFunc(files, func(a, b pan.File) int { return strings.Compare(a.Name, b.Name) })
		end := min(offset+limit, len(files))
		return pan.FilePage{Path: c.directories(id), Files: files[min(offset, end):end], Total: len(files), HasMore: end < len(files)}, nil
	}
	d, err := NewWithClient(t.Context(), store.Client, c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	saveTestCookie(t, d, "100", "fixture=mounted")
	if _, err := d.SelectDirectoryForAccount(t.Context(), "100", "20", "10"); err != nil {
		t.Fatal(err)
	}
	source, _, err := d.Mount(t.Context(), "100")
	if err != nil {
		t.Fatal(err)
	}
	return d, c, source
}

func TestCloudOrganizeFiltersNamesAndResumes(t *testing.T) {
	d, client, source := organizeDriveFixture(t)
	plan, err := d.PlanOrganizeOffline(t.Context(), source, "30", "20", "ABP-001")
	if err != nil {
		t.Fatal(err)
	}
	if len(plan) != 3 || plan[0].ID != "41" || plan[0].Name != "ABP-001-cd1.mkv" || plan[1].Name != "ABP-001-cd2.mp4" ||
		plan[2].ID != "44" || plan[2].Name != "ABP-001-cd1.ass" || !plan[2].Subtitle {
		t.Fatalf("unexpected upstream naming/filter result: %+v", plan)
	}
	client.failMove = true
	if _, err := d.OrganizeOffline(t.Context(), source, "20", "ABP-001", plan); err == nil {
		t.Fatal("lost response was ignored")
	}
	files, err := d.OrganizeOffline(t.Context(), source, "20", "ABP-001", plan)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 || client.moves != 3 {
		t.Fatalf("retry repeated a move: files=%d moves=%d", len(files), client.moves)
	}
	if client.files["43"].ParentID != "30" || client.files["43"].Name != "ad.mp4" {
		t.Fatal("auxiliary video was moved unexpectedly")
	}
	destID := files[0].ParentID
	if client.files["44"].ParentID != destID || client.files["44"].Name != "ABP-001-cd1.ass" {
		t.Fatalf("matched torrent subtitle was not organized beside video: %+v", client.files["44"])
	}
	for _, video := range files {
		path := client.directories(video.ParentID)
		if len(path) != 4 || path[1].ID != "20" || path[2].Name != "ABP" || path[3].Name != "ABP-001" {
			t.Fatalf("unexpected cloud directory: %+v", path)
		}
	}
	if _, err := d.OrganizeOffline(t.Context(), source, "20", "ABP-001", plan); err != nil || client.moves != 3 {
		t.Fatalf("completed retry: moves=%d err=%v", client.moves, err)
	}
	if err := d.CleanupStagingContainer(t.Context(), source, "30"); err != nil {
		t.Fatal(err)
	}
	if _, exists := client.files["43"]; !exists {
		t.Fatal("manual cleanup discarded a remaining small video")
	}
	if err := d.CleanupOrganizedTask(t.Context(), source, "30"); err != nil {
		t.Fatal(err)
	}
	if _, exists := client.files["30"]; exists {
		t.Fatal("known completed torrent folder was not cleaned up")
	}
	if _, exists := client.files["10"]; !exists {
		t.Fatal("staging root itself was deleted")
	}
}

func TestCloudDirectoriesPersistAndPublishMount(t *testing.T) {
	d, client, source := organizeDriveFixture(t)
	published := 0
	d.SetMountListener(func(context.Context, MountEvent) error { published++; return nil })
	if _, err := d.SelectDirectoryForAccount(t.Context(), "100", "20", "10"); err != nil {
		t.Fatal(err)
	}
	if published != 1 {
		t.Fatalf("paired mount publish count = %d, want 1", published)
	}
	status, err := d.AccountStatusFor(t.Context(), "100")
	if err != nil || status.Directory.ID != "20" || status.DownloadDirectory.ID != "10" {
		t.Fatalf("directories were not read back: %+v %v", status, err)
	}
	old, err := d.OpenSource(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	client.files["50"] = pan.File{ID: "50", ParentID: "0", Name: "New staging", IsDirectory: true}
	if _, err := d.SelectDirectoryForAccount(t.Context(), "100", "20", "50"); err != nil {
		t.Fatal(err)
	}
	if err := old.Commit(t.Context(), func(*ent.Tx) error { t.Error("stale session committed"); return nil }); !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("stale staging source: %v", err)
	}
	beforeInvalid := published
	if _, err := d.SelectDirectoryForAccount(t.Context(), "100", "20", "20"); err == nil {
		t.Fatal("equal directories were accepted")
	}
	current, _, _ := d.Mount(t.Context(), "100")
	if current.OfflineDirectory().ID != "50" {
		t.Fatal("invalid selection changed the saved directories")
	}
	for _, downloadID := range [][]string{nil, {""}} {
		if _, err := d.SelectDirectoryForAccount(t.Context(), "100", "20", downloadID...); !domain.IsKind(err, domain.KindInvalid) {
			t.Fatalf("115 mount accepted a missing download directory: %v", err)
		}
	}
	current, _, _ = d.Mount(t.Context(), "100")
	if current.OfflineDirectory().ID != "50" || published != beforeInvalid {
		t.Fatal("missing staging directory changed the mount or published an extra mount event")
	}
}

func TestCloudOrganizeDirectSingleVideoAndNestedVideos(t *testing.T) {
	for _, single := range []bool{true, false} {
		t.Run(fmt.Sprintf("single_%t", single), func(t *testing.T) {
			d, client, source := organizeDriveFixture(t)
			output := "41"
			if !single {
				output = "30"
				client.files["31"] = pan.File{ID: "31", ParentID: "30", Name: "Nested", IsDirectory: true}
				video := client.files["42"]
				video.ParentID = "31"
				client.files["42"] = video
			}
			plan, err := d.PlanOrganizeOffline(t.Context(), source, output, "20", "ABP-001")
			if err != nil {
				t.Fatal(err)
			}
			files, err := d.OrganizeOffline(t.Context(), source, "20", "ABP-001", plan)
			if err != nil {
				t.Fatal(err)
			}
			if single && (len(files) != 1 || files[0].Name != "ABP-001-cd2.mkv" || client.files["42"].ParentID != "30") {
				t.Fatalf("direct video included another download: %+v", files)
			}
			if !single && (len(files) != 2 || files[0].Name != "ABP-001-cd1.mkv" || files[1].Name != "ABP-001-cd2.mp4") {
				t.Fatalf("nested download changed upstream names: %+v", files)
			}
		})
	}
}

func TestStagingPlanSelectsCompleteVideosIncludingSubdirectoriesAndSkipsReserved(t *testing.T) {
	d, client, source := organizeDriveFixture(t)
	client.files["60"] = pan.File{ID: "60", ParentID: "10", Name: "ABP-001 part2.mp4", Size: domain.MinVideoSize, Complete: true}
	client.files["61"] = pan.File{ID: "61", ParentID: "10", Name: "ABP-001 part10.mp4", Size: domain.MinVideoSize, Complete: true}
	client.files["62"] = pan.File{ID: "62", ParentID: "10", Name: "ABP-002.mp4", Size: domain.MinVideoSize, Complete: false}
	client.files["63"] = pan.File{ID: "63", ParentID: "10", Name: "ABP-003.mp4", Size: domain.MinVideoSize - 1, Complete: true}
	client.files["64"] = pan.File{ID: "64", ParentID: "10", Name: "ABP-004.srt", Size: domain.MinVideoSize, Complete: true}
	// Folder "30" is reserved as an active/failed offline download container.
	client.files["65"] = pan.File{ID: "65", ParentID: "30", Name: "ABP-005.mp4", Size: domain.MinVideoSize, Complete: true}
	// Non-reserved external folder dropped into staging uses folder name for code fallback and carries subtitle.
	client.files["70"] = pan.File{ID: "70", ParentID: "10", Name: "SSIS-777", IsDirectory: true}
	client.files["71"] = pan.File{ID: "71", ParentID: "70", Name: "movie.mp4", Size: domain.MinVideoSize, Complete: true}
	client.files["72"] = pan.File{ID: "72", ParentID: "70", Name: "sub.zh-CN.srt", Size: 2048, Complete: true}

	plans, err := d.PlanStagingOrganize(t.Context(), source, map[string]bool{"30": true})
	if err != nil {
		t.Fatal(err)
	}
	plan := plans["ABP-001"]
	if len(plans) != 2 || len(plan) != 2 || plan[0].ID != "60" || plan[0].Name != "ABP-001-cd1.mp4" || plan[1].ID != "61" || plan[1].Name != "ABP-001-cd2.mp4" || plan[0].ParentID != "10" || plan[0].ContainerID != "" {
		t.Fatalf("unexpected staging filters or names: %+v", plans)
	}
	subPlan := plans["SSIS-777"]
	if len(subPlan) != 2 || subPlan[0].ID != "71" || subPlan[0].Name != "SSIS-777.mp4" || subPlan[0].ContainerID != "70" ||
		subPlan[1].ID != "72" || subPlan[1].Name != "SSIS-777.zh-CN.srt" || !subPlan[1].Subtitle {
		t.Fatalf("unexpected staging subdirectory plan: %+v", subPlan)
	}
	if _, skipped := plans["ABP-005"]; skipped {
		t.Fatal("reserved offline download directory was scanned by periodic organizer")
	}
	if client.moves != 0 {
		t.Fatal("planning changed cloud files")
	}
	// CleanupStagingContainer must refuse to delete a folder still containing a qualifying video
	// or an incomplete video upload, while ignoring incomplete flags on non-video junk files.
	if err := d.CleanupStagingContainer(t.Context(), source, "70"); err != nil {
		t.Fatal(err)
	}
	if _, exists := client.files["70"]; !exists {
		t.Fatal("staging folder with remaining video was deleted")
	}
	client.files["80"] = pan.File{ID: "80", ParentID: "10", Name: "PartialVideo", IsDirectory: true}
	client.files["81"] = pan.File{ID: "81", ParentID: "80", Name: "still-downloading.mp4", Size: 1024, Complete: false}
	if err := d.CleanupStagingContainer(t.Context(), source, "80"); err != nil {
		t.Fatal(err)
	}
	if _, exists := client.files["80"]; !exists {
		t.Fatal("staging folder with incomplete video was deleted")
	}
	// Non-video junk with Complete=false must not block CleanupStagingContainer.
	client.files["82"] = pan.File{ID: "82", ParentID: "10", Name: "JunkOnly", IsDirectory: true}
	client.files["83"] = pan.File{ID: "83", ParentID: "82", Name: "spam.txt", Size: 0, Complete: false}
	if err := d.CleanupStagingContainer(t.Context(), source, "82"); err != nil {
		t.Fatal(err)
	}
	if _, exists := client.files["82"]; exists {
		t.Fatal("staging folder with only non-video junk was not deleted")
	}
	for _, name := range []string{"unmatched.ass", "audio.flac", "pending.mp4.part", "link.strm"} {
		client.files["85"] = pan.File{ID: "85", ParentID: "10", Name: "Manual", IsDirectory: true}
		client.files["86"] = pan.File{ID: "86", ParentID: "85", Name: name, Size: 1024, Complete: true}
		if err := d.CleanupStagingContainer(t.Context(), source, "85"); err != nil {
			t.Fatal(err)
		}
		if _, exists := client.files["86"]; !exists {
			t.Fatalf("manual cleanup discarded %s", name)
		}
	}
	// CleanupOrganizedTask trusts that 115 finished the download and deletes leftover ad clips
	// even if Complete=false, as well as single leftover non-qualifying files.
	if err := d.CleanupOrganizedTask(t.Context(), source, "80"); err != nil {
		t.Fatal(err)
	}
	if _, exists := client.files["80"]; exists {
		t.Fatal("organized offline task folder with leftover small ad video was not deleted")
	}
	client.files["84"] = pan.File{ID: "84", ParentID: "10", Name: "leftover-ad.mp4", Size: 1024, Complete: false}
	if err := d.CleanupOrganizedTask(t.Context(), source, "84"); err != nil {
		t.Fatal(err)
	}
	if _, exists := client.files["84"]; exists {
		t.Fatal("organized offline task leftover small file was not deleted")
	}
	// CleanupOrganizedTask must still never delete a remaining qualifying video.
	if err := d.CleanupOrganizedTask(t.Context(), source, "70"); err != nil {
		t.Fatal(err)
	}
	if _, exists := client.files["70"]; !exists {
		t.Fatal("CleanupOrganizedTask deleted a folder still containing a qualifying video")
	}
}

func TestCloudOrganizeAvoidsRedundantDirectoryLists(t *testing.T) {
	d, client, source := organizeDriveFixture(t)
	plan, err := d.PlanOrganizeOffline(t.Context(), source, "30", "20", "ABP-001")
	if err != nil {
		t.Fatal(err)
	}
	listsByDir := make(map[string]int)
	baseList := client.list
	client.list = func(ctx context.Context, token, id string, offset, limit int) (pan.FilePage, error) {
		listsByDir[id]++
		return baseList(ctx, token, id, offset, limit)
	}
	files, err := d.OrganizeOffline(t.Context(), source, "20", "ABP-001", plan)
	if err != nil || len(files) != 2 {
		t.Fatalf("OrganizeOffline = %+v, %v", files, err)
	}
	destID := files[0].ParentID
	if listsByDir[destID] != 1 {
		t.Fatalf("destination %s listed %d times, want 1", destID, listsByDir[destID])
	}
	if listsByDir["30"] != 1 {
		t.Fatalf("staging folder 30 listed %d times, want 1", listsByDir["30"])
	}
}

func TestSeparatelyStagedDiscsKeepDistinctNames(t *testing.T) {
	d, client, source := organizeDriveFixture(t)
	for i, id := range []string{"41", "42"} {
		entry := client.files[id]
		entry.Name = fmt.Sprintf("ABP-001 part%d.mp4", i+1)
		client.files[id] = entry
		plan, err := d.PlanOrganizeOffline(t.Context(), source, id, "20", "ABP-001")
		if err != nil {
			t.Fatal(err)
		}
		moved, err := d.OrganizeOffline(t.Context(), source, "20", "ABP-001", plan)
		want := fmt.Sprintf("ABP-001-cd%d.mp4", i+1)
		if err != nil || len(moved) != 1 || moved[0].Name != want {
			t.Fatalf("disc %d: moved=%v err=%v", i+1, moved, err)
		}
	}
}

func TestLateBatchUsesSourceDiscNumbers(t *testing.T) {
	d, _, source := organizeDriveFixture(t)
	ctx := t.Context()
	const code = "CD-12"
	firstBatch, err := d.namedOrganizeVideos(ctx, source, code, []pan.File{{Name: "part3.mp4"}, {Name: "part2.mp4"}})
	if err != nil || firstBatch[0].Name != "CD-12-cd2.mp4" || firstBatch[1].Name != "CD-12-cd3.mp4" {
		t.Fatalf("out-of-order initial batch = %v, err=%v", firstBatch, err)
	}
	film := d.database.Movie.Create().SetCode(code).SaveX(ctx)
	d.database.File.Create().SetMovieID(film.ID).SetFileID("old").SetAccountID(source.AccountID).SetRootID(source.Directory.ID).SetName(code + ".mp4").SetSize(domain.MinVideoSize).SaveX(ctx)
	batch, err := d.namedOrganizeVideos(ctx, source, code, []pan.File{{Name: code + " part3.mp4"}, {Name: code + " part2.mp4"}})
	if err != nil || len(batch) != 2 || batch[0].Name != "CD-12-cd2.mp4" || batch[1].Name != "CD-12-cd3.mp4" {
		t.Fatalf("late batch=%v err=%v", batch, err)
	}
	mixed, err := d.namedOrganizeVideos(ctx, source, code, []pan.File{{Name: "a-part2.mp4"}, {Name: "z.mp4"}})
	if err != nil || mixed[0].Name != "CD-12-cd2.mp4" || mixed[1].Name != "CD-12-cd3.mp4" {
		t.Fatalf("mixed=%v err=%v", mixed, err)
	}
	whole, err := d.namedOrganizeVideos(ctx, source, code, []pan.File{{Name: code + ".mp4"}})
	if err != nil || whole[0].Name != code+".mp4" {
		t.Fatal("catalogue number was treated as a disc")
	}
}
