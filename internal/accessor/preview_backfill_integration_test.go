package accessor

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/jpeg"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestPreviewBackfillIntegration runs the startup backfill against a real
// database, over a library as it stood before posters shrank and GIFs, WebPs
// and sideways photos got thumbnails: the backfill lists the memes with SQL
// and must bring each one up to date, once. ffmpeg is played by a fake.
//
// It is skipped unless MEMEINDEX_TEST_DATABASE_URL is set (see
// TestPostgresStoreIntegration). Rows left by other tests have no files in
// this test's data directory, which the backfill skips without running ffmpeg.
func TestPreviewBackfillIntegration(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("MEMEINDEX_TEST_DATABASE_URL"))
	if dsn == "" {
		t.Skip("set MEMEINDEX_TEST_DATABASE_URL to run the Postgres integration test")
	}
	ctx := context.Background()
	store, err := NewPostgresStore(ctx, dsn, t.TempDir())
	if err != nil {
		t.Fatalf("NewPostgresStore: %v", err)
	}
	t.Cleanup(store.Close)
	ResetPreviewPathCache()
	t.Cleanup(ResetPreviewPathCache)

	unreadable := map[string]bool{} // stored names ffmpeg fails on
	calls := useFakeFFmpeg(t, func(call fakeFFmpegCall) error {
		if unreadable[filepath.Base(call.input())] {
			return errors.New("exit status 1")
		}
		return writeFrame(call.output(), 480, 853)
	})

	token := "itest" + randToken(t)
	actor := AuditActor{UserID: "u-int", Username: "integration", IsSuperAdmin: true}
	create := func(name, contentType string, content []byte) Meme {
		t.Helper()
		meme, err := store.Create(ctx, CreateInput{
			// The token keeps every run's files distinct, or the duplicate
			// check would turn a rerun away.
			File:        bytes.NewReader(append(content, token...)),
			Header:      textproto.MIMEHeader{"Content-Type": []string{contentType}},
			Filename:    token + "-" + name,
			ContentType: contentType,
			Notes:       "a " + token + " preview",
			Actor:       actor,
		})
		if err != nil {
			t.Fatalf("Create %s: %v", name, err)
		}
		t.Cleanup(func() {
			if _, err := store.Delete(context.Background(), DeleteInput{ID: meme.ID, Actor: actor}); err != nil {
				t.Errorf("Delete %s: %v", name, err)
			}
		})
		return meme
	}
	thumbnailOf := func(meme Meme) string {
		return filepath.Join(store.ThumbnailDir(), thumbnailFileName(meme.StoredName))
	}
	// unmake removes the thumbnail an upload made, leaving the meme as one
	// uploaded before it would have had one.
	unmake := func(meme Meme) {
		t.Helper()
		if err := os.Remove(thumbnailOf(meme)); err != nil {
			t.Fatal(err)
		}
	}

	clip := create("clip.mp4", "video/mp4", []byte("fake mp4 bytes "))
	if err := writeFrame(thumbnailOf(clip), 640, 1138); err != nil { // a poster from before
		t.Fatal(err)
	}
	broken := create("broken.mp4", "video/mp4", []byte("fake mp4 bytes, broken "))
	unmake(broken)
	unreadable[broken.StoredName] = true

	gifPath := filepath.Join(t.TempDir(), "anim.gif")
	writeAnimatedGIF(t, gifPath, 800, 600, image.Rect(0, 0, 800, 600))
	gifBytes, err := os.ReadFile(gifPath)
	if err != nil {
		t.Fatal(err)
	}
	animation := create("anim.gif", "image/gif", gifBytes)
	unmake(animation)

	webp := create("pic.webp", "image/webp", append([]byte("RIFF\x00\x00\x01\x00WEBPVP8 "), make([]byte, 64<<10)...))
	unmake(webp)

	var plain bytes.Buffer
	if err := jpeg.Encode(&plain, leftRedRightBlue(1600, 800), &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	photo := create("photo.jpg", "image/jpeg", withEXIFOrientation(plain.Bytes(), 6, binary.BigEndian))
	unmake(photo)

	ResetPreviewPathCache()
	*calls = nil
	if err := store.EnsurePreviewAssets(ctx, nil); err != nil {
		t.Fatalf("EnsurePreviewAssets: %v", err)
	}

	if got := jpegSize(t, thumbnailOf(clip)); got != image.Pt(480, 853) {
		t.Errorf("clip poster is %v, want it re-rendered at 480x853", got)
	}
	if _, err := os.Stat(thumbnailOf(broken)); !os.IsNotExist(err) {
		t.Errorf("broken clip has a poster (stat err %v)", err)
	}
	if _, err := os.Stat(previewFailurePath(store.ThumbnailDir(), broken.StoredName)); err != nil {
		t.Errorf("broken clip's failure was not recorded: %v", err)
	}
	if got := jpegSize(t, thumbnailOf(animation)); got != image.Pt(640, 480) {
		t.Errorf("GIF still is %v, want 640x480", got)
	}
	if _, err := os.Stat(thumbnailOf(webp)); err != nil {
		t.Errorf("WebP has no thumbnail: %v", err)
	}
	if got := jpegSize(t, thumbnailOf(photo)); got != image.Pt(640, 1280) {
		t.Errorf("sideways photo thumbnail is %v, want it upright at 640x1280", got)
	}
	for _, call := range *calls {
		if call.priority != mediaPriorityBackground {
			t.Errorf("backfill ran ffmpeg on %s at normal priority", filepath.Base(call.input()))
		}
	}
	page, err := store.QueryMemes(ctx, MemeQuery{Search: token, Limit: 50})
	if err != nil {
		t.Fatalf("QueryMemes: %v", err)
	}
	if len(page.Memes) != 5 {
		t.Fatalf("query found %d of the test memes, want 5", len(page.Memes))
	}
	for _, meme := range page.Memes {
		if meme.ID == broken.ID {
			continue
		}
		if !strings.HasPrefix(meme.PreviewPath, "/thumbnails/") {
			t.Errorf("%s previews as %q, want its thumbnail", meme.OriginalName, meme.PreviewPath)
		}
	}

	// The next boot finds everything done, and leaves the broken clip alone.
	*calls = nil
	start := time.Now()
	if err := store.EnsurePreviewAssets(ctx, nil); err != nil {
		t.Fatalf("second EnsurePreviewAssets: %v", err)
	}
	if len(*calls) != 0 {
		t.Errorf("second pass ran ffmpeg %d times, want none", len(*calls))
	}
	if info, err := os.Stat(thumbnailOf(clip)); err != nil || info.ModTime().After(start) {
		t.Errorf("second pass rewrote the clip poster (err %v)", err)
	}
}
