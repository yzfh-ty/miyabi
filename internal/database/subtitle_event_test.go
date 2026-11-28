package database

import (
	"github.com/ppxb/miyabi/internal/ent/setting"
	"testing"
)

func TestSubtitleEventFollowsLibraryTransaction(t *testing.T) {
	store, err := Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	tx, err := store.Client.Tx(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := QueueSubtitleEvent(t.Context(), tx.Client(), 12, false); err != nil {
		t.Fatal(err)
	}
	tx.Rollback()
	if store.Client.Setting.Query().Where(setting.Key("subtitle.pending.12")).ExistX(t.Context()) {
		t.Fatal("event escaped rollback")
	}
	tx, err = store.Client.Tx(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := QueueSubtitleEvent(t.Context(), tx.Client(), 12, false); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if !store.Client.Setting.Query().Where(setting.Key("subtitle.pending.12")).ExistX(t.Context()) {
		t.Fatal("committed event missing")
	}
}
