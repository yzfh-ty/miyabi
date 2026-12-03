package subtitle

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"entgo.io/ent/dialect/sql"
	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
	subtitlemeta "github.com/ppxb/miyabi/internal/domain/subtitle"
	"github.com/ppxb/miyabi/internal/ent"
	"github.com/ppxb/miyabi/internal/ent/file"
	"github.com/ppxb/miyabi/internal/ent/movie"
	"github.com/ppxb/miyabi/internal/ent/setting"
	"github.com/ppxb/miyabi/internal/ent/subtitle"
	"github.com/ppxb/miyabi/internal/tasks"
)

// AutoResult is also the durable record of the latest Chinese subtitle check.
// Each acquisition is event-driven; there is no scheduled retry search.
type AutoResult struct {
	Status    string    `json:"status"`
	Message   string    `json:"message,omitempty"`
	CheckedAt time.Time `json:"checked_at"`
	RetryAt   time.Time `json:"retry_at"`
	Track     *Track    `json:"track,omitempty"`
}

func autoKey(id int) string { return fmt.Sprintf("subtitle.auto.%d", id) }

func (s *Service) AutoStatus(ctx context.Context, id int) (AutoResult, error) {
	result, _, err := database.LoadSetting[AutoResult](ctx, s.db, autoKey(id))
	return result, err
}

