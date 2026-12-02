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
		"41": {ID: "41", ParentID: "30", Name: "part2.mkv", Size: domain.MinVideoSize, PickCode: "video-a"},
		"42": {ID: "42", ParentID: "30", Name: "part10.mp4", Size: 2 << 30, PickCode: "video-b"},
		"43": {ID: "43", ParentID: "30", Name: "ad.mp4", Size: domain.MinVideoSize - 1},
		"44": {ID: "44", ParentID: "30", Name: "part2.ass", Size: 1024},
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
	if err := d.saveAccountTokens(t.Context(), "100", testTokens("fixture")); err != nil {
		t.Fatal(err)
	}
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
	if len(plan) != 2 || plan[0].ID != "41" || plan[0].Name != "ABP-001-cd1.mkv" || plan[1].Name != "ABP-001-cd2.mp4" {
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
	if len(files) != 2 || client.moves != 2 {
		t.Fatalf("retry repeated a move: files=%d moves=%d", len(files), client.moves)
	}
	if client.files["43"].ParentID != "30" || client.files["43"].Name != "ad.mp4" || client.files["44"].ParentID != "30" || client.files["44"].Name != "part2.ass" {
		t.Fatal("auxiliary video or subtitle was touched")
	}
	for _, video := range files {
		path := client.directories(video.ParentID)
		if len(path) != 4 || path[1].ID != "20" || path[2].Name != "ABP" || path[3].Name != "ABP-001" {
			t.Fatalf("unexpected cloud directory: %+v", path)
		}
	}
	if _, err := d.OrganizeOffline(t.Context(), source, "20", "ABP-001", plan); err != nil || client.moves != 2 {
		t.Fatalf("completed retry: moves=%d err=%v", client.moves, err)
	}
}

func TestCloudDirectoriesPersistWithoutAutomaticScan(t *testing.T) {
	d, client, source := organizeDriveFixture(t)
	published := false
	d.SetMountListener(func(context.Context, MountEvent) error { published = true; return nil })
	if _, err := d.SelectDirectoryForAccount(t.Context(), "100", "20", "10"); err != nil {
		t.Fatal(err)
	}
	if published {
		t.Fatal("paired mount automatically scheduled a media scan")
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
	if current.OfflineDirectory().ID != "50" || published {
		t.Fatal("missing staging directory changed the mount or scheduled a scan")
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
			if single && (len(files) != 1 || files[0].Name != "ABP-001.mkv" || client.files["42"].ParentID != "30") {
				t.Fatalf("direct video included another download: %+v", files)
			}
			if !single && (len(files) != 2 || files[0].Name != "ABP-001-cd1.mkv" || files[1].Name != "ABP-001-cd2.mp4") {
				t.Fatalf("nested download changed upstream names: %+v", files)
			}
		})
	}
}

func TestStagingPlanSelectsOnlyCompleteTopLevelVideos(t *testing.T) {
	d, client, source := organizeDriveFixture(t)
	client.files["60"] = pan.File{ID: "60", ParentID: "10", Name: "ABP-001 part2.mp4", Size: domain.MinVideoSize, Complete: true}
	client.files["61"] = pan.File{ID: "61", ParentID: "10", Name: "ABP-001 part10.mp4", Size: domain.MinVideoSize, Complete: true}
	client.files["62"] = pan.File{ID: "62", ParentID: "10", Name: "ABP-002.mp4", Size: domain.MinVideoSize, Complete: false}
	client.files["63"] = pan.File{ID: "63", ParentID: "10", Name: "ABP-003.mp4", Size: domain.MinVideoSize - 1, Complete: true}
	client.files["64"] = pan.File{ID: "64", ParentID: "10", Name: "ABP-004.srt", Size: domain.MinVideoSize, Complete: true}
	client.files["65"] = pan.File{ID: "65", ParentID: "30", Name: "ABP-005.mp4", Size: domain.MinVideoSize, Complete: true}
	plans, err := d.PlanStagingOrganize(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	plan := plans["ABP-001"]
	if len(plans) != 1 || len(plan) != 2 || plan[0].ID != "60" || plan[0].Name != "ABP-001-cd1.mp4" || plan[1].ID != "61" || plan[1].Name != "ABP-001-cd2.mp4" || plan[0].ParentID != "10" {
		t.Fatalf("unexpected staging filters or names: %+v", plans)
	}
	if client.moves != 0 {
		t.Fatal("planning changed cloud files")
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
