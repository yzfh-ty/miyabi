package offline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"

	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/domain/download"
	"github.com/ppxb/miyabi/internal/drive"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/ent/offlinedownload"
	"github.com/ppxb/miyabi/internal/ent/predicate"
	"github.com/ppxb/miyabi/internal/magnet"
	"github.com/ppxb/miyabi/internal/pan"
)

const (
	actionCancel   = "cancel"
	actionSwitch   = "switch"
	actionSubmit   = "submit"
	observationGap = 90 * time.Second
	// observationRefresh bounds how stale a persisted observation may be for
	// recoverSource. It stays below observationGap so unchanged syncs can skip
	// their writes without hiding a stalled task.
	observationRefresh = observationGap / 2
	maxActionFailures  = 8
)

// Recovery thresholds are internal policy, independent of user preferences.
type recoveryPolicy struct {
	zeroProgressTimeout time.Duration
	stalledTimeout      time.Duration
	completionGrace     time.Duration
	maxAttempts         int
}

func (p recoveryPolicy) timeout(progress float64) time.Duration {
	if progress == 0 {
		return p.zeroProgressTimeout
	}
	if progress >= 95 {
		return max(p.stalledTimeout, p.completionGrace)
	}
	return p.stalledTimeout
}

func recovery(record *ent.OfflineDownload, prefs magnet.Preferences) *download.Recovery {
	if record.Recovery != nil {
		state := *record.Recovery
		state.Attempts = slices.Clone(state.Attempts)
		if len(state.Attempts) == 0 {
			state.Attempts = []download.Attempt{{Hash: currentHash(record), InfoHash: record.InfoHash, StartedAt: record.CreatedAt}}
		}
		return &state
	}
	return &download.Recovery{
		Preferences: prefs,
		CurrentHash: record.Hash,
		Attempts:    []download.Attempt{{Hash: record.Hash, InfoHash: record.InfoHash, StartedAt: record.CreatedAt}},
	}
}

// Hash remains the immutable history key; CurrentHash identifies the active
// candidate. Switching to a previously used hash must not hide this task.
func currentHash(record *ent.OfflineDownload) string {
	if record.Recovery != nil && record.Recovery.CurrentHash != "" {
		return record.Recovery.CurrentHash
	}
	return record.Hash
}

func candidateHash(hash string) predicate.OfflineDownload {
	return offlinedownload.Or(offlinedownload.HashEQ(hash), offlinedownload.InfoHashEQ(hash), func(s *sql.Selector) {
		s.Where(sqljson.ValueEQ(offlinedownload.FieldRecovery, hash, sqljson.Path("current_hash")))
	})
}

func (s *Service) lockTask(ctx context.Context, id int) (func(), error) {
	return s.operations.Lock(ctx, "task", fmt.Sprint(id))
}

