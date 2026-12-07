package accessor

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif" // register the GIF decoder: an animated GIF's first frame is its still
	"image/jpeg"
	_ "image/png" // register the PNG decoder for image.Decode
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Grid cards are a few hundred CSS pixels wide, so a 640px-wide JPEG covers a
// 2x display. The height cap keeps a very tall screenshot from producing a
// thumbnail as heavy as the original.
const (
	imageThumbnailMaxWidth  = 640
	imageThumbnailMaxHeight = 1280
	// An image already within the thumbnail bounds and under this size is
	// served as its own preview; re-encoding it would save nothing.
	imageThumbnailSkipBytes = 200 << 10
	// Decoding holds the whole bitmap in memory (twice, briefly). Past this
	// many pixels the image goes to ffmpeg instead, so the spike lands in a
	// separate, time-limited process rather than on the server's heap.
	imageThumbnailMaxPixels = 16_000_000
	imageThumbnailQuality   = 82
	// ffmpeg's JPEG quality scale runs from 2 (best) to 31 and does not line
	// up with Go's: measured on screenshots, 8 gives about the size of
	// imageThumbnailQuality, where 3 came out nearly three times larger.
	imageThumbnailFFmpegQuality = "8"
)

// imageThumbnailBackground sits behind transparent pixels, which JPEG cannot
// store. It matches the dark card the grid draws transparent images on.
var imageThumbnailBackground = color.RGBA{R: 0x11, G: 0x14, B: 0x18, A: 0xff}

// errImageThumbnailSkipped reports that an image should keep its original file
// as the preview because it is already small enough.
var errImageThumbnailSkipped = errors.New("image thumbnail skipped")

// errImageThumbnailNotSmaller reports a thumbnail that was rendered but came
// out too close to the original's size to be worth serving in its place: a
// well-compressed screenshot or a tiny animation can re-encode no smaller.
// The original stays the preview, as for a skipped image.
var errImageThumbnailNotSmaller = fmt.Errorf("%w: not meaningfully smaller than the original", errImageThumbnailSkipped)

// thumbnailWorthKeeping reports whether a thumbnail of thumbnailSize bytes
// saves enough over its original of originalSize bytes, at most 80% of it, to
// be served instead. Below that saving, the original's full quality wins.
func thumbnailWorthKeeping(thumbnailSize, originalSize int64) bool {
	return thumbnailSize > 0 && thumbnailSize*5 <= originalSize*4
}

// generateImageThumbnail writes a downscaled JPEG of the image at inputPath to
// outputPath. It returns errImageThumbnailSkipped, or an error wrapping it,
// when the original should be used as the preview instead.
//
// JPEG, PNG and GIF are decoded here. An animated GIF becomes a still of its
// first frame, the way a video becomes a poster frame: the grid shows the
// still and the modal plays the original. Formats the standard library cannot
// read (WebP, BMP, TIFF, ...) and images too large to decode in this process
// go to ffmpeg, run at priority.
func generateImageThumbnail(inputPath, outputPath string, priority mediaPriority) error {
	file, err := os.Open(inputPath)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return err
	}

	config, format, err := image.DecodeConfig(bufio.NewReader(file))
	if err != nil {
		// No standard-library decoder, or a file Go rejects: ffmpeg may
		// still read it, and keeps the original as the preview if not.
		return generateImageThumbnailWithFFmpeg(inputPath, outputPath, info.Size(), 0, priority)
	}
	if config.Width <= 0 || config.Height <= 0 {
		return errImageThumbnailSkipped
	}
	orientation := 0
	if format == "jpeg" {
		// Browsers turn a JPEG upright by its EXIF orientation. A re-encoded
		// thumbnail has no EXIF, so it is turned upright here instead.
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return err
		}
		orientation = jpegOrientation(bufio.NewReader(file))
	}
	displayWidth, displayHeight := config.Width, config.Height
	if orientationSwapsAxes(orientation) {
		displayWidth, displayHeight = displayHeight, displayWidth
	}
	width, height := fitWithin(displayWidth, displayHeight, imageThumbnailMaxWidth, imageThumbnailMaxHeight)
	// A GIF's file size says little about its first frame, since it holds
	// every frame, so even a small one gets its still; the size check after
	// encoding keeps the original when the still saves nothing.
	if format != "gif" && width == displayWidth && height == displayHeight && info.Size() <= imageThumbnailSkipBytes {
		return errImageThumbnailSkipped
	}
	if int64(config.Width)*int64(config.Height) > imageThumbnailMaxPixels {
		return generateImageThumbnailWithFFmpeg(inputPath, outputPath, info.Size(), orientation, priority)
	}

	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	// For a GIF this decodes only the first frame.
	source, _, err := image.Decode(bufio.NewReader(file))
	if err != nil {
		// Go's decoders are strict; ffmpeg reads many slightly malformed
		// files (a GIF with trailing junk, say) that browsers show fine.
		return generateImageThumbnailWithFFmpeg(inputPath, outputPath, info.Size(), orientation, priority)
	}

	// Scale in the stored orientation, where the pixels are, then turn the
	// small result upright: much cheaper than turning the original.
	storedWidth, storedHeight := width, height
	if orientationSwapsAxes(orientation) {
		storedWidth, storedHeight = height, width
	}
	canvas := image.Rect(0, 0, config.Width, config.Height)
	thumbnail := orientImage(downscaleOnto(source, canvas, storedWidth, storedHeight, imageThumbnailBackground), orientation)

	// Encode beside the target and rename, so a crash or a concurrent reader
	// never sees a half-written thumbnail.
	temp, err := os.CreateTemp(filepath.Dir(outputPath), ".thumb-*.tmp")
	if err != nil {
		return err
	}
	writer := bufio.NewWriter(temp)
	encodeErr := jpeg.Encode(writer, thumbnail, &jpeg.Options{Quality: imageThumbnailQuality})
	if encodeErr == nil {
		encodeErr = writer.Flush()
	}
	closeErr := temp.Close()
	if err := errors.Join(encodeErr, closeErr); err != nil {
		_ = os.Remove(temp.Name())
		return err
	}
	return installImageThumbnail(temp.Name(), outputPath, info.Size())
}