// QueueLocal records only first-import or explicit rebuild events. Normal scans
// and restarts never create a new acquisition attempt for a checked movie.
func (s *Service) QueueLocal(ctx context.Context, id int, rebuild bool) error {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if err := queueSubtitleEvent(ctx, s.db, id, rebuild); err != nil {
		return err
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return nil
}

func queueSubtitleEvent(ctx context.Context, db *ent.Client, id int, rebuild bool) error {
	if !rebuild {
		previous, _, err := database.LoadSetting[struct {
			CheckedAt time.Time `json:"checked_at"`
		}](ctx, db, autoKey(id))
		if err != nil {
			return err
		}
		if !previous.CheckedAt.IsZero() {
			return nil
		}
		exists, err := db.Setting.Query().Where(setting.Key(fmt.Sprintf("subtitle.pending.%d", id))).Exist(ctx)
		if err != nil || exists {
			return err
		}
	}
	return database.SaveSetting(ctx, db, fmt.Sprintf("subtitle.pending.%d", id), time.Now().UnixNano())
}

// RunLocalAuto only consumes persisted import/rebuild events. The timer resumes
// pending work after pause or metadata completion; it never searches all movies.
func (s *Service) RunLocalAuto(ctx context.Context, logger *slog.Logger) {
	tasks.RunPeriodic(ctx, logger, "process local subtitle events", time.Minute, s.wake, s.checkLocal)
}
func (s *Service) checkLocal(ctx context.Context) error {
	paused, err := tasks.LibraryPaused(ctx, s.db)
	if err != nil || paused {
		return err
	}
	events, err := s.db.Setting.Query().Where(setting.KeyHasPrefix("subtitle.pending.")).All(ctx)
	if err != nil {
		return err
	}
	for _, event := range events {
		var id int
		if _, err := fmt.Sscanf(event.Key, "subtitle.pending.%d", &id); err != nil {
			continue
		}
		record, err := s.db.Movie.Query().Where(movie.IDEQ(id)).Only(ctx)
		if ent.IsNotFound(err) {
			s.db.Setting.DeleteOneID(event.ID).Exec(ctx)
			continue
		}
		if err != nil {
			return err
		}
		if record.ScrapeStatus != movie.ScrapeStatusDone {
			continue
		}
		if _, err := s.EnsureChinese(ctx, id); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "local subtitle event failed", "code", record.Code, "error", err)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Publishers write inside their own transactions, so compare-and-delete
		// atomically preserves a newer rebuild event arriving during this check.
		_, err = s.db.Setting.Delete().Where(setting.IDEQ(event.ID), func(sel *sql.Selector) { sel.Where(sql.EQ(sel.C(setting.FieldValue), []byte(event.Value))) }).Exec(ctx)
		if err != nil && !ent.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// EnsureChinese keeps any valid Chinese track, otherwise tries Simplified then
// Traditional candidates. It never guesses how a whole-movie subtitle fits parts.
func (s *Service) EnsureChinese(ctx context.Context, id int) (result AutoResult, err error) {
	s.autoMu.Lock()
	defer s.autoMu.Unlock()
	parentCtx := ctx
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	result.CheckedAt = time.Now()

	defer func() {
		if err != nil {
			result.Status = "error"
			result.Message = domain.PublicMessage(err)

		}
		if parentCtx.Err() == nil {
			if saveErr := database.SaveSetting(parentCtx, s.db, autoKey(id), result); saveErr != nil {
				err = errors.Join(err, saveErr)
			}
		}
	}()
	record, uncensored, err := s.movie(ctx, id)
	if err != nil {
		return result, err
	}
	targets, err := s.targets(ctx, id, record.Code)
	if err != nil {
		return result, err
	}
	if len(targets) == 0 {
		result.Status = "skipped"
		result.Message = "未找到可用的影片导出目录或本地目录"
		return result, nil
	}
	if discTargets(targets) {
		return s.ensureMultiPartChinese(ctx, id, record, uncensored, targets, result)
	}
	target := targets[0]
	tracks, err := s.db.Subtitle.Query().Where(subtitle.MovieIDEQ(id)).All(ctx)
	if err != nil {
		return result, err
	}
	for _, track := range tracks {
		isChinese := chinese(subtitlemeta.Language(track.Language))
		if track.SourceURL == "" {
			isChinese = localChineseSubtitle(track.StoragePath, track.Format)
		}
		if isChinese && validSubtitle(track.StoragePath, track.Format) {
			if err := s.SyncExport(ctx, id); err != nil {
				return result, err
			}
			result.Status = "existing"
			result.Message = "已有有效中文字幕"
			return result, nil
		}
	}
	entries, err := os.ReadDir(target.Dir)
	if err != nil {
		return result, err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(strings.ToLower(entry.Name()), strings.ToLower(target.Stem)+".") {
			continue
		}
		format := subtitlemeta.Format(filepath.Ext(entry.Name()))
		if format == "" {
			continue
		}
		path := filepath.Join(target.Dir, entry.Name())
		info, statErr := entry.Info()
		if statErr != nil || !info.Mode().IsRegular() || info.Size() > maxSize {
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		_, text, err := Normalize(raw, format)
		if err != nil {
			continue
		}
		language := subtitlemeta.LanguageHint(entry.Name())
		if language == subtitlemeta.LangUnknown && hasChineseText(text) {
			language = subtitlemeta.DetectLanguage("", text)
		}
		if chinese(language) {
			result.Status = "existing"
			result.Message = "原目录已有有效中文字幕"
			return result, nil
		}
	}
	if subtitlemeta.HasHardSubtitle(target.Stem) {
		result.Status = "existing"
		result.Message = "影片文件名标记已有内嵌中文字幕"
		return result, nil
	}
	files, err := s.db.File.Query().Where(file.MovieIDEQ(id)).All(ctx)
	if err != nil {
		return result, err
	}
	for _, record := range files {
		if subtitlemeta.HasHardSubtitle(record.Name) {
			result.Status = "existing"
			result.Message = "影片文件名标记已有内嵌中文字幕"
			return result, nil
		}
	}
	candidates, err := s.finder.SearchChecked(ctx, record.Code, uncensored)
	if err != nil {
		return result, domain.E(domain.KindUpstream, "字幕搜索网络失败", err)
	}
	var failures []error
	for _, language := range []subtitlemeta.Language{subtitlemeta.LangSimplifiedChinese, subtitlemeta.LangTraditionalChinese} {
		for _, candidate := range candidates {
			if candidate.Language != language {
				continue
			}
			track, saveErr := s.Save(ctx, id, Offer{Provider: candidate.Provider, Name: candidate.Name, URL: candidate.URL, Format: candidate.Format, Language: string(candidate.Language), Version: string(candidate.Version)})
			if saveErr != nil {
				failures = append(failures, saveErr)
				continue
			}
			if copyErr := s.SyncExport(ctx, id); copyErr != nil {
				return result, copyErr
			}
			result.Status = "downloaded"
			result.Message = "已保存中文字幕到影片原目录"
			result.Track = &track
			return result, nil
		}
	}
	if len(failures) > 0 {
		return result, domain.E(domain.KindUpstream, "中文字幕下载失败", errors.Join(failures...))
	}
	result.Status = "not_found"
	result.Message = "未找到匹配的中文字幕，可手动触发或重建后再查"
	return result, nil
}

// ensureMultiPartChinese checks each disc/part independently and downloads only
// part-matched Chinese subtitle candidates (never applying a whole-movie
// subtitle to individual discs).
func (s *Service) ensureMultiPartChinese(ctx context.Context, id int, record *ent.Movie, uncensored bool, targets []subtitlemeta.Target, result AutoResult) (AutoResult, error) {
	var missing []subtitlemeta.Target
	for _, target := range targets {
		if subtitlemeta.HasHardSubtitle(target.Stem) {
			continue
		}
		hasCN, err := dirHasChineseSubtitle(target)
		if err != nil {
			return result, err
		}
		if !hasCN {
			missing = append(missing, target)
		}
	}
	if len(missing) == 0 {
		result.Status = "existing"
		result.Message = "全部分段已有有效中文字幕"
		return result, nil
	}
	candidates, err := s.finder.SearchChecked(ctx, record.Code, uncensored)
	if err != nil {
		return result, domain.E(domain.KindUpstream, "字幕搜索网络失败", err)
	}
	downloaded := 0
	var lastTrack *Track
	var failures []error
	for _, target := range missing {
		part := subtitlePartNumber(target.Stem, target.Code)
		if part == 0 {
			continue
		}
		saved := false
		for _, language := range []subtitlemeta.Language{subtitlemeta.LangSimplifiedChinese, subtitlemeta.LangTraditionalChinese} {
			for _, candidate := range candidates {
				if candidate.Language != language || subtitlePartNumber(candidate.Name, target.Code) != part {
					continue
				}
				track, saveErr := s.savePartSubtitle(ctx, id, target, Offer{
					Provider: candidate.Provider,
					Name:     candidate.Name,
					URL:      candidate.URL,
					Format:   candidate.Format,
					Language: string(candidate.Language),
					Version:  string(candidate.Version),
				})
				if saveErr != nil {
					failures = append(failures, saveErr)
					continue
				}
				downloaded++
				lastTrack = &track
				saved = true
				break
			}
			if saved {
				break
			}
		}
	}
	if downloaded > 0 {
		result.Status = "downloaded"
		result.Message = fmt.Sprintf("已为 %d/%d 个缺失分段保存中文字幕", downloaded, len(missing))
		result.Track = lastTrack
		return result, nil
	}
	if len(failures) > 0 {
		return result, domain.E(domain.KindUpstream, "多分段中文字幕下载失败", errors.Join(failures...))
	}
	result.Status = "skipped"
	result.Message = "多分段影片未找到对应分卷的中文字幕，请手动选择"
	return result, nil
}

func dirHasChineseSubtitle(target subtitlemeta.Target) (bool, error) {
	entries, err := os.ReadDir(target.Dir)
	if err != nil {
		return false, err
	}
	prefix := strings.ToLower(target.Stem) + "."
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(strings.ToLower(entry.Name()), prefix) {
			continue
		}
		format := subtitlemeta.Format(filepath.Ext(entry.Name()))
		if format == "" {
			continue
		}
		path := filepath.Join(target.Dir, entry.Name())
		info, statErr := entry.Info()
		if statErr != nil || !info.Mode().IsRegular() || info.Size() > maxSize {
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		_, text, err := Normalize(raw, format)
		if err != nil {
			continue
		}
		language := subtitlemeta.LanguageHint(entry.Name())
		if language == subtitlemeta.LangUnknown && hasChineseText(text) {
			language = subtitlemeta.DetectLanguage("", text)
		}
		if chinese(language) {
			return true, nil
		}
	}
	return false, nil
}

func (s *Service) savePartSubtitle(ctx context.Context, movieID int, target subtitlemeta.Target, offer Offer) (Track, error) {
	body, language, err := s.download(ctx, offer)
	if err != nil {
		return Track{}, err
	}
	kind := subtitlemeta.Kind{Language: language, Version: versionOf(offer.Version), Format: offer.Format}
	storageTarget := subtitlemeta.Target{Dir: filepath.Join(s.dir, strconv.Itoa(movieID)), Stem: target.Stem}
	storagePath := storageTarget.Path(kind)
	exportPath := target.Path(kind)
	s.files.Lock()
	defer s.files.Unlock()
	if _, err := os.Lstat(exportPath); err == nil {
		if validSubtitle(exportPath, kind.Format) {
			return Track{}, fmt.Errorf("字幕目标已存在，保留原文件: %s", exportPath)
		}
		if err := os.Rename(exportPath, exportPath+".invalid-"+fmt.Sprint(time.Now().UnixNano())); err != nil {
			return Track{}, err
		}
	} else if !os.IsNotExist(err) {
		return Track{}, err
	}
	if err := writeFile(storagePath, body); err != nil {
		return Track{}, fmt.Errorf("write part subtitle: %w", err)
	}
	provider := strings.TrimSpace(offer.Provider)
	if provider == "" {
		provider = "online"
	}
	existing, err := s.db.Subtitle.Query().
		Where(subtitle.MovieIDEQ(movieID), subtitle.StoragePathEQ(storagePath)).
		First(ctx)
	if err != nil && !ent.IsNotFound(err) {
		_ = os.Remove(storagePath)
		return Track{}, fmt.Errorf("check part subtitle: %w", err)
	}
	var row *ent.Subtitle
	if existing != nil {
		row, err = s.db.Subtitle.UpdateOne(existing).
			SetName(filepath.Base(storagePath)).
			SetLanguage(string(kind.Language)).
			SetFormat(kind.Format).
			SetVersionTag(string(kind.Version)).
			SetSource(provider).
			SetSourceURL(offer.URL).
			SetStoragePath(storagePath).
			Save(ctx)
	} else {
		row, err = s.db.Subtitle.Create().
			SetMovieID(movieID).
			SetName(filepath.Base(storagePath)).
			SetLanguage(string(kind.Language)).
			SetFormat(kind.Format).
			SetVersionTag(string(kind.Version)).
			SetSource(provider).
			SetSourceURL(offer.URL).
			SetStoragePath(storagePath).
			Save(ctx)
	}
	if err != nil {
		_ = os.Remove(storagePath)
		return Track{}, err
	}
	if copyErr := copySubtitle(storagePath, exportPath); copyErr != nil {
		slog.WarnContext(ctx, "export part subtitle copy", "movie_id", movieID, "error", copyErr)
	} else {
		s.notify(ctx, target.Dir)
	}
	return trackOf(row), nil
}
func chinese(language subtitlemeta.Language) bool {
	return language == subtitlemeta.LangSimplifiedChinese || language == subtitlemeta.LangTraditionalChinese
}
func validSubtitle(path, format string) bool {
	info, err := os.Stat(path)
	if err != nil || info.Size() > maxSize || !info.Mode().IsRegular() {
		return false
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	_, _, err = Normalize(body, format)
	return err == nil
}
func hasChineseText(text string) bool {
	// Untagged Japanese subtitles also contain Han characters. Kana distinguish
	// ordinary Japanese text from Chinese; explicit Chinese filenames still win.
	for _, r := range text {
		if r >= '぀' && r <= 'ヿ' || r >= 'ｦ' && r <= 'ﾟ' {
			return false
		}
	}
	for _, r := range text {
		if r >= '\u4e00' && r <= '\u9fff' {
			return true
		}
	}
	return false
}

func localChineseSubtitle(path, format string) bool {
	if !validSubtitle(path, format) {
		return false
	}
	hint := subtitlemeta.LanguageHint(filepath.Base(path))
	if hint != subtitlemeta.LangUnknown {
		return chinese(hint)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	text, err := DecodeToUTF8(body)
	return err == nil && hasChineseText(text)
}
