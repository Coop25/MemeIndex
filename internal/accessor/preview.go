package accessor

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"image/jpeg"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

var ffmpegWarningOnce sync.Once

// Uploaded playlists are not self-contained media. Disallow demuxers that can
// open referenced files/URLs, and disallow network protocols for all inputs.
const localMediaFormats = "mov,matroska,avi,mpeg,mpegts,mp3,wav,flac,ogg,aac,flv,asf,gif,apng,png_pipe,jpeg_pipe,webp_pipe,bmp_pipe,tiff_pipe"

func localMediaCommand(ctx context.Context, binary string, args ...string) *exec.Cmd {
	flags := []string{"-v", "error", "-protocol_whitelist", "file", "-format_whitelist", localMediaFormats}
	return exec.CommandContext(ctx, binary, append(flags, args...)...)
}

type boundedMediaOutput struct{ data []byte }

func (b *boundedMediaOutput) Write(p []byte) (int, error) {
	n := len(p)
	if remaining := 16*1024 - len(b.data); remaining > 0 {
		b.data = append(b.data, p[:min(remaining, len(p))]...)
	}
	return n, nil
}
func runMediaCommand(cmd *exec.Cmd) ([]byte, error) {
	var output boundedMediaOutput
	cmd.Stdout, cmd.Stderr = &output, &output
	err := cmd.Run()
	return output.data, err
}

// mediaPriority is how urgently an ffmpeg run is wanted. A thumbnail for an
// upload has someone waiting on it. The startup backfill can take its time,
// and with thousands of files to work through it must not compete with
// serving requests.
type mediaPriority int

const (
	mediaPriorityNormal mediaPriority = iota
	mediaPriorityBackground
)

// runMediaCommandAt is runMediaCommand with the child's CPU priority lowered
// for background work (on Linux; elsewhere it runs as it is).
func runMediaCommandAt(cmd *exec.Cmd, priority mediaPriority) ([]byte, error) {
	if priority != mediaPriorityBackground {
		return runMediaCommand(cmd)
	}
	var output boundedMediaOutput
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		return output.data, err
	}
	lowerProcessPriority(cmd.Process.Pid)
	err := cmd.Wait()
	return output.data, err
}

// runThumbnailFFmpeg runs one ffmpeg thumbnail render. It is a variable so
// tests can check the arguments and play ffmpeg's part: ffmpeg is only
// installed in the production image.
var runThumbnailFFmpeg = func(ctx context.Context, priority mediaPriority, args ...string) ([]byte, error) {
	return runMediaCommandAt(localMediaCommand(ctx, "ffmpeg", args...), priority)
}

// errFFmpegNoFrame reports an ffmpeg run that exited cleanly without writing
// a frame, as a seek past the end of a short clip does.
var errFFmpegNoFrame = errors.New("ffmpeg wrote no frame")

// ffmpegFailure adds ffmpeg's own diagnostics, if it printed any, to err.
func ffmpegFailure(err error, output []byte) error {
	if detail := strings.TrimSpace(string(output)); detail != "" {
		return fmt.Errorf("ffmpeg: %w: %s", err, detail)
	}
	return fmt.Errorf("ffmpeg: %w", err)
}

// reserveThumbnailTemp creates an empty file beside the thumbnails for ffmpeg
// to render into. It ends in .jpg because ffmpeg picks its output format from
// the extension; the leading dot keeps it out of the storage orphan scan.
func reserveThumbnailTemp(dir string) (string, error) {
	temp, err := os.CreateTemp(dir, ".thumb-*.jpg")
	if err != nil {
		return "", err
	}
	if err := temp.Close(); err != nil {
		_ = os.Remove(temp.Name())
		return "", err
	}
	return temp.Name(), nil
}

// requireRenderedFrame checks that ffmpeg wrote something to path: when it
// finds no frame to render, it can exit cleanly and leave the file empty.
func requireRenderedFrame(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.Size() == 0 {
		return errFFmpegNoFrame
	}
	return nil
}

