package subtitle

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ppxb/miyabi/internal/domain"
	subtitlemeta "github.com/ppxb/miyabi/internal/domain/subtitle"
	"github.com/ppxb/miyabi/internal/ent/file"
)

// ConfigureLocalRoots limits writes to enabled local sources, using container paths.
func (s *Service) ConfigureLocalRoots(roots func(context.Context) ([]string, error)) {
	s.localRoots = roots
}

func (s *Service) targets(ctx context.Context, movieID int, code string) ([]subtitlemeta.Target, error) {
	if s.localRoots != nil {
		roots, err := s.localRoots(ctx)
		if err != nil {
			return nil, err
		}
		records, err := s.db.File.Query().Where(file.MovieIDEQ(movieID), file.AccountIDEQ(domain.LocalAccountID)).All(ctx)
		if err != nil {
			return nil, err
		}
		var paths []string
		for _, record := range records {
			path, err := filepath.EvalSymlinks(record.Path)
			if err != nil {
				continue
			}
			for _, root := range roots {
				real, err := filepath.EvalSymlinks(root)
				if err != nil {
					continue
				}
				rel, err := filepath.Rel(real, path)
				if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
					paths = append(paths, path)
					break
				}
			}
		}
		if len(paths) > 1 {
			return nil, nil
		} // A whole-movie track cannot be assigned to individual parts.
		if len(paths) == 1 {
			p := paths[0]
			return []subtitlemeta.Target{{Dir: filepath.Dir(p), Stem: strings.TrimSuffix(filepath.Base(p), filepath.Ext(p)), Code: code}}, nil
		}
		if len(records) > 0 {
			return nil, nil
		}
	}
	if dir := s.exportMovieDir(code); dir != "" {
		return []subtitlemeta.Target{{Dir: dir, Stem: code}}, nil
	}
	return nil, nil
}

func copySubtitle(source, destination string) error {
	if source == destination || sameContent(source, destination) {
		return nil
	}
	if _, err := os.Lstat(destination); err == nil {
		if validSubtitle(destination, subtitlemeta.Format(filepath.Ext(destination))) {
			return fmt.Errorf("字幕目标已存在，保留原文件: %s", destination)
		}
		// Keep invalid files for inspection instead of overwriting user data.
		if err := os.Rename(destination, destination+".invalid-"+fmt.Sprint(time.Now().UnixNano())); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return copyFile(source, destination)
}
