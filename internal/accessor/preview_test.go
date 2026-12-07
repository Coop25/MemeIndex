package accessor

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestLocalMediaCommandsRestrictProtocolsAndDemuxers(t *testing.T) {
	for _, binary := range []string{"ffmpeg", "ffprobe"} {
		cmd := localMediaCommand(context.Background(), binary, "-i", "upload.mp4")
		args := strings.Join(cmd.Args, " ")
		if !strings.Contains(args, "-protocol_whitelist file") || !strings.Contains(args, "-format_whitelist "+localMediaFormats) {
			t.Fatal(args)
		}
		for _, format := range strings.Split(localMediaFormats, ",") {
			if format == "hls" || format == "concat" || format == "dash" || format == "image2" {
				t.Fatalf("external-reference demuxer allowed: %s", format)
			}
		}
	}
}

func TestLocalMediaProcessingIntegration(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe is not installed")
	}
	dir := t.TempDir()
	input := filepath.Join(dir, "fixture.mp4")
	cmd := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "color=c=black:s=32x32:r=10", "-f", "lavfi", "-i", "sine=frequency=440", "-t", "1", "-c:v", "mpeg4", "-c:a", "aac", input)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v: %s", err, output)
	}
	if err := generateVideoFrameAtOffset(input, filepath.Join(dir, "frame.jpg"), "0", 32); err != nil {
		t.Fatal(err)
	}
	if err := extractVideoAudio(input, filepath.Join(dir, "audio.wav")); err != nil {
		t.Fatal(err)
	}
	if offsets := videoTagFrameOffsets(input, 3); len(offsets) != 3 || offsets[1] == "1" {
		t.Fatalf("probe fell back: %v", offsets)
	}
	// A playlist can refer to a media file outside its own upload directory.
	uploadDir := filepath.Join(dir, "uploads")
	if err := os.Mkdir(uploadDir, 0700); err != nil {
		t.Fatal(err)
	}
	playlist := filepath.Join(uploadDir, "untrusted.m3u8")
	payload := "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:1,\n" + input + "\n#EXT-X-ENDLIST\n"
	if err := os.WriteFile(playlist, []byte(payload), 0600); err != nil {
		t.Fatal(err)
	}
	baseline := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration", playlist)
	if output, err := baseline.CombinedOutput(); err != nil {
		t.Fatalf("playlist reproduction: %v: %s", err, output)
	}
	if _, err := runMediaCommand(localMediaCommand(context.Background(), "ffprobe", "-show_entries", "format=duration", playlist)); err == nil {
		t.Fatal("untrusted playlist was accepted")
	}
}

func TestMediaDiagnosticsStayBounded(t *testing.T) {
	var output boundedMediaOutput
	payload := []byte(strings.Repeat("x", 20000))
	for i := 0; i < 5; i++ {
		if n, err := output.Write(payload); n != len(payload) || err != nil {
			t.Fatal(n, err)
		}
	}
	if len(output.data) != 16*1024 {
		t.Fatal(len(output.data))
	}
}

func TestEvenlySpacedVideoOffsetsCoversClip(t *testing.T) {
	offsets := evenlySpacedVideoOffsets(10, 3)
	if len(offsets) != 3 || offsets[0] != "0.000" {
		t.Fatalf("unexpected offsets %v", offsets)
	}
	middle, err := strconv.ParseFloat(offsets[1], 64)
	if err != nil || middle < 4 || middle > 5 {
		t.Fatalf("middle frame did not sample the middle of the clip: %v", offsets)
	}
	last, err := strconv.ParseFloat(offsets[2], 64)
	if err != nil || last < 8 || last >= 10 {
		t.Fatalf("last frame did not sample near the end of the clip: %v", offsets)
	}
}

func TestEvenlySpacedVideoOffsetsSingleFrameStartsAtBeginning(t *testing.T) {
	offsets := evenlySpacedVideoOffsets(15, 1)
	if len(offsets) != 1 || offsets[0] != "0" {
		t.Fatalf("unexpected offsets %v", offsets)
	}
}

