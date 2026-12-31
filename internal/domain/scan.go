package domain

// ScanPayload describes the stored JSON payload of a library scan task.
type ScanPayload struct {
	// Recursive requests a fresh traversal even for cataloged folders.
	Recursive        bool          `json:"recursive,omitempty"`
	Changes          *ScanChanges  `json:"changes,omitempty"`
	CleanupDeferred  bool          `json:"cleanup_deferred,omitempty"`
	DirectoryRetried bool          `json:"directory_retried,omitempty"`
	MovieID          int           `json:"movie_id,omitempty"`
	Rebuild          bool          `json:"rebuild,omitempty"`
	ScanID           string        `json:"scan_id,omitempty"`
	Source           LibrarySource `json:"source"`
	Scan             ScanProgress  `json:"scan"`
	TargetID         string        `json:"target_id,omitempty"`
	TargetPath       string        `json:"target_path,omitempty"`
	TargetFile       bool          `json:"target_file,omitempty"`
	OfflineTaskID    int           `json:"offline_task_id,omitempty"`
	Code             string        `json:"code,omitempty"`
	// MetadataOnly keeps local scans from auto-completing metadata from sources.
	MetadataOnly bool `json:"metadata_only,omitempty"`
	// FolderCatalog discovers movie folders from the root listing and defers
	// their file contents until playback, export, or a targeted scan.
	FolderCatalog bool `json:"folder_catalog,omitempty"`
	// Incremental skips directories that already have indexed files and limits
	// metadata work to still-pending movies.
	Incremental bool `json:"incremental,omitempty"`
	// BulkRescrape marks the parent workflow created by the bulk failed-movie retry.
	BulkRescrape bool `json:"bulk_rescrape,omitempty"`
	// ReusedTasks links this scan to work already owned by another scan.
	ReusedTasks []int `json:"reused_tasks,omitempty"`
	// ObsoleteCodes survives chunk commits until reassigned exports are cleaned.
	ObsoleteCodes []string `json:"obsolete_codes,omitempty"`
	// ObsoleteSubtitles names exported subtitle files owned by obsolete movies,
	// keyed by movie code, until their exports are cleaned.
	ObsoleteSubtitles map[string][]string `json:"obsolete_subtitles,omitempty"`
	// RemovedCodes names movies deleted by reconciliation whose Emby exports
	// still need removal. It is saved with the removal transaction and cleared
	// only after the cleanup succeeds, so a failed removal is retried.
	RemovedCodes []string `json:"removed_codes,omitempty"`
	// RemovedSubtitles names exported subtitle files owned by removed movies,
	// saved with RemovedCodes so a failed cleanup can be retried.
	RemovedSubtitles map[string][]string `json:"removed_subtitles,omitempty"`
	// ExportedCodes names exports reconciliation rewrote. It survives a failed
	// commit, whose retry finds the files complete, until Emby is notified.
	ExportedCodes []string `json:"exported_codes,omitempty"`
}

// ScanChanges is a mount-local event batch. An empty batch never means a full scan.
type ScanChanges struct {
	Folders        map[string]ChangedFolder `json:"folders,omitempty"`
	Removed        map[string]string        `json:"removed,omitempty"`
	RemovedDirs    map[string]string        `json:"removed_dirs,omitempty"`
	RemovedExports map[string]string        `json:"removed_exports,omitempty"`
}

// A directory event includes the subtree. A file event only needs siblings
// in this directory for part detection, sidecars and filename collisions.
type ChangedFolder struct {
	Tree  bool            `json:"tree,omitempty"`
	Files map[string]bool `json:"files,omitempty"`
}

func (c *ScanChanges) AddFolder(id string, tree bool, fileID string) {
	if c.Folders == nil {
		c.Folders = make(map[string]ChangedFolder)
	}
	folder := c.Folders[id]
	folder.Tree = folder.Tree || tree
	if fileID != "" {
		if folder.Files == nil {
			folder.Files = make(map[string]bool)
		}
		folder.Files[fileID] = true
	}
	c.Folders[id] = folder
}
