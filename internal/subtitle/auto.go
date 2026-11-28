package subtitle

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ppxb/miyabi/internal/database"
	"github.com/ppxb/miyabi/internal/domain"
	subtitlemeta "github.com/ppxb/miyabi/internal/domain/subtitle"
	"github.com/ppxb/miyabi/internal/ent/file"
	"github.com/ppxb/miyabi/internal/ent/movie"
	"github.com/ppxb/miyabi/internal/ent/subtitle"
	"github.com/ppxb/miyabi/internal/tasks"
)

// AutoResult is also the durable record of the latest Chinese subtitle check.
// Network errors and empty searches have different retry times.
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

// RunLocalAuto is a separate worker, so subtitle requests never block metadata jobs.
func (s *Service) RunLocalAuto(ctx context.Context, logger *slog.Logger) {
	tasks.RunPeriodic(ctx, logger, "check local Chinese subtitles", 30*time.Minute, s.wake, s.checkLocal)
}
func (s *Service) checkLocal(ctx context.Context) error {
	if s.localRoots == nil {
		return nil
	}
	paused, err := tasks.LibraryPaused(ctx, s.db)
	if err != nil || paused {
		return err
	}
	records, err := s.db.Movie.Query().Where(movie.ScrapeStatusEQ(movie.ScrapeStatusDone), movie.HasFilesWith(file.AccountIDEQ(domain.LocalAccountID))).All(ctx)
	if err != nil {
		return err
	}
	for _, record := range records {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		previous, err := s.AutoStatus(ctx, record.ID)
		if err != nil {
			return err
		}
		if !previous.RetryAt.IsZero() && previous.RetryAt.After(time.Now()) {
			continue
		}
		if _, err := s.EnsureChinese(ctx, record.ID); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "automatic subtitle check failed", "code", record.Code, "error", err)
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
	result.RetryAt = result.CheckedAt.Add(24 * time.Hour)
	defer func() {
		if err != nil {
			result.Status = "error"
			result.Message = domain.PublicMessage(err)
			result.RetryAt = result.CheckedAt.Add(30 * time.Minute)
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
	// Automatic acquisition belongs to enabled local media sources only.
	local, err := s.db.File.Query().Where(file.MovieIDEQ(id), file.AccountIDEQ(domain.LocalAccountID)).All(ctx)
	if err != nil {
		return result, err
	}
	if s.localRoots == nil || len(local) == 0 || len(targets) != 1 {
		result.Status = "skipped"
		result.Message = "需要有效的本地单文件影片；多分段请手动选择字幕"
		return result, nil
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
	for _, record := range local {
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
	result.Message = "未找到匹配的中文字幕，24 小时后重查"
	return result, nil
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