func TestVideoPosterArgs(t *testing.T) {
	args := videoPosterArgs("in.mp4", "out.jpg", "00:00:01")
	if got, want := argAfter(args, "-vf"), "scale='min(480,iw)':'min(854,ih)':force_original_aspect_ratio=decrease"; got != want {
		t.Fatalf("filter = %q, want %q", got, want)
	}
	if argAfter(args, "-q:v") != "8" || argAfter(args, "-frames:v") != "1" || argAfter(args, "-i") != "in.mp4" || args[len(args)-1] != "out.jpg" {
		t.Fatalf("args = %v", args)
	}
	// Seeking before -i jumps straight to the frame instead of decoding up to it.
	if seek, input := slices.Index(args, "-ss"), slices.Index(args, "-i"); seek < 0 || seek > input || args[seek+1] != "00:00:01" {
		t.Fatalf("-ss missing or after -i: %v", args)
	}
}

// renderPoster runs generateVideoThumbnail for clip.mp4 in a fresh directory
// with ffmpeg faked by respond, returning the poster path and the calls made.
func renderPoster(t *testing.T, respond func(call fakeFFmpegCall) error) (string, []fakeFFmpegCall, error) {
	t.Helper()
	uploadDir, previewDir := t.TempDir(), t.TempDir()
	input := filepath.Join(uploadDir, "clip.mp4")
	if err := os.WriteFile(input, []byte("not really an mp4"), 0o600); err != nil {
		t.Fatal(err)
	}
	calls := useFakeFFmpeg(t, respond)
	poster := filepath.Join(previewDir, "clip.jpg")
	err := generateVideoThumbnail(input, poster, mediaPriorityNormal)
	return poster, *calls, err
}

func callOffsets(calls []fakeFFmpegCall) []string {
	offsets := make([]string, len(calls))
	for i, call := range calls {
		offsets[i] = argAfter(call.args, "-ss")
	}
	return offsets
}