func (s *Service) recoverSource(ctx context.Context, source domain.LibrarySource, cfg download.Config, prefs magnet.Preferences, cache *remoteTaskCache) error {
	records, err := s.database.OfflineDownload.Query().Where(
		offlinedownload.AccountIDEQ(source.AccountID), offlinedownload.DirectoryIDIn(source.Directory.ID, source.OfflineDirectory().ID),
		offlinedownload.StatusIn(offlinedownload.StatusRunning, offlinedownload.StatusFailed)).
		Order(ent.Asc(offlinedownload.FieldID)).All(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, record := range records {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		if !taskMatchesSource(record, &source) {
			continue
		}
		state := recovery(record, prefs)
		if state.OrganizeTargetID != "" && state.Action == "" && state.RemoteStatus == pan.OfflineStatusDone {
			continue
		}
		if s.now().Before(state.RetryAt) {
			continue
		}
		if state.Action != "" {
			// Turning automation off never abandons a submission whose outcome
			// is unknown, or a cancellation explicitly requested by the user.
			if state.Action == actionSwitch && !cfg.AutoSwitch && !state.Manual {
				continue
			}
			if _, err := s.advanceWithConfig(ctx, record.ID, "", cache, &cfg, &prefs); err != nil {
				if errors.Is(err, drive.ErrSourceChanged) || errors.Is(err, pan.ErrUnauthorized) {
					return err
				}
				errs = append(errs, err)
			}
			continue
		}
		if state.Exhausted {
			continue
		}
		failed := record.Status == offlinedownload.StatusFailed && state.RemoteStatus == pan.OfflineStatusFailed
		stalled := record.Status == offlinedownload.StatusRunning && state.RemoteStatus == pan.OfflineStatusRunning &&
			!state.ProgressAt.IsZero() && s.now().Sub(state.ObservedAt) <= observationGap &&
			s.now().Sub(state.ProgressAt) >= s.policy.timeout(state.Progress)
		if !failed && !stalled {
			continue
		}
		if failed && cfg.AutoSwitch {
			if s.now().Before(state.RestartAt) {
				continue
			}
			remote, ok := cache.get(record.InfoHash)
			if ok && remote.CanRestart && remote.DirectoryID == record.DirectoryID {
				if !cache.complete {
					continue
				}
				handled, err := s.restartOriginal(ctx, source, record, prefs)
				if err != nil {
					if errors.Is(err, drive.ErrSourceChanged) || errors.Is(err, pan.ErrUnauthorized) {
						return err
					}
					errs = append(errs, err)
				}
				if handled {
					continue
				}
			}
		}
		if !cfg.AutoSwitch {
			if stalled && !state.Stalled {
				if err := s.markStalled(ctx, record.ID); err != nil {
					errs = append(errs, err)
				}
			}
			continue
		}
		if _, err := s.advanceWithConfig(ctx, record.ID, actionSwitch, cache, &cfg, &prefs); err != nil {
			if errors.Is(err, drive.ErrSourceChanged) || errors.Is(err, pan.ErrUnauthorized) {
				return err
			}
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Service) markStalled(ctx context.Context, id int) error {
	unlock, err := s.lockTask(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	record, err := s.database.OfflineDownload.Get(ctx, id)
	if err != nil {
		return err
	}
	if record.Status != offlinedownload.StatusRunning || record.Recovery == nil {
		return nil
	}
	state := recovery(record, record.Recovery.Preferences)
	if state.Action != "" || state.Stalled || state.RemoteStatus != pan.OfflineStatusRunning || s.now().Sub(state.ObservedAt) > observationGap || s.now().Sub(state.ProgressAt) < s.policy.timeout(state.Progress) {
		return nil
	}
	state.Stalled = true
	if err := s.database.OfflineDownload.UpdateOneID(id).SetRecovery(state).Exec(ctx); err != nil {
		return err
	}
	s.tasks.NotifyOfflineChanged()
	return nil
}

func (s *Service) nextCandidate(ctx context.Context, record *ent.OfflineDownload, state *download.Recovery) (string, error) {
	if len(state.Attempts) >= s.policy.maxAttempts {
		state.Reason = "已达磁力尝试上限"
		return "", nil
	}
	magnets, err := s.catalogue.CatalogueMagnetsByCode(ctx, record.Code)
	if err != nil {
		return "", err
	}
	tried := make(map[string]bool, len(state.Attempts)*2)
	for _, attempt := range state.Attempts {
		tried[strings.ToLower(attempt.Hash)] = true
		tried[strings.ToLower(attempt.InfoHash)] = true
	}
	// Do not attach a replacement to another user-initiated download.
	active, err := s.database.OfflineDownload.Query().Where(offlinedownload.AccountIDEQ(record.AccountID),
		offlinedownload.StatusEQ(offlinedownload.StatusRunning), offlinedownload.IDNEQ(record.ID)).All(ctx)
	if err != nil {
		return "", err
	}
	for _, other := range active {
		tried[strings.ToLower(other.Hash)] = true
		tried[strings.ToLower(currentHash(other))] = true
		tried[strings.ToLower(other.InfoHash)] = true
	}
	candidates := make([]domain.Magnet, 0, len(magnets))
	for _, candidate := range magnets {
		if !tried[strings.ToLower(candidate.Hash)] {
			candidates = append(candidates, candidate)
		}
	}
	best, found := magnet.NewPicker(state.Preferences).Pick(candidates)
	if !found {
		state.Reason = "暂无其他符合偏好的磁力"
		return "", nil
	}
	return strings.ToLower(best.Hash), nil
}

func terminalActionError(cause error) bool {
	return domain.IsKind(cause, domain.KindConflict) || domain.IsKind(cause, domain.KindInvalid)
}

func (s *Service) deferAction(ctx context.Context, record *ent.OfflineDownload, state *download.Recovery, cause error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	current, err := s.database.OfflineDownload.Get(ctx, record.ID)
	if err != nil {
		return errors.Join(cause, err)
	}
	if current.Recovery != nil {
		state = recovery(current, state.Preferences)
	}
	state.Failures++
	update := s.database.OfflineDownload.UpdateOneID(record.ID).SetError(domain.PublicMessage(cause))
	accountLevel := errors.Is(cause, pan.ErrUnauthorized) || errors.Is(cause, drive.ErrSourceChanged)
	shouldTerminate := state.Action != actionCancel && (terminalActionError(cause) || (!accountLevel && state.Failures >= maxActionFailures))
	if shouldTerminate {
		preserveRunning := state.Action == actionSwitch && !state.RemovalStarted && state.RemoteStatus != pan.OfflineStatusFailed
		state.Action, state.NextHash = "", ""
		state.SubmissionStarted, state.RemovalStarted = false, false
		state.RetryAt, state.Failures = time.Time{}, 0
		state.Exhausted = true
		if !preserveRunning {
			update.SetStatus(offlinedownload.StatusFailed)
		}
	} else {
		// Recovery retries are scheduled, not waited: the next poll observes
		// RetryAt, so a long upstream cooldown never occupies a worker.
		wait := time.Minute * time.Duration(1<<min(state.Failures-1, 6))
		if delay, ok := domain.RetryDelay(cause); ok {
			wait = max(wait, delay)
		}
		state.RetryAt = s.now().Add(wait)
	}
	if err := update.SetRecovery(state).Exec(ctx); err != nil {
		return err
	}
	s.tasks.NotifyOfflineChanged()
	return cause
}

func (s *Service) restartOriginal(ctx context.Context, source domain.LibrarySource, observed *ent.OfflineDownload, prefs magnet.Preferences) (bool, error) {
	unlock, err := s.lockTask(ctx, observed.ID)
	if err != nil {
		return true, err
	}
	defer unlock()
	record, err := s.database.OfflineDownload.Get(ctx, observed.ID)
	if err != nil {
		return true, err
	}
	if record.Status != offlinedownload.StatusFailed || record.InfoHash != observed.InfoHash {
		return true, nil
	}
	state := recovery(record, prefs)
	if state.Action != "" {
		return true, nil
	}
	now := s.now()
	if now.Before(state.RestartAt) {
		return true, nil
	}
	if state.RestartAttempts >= 3 {
		return false, nil
	}
	sess, err := s.drive.OpenSource(ctx, source)
	if err != nil {
		return true, err
	}
	client, ok := sess.(interface {
		RestartOffline(context.Context, string) error
	})
	if !ok {
		return false, nil
	}
	submit := !state.RestartAt.IsZero()
	prevAttempts, prevRestartAt := state.RestartAttempts, state.RestartAt
	if submit {
		state.RestartAttempts++
	}
	state.RestartAt = now.Add(24 * time.Hour)
	if err := sess.Commit(ctx, func(tx *ent.Tx) error { return tx.OfflineDownload.UpdateOneID(record.ID).SetRecovery(state).Exec(ctx) }); err != nil {
		return true, err
	}
	if submit {
		err := client.RestartOffline(ctx, record.InfoHash)
		if err == nil {
			// Transition back to Running so Sync tracks the restarted download
			// immediately instead of skipping it during the 24h RestartAt cooldown.
			state.RemoteStatus = pan.OfflineStatusWaiting
			state.ObservedAt, state.ProgressAt = now, now
			state.Stalled = false
			state.RetryAt, state.Failures = time.Time{}, 0
			commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if saveErr := sess.Commit(commitCtx, func(tx *ent.Tx) error {
				return tx.OfflineDownload.UpdateOneID(record.ID).
					SetStatus(offlinedownload.StatusRunning).
					SetRecovery(state).
					ClearError().
					Exec(commitCtx)
			}); saveErr != nil {
				slog.WarnContext(ctx, "mark restarted 115 offline task running", "task_id", record.ID, "error", saveErr)
			} else {
				s.tasks.NotifyOfflineChanged()
				s.wakeSync()
			}
			return true, nil
		}
		if domain.IsKind(err, domain.KindBusy) || errors.Is(err, pan.ErrUnauthorized) {
			// Request was explicitly rejected before restarting; restore the
			// attempt budget and retry after a short backoff instead of 24h.
			state.RestartAttempts = prevAttempts
			if errors.Is(err, pan.ErrUnauthorized) {
				state.RestartAt = prevRestartAt
			} else {
				wait := 5 * time.Minute
				if delay, ok := domain.RetryDelay(err); ok {
					wait = max(wait, delay)
				}
				state.RestartAt = now.Add(wait)
			}
			rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if rollbackErr := sess.Commit(rollbackCtx, func(tx *ent.Tx) error {
				return tx.OfflineDownload.UpdateOneID(record.ID).SetRecovery(state).Exec(rollbackCtx)
			}); rollbackErr != nil {
				slog.WarnContext(ctx, "rollback rejected 115 restart budget", "task_id", record.ID, "error", rollbackErr)
			}
		}
		return true, err
	}
	return true, nil
}
