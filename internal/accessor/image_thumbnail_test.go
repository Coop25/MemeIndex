package accessor

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// writeTestImage stores a width x height image under uploadDir and returns the
// meme row that would describe it. The pixels carry noise, so the file is as
// hard to compress as a photo and a thumbnail comes out much smaller.
func writeTestImage(t *testing.T, uploadDir, storedName, contentType string, width, height int) Meme {
	t.Helper()
	rng := rand.New(rand.NewPCG(uint64(width), uint64(height)))
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			noise := uint8(rng.IntN(64))
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(x) ^ noise, G: uint8(y) ^ noise, B: uint8(x^y) ^ noise, A: 255})
		}
	}
	file, err := os.Create(filepath.Join(uploadDir, storedName))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	switch contentType {
	case "image/png":
		err = png.Encode(file, img)
	case "image/jpeg":
		err = jpeg.Encode(file, img, nil)
	case "image/gif":
		err = gif.Encode(file, img, nil)
	default:
		t.Fatalf("unsupported test content type %q", contentType)
	}
	if err != nil {
		t.Fatal(err)
	}
	return Meme{StoredName: storedName, ContentType: contentType, FilePath: "/uploads/" + storedName}
}

// decodeJPEGFile decodes the JPEG at path.
func decodeJPEGFile(t *testing.T, path string) image.Image {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	img, err := jpeg.Decode(file)
	if err != nil {
		t.Fatalf("%s is not a JPEG: %v", filepath.Base(path), err)
	}
	return img
}

// jpegSize is the pixel size of the JPEG at path.
func jpegSize(t *testing.T, path string) image.Point {
	t.Helper()
	return decodeJPEGFile(t, path).Bounds().Size()
}

// averageColor is the mean colour of a size x size square centred on (x, y),
// which smooths over JPEG noise.
func averageColor(img image.Image, x, y, size int) (r, g, b int) {
	count := 0
	for dy := -size / 2; dy <= size/2; dy++ {
		for dx := -size / 2; dx <= size/2; dx++ {
			cr, cg, cb, _ := img.At(x+dx, y+dy).RGBA()
			r, g, b = r+int(cr>>8), g+int(cg>>8), b+int(cb>>8)
			count++
		}
	}
	return r / count, g / count, b / count
}

// colorName says which of red, blue or the dark thumbnail background a patch
// of img looks like.
func colorName(img image.Image, x, y int) string {
	r, g, b := averageColor(img, x, y, 9)
	switch {
	case r > 150 && b < 100:
		return "red"
	case b > 150 && r < 100:
		return "blue"
	case r < 40 && g < 40 && b < 40:
		return "background"
	}
	return "other"
}

// noisyColor is red or blue with enough noise that a file of it compresses
// like a photo.
func noisyColor(rng *rand.Rand, red bool) color.RGBA {
	strong, weak := uint8(190+rng.IntN(60)), uint8(rng.IntN(50))
	if red {
		return color.RGBA{R: strong, G: weak, B: uint8(rng.IntN(50)), A: 255}
	}
	return color.RGBA{R: weak, G: uint8(rng.IntN(50)), B: strong, A: 255}
}

// leftRedRightBlue is a noisy picture whose left half is red and right half
// blue.
func leftRedRightBlue(width, height int) *image.RGBA {
	rng := rand.New(rand.NewPCG(7, 11))
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.SetRGBA(x, y, noisyColor(rng, x < width/2))
		}
	}
	return img
}

