package domain

import (
	"encoding/json"
	"slices"
)

// LocalAccountID identifies files and scan tasks in the local library.
const LocalAccountID = "local"

// LocalFileIDPrefix starts every file ID assigned by a local scan, so exported
// .strm URLs can tell local files apart from 115 file IDs.
const LocalFileIDPrefix = "local-"

// LocalScanTarget is an enabled local source directory and its metadata mode.
type LocalScanTarget struct {
	Path         string
	MetadataOnly bool
}

// LibraryDirectory describes a mounted media directory on remote storage.
type LibraryDirectory struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Path string `json:"path"`
}

// LibrarySource uniquely identifies a mounted media storage location and account.
type LibrarySource struct {
	Provider              string             `json:"provider,omitempty"`
	AccountID             string             `json:"account_id"`
	Directory             LibraryDirectory   `json:"directory"`
	DownloadDirectory     *LibraryDirectory  `json:"download_directory,omitempty"`
	PrescrapedDirectories []LibraryDirectory `json:"prescraped_directories,omitempty"`
}

// UnmarshalJSON also accepts the root stored in scan jobs created before multi-directory support.
func (s *LibrarySource) UnmarshalJSON(data []byte) error {
	type plain LibrarySource
	var wire struct {
		plain
		Legacy *LibraryDirectory `json:"prescraped_directory"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*s = LibrarySource(wire.plain)
	if s.PrescrapedDirectories == nil && wire.Legacy != nil {
		s.PrescrapedDirectories = []LibraryDirectory{*wire.Legacy}
	}
	return nil
}

func (s LibrarySource) PrescrapedRoot(id string) (LibraryDirectory, bool) {
	for _, dir := range s.PrescrapedDirectories {
		if dir.ID == id {
			return dir, true
		}
	}
	return LibraryDirectory{}, false
}

func (s LibrarySource) Equal(other LibrarySource) bool {
	return s.AccountID == other.AccountID && s.Provider == other.Provider && s.Directory == other.Directory &&
		equalDirectory(s.DownloadDirectory, other.DownloadDirectory) && slices.Equal(s.PrescrapedDirectories, other.PrescrapedDirectories)
}

func equalDirectory(a, b *LibraryDirectory) bool { return a == b || a != nil && b != nil && *a == *b }

// OfflineDirectory is the staging directory, or the legacy single mount.
func (s LibrarySource) OfflineDirectory() LibraryDirectory {
	if s.DownloadDirectory != nil {
		return *s.DownloadDirectory
	}
	return s.Directory
}

// DownloadSource describes the boundary of this account's offline downloads.
func (s LibrarySource) DownloadSource() LibrarySource {
	s.Directory = s.OfflineDirectory()
	return s
}

// ScanProgress records the state and statistics of a library scan.
type ScanProgress struct {
	Stage                 string `json:"stage"`
	CurrentPath           string `json:"current_path"`
	DirectoriesDiscovered int    `json:"directories_discovered"`
	DirectoriesScanned    int    `json:"directories_scanned"`
	FilesScanned          int    `json:"files_scanned"`
	VideoFiles            int    `json:"video_files"`
	MatchedFiles          int    `json:"matched_files"`
	UnmatchedFiles        int    `json:"unmatched_files"`
	Movies                int    `json:"movies"`
	RemovedFiles          int    `json:"removed_files"`
	RemovedMovies         int    `json:"removed_movies"`
	MetadataTotal         int    `json:"metadata_total"`
	MetadataCompleted     int    `json:"metadata_completed"`
	MetadataRetrying      int    `json:"metadata_retrying,omitempty"`
	MetadataFailed        int    `json:"metadata_failed,omitempty"`
}
