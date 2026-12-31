package subtitle

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	subtitlemeta "github.com/ppxb/miyabi/internal/domain/subtitle"
)

func exportFixture(t *testing.T, f subtitleFixture, names ...string) string {
	t.Helper()
	if len(names) == 0 {
		names = []string{"ABP-123.strm"}
	}
	dir := filepath.Join(f.export, "Miyabi", "ABP", "ABP-123")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("http://miyabi:8080/api/strm/play/"+name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}
func cnCandidate(path string, lang subtitlemeta.Language) Candidate {
	return Candidate{Provider: "test", Name: "ABP-123", URL: publicHost + path, Format: "srt", Language: lang}
}
func TestAutoChinesePrefersSimplifiedThenTraditional(t *testing.T) {
	for _, onlyTW := range []bool{false, true} {
		t.Run(map[bool]string{false: "simplified", true: "traditional fallback"}[onlyTW], func(t *testing.T) {
			candidates := []Candidate{cnCandidate("/tw.srt", subtitlemeta.LangTraditionalChinese)}
			if !onlyTW {
				candidates = append(candidates, cnCandidate("/cn.srt", subtitlemeta.LangSimplifiedChinese))
			}
			f := newSubtitleFixture(t, map[string]string{"/cn.srt": simplifiedSRT, "/tw.srt": traditionalSRT}, candidates...)
			dir := exportFixture(t, f, "ABP-123.strm")
			result, err := f.service.EnsureChinese(t.Context(), f.movieID)
			if err != nil || result.Status != "downloaded" {
				t.Fatalf("%+v %v", result, err)
			}
			lang := "zh-CN"
			if onlyTW {
				lang = "zh-TW"
			}
			if !validSubtitle(filepath.Join(dir, "ABP-123."+lang+".srt"), "srt") {
				t.Fatal("subtitle not saved beside exported STRM")
			}
			body, _ := os.ReadFile(filepath.Join(dir, "ABP-123.strm"))
			if string(body) != "http://miyabi:8080/api/strm/play/ABP-123.strm" {
				t.Fatal("STRM changed")
			}
			result, err = f.service.EnsureChinese(t.Context(), f.movieID)
			if err != nil || result.Status != "existing" {
				t.Fatalf("repeat: %+v %v", result, err)
			}
		})
	}
}
func TestAutoChineseKeepsExistingAndSkipsParts(t *testing.T) {
	f := newSubtitleFixture(t, nil)
	dir := exportFixture(t, f, "ABP-123.strm")
	os.WriteFile(filepath.Join(dir, "ABP-123.zh-TW.srt"), []byte(traditionalSRT), 0o600)
	result, err := f.service.EnsureChinese(t.Context(), f.movieID)
	if err != nil || result.Status != "existing" {
		t.Fatalf("existing: %+v %v", result, err)
	}
	f2 := newSubtitleFixture(t, nil, cnCandidate("/cn.srt", subtitlemeta.LangSimplifiedChinese))
	exportFixture(t, f2, "ABP-123-cd1.strm", "ABP-123-cd2.strm")
	result, err = f2.service.EnsureChinese(t.Context(), f2.movieID)
	if err != nil || result.Status != "skipped" {
		t.Fatalf("parts: %+v %v", result, err)
	}
}

type brokenProvider struct{}

func (brokenProvider) Search(context.Context, string) ([]Candidate, error) {
	return nil, errors.New("network unavailable")
}
func TestAutoChineseRecordsNetworkFailure(t *testing.T) {
	f := newSubtitleFixture(t, nil)
	exportFixture(t, f, "ABP-123.strm")
	f.service.finder.providers = []Provider{brokenProvider{}}
	result, err := f.service.EnsureChinese(t.Context(), f.movieID)
	if err == nil || result.Status != "error" {
		t.Fatalf("%+v %v", result, err)
	}
	saved, err := f.service.AutoStatus(t.Context(), f.movieID)
	if err != nil || saved.Status != "error" || !saved.RetryAt.IsZero() {
		t.Fatalf("status: %+v %v", saved, err)
	}
}
func TestCatDownloadAllowsOnlyProviderSRT(t *testing.T) {
	for _, u := range []string{"http://subtitlecat.com/subs/1/a.srt", "https://subtitlecat.com.evil.test/subs/1/a.srt", "https://subtitlecat.com:999/subs/1/a.srt", "https://subtitlecat.com/api/a.srt", "https://user@subtitlecat.com/subs/1/a.srt"} {
		if trustedCatURL(u) {
			t.Fatal("accepted", u)
		}
	}
	f := NewFinder(nil)
	f.catClient.Transport = subtitleTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(simplifiedSRT)), Header: make(http.Header), Request: r}, nil
	})
	body, lang, err := f.Download(t.Context(), Candidate{URL: "https://subtitlecat.com/subs/1/ABP-123.ja-zh-CN.srt", Format: "srt", Language: subtitlemeta.LangSimplifiedChinese})
	if err != nil || len(body) == 0 || lang != subtitlemeta.LangSimplifiedChinese {
		t.Fatalf("%s %v", lang, err)
	}
}

