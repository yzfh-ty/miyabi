package scan

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/drive"
	"github.com/ppxb/miyabi/internal/pan"
	"github.com/ppxb/miyabi/internal/tasks"
)

// Drive transports already throttle every page request, so the walker must not
// add a second delay unless a caller explicitly opts in.
func TestScannerPacingIsOptIn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		if scanner := New(nil, nil, nil, nil, nil, nil); scanner.pace != nil {
			t.Fatal("scanner paces pages by default; the transport already throttles")
		}
		start := time.Now()
		if err := DefaultPacing(t.Context()); err != nil {
			t.Fatal(err)
		}
		if !time.Now().After(start) {
			t.Fatal("DefaultPacing did not throttle")
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := DefaultPacing(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("pacing cancellation: %v", err)
		}
		deadline, stop := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer stop()
		if err := DefaultPacing(deadline); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("pacing deadline: %v", err)
		}
		fast := New(nil, nil, nil, nil, nil, func(context.Context) error { return nil })
		start = time.Now()
		if err := fast.pace(t.Context()); err != nil || time.Now() != start {
			t.Fatalf("explicit pacing override: %v", err)
		}
	})
}

type changingPages struct {
	drive.Session
	firstPages  int
	neverStable bool
	source      domain.LibrarySource
}

func (s *changingPages) List(_ context.Context, _ string, offset int) (pan.FilePage, error) {
	total := 2
	if offset == 0 {
		s.firstPages++
	} else if s.firstPages == 1 || s.neverStable {
		total = 3
	}
	id := "v1"
	if offset != 0 {
		id = "v2"
	}
	return pan.FilePage{Path: []pan.Directory{{ID: s.source.Directory.ID}}, Total: total, HasMore: offset == 0, Files: []pan.File{{ID: id, Name: "note.txt"}}}, nil
}
func TestDirectoryRetryDiscardsPartialEntries(t *testing.T) {
	for _, unstable := range []bool{false, true} {
		r := reconcileFixture(t, 0, 0)
		sess := &changingPages{source: r.payload.Source, neverStable: unstable}
		r.session = sess
		r.seen = map[string]bool{}
		err := r.indexDirectory(t.Context(), Directory{ID: r.payload.Source.Directory.ID, Path: "/Movies"})
		if unstable != errors.Is(err, drive.ErrDirectoryIncomplete) || sess.firstPages != 2 || !r.payload.DirectoryRetried {
			t.Fatal(err, sess.firstPages, r.payload.DirectoryRetried)
		}
		row := r.scanner.db.Task.GetX(t.Context(), r.taskID)
		saved, e := tasks.DecodePayload[domain.ScanPayload](row.Payload)
		if e != nil || !saved.DirectoryRetried {
			t.Fatal("unstable scan marker missing from checkpoint")
		}
		if !unstable && (len(r.seen) != 2 || r.payload.Scan.FilesScanned != 2) {
			t.Fatal("partial page was counted twice")
		}
	}
}

type flatSessionStub struct {
	drive.Session
	source    domain.LibrarySource
	flatErr   error
	flatDirs  []pan.File
	flatFiles []pan.File
	flatCalls int
	listCalls int
}

func (s *flatSessionStub) Source() domain.LibrarySource { return s.source }

func (s *flatSessionStub) ListFlat(_ context.Context, dirID string, _ int, dirsOnly bool) (pan.FilePage, error) {
	s.flatCalls++
	if s.flatErr != nil {
		return pan.FilePage{}, s.flatErr
	}
	files := s.flatFiles
	if dirsOnly {
		files = s.flatDirs
	}
	return pan.FilePage{
		Files: files,
		Path:  []pan.Directory{{ID: "0", Name: "根目录"}, {ID: dirID, Name: "Movies"}},
		Total: len(files),
	}, nil
}

func (s *flatSessionStub) List(_ context.Context, dirID string, _ int) (pan.FilePage, error) {
	s.listCalls++
	return pan.FilePage{
		Path: []pan.Directory{{ID: "0", Name: "根目录"}, {ID: dirID, Name: "Movies"}},
	}, nil
}

func TestWalkFlatReconstructsSubtreeAndFallsBackOnError(t *testing.T) {
	// Case 1: flat walk reconstructs multi-level directory tree and indexes without per-dir List calls.
	r := reconcileFixture(t, 0, 0)
	rootID := r.payload.Source.Directory.ID
	sess := &flatSessionStub{
		source: r.payload.Source,
		flatDirs: []pan.File{
			{ID: "sub-1", ParentID: rootID, Name: "ABC", IsDirectory: true},
			{ID: "sub-2", ParentID: "sub-1", Name: "ABC-001", IsDirectory: true},
		},
		flatFiles: []pan.File{},
	}
	r.session = sess
	r.seen = map[string]bool{rootID: true}
	r.codes = map[string]bool{}
	start := Directory{ID: rootID, Path: "/Movies"}
	if err := r.walkFlat(t.Context(), sess, start); err != nil {
		t.Fatalf("walkFlat failed: %v", err)
	}
	if sess.flatCalls != 2 || sess.listCalls != 0 {
		t.Fatalf("expected 2 flat calls and 0 per-dir list calls, got flat=%d list=%d", sess.flatCalls, sess.listCalls)
	}
	if r.payload.Scan.DirectoriesDiscovered != 3 || r.payload.Scan.DirectoriesScanned != 3 {
		t.Fatalf("unexpected scan counts: %+v", r.payload.Scan)
	}
	if len(r.directories) != 3 || r.directories[2].Path != "/Movies/ABC/ABC-001" {
		t.Fatalf("unexpected reconstructed directories: %+v", r.directories)
	}

	// Case 2: upstream flat error (e.g. natural-sort 20130827) returns errFlatFallback.
	r2 := reconcileFixture(t, 0, 0)
	failSess := &flatSessionStub{source: r2.payload.Source, flatErr: errors.New("115 directory requires natural-sort endpoint")}
	r2.session = failSess
	r2.seen = map[string]bool{r2.payload.Source.Directory.ID: true}
	r2.codes = map[string]bool{}
	if err := r2.walkFlat(t.Context(), failSess, Directory{ID: r2.payload.Source.Directory.ID, Path: "/Movies"}); !errors.Is(err, errFlatFallback) {
		t.Fatalf("expected errFlatFallback, got %v", err)
	}
}
