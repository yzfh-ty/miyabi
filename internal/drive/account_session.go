package drive

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/ent/panaccount"
	"github.com/ppxb/miyabi/internal/pan"
)

// accountSession is a 115 account session backed by the account registry, with
// its own token cache/refresh and credential/authorization version guards.
type accountSession struct {
	primaryRoot string
	drive       *Drive
	client      accountClient
	provider    string
	accountID   string
	source      domain.LibrarySource
	credVersion uint64
	authVersion uint64
}

func (s *accountSession) Source() domain.LibrarySource { return s.source }

func (s *accountSession) AuthorizationVersion() uint64 { return s.authVersion }

// checkSource rejects reads tied to an older login or mount. Mount changes bump
// the in-memory authorization version after the row is written, so a matching
// version keeps the session's source snapshot current without a second read.
func (s *accountSession) checkSource() error {
	if s.drive.AuthorizationVersion(s.accountID) != s.authVersion {
		return ErrSourceChanged
	}
	return nil
}

// checkCredentials rejects commits authorized by older credentials.
func (s *accountSession) checkCredentials(ctx context.Context) error {
	if s.drive.accountCredVersion(s.accountID) != s.credVersion {
		return ErrSourceChanged
	}
	record, err := s.drive.accountRecord(ctx, s.accountID)
	if err != nil {
		return err
	}
	if record.Provider != s.provider {
		return ErrSourceChanged
	}
	if !record.authorized() {
		return pan.ErrUnauthorized
	}
	return nil
}

func accountWithCredential[T any](ctx context.Context, s *accountSession, request func(string) (T, error)) (T, error) {
	record, err := s.drive.accountRecord(ctx, s.accountID)
	if err != nil {
		var zero T
		return zero, err
	}
	return useCredential(ctx, s, record, request)
}

func useCredential[T any](ctx context.Context, s *accountSession, record accountRecord, request func(string) (T, error)) (T, error) {
	var zero T
	if s.provider != record.Provider {
		return zero, ErrSourceChanged
	}
	if record.Provider == Provider115 {
		if record.Cookie == "" {
			return zero, pan.ErrUnauthorized
		}
		return request(record.Cookie)
	}
	tokens := record.Tokens
	refreshed := false
	for {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		if tokens.AccessToken == "" {
			return zero, pan.ErrUnauthorized
		}
		expiresSoon := !tokens.ExpiresAt.IsZero() && time.Until(tokens.ExpiresAt) <= 30*time.Second
		if refreshed || !expiresSoon {
			value, err := request(tokens.AccessToken)
			if refreshed || !errors.Is(err, pan.ErrUnauthorized) {
				return value, err
			}
		}
		if err := s.drive.refreshAccountTokens(ctx, s.accountID); err != nil {
			return zero, err
		}
		next, err := s.drive.accountRecord(ctx, s.accountID)
		if err != nil {
			return zero, err
		}
		if next.Provider != ProviderGuangya {
			return zero, ErrSourceChanged
		}
		tokens = next.Tokens
		refreshed = true
	}
}

func (d *Drive) refreshAccountTokens(ctx context.Context, accountID string) error {
	result := d.accountRefresh.DoChan(accountID, func() (any, error) {
		refreshContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), upstreamTimeout)
		defer cancel()
		record, err := d.accountRecord(refreshContext, accountID)
		if err != nil {
			return nil, err
		}
		tokens := record.Tokens
		if record.Provider != ProviderGuangya {
			return nil, pan.ErrUnauthorized
		}
		if tokens.RefreshToken == "" {
			return nil, pan.ErrUnauthorized
		}
		client, ok := d.providerClient(record.Provider)
		if !ok {
			return nil, domain.E(domain.KindInvalid, "存储账号的来源不受支持", nil)
		}
		refresher, ok := client.(interface {
			RefreshToken(context.Context, string) (pan.Tokens, error)
		})
		if !ok {
			return nil, domain.E(domain.KindInvalid, "光鸭客户端不支持刷新凭据", nil)
		}
		next, err := refresher.RefreshToken(refreshContext, tokens.RefreshToken)
		if err != nil {
			if errors.Is(err, pan.ErrUnauthorized) {
				_ = d.removeAccountWhere(refreshContext, accountID, d.database.PanAccount.Delete().Where(panaccount.ProviderEQ(ProviderGuangya), panaccount.RefreshTokenEQ(tokens.RefreshToken)))
			}
			return nil, fmt.Errorf("refresh pan credentials: %w", err)
		}
		if err := d.updateAccountTokens(refreshContext, accountID, tokens.RefreshToken, next); err != nil {
			return nil, err
		}
		return nil, nil
	})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case completed := <-result:
		return completed.Err
	}
}