func TestAutoRepairsMissingSubtitleRecord(t *testing.T) {
	f := newSubtitleFixture(t, map[string]string{"/cn.srt": simplifiedSRT}, cnCandidate("/cn.srt", subtitlemeta.LangSimplifiedChinese))
	dir := exportFixture(t, f, "ABP-123.strm")
	f.db.Subtitle.Create().SetMovieID(f.movieID).SetName("missing.zh-CN.srt").SetLanguage("zh-CN").SetFormat("srt").SetVersionTag("standard").SetSource("local").SetStoragePath(filepath.Join(dir, "missing.srt")).SaveX(t.Context())
	result, err := f.service.EnsureChinese(t.Context(), f.movieID)
	if err != nil || result.Status != "downloaded" {
		t.Fatalf("repair: %+v %v", result, err)
	}
	if f.db.Subtitle.Query().CountX(t.Context()) != 1 {
		t.Fatal("stale record duplicated")
	}
}

func TestUntaggedJapaneseIsNotChinese(t *testing.T) {
	if hasChineseText("今日は良い天気です") {
		t.Fatal("Japanese counted as Chinese")
	}
	if !hasChineseText("這是一個關於開發的問題") {
		t.Fatal("Traditional Chinese rejected")
	}
}

func TestSubtitleEventsDoNotSearchPeriodically(t *testing.T) {
	f := newSubtitleFixture(t, nil)
	exportFixture(t, f, "ABP-123.strm")
	f.db.Movie.UpdateOneID(f.movieID).SetScrapeStatus("done").ExecX(t.Context())
	if err := f.service.checkLocal(t.Context()); err != nil {
		t.Fatal(err)
	}
	initial, _ := f.service.AutoStatus(t.Context(), f.movieID)
	if !initial.CheckedAt.IsZero() {
		t.Fatal("startup searched existing movie without event")
	}
	if err := f.service.QueueLocal(t.Context(), f.movieID, false); err != nil {
		t.Fatal(err)
	}
	if err := f.service.checkLocal(t.Context()); err != nil {
		t.Fatal(err)
	}
	first, _ := f.service.AutoStatus(t.Context(), f.movieID)
	if first.CheckedAt.IsZero() || first.Status != "not_found" {
		t.Fatalf("first event: %+v", first)
	}
	f.service.QueueLocal(t.Context(), f.movieID, false)
	if err := f.service.checkLocal(t.Context()); err != nil {
		t.Fatal(err)
	}
	second, _ := f.service.AutoStatus(t.Context(), f.movieID)
	if !second.CheckedAt.Equal(first.CheckedAt) {
		t.Fatal("normal scan repeated subtitle search")
	}
	f.service.QueueLocal(t.Context(), f.movieID, true)
	if err := f.service.checkLocal(t.Context()); err != nil {
		t.Fatal(err)
	}
	third, _ := f.service.AutoStatus(t.Context(), f.movieID)
	if third.CheckedAt.Equal(first.CheckedAt) {
		t.Fatal("rebuild did not trigger subtitle search")
	}
}

