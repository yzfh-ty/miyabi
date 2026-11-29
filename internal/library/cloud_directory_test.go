package library

import (
	"context"
	"testing"

	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/pan"
	"github.com/ppxb/miyabi/internal/tasks"
)

func TestCloudDirectoriesAllowSeparateExplicitLibraryScan(t *testing.T) {
	lib, queued, payload := libraryFixture(t)
	staging := domain.LibraryDirectory{ID: "30", Name: "Staging", Path: "/Staging"}
	if err := database.SaveSetting(t.Context(), lib.database, "pan.download_directory."+payload.Source.AccountID, staging); err != nil {
		t.Fatal(err)
	}
	if err := database.SaveSetting(t.Context(), lib.database, "pan.download_only."+payload.Source.AccountID, true); err != nil {
		t.Fatal(err)
	}
	payload.Source.DownloadDirectory = &staging
	stubOf(t, lib.drive).list = func(_ context.Context, _ string, id string, _, _ int) (pan.FilePage, error) {
		if id == staging.ID {
			t.Error("explicit media scan read the staging directory")
		}
		page := directoryPage(payload.Source.Directory)
		page.Files = []pan.File{{ID: "video", ParentID: payload.Source.Directory.ID, Name: "ABP-001.mp4", Size: 1 << 30}}
		page.Total = len(page.Files)
		return page, nil
	}
	encoded, err := tasks.EncodePayload(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := lib.scanner.Run(t.Context(), tasks.Job{ID: queued.ID, Payload: encoded}); err != nil {
		t.Fatal(err)
	}
	if lib.database.Movie.Query().CountX(t.Context()) != 1 {
		t.Fatal("the independent media scan was blocked")
	}
}
