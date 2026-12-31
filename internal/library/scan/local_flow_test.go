package scan

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/ent/file"
	"github.com/ppxb/miyabi/internal/ent/movie"
)

func TestLocalScanSkipsThumbnailSubtrees(t *testing.T) {
	scanner := localScannerFixture(t)
	ctx, root := t.Context(), t.TempDir()
	cache := filepath.Join(root, ".@__thumb", "nested")
	if err := os.MkdirAll(cache, 0700); err != nil {
		t.Fatal(err)
	}
	writeLocalFile(t, cache, "AAA-001.strm", []byte("http://localhost/preview"))
	writeLocalVideo(t, cache, "BBB-002.mp4", []byte("preview"))
	writeLocalFile(t, root, "CCC-003.strm", []byte("http://localhost/stream"))
	result, err := scanner.Scan(ctx, root)
	if err != nil || result.FilesScanned != 1 || result.MediaFiles != 1 || scanner.db.Movie.Query().OnlyX(ctx).Code != "CCC-003" {
		t.Fatalf("unexpected local import: %+v, %v", result, err)
	}
}

func TestLocalThumbnailCleanupKeepsUserState(t *testing.T) {
	scanner := localScannerFixture(t)
	ctx, root := t.Context(), t.TempDir()
	writeLocalFile(t, root, "CCC-003.strm", []byte("http://localhost/stream"))
	for _, code := range []string{"AAA-001", "BBB-002", "DDD-004"} {
		create := scanner.db.Movie.Create().SetCode(code)
		switch code {
		case "AAA-001":
			create.SetFavorite(true)
		case "BBB-002":
			create.SetManualCode(code)
		}
		film := create.SaveX(ctx)
		scanner.db.File.Create().SetAccountID(domain.LocalAccountID).SetRootID(root).
			SetFileID(code).SetMovieID(film.ID).SetName(code + ".strm").SetSize(1).
			SetPath(filepath.Join(root, ".@__thumb", code+".strm")).ExecX(ctx)
	}
	result, err := scanner.Scan(ctx, root)
	if err != nil || result.RemovedFiles != 3 || result.RemovedMovies != 1 || scanner.db.Movie.Query().Where(movie.CodeEQ("DDD-004")).ExistX(ctx) {
		t.Fatalf("unexpected thumbnail cleanup: %+v, %v", result, err)
	}
}

func TestLocalScanSkipsVideosBelowMinVideoSize(t *testing.T) {
	scanner := localScannerFixture(t)
	ctx, root := t.Context(), t.TempDir()
	writeLocalFile(t, root, "AAA-001.mp4", []byte("trailer"))
	writeLocalVideo(t, root, "BBB-002.mp4", []byte("feature"))
	writeLocalFile(t, root, "CCC-003.strm", []byte("http://localhost/stream"))

	result, err := scanner.Scan(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	if result.MediaFiles != 2 || result.MoviesAdded != 2 {
		t.Fatalf("result = %+v, want matches only for the qualifying video and strm", result)
	}
	if scanner.db.Movie.Query().Where(movie.CodeEQ("AAA-001")).ExistX(ctx) {
		t.Fatal("small trailer below MinVideoSize was imported")
	}
	if scanner.db.File.Query().Where(file.NameEQ("AAA-001.mp4")).ExistX(ctx) {
		t.Fatal("small trailer was indexed")
	}
	for _, code := range []string{"BBB-002", "CCC-003"} {
		if !scanner.db.Movie.Query().Where(movie.CodeEQ(code)).ExistX(ctx) {
			t.Fatalf("qualifying media %s was not imported", code)
		}
	}
}

func TestLocalScanObserverStopsAndReportsProgress(t *testing.T) {
	scanner := localScannerFixture(t)
	ctx, root := t.Context(), t.TempDir()
	writeLocalFile(t, root, "ABC-001.strm", []byte("http://localhost/stream"))
	stop := errors.New("stop scan")
	var last LocalScanProgress
	calls := 0
	_, err := scanner.ScanWithObserver(ctx, root, func(_ context.Context, progress LocalScanProgress) error {
		calls++
		last = progress
		if calls == 3 {
			return stop
		}
		return nil
	})
	if !errors.Is(err, stop) {
		t.Fatalf("error = %v, want observer stop", err)
	}
	if last.CurrentPath != root || last.FilesScanned != 1 || last.MediaFiles != 1 {
		t.Fatalf("last progress = %+v", last)
	}
	if scanner.db.File.Query().CountX(ctx) != 0 {
		t.Fatal("ingest ran after the observer stopped the scan")
	}
}

func TestFindMatchingArtworkSupportsJPEGAndWebP(t *testing.T) {
	dir := t.TempDir()
	poster := filepath.Join(dir, "cover.jpeg")
	fanart := filepath.Join(dir, "MOVIE-fanart.webp")
	gotPoster, gotFanart := findMatchingArtwork(dir, "MOVIE", []string{poster, fanart})
	if gotPoster != poster || gotFanart != fanart {
		t.Fatalf("artwork = %q/%q, want %q/%q", gotPoster, gotFanart, poster, fanart)
	}
	if !isImageFile("A.JPEG") || !isImageFile("a.webp") {
		t.Fatal("jpeg/webp are not recognized as image sidecars")
	}
}
