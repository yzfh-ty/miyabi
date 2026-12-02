//go:build linux

package library

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
)

func readWatch(t *testing.T, w *localWatch) {
	t.Helper()
	for i := 0; i < 5; i++ {
		if err := w.readEvents(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
func TestLocalWatchNewSTRMAndMovedTree(t *testing.T) {
	w, err := newLocalWatch()
	if err != nil {
		t.Fatal(err)
	}
	defer w.close()
	root := t.TempDir()
	target := domain.LocalScanTarget{Path: root}
	if err := w.reconcile([]domain.LocalScanTarget{target}); err != nil {
		t.Fatal(err)
	}
	clear(w.pending)
	// Non-media outputs must not produce scan loops.
	for _, name := range []string{"poster.jpg", "ABP-123.nfo", "ABP-123.zh-CN.srt"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	readWatch(t, w)
	if len(w.pending) != 0 {
		t.Fatal("sidecars triggered scans")
	}
	path := filepath.Join(root, "ABP-123.strm")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("http://example")
	readWatch(t, w)
	if len(w.pending) != 0 {
		t.Fatal("file scanned before close")
	}
	f.Close()
	readWatch(t, w)
	if len(w.pending) != 1 {
		t.Fatal("closed STRM not discovered")
	}
	clear(w.pending)
	staged := t.TempDir()
	os.Mkdir(filepath.Join(staged, "nested"), 0700)
	os.WriteFile(filepath.Join(staged, "nested", "IPX-456.strm"), []byte("http://example"), 0600)
	destination := filepath.Join(root, "moved")
	if err := os.Rename(staged, destination); err != nil {
		t.Fatal(err)
	}
	readWatch(t, w)
	if len(w.pending) != 1 {
		t.Fatal("moved-in tree not discovered")
	}
	watched := false
	for _, path := range w.dirs {
		if path == filepath.Join(destination, "nested") {
			watched = true
		}
	}
	if !watched {
		t.Fatal("new subtree not recursively watched")
	}
	clear(w.pending)
	if err := w.reconcile(nil); err != nil {
		t.Fatal(err)
	}
	if len(w.dirs) != 0 || len(w.pending) != 0 {
		t.Fatal("disabled watches retained")
	}
}
func TestLocalWatchDefaultsAndLegacyConfig(t *testing.T) {
	store, err := database.Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	schedule := NewLocalScanScheduler(&Service{database: store.Client})
	if err := database.SaveSetting(t.Context(), store.Client, localScheduleKey, map[string]any{"enabled": true, "interval_minutes": 17}); err != nil {
		t.Fatal(err)
	}
	cfg, err := schedule.Config(t.Context())
	if err != nil || !cfg.WatchEnabled || cfg.IntervalMinutes != 17 {
		t.Fatalf("migration: %+v %v", cfg, err)
	}
	cfg.WatchEnabled = false
	if err := schedule.Update(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	loaded, err := schedule.Config(t.Context())
	if err != nil || loaded.WatchEnabled {
		t.Fatalf("disabled: %+v %v", loaded, err)
	}
}

func TestLocalWatchRenameRepairsSubtreeAndWaitsForClose(t *testing.T) {
	w, err := newLocalWatch()
	if err != nil {
		t.Fatal(err)
	}
	defer w.close()
	root := t.TempDir()
	old := filepath.Join(root, "old")
	os.Mkdir(old, 0700)
	targets := []domain.LocalScanTarget{{Path: root}}
	w.reconcile(targets)
	clear(w.pending)
	renamed := filepath.Join(root, "renamed")
	if err := os.Rename(old, renamed); err != nil {
		t.Fatal(err)
	}
	readWatch(t, w)
	if !w.dirty {
		t.Fatal("rename did not request watch repair")
	}
	if err := w.reconcile(targets); err != nil {
		t.Fatal(err)
	}
	readWatch(t, w)
	clear(w.pending)
	path := filepath.Join(renamed, "ABP-123.strm")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("http://example")
	readWatch(t, w)
	if w.stable(root) {
		t.Fatal("open STRM considered stable")
	}
	f.Close()
	readWatch(t, w)
	if len(w.pending) != 1 {
		t.Fatal("renamed subtree no longer watches new STRMs")
	}
	w.stable(root)
	if !w.stable(root) {
		t.Fatal("closed unchanged media not stable")
	}
}

func TestLocalWatchReadersRenameAndDisableDoNotBlock(t *testing.T) {
	w, err := newLocalWatch()
	if err != nil {
		t.Fatal(err)
	}
	defer w.close()
	root := t.TempDir()
	existing := filepath.Join(root, "OLD-001.mp4")
	os.WriteFile(existing, []byte("video"), 0600)
	targets := []domain.LocalScanTarget{{Path: root}}
	w.reconcile(targets)
	clear(w.pending)
	reader, err := os.Open(existing)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	readWatch(t, w)
	w.stable(root)
	if !w.stable(root) {
		t.Fatal("existing reader blocked source")
	}
	old := filepath.Join(root, "ABP-123.strm")
	f, _ := os.Create(old)
	f.WriteString("http://example")
	readWatch(t, w)
	renamed := filepath.Join(root, "ABP-124.strm")
	os.Rename(old, renamed)
	f.Close()
	readWatch(t, w)
	w.stable(root)
	if !w.stable(root) {
		t.Fatal("renamed file retained open state")
	}
	f, _ = os.Create(filepath.Join(root, "IPX-456.strm"))
	f.WriteString("http://example")
	readWatch(t, w)
	w.reconcile(nil)
	f.Close()
	w.reconcile(targets)
	readWatch(t, w)
	w.stable(root)
	if !w.stable(root) {
		t.Fatal("disable retained open state")
	}
}

func TestLocalWatchSingleFileUsesDirtyPathsWithoutFullCheck(t *testing.T) {
	w, err := newLocalWatch()
	if err != nil {
		t.Fatal(err)
	}
	defer w.close()
	root := t.TempDir()
	targets := []domain.LocalScanTarget{{Path: root}}
	if err := w.reconcile(targets); err != nil {
		t.Fatal(err)
	}
	// Simulate completed initial scan clearing fullCheck and snapshots.
	clear(w.pending)
	clear(w.dirtyPaths)
	clear(w.fullCheck)
	clear(w.snapshots)

	path := filepath.Join(root, "SSIS-001.strm")
	if err := os.WriteFile(path, []byte("http://example/1"), 0600); err != nil {
		t.Fatal(err)
	}
	readWatch(t, w)
	if w.fullCheck[root] {
		t.Fatal("single-file write unexpectedly requested fullCheck")
	}
	if _, ok := w.dirtyPaths[root][path]; !ok {
		t.Fatalf("single-file write missing from dirtyPaths: %+v", w.dirtyPaths[root])
	}
	if w.stable(root) {
		t.Fatal("first stability check should capture initial snapshot")
	}
	if !w.stable(root) {
		t.Fatal("unchanged dirty file should be stable on second check")
	}
}
