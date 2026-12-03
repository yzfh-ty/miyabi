package catalogue

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
)

type sessionFixture struct{ token string }

func (f *sessionFixture) SetCategorySession(v string) { f.token = v }
func (f *sessionFixture) ExchangeLogin(_ context.Context, u, p string) (string, error) {
	if p != "correct" {
		return "", errors.New("denied")
	}
	return "fixture-session", nil
}

func TestJavDBSessionPersistenceAndFailedReplacement(t *testing.T) {
	ctx := t.Context()
	store, err := database.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	makeService := func(f *sessionFixture) *Service {
		return &Service{database: store.Client, accountClient: f, tags: newResponseCache[[]domain.TagCategory](1, tagsCacheTTL), lists: newResponseCache[[]domain.Movie](1, listCacheTTL)}
	}
	f := &sessionFixture{}
	s := makeService(f)
	load := func(context.Context) ([]domain.TagCategory, time.Duration, error) {
		return []domain.TagCategory{{ID: f.token}}, 0, nil
	}
	get := func() string {
		v, e := s.tags.get(ctx, "censored", load)
		if e != nil {
			t.Fatal(e)
		}
		return v[0].ID
	}
	if get() != "" {
		t.Fatal("unexpected initial session")
	}
	if e := s.LoginJavDB(ctx, "tester", "correct"); e != nil {
		t.Fatal(e)
	}
	if get() != "fixture-session" {
		t.Fatal("stale anonymous cache")
	}
	if e := s.LoginJavDB(ctx, "other", "wrong"); e == nil || s.JavDBAccountName() != "tester" || f.token != "fixture-session" {
		t.Fatal("failed login replaced session")
	}
	restored := &sessionFixture{}
	s = makeService(restored)
	if e := s.restoreJavDBSession(ctx); e != nil || s.JavDBAccountName() != "tester" || restored.token != f.token {
		t.Fatal("session not restored")
	}
	if e := s.LogoutJavDB(ctx); e != nil || restored.token != "" {
		t.Fatal("logout failed")
	}
	if e := s.restoreJavDBSession(ctx); e != nil || s.JavDBAccountName() != "" || restored.token != "" {
		t.Fatal("logout not persisted")
	}
}