// installThumbnail renames a finished thumbnail over outputPath, so a request
// never sees a half-written one: it gets the old file or the new one. The new
// modification time makes browsers fetch the new file when they next
// revalidate. On failure the temporary file is removed.
func installThumbnail(tempPath, outputPath string) error {
	if err := os.Chmod(tempPath, 0o644); err != nil {
		_ = os.Remove(tempPath)
		return err
	}
	if err := os.Rename(tempPath, outputPath); err != nil {
		_ = os.Remove(tempPath)
		return err
	}
	return nil
}

type previewAssetResult string

const (
	previewAssetUnsupported   previewAssetResult = "unsupported"
	previewAssetAlreadyExists previewAssetResult = "already_exists"
	previewAssetGenerated     previewAssetResult = "generated"
	previewAssetUnavailable   previewAssetResult = "unavailable"
	// The backfill re-rendered a video poster made before posters shrank.
	previewAssetResized previewAssetResult = "resized"
	// The backfill deleted an image thumbnail no smaller than its original.
	previewAssetDropped previewAssetResult = "dropped"
	// The backfill left alone a meme whose preview failed recently.
	previewAssetKnownFailure previewAssetResult = "known_failure"
)

// thumbnailPresenceCache remembers stored-names (videos and images) whose thumbnail file has
// been seen on disk. A generated thumbnail is permanent for the life of the
// meme, so a positive result never needs re-checking; only the absence of one
// is re-stat'd (an upload or the backfill can create it later). The one
// exception, an image thumbnail the backfill drops because it is no smaller
// than its original, is forgotten by forgetThumbnail. The cache is
// cleared by ResetPreviewPathCache after a portable-backup restore swaps the
// thumbnails directory. Entries are keyed by previewDir + "\x00" + storedName.
var thumbnailPresenceCache sync.Map

// ResetPreviewPathCache forgets every remembered thumbnail so the next request
// re-checks the (possibly just-swapped) thumbnails directory.
func ResetPreviewPathCache() {
	thumbnailPresenceCache.Range(func(key, _ any) bool {
		thumbnailPresenceCache.Delete(key)
		return true
	})
}

func decoratePreviewPath(meme *Meme, previewDir string) {
	if meme == nil {
		return
	}

	switch {
	case strings.HasPrefix(meme.ContentType, "image/"):
		// An image has a downscaled thumbnail for the grid (an animated GIF,
		// a still of its first frame) unless it is already small, nothing
		// could decode it, or no thumbnail came out meaningfully smaller;
		// those are their own preview.
		meme.PreviewPath = meme.FilePath
		if previewDir != "" && thumbnailOnDisk(previewDir, meme.StoredName) {
			meme.PreviewPath = thumbnailWebPath(meme.StoredName)
		}
	case strings.HasPrefix(meme.ContentType, "video/"):
		if previewDir == "" {
			meme.PreviewPath = ""
			return
		}
		cacheKey := previewDir + "\x00" + meme.StoredName
		if _, seen := thumbnailPresenceCache.Load(cacheKey); seen {
			meme.PreviewPath = thumbnailWebPath(meme.StoredName)
			return
		}
		if _, err := os.Stat(filepath.Join(previewDir, thumbnailFileName(meme.StoredName))); err == nil {
			thumbnailPresenceCache.Store(cacheKey, struct{}{})
			meme.PreviewPath = thumbnailWebPath(meme.StoredName)
			return
		}
		meme.PreviewPath = ""
	default:
		meme.PreviewPath = ""
	}
}

// thumbnailOnDisk reports whether storedName's thumbnail exists, remembering a
// positive answer (see thumbnailPresenceCache).
func thumbnailOnDisk(previewDir, storedName string) bool {
	cacheKey := previewDir + "\x00" + storedName
	if _, seen := thumbnailPresenceCache.Load(cacheKey); seen {
		return true
	}
	if _, err := os.Stat(filepath.Join(previewDir, thumbnailFileName(storedName))); err != nil {
		return false
	}
	thumbnailPresenceCache.Store(cacheKey, struct{}{})
	return true
}

