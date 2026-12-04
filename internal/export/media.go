package export

import (
	"bytes"
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ppxb/miyabi/internal/atomicfile"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/nfo"
	"github.com/ppxb/miyabi/internal/pan"
)

// WriteMedia writes artwork, NFO, then STRM files and reports whether any output changed.
// Compare each output independently so repairing one missing sidecar does not
// touch complete files or trigger unnecessary media-server file events.
func WriteMedia(cfg Config, code string, doc nfo.Movie, videos []pan.File, poster, fanart []byte) (bool, error) {
	if err := cfg.Validate(); err != nil {
		return false, err
	}
	stem := nfo.FileStem(code)
	destDir := EmbyMovieDir(cfg.EmbyDir, code)
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return false, fmt.Errorf("create emby directory %s: %w", destDir, err)
	}
	writer := mediaWriter{dir: destDir}

	// Ensure videos are sorted deterministically
	sortFiles(videos)

	// 1. Write poster and fanart FIRST
	posterName, fanartName := "poster.jpg", "fanart.jpg"
	if len(poster) > 0 {
		if err := writer.write(posterName, poster); err != nil {
			return writer.changed, fmt.Errorf("write poster: %w", err)
		}
	}
	if len(fanart) > 0 {
		if err := writer.write(fanartName, fanart); err != nil {
			return writer.changed, fmt.Errorf("write fanart: %w", err)
		}
	}

	// 2. Write NFO file SECOND
	nfoName := stem + ".nfo"
	doc.Thumbs = []nfo.Thumb{{Aspect: "poster", Path: posterName}}
	doc.Fanart = fanartName
	nfoBody, err := nfo.Encode(doc)
	if err != nil {
		return writer.changed, fmt.Errorf("encode nfo: %w", err)
	}
	if err := writer.write(nfoName, nfoBody); err != nil {
		return writer.changed, fmt.Errorf("write nfo file: %w", err)
	}

	// Publish links after metadata for the combined export.
	expectedSTRMs, err := writer.writeSTRM(cfg, stem, videos)
	if err != nil {
		return writer.changed, err
	}

	// Clean up obsolete .strm files belonging to this movie
	entries, err := os.ReadDir(destDir)
	if err != nil {
		return writer.changed, err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasSuffix(name, ".strm") && strings.HasPrefix(name, stem) && !expectedSTRMs[name] {
			if err := os.Remove(filepath.Join(destDir, name)); err != nil {
				return writer.changed, err
			}
			writer.changed = true
		}
	}

	return writer.changed, nil
}

// WriteSTRM publishes playback links for indexed videos before metadata is available.
func WriteSTRM(cfg Config, code string, videos []pan.File) (bool, error) {
	if err := cfg.Validate(); err != nil {
		return false, err
	}
	writer := mediaWriter{dir: EmbyMovieDir(cfg.EmbyDir, code)}
	if err := os.MkdirAll(writer.dir, 0755); err != nil {
		return false, err
	}
	sortFiles(videos)
	_, err := writer.writeSTRM(cfg, nfo.FileStem(code), videos)
	return writer.changed, err
}

type mediaWriter struct {
	dir     string
	changed bool
}

func (w *mediaWriter) write(name string, body []byte) error {
	path := filepath.Join(w.dir, name)
	before, err := os.ReadFile(path)
	if err == nil && bytes.Equal(before, body) {
		return nil
	}
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := atomicfile.WriteFile(path, body, 0o644); err != nil {
		return err
	}
	w.changed = true
	return nil
}

func (w *mediaWriter) writeSTRM(cfg Config, stem string, videos []pan.File) (map[string]bool, error) {
	expectedSTRMs := make(map[string]bool)
	// Reserve explicit disc numbers first. A legacy unnumbered first video must
	// not take cd2 when a later scan adds a separately staged second disc.
	discs := make([]int, len(videos))
	used := make(map[int]bool)
	for i, v := range videos {
		if disc := domain.ExplicitDiscNumber(v.Name, stem); disc != 0 && !used[disc] {
			discs[i] = disc
			used[disc] = true
		}
	}
	next := 1
	for i, v := range videos {
		name := stem
		disc := discs[i]
		if disc == 0 && len(videos) > 1 {
			for used[next] {
				next++
			}
			disc = next
			next++
		}
		if disc != 0 {
			name = fmt.Sprintf("%s-cd%d", stem, disc)
		}
		strmName := name + ".strm"
		expectedSTRMs[strmName] = true
		if err := w.write(strmName, STRMContent(cfg.PublicURL, v.ID, cfg.STRMToken)); err != nil {
			return nil, fmt.Errorf("write strm file: %w", err)
		}
	}

	return expectedSTRMs, nil
}

// naturalCompare compares two strings using natural numeric order (e.g. "cd2" < "cd10").
func naturalCompare(a, b string) int {
	aLower, bLower := strings.ToLower(a), strings.ToLower(b)
	i, j := 0, 0
	for i < len(aLower) && j < len(bLower) {
		if isDigit(aLower[i]) && isDigit(bLower[j]) {
			startA, startB := i, j
			for i < len(aLower) && isDigit(aLower[i]) {
				i++
			}
			for j < len(bLower) && isDigit(bLower[j]) {
				j++
			}
			numA := strings.TrimLeft(aLower[startA:i], "0")
			numB := strings.TrimLeft(bLower[startB:j], "0")
			if len(numA) != len(numB) {
				return cmp.Compare(len(numA), len(numB))
			}
			if c := cmp.Compare(numA, numB); c != 0 {
				return c
			}
			continue
		}
		if aLower[i] != bLower[j] {
			return cmp.Compare(aLower[i], bLower[j])
		}
		i++
		j++
	}
	return cmp.Compare(len(aLower)-i, len(bLower)-j)
}

func isDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

// sortFiles sorts video files by Name using natural sort order.
func sortFiles(videos []pan.File) {
	slices.SortFunc(videos, func(a, b pan.File) int {
		if c := naturalCompare(a.Name, b.Name); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
}
