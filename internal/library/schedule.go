package library

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/tasks"
)

const localScheduleKey = "library.local_scan_schedule"

type LocalScanSchedule struct {
	WatchEnabled    bool `json:"watch_enabled"`
	Enabled         bool `json:"enabled"`
	IntervalMinutes int  `json:"interval_minutes"`
}

// LocalScanScheduler only schedules enabled local sources, never cloud sources.
type LocalScanScheduler struct {
	library   *Service
	mu        sync.Mutex
	cached    *LocalScanSchedule
	wake      chan struct{}
	watchWake chan struct{}
}

func NewLocalScanScheduler(library *Service) *LocalScanScheduler {
	return &LocalScanScheduler{
		library:   library,
		wake:      make(chan struct{}, 1),
		watchWake: make(chan struct{}, 1),
	}
}

func (s *LocalScanScheduler) Config(ctx context.Context) (LocalScanSchedule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.configLocked(ctx)
}

func (s *LocalScanScheduler) configLocked(ctx context.Context) (LocalScanSchedule, error) {
	if s.cached != nil {
		return *s.cached, nil
	}
	cfg, found, err := database.LoadSetting[struct {
		LocalScanSchedule
		WatchEnabled *bool `json:"watch_enabled"`
	}](ctx, s.library.database, localScheduleKey)
	if !found && err == nil {
		cfg.LocalScanSchedule = LocalScanSchedule{Enabled: true, IntervalMinutes: 30}
	}
	if cfg.WatchEnabled == nil {
		cfg.LocalScanSchedule.WatchEnabled = true
	} else {
		cfg.LocalScanSchedule.WatchEnabled = *cfg.WatchEnabled
	}
	if err == nil {
		loaded := cfg.LocalScanSchedule
		s.cached = &loaded
	}
	return cfg.LocalScanSchedule, err
}

func (s *LocalScanScheduler) Update(ctx context.Context, cfg LocalScanSchedule) error {
	if cfg.IntervalMinutes < 1 || cfg.IntervalMinutes > 10080 {
		return domain.E(domain.KindInvalid, "扫描间隔须为 1 到 10080 分钟", nil)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := database.SaveSetting(ctx, s.library.database, localScheduleKey, cfg); err != nil {
		return err
	}
	saved := cfg
	s.cached = &saved
	select {
	case s.wake <- struct{}{}:
	default:
	}
	select {
	case s.watchWake <- struct{}{}:
	default:
	}
	return nil
}
func (s *LocalScanScheduler) scan(ctx context.Context) error {
	paused, err := tasks.LibraryPaused(ctx, s.library.database)
	if err != nil || paused {
		return err
	}
	if s.library.localSources == nil {
		return nil
	}
	targets, err := s.library.localSources(ctx)
	if err != nil {
		return err
	}
	var failures []error
	for _, target := range targets {
		if _, err := s.library.StartLocalSourceScanModeIncremental(ctx, target.Path, target.MetadataOnly); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}
func (s *LocalScanScheduler) Run(ctx context.Context, logger *slog.Logger) {
	for ctx.Err() == nil {
		cfg, err := s.Config(ctx)
		if err != nil {
			logger.ErrorContext(ctx, "load local scan schedule", "error", err)
			cfg = LocalScanSchedule{Enabled: true, IntervalMinutes: 1}
		}
		var tick <-chan time.Time
		var timer *time.Timer
		if cfg.Enabled {
			timer = time.NewTimer(time.Duration(cfg.IntervalMinutes) * time.Minute)
			tick = timer.C
		}
		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return
		case <-s.wake:
			if timer != nil {
				timer.Stop()
			}
			continue
		case <-tick:
			// Serialize the due check with settings changes, so disabling takes effect.
			s.mu.Lock()
			current, loadErr := s.configLocked(ctx)
			if loadErr == nil && current.Enabled && current == cfg {
				if err := s.scan(ctx); err != nil {
					logger.ErrorContext(ctx, "queue scheduled local scan", "error", err)
				}
			}
			s.mu.Unlock()
		}
	}
}
