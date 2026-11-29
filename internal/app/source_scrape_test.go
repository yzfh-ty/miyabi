package app

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/ent/movie"
	"github.com/ppxb/miyabi/internal/export"
	mediaimage "github.com/ppxb/miyabi/internal/image"
	scrapePkg "github.com/ppxb/miyabi/internal/library/scrape"
	"github.com/ppxb/miyabi/internal/nfo"
	"github.com/ppxb/miyabi/internal/source"
	"github.com/ppxb/miyabi/internal/tasks"
)

func TestScrapeDoesNotPublishWithStaleSourcePolicy(t *testing.T) {
	f := newPipelineFixture(t)
	ctx := t.Context()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	media := filepath.Join(root, "ABP-123.mp4")
	if err := os.WriteFile(media, []byte("fixture video"), 0o600); err != nil {
		t.Fatal(err)
	}
	configured := []source.Source{{
		ID: "local", Kind: source.KindLocal, Name: "Local", Enabled: true,
		Config: map[string]string{"path": root, "scrape_enabled": "true"},
	}}
	if _, err := f.sources.Replace(ctx, configured); err != nil {
		t.Fatal(err)
	}
	film := f.store.Client.Movie.Create().SetCode("ABP-123").SaveX(ctx)
	f.store.Client.File.Create().SetFileID("local-fixture").SetName("ABP-123.mp4").SetSize(1).
		SetAccountID(domain.LocalAccountID).SetRootID("local").SetPath(media).SetMovieID(film.ID).ExecX(ctx)
	artwork, err := f.images.FromCover(fixtureJPEG(t, 600, 400), "single")
	if err != nil {
		t.Fatal(err)
	}
	input := scrapePkg.Payload{
		MetadataPayload: scrapePkg.MetadataPayload{
			Source:  domain.LibrarySource{AccountID: domain.LocalAccountID, Directory: domain.LibraryDirectory{ID: root}},
			MovieID: film.ID, Code: film.Code,
		},
		MetadataReady: true, Document: nfo.Movie{Code: film.Code, Title: "Fixture"},
		Artwork: &artwork, PosterVersion: mediaimage.PosterVersion,
	}
	body, err := tasks.EncodePayload(input)
	if err != nil {
		t.Fatal(err)
	}
	row := f.store.Client.Task.Create().SetType("scrape").SetPayload(body).SaveX(ctx)
	manager := export.NewManager(export.Config{EmbyDir: f.embyDir, PublicURL: "http://127.0.0.1:8080"})
	service := scrapePkg.New(f.store.Client, nil, nil, f.images, nil,
		scrapePkg.Dependencies{ExportManager: manager, ScrapePolicy: f.sources})
	checked, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	t.Cleanup(release)
	var checks atomic.Int32
	f.store.Client.Intercept(ent.InterceptFunc(func(next ent.Querier) ent.Querier {
		return ent.QuerierFunc(func(ctx context.Context, query ent.Query) (ent.Value, error) {
			value, err := next.Query(ctx, query)
			if _, ok := query.(*ent.StorageSourceQuery); ok && checks.Add(1) == 2 {
				close(checked)
				<-resume
			}
			return value, err
		})
	}))
	finished := make(chan error, 1)
	go func() { finished <- service.Scrape(ctx, tasks.Job{ID: row.ID, Payload: body}) }()
	select {
	case <-checked:
	case err := <-finished:
		t.Fatalf("scrape stopped before publication: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("scrape did not reach publication")
	}
	configured[0].Config["scrape_enabled"] = "false"
	_, saveErr := f.sources.Replace(ctx, configured)
	release()
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if saveErr != nil {
		t.Fatal(saveErr)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 || entries[0].Name() != "ABP-123.mp4" {
		t.Fatalf("disabled source wrote sidecars: %v, %v", entries, err)
	}
	if status := f.store.Client.Movie.GetX(ctx, film.ID).ScrapeStatus; status != movie.ScrapeStatusPending {
		t.Fatalf("disabled publication changed metadata status: %s", status)
	}
}