func TestAutoChineseMultiPartDownloadsMatchingPartSubtitles(t *testing.T) {
	cd1 := Candidate{Provider: "test", Name: "ABP-123-cd1", URL: publicHost + "/cd1.srt", Format: "srt", Language: subtitlemeta.LangSimplifiedChinese}
	cd2 := Candidate{Provider: "test", Name: "ABP-123-cd2", URL: publicHost + "/cd2.srt", Format: "srt", Language: subtitlemeta.LangTraditionalChinese}
	f := newSubtitleFixture(t, map[string]string{"/cd1.srt": simplifiedSRT, "/cd2.srt": traditionalSRT}, cd1, cd2)
	dir := exportFixture(t, f, "ABP-123-cd1.strm", "ABP-123-cd2.strm")

	result, err := f.service.EnsureChinese(t.Context(), f.movieID)
	if err != nil || result.Status != "downloaded" {
		t.Fatalf("multi-part download = %+v, %v", result, err)
	}
	if !validSubtitle(filepath.Join(dir, "ABP-123-cd1.zh-CN.srt"), "srt") {
		t.Fatal("cd1 simplified Chinese subtitle missing")
	}
	if !validSubtitle(filepath.Join(dir, "ABP-123-cd2.zh-TW.srt"), "srt") {
		t.Fatal("cd2 traditional Chinese subtitle missing")
	}
	// Primary copies must survive removal of the Emby export directory and be
	// restored cleanly by SyncExport.
	if err := os.Remove(filepath.Join(dir, "ABP-123-cd1.zh-CN.srt")); err != nil {
		t.Fatal(err)
	}
	if err := f.service.SyncExport(t.Context(), f.movieID); err != nil {
		t.Fatalf("SyncExport after removal: %v", err)
	}
	if !validSubtitle(filepath.Join(dir, "ABP-123-cd1.zh-CN.srt"), "srt") {
		t.Fatal("cd1 subtitle was not restored from primary copy by SyncExport")
	}
	// Manually saving a part-2 zh-CN track must not conflict with part-1 zh-CN.
	if _, err := f.service.Save(t.Context(), f.movieID, Offer{
		Provider: "test", Name: "ABP-123-cd2", URL: publicHost + "/cd1.srt", Format: "srt", Language: "zh-CN",
	}); err != nil {
		t.Fatalf("manual part-2 zh-CN save conflicted with part-1: %v", err)
	}
	if !validSubtitle(filepath.Join(dir, "ABP-123-cd2.zh-CN.srt"), "srt") {
		t.Fatal("manual part-2 zh-CN subtitle not exported")
	}
	repeat, err := f.service.EnsureChinese(t.Context(), f.movieID)
	if err != nil || repeat.Status != "existing" {
		t.Fatalf("multi-part repeat = %+v, %v", repeat, err)
	}
	// Manual whole-movie Save on a multi-part movie must not duplicate across every disc.
	if _, err := f.service.Save(t.Context(), f.movieID, Offer{
		Provider: "test", Name: "ABP-123", URL: publicHost + "/cd1.srt", Format: "srt", Language: "zh-CN", Version: "uncensored",
	}); err != nil {
		t.Fatalf("manual save: %v", err)
	}
	for _, unexpected := range []string{"ABP-123-cd1.uncensored.zh-CN.srt", "ABP-123-cd2.uncensored.zh-CN.srt"} {
		if _, err := os.Stat(filepath.Join(dir, unexpected)); !os.IsNotExist(err) {
			t.Fatalf("whole-movie Save polluted multi-part disc %s", unexpected)
		}
	}
}

func TestSubtitlePartNumberHandlesEdgeCases(t *testing.T) {
	cases := []struct {
		name string
		want int
	}{
		{"CARIB-012345-001.zh-CN.srt", 0},
		{"1PON-012345_001.srt", 0},
		{"HEYDOUGA-4017-001.srt", 0},
		{"FC2-PPV-1234567.srt", 0},
		{"ABP-123-A [简体].srt", 1},
		{"ABP-123-B.zh-TW.srt", 2},
		{"ABP-123-cd1.srt", 1},
		{"ABP-123-02.zh-CN.srt", 2},
		{"ABP-123 part 3.ass", 3},
	}
	for _, tc := range cases {
		if got := subtitlePartNumber(tc.name, ""); got != tc.want {
			t.Errorf("subtitlePartNumber(%q) = %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestAutoChineseSupportsCloudExportedSTRMDirectory(t *testing.T) {
	f := newSubtitleFixture(t, map[string]string{"/cn.srt": simplifiedSRT}, cnCandidate("/cn.srt", subtitlemeta.LangSimplifiedChinese))
	exportDir := filepath.Join(f.export, "Miyabi", "ABP", "ABP-123")
	if err := os.MkdirAll(exportDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(exportDir, "ABP-123.strm"), []byte("http://miyabi:8080/api/strm/play/fid-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := f.service.EnsureChinese(t.Context(), f.movieID)
	if err != nil || result.Status != "downloaded" {
		t.Fatalf("cloud export auto subtitle = %+v, %v", result, err)
	}
	if !validSubtitle(filepath.Join(exportDir, "ABP-123.zh-CN.srt"), "srt") {
		t.Fatal("Chinese subtitle not exported beside cloud .strm")
	}
}

func TestPartTrackCannotReplaceSingleMovieSubtitle(t *testing.T) {
	f := newSubtitleFixture(t, map[string]string{"/cn.srt": simplifiedSRT})
	dir := exportFixture(t, f, "ABP-123.strm", "Unrelated.strm")
	ctx := t.Context()
	name := filepath.Join(dir, "ABP-123.zh-CN.srt")
	if err := os.WriteFile(name, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	track, err := f.service.Save(ctx, f.movieID, Offer{Provider: "test", Name: "ABP-123-cd2", URL: publicHost + "/cn.srt", Format: "srt", Language: "zh-CN"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.SyncExport(ctx, f.movieID); err != nil {
		t.Fatal(err)
	}
	if err := f.service.Delete(ctx, f.movieID, track.ID); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(name); err != nil || string(data) != "original" {
		t.Fatal("part track touched single movie subtitle", err)
	}
}
