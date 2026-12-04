package download

import (
	"time"

	"github.com/ppxb/miyabi/internal/magnet"
)

// Attempt records distinct candidates within one user-visible download task.
type Attempt struct {
	Hash      string    `json:"hash"`
	InfoHash  string    `json:"info_hash,omitempty"`
	OutputID  string    `json:"output_id,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	StartedAt time.Time `json:"started_at"`
}

// OrganizeFile fixes a video or accompanying subtitle's identity and final name
// before any cloud move.
type OrganizeFile struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// ParentID records the file's original parent directory when the plan was
	// created, so a staged organization can verify the file is still in its
	// expected staging folder (or already at its destination) before moving it.
	ParentID string `json:"parent_id,omitempty"`
	// ContainerID records the top-level staging subdirectory that held this file
	// (empty for files directly under the staging root) so post-move cleanup can
	// remove emptied staging folders safely.
	ContainerID string `json:"container_id,omitempty"`
	// Subtitle marks an accompanying subtitle file moved beside the movie's
	// videos without being indexed as a video row.
	Subtitle bool `json:"subtitle,omitempty"`
}

// Recovery is a durable checkpoint. A replacement is never submitted until
// removal of its predecessor has succeeded. The task ID remains unchanged.
type Recovery struct {
	// Cloud organization indexes completed files without scheduling a scrape.
	OrganizeTargetID  string             `json:"organize_target_id,omitempty"`
	OrganizeFiles     []OrganizeFile     `json:"organize_files,omitempty"`
	Organized         bool               `json:"organized,omitempty"`
	StagingCleaned    bool               `json:"staging_cleaned,omitempty"`
	OrganizeError     string             `json:"organize_error,omitempty"`
	Preferences       magnet.Preferences `json:"preferences"`
	Attempts          []Attempt          `json:"attempts"`
	RestartAttempts   int                `json:"restart_attempts,omitempty"`
	RestartAt         time.Time          `json:"restart_at,omitempty"`
	CurrentHash       string             `json:"current_hash"`
	Action            string             `json:"action,omitempty"`
	NextHash          string             `json:"next_hash,omitempty"`
	RetryAt           time.Time          `json:"retry_at,omitempty"`
	ObservedAt        time.Time          `json:"observed_at,omitempty"`
	ProgressAt        time.Time          `json:"progress_at,omitempty"`
	Progress          float64            `json:"progress"`
	RemoteStatus      int                `json:"remote_status"`
	Stalled           bool               `json:"stalled,omitempty"`
	Exhausted         bool               `json:"exhausted,omitempty"`
	Reason            string             `json:"reason,omitempty"`
	Failures          int                `json:"failures,omitempty"`
	RemovalStarted    bool               `json:"removal_started,omitempty"`
	SubmissionStarted bool               `json:"submission_started,omitempty"`
	Manual            bool               `json:"manual,omitempty"`
}
