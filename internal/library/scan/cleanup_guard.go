package scan

import (
	"context"
	"math"

	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/drive"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/ent/file"
	"github.com/ppxb/miyabi/internal/tasks"
)

type missingSamples struct {
	Scan     string
	Counts   []int
	Deferred bool
}

func (r *scanRun) checkCleanup(ctx context.Context) error {
	if r.session == nil || r.payload.Source.Provider != "" && r.payload.Source.Provider != drive.Provider115 || r.payload.TargetFile {
		r.payload.CleanupDeferred = r.payload.DirectoryRetried
		return nil
	}
	return r.withCommit(ctx, func(tx *ent.Tx) error {
		key := "scan.missing." + r.payload.Source.AccountID + "." + r.payload.Source.Directory.ID
		if r.payload.TargetID != "" {
			key += "." + r.payload.TargetID
		}
		db := tx.Client()
		samples, found, err := database.LoadSetting[missingSamples](ctx, db, key)
		if err != nil {
			return err
		}
		if found && samples.Scan == r.payload.ScanID {
			r.payload.CleanupDeferred = samples.Deferred
			return nil
		}
		scope := r.scanScope()
		missing, err := tx.File.Query().Where(scope, file.ScanIDNEQ(r.payload.ScanID)).Count(ctx)
		if err != nil {
			return err
		}
		total, err := tx.File.Query().Where(scope).Count(ctx)
		if err != nil {
			return err
		}
		samples.Scan = r.payload.ScanID
		switch {
		case r.payload.DirectoryRetried:
			samples.Counts = nil
			samples.Deferred = true
		case missing*10 <= total:
			samples.Counts = nil
			samples.Deferred = false
		default:
			samples.Counts = append(samples.Counts, missing)
			samples.Deferred = true
			if len(samples.Counts) >= 3 {
				var sum, variance float64
				for _, n := range samples.Counts {
					sum += float64(n)
				}
				mean := sum / float64(len(samples.Counts))
				for _, n := range samples.Counts {
					variance += math.Pow(float64(n)-mean, 2)
				}
				if math.Sqrt(variance/float64(len(samples.Counts)))/mean <= 0.05 {
					samples.Counts = nil
					samples.Deferred = false
				} else {
					samples.Counts = []int{missing}
				}
			}
		}
		r.payload.CleanupDeferred = samples.Deferred
		return database.SaveSetting(ctx, db, key, samples)
	})
}

func (r *scanRun) recordDirectoryRetry(ctx context.Context) error {
	if r.payload.DirectoryRetried {
		return nil
	}
	r.payload.DirectoryRetried = true
	row, err := r.scanner.db.Task.Get(ctx, r.taskID)
	if err != nil {
		return err
	}
	saved, err := tasks.DecodePayload[domain.ScanPayload](row.Payload)
	if err != nil {
		return err
	}
	saved.DirectoryRetried = true
	return SaveScanProgress(ctx, r.scanner.db.Task, r.taskID, saved)
}
