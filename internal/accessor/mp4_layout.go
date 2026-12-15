package accessor

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
)

// MP4IndexAfterMedia reports whether an MP4-family file (.m4b, .m4a, .mp4)
// stores its index (the moov box) after its media data (mdat). Many encoders
// write it that way, and for a long audiobook it costs every open: before a
// browser can play from any position it has to fetch the start of the file,
// find no index there, then fetch the index from the end - for an 18-hour
// book about 11 MB, a per-frame table of sizes and offsets - and only then
// the audio it wanted. With the index first, the first request carries it.
//
// Only the top-level box headers are read (a few small reads, whatever the
// file's size), so a startup pass can check a whole library cheaply. A file
// that doesn't begin with an ftyp box isn't MP4 and is reported false, nil.
func MP4IndexAfterMedia(path string) (bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return false, err
	}
	return mp4IndexAfterMedia(file, info.Size())
}

func mp4IndexAfterMedia(r io.ReaderAt, size int64) (bool, error) {
	var header [16]byte
	sawMedia := false
	for offset, first := int64(0), true; offset+8 <= size; first = false {
		if _, err := r.ReadAt(header[:8], offset); err != nil {
			return false, fmt.Errorf("read box header at %d: %w", offset, err)
		}
		boxSize := int64(binary.BigEndian.Uint32(header[:4]))
		boxType := string(header[4:8])
		if first && boxType != "ftyp" {
			return false, nil
		}
		switch boxSize {
		case 0: // extends to the end of the file
			boxSize = size - offset
		case 1: // 64-bit size follows the type
			if _, err := r.ReadAt(header[8:16], offset+8); err != nil {
				return false, fmt.Errorf("read large box size at %d: %w", offset, err)
			}
			large := binary.BigEndian.Uint64(header[8:16])
			if large > uint64(size) {
				return false, fmt.Errorf("box %q at %d claims %d bytes, past the end of the file", boxType, offset, large)
			}
			boxSize = int64(large)
		}
		if boxSize < 8 {
			return false, fmt.Errorf("box %q at %d has invalid size %d", boxType, offset, boxSize)
		}
		switch boxType {
		case "moov":
			return sawMedia, nil
		case "mdat":
			sawMedia = true
		}
		offset += boxSize
	}
	return false, errors.New("no moov box found")
}

// FaststartMP4Audio rewrites an MP4-family audiobook at inputPath to
// outputPath with its index first (see MP4IndexAfterMedia). It is a stream
// copy - the audio frames are carried across unchanged, so there's no quality
// loss - keeping tags, chapters and the embedded cover.
//
// Before this returns nil the output is checked to hold exactly as many
// audio packets as the source; on any failure (ctx cancelled included)
// outputPath is removed and the caller keeps serving the original.
func FaststartMP4Audio(ctx context.Context, inputPath, outputPath string) error {
	info, err := os.Stat(inputPath)
	if err != nil {
		return fmt.Errorf("stat source: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, remuxTimeout(info.Size()))
	defer cancel()

	cmd := localMediaCommand(ctx,
		"ffmpeg",
		"-y",
		"-i", inputPath,
		// Every audio track, not just the first, since the original is
		// replaced. The embedded cover, if any, goes across too, so the
		// file differs from the upload only in where its index sits.
		"-map", "0:a",
		"-map", "0:v?",
		"-c", "copy",
		"-map_metadata", "0",
		"-map_chapters", "0",
		"-movflags", "+faststart",
		"-f", "mp4",
		outputPath,
	)
	if output, err := runMediaCommandAt(cmd, mediaPriorityBackground); err != nil {
		_ = os.Remove(outputPath)
		return fmt.Errorf("ffmpeg faststart: %w: %s", err, output)
	}

	// Every audio track is checked, since every one replaces the original.
	// Both files are MP4s, so the counts come straight from their indexes.
	sourcePackets, err := probeAudioPacketCounts(ctx, inputPath)
	if err == nil {
		var outputPackets []int64
		outputPackets, err = probeAudioPacketCounts(ctx, outputPath)
		if err == nil && (len(sourcePackets) == 0 || !slices.Equal(sourcePackets, outputPackets) || slices.Contains(sourcePackets, 0)) {
			err = fmt.Errorf("rewritten file has audio packets %v, source has %v", outputPackets, sourcePackets)
		}
	}
	if err == nil {
		var moved bool
		if moved, err = MP4IndexAfterMedia(outputPath); err == nil && moved {
			err = errors.New("rewritten file still has its index after the media")
		}
	}
	if err != nil {
		_ = os.Remove(outputPath)
		return fmt.Errorf("verify faststart: %w", err)
	}
	return nil
}

// probeAudioPacketCounts returns each audio stream's packet count, in stream
// order, read from an MP4's index.
func probeAudioPacketCounts(ctx context.Context, path string) ([]int64, error) {
	output, err := runProbeCommand(localMediaCommand(ctx, "ffprobe",
		"-select_streams", "a", "-show_entries", "stream=nb_frames", "-of", "csv=p=0", path))
	if err != nil {
		return nil, err
	}
	var counts []int64
	for _, line := range strings.Fields(string(output)) {
		value, _, _ := strings.Cut(line, ",")
		count, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("parse packet count %q: %w", line, err)
		}
		counts = append(counts, count)
	}
	return counts, nil
}
