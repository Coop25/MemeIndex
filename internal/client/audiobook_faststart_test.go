package client

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"memeindex/internal/accessor"
	"memeindex/internal/audiobooks"
)

// faststartStore stands in for the database: the book points at path until
// it is "deleted" after the given number of GetAudiobook calls (0 = never),
// or before its size is recorded.
type faststartStore struct {
	audiobooks.Store
	path             string
	deleteAfterGets  int
	deleteBeforeSize bool
	gets             int
	recordedSize     int64
}

func (s *faststartStore) GetAudiobook(context.Context, string) (audiobooks.Record, error) {
	s.gets++
	if s.deleteAfterGets > 0 && s.gets > s.deleteAfterGets {
		return audiobooks.Record{}, audiobooks.ErrNotFound
	}
	return audiobooks.Record{ID: "book", StoragePath: s.path}, nil
}

func (s *faststartStore) RecordRewrittenFile(_ context.Context, _, path string, size int64) error {
	if s.deleteBeforeSize || path != s.path {
		return audiobooks.ErrNotFound
	}
	s.recordedSize = size
	return nil
}

func indexLastM4B(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	path := filepath.Join(t.TempDir(), "book.m4b")
	// The mp4 muxer writes the index last unless told otherwise.
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "anoisesrc=d=10:a=0.3",
		"-c:a", "aac", "-f", "mp4", path).CombinedOutput(); err != nil {
		t.Fatalf("make test m4b: %v: %s", err, out)
	}
	if last, err := accessor.MP4IndexAfterMedia(path); err != nil || !last {
		t.Fatalf("test file should have its index last: %v, %v", last, err)
	}
	return path
}

func assertNoFaststartTemp(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(faststartTempPath(path)); !os.IsNotExist(err) {
		t.Fatalf("rewrite left %s behind (err %v)", faststartTempPath(path), err)
	}
}

func TestFaststartAudiobookReplacesFileInPlace(t *testing.T) {
	path := indexLastM4B(t)
	store := &faststartStore{path: path}
	s := &Server{audiobooks: store}

	if !s.faststartAudiobook(context.Background(), "book", "Book", path) {
		t.Fatal("faststartAudiobook reported no rewrite")
	}
	if last, err := accessor.MP4IndexAfterMedia(path); err != nil || last {
		t.Fatalf("file at the original path should now have its index first: %v, %v", last, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if store.recordedSize != info.Size() {
		t.Fatalf("recorded size %d, file is %d bytes", store.recordedSize, info.Size())
	}
	assertNoFaststartTemp(t, path)
}

func TestFaststartAudiobookKeepsOriginalWhenDeletedDuringRewrite(t *testing.T) {
	path := indexLastM4B(t)
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Present for the check before ffmpeg runs, gone for the one after.
	store := &faststartStore{path: path, deleteAfterGets: 1}
	s := &Server{audiobooks: store}

	if s.faststartAudiobook(context.Background(), "book", "Book", path) {
		t.Fatal("a book deleted mid-rewrite was counted as rewritten")
	}
	if now, err := os.ReadFile(path); err != nil || !bytes.Equal(now, original) {
		t.Fatalf("original file changed or removed (err %v)", err)
	}
	assertNoFaststartTemp(t, path)
	if _, err := os.Stat(audiobookRemuxFailurePath(path)); !os.IsNotExist(err) {
		t.Fatal("a deleted book was recorded as a failed rewrite")
	}
}

func TestFaststartAudiobookRemovesFileOfBookDeletedBeforeSizeRecorded(t *testing.T) {
	path := indexLastM4B(t)
	store := &faststartStore{path: path, deleteBeforeSize: true}
	s := &Server{audiobooks: store}

	if s.faststartAudiobook(context.Background(), "book", "Book", path) {
		t.Fatal("a book deleted before its size was recorded was counted as rewritten")
	}
	// Its row is gone, so the renamed file would be an orphan.
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("file of a deleted book left behind (err %v)", err)
	}
}

// Needs no ffmpeg: a file already in order is left alone without a rewrite,
// and a leftover temp file from a crashed rewrite is cleared.
func TestFaststartAudiobookLeavesIndexFirstFileAlone(t *testing.T) {
	box := func(boxType string, payload int) []byte {
		b := make([]byte, 8+payload)
		binary.BigEndian.PutUint32(b, uint32(8+payload))
		copy(b[4:], boxType)
		return b
	}
	path := filepath.Join(t.TempDir(), "book.m4b")
	data := bytes.Join([][]byte{box("ftyp", 16), box("moov", 40), box("mdat", 100)}, nil)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(faststartTempPath(path), []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := &faststartStore{path: path}
	s := &Server{audiobooks: store}

	if s.faststartAudiobook(context.Background(), "book", "Book", path) {
		t.Fatal("a file with its index first was rewritten")
	}
	if now, err := os.ReadFile(path); err != nil || !bytes.Equal(now, data) {
		t.Fatalf("file changed (err %v)", err)
	}
	if store.gets != 0 {
		t.Fatalf("store consulted %d times for a file needing nothing", store.gets)
	}
	assertNoFaststartTemp(t, path)
}
