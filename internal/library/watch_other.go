//go:build !linux

package library

import (
	"context"
	"log/slog"
)

// Native watching is currently available on Linux; scheduled discovery still works.
func (s *LocalScanScheduler) Watch(ctx context.Context, logger *slog.Logger) {
	logger.InfoContext(ctx, "native local directory watching is available on Linux; scheduled scans remain enabled")
}