// forgetThumbnail drops storedName's remembered thumbnail after the file has
// been deleted, so previews point back at the original.
func forgetThumbnail(previewDir, storedName string) {
	thumbnailPresenceCache.Delete(previewDir + "\x00" + storedName)
}

// ensureImagePreviewAsset gives a large image a downscaled thumbnail so the
// grid does not download the full-size original for every card. Any image
// that is skipped or fails keeps its original file as the preview, so this
// never fails an upload.
func ensureImagePreviewAsset(uploadDir, previewDir string, meme *Meme) (previewAssetResult, error) {
	meme.PreviewPath = meme.FilePath
	if previewDir == "" || strings.TrimSpace(meme.StoredName) == "" {
		return previewAssetUnsupported, nil
	}
	if thumbnailOnDisk(previewDir, meme.StoredName) {
		meme.PreviewPath = thumbnailWebPath(meme.StoredName)
		return previewAssetAlreadyExists, nil
	}
	if err := os.MkdirAll(previewDir, 0o755); err != nil {
		return previewAssetUnsupported, nil
	}
	err := generateImageThumbnail(filepath.Join(uploadDir, meme.StoredName), filepath.Join(previewDir, thumbnailFileName(meme.StoredName)), mediaPriorityNormal)
	switch {
	case err == nil:
		meme.PreviewPath = thumbnailWebPath(meme.StoredName)
		return previewAssetGenerated, nil
	case errors.Is(err, errImageThumbnailSkipped):
		return previewAssetUnsupported, nil
	default:
		log.Printf("image thumbnail for %s failed, using the original as its preview: %v", meme.StoredName, err)
		return previewAssetUnsupported, nil
	}
}

// hasThumbnailableType reports whether the preview backfill should look at a
// meme of this content type: videos get a poster frame, images a downscaled
// copy.
func hasThumbnailableType(contentType string) bool {
	return strings.HasPrefix(contentType, "video/") || strings.HasPrefix(contentType, "image/")
}

func ensurePreviewAsset(uploadDir, previewDir string, meme *Meme) error {
	_, err := ensurePreviewAssetWithResult(uploadDir, previewDir, meme)
	return err
}

func ensurePreviewAssetWithResult(uploadDir, previewDir string, meme *Meme) (previewAssetResult, error) {
	if meme == nil {
		return previewAssetUnsupported, nil
	}

	if strings.HasPrefix(meme.ContentType, "image/") {
		return ensureImagePreviewAsset(uploadDir, previewDir, meme)
	}

	if !strings.HasPrefix(meme.ContentType, "video/") {
		meme.PreviewPath = ""
		return previewAssetUnsupported, nil
	}

	if previewDir == "" {
		meme.PreviewPath = ""
		return previewAssetUnavailable, nil
	}

	if err := os.MkdirAll(previewDir, 0o755); err != nil {
		return previewAssetUnavailable, err
	}

	inputPath := filepath.Join(uploadDir, meme.StoredName)
	outputPath := filepath.Join(previewDir, thumbnailFileName(meme.StoredName))
	if _, err := os.Stat(outputPath); errors.Is(err, os.ErrNotExist) {
		if err := generateVideoThumbnail(inputPath, outputPath, mediaPriorityNormal); err != nil {
			meme.PreviewPath = ""
			return previewAssetUnavailable, err
		}
		meme.PreviewPath = thumbnailWebPath(meme.StoredName)
		return previewAssetGenerated, nil
	}

	meme.PreviewPath = thumbnailWebPath(meme.StoredName)
	return previewAssetAlreadyExists, nil
}

func thumbnailFileName(storedName string) string {
	base := strings.TrimSuffix(storedName, filepath.Ext(storedName))
	return base + ".jpg"
}

func thumbnailWebPath(storedName string) string {
	return "/thumbnails/" + thumbnailFileName(storedName)
}