func TestLargeImageGetsADownscaledThumbnail(t *testing.T) {
	ResetPreviewPathCache()
	uploadDir, previewDir := t.TempDir(), t.TempDir()
	meme := writeTestImage(t, uploadDir, "big.png", "image/png", 2000, 1000)

	result, err := ensurePreviewAssetWithResult(uploadDir, previewDir, &meme)
	if err != nil || result != previewAssetGenerated {
		t.Fatalf("result = %q, err = %v; want a generated thumbnail", result, err)
	}
	if meme.PreviewPath != "/thumbnails/big.jpg" {
		t.Fatalf("PreviewPath = %q, want the thumbnail", meme.PreviewPath)
	}
	file, err := os.Open(filepath.Join(previewDir, "big.jpg"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	config, err := jpeg.DecodeConfig(file)
	if err != nil {
		t.Fatalf("thumbnail is not a JPEG: %v", err)
	}
	if config.Width != 640 || config.Height != 320 {
		t.Fatalf("thumbnail is %dx%d, want 640x320 (aspect ratio kept)", config.Width, config.Height)
	}

	// A list request for the same meme must now point the grid at the thumbnail.
	listed := Meme{StoredName: "big.png", ContentType: "image/png", FilePath: "/uploads/big.png"}
	decoratePreviewPath(&listed, previewDir)
	if listed.PreviewPath != "/thumbnails/big.jpg" {
		t.Fatalf("listed PreviewPath = %q, want the thumbnail", listed.PreviewPath)
	}

	if again, err := ensurePreviewAssetWithResult(uploadDir, previewDir, &meme); err != nil || again != previewAssetAlreadyExists {
		t.Fatalf("second run = %q, err = %v; want already_exists", again, err)
	}
}

func TestSmallImageKeepsTheOriginalAsItsPreview(t *testing.T) {
	ResetPreviewPathCache()
	uploadDir, previewDir := t.TempDir(), t.TempDir()
	meme := writeTestImage(t, uploadDir, "small.png", "image/png", 120, 90)

	if _, err := ensurePreviewAssetWithResult(uploadDir, previewDir, &meme); err != nil {
		t.Fatal(err)
	}
	if meme.PreviewPath != "/uploads/small.png" {
		t.Fatalf("PreviewPath = %q, want the original (already small)", meme.PreviewPath)
	}
	if _, err := os.Stat(filepath.Join(previewDir, "small.jpg")); !os.IsNotExist(err) {
		t.Fatalf("a thumbnail was written for an already-small image (stat err %v)", err)
	}
}

// writeAnimatedGIF stores a two-frame GIF: a noisy red first frame covering
// frameRect of a width x height screen, then a noisy blue frame covering all
// of it.
func writeAnimatedGIF(t *testing.T, path string, width, height int, frameRect image.Rectangle) {
	t.Helper()
	rng := rand.New(rand.NewPCG(3, 5))
	palette := color.Palette{}
	for i := 0; i < 32; i++ {
		palette = append(palette, noisyColor(rng, true))
	}
	for i := 0; i < 32; i++ {
		palette = append(palette, noisyColor(rng, false))
	}
	red := image.NewPaletted(frameRect, palette)
	for i := range red.Pix {
		red.Pix[i] = uint8(rng.IntN(32))
	}
	blue := image.NewPaletted(image.Rect(0, 0, width, height), palette)
	for i := range blue.Pix {
		blue.Pix[i] = uint8(32 + rng.IntN(32))
	}
	var buf bytes.Buffer
	animation := &gif.GIF{
		Image:  []*image.Paletted{red, blue},
		Delay:  []int{10, 10},
		Config: image.Config{ColorModel: palette, Width: width, Height: height},
	}
	if err := gif.EncodeAll(&buf, animation); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

// An animated GIF gets a still of its first frame, as a video gets a poster:
// the grid shows the still and the modal plays the original.
func TestAnimatedGIFGetsAStillOfItsFirstFrame(t *testing.T) {
	ResetPreviewPathCache()
	uploadDir, previewDir := t.TempDir(), t.TempDir()
	writeAnimatedGIF(t, filepath.Join(uploadDir, "anim.gif"), 800, 600, image.Rect(0, 0, 800, 600))
	meme := Meme{StoredName: "anim.gif", ContentType: "image/gif", FilePath: "/uploads/anim.gif"}

	result, err := ensurePreviewAssetWithResult(uploadDir, previewDir, &meme)
	if err != nil || result != previewAssetGenerated {
		t.Fatalf("result = %q, err = %v; want a generated still", result, err)
	}
	if meme.PreviewPath != "/thumbnails/anim.jpg" {
		t.Fatalf("PreviewPath = %q, want the still", meme.PreviewPath)
	}
	still := decodeJPEGFile(t, filepath.Join(previewDir, "anim.jpg"))
	if got := still.Bounds().Size(); got != image.Pt(640, 480) {
		t.Fatalf("still is %v, want 640x480", got)
	}
	if got := colorName(still, 320, 240); got != "red" {
		t.Fatalf("still looks %s, want the red first frame", got)
	}
}

// A GIF's first frame can cover only part of its screen; the rest of the
// still is the dark card background, not stretched frame.
func TestGIFFirstFrameCoveringPartOfTheScreen(t *testing.T) {
	ResetPreviewPathCache()
	uploadDir, previewDir := t.TempDir(), t.TempDir()
	writeAnimatedGIF(t, filepath.Join(uploadDir, "partial.gif"), 800, 600, image.Rect(0, 0, 400, 600))
	meme := Meme{StoredName: "partial.gif", ContentType: "image/gif", FilePath: "/uploads/partial.gif"}

	if result, err := ensurePreviewAssetWithResult(uploadDir, previewDir, &meme); err != nil || result != previewAssetGenerated {
		t.Fatalf("result = %q, err = %v; want a generated still", result, err)
	}
	still := decodeJPEGFile(t, filepath.Join(previewDir, "partial.jpg"))
	if got := still.Bounds().Size(); got != image.Pt(640, 480) {
		t.Fatalf("still is %v, want the whole 800x600 screen scaled to 640x480", got)
	}
	if left, right := colorName(still, 120, 240), colorName(still, 520, 240); left != "red" || right != "background" {
		t.Fatalf("still is %s on the left and %s on the right, want red and background", left, right)
	}
}

// A still that saves little next to its original is not worth serving
// instead of it: the original stays the preview and no file is left behind.
func TestThumbnailNoSmallerThanTheOriginalIsDropped(t *testing.T) {
	ResetPreviewPathCache()
	uploadDir, previewDir := t.TempDir(), t.TempDir()
	// Two flat frames make a GIF of a few dozen bytes; any JPEG of it, with
	// its tables, is bigger.
	palette := color.Palette{color.RGBA{R: 255, A: 255}, color.RGBA{B: 255, A: 255}}
	red, blue := image.NewPaletted(image.Rect(0, 0, 32, 32), palette), image.NewPaletted(image.Rect(0, 0, 32, 32), palette)
	for i := range blue.Pix {
		blue.Pix[i] = 1
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, &gif.GIF{Image: []*image.Paletted{red, blue}, Delay: []int{10, 10}}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(uploadDir, "tiny.gif"), buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	meme := Meme{StoredName: "tiny.gif", ContentType: "image/gif", FilePath: "/uploads/tiny.gif"}

	result, err := ensurePreviewAssetWithResult(uploadDir, previewDir, &meme)
	if err != nil || result != previewAssetUnsupported {
		t.Fatalf("result = %q, err = %v; want the original kept", result, err)
	}
	if meme.PreviewPath != "/uploads/tiny.gif" {
		t.Fatalf("PreviewPath = %q, want the original", meme.PreviewPath)
	}
	assertDirEmpty(t, previewDir)
}

func TestThumbnailWorthKeeping(t *testing.T) {
	for _, tc := range []struct {
		thumbnail, original int64
		want                bool
	}{
		{80, 100, true},
		{81, 100, false},
		{100, 100, false},
		{150, 100, false},
		{0, 100, false},
		{40_000, 5_100_000, true},
	} {
		if got := thumbnailWorthKeeping(tc.thumbnail, tc.original); got != tc.want {
			t.Errorf("thumbnailWorthKeeping(%d, %d) = %v, want %v", tc.thumbnail, tc.original, got, tc.want)
		}
	}
}

// withEXIFOrientation inserts an Exif APP1 segment carrying orientation right
// after a JPEG's start-of-image marker.
func withEXIFOrientation(jpegData []byte, orientation uint16, order binary.ByteOrder) []byte {
	tiff := make([]byte, 26)
	if order == binary.LittleEndian {
		copy(tiff, "II")
	} else {
		copy(tiff, "MM")
	}
	order.PutUint16(tiff[2:], 42)
	order.PutUint32(tiff[4:], 8)       // IFD0 offset
	order.PutUint16(tiff[8:], 1)       // one entry
	order.PutUint16(tiff[10:], 0x0112) // Orientation
	order.PutUint16(tiff[12:], 3)      // SHORT
	order.PutUint32(tiff[14:], 1)      // one value
	order.PutUint16(tiff[18:], orientation)
	payload := append([]byte("Exif\x00\x00"), tiff...)
	segment := []byte{0xff, 0xe1, 0, 0}
	binary.BigEndian.PutUint16(segment[2:], uint16(len(payload)+2))
	segment = append(segment, payload...)
	out := append([]byte{}, jpegData[:2]...)
	out = append(out, segment...)
	return append(out, jpegData[2:]...)
}

func TestJPEGOrientationReadsTheExifTag(t *testing.T) {
	var plain bytes.Buffer
	if err := jpeg.Encode(&plain, image.NewGray(image.Rect(0, 0, 8, 8)), nil); err != nil {
		t.Fatal(err)
	}
	if got := jpegOrientation(bytes.NewReader(plain.Bytes())); got != 0 {
		t.Fatalf("orientation without EXIF = %d, want 0", got)
	}
	for _, order := range []binary.ByteOrder{binary.LittleEndian, binary.BigEndian} {
		for orientation := uint16(1); orientation <= 8; orientation++ {
			tagged := withEXIFOrientation(plain.Bytes(), orientation, order)
			if got := jpegOrientation(bytes.NewReader(tagged)); got != int(orientation) {
				t.Fatalf("%v orientation %d read as %d", order, orientation, got)
			}
			if _, err := jpeg.Decode(bytes.NewReader(tagged)); err != nil {
				t.Fatalf("tagged test JPEG does not decode: %v", err)
			}
		}
	}
}

// TestOrientImageMatchesTheEXIFSpec checks every orientation against the EXIF
// definition, which names where the stored first row and first column are
// shown, rather than against the transform the code uses.
func TestOrientImageMatchesTheEXIFSpec(t *testing.T) {
	type side int
	const (
		top side = iota
		bottom
		left
		right
	)
	spec := map[int]struct{ firstRow, firstColumn side }{
		1: {top, left},
		2: {top, right},
		3: {bottom, right},
		4: {bottom, left},
		5: {left, top},
		6: {right, top},
		7: {right, bottom},
		8: {left, bottom},
	}
	const width, height = 3, 2
	stored := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			stored.SetRGBA(x, y, color.RGBA{R: uint8(10 * (x + 1)), G: uint8(10 * (y + 1)), A: 255})
		}
	}
	for orientation := 1; orientation <= 8; orientation++ {
		rule := spec[orientation]
		upright := orientImage(stored, orientation)
		wantSize := image.Pt(width, height)
		if rule.firstRow == left || rule.firstRow == right {
			wantSize = image.Pt(height, width)
		}
		if got := upright.Bounds().Size(); got != wantSize {
			t.Fatalf("orientation %d: upright image is %v, want %v", orientation, got, wantSize)
		}
		for sy := 0; sy < height; sy++ {
			for sx := 0; sx < width; sx++ {
				// Where the spec says stored pixel (sx, sy) is shown.
				var x, y int
				switch rule.firstRow {
				case top, bottom:
					x, y = sx, sy
					if rule.firstRow == bottom {
						y = height - 1 - sy
					}
					if rule.firstColumn == right {
						x = width - 1 - sx
					}
				case left, right:
					x, y = sy, sx
					if rule.firstRow == right {
						x = height - 1 - sy
					}
					if rule.firstColumn == bottom {
						y = width - 1 - sx
					}
				}
				if got, want := upright.RGBAAt(x, y), stored.RGBAAt(sx, sy); got != want {
					t.Fatalf("orientation %d: upright (%d,%d) = %v, want stored (%d,%d) = %v", orientation, x, y, got, sx, sy, want)
				}
			}
		}
	}
}

// A phone photo is stored sideways with an EXIF orientation; its thumbnail
// must look the way the browser shows the original, not sideways.
func TestRotatedJPEGThumbnailIsTurnedUpright(t *testing.T) {
	var plain bytes.Buffer
	if err := jpeg.Encode(&plain, leftRedRightBlue(1600, 800), &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		orientation       uint16
		size              image.Point
		first, firstPoint string // colour at the thumbnail's top/left
		last, lastPoint   string // colour at its bottom/right
	}{
		{1, image.Pt(640, 320), "red", "left", "blue", "right"},
		{3, image.Pt(640, 320), "blue", "left", "red", "right"},
		{6, image.Pt(640, 1280), "red", "top", "blue", "bottom"},
		{8, image.Pt(640, 1280), "blue", "top", "red", "bottom"},
	} {
		ResetPreviewPathCache()
		uploadDir, previewDir := t.TempDir(), t.TempDir()
		if err := os.WriteFile(filepath.Join(uploadDir, "photo.jpg"), withEXIFOrientation(plain.Bytes(), tc.orientation, binary.BigEndian), 0o600); err != nil {
			t.Fatal(err)
		}
		meme := Meme{StoredName: "photo.jpg", ContentType: "image/jpeg", FilePath: "/uploads/photo.jpg"}
		if result, err := ensurePreviewAssetWithResult(uploadDir, previewDir, &meme); err != nil || result != previewAssetGenerated {
			t.Fatalf("orientation %d: result = %q, err = %v; want a generated thumbnail", tc.orientation, result, err)
		}
		thumbnail := decodeJPEGFile(t, filepath.Join(previewDir, "photo.jpg"))
		if got := thumbnail.Bounds().Size(); got != tc.size {
			t.Fatalf("orientation %d: thumbnail is %v, want %v", tc.orientation, got, tc.size)
		}
		firstX, firstY := tc.size.X/4, tc.size.Y/2
		lastX, lastY := tc.size.X*3/4, tc.size.Y/2
		if tc.firstPoint == "top" {
			firstX, firstY = tc.size.X/2, tc.size.Y/4
			lastX, lastY = tc.size.X/2, tc.size.Y*3/4
		}
		if got := colorName(thumbnail, firstX, firstY); got != tc.first {
			t.Errorf("orientation %d: %s of the thumbnail is %s, want %s", tc.orientation, tc.firstPoint, got, tc.first)
		}
		if got := colorName(thumbnail, lastX, lastY); got != tc.last {
			t.Errorf("orientation %d: %s of the thumbnail is %s, want %s", tc.orientation, tc.lastPoint, got, tc.last)
		}
	}
}

// fakeFFmpegCall records one render the code asked ffmpeg for.
type fakeFFmpegCall struct {
	args     []string
	priority mediaPriority
}

func (c fakeFFmpegCall) input() string  { return argAfter(c.args, "-i") }
func (c fakeFFmpegCall) output() string { return c.args[len(c.args)-1] }

// argAfter returns the argument following flag, or "" without one.
func argAfter(args []string, flag string) string {
	if i := slices.Index(args, flag); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

// useFakeFFmpeg plays ffmpeg's part in thumbnail renders for the rest of the
// test, since ffmpeg is only installed in the production image. respond does
// what ffmpeg would to the call's output file and returns its exit error.
func useFakeFFmpeg(t *testing.T, respond func(call fakeFFmpegCall) error) *[]fakeFFmpegCall {
	t.Helper()
	var calls []fakeFFmpegCall
	previous := runThumbnailFFmpeg
	runThumbnailFFmpeg = func(_ context.Context, priority mediaPriority, args ...string) ([]byte, error) {
		call := fakeFFmpegCall{args: append([]string(nil), args...), priority: priority}
		calls = append(calls, call)
		return nil, respond(call)
	}
	t.Cleanup(func() { runThumbnailFFmpeg = previous })
	return &calls
}

// writeFrame writes a width x height JPEG to path, as ffmpeg writes a frame.
func writeFrame(path string, width, height int) error {
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewGray(image.Rect(0, 0, width, height)), nil); err != nil {
		return err
	}
	return os.WriteFile(path, buf.Bytes(), 0o600)
}

func assertDirEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		names := make([]string, len(entries))
		for i, entry := range entries {
			names[i] = entry.Name()
		}
		t.Fatalf("%s holds %v, want nothing left behind", dir, names)
	}
}

