package subtitle

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/ppxb/miyabi/internal/domain"
	subtitlemeta "github.com/ppxb/miyabi/internal/domain/subtitle"
	"github.com/ppxb/miyabi/internal/export"
	"github.com/ppxb/miyabi/internal/nfo"
)

var (
	letterPartPattern  = regexp.MustCompile(`(?i)[0-9][-_]([ab])(?:[^a-z0-9]|$)`)
	numericPartPattern = regexp.MustCompile(`(?i)(?:^|[^0-9])[a-z]{2,10}[-_]?[0-9]{2,5}[-_]0?([1-9])(?:[^a-z0-9]|$)`)
)

// subtitlePartNumber extracts a 1-based disc/part number from a media stem or
// subtitle candidate name (e.g. "ABP-123-cd1", "ABP-123-2.zh-CN.srt",
// "ABP-123-A"). Whole-movie names without a part marker return 0.
func subtitlePartNumber(name, code string) int {
	if n := domain.ExplicitDiscNumber(name, code); n != 0 {
		return n
	}
	if match := letterPartPattern.FindStringSubmatch(name); match != nil {
		if strings.EqualFold(match[1], "a") {
			return 1
		}
		if strings.EqualFold(match[1], "b") {
			return 2
		}
	}
	if match := numericPartPattern.FindStringSubmatch(name); match != nil {
		if n, err := strconv.Atoi(match[1]); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

func discTargets(targets []subtitlemeta.Target) bool {
	return len(targets) > 1 || (len(targets) == 1 && domain.ExplicitDiscNumber(targets[0].Stem, nfo.FileStem(targets[0].Code)) > 0)
}

func (s *Service) targets(_ context.Context, _ int, code string) ([]subtitlemeta.Target, error) {
	return s.exportMovieTargets(code), nil
}

// exportMovieTargets returns all exported .strm targets under EmbyMovieDir(code),
// supporting both single-file and multi-part (-cd1/-cd2) cloud exports.
func (s *Service) exportMovieTargets(code string) []subtitlemeta.Target {
	if s.exportDir == nil {
		return nil
	}
	base := s.exportDir()
	if base == "" {
		return nil
	}
	dir := export.EmbyMovieDir(base, code)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var stems []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.EqualFold(filepath.Ext(entry.Name()), ".strm") || !export.GeneratedExportName(entry.Name(), nfo.FileStem(code)) {
			continue
		}
		stems = append(stems, strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name())))
	}
	if len(stems) == 0 {
		return nil
	}
	sort.Strings(stems)
	out := make([]subtitlemeta.Target, len(stems))
	for i, stem := range stems {
		out[i] = subtitlemeta.Target{Dir: dir, Stem: stem, Code: code}
	}
	if len(out) == 1 && out[0].Stem == nfo.FileStem(code) {
		out[0].Code = ""
	}
	return out
}

// Only a subtitle with an explicit, matching part may accompany a disc.
func (s *Service) exportTarget(code, name string) (subtitlemeta.Target, bool) {
	targets := s.exportMovieTargets(code)
	if len(targets) == 0 {
		return subtitlemeta.Target{}, false
	}
	if !discTargets(targets) {
		return targets[0], subtitlePartNumber(name, code) == 0
	}
	part := subtitlePartNumber(name, code)
	for _, target := range targets {
		if part != 0 && part == subtitlePartNumber(target.Stem, code) {
			return target, true
		}
	}
	return subtitlemeta.Target{}, false
}
