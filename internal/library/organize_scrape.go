package library

import (
	"context"

	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/library/scan"
)

// EnqueueOrganizedScrapes queues non-rebuild scrape tasks for movies indexed by
// 115 dual-directory organizing, keeping offline decoupled from library/scan.
func (s *Service) EnqueueOrganizedScrapes(ctx context.Context, tx *ent.Tx, libSource domain.LibrarySource, movies []*ent.Movie) (int, error) {
	if len(movies) == 0 {
		return 0, nil
	}
	organizedSource := libSource
	organizedSource.DownloadDirectory = nil
	jobs := make([]scan.ScrapeJob, 0, len(movies))
	for _, film := range movies {
		if film == nil {
			continue
		}
		jobs = append(jobs, scan.ScrapeJob{
			MovieID:    film.ID,
			Code:       film.Code,
			ManualCode: film.ManualCode,
			Source:     organizedSource,
		})
	}
	if len(jobs) == 0 {
		return 0, nil
	}
	plan, err := scan.PlanScrapes(ctx, tx, jobs, scan.ScanScrapePolicy)
	if err != nil {
		return 0, err
	}
	if len(plan.Create) == 0 {
		return 0, nil
	}
	if err := scan.CreateScrapeTasks(ctx, tx, plan.Create); err != nil {
		return 0, err
	}
	return len(plan.Create), nil
}
