package subtitle

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/ppxb/miyabi/internal/codeid"
	subtitlemeta "github.com/ppxb/miyabi/internal/domain/subtitle"
	"github.com/ppxb/miyabi/internal/netx"
)

// Provider searches one online subtitle source.
type Provider interface {
	Search(ctx context.Context, query string) ([]Candidate, error)
}

// Finder searches online providers and downloads their subtitles.
type Finder struct {
	providers []Provider
	client    *http.Client
	catClient *http.Client
}

type FinderOption func(*Finder)

// WithProviders replaces the default providers.
func WithProviders(providers ...Provider) FinderOption {
	return func(f *Finder) { f.providers = providers }
}

func NewFinder(proxyManager *netx.ProxyManager, opts ...FinderOption) *Finder {
	f := &Finder{
		providers: []Provider{
			NewXunleiProvider(proxyManager),
			NewSubtitleCatProvider(proxyManager),
		},
		client:    netx.NewSafeDownloadClient(proxyManager, 20*time.Second),
		catClient: newCatClient(proxyManager),
	}
	for _, opt := range opts {
		opt(f)
	}
	return f
}

// Search returns the ranked candidates for a catalogue number. Release names
// may decorate the number catalogue sites use (259LUXU-1899 for LUXU-1899),
// so relaxed forms are queried only when the exact number finds nothing.
func (f *Finder) Search(ctx context.Context, code string, uncensored bool) []Candidate {
	result, _ := f.SearchChecked(ctx, code, uncensored)
	return result
}

// SearchChecked preserves network errors so automatic checks can retry them.
func (f *Finder) SearchChecked(ctx context.Context, code string, uncensored bool) ([]Candidate, error) {
	var failures []error
	for _, query := range codeid.Candidates(code) {
		candidates, err := f.search(ctx, query)
		if ranked := Rank(candidates, code, uncensored); len(ranked) > 0 {
			return ranked, nil
		}
		if err != nil {
			failures = append(failures, err)
		}
	}
	return nil, errors.Join(failures...)
}

// search queries all providers concurrently. A failing provider must not hide
// the others' results, so its error is only logged.
func (f *Finder) search(ctx context.Context, query string) ([]Candidate, error) {
	var (
		mu         sync.Mutex
		wg         sync.WaitGroup
		candidates []Candidate
		seen       = make(map[string]bool)
		failures   []error
	)
	for _, provider := range f.providers {
		wg.Go(func() {
			results, err := provider.Search(ctx, query)
			if err != nil {
				slog.WarnContext(ctx, "subtitle provider search failed", "provider", fmt.Sprintf("%T", provider), "query", query, "error", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failures = append(failures, err)
			}
			for _, candidate := range results {
				if candidate.URL != "" && !seen[candidate.URL] {
					seen[candidate.URL] = true
					candidates = append(candidates, candidate)
				}
			}
		})
	}
	wg.Wait()
	return candidates, errors.Join(failures...)
}

// Download fetches a candidate and resolves an unknown language from its text.
func (f *Finder) Download(ctx context.Context, candidate Candidate) ([]byte, subtitlemeta.Language, error) {
	if candidate.URL == "" {
		return nil, "", fmt.Errorf("empty candidate URL")
	}
	var raw []byte
	var err error
	if trustedCatURL(candidate.URL) && f.catClient != nil {
		raw, err = downloadCat(ctx, f.catClient, candidate.URL)
	} else {
		raw, err = netx.SafeDownload(ctx, f.client, candidate.URL)
	}
	if err != nil {
		return nil, "", fmt.Errorf("download subtitle: %w", err)
	}
	body, text, err := Normalize(raw, candidate.Format)
	if err != nil {
		return nil, "", err
	}
	language := candidate.Language
	if language == subtitlemeta.LangUnknown {
		language = subtitlemeta.DetectLanguage("", text)
	}
	return body, language, nil
}
