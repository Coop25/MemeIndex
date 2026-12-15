package client

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"

	"memeindex/internal/accessor"
	"memeindex/internal/audiobooks"
)

// An uploaded M4B is stored as it arrived, and many encoders put its index
// (moov) after the audio. A browser then has to fetch the end of the file
// before it can play from anywhere, which on a long book over a slow uplink
// is what made resuming mid-book stall. MP3 uploads never had this problem:
// their remux to .m4b already writes the index first. These rewrite the
// others the same lossless way, in place, so the book keeps its path, URL
// and saved positions.

// faststartStoredAudiobooks checks every stored audiobook's layout and
// rewrites the ones with their index at the end. The check reads only box
// headers, so a library already in order costs a few reads per book.
func (s *Server) faststartStoredAudiobooks(ctx context.Context) {
	books, err := s.audiobooks.ListStoragePaths(ctx)
	if err != nil {
		log.Printf("audiobooks: faststart backfill failed: %v", err)
		return
	}
	rewritten := 0
	for _, book := range books {
		if s.stopping() {
			break
		}
		if s.faststartAudiobook(ctx, book.ID, book.Title, book.StoragePath) {
			rewritten++
		}
	}
	if rewritten > 0 {
		log.Printf("audiobooks: moved the index to the front of %d existing audiobook(s) for faster resume", rewritten)
	}
}

// faststartUploadedAudiobook does the same for a just-completed upload, in
// the background for the reason remuxUploadedAudiobookMP3 gives. MP3s are
// left to that conversion, which writes the index first anyway.
func (s *Server) faststartUploadedAudiobook(record audiobooks.Record) {
	if isAudiobookMP3(record.StoragePath, record.MimeType) {
		return
	}
	// If shutting down, the startup backfill picks it up on the next start.
	s.background.Go(func(ctx context.Context) {
		s.faststartAudiobook(ctx, record.ID, record.Title, record.StoragePath)
	})
}

// faststartAudiobook rewrites one book if its index is at the end and
// reports whether it did. It shares the remux lock, failure markers and
// background-job gate with the MP3 remux (see remuxAudiobookMP3).
func (s *Server) faststartAudiobook(ctx context.Context, id, title, path string) bool {
	s.audiobookRemuxMu.Lock()
	defer s.audiobookRemuxMu.Unlock()
	if !s.enterBackgroundJob() {
		return false
	}
	defer s.leaveBackgroundJob()

	if _, _, failed := recentAudiobookRemuxFailure(path); failed {
		return false
	}
	// A rewrite killed mid-write (a crash, not a shutdown, which cleans up)
	// leaves its output behind; the next pass over the book clears it.
	_ = os.Remove(faststartTempPath(path))
	indexLast, err := accessor.MP4IndexAfterMedia(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("audiobooks: could not read the layout of %s (%s): %v", id, title, err)
		}
		return false
	}
	if !indexLast {
		return false
	}
	log.Printf("audiobooks: %s (%s) has its index at the end; moving it to the front", id, title)

	rewritten, err := s.swapAudiobookToFaststart(ctx, id, path)
	if err != nil {
		if ctx.Err() != nil {
			log.Printf("audiobooks: faststart of %s (%s) interrupted by shutdown; it will be retried", id, title)
			return false
		}
		log.Printf("audiobooks: faststart of %s (%s) failed (keeping the original): %v", id, title, err)
		recordAudiobookRemuxFailure(path, err)
		return false
	}
	if !rewritten {
		// Deleted or replaced meanwhile: nothing left to fix.
		return false
	}
	clearAudiobookRemuxFailure(path)
	return true
}

func faststartTempPath(path string) string {
	return path + ".faststart.tmp"
}

// swapAudiobookToFaststart reports whether it replaced the file; false with
// a nil error means the book was deleted or replaced first.
func (s *Server) swapAudiobookToFaststart(ctx context.Context, id, path string) (bool, error) {
	stillCurrent := func() bool {
		current, err := s.audiobooks.GetAudiobook(ctx, id)
		return err == nil && current.StoragePath == path
	}
	if !stillCurrent() {
		return false, nil
	}
	tmpPath := faststartTempPath(path)
	if err := accessor.FaststartMP4Audio(ctx, path, tmpPath); err != nil {
		return false, err
	}
	// The book may have been deleted or replaced while ffmpeg ran.
	if !stillCurrent() {
		_ = os.Remove(tmpPath)
		return false, nil
	}
	info, err := os.Stat(tmpPath)
	if err != nil {
		_ = os.Remove(tmpPath)
		return false, fmt.Errorf("stat rewritten file: %w", err)
	}
	// Renaming over the original is atomic: a request already streaming
	// keeps reading the old file, and the next one gets the new file with a
	// new Last-Modified, so no browser resumes a cached range across the two.
	// A listener mid-book whose next range lands in the new layout gets a
	// media error and the player reloads at the same position.
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return false, fmt.Errorf("replace original: %w", err)
	}
	// Recording the size is not cancellable, as in swapAudiobookToRemuxedM4B.
	if err := s.audiobooks.RecordRewrittenFile(context.WithoutCancel(ctx), id, path, info.Size()); err != nil {
		if errors.Is(err, audiobooks.ErrNotFound) {
			// Deleted between the check and the rename: the rename put a
			// file back that nothing references.
			_ = os.Remove(path)
			return false, nil
		}
		// The file is in place and plays; only the stored size is stale.
		log.Printf("audiobooks: could not record the new size of %s: %v", id, err)
	}
	return true, nil
}
