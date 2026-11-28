package drive

import (
	"context"
	"testing"

	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/pan"
)

type moveClient struct {
	*stubClient
	moves    int
	parent   string
	conflict bool
}

func (c *moveClient) Move(_ context.Context, token, id, target string) error {
	c.moves++
	c.parent = target
	return nil
}
func TestCloudOrganizeMoveAndRetry(t *testing.T) {
	store, err := database.Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	client := &moveClient{stubClient: &stubClient{}, parent: "10"}
	client.list = func(_ context.Context, _ string, id string, offset, limit int) (pan.FilePage, error) {
		page := pan.FilePage{Path: []pan.Directory{{ID: "0"}, {ID: id}}}
		if id == "20" && client.conflict {
			page.Files = []pan.File{{ID: "other", Name: "Task"}}
		}
		return page, nil
	}
	client.info = func(_ context.Context, _ string, id string) (pan.FileInfo, error) {
		return pan.FileInfo{File: pan.File{ID: id, Name: "Task", IsDirectory: true, ParentID: client.parent}, Path: []pan.Directory{{ID: "0"}, {ID: client.parent}}}, nil
	}
	d, err := NewWithClient(t.Context(), store.Client, client)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := d.saveAccountTokens(t.Context(), "100", testTokens("test")); err != nil {
		t.Fatal(err)
	}
	source := domain.LibrarySource{AccountID: "100", Directory: domain.LibraryDirectory{ID: "10"}}
	// Set mount through the public method; file listing supplies its path.
	if _, err := d.SelectDirectoryForAccount(t.Context(), "100", "10"); err != nil {
		t.Fatal(err)
	}
	if err := d.SetDownloadOnly(t.Context(), "100", true); err != nil {
		t.Fatal(err)
	}
	client.conflict = true
	if err := d.OrganizeOffline(t.Context(), source, "task", "20"); err == nil || client.moves != 0 {
		t.Fatal("conflict moved files")
	}
	client.conflict = false
	if err := d.OrganizeOffline(t.Context(), source, "task", "20"); err != nil {
		t.Fatal(err)
	}
	if err := d.OrganizeOffline(t.Context(), source, "task", "20"); err != nil {
		t.Fatal(err)
	}
	if client.moves != 1 {
		t.Fatalf("retry duplicated move: %d", client.moves)
	}
}