// generateImageThumbnailWithFFmpeg renders the thumbnail of an image Go cannot
// or should not decode itself. orientation is the original's EXIF orientation
// (0 when unknown); ffmpeg does not apply it to a still image, so the filter
// does. If ffmpeg is missing or fails, the error says so and the caller keeps
// the original as the preview.
func generateImageThumbnailWithFFmpeg(inputPath, outputPath string, originalSize int64, orientation int, priority mediaPriority) error {
	demuxer, err := imageDemuxer(inputPath)
	if err != nil {
		return err
	}
	tempPath, err := reserveThumbnailTemp(filepath.Dir(outputPath))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	output, err := runThumbnailFFmpeg(ctx, priority, imageThumbnailFFmpegArgs(inputPath, tempPath, demuxer, orientation)...)
	if err == nil {
		err = requireRenderedFrame(tempPath)
	}
	if err != nil {
		_ = os.Remove(tempPath)
		return ffmpegFailure(err, output)
	}
	return installImageThumbnail(tempPath, outputPath, originalSize)
}

// imageThumbnailFFmpegArgs renders one frame of inputPath to outputPath,
// fitted within the image thumbnail bounds and turned upright by its EXIF
// orientation. demuxer, when not empty, is the input format to read it as
// (see imageDemuxer). -noautorotate keeps an ffmpeg that does read EXIF
// orientation from turning the picture a second time.
func imageThumbnailFFmpegArgs(inputPath, outputPath, demuxer string, orientation int) []string {
	maxWidth, maxHeight := imageThumbnailMaxWidth, imageThumbnailMaxHeight
	if orientationSwapsAxes(orientation) {
		// Scaling happens before the turn, so it fits the stored shape.
		maxWidth, maxHeight = maxHeight, maxWidth
	}
	filters := []string{fitWithinFilter(maxWidth, maxHeight)}
	if turn := orientationFilter(orientation); turn != "" {
		filters = append(filters, turn)
	}
	args := []string{"-y", "-noautorotate"}
	if demuxer != "" {
		args = append(args, "-f", demuxer)
	}
	return append(args,
		"-i", inputPath,
		"-frames:v", "1",
		"-vf", strings.Join(filters, ","),
		"-q:v", imageThumbnailFFmpegQuality,
		outputPath,
	)
}