// A clip shorter than a second has no frame at 1s: ffmpeg exits cleanly and
// writes nothing, and the poster comes from the very start instead.
func TestVideoPosterOfAClipUnderASecondComesFromTheStart(t *testing.T) {
	poster, calls, err := renderPoster(t, func(call fakeFFmpegCall) error {
		if argAfter(call.args, "-ss") == "0" {
			return writeFrame(call.output(), 480, 854)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := callOffsets(calls); !slices.Equal(got, []string{"00:00:01", "0"}) {
		t.Fatalf("seeks = %v, want 1s then the start", got)
	}
	decodeJPEGFile(t, poster)
	if entries, _ := os.ReadDir(filepath.Dir(poster)); len(entries) != 1 {
		t.Fatalf("thumbnails directory holds %d files, want only the poster", len(entries))
	}
}

func TestVideoPosterRetriesFromTheStartAfterAFailedSeek(t *testing.T) {
	_, calls, err := renderPoster(t, func(call fakeFFmpegCall) error {
		if argAfter(call.args, "-ss") == "0" {
			return writeFrame(call.output(), 480, 270)
		}
		return errors.New("exit status 1")
	})
	if err != nil || len(calls) != 2 {
		t.Fatalf("err = %v after %d calls, want a poster from the second", err, len(calls))
	}
}

func TestVideoPosterFailureLeavesTheOldPosterAlone(t *testing.T) {
	poster, calls, err := renderPoster(t, func(call fakeFFmpegCall) error {
		// A half-written frame from a run that then fails.
		_ = os.WriteFile(call.output(), []byte("partial"), 0o600)
		return errors.New("exit status 1")
	})
	if err == nil || len(calls) != 2 {
		t.Fatalf("err = %v after %d calls, want a failure after both tries", err, len(calls))
	}
	assertDirEmpty(t, filepath.Dir(poster))

	previewDir := t.TempDir()
	poster = filepath.Join(previewDir, "clip.jpg")
	if err := writeFrame(poster, 640, 1138); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(poster)
	if err := generateVideoThumbnail(filepath.Join(t.TempDir(), "clip.mp4"), poster, mediaPriorityBackground); err == nil {
		t.Fatal("a failed render reported success")
	}
	if after, _ := os.ReadFile(poster); !bytes.Equal(before, after) {
		t.Fatal("a failed render replaced the existing poster")
	}
	if entries, _ := os.ReadDir(previewDir); len(entries) != 1 {
		t.Fatalf("thumbnails directory holds %d files, want only the old poster", len(entries))
	}
}

func TestVideoPosterWithoutFFmpegTriesOnce(t *testing.T) {
	_, calls, err := renderPoster(t, func(fakeFFmpegCall) error {
		return &exec.Error{Name: "ffmpeg", Err: exec.ErrNotFound}
	})
	if !errors.Is(err, exec.ErrNotFound) || len(calls) != 1 {
		t.Fatalf("err = %v after %d calls, want ErrNotFound after one", err, len(calls))
	}
}

func TestPosterNeedsRerender(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name          string
		width, height int
		want          bool
	}{
		{"old portrait", 640, 1138, true},
		{"old landscape", 640, 360, true},
		{"upscaled small clip", 640, 480, true},
		{"too tall", 400, 1000, true},
		{"portrait", 480, 853, false},
		{"landscape", 480, 270, false},
		{"small clip", 320, 240, false},
	} {
		path := filepath.Join(dir, tc.name+".jpg")
		if err := writeFrame(path, tc.width, tc.height); err != nil {
			t.Fatal(err)
		}
		if got := posterNeedsRerender(path); got != tc.want {
			t.Errorf("%s %dx%d: posterNeedsRerender = %v, want %v", tc.name, tc.width, tc.height, got, tc.want)
		}
	}
	empty := filepath.Join(dir, "empty.jpg")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if !posterNeedsRerender(empty) {
		t.Error("an empty poster should be rendered again")
	}
}

// TestThumbnailsWithRealFFmpeg runs the poster and image renders through a
// real ffmpeg, which the fakes elsewhere stand in for. It is skipped without
// one; the production image has one.
func TestThumbnailsWithRealFFmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not installed")
	}
	dir := t.TempDir()
	lavfi := func(name, source string, seconds string, extra ...string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		args := append([]string{"-v", "error", "-f", "lavfi", "-i", source, "-t", seconds}, extra...)
		if output, err := exec.Command("ffmpeg", append(args, path)...).CombinedOutput(); err != nil {
			t.Fatalf("fixture %s: %v: %s", name, err, output)
		}
		return path
	}

	for _, tc := range []struct {
		name, size, seconds string
		want                image.Point
	}{
		{"portrait.mp4", "1080x1920", "2", image.Pt(480, 853)},
		{"landscape.mp4", "1920x1080", "2", image.Pt(480, 270)},
		{"small.mp4", "320x240", "2", image.Pt(320, 240)},
		// Under a second: nothing at 1s, so the poster comes from the start.
		{"blink.mp4", "640x360", "0.4", image.Pt(480, 270)},
	} {
		input := lavfi(tc.name, "testsrc2=s="+tc.size+":r=25", tc.seconds, "-pix_fmt", "yuv420p")
		poster := filepath.Join(dir, tc.name+".jpg")
		if err := generateVideoThumbnail(input, poster, mediaPriorityBackground); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := jpegSize(t, poster); got != tc.want {
			t.Errorf("%s: poster is %v, want %v", tc.name, got, tc.want)
		}
		if posterNeedsRerender(poster) {
			t.Errorf("%s: a new poster counts as oversized", tc.name)
		}
	}

	// A WebP, which Go cannot decode.
	webp := lavfi("pic.webp", "testsrc2=s=1600x1200", "1", "-frames:v", "1")
	if err := generateImageThumbnail(webp, filepath.Join(dir, "pic.jpg"), mediaPriorityNormal); err != nil {
		t.Fatalf("webp: %v", err)
	}
	if got := jpegSize(t, filepath.Join(dir, "pic.jpg")); got != image.Pt(640, 480) {
		t.Errorf("webp thumbnail is %v, want 640x480", got)
	}

	// A sideways photo too large for Go to decode goes through ffmpeg, which
	// must turn it upright too.
	var plain bytes.Buffer
	if err := jpeg.Encode(&plain, leftRedRightBlue(1600, 800), &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	sideways := filepath.Join(dir, "sideways.jpg")
	if err := os.WriteFile(sideways, withEXIFOrientation(plain.Bytes(), 6, binary.BigEndian), 0o600); err != nil {
		t.Fatal(err)
	}
	upright := filepath.Join(dir, "upright.jpg")
	if err := generateImageThumbnailWithFFmpeg(sideways, upright, 1<<30, 6, mediaPriorityNormal); err != nil {
		t.Fatalf("sideways: %v", err)
	}
	thumbnail := decodeJPEGFile(t, upright)
	if got := thumbnail.Bounds().Size(); got != image.Pt(640, 1280) {
		t.Fatalf("sideways thumbnail is %v, want 640x1280", got)
	}
	if top, bottom := colorName(thumbnail, 320, 320), colorName(thumbnail, 320, 960); top != "red" || bottom != "blue" {
		t.Errorf("sideways thumbnail is %s on top and %s below, want red and blue", top, bottom)
	}
}
