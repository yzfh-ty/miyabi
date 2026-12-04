package pan

import (
	"encoding/json"
	"fmt"
	"math"
)

type OfflineTask struct {
	CanRestart bool
	Hash       string
	Status     int
	Progress   int
	// RawProgress retains sub-percent advances for stall detection.
	RawProgress     float64
	ProgressUnknown bool
	FileID          string
	DirectoryID     string
}

// 115 offline task status codes.
const (
	OfflineStatusWaiting = 0
	OfflineStatusRunning = 1
	OfflineStatusDone    = 2
	OfflineStatusFailed  = -1
)

type offlineTaskWire struct {
	Hash        string      `json:"info_hash"`
	Status      int         `json:"status"`
	Progress    json.Number `json:"percentDone"`
	FileID      string      `json:"file_id"`
	DirectoryID string      `json:"wp_path_id"`
}

// 115 can return fractional percentages or numeric strings alongside integers.
func (wire offlineTaskWire) task() (OfflineTask, error) {
	var progress float64
	if wire.Progress != "" {
		var err error
		progress, err = wire.Progress.Float64()
		if err != nil {
			return OfflineTask{}, fmt.Errorf("decode 115 offline progress: %w", err)
		}
		if math.IsNaN(progress) || math.IsInf(progress, 0) {
			return OfflineTask{}, fmt.Errorf("115 returned non-finite offline progress")
		}
	}
	return OfflineTask{
		Hash: wire.Hash, Status: wire.Status, Progress: int(max(0, min(100, progress))),
		RawProgress:     max(0, min(100, progress)),
		ProgressUnknown: wire.Progress == "",
		FileID:          wire.FileID, DirectoryID: wire.DirectoryID,
	}, nil
}

// RemoveOffline removes one offline task while preserving its source files.
type OfflinePage struct {
	PageCount int
	Tasks     []OfflineTask
}