// imageDemuxer names the ffmpeg demuxer for the image at path from its first
// bytes, or "" to let ffmpeg probe. Left to probe, ffmpeg picks its image2
// demuxer for a large JPEG or a BMP because of the file extension, and image2
// is deliberately not in localMediaFormats (it reads numbered sequences of
// other files), so the render would be refused.
func imageDemuxer(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	header := make([]byte, 12)
	n, err := io.ReadFull(file, header)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return "", err
	}
	header = header[:n]
	switch {
	case bytes.HasPrefix(header, []byte{0xff, 0xd8, 0xff}):
		return "jpeg_pipe", nil
	case bytes.HasPrefix(header, []byte("\x89PNG\r\n\x1a\n")):
		return "png_pipe", nil
	case bytes.HasPrefix(header, []byte("GIF8")):
		return "gif", nil
	case bytes.HasPrefix(header, []byte("RIFF")) && len(header) == 12 && string(header[8:]) == "WEBP":
		return "webp_pipe", nil
	case bytes.HasPrefix(header, []byte("II*\x00")), bytes.HasPrefix(header, []byte("MM\x00*")):
		return "tiff_pipe", nil
	case bytes.HasPrefix(header, []byte("BM")):
		return "bmp_pipe", nil
	}
	return "", nil
}

// orientationFilter is the ffmpeg filter that does what orientImage does.
func orientationFilter(orientation int) string {
	switch orientation {
	case 2:
		return "hflip"
	case 3:
		return "hflip,vflip"
	case 4:
		return "vflip"
	case 5:
		return "transpose=cclock_flip"
	case 6:
		return "transpose=clock"
	case 7:
		return "transpose=clock_flip"
	case 8:
		return "transpose=cclock"
	}
	return ""
}

// installImageThumbnail moves a finished thumbnail into place, unless it is
// not worth serving instead of an original of originalSize bytes.
func installImageThumbnail(tempPath, outputPath string, originalSize int64) error {
	info, err := os.Stat(tempPath)
	if err != nil {
		_ = os.Remove(tempPath)
		return err
	}
	if !thumbnailWorthKeeping(info.Size(), originalSize) {
		_ = os.Remove(tempPath)
		return errImageThumbnailNotSmaller
	}
	return installThumbnail(tempPath, outputPath)
}

// fitWithin scales width x height down, keeping the aspect ratio, until it
// fits inside maxWidth x maxHeight. It never scales up.
func fitWithin(width, height, maxWidth, maxHeight int) (int, int) {
	outWidth, outHeight := width, height
	if outWidth > maxWidth {
		outHeight = max(1, int(int64(outHeight)*int64(maxWidth)/int64(outWidth)))
		outWidth = maxWidth
	}
	if outHeight > maxHeight {
		outWidth = max(1, int(int64(outWidth)*int64(maxHeight)/int64(outHeight)))
		outHeight = maxHeight
	}
	return outWidth, outHeight
}

// fitWithinFilter is fitWithin as an ffmpeg scale filter: it scales down,
// keeping the aspect ratio, to fit inside maxWidth x maxHeight, and never up.
func fitWithinFilter(maxWidth, maxHeight int) string {
	return fmt.Sprintf("scale='min(%d,iw)':'min(%d,ih)':force_original_aspect_ratio=decrease", maxWidth, maxHeight)
}

// downscaleOnto flattens source over background and box-filters it down to
// width x height: every output pixel is the average of the source pixels it
// covers, which is what keeps downscaled text and line art from aliasing.
// canvas is the full picture's area; a GIF frame can cover only part of its
// logical screen, and the rest shows the background.
func downscaleOnto(source image.Image, canvas image.Rectangle, width, height int, background color.RGBA) *image.RGBA {
	srcWidth, srcHeight := canvas.Dx(), canvas.Dy()

	flat := image.NewRGBA(image.Rect(0, 0, srcWidth, srcHeight))
	draw.Draw(flat, flat.Bounds(), &image.Uniform{C: background}, image.Point{}, draw.Src)
	bounds := source.Bounds()
	draw.Draw(flat, bounds.Sub(canvas.Min), source, bounds.Min, draw.Over)
	if width == srcWidth && height == srcHeight {
		return flat
	}

	out := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		y0 := y * srcHeight / height
		y1 := max((y+1)*srcHeight/height, y0+1)
		for x := 0; x < width; x++ {
			x0 := x * srcWidth / width
			x1 := max((x+1)*srcWidth/width, x0+1)
			var r, g, b, count uint64
			for sy := y0; sy < y1; sy++ {
				row := flat.Pix[sy*flat.Stride+x0*4 : sy*flat.Stride+x1*4]
				for i := 0; i < len(row); i += 4 {
					r += uint64(row[i])
					g += uint64(row[i+1])
					b += uint64(row[i+2])
				}
				count += uint64(x1 - x0)
			}
			offset := y*out.Stride + x*4
			out.Pix[offset] = uint8(r / count)
			out.Pix[offset+1] = uint8(g / count)
			out.Pix[offset+2] = uint8(b / count)
			out.Pix[offset+3] = 0xff
		}
	}
	return out
}

