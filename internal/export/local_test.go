package export

import (
	"github.com/ppxb/miyabi/internal/nfo"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteLocalSidecarsPreservesSTRMAndIsIdempotent(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "SNOS-462.LTX.strm")
	original := []byte("http://moviepilot/redirect?pickcode=original\n")
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	doc := nfo.Movie{Code: "SNOS-462", Title: "Title"}
	dirs, err := WriteLocalSidecars([]string{path}, doc, []byte("poster"), []byte("fanart"))
	if err != nil || len(dirs) != 1 {
		t.Fatalf("write: %v %v", dirs, err)
	}
	for _, name := range []string{"SNOS-462.LTX.nfo", "poster.jpg", "fanart.jpg"} {
		if _, err := os.Stat(filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	before, err := os.Stat(filepath.Join(root, "SNOS-462.LTX.nfo"))
	if err != nil {
		t.Fatal(err)
	}
	dirs, err = WriteLocalSidecars([]string{path}, doc, []byte("poster"), []byte("fanart"))
	if err != nil || len(dirs) != 0 {
		t.Fatalf("repeat: %v %v", dirs, err)
	}
	after, _ := os.Stat(filepath.Join(root, "SNOS-462.LTX.nfo"))
	if !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("unchanged NFO rewritten")
	}
	body, err := os.ReadFile(path)
	if err != nil || string(body) != string(original) {
		t.Fatal("STRM modified")
	}
}

func TestWriteLocalSidecarsSharedDirectory(t *testing.T) {
	root := t.TempDir()
	for _, code := range []string{"ABP-123", "IPX-456"} {
		if err := os.WriteFile(filepath.Join(root, code+".strm"), []byte("https://example/video"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, code := range []string{"ABP-123", "IPX-456"} {
		_, err := WriteLocalSidecars([]string{filepath.Join(root, code+".strm")}, nfo.Movie{Code: code}, []byte(code), []byte(code))
		if err != nil {
			t.Fatal(err)
		}
		body, err := os.ReadFile(filepath.Join(root, code+"-poster.jpg"))
		if err != nil || string(body) != code {
			t.Fatal("shared artwork overwritten")
		}
	}
}
