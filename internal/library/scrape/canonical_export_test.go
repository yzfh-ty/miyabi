package scrape

import (
	"reflect"
	"testing"

	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/nfo"
)

func TestCanonicalExportRetainsOriginalCastForRescan(t *testing.T) {
	ctx := t.Context()
	store, err := database.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	db := store.Client
	profile := db.ActorProfile.Create().SetMatchKey(domain.NormalizeActorName("Canonical")).SetName("Canonical").SaveX(ctx)
	film := db.Movie.Create().SetCode("ABP-001").SaveX(ctx)
	db.Actor.Create().SetProvider("javdb").SetSourceID("original").SetName("Original").SetProfileID(profile.ID).AddMovieIDs(film.ID).SaveX(ctx)
	doc := nfo.Movie{Code: film.Code, Actors: []nfo.Actor{{Provider: "javdb", ID: "original", Name: "Original"}}}
	exported, err := canonicalExportDocument(ctx, db, film.ID, doc)
	if err != nil {
		t.Fatal(err)
	}
	if len(exported.Actors) != 1 || exported.Actors[0].Name != "Canonical" || exported.Actors[0].MediaServerID == "" || doc.Actors[0].Name != "Original" {
		t.Fatalf("canonical export changed stored cast or lost identity: %+v", exported)
	}
	body, err := nfo.Encode(exported)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := nfo.Decode(body)
	if err != nil || !reflect.DeepEqual(restored.Actors, doc.Actors) {
		t.Fatalf("rescan lost original cast: %+v, %v", restored.Actors, err)
	}
}