// orientationSwapsAxes reports whether an EXIF orientation includes a
// quarter turn (5-8), so the picture's displayed width is its stored height.
func orientationSwapsAxes(orientation int) bool {
	return orientation >= 5 && orientation <= 8
}

// orientImage returns img turned upright by its EXIF orientation, the way a
// browser shows the original. Orientation 1, and anything outside 1-8, leaves
// it as it is.
func orientImage(img *image.RGBA, orientation int) *image.RGBA {
	if orientation < 2 || orientation > 8 {
		return img
	}
	bounds := img.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	outWidth, outHeight := width, height
	if orientationSwapsAxes(orientation) {
		outWidth, outHeight = height, width
	}
	out := image.NewRGBA(image.Rect(0, 0, outWidth, outHeight))
	for y := 0; y < outHeight; y++ {
		for x := 0; x < outWidth; x++ {
			sx, sy := orientedSourcePixel(orientation, x, y, width, height)
			from := img.PixOffset(bounds.Min.X+sx, bounds.Min.Y+sy)
			to := out.PixOffset(x, y)
			copy(out.Pix[to:to+4], img.Pix[from:from+4])
		}
	}
	return out
}

// orientedSourcePixel maps pixel (x, y) of the upright picture back to the
// stored pixel shown there, for a stored image of width x height. The EXIF
// tag names where the stored first row and first column end up: orientation
// 6, for one, puts the first row on the right and the first column at the
// top, which is a quarter turn clockwise.
func orientedSourcePixel(orientation, x, y, width, height int) (int, int) {
	switch orientation {
	case 2: // mirrored
		return width - 1 - x, y
	case 3: // half turn
		return width - 1 - x, height - 1 - y
	case 4: // flipped upside down
		return x, height - 1 - y
	case 5: // mirrored across the main diagonal
		return y, x
	case 6: // quarter turn clockwise
		return y, height - 1 - x
	case 7: // mirrored across the other diagonal
		return width - 1 - y, height - 1 - x
	case 8: // quarter turn anticlockwise
		return width - 1 - y, x
	}
	return x, y
}

// jpegOrientation returns the EXIF orientation (1-8) of a JPEG, or 0 when it
// has none or cannot be read. It walks the segment headers up to the first
// scan and reads tag 0x0112 from IFD0 of an Exif APP1 segment.
func jpegOrientation(reader io.Reader) int {
	var marker [2]byte
	if _, err := io.ReadFull(reader, marker[:]); err != nil || marker[0] != 0xff || marker[1] != 0xd8 {
		return 0
	}
	for {
		if _, err := io.ReadFull(reader, marker[:]); err != nil || marker[0] != 0xff {
			return 0
		}
		if marker[1] == 0xda || marker[1] == 0xd9 { // start of scan / end of image
			return 0
		}
		var size [2]byte
		if _, err := io.ReadFull(reader, size[:]); err != nil {
			return 0
		}
		length := int(binary.BigEndian.Uint16(size[:])) - 2
		if length < 0 {
			return 0
		}
		segment := make([]byte, length)
		if _, err := io.ReadFull(reader, segment); err != nil {
			return 0
		}
		if marker[1] != 0xe1 || len(segment) < 14 || string(segment[:6]) != "Exif\x00\x00" {
			continue
		}
		return tiffOrientation(segment[6:])
	}
}

// tiffOrientation reads the orientation tag from the first IFD of a TIFF blob.
func tiffOrientation(tiff []byte) int {
	if len(tiff) < 8 {
		return 0
	}
	var order binary.ByteOrder
	switch string(tiff[:2]) {
	case "II":
		order = binary.LittleEndian
	case "MM":
		order = binary.BigEndian
	default:
		return 0
	}
	offset := int(order.Uint32(tiff[4:8]))
	if offset < 8 || offset+2 > len(tiff) {
		return 0
	}
	entries := int(order.Uint16(tiff[offset : offset+2]))
	for i := 0; i < entries; i++ {
		start := offset + 2 + i*12
		if start+12 > len(tiff) {
			return 0
		}
		if order.Uint16(tiff[start:start+2]) != 0x0112 {
			continue
		}
		value := int(order.Uint16(tiff[start+8 : start+10]))
		if value < 1 || value > 8 {
			return 0
		}
		return value
	}
	return 0
}