// Go has no WebP decoder, so a WebP's thumbnail comes from ffmpeg.
func TestWebPThumbnailComesFromFFmpeg(t *testing.T) {
	ResetPreviewPathCache()
	uploadDir, previewDir := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(uploadDir, "pic.webp"), bytes.Repeat([]byte("RIFF....WEBPVP8 "), 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	calls := useFakeFFmpeg(t, func(call fakeFFmpegCall) error { return writeFrame(call.output(), 300, 200) })
	meme := Meme{StoredName: "pic.webp", ContentType: "image/webp", FilePath: "/uploads/pic.webp"}

	result, err := ensurePreviewAssetWithResult(uploadDir, previewDir, &meme)
	if err != nil || result != previewAssetGenerated {
		t.Fatalf("result = %q, err = %v; want a generated thumbnail", result, err)
	}
	if meme.PreviewPath != "/thumbnails/pic.jpg" {
		t.Fatalf("PreviewPath = %q, want the thumbnail", meme.PreviewPath)
	}
	if len(*calls) != 1 {
		t.Fatalf("ffmpeg ran %d times, want once", len(*calls))
	}
	call := (*calls)[0]
	if call.input() != filepath.Join(uploadDir, "pic.webp") || argAfter(call.args, "-f") != "webp_pipe" || call.priority != mediaPriorityNormal {
		t.Fatalf("ffmpeg read %q at priority %d, want the upload at normal priority", call.input(), call.priority)
	}
	if filepath.Dir(call.output()) != previewDir || !strings.HasSuffix(call.output(), ".jpg") {
		t.Fatalf("ffmpeg wrote %q, want a .jpg temporary file beside the thumbnails", call.output())
	}
	if entries, _ := os.ReadDir(previewDir); len(entries) != 1 {
		t.Fatalf("thumbnails directory holds %d files, want only the thumbnail", len(entries))
	}
}

func TestFFmpegImageFailuresKeepTheOriginal(t *testing.T) {
	for name, respond := range map[string]func(fakeFFmpegCall) error{
		"ffmpeg fails":        func(fakeFFmpegCall) error { return errors.New("exit status 1") },
		"ffmpeg is missing":   func(fakeFFmpegCall) error { return &exec.Error{Name: "ffmpeg", Err: exec.ErrNotFound} },
		"ffmpeg writes none":  func(fakeFFmpegCall) error { return nil },
		"thumbnail too large": func(call fakeFFmpegCall) error { return writeFrame(call.output(), 640, 640) },
	} {
		t.Run(name, func(t *testing.T) {
			ResetPreviewPathCache()
			uploadDir, previewDir := t.TempDir(), t.TempDir()
			if err := os.WriteFile(filepath.Join(uploadDir, "pic.webp"), []byte("RIFF....WEBPVP8 tiny"), 0o600); err != nil {
				t.Fatal(err)
			}
			useFakeFFmpeg(t, respond)
			meme := Meme{StoredName: "pic.webp", ContentType: "image/webp", FilePath: "/uploads/pic.webp"}

			if _, err := ensurePreviewAssetWithResult(uploadDir, previewDir, &meme); err != nil {
				t.Fatalf("a failed thumbnail must not fail the upload: %v", err)
			}
			if meme.PreviewPath != "/uploads/pic.webp" {
				t.Fatalf("PreviewPath = %q, want the original", meme.PreviewPath)
			}
			assertDirEmpty(t, previewDir)
		})
	}
}

// writePNGHeader writes a PNG that declares width x height but holds no image
// data, padded to size bytes: enough for image.DecodeConfig.
func writePNGHeader(t *testing.T, path string, width, height uint32, size int) {
	t.Helper()
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:], width)
	binary.BigEndian.PutUint32(ihdr[4:], height)
	ihdr[8], ihdr[9] = 8, 2 // 8-bit RGB
	chunk := append([]byte("IHDR"), ihdr...)
	var buf bytes.Buffer
	buf.WriteString("\x89PNG\r\n\x1a\n")
	_ = binary.Write(&buf, binary.BigEndian, uint32(len(ihdr)))
	buf.Write(chunk)
	_ = binary.Write(&buf, binary.BigEndian, crc32.ChecksumIEEE(chunk))
	buf.Write(make([]byte, max(0, size-buf.Len())))
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

