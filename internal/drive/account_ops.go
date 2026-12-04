package drive

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/pan"
)

// accountStatusTTL bounds how long an account profile may be reused. The
// profile comes from a provider call; mount changes invalidate it explicitly.
const accountStatusTTL = 6 * time.Hour

func (d *Drive) accountSessionFor(ctx context.Context, accountID string) (*accountSession, error) {
	record, err := d.accountRecord(ctx, accountID)
	if err != nil {
		return nil, err
	}
	if !record.authorized() {
		return nil, pan.ErrUnauthorized
	}
	client, err := d.clientFor(record)
	if err != nil {
		return nil, err
	}
	source, err := d.mountedSource(ctx, record.Directory)
	if err != nil {
		return nil, err
	}
	return &accountSession{
		drive: d, client: client, provider: record.Provider,
		accountID: accountID, source: source,
	}, nil
}

// AccountStatusFor reports one stored account's profile and mounted directory.
func (d *Drive) AccountStatusFor(ctx context.Context, accountID string) (AccountStatus, error) {
	if status, ok := d.cachedAccountStatus(accountID); ok {
		return status, nil
	}
	generation := d.accountStatusCacheGeneration()
	session, err := d.accountSessionFor(ctx, accountID)
	if err != nil {
		return AccountStatus{}, err
	}
	account, err := session.browseAccount(ctx)
	if domain.IsKind(err, domain.KindRateLimited) {
		status := AccountStatus{AccountID: accountID, Provider: session.provider, RateLimited: true}
		if session.source.Directory.ID != "" {
			status.Directory = &session.source.Directory
			status.DownloadDirectory, status.PrescrapedDirectories = session.source.DownloadDirectory, session.source.PrescrapedDirectories
		}
		return status, nil
	}
	if err != nil {
		return AccountStatus{}, fmt.Errorf("get 115 account: %w", err)
	}
	status := AccountStatus{AccountID: account.ID, Provider: session.provider, Connected: true, Account: &account}
	if record, err := d.accountRecord(ctx, accountID); err == nil && record.Directory.ID != "" && record.Directory.AccountID == account.ID {
		directory := record.Directory.LibraryDirectory
		status.Directory = &directory
		status.DownloadDirectory, status.PrescrapedDirectories = session.source.DownloadDirectory, session.source.PrescrapedDirectories
	}
	d.storeAccountStatus(accountID, status, generation)
	return status, nil
}

func (d *Drive) cachedAccountStatus(accountID string) (AccountStatus, bool) {
	d.statusMu.Lock()
	defer d.statusMu.Unlock()
	entry, ok := d.accountStatuses[accountID]
	if !ok || d.now().Sub(entry.cachedAt) >= accountStatusTTL {
		return AccountStatus{}, false
	}
	return entry.status, true
}

func (d *Drive) accountStatusCacheGeneration() uint64 {
	d.statusMu.Lock()
	defer d.statusMu.Unlock()
	return d.statusGeneration
}

func (d *Drive) storeAccountStatus(accountID string, status AccountStatus, generation uint64) {
	d.statusMu.Lock()
	// Do not restore a profile read before a concurrent mount or account change.
	if d.statusGeneration == generation {
		d.accountStatuses[accountID] = accountStatusCacheEntry{status: status, cachedAt: d.now()}
	}
	d.statusMu.Unlock()
}

func (d *Drive) invalidateAccountStatus(accountID string) {
	d.statusMu.Lock()
	d.statusGeneration++
	delete(d.accountStatuses, accountID)
	d.statusMu.Unlock()
}

// FilesFor lists a directory of a stored account.
func (d *Drive) FilesFor(ctx context.Context, accountID, directoryID string, page int) (pan.FilePage, error) {
	session, err := d.accountSessionFor(ctx, accountID)
	if err != nil {
		return pan.FilePage{}, err
	}
	return session.browseFiles(ctx, directoryID, (page-1)*100, 100)
}

// SelectDirectoryForAccount mounts a media directory for a stored account.
func (d *Drive) SelectDirectoryForAccount(ctx context.Context, accountID, directoryID string, downloadID ...string) (domain.LibraryDirectory, error) {
	var ids []string
	if len(downloadID) > 1 {
		ids = downloadID[1:]
		if len(ids) == 1 && ids[0] == "" {
			ids = []string{}
		}
	}
	var staging *string
	if len(downloadID) > 0 {
		staging = &downloadID[0]
	}
	return d.selectDirectories(ctx, accountID, directoryID, staging, ids, nil)
}

// BindDirectories applies an explicit list, or handles a single-root request from an older client.
func (d *Drive) BindDirectories(ctx context.Context, accountID, mainID, stagingID string, ids []string, legacy *string) (domain.LibraryDirectory, error) {
	return d.selectDirectories(ctx, accountID, mainID, &stagingID, ids, legacy)
}