// readAccount discards read results from a replaced account/mount while keeping
// token refresh independent of the authorization version. The source check and
// token read share one account row; the check after the request only compares
// the in-memory authorization version, so no second row is read.
func readAccount[T any](ctx context.Context, s *accountSession, request func(string) (T, error)) (T, error) {
	var zero T
	if s.drive.AuthorizationVersion(s.accountID) != s.authVersion {
		return zero, ErrSourceChanged
	}
	record, err := s.drive.accountRecord(ctx, s.accountID)
	if err != nil {
		return zero, err
	}
	// Mount reports ok=false for a blank directory, so reject that here too.
	if record.Directory.ID == "" || record.Directory.ID != s.source.Directory.ID && record.Directory.ID != s.primaryRoot {
		return zero, ErrSourceChanged
	}
	value, err := useCredential(ctx, s, record, request)
	if err != nil {
		return zero, err
	}
	if err := s.checkSource(); err != nil {
		return zero, err
	}
	return value, nil
}

const (
	panListPageLimit     = 1000
	defaultListPageLimit = 100
	playbackTempDirName  = ".miyabi_playback_tmp"
)

// ErrFlatListUnsupported indicates the current provider/client does not support
// recursive flat directory listing and callers should use per-directory List.
var ErrFlatListUnsupported = errors.New("provider does not support flat directory listing")

var errPlaybackCopyUnsupported = errors.New("provider does not support playback copy")

// FlatLister is optionally implemented by sessions whose provider supports
// recursive flat directory/file listing (115 cur=0).
type FlatLister interface {
	ListFlat(ctx context.Context, dirID string, offset int, dirsOnly bool) (pan.FilePage, error)
}

type flatListClient interface {
	ListFlat(ctx context.Context, cookie, dirID string, offset, limit int, dirsOnly bool) (pan.FilePage, error)
}

type playbackCopyClient interface {
	CreateDirectory(ctx context.Context, cookie, parent, name string) (pan.Directory, error)
	Copy(ctx context.Context, cookie, id, target string) error
	ListLatest(ctx context.Context, cookie, dirID string, limit int) (pan.FilePage, error)
	Delete(ctx context.Context, cookie, parent string, ids ...string) error
}

func listPageLimitForProvider(provider string) int {
	if provider == "" || provider == Provider115 {
		return panListPageLimit
	}
	return defaultListPageLimit
}

func (s *accountSession) List(ctx context.Context, dirID string, offset int) (pan.FilePage, error) {
	limit := listPageLimitForProvider(s.provider)
	return readAccount(ctx, s, func(token string) (pan.FilePage, error) {
		return s.client.List(ctx, token, dirID, offset, limit)
	})
}

func (s *accountSession) ListFlat(ctx context.Context, dirID string, offset int, dirsOnly bool) (pan.FilePage, error) {
	if s.provider != "" && s.provider != Provider115 {
		return pan.FilePage{}, ErrFlatListUnsupported
	}
	fl, ok := s.client.(flatListClient)
	if !ok {
		return pan.FilePage{}, ErrFlatListUnsupported
	}
	return readAccount(ctx, s, func(token string) (pan.FilePage, error) {
		return fl.ListFlat(ctx, token, dirID, offset, panListPageLimit, dirsOnly)
	})
}