func EnsureVideoTagFrames(uploadDir, previewDir, storedName string, frameCount int, frameWidth int) ([]string, error) {
	if strings.TrimSpace(uploadDir) == "" || strings.TrimSpace(previewDir) == "" || strings.TrimSpace(storedName) == "" {
		return nil, errors.New("video tag frames unavailable")
	}
	if frameCount <= 0 {
		frameCount = 3
	}
	if frameWidth <= 0 {
		frameWidth = 480
	}

	tagFrameDir := filepath.Join(previewDir, "tagframes")
	if err := os.MkdirAll(tagFrameDir, 0o755); err != nil {
		return nil, err
	}

	inputPath := filepath.Join(uploadDir, storedName)
	offsets := videoTagFrameOffsets(inputPath, frameCount)
	framePaths := make([]string, 0, len(offsets))
	var lastErr error
	for index, offset := range offsets {
		outputPath := filepath.Join(tagFrameDir, tagFrameFileName(storedName, index+1))
		if _, err := os.Stat(outputPath); errors.Is(err, os.ErrNotExist) {
			if err := generateVideoFrameAtOffset(inputPath, outputPath, offset, frameWidth); err != nil {
				lastErr = err
				continue
			}
		} else if err != nil {
			lastErr = err
			continue
		}

		framePaths = append(framePaths, outputPath)
	}

	if len(framePaths) == 0 && lastErr != nil {
		return nil, lastErr
	}
	if len(framePaths) == 0 {
		return nil, os.ErrNotExist
	}
	return framePaths, nil
}

func videoTagFrameOffsets(inputPath string, frameCount int) []string {
	if frameCount <= 0 {
		frameCount = 3
	}
	frameCount = min(frameCount, maxTagFrames)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := localMediaCommand(ctx,
		"ffprobe",
		"-v", "error",
		"-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1",
		inputPath,
	)
	output, err := runMediaCommand(cmd)
	if err == nil {
		if duration, parseErr := strconv.ParseFloat(strings.TrimSpace(string(output)), 64); parseErr == nil && duration > 0 {
			return evenlySpacedVideoOffsets(duration, frameCount)
		}
	}

	fallback := []string{"0", "1", "3", "6", "10"}
	return fallback[:frameCount]
}

func evenlySpacedVideoOffsets(duration float64, frameCount int) []string {
	if frameCount <= 1 {
		return []string{"0"}
	}
	// Keep the last sample safely before EOF; seeking exactly to duration often
	// produces no frame on short or variable-frame-rate clips.
	end := duration * 0.88
	offsets := make([]string, 0, frameCount)
	for index := 0; index < frameCount; index++ {
		seconds := end * float64(index) / float64(frameCount-1)
		offsets = append(offsets, strconv.FormatFloat(seconds, 'f', 3, 64))
	}
	return offsets
}

