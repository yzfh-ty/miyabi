package drive

import (
	"context"
	"slices"

	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/pan"
)

// Session represents controlled access to one 115 account during an operation.
type Session interface {
	Source() domain.LibrarySource
	// AuthorizationVersion changes on login, mount, or processing mode changes.
	AuthorizationVersion() uint64
	List(ctx context.Context, dirID string, offset int) (pan.FilePage, error)
	Info(ctx context.Context, fileID string) (pan.FileInfo, error)
	Read(ctx context.Context, pickCode string, limit int64) ([]byte, error)
	WithSource(ctx context.Context, fn func() error) error
	Commit(ctx context.Context, fn func(tx *ent.Tx) error) error
	CommitAccount(ctx context.Context, fn func(tx *ent.Tx) error) error

	PlayURL(ctx context.Context, pickCode, userAgent string) ([]pan.PlaySource, error)
	DownloadURL(ctx context.Context, pickCode, userAgent string) (string, error)
	AddOffline(ctx context.Context, magnet string) (string, error)
	RemoveOffline(ctx context.Context, hash string) error
	OfflineTasks(ctx context.Context, page int) (pan.OfflinePage, error)
}

// OpenSource opens a Session for the expected source using the account registry
// for every account; no account is privileged.
func (d *Drive) OpenSource(ctx context.Context, expected domain.LibrarySource) (Session, error) {
	if d.closedState() {
		return nil, context.Canceled
	}
	if expected.AccountID == "" {
		return nil, ErrSourceChanged
	}
	// Read the authorization version before the snapshot: a mount change after
	// this point bumps the version and invalidates the session, while one before
	// it is already visible in the record.
	authVersion := d.AuthorizationVersion(expected.AccountID)
	record, err := d.accountRecord(ctx, expected.AccountID)
	if err != nil {
		return nil, err
	}
	if !record.authorized() {
		return nil, pan.ErrUnauthorized
	}
	mounted, err := d.mountedSource(ctx, record.Directory)
	if err != nil {
		return nil, err
	}
	if mounted.Directory.ID == "" || (mounted.Directory.ID != expected.Directory.ID && (mounted.PrescrapedDirectory == nil || mounted.PrescrapedDirectory.ID != expected.Directory.ID)) {
		return nil, ErrSourceChanged
	}
	if expected.PrescrapedDirectory != nil && expected.Directory.ID == expected.PrescrapedDirectory.ID && (mounted.PrescrapedDirectory == nil || mounted.PrescrapedDirectory.ID != expected.Directory.ID) {
		return nil, ErrSourceChanged
	}
	downloadDirectory := mounted.DownloadDirectory
	expected.PrescrapedDirectory = mounted.PrescrapedDirectory
	if expected.DownloadDirectory != nil && (downloadDirectory == nil || expected.DownloadDirectory.ID != downloadDirectory.ID) {
		return nil, ErrSourceChanged
	}
	expected.DownloadDirectory = downloadDirectory
	client, err := d.clientFor(record)
	if err != nil {
		return nil, err
	}
	if record.Provider != Provider115 {
		expected.Provider = record.Provider
	}
	return &accountSession{
		drive:       d,
		primaryRoot: record.Directory.ID,
		client:      client,
		provider:    record.Provider,
		accountID:   expected.AccountID,
		source:      expected,
		credVersion: d.accountCredVersion(expected.AccountID),
		authVersion: authVersion,
	}, nil
}

// OpenOfflineSource keeps pre-existing single-directory downloads bound to
// their original directory after the account is configured with two directories.
func (d *Drive) OpenOfflineSource(ctx context.Context, source domain.LibrarySource, directoryID string) (Session, error) {
	if directoryID != source.Directory.ID && directoryID != source.OfflineDirectory().ID {
		return nil, ErrSourceChanged
	}
	sess, err := d.OpenSource(ctx, source)
	if err != nil {
		return nil, err
	}
	if directoryID == source.Directory.ID {
		sess.(*accountSession).source.DownloadDirectory = nil
	}
	return sess, nil
}

// OpenFileSource opens the session that owns an indexed file after verifying
// its account is still mounted at the recorded root.
func (d *Drive) OpenFileSource(ctx context.Context, accountID, rootID string) (Session, domain.LibrarySource, error) {
	source, ok, err := d.Mount(ctx, accountID)
	if err != nil {
		return nil, domain.LibrarySource{}, err
	}
	if ok && source.PrescrapedDirectory != nil && source.PrescrapedDirectory.ID == rootID {
		source.Directory = *source.PrescrapedDirectory
	}
	if !ok || source.Directory.ID != rootID {
		return nil, domain.LibrarySource{}, ErrSourceChanged
	}
	sess, err := d.OpenSource(ctx, source)
	if err != nil {
		return nil, domain.LibrarySource{}, err
	}
	return sess, source, nil
}

// SourceInfo fetches file info and validates that it resides within the session's library source.
func SourceInfo(ctx context.Context, sess Session, id string) (pan.FileInfo, error) {
	info, err := sess.Info(ctx, id)
	if err != nil {
		return pan.FileInfo{}, err
	}
	if !WithinSource(info, sess.Source()) {
		return pan.FileInfo{}, domain.E(domain.KindNotFound, "下载资源已移出媒体目录", nil)
	}
	return info, nil
}

// DirectoryEntries lists all file entries across pages in a directory, validating that the directory is within the library source.
func DirectoryEntries(ctx context.Context, sess Session, id string) ([]pan.File, error) {
	var files []pan.File
	err := WalkFilePages(ctx, func(offset int) (pan.FilePage, error) {
		page, err := sess.List(ctx, id, offset)
		if err != nil {
			return pan.FilePage{}, err
		}
		if sess.Source().Directory.ID != "0" &&
			!slices.ContainsFunc(page.Path, func(directory pan.Directory) bool { return directory.ID == sess.Source().Directory.ID }) {
			return pan.FilePage{}, domain.E(domain.KindConflict, "该文件夹已移出媒体目录，请重新扫描", nil)
		}
		return page, nil
	}, func(page pan.FilePage) (bool, error) {
		files = append(files, page.Files...)
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}