// An image over the decode limit is not decoded in the server process; ffmpeg
// makes its thumbnail in a separate one.
func TestImageOverThePixelLimitGoesToFFmpeg(t *testing.T) {
	ResetPreviewPathCache()
	uploadDir, previewDir := t.TempDir(), t.TempDir()
	writePNGHeader(t, filepath.Join(uploadDir, "huge.png"), 8000, 6000, 1<<20)
	calls := useFakeFFmpeg(t, func(call fakeFFmpegCall) error { return writeFrame(call.output(), 640, 480) })
	meme := Meme{StoredName: "huge.png", ContentType: "image/png", FilePath: "/uploads/huge.png"}

	result, err := ensurePreviewAssetWithResult(uploadDir, previewDir, &meme)
	if err != nil || result != previewAssetGenerated {
		t.Fatalf("result = %q, err = %v; want a generated thumbnail", result, err)
	}
	if len(*calls) != 1 || (*calls)[0].input() != filepath.Join(uploadDir, "huge.png") || argAfter((*calls)[0].args, "-f") != "png_pipe" {
		t.Fatalf("ffmpeg calls = %+v, want one reading the upload as png_pipe", *calls)
	}
}

func TestImageThumbnailFFmpegArgs(t *testing.T) {
	for _, tc := range []struct {
		orientation int
		filter      string
	}{
		{0, "scale='min(640,iw)':'min(1280,ih)':force_original_aspect_ratio=decrease"},
		{1, "scale='min(640,iw)':'min(1280,ih)':force_original_aspect_ratio=decrease"},
		{3, "scale='min(640,iw)':'min(1280,ih)':force_original_aspect_ratio=decrease,hflip,vflip"},
		{6, "scale='min(1280,iw)':'min(640,ih)':force_original_aspect_ratio=decrease,transpose=clock"},
		{8, "scale='min(1280,iw)':'min(640,ih)':force_original_aspect_ratio=decrease,transpose=cclock"},
	} {
		args := imageThumbnailFFmpegArgs("in.jpg", "out.jpg", "jpeg_pipe", tc.orientation)
		if got := argAfter(args, "-vf"); got != tc.filter {
			t.Errorf("orientation %d: filter = %q, want %q", tc.orientation, got, tc.filter)
		}
		if argAfter(args, "-q:v") != imageThumbnailFFmpegQuality || argAfter(args, "-frames:v") != "1" || args[len(args)-1] != "out.jpg" {
			t.Errorf("orientation %d: args = %v", tc.orientation, args)
		}
		// -noautorotate and -f are input options, so they have to come before -i.
		input := slices.Index(args, "-i")
		if noRotate := slices.Index(args, "-noautorotate"); noRotate < 0 || noRotate > input {
			t.Errorf("orientation %d: -noautorotate missing or after -i: %v", tc.orientation, args)
		}
		if format := slices.Index(args, "-f"); format < 0 || format > input || args[format+1] != "jpeg_pipe" {
			t.Errorf("orientation %d: -f jpeg_pipe missing or after -i: %v", tc.orientation, args)
		}
	}
	if args := imageThumbnailFFmpegArgs("in.bin", "out.jpg", "", 0); slices.Contains(args, "-f") {
		t.Errorf("an unknown format should be left to probing: %v", args)
	}
}