func EnsureVideoTagAudio(uploadDir, previewDir, storedName string) (string, error) {
	if strings.TrimSpace(uploadDir) == "" || strings.TrimSpace(previewDir) == "" || strings.TrimSpace(storedName) == "" {
		return "", errors.New("video tag audio unavailable")
	}

	tagAudioDir := filepath.Join(previewDir, "tagaudio")
	if err := os.MkdirAll(tagAudioDir, 0o755); err != nil {
		return "", err
	}

	inputPath := filepath.Join(uploadDir, storedName)
	outputPath := filepath.Join(tagAudioDir, tagAudioFileName(storedName))
	if _, err := os.Stat(outputPath); err == nil {
		return outputPath, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	if err := extractVideoAudio(inputPath, outputPath); err != nil {
		return "", err
	}
	return outputPath, nil
}

func EnsureImageTagPreview(uploadDir, previewDir, storedName string, width int) (string, error) {
	if strings.TrimSpace(uploadDir) == "" || strings.TrimSpace(previewDir) == "" || strings.TrimSpace(storedName) == "" {
		return "", errors.New("image tag preview unavailable")
	}
	if width <= 0 {
		width = 480
	}

	tagImageDir := filepath.Join(previewDir, "tagimages")
	if err := os.MkdirAll(tagImageDir, 0o755); err != nil {
		return "", err
	}

	inputPath := filepath.Join(uploadDir, storedName)
	outputPath := filepath.Join(tagImageDir, thumbnailFileName(storedName))
	if _, err := os.Stat(outputPath); err == nil {
		return outputPath, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	if err := generateVideoFrameAtOffset(inputPath, outputPath, "00:00:00", width); err != nil {
		return "", err
	}
	return outputPath, nil
}

// Video posters fill grid cards a few hundred CSS pixels wide, so 480 pixels
// covers most 2x displays, and the height cap stops a portrait clip at 9:16 of
// that. ffmpeg's JPEG quality runs from 2 (best) to 31. Left to itself it
// picked about 7.4 for the old 640px posters (around 40 KB each); a fixed 8
// keeps that look and makes a 480px 9:16 poster about 25 KB. Measured on real
// clips, 5 would only get to about 34 KB, and 10 to about 22 KB with a little
// more ringing around text.
const (
	videoPosterMaxWidth  = 480
	videoPosterMaxHeight = 854
	videoPosterQuality   = "8"
)

// videoPosterOffsets are where a poster frame is looked for: one second in,
// past a fade from black, then the very start, for a clip shorter than a
// second, where seeking to 1s finds no frame at all.
var videoPosterOffsets = []string{"00:00:01", "0"}

// generateVideoThumbnail writes a video's grid poster to outputPath through a
// temporary file, so it never replaces an existing poster with a broken one.
func generateVideoThumbnail(inputPath, outputPath string, priority mediaPriority) error {
	tempPath, err := reserveThumbnailTemp(filepath.Dir(outputPath))
	if err != nil {
		return err
	}
	if err := renderVideoPoster(inputPath, tempPath, priority); err != nil {
		_ = os.Remove(tempPath)
		if errors.Is(err, exec.ErrNotFound) {
			ffmpegWarningOnce.Do(func() {
				log.Printf("video thumbnail generation is unavailable until ffmpeg is installed: %v", err)
			})
		} else {
			log.Printf("video poster for %s failed: %v", filepath.Base(inputPath), err)
		}
		return err
	}
	return installThumbnail(tempPath, outputPath)
}

// renderVideoPoster tries each of videoPosterOffsets until ffmpeg writes a
// frame to outputPath.
func renderVideoPoster(inputPath, outputPath string, priority mediaPriority) error {
	var err error
	for _, offset := range videoPosterOffsets {
		if err = renderVideoPosterAt(inputPath, outputPath, offset, priority); err == nil || errors.Is(err, exec.ErrNotFound) {
			return err
		}
	}
	return err
}

func renderVideoPosterAt(inputPath, outputPath, offset string, priority mediaPriority) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	output, err := runThumbnailFFmpeg(ctx, priority, videoPosterArgs(inputPath, outputPath, offset)...)
	if err == nil {
		err = requireRenderedFrame(outputPath)
	}
	if err != nil {
		return ffmpegFailure(err, output)
	}
	return nil
}

// videoPosterArgs renders the frame at offset to outputPath, fitted within the
// poster bounds.
func videoPosterArgs(inputPath, outputPath, offset string) []string {
	return []string{
		"-y",
		"-ss", offset,
		"-i", inputPath,
		"-frames:v", "1",
		"-vf", fitWithinFilter(videoPosterMaxWidth, videoPosterMaxHeight),
		"-q:v", videoPosterQuality,
		outputPath,
	}
}

// posterNeedsRerender reports whether the poster at path should be rendered
// again: it is larger than the poster bounds (made before they shrank) or is
// not a readable JPEG at all. Only the JPEG headers up to the frame size are
// read, not the image.
func posterNeedsRerender(path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return true
	}
	defer func() { _ = file.Close() }()
	config, err := jpeg.DecodeConfig(bufio.NewReader(file))
	if err != nil {
		return true
	}
	return config.Width > videoPosterMaxWidth || config.Height > videoPosterMaxHeight
}

