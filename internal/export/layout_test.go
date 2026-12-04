package export

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
)

func TestProjectAndNamedSourceMigration(t *testing.T) {
	ctx := t.Context()
	store, err := database.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	root := t.TempDir()
	db := store.Client
	film := db.Movie.Create().SetCode("TEST-001").SaveX(ctx)
	db.File.Create().SetFileID("100").SetSize(1).SetName("movie.mp4").SetMovie(film).ExecX(ctx)
	old := filepath.Join(root, MovieRelativeDir(film.Code))
	if err := os.MkdirAll(old, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(old, "film.strm"), STRMContent("http://local", "100", ""), 0644); err != nil {
		t.Fatal(err)
	}
	sub := db.Subtitle.Create().SetMovieID(film.ID).SetName("film.srt").SetStoragePath(filepath.Join(old, "film.srt")).SaveX(ctx)
	if err := MigrateProjectRoot(ctx, db, root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(EmbyMovieDir(root, film.Code), "film.strm")); err != nil {
		t.Fatal(err)
	}
	if got := db.Subtitle.GetX(ctx, sub.ID).StoragePath; got != filepath.Join(EmbyMovieDir(root, film.Code), "film.srt") {
		t.Fatal(got)
	}
	dir := domain.LibraryDirectory{ID: "42", Name: "自然纪录片"}
	legacy := filepath.Join(root, "已刮削", "1", dir.ID)
	if err := os.MkdirAll(legacy, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacy, "poster.jpg"), []byte("original"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := PrepareImportRoot(ctx, db, root, "1", dir); err != nil {
		t.Fatal(err)
	}
	if err := PrepareImportRoot(ctx, db, root, "2", dir); err == nil {
		t.Fatal("overlapping names accepted")
	}
	if _, err := os.Stat(filepath.Join(root, "已刮削")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("empty legacy directory remains", err)
	}
	// Simulate interruption after renaming, before updating the owner record.
	next := "剧集"
	if err := database.SaveSetting(ctx, db, "export.import-directories.v1."+root, map[string]importLocation{"1/42": {Name: next, Previous: dir.Name}}); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(root, dir.Name), filepath.Join(root, next)); err != nil {
		t.Fatal(err)
	}
	dir.Name = next
	for range 2 {
		if err := PrepareImportRoot(ctx, db, root, "1", dir); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(filepath.Join(root, next, "poster.jpg"))
	if err != nil || string(b) != "original" {
		t.Fatal("source assets lost", err)
	}
}