// ffmpeg probes a large JPEG as image2, by its extension, and image2 is not on
// the demuxer whitelist; naming the format keeps the render on one that is.
func TestImageDemuxerNamesWhitelistedFormats(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		header string
		want   string
	}{
		{"\xff\xd8\xff\xe1 exif", "jpeg_pipe"},
		{"\x89PNG\r\n\x1a\n....", "png_pipe"},
		{"GIF89a......", "gif"},
		{"RIFF\x10\x00\x00\x00WEBPVP8 ", "webp_pipe"},
		{"II*\x00........", "tiff_pipe"},
		{"MM\x00*........", "tiff_pipe"},
		{"BM..........", "bmp_pipe"},
		{"<svg xmlns=", ""},
		{"", ""},
	} {
		path := filepath.Join(dir, "image")
		if err := os.WriteFile(path, []byte(tc.header), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := imageDemuxer(path)
		if err != nil || got != tc.want {
			t.Errorf("imageDemuxer(%q) = %q, %v; want %q", tc.header, got, err, tc.want)
		}
		if got != "" && !slices.Contains(strings.Split(localMediaFormats, ","), got) {
			t.Errorf("%q is not on the demuxer whitelist", got)
		}
	}
}

func TestUndecodableImageFallsBackToTheOriginal(t *testing.T) {
	ResetPreviewPathCache()
	uploadDir, previewDir := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(uploadDir, "broken.png"), []byte("not really a png"), 0o600); err != nil {
		t.Fatal(err)
	}
	useFakeFFmpeg(t, func(fakeFFmpegCall) error { return errors.New("Invalid data found when processing input") })
	meme := Meme{StoredName: "broken.png", ContentType: "image/png", FilePath: "/uploads/broken.png"}

	if _, err := ensurePreviewAssetWithResult(uploadDir, previewDir, &meme); err != nil {
		t.Fatalf("an undecodable image must not fail the upload: %v", err)
	}
	if meme.PreviewPath != "/uploads/broken.png" {
		t.Fatalf("PreviewPath = %q, want the original", meme.PreviewPath)
	}
}
