package drive

import (
	"time"

	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/pan"
)

const (
	// upstreamTimeout bounds shared upstream work that outlives an individual caller.
	upstreamTimeout = 45 * time.Second
)

// AccountStatus describes one cloud account and its mounted library directory.
type AccountStatus struct {
	AccountID             string                    `json:"account_id,omitempty"`
	Provider              string                    `json:"provider,omitempty"`
	Connected             bool                      `json:"connected"`
	RateLimited           bool                      `json:"rate_limited,omitempty"`
	Account               *pan.Account              `json:"account,omitempty"`
	Directory             *domain.LibraryDirectory  `json:"directory,omitempty"`
	DownloadDirectory     *domain.LibraryDirectory  `json:"download_directory,omitempty"`
	PrescrapedDirectories []domain.LibraryDirectory `json:"prescraped_directories,omitempty"`
}