func (s *accountSession) CopyPlaybackFile(ctx context.Context, fileID string) (copyFileID, copyPickCode, tempDirID string, err error) {
	if s.provider != "" && s.provider != Provider115 {
		return "", "", "", errPlaybackCopyUnsupported
	}
	copier, ok := s.client.(playbackCopyClient)
	if !ok || s.drive == nil {
		return "", "", "", errPlaybackCopyUnsupported
	}
	s.drive.playbackCopyMu.Lock()
	defer s.drive.playbackCopyMu.Unlock()

	type copyResult struct {
		fileID    string
		pickCode  string
		tempDirID string
	}
	res, err := readAccount(ctx, s, func(token string) (copyResult, error) {
		dirID, err := s.ensurePlaybackTempDirLocked(ctx, copier, token)
		if err != nil {
			return copyResult{}, err
		}
		before := make(map[string]bool)
		if existing, listErr := copier.ListLatest(ctx, token, dirID, 10); listErr == nil {
			for _, entry := range existing.Files {
				before[entry.ID] = true
			}
		}
		if err := copier.Copy(ctx, token, fileID, dirID); err != nil {
			if errors.Is(err, pan.ErrNotFound) {
				prevDirID := dirID
				delete(s.drive.playbackTempDirs, s.accountID)
				newDirID, dirErr := s.ensurePlaybackTempDirLocked(ctx, copier, token)
				if dirErr != nil || newDirID == prevDirID {
					return copyResult{}, err
				}
				dirID = newDirID
				clear(before)
				err = copier.Copy(ctx, token, fileID, dirID)
			}
			if err != nil {
				return copyResult{}, err
			}
		}
		page, err := copier.ListLatest(ctx, token, dirID, 10)
		if err != nil {
			return copyResult{}, err
		}
		for _, entry := range page.Files {
			if !entry.IsDirectory && !before[entry.ID] && strings.TrimSpace(entry.PickCode) != "" {
				return copyResult{fileID: entry.ID, pickCode: entry.PickCode, tempDirID: dirID}, nil
			}
		}
		return copyResult{}, errors.New("115 did not return copied playback file")
	})
	if err != nil {
		return "", "", "", err
	}
	return res.fileID, res.pickCode, res.tempDirID, nil
}

func (s *accountSession) ensurePlaybackTempDirLocked(ctx context.Context, copier playbackCopyClient, token string) (string, error) {
	if s.drive.playbackTempDirs != nil {
		if id := s.drive.playbackTempDirs[s.accountID]; id != "" {
			return id, nil
		}
	}
	// Reuse existing temp directory in 115 root across restarts before creating.
	var foundID string
	if err := WalkFilePages(ctx, func(offset int) (pan.FilePage, error) {
		return s.client.List(ctx, token, "0", offset, panListPageLimit)
	}, func(page pan.FilePage) (bool, error) {
		for _, entry := range page.Files {
			if entry.IsDirectory && entry.Name == playbackTempDirName {
				foundID = entry.ID
				return false, nil
			}
		}
		return true, nil
	}); err == nil && foundID != "" {
		if s.drive.playbackTempDirs == nil {
			s.drive.playbackTempDirs = make(map[string]string)
		}
		s.drive.playbackTempDirs[s.accountID] = foundID
		return foundID, nil
	}
	dir, err := copier.CreateDirectory(ctx, token, "0", playbackTempDirName)
	if err != nil {
		return "", err
	}
	if s.drive.playbackTempDirs == nil {
		s.drive.playbackTempDirs = make(map[string]string)
	}
	s.drive.playbackTempDirs[s.accountID] = dir.ID
	return dir.ID, nil
}

func (s *accountSession) DeletePlaybackCopy(ctx context.Context, tempDirID, copyFileID string) error {
	copier, ok := s.client.(playbackCopyClient)
	if !ok || tempDirID == "" || copyFileID == "" {
		return nil
	}
	_, err := accountWithCredential(ctx, s, func(token string) (struct{}, error) {
		return struct{}{}, copier.Delete(ctx, token, tempDirID, copyFileID)
	})
	return err
}

func (s *accountSession) Info(ctx context.Context, fileID string) (pan.FileInfo, error) {
	return readAccount(ctx, s, func(token string) (pan.FileInfo, error) {
		return s.client.Info(ctx, token, fileID)
	})
}