func (d *Drive) selectDirectories(ctx context.Context, accountID, directoryID string, stagingID *string, ids []string, legacy *string) (domain.LibraryDirectory, error) {
	session, err := d.accountSessionFor(ctx, accountID)
	if err != nil {
		return domain.LibraryDirectory{}, err
	}
	if ids == nil && legacy != nil {
		existing := session.source.PrescrapedDirectories
		if len(existing) > 1 {
			if *legacy != existing[0].ID {
				return domain.LibraryDirectory{}, domain.E(domain.KindConflict, "此账号已绑定多个已刮削目录，请刷新页面后修改", nil)
			}
		} else {
			ids = []string{}
			if *legacy != "" {
				ids = append(ids, *legacy)
			}
		}
	}
	if len(ids) > 0 && session.provider != Provider115 {
		return domain.LibraryDirectory{}, domain.E(domain.KindInvalid, "已刮削目录仅支持 115", nil)
	}
	paired := stagingID != nil && *stagingID != ""
	// API callers always pass downloadID. Omitted arguments remain compatible
	// with legacy in-process callers, but cannot clear an existing pair.
	if session.provider == Provider115 && !paired && (stagingID != nil || session.source.DownloadDirectory != nil) {
		return domain.LibraryDirectory{}, domain.E(domain.KindInvalid, "请选择临时目录和整理后目录", nil)
	}
	files, err := session.browseFiles(ctx, directoryID, 0, 1)
	if err != nil {
		return domain.LibraryDirectory{}, fmt.Errorf("get media directory: %w", err)
	}
	mountProvider := session.provider
	if mountProvider == Provider115 {
		mountProvider = ""
	}
	var directory domain.LibraryDirectory
	if directoryID == "0" && session.provider == ProviderGuangya {
		directory = domain.LibraryDirectory{ID: "0", Name: "光鸭根目录", Path: "/"}
	} else {
		if len(files.Path) == 0 {
			return domain.LibraryDirectory{}, domain.E(domain.KindNotFound, "目录不存在或已被移除", nil)
		}
		directory = domain.LibraryDirectory{
			ID:   directoryID,
			Name: files.Path[len(files.Path)-1].Name,
			Path: directoryPath(files.Path),
		}
	}
	var downloadDirectory domain.LibraryDirectory
	var extras []domain.LibraryDirectory
	if paired {
		if session.provider != Provider115 {
			return domain.LibraryDirectory{}, domain.E(domain.KindInvalid, "双目录下载整理仅支持 115", nil)
		}
		staging, err := session.browseFiles(ctx, *stagingID, 0, 1)
		if err != nil {
			return domain.LibraryDirectory{}, fmt.Errorf("get download directory: %w", err)
		}
		if err := validateDirectoryPair(staging, files, *stagingID, directoryID); err != nil {
			return domain.LibraryDirectory{}, err
		}
		if ids == nil {
			for _, extra := range session.source.PrescrapedDirectories {
				ids = append(ids, extra.ID)
			}
		}
		extras, err = session.resolvePrescrapedRoots(ctx, ids, map[string]pan.FilePage{directoryID: files, *stagingID: staging})
		if err != nil {
			return domain.LibraryDirectory{}, err
		}

		downloadDirectory = domain.LibraryDirectory{ID: *stagingID, Name: staging.Path[len(staging.Path)-1].Name, Path: directoryPath(staging.Path)}
	}
	record := mountRecord{AccountID: accountID, Provider: mountProvider, LibraryDirectory: directory}
	if err := d.saveAccountMount(ctx, accountID, record, append([]domain.LibraryDirectory{downloadDirectory}, extras...)...); err != nil {
		return domain.LibraryDirectory{}, err
	}
	// The library queues its scan from this event; a stored mount alone is silent.
	// The mount above is already persisted, so a failure here is surfaced to the
	// caller without rolling that change back.
	source := domain.LibrarySource{Provider: mountProvider, AccountID: accountID, Directory: directory}
	source.PrescrapedDirectories = extras
	if err := d.publishMount(ctx, source); err != nil {
		return domain.LibraryDirectory{}, err
	}
	return directory, nil
}

func (s *accountSession) resolvePrescrapedRoots(ctx context.Context, ids []string, bound map[string]pan.FilePage) ([]domain.LibraryDirectory, error) {
	var roots []domain.LibraryDirectory
	for _, id := range ids {
		if _, err := strconv.ParseUint(id, 10, 64); err != nil || id == "0" {
			return nil, domain.E(domain.KindInvalid, "已刮削目录 ID 无效", err)
		}
		if _, ok := bound[id]; ok {
			return nil, domain.E(domain.KindInvalid, "目录不能重复绑定", nil)
		}
		page, err := s.browseFiles(ctx, id, 0, 1)
		if err != nil {
			return nil, err
		}
		if len(page.Path) == 0 || page.Path[len(page.Path)-1].ID != id {
			return nil, domain.E(domain.KindNotFound, "已刮削目录不存在或已被移除", nil)
		}
		for other, listing := range bound {
			if validateDirectoryPair(page, listing, id, other) != nil {
				return nil, domain.E(domain.KindInvalid, "已刮削目录不能与其他已选目录互相包含", nil)
			}
		}
		bound[id] = page
		roots = append(roots, domain.LibraryDirectory{ID: id, Name: page.Path[len(page.Path)-1].Name, Path: directoryPath(page.Path)})
	}
	return roots, nil
}

// ClearDirectoryForAccount unmounts a stored account's media directory.
func (d *Drive) ClearDirectoryForAccount(ctx context.Context, accountID string) error {
	return d.saveAccountMount(ctx, accountID, mountRecord{AccountID: accountID}, domain.LibraryDirectory{})
}

// DisconnectAccount removes a stored account and its mounted directory.
func (d *Drive) DisconnectAccount(ctx context.Context, accountID string) error {
	if accountID == "" {
		return nil
	}
	return d.removeAccount(ctx, accountID)
}
