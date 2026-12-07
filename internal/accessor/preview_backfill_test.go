package accessor

import (
	"errors"
	"image"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// backfillFixture is an uploads and a thumbnails directory holding one meme.
type backfillFixture struct {
	uploadDir, previewDir string
	meme                  Meme
}

func newVideoBackfillFixture(t *testing.T) backfillFixture {
	t.Helper()
	f := backfillFixture{uploadDir: t.TempDir(), previewDir: t.TempDir()}
	f.meme = Meme{StoredName: "clip.mp4", ContentType: "video/mp4", FilePath: "/uploads/clip.mp4"}
	if err := os.WriteFile(filepath.Join(f.uploadDir, "clip.mp4"), []byte("not really an mp4"), 0o600); err != nil {
		t.Fatal(err)
	}
	ResetPreviewPathCache()
	return f
}

func (f backfillFixture) thumbnail() string {
	return filepath.Join(f.previewDir, thumbnailFileName(f.meme.StoredName))
}

func (f backfillFixture) run(t *testing.T) (previewAssetResult, error) {
	t.Helper()
	return backfillPreviewAsset(f.uploadDir, f.previewDir, &f.meme)
}

func (f backfillFixture) failureRecorded() bool {
	_, err := os.Stat(previewFailurePath(f.previewDir, f.meme.StoredName))
	return err == nil
}

// Posters made before they shrank are rendered again, at background priority,
// and replaced in place with a new modification time.
func TestBackfillShrinksAnOversizedPoster(t *testing.T) {
	f := newVideoBackfillFixture(t)
	if err := writeFrame(f.thumbnail(), 640, 1138); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(f.thumbnail(), old, old); err != nil {
		t.Fatal(err)
	}
	calls := useFakeFFmpeg(t, func(call fakeFFmpegCall) error { return writeFrame(call.output(), 480, 853) })

	result, err := f.run(t)
	if err != nil || result != previewAssetResized {
		t.Fatalf("result = %q, err = %v; want resized", result, err)
	}
	if got := jpegSize(t, f.thumbnail()); got != image.Pt(480, 853) {
		t.Fatalf("poster is %v, want 480x853", got)
	}
	if info, err := os.Stat(f.thumbnail()); err != nil || !info.ModTime().After(old) {
		t.Fatalf("poster modification time did not move on (err %v)", err)
	}
	if len(*calls) != 1 || (*calls)[0].priority != mediaPriorityBackground {
		t.Fatalf("ffmpeg calls = %+v, want one at background priority", *calls)
	}
	if entries, _ := os.ReadDir(f.previewDir); len(entries) != 1 {
		t.Fatalf("thumbnails directory holds %d entries, want only the poster", len(entries))
	}

	// The next boot finds it within bounds and runs nothing.
	if result, err := f.run(t); err != nil || result != previewAssetAlreadyExists || len(*calls) != 1 {
		t.Fatalf("second pass = %q, err = %v, %d ffmpeg calls; want already_exists and no new call", result, err, len(*calls))
	}
}

func TestBackfillMakesMissingPosters(t *testing.T) {
	f := newVideoBackfillFixture(t)
	useFakeFFmpeg(t, func(call fakeFFmpegCall) error { return writeFrame(call.output(), 480, 270) })
	if result, err := f.run(t); err != nil || result != previewAssetGenerated {
		t.Fatalf("result = %q, err = %v; want generated", result, err)
	}
	if got := jpegSize(t, f.thumbnail()); got != image.Pt(480, 270) {
		t.Fatalf("poster is %v, want 480x270", got)
	}
}

// A file ffmpeg cannot make a preview of is tried once, then left alone until
// previewFailureRetryAfter has passed, instead of at every boot.
func TestBackfillRemembersAFailedPreview(t *testing.T) {
	f := newVideoBackfillFixture(t)
	fail := true
	calls := useFakeFFmpeg(t, func(call fakeFFmpegCall) error {
		if fail {
			return errors.New("exit status 1")
		}
		return writeFrame(call.output(), 480, 270)
	})

	if result, err := f.run(t); err == nil || result != previewAssetUnavailable {
		t.Fatalf("result = %q, err = %v; want a failure", result, err)
	}
	tried := len(*calls)
	if !f.failureRecorded() {
		t.Fatal("the failure was not recorded")
	}
	if result, err := f.run(t); err != nil || result != previewAssetKnownFailure || len(*calls) != tried {
		t.Fatalf("second pass = %q, err = %v, %d ffmpeg calls; want known_failure without running ffmpeg", result, err, len(*calls))
	}

	expired := time.Now().Add(-previewFailureRetryAfter - time.Hour)
	if err := os.Chtimes(previewFailurePath(f.previewDir, f.meme.StoredName), expired, expired); err != nil {
		t.Fatal(err)
	}
	fail = false
	if result, err := f.run(t); err != nil || result != previewAssetGenerated || len(*calls) == tried {
		t.Fatalf("after the retry period = %q, err = %v; want a new attempt that succeeds", result, err)
	}
	if f.failureRecorded() {
		t.Fatal("a preview that succeeded still has its failure recorded")
	}
}

// An oversized poster whose re-render fails keeps the old poster, and is not
// re-rendered again at every boot either.
func TestBackfillKeepsAnOversizedPosterItCannotReplace(t *testing.T) {
	f := newVideoBackfillFixture(t)
	if err := writeFrame(f.thumbnail(), 640, 1138); err != nil {
		t.Fatal(err)
	}
	calls := useFakeFFmpeg(t, func(fakeFFmpegCall) error { return errors.New("exit status 1") })
	if result, err := f.run(t); err == nil || result != previewAssetUnavailable {
		t.Fatalf("result = %q, err = %v; want a failure", result, err)
	}
	if got := jpegSize(t, f.thumbnail()); got != image.Pt(640, 1138) {
		t.Fatalf("poster is %v, want the old 640x1138 one kept", got)
	}
	tried := len(*calls)
	if result, _ := f.run(t); result != previewAssetKnownFailure || len(*calls) != tried {
		t.Fatalf("second pass = %q after %d new calls, want known_failure without running ffmpeg", result, len(*calls)-tried)
	}
}

// If ffmpeg ignored the bounds, the poster is not rendered over and over.
func TestBackfillStopsRerenderingAPosterThatStaysOversized(t *testing.T) {
	f := newVideoBackfillFixture(t)
	if err := writeFrame(f.thumbnail(), 640, 1138); err != nil {
		t.Fatal(err)
	}
	calls := useFakeFFmpeg(t, func(call fakeFFmpegCall) error { return writeFrame(call.output(), 640, 1138) })
	if result, err := f.run(t); err != nil || result != previewAssetResized {
		t.Fatalf("result = %q, err = %v; want resized", result, err)
	}
	if result, _ := f.run(t); result != previewAssetKnownFailure || len(*calls) != 1 {
		t.Fatalf("second pass = %q after %d calls, want known_failure and no new call", result, len(*calls))
	}
}

func TestBackfillDoesNotBlameFilesForMissingFFmpeg(t *testing.T) {
	f := newVideoBackfillFixture(t)
	useFakeFFmpeg(t, func(fakeFFmpegCall) error { return &exec.Error{Name: "ffmpeg", Err: exec.ErrNotFound} })
	if _, err := f.run(t); !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	if f.failureRecorded() {
		t.Fatal("a missing ffmpeg was recorded against the file")
	}
}

func TestBackfillSkipsMissingUploads(t *testing.T) {
	f := newVideoBackfillFixture(t)
	if err := os.Remove(filepath.Join(f.uploadDir, "clip.mp4")); err != nil {
		t.Fatal(err)
	}
	calls := useFakeFFmpeg(t, func(fakeFFmpegCall) error { return nil })
	if result, err := f.run(t); err == nil || result != previewAssetUnavailable {
		t.Fatalf("result = %q, err = %v; want unavailable", result, err)
	}
	if len(*calls) != 0 || f.failureRecorded() {
		t.Fatalf("ffmpeg ran %d times and failure recorded = %v; want neither", len(*calls), f.failureRecorded())
	}
}

// GIFs in the library from before they got stills get one now.
func TestBackfillMakesStillsForExistingGIFs(t *testing.T) {
	f := backfillFixture{uploadDir: t.TempDir(), previewDir: t.TempDir()}
	f.meme = Meme{StoredName: "anim.gif", ContentType: "image/gif", FilePath: "/uploads/anim.gif"}
	writeAnimatedGIF(t, filepath.Join(f.uploadDir, "anim.gif"), 800, 600, image.Rect(0, 0, 800, 600))
	ResetPreviewPathCache()
	listed := f.meme
	decoratePreviewPath(&listed, f.previewDir)
	if listed.PreviewPath != "/uploads/anim.gif" {
		t.Fatalf("before the backfill PreviewPath = %q, want the original", listed.PreviewPath)
	}

	if result, err := f.run(t); err != nil || result != previewAssetGenerated {
		t.Fatalf("result = %q, err = %v; want generated", result, err)
	}
	decoratePreviewPath(&listed, f.previewDir)
	if listed.PreviewPath != "/thumbnails/anim.jpg" {
		t.Fatalf("after the backfill PreviewPath = %q, want the still", listed.PreviewPath)
	}
}

// An image thumbnail made before they had to beat their original's size is
// dropped, and the grid goes back to the original at once.
func TestBackfillDropsAnImageThumbnailNoSmallerThanItsOriginal(t *testing.T) {
	f := backfillFixture{uploadDir: t.TempDir(), previewDir: t.TempDir()}
	f.meme = Meme{StoredName: "shot.png", ContentType: "image/png", FilePath: "/uploads/shot.png"}
	if err := os.WriteFile(filepath.Join(f.uploadDir, "shot.png"), make([]byte, 10_000), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.thumbnail(), make([]byte, 12_000), 0o600); err != nil {
		t.Fatal(err)
	}
	ResetPreviewPathCache()
	listed := f.meme
	decoratePreviewPath(&listed, f.previewDir)
	if listed.PreviewPath != "/thumbnails/shot.jpg" {
		t.Fatalf("before the backfill PreviewPath = %q, want the thumbnail", listed.PreviewPath)
	}

	if result, err := f.run(t); err != nil || result != previewAssetDropped {
		t.Fatalf("result = %q, err = %v; want dropped", result, err)
	}
	if _, err := os.Stat(f.thumbnail()); !os.IsNotExist(err) {
		t.Fatalf("thumbnail still on disk (stat err %v)", err)
	}
	decoratePreviewPath(&listed, f.previewDir)
	if listed.PreviewPath != "/uploads/shot.png" {
		t.Fatalf("after the backfill PreviewPath = %q, want the original", listed.PreviewPath)
	}
	// The same thumbnail would come out again, so the next boot leaves it.
	if result, _ := f.run(t); result != previewAssetKnownFailure {
		t.Fatalf("second pass = %q, want known_failure", result)
	}
}

func TestSweepPreviewFailuresClearsExpiredMarkers(t *testing.T) {
	previewDir := t.TempDir()
	recordPreviewFailure(previewDir, "fresh.mp4")
	recordPreviewFailure(previewDir, "stale.mp4")
	expired := time.Now().Add(-previewFailureRetryAfter - time.Hour)
	if err := os.Chtimes(previewFailurePath(previewDir, "stale.mp4"), expired, expired); err != nil {
		t.Fatal(err)
	}
	sweepPreviewFailures(previewDir)
	if _, err := os.Stat(previewFailurePath(previewDir, "fresh.mp4")); err != nil {
		t.Fatalf("a recent marker was swept: %v", err)
	}
	if _, err := os.Stat(previewFailurePath(previewDir, "stale.mp4")); !os.IsNotExist(err) {
		t.Fatalf("an expired marker was kept (stat err %v)", err)
	}
}

// A process killed mid-render leaves its ".thumb-*" temp file behind, hidden
// from the orphan scan by its leading dot. The backfill clears old ones, and
// leaves alone a young one an upload may be rendering into right now, the
// thumbnails themselves, and the failure markers' folder.
func TestSweepStaleThumbnailTempsClearsAbandonedRenders(t *testing.T) {
	previewDir := t.TempDir()
	write := func(name string, age time.Duration) string {
		t.Helper()
		path := filepath.Join(previewDir, name)
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(-age)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
		return path
	}
	stalePoster := write(".thumb-111.jpg", 2*staleThumbnailTempAge)
	staleImage := write(".thumb-222.tmp", 2*staleThumbnailTempAge)
	rendering := write(".thumb-333.jpg", time.Minute)
	thumbnail := write("0190a5b0-0000-7000-8000-000000000001.jpg", 2*staleThumbnailTempAge)
	recordPreviewFailure(previewDir, "broken.mp4")

	sweepStaleThumbnailTemps(previewDir)

	for _, gone := range []string{stalePoster, staleImage} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("abandoned temp %s was kept (stat err %v)", filepath.Base(gone), err)
		}
	}
	for _, kept := range []string{rendering, thumbnail, previewFailurePath(previewDir, "broken.mp4")} {
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("%s was swept: %v", filepath.Base(kept), err)
		}
	}
}
