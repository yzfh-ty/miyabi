package javdb

import (
	"strings"
	"testing"

	"github.com/ppxb/miyabi/internal/domain"
	"golang.org/x/net/html"
)

func TestMagnetsFromWire(t *testing.T) {
	got := magnetsFromWire([]wireMagnet{
		{Hash: "ABCDEF0123456789ABCDEF0123456789ABCDEF01", Name: "sub", SizeMiB: 1024, CNSub: true, FilesCount: 1, CreatedAt: "2026-08-01"},
		{Hash: "", Name: "ignored"},
		{Hash: "0000000000000000000000000000000000000002", Name: "hd", SizeMiB: 16384, HD: true, FilesCount: 2},
	})
	if len(got) != 2 {
		t.Fatalf("len=%d %+v", len(got), got)
	}
	if got[0].Hash != "abcdef0123456789abcdef0123456789abcdef01" || got[0].Size != int64(1024)<<20 ||
		!got[0].HasSubtitle || len(got[0].Sources) != 1 || got[0].Sources[0] != domain.MagnetSourceJavDB {
		t.Fatalf("first=%+v", got[0])
	}
	if !got[1].HD || got[1].Size != int64(16384)<<20 {
		t.Fatalf("second=%+v", got[1])
	}
}

func TestWebMagnets(t *testing.T) {
	document, err := html.Parse(strings.NewReader(`
<div class="magnet-links">
  <div class="item odd" data-size="5236" data-files="2" data-date="20261204">
    <div class="magnet-name">
      <a href="magnet:?xt=urn:btih:5E88C346525CDB57DD5DA8D58D9B725FF09C27AE&amp;dn=fixture">
        <span class="name">DSOD-131-LTX</span>
        <div class="tags"><span class="tag">高清</span><span class="tag">字幕</span></div>
      </a>
    </div>
  </div>
  <div class="item" data-size="1" data-files="1">
    <div class="magnet-name">
      <a href="magnet:?xt=urn:btih:0000000000000000000000000000000000000002"><span class="name">second</span></a>
    </div>
  </div>
</div>`))
	if err != nil {
		t.Fatal(err)
	}

	magnets := webMagnets(document)
	if len(magnets) != 2 {
		t.Fatalf("len=%d %+v", len(magnets), magnets)
	}
	first := magnets[0]
	if first.Hash != "5e88c346525cdb57dd5da8d58d9b725ff09c27ae" || first.Name != "DSOD-131-LTX" ||
		first.Size != int64(5236)<<20 || first.FilesCount != 2 || first.CreatedAt != "2026-12-04" ||
		!first.HasSubtitle || !first.HD || len(first.Tags) != 2 ||
		len(first.Sources) != 1 || first.Sources[0] != domain.MagnetSourceJavDB {
		t.Fatalf("first=%+v", first)
	}
	if magnets[1].Hash != "0000000000000000000000000000000000000002" || magnets[1].Size != 1<<20 {
		t.Fatalf("second=%+v", magnets[1])
	}
}
