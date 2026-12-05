package export

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/ent"
)

func TestRecycleMovieExportOnlyDeletesMiyabiGeneratedFiles(t *testing.T) {
	root := t.TempDir()

	customDir := EmbyMovieDir(root, "CUSTOM-001")
	if err := os.MkdirAll(customDir, 0o755); err != nil {
		t.Fatal(err)
	}
	customFile := filepath.Join(customDir, "notes.txt")
	if err := os.WriteFile(customFile, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	removed, err := RecycleMovieExport(root, "CUSTOM-001")
	if err != nil || removed {
		t.Fatalf("custom directory removed=%v err=%v", removed, err)
	}
	if body, err := os.ReadFile(customFile); err != nil || string(body) != "keep" {
		t.Fatalf("custom file changed: %q %v", body, err)
	}

	movieDir := EmbyMovieDir(root, "ABP-123")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"ABP-123.nfo":   "<movie><miyabi_zone>censored</miyabi_zone></movie>",
		"ABP-123.strm":  STRMPlayPath + "123",
		"poster.jpg":    "poster",
		"user-note.txt": "keep",
	} {
		if err := os.WriteFile(filepath.Join(movieDir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	removed, err = RecycleMovieExport(root, "ABP-123")
	if err != nil || !removed {
		t.Fatalf("Miyabi export removed=%v err=%v", removed, err)
	}
	if _, err := os.Stat(filepath.Join(movieDir, "user-note.txt")); err != nil {
		t.Fatal("user file was deleted from a mixed export directory")
	}
	for _, name := range []string{"ABP-123.nfo", "ABP-123.strm"} {
		if _, err := os.Stat(filepath.Join(movieDir, name)); !os.IsNotExist(err) {
			t.Fatalf("generated file remains: %s", name)
		}
	}
	if _, err := os.Stat(filepath.Join(movieDir, "poster.jpg")); err != nil {
		t.Fatal("unverified image should be preserved in a mixed directory")
	}
}

func TestRecycleAccountImportsRespectsManifestAndOtherLibraries(t *testing.T) {
	ctx := t.Context()
	store, err := database.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	root := t.TempDir()
	db := store.Client
	for _, src := range []struct{ account, id, name string }{{"1", "10", "Films"}, {"1", "11", "Mixed"}, {"2", "20", "Other"}} {
		dir := domain.LibraryDirectory{ID: src.id, Name: src.name}
		if err := PrepareImportRoot(ctx, db, root, src.account, dir); err != nil {
			t.Fatal(err)
		}
		folder := filepath.Join(root, src.name, "nested")
		if err := os.MkdirAll(folder, 0755); err != nil {
			t.Fatal(err)
		}
		fname := filepath.Join(folder, "video.strm")
		if err := os.WriteFile(fname, []byte("link"), 0644); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(fname)
		if err != nil {
			t.Fatal(err)
		}
		key := "pan.import.files." + filepath.Join("已刮削", src.account, src.id) + "." + root
		if err := database.SaveSetting(ctx, db, key, map[string]map[string]int64{filepath.Join("nested", "video.strm"): {"Size": info.Size(), "Modified": info.ModTime().UnixNano()}}); err != nil {
			t.Fatal(err)
		}
	}
	note := filepath.Join(root, "Mixed", "nested", "notes.txt")
	if err := os.WriteFile(note, []byte("mine"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := ent.WithTx(ctx, db, func(tx *ent.Tx) error { return RecycleAccountImports(ctx, tx, root, "1", nil) }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "Films")); !os.IsNotExist(err) {
		t.Fatal("empty source tree was not recycled")
	}
	for _, name := range []string{note, filepath.Join(root, "Other", "nested", "video.strm")} {
		if _, err := os.Stat(name); err != nil {
			t.Fatal(err)
		}
	}
	if err := PrepareImportRoot(ctx, db, root, "1", domain.LibraryDirectory{ID: "11", Name: "Mixed"}); err != nil {
		t.Fatal("same source could not reconnect", err)
	}
}
