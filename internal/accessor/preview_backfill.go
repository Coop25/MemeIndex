package accessor

import (
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// previewFailureDirName is the folder in the thumbnails directory where the
// backfill remembers previews it could not make, or made no smaller than the
// original: one empty marker per stored upload, named after it, whose
// modification time is when that happened. Without it the backfill would run
// ffmpeg on every broken or unsupported file again at every boot. It lives
// with the thumbnails, so a restore swaps it along with the files it
// describes, and as a subfolder it stays out of the storage orphan scan.
const previewFailureDirName = "preview-failures"

// previewFailureRetryAfter is how long the backfill leaves a failed preview
// alone. After that it tries once more, in case the file or the server's
// ffmpeg has changed since.
const previewFailureRetryAfter = 30 * 24 * time.Hour

// backfillPreviewAsset is the startup backfill's version of
// ensurePreviewAssetWithResult. It renders at background priority, and besides
// making missing previews it re-renders video posters made before posters
// shrank, drops image thumbnails that are no smaller than their original, and
// leaves alone a meme whose preview failed within previewFailureRetryAfter.
func backfillPreviewAsset(uploadDir, previewDir string, meme *Meme) (previewAssetResult, error) {
	if meme == nil || previewDir == "" || strings.TrimSpace(meme.StoredName) == "" || !hasThumbnailableType(meme.ContentType) {
		return previewAssetUnsupported, nil
	}
	video := strings.HasPrefix(meme.ContentType, "video/")
	inputPath := filepath.Join(uploadDir, meme.StoredName)
	outputPath := filepath.Join(previewDir, thumbnailFileName(meme.StoredName))

	existing, err := os.Stat(outputPath)
	exists := err == nil
	switch {
	case exists && !video:
		return checkImageThumbnailSize(previewDir, inputPath, outputPath, meme.StoredName, existing.Size())
	case exists && !posterNeedsRerender(outputPath):
		return previewAssetAlreadyExists, nil
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return previewAssetUnavailable, err
	}

	if recentPreviewFailure(previewDir, meme.StoredName) {
		return previewAssetKnownFailure, nil
	}
	// A missing upload is no reason to run ffmpeg, nor to remember a
	// failure: an uploads volume not mounted yet would mark every meme.
	if _, err := os.Stat(inputPath); err != nil {
		return previewAssetUnavailable, err
	}
	if err := os.MkdirAll(previewDir, 0o755); err != nil {
		return previewAssetUnavailable, err
	}
	if video {
		err = generateVideoThumbnail(inputPath, outputPath, mediaPriorityBackground)
	} else {
		err = generateImageThumbnail(inputPath, outputPath, mediaPriorityBackground)
	}
	switch {
	case errors.Is(err, errImageThumbnailNotSmaller):
		recordPreviewFailure(previewDir, meme.StoredName)
		return previewAssetUnsupported, nil
	case errors.Is(err, errImageThumbnailSkipped):
		// Already small, so its own preview, and cheap to find out again.
		return previewAssetUnsupported, nil
	case errors.Is(err, exec.ErrNotFound):
		// No ffmpeg is no fault of this file's; it may be installed by the
		// next boot.
		return previewAssetUnavailable, err
	case err != nil:
		if !video {
			// generateVideoThumbnail logs its own failures.
			log.Printf("preview asset backfill: image thumbnail for %s failed, using the original as its preview: %v", meme.StoredName, err)
		}
		recordPreviewFailure(previewDir, meme.StoredName)
		return previewAssetUnavailable, err
	}

	if video && posterNeedsRerender(outputPath) {
		// ffmpeg did not keep to the bounds. Remember that, or the poster
		// would be rendered again at every boot.
		recordPreviewFailure(previewDir, meme.StoredName)
	} else {
		clearPreviewFailure(previewDir, meme.StoredName)
	}
	if exists {
		return previewAssetResized, nil
	}
	return previewAssetGenerated, nil
}

// checkImageThumbnailSize drops an image thumbnail made before thumbnails had
// to be meaningfully smaller than their original (see thumbnailWorthKeeping),
// so the grid shows the original instead.
func checkImageThumbnailSize(previewDir, inputPath, outputPath, storedName string, thumbnailSize int64) (previewAssetResult, error) {
	original, err := os.Stat(inputPath)
	if err != nil || thumbnailWorthKeeping(thumbnailSize, original.Size()) {
		return previewAssetAlreadyExists, nil
	}
	if err := os.Remove(outputPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return previewAssetUnavailable, err
	}
	forgetThumbnail(previewDir, storedName)
	// A new thumbnail would come out the same, so don't make one next boot.
	recordPreviewFailure(previewDir, storedName)
	return previewAssetDropped, nil
}

func previewFailurePath(previewDir, storedName string) string {
	return filepath.Join(previewDir, previewFailureDirName, storedName)
}

func recentPreviewFailure(previewDir, storedName string) bool {
	info, err := os.Stat(previewFailurePath(previewDir, storedName))
	return err == nil && time.Since(info.ModTime()) < previewFailureRetryAfter
}

func recordPreviewFailure(previewDir, storedName string) {
	path := previewFailurePath(previewDir, storedName)
	err := os.MkdirAll(filepath.Dir(path), 0o755)
	if err == nil {
		err = os.WriteFile(path, nil, 0o644)
	}
	if err == nil {
		// Rewriting an empty marker need not move its modification time.
		now := time.Now()
		err = os.Chtimes(path, now, now)
	}
	if err != nil {
		log.Printf("preview asset backfill: could not record the failed preview of %s: %v", storedName, err)
	}
}

func clearPreviewFailure(previewDir, storedName string) {
	_ = os.Remove(previewFailurePath(previewDir, storedName))
}

// sweepPreviewFailures deletes markers older than previewFailureRetryAfter.
// The backfill would retry those memes anyway; this clears out the markers of
// memes deleted since.
func sweepPreviewFailures(previewDir string) {
	dir := filepath.Join(previewDir, previewFailureDirName)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		info, err := entry.Info()
		if err != nil || time.Since(info.ModTime()) < previewFailureRetryAfter {
			continue
		}
		_ = os.Remove(filepath.Join(dir, entry.Name()))
	}
}

