package export

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/ppxb/miyabi/internal/atomicfile"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/nfo"
)

// WriteLocalSidecars writes metadata beside existing media without creating,
// renaming or removing media files. Shared folders use per-file artwork names.
// Returned directories changed and should be refreshed by the media server.
func WriteLocalSidecars(paths []string, doc nfo.Movie, poster, fanart []byte) ([]string, error) {
	changed := make(map[string]bool)
	for _, path := range paths {
		dir := filepath.Dir(path)
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		stem := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
		shared := false
		for _, entry := range entries {
			if strings.EqualFold(filepath.Ext(entry.Name()), ".nfo") &&
				!strings.EqualFold(entry.Name(), stem+".nfo") {
				shared = true
			}
			if !entry.IsDir() && entry.Name() != filepath.Base(path) &&
				domain.IsMedia(entry.Name()) {
				shared = true
			}
		}
		posterName, fanartName := "poster.jpg", "fanart.jpg"
		if shared {
			posterName, fanartName = stem+"-poster.jpg", stem+"-fanart.jpg"
		}
		localDoc := doc
		localDoc.Thumbs = []nfo.Thumb{{Aspect: "poster", Path: posterName}}
		localDoc.Fanart = fanartName
		body, err := nfo.Encode(localDoc)
		if err != nil {
			return nil, fmt.Errorf("encode local NFO: %w", err)
		}
		for _, output := range []struct {
			name string
			body []byte
		}{{posterName, poster}, {fanartName, fanart}, {stem + ".nfo", body}} {
			if len(output.body) == 0 {
				continue
			}
			dest := filepath.Join(dir, output.name)
			before, err := os.ReadFile(dest)
			if err == nil && bytes.Equal(before, output.body) {
				continue
			}
			if err != nil && !os.IsNotExist(err) {
				return nil, err
			}
			if err := atomicfile.WriteFile(dest, output.body, 0o644); err != nil {
				return nil, err
			}
			changed[dir] = true
		}
	}
	dirs := make([]string, 0, len(changed))
	for dir := range changed {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)
	return dirs, nil
}