func generateVideoFrameAtOffset(inputPath, outputPath string, offset string, width int) error {
	if width <= 0 {
		width = 640
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := localMediaCommand(ctx,
		"ffmpeg",
		"-y",
		"-ss", offset,
		"-i", inputPath,
		"-frames:v", "1",
		"-vf", fmt.Sprintf("scale=%d:-1", width),
		outputPath,
	)
	output, err := runMediaCommand(cmd)
	if err != nil {
		ffmpegWarningOnce.Do(func() {
			log.Printf("video thumbnail generation is unavailable until ffmpeg is installed: %v", err)
		})
		if len(output) > 0 {
			log.Printf("ffmpeg output: %s", strings.TrimSpace(string(output)))
		}
		return err
	}
	return nil
}

func extractVideoAudio(inputPath, outputPath string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := localMediaCommand(ctx,
		"ffmpeg",
		"-y",
		"-i", inputPath,
		"-vn",
		"-ac", "1",
		"-ar", "16000",
		"-t", "90",
		outputPath,
	)
	output, err := runMediaCommand(cmd)
	if err != nil {
		ffmpegWarningOnce.Do(func() {
			log.Printf("video audio extraction is unavailable until ffmpeg is installed: %v", err)
		})
		if len(output) > 0 {
			log.Printf("ffmpeg output: %s", strings.TrimSpace(string(output)))
		}
		return err
	}
	return nil
}

// tagScratchDirs are the subfolders of the thumbnails directory that hold the
// tag suggester's working files: video frames, resized images and extracted
// audio. They exist only for the duration of one suggestion attempt.
var tagScratchDirs = []string{"tagframes", "tagimages", "tagaudio"}

// maxTagFrames bounds how many numbered frame files one video can have.
const maxTagFrames = 5

// RemoveTagScratch deletes the tag suggester's working files for one stored
// upload. Missing files are not an error; the real thumbnail is untouched.
func RemoveTagScratch(previewDir, storedName string) {
	previewDir, storedName = strings.TrimSpace(previewDir), strings.TrimSpace(storedName)
	if previewDir == "" || storedName == "" {
		return
	}
	base := strings.TrimSuffix(storedName, filepath.Ext(storedName))
	paths := []string{
		filepath.Join(previewDir, "tagimages", thumbnailFileName(storedName)),
		filepath.Join(previewDir, "tagaudio", tagAudioFileName(storedName)),
	}
	for index := 1; index <= maxTagFrames; index++ {
		paths = append(paths,
			filepath.Join(previewDir, "tagframes", tagFrameFileName(storedName, index)),
			// Frames written before the "-tag-v2-" naming.
			filepath.Join(previewDir, "tagframes", fmt.Sprintf("%s-tag-%d.jpg", base, index)),
		)
	}
	for _, path := range paths {
		_ = os.Remove(path)
	}
}

// SweepTagScratch deletes every regular file directly inside the tag scratch
// folders and reports how many it removed. Everything there is regenerated on
// demand, so this is safe at startup, before the suggestion worker runs.
func SweepTagScratch(previewDir string) int {
	previewDir = strings.TrimSpace(previewDir)
	if previewDir == "" {
		return 0
	}
	removed := 0
	for _, name := range tagScratchDirs {
		dir := filepath.Join(previewDir, name)
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.Type().IsRegular() {
				continue
			}
			if err := os.Remove(filepath.Join(dir, entry.Name())); err == nil {
				removed++
			}
		}
	}
	return removed
}

func tagFrameFileName(storedName string, index int) string {
	base := strings.TrimSuffix(storedName, filepath.Ext(storedName))
	return fmt.Sprintf("%s-tag-v2-%d.jpg", base, index)
}

func tagAudioFileName(storedName string) string {
	base := strings.TrimSuffix(storedName, filepath.Ext(storedName))
	return base + "-tag.wav"
}