// staleThumbnailTempAge is how old a render's temp file must be before the
// backfill deletes it. A render finishes or fails within its 30-second
// ffmpeg timeout, so one this old was left by a process killed mid-render,
// while a young one may belong to an upload rendering right now.
const staleThumbnailTempAge = time.Hour

// sweepStaleThumbnailTemps deletes the ".thumb-*" temp files thumbnails are
// rendered into (reserveThumbnailTemp, generateImageThumbnail) that a process
// killed mid-render left behind. Their leading dot keeps them out of the
// storage orphan scan, so nothing else would ever remove them.
func sweepStaleThumbnailTemps(previewDir string) {
	entries, err := os.ReadDir(previewDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasPrefix(entry.Name(), ".thumb-") {
			continue
		}
		info, err := entry.Info()
		if err != nil || time.Since(info.ModTime()) < staleThumbnailTempAge {
			continue
		}
		_ = os.Remove(filepath.Join(previewDir, entry.Name()))
	}
}

// previewBackfillCounts tallies a backfill pass for its log lines.
type previewBackfillCounts struct {
	generated, resized, existing, dropped, knownFailures, failed int
}

func (c *previewBackfillCounts) add(result previewAssetResult, err error) {
	switch result {
	case previewAssetGenerated:
		c.generated++
	case previewAssetResized:
		c.resized++
	case previewAssetAlreadyExists:
		c.existing++
	case previewAssetDropped:
		c.dropped++
	case previewAssetKnownFailure:
		c.knownFailures++
	}
	if err != nil {
		c.failed++
	}
}

func (c previewBackfillCounts) String() string {
	return fmt.Sprintf("generated=%d resized=%d existing=%d dropped=%d known_failures=%d failed=%d",
		c.generated, c.resized, c.existing, c.dropped, c.knownFailures, c.failed)
}
