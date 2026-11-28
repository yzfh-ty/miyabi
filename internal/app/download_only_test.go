package app

import (
	"github.com/ppxb/miyabi/internal/config"
	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/tasks"
	"io"
	"log/slog"
	"testing"
)

func TestDownloadOnlyAccountDoesNotRunMediaScan(t *testing.T) {
	a, err := New(&config.Config{DataDir: t.TempDir(), Listen: "127.0.0.1:0"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	database.SaveSetting(t.Context(), a.store.Client, "pan.download_only.100", true)
	payload, _ := tasks.EncodePayload(domain.ScanPayload{Source: domain.LibrarySource{AccountID: "100", Directory: domain.LibraryDirectory{ID: "10"}}})
	if err := a.library.Scan(t.Context(), tasks.Job{ID: 999, Payload: payload}); err != nil {
		t.Fatal(err)
	}
	if a.store.Client.Movie.Query().CountX(t.Context()) != 0 {
		t.Fatal("download-only account entered media library")
	}
}