func (s *accountSession) Read(ctx context.Context, pickCode string, limit int64) ([]byte, error) {
	return readAccount(ctx, s, func(token string) ([]byte, error) {
		return s.client.ReadMetadata(ctx, token, pickCode, limit)
	})
}

func (s *accountSession) PlayURL(ctx context.Context, pickCode, userAgent string) ([]pan.PlaySource, error) {
	return readAccount(ctx, s, func(token string) ([]pan.PlaySource, error) {
		return s.client.PlayURL(ctx, token, pickCode, userAgent)
	})
}

func (s *accountSession) DownloadURL(ctx context.Context, pickCode, userAgent string) (string, error) {
	return readAccount(ctx, s, func(token string) (string, error) {
		return s.client.DownloadURL(ctx, token, pickCode, userAgent)
	})
}

func (s *accountSession) AddOffline(ctx context.Context, magnet string) (string, error) {
	if err := s.checkSource(); err != nil {
		return "", err
	}
	return accountWithCredential(ctx, s, func(token string) (string, error) {
		return s.client.AddOffline(ctx, token, magnet, s.source.OfflineDirectory().ID)
	})
}

func (s *accountSession) RemoveOffline(ctx context.Context, hash string) error {
	if err := s.checkSource(); err != nil {
		return err
	}
	_, err := accountWithCredential(ctx, s, func(token string) (struct{}, error) {
		return struct{}{}, s.client.RemoveOffline(ctx, token, hash)
	})
	if err != nil {
		return err
	}
	return s.checkSource()
}

func (s *accountSession) OfflineTasks(ctx context.Context, page int) (pan.OfflinePage, error) {
	if err := s.checkCredentials(ctx); err != nil {
		return pan.OfflinePage{}, err
	}
	result, err := accountWithCredential(ctx, s, func(token string) (pan.OfflinePage, error) {
		return s.client.OfflineTasks(ctx, token, page)
	})
	if err != nil {
		return result, err
	}
	if s.provider == ProviderGuangya {
		// Guangya's task list does not expose the target directory. All tasks
		// observed through this session belong to the mounted source.
		for i := range result.Tasks {
			result.Tasks[i].DirectoryID = s.source.Directory.ID
		}
	}
	return result, nil
}

func (s *accountSession) Commit(ctx context.Context, fn func(tx *ent.Tx) error) error {
	return s.WithSource(ctx, func() error { return ent.WithTx(ctx, s.drive.database, fn) })
}

func (s *accountSession) WithSource(ctx context.Context, fn func() error) error {
	if err := s.drive.commit.Lock(ctx); err != nil {
		return err
	}
	defer s.drive.commit.Unlock()
	if err := s.checkSource(); err != nil {
		return err
	}
	return fn()
}

func (s *accountSession) CommitAccount(ctx context.Context, fn func(tx *ent.Tx) error) error {
	if err := s.drive.commit.Lock(ctx); err != nil {
		return err
	}
	defer s.drive.commit.Unlock()
	if err := s.checkCredentials(ctx); err != nil {
		return err
	}
	if s.drive.closedState() {
		return context.Canceled
	}
	return ent.WithTx(ctx, s.drive.database, fn)
}

func (s *accountSession) RestartOffline(ctx context.Context, hash string) error {
	client, ok := s.client.(interface {
		RestartOffline(context.Context, string, string) error
	})
	if !ok {
		return domain.E(domain.KindInvalid, "此网盘不支持原任务重试", nil)
	}
	_, err := readAccount(ctx, s, func(cookie string) (bool, error) { return true, client.RestartOffline(ctx, cookie, hash) })
	return err
}

func (s *accountSession) LifeEvents(ctx context.Context, after pan.LifeCursor) ([]pan.LifeEvent, error) {
	client, ok := s.client.(interface {
		LifeEvents(context.Context, string, pan.LifeCursor) ([]pan.LifeEvent, error)
	})
	if !ok {
		return nil, nil
	}
	return readAccount(ctx, s, func(cookie string) ([]pan.LifeEvent, error) { return client.LifeEvents(ctx, cookie, after) })
}
