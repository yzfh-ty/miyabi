package scan

import (
	"context"
	"math/rand/v2"
	"sync/atomic"
	"time"

	"github.com/ppxb/miyabi/internal/drive"
	"github.com/ppxb/miyabi/internal/pan"
)

// Pace the scan's session so pagination and directory retries use the same
// counter, including pages fetched inside drive.DirectoryEntries.
type pacedSession struct {
	drive.Session
	run *scanRun
}

func (s pacedSession) List(ctx context.Context, dirID string, offset int) (pan.FilePage, error) {
	if err := s.run.scanner.pace(ctx); err != nil {
		return pan.FilePage{}, err
	}
	// A pause can arrive during a long cooldown.
	if err := s.run.checkpoint(ctx); err != nil {
		return pan.FilePage{}, err
	}
	return s.Session.List(ctx, dirID, offset)
}

// NewCooldownPacing returns a scan pacing function that waits a random
// duration after every N directory pages. The delay is applied only by the
// scan loop, so ordinary drive browsing and playback keep their normal latency.
func NewCooldownPacing(every int, minDelay, maxDelay time.Duration) func(context.Context) error {
	if every <= 0 {
		every = 100
	}
	if minDelay < 0 {
		minDelay = 0
	}
	if maxDelay < minDelay {
		maxDelay = minDelay
	}
	var count atomic.Int64
	return func(ctx context.Context) error {
		if count.Add(1)%int64(every) != 0 {
			return nil
		}
		delay := minDelay
		if maxDelay > minDelay {
			delay += time.Duration(rand.Int64N(int64(maxDelay - minDelay)))
		}
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		}
	}
}
